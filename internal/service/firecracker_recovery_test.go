package service

import (
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"os"
	"testing"

	"golang.org/x/crypto/ssh"

	"srv/internal/model"
	"srv/internal/nethelper"
)

// Invoked as a fresh process by test/firecracker_orb_ram_cache.py. Only the
// Tailnet transport and network cleanup are fixtures; the command handlers,
// SQLite, provisioner, and VM runner client are the production paths.
func TestFirecrackerRecoveryWorker(t *testing.T) {
	if os.Getenv("SRV_FIRECRACKER_RECOVERY_WORKER") != "1" {
		t.Skip("requires the disposable Firecracker harness")
	}
	var req struct {
		Data, Runner, Network, Barrier string
		Seed                           *model.Instance
		Args                           []string
	}
	input := json.NewDecoder(os.Stdin)
	if err := input.Decode(&req); err != nil {
		t.Fatal(err)
	}
	output := json.NewEncoder(os.Stdout)
	write := func(v any) {
		if err := output.Encode(v); err != nil {
			t.Error(err)
		}
	}
	ctx := context.Background()
	cfg := loadServiceTestConfig(t, map[string]string{
		"SRV_DATA_DIR": req.Data, "SRV_VM_RUNNER_SOCKET": req.Runner,
		"SRV_NET_HELPER_SOCKET": req.Network, "SRV_OUTBOUND_INTERFACE": "lo",
	})
	a, err := New(cfg, slog.New(slog.NewTextHandler(os.Stderr, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer a.store.Close()
	if err := a.store.InterruptLifecycleRequests(ctx); err != nil {
		t.Fatal(err)
	}
	signer, err := ensureHostSigner(cfg.HostKeyPath())
	if err != nil {
		t.Fatal(err)
	}
	a.backendID = ssh.FingerprintSHA256(signer.PublicKey())
	a.provisioner.SetCleanup(a.backendID, a.closeInstanceGateways)
	if req.Seed != nil {
		if err := a.store.CreateInstance(ctx, *req.Seed); err != nil {
			t.Fatal(err)
		}
		write(map[string]string{"backend": a.backendID})
		return
	}

	ln, err := net.Listen("unix", req.Network)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	cleanup := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var q nethelper.CleanupRequest
		if r.Method != "POST" || r.URL.Path != "/network/cleanup-v2" || json.NewDecoder(r.Body).Decode(&q) != nil || q.Validate() != nil {
			http.Error(w, "unexpected network RPC", http.StatusBadRequest)
			return
		}
		// StopWithOptions only requests cleanup after the real runner returned
		// bound stop proof, and writes neither stopped nor done until it returns.
		if req.Barrier == "before-done" {
			write(map[string]string{"barrier": req.Barrier})
			<-r.Context().Done()
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})}
	defer cleanup.Close()
	go cleanup.Serve(ln)
	actor := model.Actor{UserLogin: "recovery@example.com"}
	result, err := a.dispatch(ctx, actor, commandRequest{args: req.Args, format: outputFormatJSON})
	if req.Barrier == "after-done" && err == nil {
		// Hold the response at the test transport, after the command returned.
		write(map[string]string{"barrier": req.Barrier})
		var release bool
		if err := input.Decode(&release); err != nil || !release {
			t.Fatal("response barrier released without acknowledgement", err)
		}
	}
	message := ""
	if err != nil {
		message = err.Error()
	}
	write(map[string]any{"stdout": result.stdout, "error": message})
}
