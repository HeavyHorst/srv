package service

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"srv/internal/config"
	"srv/internal/model"
	"srv/internal/provision"
	"srv/internal/storage"
	"srv/internal/store"
	"srv/internal/vmrunner"
)

func TestLegacyOrbInspectDoesNotAdoptBootstrapCounter(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	i := serviceTestInstance("legacy-orb", model.StateReady, time.Now().UTC())
	i.ID, i.Image = uuid.NewString(), "amp-orb"
	// Build the pre-counter representation using public store operations:
	// UpdateInstance does not initialize a bootstrap counter.
	i.Kind = model.KindVM
	if err := st.CreateInstance(ctx, i); err != nil {
		t.Fatal(err)
	}
	i.Kind = model.KindOrb
	if err := st.UpdateInstance(ctx, i); err != nil {
		t.Fatal(err)
	}
	a := &App{store: st, cfg: loadServiceTestConfig(t, nil), backendID: "backend-one"}
	actor := model.Actor{UserLogin: i.CreatedByUser}
	result, err := a.dispatch(ctx, actor, commandRequest{args: []string{"inspect", i.Name}, format: outputFormatJSON})
	if err != nil || result.exitCode != 0 {
		t.Fatal("legacy diagnostics refused", result, err)
	}
	var payload struct {
		Instance map[string]any `json:"instance"`
	}
	if err := json.Unmarshal([]byte(result.stdout), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Instance["id"] != i.ID || payload.Instance["kind"] != model.KindOrb || payload.Instance["bootstrap_generation"] != nil {
		t.Fatal("counter fabricated or identity lost", payload)
	}
	id := uuid.NewString()
	args := []string{"orb", "bootstrap", i.Name, "--expect", id, i.ID, i.CreatedAt.Format(time.RFC3339Nano), a.backendID, i.Image}
	session := newServiceTestSession(ctx, `{"token":"synthetic","generation":1}`, false, args)
	if code, err := a.handleOrbBootstrapSession(session, actor, args); err == nil || code == 0 {
		t.Fatal("legacy bootstrap admitted", code, err)
	}
	if _, err := st.BootstrapGeneration(ctx, i.ID, i.CreatedAt); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("missing counter initialized", err)
	}
	if _, err := st.GetLifecycleRequest(ctx, id, actor.UserLogin); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("legacy request admitted", err)
	}
	// Only ErrNoRows is diagnostic-compatible; schema/I/O errors are not
	// silently converted into an unknown generation.
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`DROP TABLE orb_bootstrap`); err != nil {
		t.Fatal(err)
	}
	if result, err := a.dispatch(ctx, actor, commandRequest{args: []string{"inspect", i.Name}, format: outputFormatJSON}); err == nil || result.exitCode == 0 {
		t.Fatal("database error hidden", result, err)
	}
}

func TestOrbBootstrapDecodesProxyBypass(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	i := serviceTestInstance("legacy-orb", model.StateReady, time.Now().UTC())
	i.ID, i.Kind, i.Image = uuid.NewString(), model.KindOrb, "amp-orb"
	if err := st.CreateInstance(ctx, i); err != nil {
		t.Fatal(err)
	}
	a := &App{store: st, cfg: loadServiceTestConfig(t, nil), backendID: "backend-one"}
	actor := model.Actor{UserLogin: i.CreatedByUser}
	args := []string{"orb", "bootstrap", i.Name, "--expect", uuid.NewString(), i.ID, i.CreatedAt.Format(time.RFC3339Nano), a.backendID, i.Image}
	// The relay decodes stdin with DisallowUnknownFields: the optional
	// proxy_bypass field must pass decoding (and fail later, like any legacy
	// bootstrap, at admission), while unknown fields fail at decoding.
	for _, scenario := range []struct{ payload, want string }{
		{`{"token":"synthetic","generation":1,"proxy_bypass":".corp.example"}`, "anything-but-decode"},
		{`{"token":"synthetic","generation":1,"no_proxy":".corp.example"}`, "invalid orb bootstrap request"},
		{`{"token":"synthetic","generation":1,"extra":true}`, "invalid orb bootstrap request"},
	} {
		session := newServiceTestSession(ctx, scenario.payload, false, args)
		code, err := a.handleOrbBootstrapSession(session, actor, args)
		if err == nil || code == 0 {
			t.Fatalf("legacy bootstrap admitted for %s", scenario.payload)
		}
		if scenario.want == "anything-but-decode" && err.Error() == "invalid orb bootstrap request" {
			t.Fatalf("proxy_bypass rejected at decode: %v", err)
		}
		if scenario.want != "anything-but-decode" && err.Error() != scenario.want {
			t.Fatalf("decode error = %q, want %q", err.Error(), scenario.want)
		}
	}
}

func TestBoundOrbMutationsRejectReplacementBeforeEffects(t *testing.T) {
	for _, change := range []string{"uuid", "created-at", "backend", "image", "legacy-vm"} {
		t.Run(change, func(t *testing.T) {
			st := newServiceTestStore(t)
			i := serviceTestInstance("owned", model.StateStopped, time.Date(2026, 1, 2, 0, 0, 0, 1, time.UTC))
			i.ID, i.Kind, i.Image = "12345678-1234-4234-8234-123456789abc", model.KindOrb, "amp-orb"
			identity := []string{i.ID, i.CreatedAt.Format(time.RFC3339Nano), "backend-one", i.Image}
			switch change {
			case "uuid":
				identity[0] = "22345678-1234-4234-8234-123456789abc"
			case "created-at":
				identity[1] = i.CreatedAt.Add(time.Nanosecond).Format(time.RFC3339Nano)
			case "backend":
				identity[2] = "backend-other"
			case "image":
				identity[3] = "other-image"
			case "legacy-vm":
				i.Kind = model.KindVM
			}
			if err := st.CreateInstance(context.Background(), i); err != nil {
				t.Fatal(err)
			}
			// Nil provisioner ensures every rejection is before runtime effects.
			a := &App{store: st, backendID: "backend-one"}
			actor := model.Actor{UserLogin: i.CreatedByUser}
			for _, operation := range []string{"start", "stop", "delete"} {
				if change == "legacy-vm" && operation == "delete" {
					continue // Bound deletion now supports both kinds.
				}
				args := append([]string{operation, i.Name, "--expect", "32345678-1234-4234-8234-123456789abc"}, identity...)
				if _, err := a.dispatch(context.Background(), actor, commandRequest{args: args, format: outputFormatJSON}); err == nil {
					t.Fatal(operation, "accepted replacement")
				}
			}
		})
	}
}

func TestDeleteExpectedRejectsRemovedCommandAndMalformedBinding(t *testing.T) {
	a := &App{} // Rejection must not reach the store or provisioner.
	legacy := []string{"delete-proof", uuid.NewString(), "target", uuid.NewString(), "2026-01-02T00:00:00Z", "backend", "image"}
	result, err := a.dispatch(context.Background(), model.Actor{}, commandRequest{args: legacy})
	if err == nil || err.Error() != `unknown command "delete-proof"` || result.exitCode == 0 {
		t.Fatal("removed command accepted", result, err)
	}
	for _, args := range [][]string{
		{"delete", "target", "--expect"},
		{"delete", "target", "--expect", legacy[1], legacy[3], legacy[4], legacy[5]},
		{"delete", "target", "--wrong", legacy[1], legacy[3], legacy[4], legacy[5], legacy[6]},
		{"delete", "target", "--expect", "invalid-request", legacy[3], legacy[4], legacy[5], legacy[6]},
		{"delete", "target", "--expect", legacy[1], "invalid-uuid", legacy[4], legacy[5], legacy[6]},
		{"delete", "target", "--expect", legacy[1], legacy[3], legacy[4], legacy[5], legacy[6], "extra"},
	} {
		if result, err := a.dispatch(context.Background(), model.Actor{}, commandRequest{args: args}); err == nil || result.exitCode == 0 {
			t.Fatal("malformed binding accepted", args, result, err)
		}
	}
}

func TestBoundStartRejectionCanUseNewRequest(t *testing.T) {
	inspect := storage.InspectSubvolume
	t.Cleanup(func() { storage.InspectSubvolume = inspect })
	storage.InspectSubvolume = func(_ context.Context, path string) (storage.SubvolumeIdentity, error) {
		_, err := os.Stat(path)
		return storage.SubvolumeIdentity{UUID: uuid.NewSHA1(uuid.NameSpaceURL, []byte(path)).String(), ID: "256"}, err
	}
	ctx := context.Background()
	cfg := loadServiceTestConfig(t, nil)
	st := newServiceTestStore(t)
	dir, err := os.MkdirTemp("", "srv-reject-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	socket := filepath.Join(dir, "helper.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	var networkCalls atomic.Int32
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/vm/cold-disk-v1" {
			io.WriteString(w, `{"phase":"hot","remote":false,"journal_present":false}`)
			return
		}
		networkCalls.Add(1)
		http.Error(w, "helper outcome unavailable", http.StatusServiceUnavailable)
	})}
	go server.Serve(ln)
	defer server.Close()
	cfg.VMRunnerSocketPath, cfg.NetHelperSocketPath, cfg.OutboundInterface = socket, socket, "fixture0"
	a := &App{store: st, backendID: "backend-one", cfg: cfg, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	a.provisioner, err = provision.New(cfg, a.log, st)
	if err != nil {
		t.Fatal(err)
	}
	i := serviceTestInstance("restart-orb", model.StateStopped, time.Now().UTC())
	i.ID, i.Kind, i.Image = uuid.NewString(), model.KindOrb, "amp-orb"
	i.RootFSPath = filepath.Join(cfg.InstancesDir(), i.Name, "disk", "rootfs.img")
	i.KernelPath, i.InitrdPath = filepath.Join(dir, "kernel"), ""
	for _, path := range []string{i.RootFSPath, i.KernelPath} {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.CreateInstance(ctx, i); err != nil {
		t.Fatal(err)
	}
	neighbor := serviceTestInstance("memory-reservation", model.StateProvisioning, time.Now().UTC())
	neighbor.MemoryMiB = 1 << 30 // Exceed real host RAM without allocating it.
	if err := st.CreateInstance(ctx, neighbor); err != nil {
		t.Fatal(err)
	}
	actor := model.Actor{UserLogin: i.CreatedByUser}
	args := []string{"start", i.Name, "--expect", uuid.NewString(), i.ID, i.CreatedAt.Format(time.RFC3339Nano), a.backendID, i.Image}
	if _, err := a.dispatch(ctx, actor, commandRequest{args: args}); !errors.Is(err, provision.ErrStartRejected) {
		t.Fatalf("expected capacity rejection, got %v", err)
	}
	if networkCalls.Load() != 0 {
		t.Fatal("capacity rejection reached runtime/network mutation")
	}
	if err := st.InterruptLifecycleRequests(ctx); err != nil {
		t.Fatal(err)
	}
	result, err := a.dispatch(ctx, actor, commandRequest{args: []string{"operation-result", args[3]}})
	var receipt store.LifecycleRequest
	if err != nil || json.Unmarshal([]byte(result.stdout), &receipt) != nil || receipt.Phase != "rejected" || receipt.ExitCode == 0 {
		t.Fatal("rejection was not durable across restart", result, err)
	}
	if err := st.DeleteInstance(ctx, neighbor.Name); err != nil {
		t.Fatal(err)
	}
	if _, err := a.dispatch(ctx, actor, commandRequest{args: args}); err == nil || networkCalls.Load() != 0 {
		t.Fatal("old request executed after memory became available", err)
	}
	args[3] = uuid.NewString()
	if _, err := a.dispatch(ctx, actor, commandRequest{args: args}); err == nil || errors.Is(err, provision.ErrStartRejected) || networkCalls.Load() == 0 {
		t.Fatal("new request did not pass capacity validation or helper failure was misclassified", err)
	}
	result, err = a.dispatch(ctx, actor, commandRequest{args: []string{"operation-result", args[3]}})
	if err != nil || json.Unmarshal([]byte(result.stdout), &receipt) != nil || receipt.Phase != "executing" {
		t.Fatal("uncertain helper failure lost its execution fence", result, err)
	}
}

func TestOrbCancellationAdmissionOrders(t *testing.T) {
	for _, order := range []string{"cancel-first", "execute-first", "race", "disconnect-during-cache-stop"} {
		t.Run(order, func(t *testing.T) {
			ctx := context.Background()
			stopCtx, disconnect := context.WithCancel(ctx)
			defer disconnect()
			st := newServiceTestStore(t)
			i := serviceTestInstance("owned", model.StateReady, time.Now().UTC())
			i.ID, i.Kind, i.Image = uuid.NewString(), model.KindOrb, "amp-orb"
			if err := st.CreateInstance(ctx, i); err != nil {
				t.Fatal(err)
			}
			dir, err := os.MkdirTemp("", "srv-op-")
			if err != nil {
				t.Fatal(err)
			}
			defer os.RemoveAll(dir)
			path := filepath.Join(dir, "helper.sock")
			listener, err := net.Listen("unix", path)
			if err != nil {
				t.Fatal(err)
			}
			server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if order == "disconnect-during-cache-stop" && r.URL.Path == "/vm/stop" {
					disconnect()
				}
				io.WriteString(w, "{}")
			})}
			go server.Serve(listener)
			defer server.Close()
			cfg := loadServiceTestConfig(t, nil)
			cfg.VMRunnerSocketPath, cfg.NetHelperSocketPath, cfg.OutboundInterface = path, path, "fixture0"
			a := &App{store: st, backendID: "backend-one", cfg: cfg, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
			a.provisioner, err = provision.New(cfg, a.log, st)
			if err != nil {
				t.Fatal(err)
			}
			actor := model.Actor{UserLogin: i.CreatedByUser}
			id := uuid.NewString()
			identity := []string{i.ID, i.CreatedAt.Format(time.RFC3339Nano), a.backendID, i.Image}
			stop := func() error {
				args := []string{"stop", i.Name}
				if order == "disconnect-during-cache-stop" {
					args = append(args, "--cache-state")
				}
				args = append(args, "--expect", id)
				_, err := a.cmdStop(stopCtx, actor, append(args, identity...), outputFormatJSON)
				return err
			}
			cancel := func() error {
				_, err := a.cmdOperationResult(ctx, actor, append([]string{"operation-cancel", id, i.Name, "stop"}, identity...))
				return err
			}
			var stopErr error
			switch order {
			case "cancel-first":
				if err := cancel(); err != nil {
					t.Fatal(err)
				}
				stopErr = stop()
			case "execute-first":
				stopErr = stop()
				if err := cancel(); err != nil {
					t.Fatal(err)
				}
			case "disconnect-during-cache-stop":
				stopErr = stop()
				if stopCtx.Err() != context.Canceled {
					t.Fatal("stop did not reach the runner and disconnect")
				}
			case "race":
				unlock := a.lockInstance(i.Name)
				s, c := make(chan error, 1), make(chan error, 1)
				go func() { s <- stop() }()
				go func() { c <- cancel() }()
				unlock()
				stopErr = <-s
				if err := <-c; err != nil {
					t.Fatal(err)
				}
			}
			r, err := st.GetLifecycleRequest(ctx, id, actor.UserLogin)
			if err != nil {
				t.Fatal(err)
			}
			current, err := st.GetInstance(ctx, i.Name)
			if err != nil {
				t.Fatal(err)
			}
			if r.Phase == "cancelled" {
				if stopErr == nil || current.State != model.StateReady {
					t.Fatal("cancelled worker applied effects", stopErr, current.State)
				}
			} else if r.Phase != "done" || stopErr != nil || current.State != model.StateStopped {
				t.Fatal(r, stopErr, current.State)
			}
			if err := stop(); err == nil {
				t.Fatal("late duplicate replayed")
			}
			if _, err := a.cmdOperationResult(ctx, actor, []string{"operation-result", id}); err != nil {
				t.Fatal("stored result unreadable", err)
			}
		})
	}
}

func TestServiceResumesBoundCacheStop(t *testing.T) {
	t.Run("ram-cache", func(t *testing.T) { testServiceResumesBoundCacheStop(t, false, false) })
	t.Run("immediate-cold-offload", func(t *testing.T) { testServiceResumesBoundCacheStop(t, true, false) })
	t.Run("background-cold-offload", func(t *testing.T) { testServiceResumesBoundCacheStop(t, true, true) })
}

func testServiceResumesBoundCacheStop(t *testing.T, offload, background bool) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	sqlFault := func(stmt string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	i := serviceTestInstance("retry-orb", model.StateReady, time.Now().UTC())
	i.ID, i.Kind, i.Image = uuid.NewString(), model.KindOrb, "amp-orb"
	i.StartRequestID, i.StartBootID, i.FirecrackerPID = uuid.NewString(), uuid.NewString(), os.Getpid()
	i.SerialLogPath = filepath.Join(t.TempDir(), "serial.log")
	if err := os.WriteFile(i.SerialLogPath, []byte("reboot: Power off not available: System halted instead\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateInstance(ctx, i); err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp("", "srv-stop-resume-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "runner.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	id, actor := uuid.NewString(), model.Actor{UserLogin: i.CreatedByUser}
	var stops, networkCleanups, offloads atomic.Int32
	var absent atomic.Bool
	uploading, release := make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	defer resume()
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/vm/start-result":
			result := vmrunner.StartResponse{Outcome: vmrunner.StartRunning, PID: os.Getpid()}
			if absent.Load() {
				result = vmrunner.StartResponse{Outcome: vmrunner.StartAbsent}
			}
			_ = json.NewEncoder(w).Encode(result)
		case "/vm/cache-stop-v1":
			var req vmrunner.StopRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.CacheStopID != id || req.InstanceID != i.ID || req.RequestID != i.StartRequestID || req.HostBootID != i.StartBootID || req.CacheState == offload || req.SaveState {
				t.Errorf("unexpected runner stop: %+v, %v", req, err)
			}
			switch stops.Add(1) {
			case 1:
				http.Error(w, "shutdown rejected", http.StatusInternalServerError)
				return
			case 2:
				http.Error(w, "runtime closed without proof", http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case "/network/cleanup-v2":
			if networkCleanups.Add(1) == 2 {
				http.Error(w, "cleanup unavailable", http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case "/vm/cold-disk-v1":
			var req vmrunner.ColdRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || !offload || req.InstanceID != i.ID {
				t.Errorf("unexpected cold disk request: %+v, %v", req, err)
			}
			phase := "offloading" // Runner already owns the disk identity.
			if req.Action == "offload" {
				if receipt, err := st.GetLifecycleRequest(ctx, id, actor.UserLogin); err != nil || receipt.Phase != "done" {
					t.Errorf("offload before durable stop completion: %+v, %v", receipt, err)
				}
				if offloads.Add(1) == 1 && background {
					close(uploading)
					<-release
				}
				phase = "cold"
			}
			_ = json.NewEncoder(w).Encode(vmrunner.ColdStatus{Phase: phase})
		default:
			t.Errorf("unexpected endpoint: %s", r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}
	})}
	go server.Serve(ln)
	t.Cleanup(func() { _ = server.Close() })
	cfg := loadServiceTestConfig(t, nil)
	cfg.VMRunnerSocketPath, cfg.NetHelperSocketPath, cfg.OutboundInterface = socket, socket, "fixture0"
	if offload {
		cfg.ColdStorageHost, cfg.ColdStorageAfterStop = "storage.example", true
	}
	a := &App{store: st, cfg: cfg, backendID: "backend-one", log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	a.provisioner, err = provision.New(cfg, a.log, st)
	if err != nil {
		t.Fatal(err)
	}
	a.provisioner.SetCleanup(a.backendID, a.closeInstanceGateways)
	binding := []string{"--expect", id, i.ID, i.CreatedAt.Format(time.RFC3339Nano), a.backendID, i.Image}
	command := func(flag string, binding []string) error {
		_, err := a.dispatch(ctx, actor, commandRequest{args: append([]string{"stop", i.Name, flag}, binding...), format: outputFormatJSON})
		return err
	}
	phase := func(want string) {
		t.Helper()
		result, err := a.dispatch(ctx, actor, commandRequest{args: []string{"operation-result", id}})
		var receipt store.LifecycleRequest
		if err != nil || json.Unmarshal([]byte(result.stdout), &receipt) != nil || receipt.Phase != want || receipt.ID != id || receipt.Arguments != orbOperationRequest(actor, "stop", i.Name, id, binding[2:]).Arguments {
			t.Fatalf("want %s for original stop, got %s (%v)", want, result.stdout, err)
		}
	}
	sqlFault(`CREATE TRIGGER fail_stopping BEFORE UPDATE ON instances
		WHEN NEW.state='stopping' BEGIN SELECT RAISE(ABORT, 'cannot persist stop intent'); END`)
	if err := command("--cache-state", binding); err == nil || stops.Load() != 0 {
		t.Fatal("runner called before stop intent was durable", err, stops.Load())
	}
	sqlFault(`DROP TRIGGER fail_stopping`)
	// Run the service's startup receipt sweep before trying to recover.
	if err := st.InterruptLifecycleRequests(ctx); err != nil {
		t.Fatal(err)
	}
	phase("executing")
	if _, err := a.dispatch(ctx, actor, commandRequest{args: []string{"inspect", i.Name}, format: outputFormatJSON}); err != nil {
		t.Fatal("inspect tried to reconcile a bound cache stop", err)
	}
	if _, err := a.provisioner.Stop(ctx, i.Name); err == nil || !strings.Contains(err.Error(), "original cache stop") {
		t.Fatal("unbound provisioner stop did not respect the binding", err)
	}
	other := append([]string(nil), binding...)
	other[1] = uuid.NewString()
	if err := command("--cache-state", other); err == nil || !strings.Contains(err.Error(), "original cache stop") {
		t.Fatal("another stop could claim the same runtime before the runner saw the original", err)
	}
	a.reconcileInstances(ctx)
	if err := command("--resume-cache-stop", binding); err == nil || stops.Load() != 1 {
		t.Fatal("runner rejection was not preserved", err, stops.Load())
	}
	current, err := st.GetInstance(ctx, i.Name)
	if err != nil || current.State != model.StateStopping {
		t.Fatalf("stop intent not persisted: %s, %v", current.State, err)
	}
	if _, err := a.dispatch(ctx, actor, commandRequest{args: []string{"delete", i.Name}}); err == nil || !strings.Contains(err.Error(), "original cache stop") {
		t.Fatal("delete did not reject the live cache stop before fencing", err)
	}
	if err := st.CheckCleanupFence(ctx, i.ID); err != nil {
		t.Fatal("refused delete fenced the original stop", err)
	}
	_, err = a.cmdMigration(ctx, actor, []string{"migration", "prepare", i.Name, "target", "migration-token"}, outputFormatJSON)
	if err == nil {
		t.Fatal("migration took ownership of a pending cache stop")
	}
	if migration, err := st.GetMigration(ctx, i.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("refused migration fenced the original stop: %+v, %v", migration, err)
	}
	aborted := model.Migration{InstanceID: i.ID, Token: "old-token", Target: "old-target", Phase: "aborted"}
	if err := st.PutMigration(ctx, aborted); err != nil {
		t.Fatal(err)
	}
	if _, err := a.cmdMigration(ctx, actor, []string{"migration", "prepare", i.Name, "target", "fresh-token"}, outputFormatJSON); err == nil {
		t.Fatal("migration replaced an aborted intent while the cache stop was pending")
	}
	if migration, err := st.GetMigration(ctx, i.ID); err != nil || migration != aborted {
		t.Fatalf("refused prepare changed the aborted migration: %+v, %v", migration, err)
	}
	a.reconcileInstances(ctx)
	phase("executing")
	newer := current
	newer.StartRequestID = uuid.NewString()
	if err := st.UpdateInstance(ctx, newer); err != nil {
		t.Fatal(err)
	}
	if err := command("--resume-cache-stop", binding); err == nil || stops.Load() != 1 {
		t.Fatal("recovery touched a different start attempt", err, stops.Load())
	}
	newer = current
	newer.StartBootID = uuid.NewString()
	if err := st.UpdateInstance(ctx, newer); err != nil {
		t.Fatal(err)
	}
	if err := command("--resume-cache-stop", binding); err == nil || stops.Load() != 1 {
		t.Fatal("recovery touched a different host boot", err, stops.Load())
	}
	if err := st.UpdateInstance(ctx, current); err != nil {
		t.Fatal(err)
	}
	absent.Store(true)
	if err := command("--resume-cache-stop", binding); err == nil || stops.Load() != 2 {
		t.Fatal("observed absence substituted for stop proof", err, stops.Load())
	}
	phase("executing")
	if err := command("--resume-cache-stop", binding); err == nil || stops.Load() != 3 || networkCleanups.Load() != 2 {
		t.Fatal("post-stop network cleanup failure was not reported", err, stops.Load(), networkCleanups.Load())
	}
	phase("executing")
	sqlFault(`CREATE TRIGGER fail_stopped BEFORE UPDATE ON instances
		WHEN NEW.state='stopped' BEGIN SELECT RAISE(ABORT, 'cannot persist stopped instance'); END`)
	if err := command("--resume-cache-stop", binding); err == nil || stops.Load() != 4 {
		t.Fatal("failure to persist the stopped instance was not reported", err, stops.Load())
	}
	phase("executing")
	sqlFault(`DROP TRIGGER fail_stopped`)
	sqlFault(`CREATE TRIGGER fail_done BEFORE UPDATE ON lifecycle_requests
		WHEN NEW.phase='done' BEGIN SELECT RAISE(ABORT, 'cannot persist stop receipt'); END`)
	if err := command("--resume-cache-stop", binding); err == nil || stops.Load() != 5 {
		t.Fatal("failure to persist the final receipt was not reported", err, stops.Load())
	}
	phase("executing")
	stopped, err := st.GetInstance(ctx, i.Name)
	if err != nil || stopped.State != model.StateStopped || stopped.StartRequestID != i.StartRequestID || stopped.FirecrackerPID != 0 {
		t.Fatalf("original instance not stopped: %+v, %v", stopped, err)
	}
	sqlFault(`DROP TRIGGER fail_done`)
	if _, err := a.dispatch(ctx, actor, commandRequest{args: []string{"start", i.Name}}); !errors.Is(err, provision.ErrStartRejected) || !strings.Contains(err.Error(), "original cache stop") {
		t.Fatalf("start did not respect pending stop after stopped was persisted: %v", err)
	}
	phase("executing")
	if background {
		a.reconcileInstances(ctx)
		checkRecoveryLocks(t, a, i, uploading, resume)
		phase("done")
		a.reconcileInstances(ctx)
		a.recoveryTransfers.Wait()
	} else if err := command("--resume-cache-stop", binding); err != nil {
		t.Fatal(err)
	}
	phase("done")
	if err := command("--resume-cache-stop", binding); err == nil || stops.Load() != 6 {
		t.Fatal("completed stop replayed", err, stops.Load())
	}
	if got := offloads.Load(); (offload && got != 1) || (!offload && got != 0) {
		t.Fatalf("unexpected offload count under policy %t: %d", offload, got)
	}
}

func checkRecoveryLocks(t *testing.T, a *App, i model.Instance, uploading <-chan struct{}, resume func()) {
	t.Helper()
	select {
	case <-uploading:
	case <-time.After(15 * time.Second):
		t.Fatal("recovery did not offload")
	}
	wait, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	actor := model.Actor{UserLogin: i.CreatedByUser}
	// A snapshot must drain the transfer even before other commands queue.
	lease, err := a.beginCommand()
	if err != nil {
		t.Fatal(err)
	}
	probe, abort := context.WithTimeout(wait, 100*time.Millisecond)
	err = lease.PromoteToSnapshot(probe)
	abort()
	lease.Release()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("snapshot passed an in-flight upload", err)
	}
	// Use a stale incarnation so neither waiter mutates the resumed guest.
	stale := i
	stale.ID = uuid.NewString()
	started := queueBoundStart(t, wait, a, stale, uuid.NewString())
	stopped := make(chan error, 1)
	go func() {
		args := []string{"stop", i.Name, "--expect", uuid.NewString(), stale.ID, i.CreatedAt.Format(time.RFC3339Nano), a.backendID, i.Image}
		_, err := a.dispatch(wait, actor, commandRequest{args: args})
		stopped <- err
	}()
	if err := waitInstanceRefs(wait, a, i.Name, 3); err != nil {
		t.Fatal(err)
	}
	peer := serviceTestInstance("peer", model.StateStopped, time.Now())
	peer.ID = uuid.NewString()
	if err := a.store.CreateInstance(wait, peer); err != nil {
		t.Fatal(err)
	}
	if _, err := a.dispatch(wait, actor, commandRequest{args: []string{"inspect", peer.Name}, format: outputFormatJSON}); err != nil {
		t.Fatal("unrelated guest blocked", err)
	}
	resume()
	for _, done := range []<-chan error{started, stopped} {
		select {
		case err := <-done:
			if err == nil || !strings.Contains(err.Error(), "incarnation") {
				t.Fatal("queued command did not recheck identity", err)
			}
		case <-wait.Done():
			t.Fatal("queued command still blocked")
		}
	}
	a.recoveryTransfers.Wait()
	lease, err = a.beginCommand()
	if err != nil {
		t.Fatal(err)
	}
	err = lease.PromoteToSnapshot(wait)
	lease.Release()
	if err != nil {
		t.Fatal("snapshot still blocked", err)
	}
}

func TestOrbBootstrapTerminalReceiptRequiresGenerationAck(t *testing.T) {
	for _, firstAck := range []string{"lost", "old-agent", "done"} {
		t.Run(firstAck, func(t *testing.T) {
			ctx := context.Background()
			st := newServiceTestStore(t)
			i := serviceTestInstance("owned", model.StateReady, time.Now().UTC())
			i.ID, i.Kind, i.Image = uuid.NewString(), model.KindOrb, "amp-orb"
			dir, err := os.MkdirTemp("", "srv-guest-")
			if err != nil {
				t.Fatal(err)
			}
			defer os.RemoveAll(dir)
			cfg := loadServiceTestConfig(t, map[string]string{"SRV_DATA_DIR": dir})
			runtimeDir := filepath.Join(cfg.InstancesDir(), i.Name)
			i.RootFSPath = filepath.Join(runtimeDir, "disk", "rootfs.img")
			if err := os.MkdirAll(filepath.Dir(i.RootFSPath), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := st.CreateInstance(ctx, i); err != nil {
				t.Fatal(err)
			}
			listener, err := net.Listen("unix", filepath.Join(runtimeDir, "orb.vsock"))
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			served := make(chan error, 1)
			go func() {
				for generation := 1; generation <= 2; generation++ {
					conn, err := listener.Accept()
					if err != nil {
						served <- err
						return
					}
					reader := bufio.NewReader(conn)
					line, _ := reader.ReadString('\n')
					if line != "CONNECT 4050\n" {
						conn.Close()
						served <- fmt.Errorf("handshake %q", line)
						return
					}
					io.WriteString(conn, "OK 4050\n")
					line, _ = reader.ReadString('\n')
					var request struct {
						Generation int64 `json:"generation"`
					}
					if json.Unmarshal([]byte(line), &request) != nil || request.Generation != int64(generation) {
						conn.Close()
						served <- fmt.Errorf("generation mismatch")
						return
					}
					if generation == 1 && firstAck == "old-agent" {
						io.WriteString(conn, "{\"ok\":true}\n")
					} else if generation != 1 || firstAck == "done" {
						fmt.Fprintf(conn, "{\"ok\":true,\"generation\":%d}\n", generation)
					}
					conn.Close()
				}
				served <- nil
			}()
			a := &App{cfg: cfg, store: st, backendID: "backend-one"}
			actor := model.Actor{UserLogin: i.CreatedByUser}
			ids := []string{uuid.NewString(), uuid.NewString()}
			call := func(id string, generation int) error {
				args := []string{"orb", "bootstrap", i.Name, "--expect", id, i.ID, i.CreatedAt.Format(time.RFC3339Nano), a.backendID, i.Image}
				session := newServiceTestSession(ctx, fmt.Sprintf(`{"token":"synthetic","generation":%d}`, generation), false, args)
				_, err := a.handleOrbBootstrapSession(session, actor, args)
				return err
			}
			if err := call(ids[0], 1); (err == nil) != (firstAck == "done") {
				t.Fatal(err)
			}
			if err := st.InterruptLifecycleRequests(ctx); err != nil {
				t.Fatal(err)
			}
			if err := call(ids[1], 2); err != nil {
				t.Fatal(err)
			}
			if err := <-served; err != nil {
				t.Fatal(err)
			}
			if err := call(uuid.NewString(), 1); err == nil {
				t.Fatal("late old generation readmitted")
			}
			if err := call(ids[1], 2); err == nil {
				t.Fatal("equal generation reexecuted")
			}
			for index, id := range ids {
				r, err := st.GetLifecycleRequest(ctx, id, actor.UserLogin)
				want := "done"
				if index == 0 && firstAck != "done" {
					want = "interrupted"
				}
				if err != nil || r.Phase != want {
					t.Fatal(r, want, err)
				}
				if _, err := a.cmdOperationResult(ctx, actor, []string{"operation-result", id}); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestOwnerDeletesInterruptedVolumeImport(t *testing.T) {
	ctx := t.Context()
	cfg := loadServiceTestConfig(t, nil)
	st := newServiceTestStore(t)
	acquire := storage.AcquirePayload
	t.Cleanup(func() { storage.AcquirePayload = acquire })
	storage.AcquirePayload = func(ctx context.Context, _ string) (context.Context, func(), error) {
		return ctx, func() {}, nil
	}
	socket := filepath.Join(t.TempDir(), "helpers.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/vm/cold-disk-v1":
			_, _ = io.WriteString(w, `{"phase":"hot","remote":false,"journal_present":false}`)
		case "/vm/stop", "/vm/cleanup-proof-v2", "/network/finalize-v1":
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected helper request: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	})}
	go server.Serve(ln)
	defer server.Close()
	cfg.VMRunnerSocketPath, cfg.NetHelperSocketPath, cfg.OutboundInterface = socket, socket, "fixture0"
	a := &App{cfg: cfg, store: st, backendID: "backend"}
	a.provisioner, err = provision.New(cfg, nil, st)
	if err != nil {
		t.Fatal(err)
	}
	a.provisioner.SetCleanup(a.backendID, a.closeInstanceGateways)
	for _, name := range []string{"ordinary", "bound"} {
		i := serviceTestInstance(name, model.StateProvisioning, time.Now().UTC())
		i.ID = uuid.NewString()
		dir := filepath.Join(cfg.InstancesDir(), name)
		i.RootFSPath = filepath.Join(dir, "disk", "rootfs.img")
		writeSparseServiceTestFile(t, filepath.Join(dir, "volumes", "db", ".srv-restore-123"), 512)
		if err := st.CreateInstance(ctx, i); err != nil {
			t.Fatal(err)
		}
		if err := st.PutImportReceipt(ctx, model.ImportReceipt{InstanceID: i.ID, SourceInstanceID: uuid.NewString(), Phase: "importing"}); err != nil {
			t.Fatal(err)
		}
		args := []string{"delete", name}
		if name == "bound" {
			args = append(args, "--expect", uuid.NewString(), i.ID, i.CreatedAt.Format(time.RFC3339Nano), a.backendID, i.ImageName())
		}
		if _, err := a.dispatch(ctx, model.Actor{UserLogin: i.CreatedByUser}, commandRequest{args: args}); err != nil {
			t.Errorf("%v: %v", args, err)
		} else if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("partial destination remains: %v", err)
		}
	}
}

func TestDeleteProofQuiescesGatewaysBeforeReceipt(t *testing.T) {
	acquirePayload := storage.AcquirePayload
	t.Cleanup(func() { storage.AcquirePayload = acquirePayload })
	// Privileged lock provisioning is covered by storage tests. Keep command
	// exclusion here without requiring a root-owned test data directory.
	gate := make(chan struct{}, 1)
	storage.AcquirePayload = func(ctx context.Context, _ string) (context.Context, func(), error) {
		select {
		case gate <- struct{}{}:
			return ctx, func() { <-gate }, nil
		case <-ctx.Done():
			return ctx, nil, ctx.Err()
		}
	}
	for _, scenario := range []string{"success", "backups", "cold-preflight", "late-dial", "cancelled-drain"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			cfg := loadServiceTestConfig(t, nil)
			st := newServiceTestStore(t)
			dir, err := os.MkdirTemp("", "srv-gateway-")
			if err != nil {
				t.Fatal(err)
			}
			defer os.RemoveAll(dir)
			socket := filepath.Join(dir, "helpers.sock")
			ln, err := net.Listen("unix", socket)
			if err != nil {
				t.Fatal(err)
			}
			// Only privileged runtime/network helpers are substituted. Deletion,
			// SQLite, disk removal and TCP gateway handling are the real stack.
			var cold, resolved atomic.Bool
			cold.Store(scenario == "cold-preflight")
			server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/vm/start-result":
					resolved.Store(true)
					_, _ = io.WriteString(w, `{"outcome":"absent"}`)
				case "/vm/stop":
					if !resolved.Load() {
						http.Error(w, "start receipt not found", http.StatusConflict)
						return
					}
					w.WriteHeader(http.StatusNoContent)
				case "/vm/cleanup-proof-v2", "/network/finalize-v1":
					w.WriteHeader(http.StatusNoContent)
				case "/vm/cold-disk-v1":
					var q struct {
						Action string `json:"action"`
					}
					if err := json.NewDecoder(r.Body).Decode(&q); err != nil || (q.Action != "status" && q.Action != "fence-delete" && q.Action != "delete") {
						http.Error(w, "expected cold status or deletion fence", http.StatusBadRequest)
						return
					}
					if cold.Load() {
						_, _ = io.WriteString(w, `{"phase":"cold","remote":true,"journal_present":true}`)
						return
					}
					_, _ = io.WriteString(w, `{"phase":"hot","remote":false,"journal_present":false}`)
				default:
					t.Errorf("unexpected helper request: %s", r.URL.Path)
					http.Error(w, "unexpected", 400)
				}
			})}
			go server.Serve(ln)
			defer server.Close()
			cfg.VMRunnerSocketPath, cfg.NetHelperSocketPath, cfg.OutboundInterface = socket, socket, "fixture0"
			manager := newAmpConnectGatewayManager(config.Config{AmpConnectGatewayPort: 0}, nil)
			defer manager.Close()
			peers := make(chan net.Conn, 3)
			takePeer := func() net.Conn {
				t.Helper()
				select {
				case peer := <-peers:
					return peer
				case <-time.After(5 * time.Second):
					t.Fatal("CONNECT did not reach the dialer")
					return nil
				}
			}
			dialStarted, dialCancelled, releaseDial := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var releaseOnce sync.Once
			release := func() { releaseOnce.Do(func() { close(releaseDial) }) }
			defer release()
			manager.dial = func(ctx context.Context, _, address string) (net.Conn, error) {
				upstream, peer := net.Pipe()
				peers <- peer
				if address == "late.example:443" {
					close(dialStarted)
					<-ctx.Done()
					close(dialCancelled)
					<-releaseDial // Deliberately return a socket after cancellation.
				}
				return upstream, nil
			}
			a := &App{cfg: cfg, store: st, log: manager.log, backendID: "backend", ampConnectGateway: manager}
			a.provisioner, err = provision.New(cfg, a.log, st)
			if err != nil {
				t.Fatal(err)
			}
			var instances []model.Instance
			for _, name := range []string{"target", "neighbor"} {
				i := serviceTestInstance(name, model.StateReady, time.Now().UTC())
				i.ID, i.Kind, i.Image = uuid.NewString(), model.KindOrb, "amp-orb"
				i.StartRequestID, i.StartBootID = uuid.NewString(), "boot"
				i.HostAddr, i.GuestAddr = "127.0.0.1", "127.0.0.1"
				i.RootFSPath = filepath.Join(cfg.InstancesDir(), name, "rootfs.img")
				if err := os.MkdirAll(filepath.Dir(i.RootFSPath), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(i.RootFSPath, []byte(name), 0600); err != nil {
					t.Fatal(err)
				}
				if err := st.CreateInstance(ctx, i); err != nil {
					t.Fatal(err)
				}
				instances = append(instances, i)
			}
			a.syncManagedGatewaysBestEffort()
			i := instances[0]
			addr := manager.listeners[i.Name].ln.Addr().String()
			target := connectGateway(t, addr, "active.example:443", true)
			defer target.Close()
			targetPeer := takePeer()
			defer targetPeer.Close()
			neighbor := connectGateway(t, manager.listeners["neighbor"].ln.Addr().String(), "active.example:443", true)
			defer neighbor.Close()
			neighborPeer := takePeer()
			defer neighborPeer.Close()
			assertGatewayTraffic(t, target, targetPeer)
			if scenario == "backups" {
				if err := os.MkdirAll(filepath.Join(cfg.BackupsDir(), i.Name), 0700); err != nil {
					t.Fatal(err)
				}
			}
			late := scenario == "late-dial" || scenario == "cancelled-drain"
			var lateGuest, latePeer net.Conn
			if late {
				lateGuest = connectGateway(t, addr, "late.example:443", false)
				defer lateGuest.Close()
				latePeer = takePeer()
				defer latePeer.Close()
				select {
				case <-dialStarted:
				case <-time.After(5 * time.Second):
					t.Fatal("pending CONNECT did not reach the late-dial barrier")
				}
			}
			id := uuid.NewString()
			actor := model.Actor{UserLogin: i.CreatedByUser}
			if scenario == "success" {
				actor.UserLogin = "cleanup-admin"
				a.cfg.AdminUsers = append(a.cfg.AdminUsers, actor.UserLogin)
			}
			if _, err := a.dispatch(ctx, actor, commandRequest{args: []string{"cleanup-receipt", "--instance", i.ID}}); err == nil {
				t.Fatal("receipt published before deletion")
			}
			args := []string{"delete", i.Name, "--expect", id, i.ID, i.CreatedAt.Format(time.RFC3339Nano), a.backendID, i.Image}
			if scenario == "cold-preflight" {
				args[5] = i.CreatedAt.Format("2006-01-02T15:04:05.999999999-07:00")
			}
			if scenario == "backups" {
				// An interrupted request from before the SSH syntax change keeps
				// its original binding; no migration or command alias is needed.
				legacy, _ := json.Marshal(append([]string{"delete-proof", id, i.Name}, args[4:]...))
				if _, err := st.AdmitLifecycleRequest(ctx, store.LifecycleRequest{ID: id, Actor: actor.UserLogin, Command: "delete-proof", Name: i.Name, Arguments: string(legacy)}); err != nil {
					t.Fatal(err)
				}
				if err := st.BeginCleanup(ctx, id, actor.UserLogin, i); err != nil {
					t.Fatal(err)
				}
				if err := st.InterruptLifecycleRequests(ctx); err != nil {
					t.Fatal(err)
				}
			}
			deleteCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() { _, err := a.dispatch(deleteCtx, actor, commandRequest{args: args}); done <- err }()
			var start <-chan error
			var startID string
			if late {
				select {
				case <-dialCancelled:
				case <-deleteCtx.Done():
					t.Fatal("gateway dial was not cancelled")
				}
				if _, err := st.CleanupReceipt(ctx, id, actor.UserLogin); !errors.Is(err, sql.ErrNoRows) {
					t.Fatal("receipt before pending dial drained", err)
				}
				if err := st.CheckCleanupFence(ctx, i.ID); err == nil {
					t.Fatal("missing in-flight cleanup fence")
				}
				select {
				case err := <-done:
					t.Fatal("delete returned before pending handler drained", err)
				default:
				}
				if scenario == "cancelled-drain" {
					// The start outlives the interrupted delete, but not its durable fence.
					startCtx, stop := context.WithTimeout(ctx, 5*time.Second)
					defer stop()
					startID = uuid.NewString()
					start = queueBoundStart(t, startCtx, a, i, startID)
					cancel()
				} else {
					release()
				}
			}
			err = <-done
			failed := scenario == "cold-preflight" || scenario == "cancelled-drain"
			if (err != nil) != failed {
				t.Fatal("unexpected delete result", err)
			}
			release()
			if start != nil {
				if err := <-start; err == nil || !strings.Contains(err.Error(), "unresolved authoritative cleanup") {
					t.Fatal("queued start missed the cleanup fence", err)
				}
				if _, err := st.GetLifecycleRequest(ctx, startID, actor.UserLogin); !errors.Is(err, sql.ErrNoRows) {
					t.Fatal("fenced start reached admission", err)
				}
			}
			if failed {
				if _, err := st.CleanupReceipt(ctx, id, actor.UserLogin); !errors.Is(err, sql.ErrNoRows) {
					t.Fatal("failed cleanup published receipt", err)
				}
				if _, err := os.Stat(i.RootFSPath); err != nil {
					t.Fatal("failure removed disk", err)
				}
				fence := st.CheckCleanupFence(ctx, i.ID)
				if fence == nil {
					t.Fatal("wrong cleanup fence", fence)
				}
			} else {
				proof, err := st.CleanupReceipt(ctx, id, actor.UserLogin)
				if err != nil || proof.Version != 5 || !proof.GatewaysAbsent {
					t.Fatal("missing gateway proof", proof, err)
				}
				if _, err := os.Stat(i.RootFSPath); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("disk retained", err)
				}
				if _, err := a.dispatch(ctx, actor, commandRequest{args: args}); err != nil {
					t.Fatal("receipt replay", err)
				}
			}
			a.syncManagedGatewaysBestEffort()
			assertGatewayClosed(t, target)
			assertGatewayClosed(t, targetPeer)
			if conn, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
				conn.Close()
				t.Fatal("deleted/fenced gateway reopened")
			}
			if late {
				assertGatewayClosed(t, lateGuest)
				assertGatewayClosed(t, latePeer)
			}
			assertGatewayTraffic(t, neighbor, neighborPeer)
			// Retry both a known preflight failure and interrupted execution.
			// Two simultaneous deliveries must converge on the exact same receipt.
			cold.Store(false)
			if failed {
				if err := st.InterruptLifecycleRequests(ctx); err != nil {
					t.Fatal(err)
				}
				a.provisioner.SetCleanup("different-backend", a.closeInstanceGateways)
				if _, err := a.provisioner.ReconcileInstance(ctx, i.Name); err == nil {
					t.Fatal("background recovery ignored backend binding")
				}
				a.provisioner.SetCleanup(a.backendID, a.closeInstanceGateways)
				if _, err := a.provisioner.ReconcileInstance(ctx, i.Name); err != nil {
					t.Fatal("background recovery of bound deletion", err)
				}
			}
			results := make(chan commandResult, 2)
			errors := make(chan error, 2)
			for range 2 {
				go func() {
					result, err := a.dispatch(ctx, actor, commandRequest{args: args})
					results <- result
					errors <- err
				}()
			}
			first, second := <-results, <-results
			if err := <-errors; err != nil {
				t.Fatal("retry", err)
			}
			if err := <-errors; err != nil {
				t.Fatal("duplicate", err)
			}
			if first.stdout == "" || first.stdout != second.stdout {
				t.Fatal("receipt changed on duplicate")
			}
			if _, err := os.Stat(filepath.Join(cfg.BackupsDir(), i.Name)); scenario == "backups" && err != nil {
				t.Fatal("backup directory lost", err)
			}
			if _, err := os.Stat(i.RootFSPath); !os.IsNotExist(err) {
				t.Fatal("disk retained", err)
			}
			assertGatewayTraffic(t, neighbor, neighborPeer)
			if scenario == "success" {
				// Reusing the name must neither transfer old receipt ownership
				// nor make its receipt inaccessible to the original owner.
				if err := st.DeleteInstance(ctx, i.Name); err != nil {
					t.Fatal(err)
				}
				replacement := serviceTestInstance(i.Name, model.StateStopped, time.Now().UTC())
				replacement.ID, replacement.CreatedByUser = uuid.NewString(), "new-owner"
				if err := st.CreateInstance(ctx, replacement); err != nil {
					t.Fatal(err)
				}
				if replay, err := a.dispatch(ctx, actor, commandRequest{args: args}); err != nil || replay.stdout != first.stdout {
					t.Fatal("stale delete did not replay the original receipt", replay, err)
				}
				if current, err := st.GetInstance(ctx, i.Name); err != nil || current.ID != replacement.ID || current.State != model.StateStopped {
					t.Fatal("stale delete changed the replacement", current, err)
				}
				if err := st.CheckCleanupFence(ctx, replacement.ID); err != nil {
					t.Fatal("stale delete fenced the replacement", err)
				}
				for _, login := range []string{i.CreatedByUser, "cleanup-admin", "new-owner", "unrelated"} {
					result, err := a.dispatch(ctx, model.Actor{UserLogin: login}, commandRequest{args: []string{"cleanup-receipt", "--instance", i.ID}})
					allowed := login == i.CreatedByUser || login == "cleanup-admin"
					if (err == nil) != allowed || allowed && result.stdout != first.stdout || !allowed && result.stdout != "" {
						t.Fatalf("wrong historical receipt access for %q: %v %+v", login, err, result)
					}
				}
				for _, id := range []string{replacement.ID, uuid.NewString(), "not-a-uuid"} {
					if result, err := a.dispatch(ctx, actor, commandRequest{args: []string{"cleanup-receipt", "--instance", id}}); err == nil || result.stdout != "" {
						t.Fatal("receipt returned for an undeleted or unknown instance", id, result, err)
					}
				}
			}
		})
	}
}

func connectGateway(t *testing.T, address, authority string, acknowledge bool) net.Conn {
	t.Helper()
	conn, err := net.DialTimeout("tcp", address, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", authority, authority); err != nil {
		t.Fatal(err)
	}
	if acknowledge {
		response, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodConnect})
		if err != nil || response.StatusCode != 200 {
			t.Fatalf("CONNECT: %v %v", response, err)
		}
	}
	return conn
}

func assertGatewayTraffic(t *testing.T, guest, peer net.Conn) {
	t.Helper()
	guest.SetDeadline(time.Now().Add(time.Second))
	peer.SetDeadline(time.Now().Add(time.Second))
	if _, err := io.WriteString(guest, "outbound"); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 8)
	if _, err := io.ReadFull(peer, buf); err != nil || string(buf) != "outbound" {
		t.Fatalf("outbound: %q %v", buf, err)
	}
	if _, err := io.WriteString(peer, "inbound!"); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(guest, buf); err != nil || string(buf) != "inbound!" {
		t.Fatalf("inbound: %q %v", buf, err)
	}
	guest.SetDeadline(time.Time{})
	peer.SetDeadline(time.Time{})
}

func assertGatewayClosed(t *testing.T, conn net.Conn) {
	t.Helper()
	if data := readGatewayUntilClose(t, conn); len(data) != 0 {
		t.Fatalf("gateway still forwards data: %q", data)
	}
}

func readGatewayUntilClose(t *testing.T, conn net.Conn) []byte {
	t.Helper()
	conn.SetReadDeadline(time.Now().Add(time.Second))
	data, err := io.ReadAll(conn)
	if err != nil {
		var timeout net.Error
		if errors.As(err, &timeout) && timeout.Timeout() {
			t.Fatal("gateway socket remained open")
		}
		// A reset or other terminal read error is a closed socket; return any
		// bytes already observed so the caller can reject them.
	}
	return data
}

func TestOrbNewAdmissionRefusalExitStatus(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	kernel, rootfs := filepath.Join(dir, "vmlinux"), filepath.Join(dir, "rootfs.img")
	for _, path := range []string{kernel, rootfs} {
		if err := os.WriteFile(path, []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	// Get through the pre-admission host checks without btrfs or losetup: the
	// base image is unattached, and the reflink probe gets a plain copy.
	requireBtrfs := storage.RequireBtrfs
	t.Cleanup(func() { storage.RequireBtrfs = requireBtrfs })
	storage.RequireBtrfs = storage.ValidatePath
	bin := t.TempDir()
	for name, script := range map[string]string{
		"losetup": "#!/bin/sh\nexit 0\n",
		"cp":      "#!/bin/sh\n[ \"$1\" = --reflink=always ] && shift\nexec /bin/cp \"$@\"\n",
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	cfg := loadServiceTestConfig(t, map[string]string{"SRV_BASE_KERNEL": kernel, "SRV_BASE_ROOTFS": rootfs})
	if err := os.MkdirAll(cfg.InstancesDir(), 0700); err != nil {
		t.Fatal(err)
	}
	st := newServiceTestStore(t)
	a := &App{store: st, backendID: "backend-one", cfg: cfg, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	var err error
	if a.provisioner, err = provision.New(cfg, a.log, st); err != nil {
		t.Fatal(err)
	}
	neighbor := serviceTestInstance("memory-reservation", model.StateProvisioning, time.Now().UTC())
	neighbor.MemoryMiB = 1 << 30 // Exceed real host RAM without allocating it.
	if err := st.CreateInstance(ctx, neighbor); err != nil {
		t.Fatal(err)
	}
	actor := model.Actor{UserLogin: "alice@example.com"}
	args := []string{"orb", "new", "refused-orb", "--ram", "1G"}
	result, err := a.dispatch(ctx, actor, commandRequest{args: args})
	if !errors.Is(err, provision.ErrCreateRejected) || result.exitCode != model.ExitCreateRejected {
		t.Fatalf("admission refusal: exit=%d err=%v", result.exitCode, err)
	}
	if _, found, err := st.FindInstance(ctx, "refused-orb"); err != nil || found {
		t.Fatal("refused create persisted an instance", found, err)
	}
	if _, err := os.Stat(filepath.Join(cfg.InstancesDir(), "refused-orb")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("refused create allocated an instance directory", err)
	}
	// Once admission passes, a later failure must keep the generic status:
	// the dispatcher treats only exit 3 as proof that nothing was allocated.
	if err := st.DeleteInstance(ctx, neighbor.Name); err != nil {
		t.Fatal(err)
	}
	result, err = a.dispatch(ctx, actor, commandRequest{args: args})
	if err == nil || errors.Is(err, provision.ErrCreateRejected) || result.exitCode != 1 {
		t.Fatalf("post-admission failure: exit=%d err=%v", result.exitCode, err)
	}
}
