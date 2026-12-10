package service

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"srv/internal/model"
	"srv/internal/provision"
	"srv/internal/store"
	"srv/internal/vmrunner"
)

func TestReconcileFinishesCacheStopAfterSlowGuestExits(t *testing.T) {
	cfg := loadServiceTestConfig(t, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	dir, err := os.MkdirTemp("", "srv-stop-reconcile-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	st, err := store.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	i := serviceTestInstance("orb", model.StateReady, time.Now().UTC())
	i.ID, i.Kind, i.Image = uuid.NewString(), model.KindOrb, "amp-orb"
	i.StartRequestID, i.StartBootID, i.FirecrackerPID = uuid.NewString(), uuid.NewString(), os.Getpid()
	if err := st.CreateInstance(ctx, i); err != nil {
		t.Fatal(err)
	}
	cfg.VMRunnerSocketPath = filepath.Join(dir, "runner.sock")
	cfg.NetHelperSocketPath, cfg.OutboundInterface = cfg.VMRunnerSocketPath, "fixture0"
	ln, err := net.Listen("unix", cfg.VMRunnerSocketPath)
	if err != nil {
		t.Fatal(err)
	}
	id := uuid.NewString()
	var guestExited atomic.Bool
	var stops, unexpected atomic.Int32
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/vm/start-result":
			if guestExited.Load() {
				_ = json.NewEncoder(w).Encode(vmrunner.StartResponse{Outcome: vmrunner.StartAbsent})
				return
			}
			_ = json.NewEncoder(w).Encode(vmrunner.StartResponse{Outcome: vmrunner.StartRunning, PID: os.Getpid()})
		case "/vm/cache-stop-v1":
			var q vmrunner.StopRequest
			if err := json.NewDecoder(r.Body).Decode(&q); err != nil || q.CacheStopID != id || q.RequestID != i.StartRequestID || q.InstanceID != i.ID {
				unexpected.Add(1)
			}
			if stops.Add(1) == 1 {
				http.Error(w, "process did not exit before timeout", http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case "/network/cleanup-v2":
			w.WriteHeader(http.StatusNoContent)
		default:
			unexpected.Add(1)
			http.Error(w, "unexpected helper request", http.StatusBadRequest)
		}
	})}
	go srv.Serve(ln)
	defer srv.Close()
	a := &App{cfg: cfg, store: st, backendID: "backend", log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	a.provisioner, err = provision.New(cfg, a.log, st)
	if err != nil {
		t.Fatal(err)
	}
	a.provisioner.SetCleanup(a.backendID, a.closeInstanceGateways)
	actor := model.Actor{UserLogin: i.CreatedByUser}
	binding := []string{"--expect", id, i.ID, i.CreatedAt.Format(time.RFC3339Nano), a.backendID, i.Image}
	if _, err := a.dispatch(ctx, actor, commandRequest{args: append([]string{"stop", i.Name, "--cache-state"}, binding...)}); err == nil {
		t.Fatal("stop succeeded although the guest outlived the runner's wait")
	}

	a.reconcileInstances(ctx)
	if got := stops.Load(); got != 1 {
		t.Fatalf("reconciliation stopped a VM the runner still reports running: %d stop calls", got)
	}
	if r, err := st.GetLifecycleRequest(ctx, id, actor.UserLogin); err != nil || r.Phase != "executing" {
		t.Fatalf("pause receipt before guest exit: %+v %v", r, err)
	}

	guestExited.Store(true)
	a.reconcileInstances(ctx)
	inst, err := st.GetInstance(ctx, i.Name)
	if err != nil || inst.State != model.StateStopped || inst.FirecrackerPID != 0 {
		t.Fatalf("instance after guest exit and reconciliation: state=%s pid=%d err=%v", inst.State, inst.FirecrackerPID, err)
	}
	if r, err := st.GetLifecycleRequest(ctx, id, actor.UserLogin); err != nil || r.Phase != "done" {
		t.Fatalf("pause receipt after reconciliation: %+v %v", r, err)
	}
	if stops.Load() != 2 || unexpected.Load() != 0 {
		t.Fatalf("want one bound retry and no foreign runner calls: stops=%d unexpected=%d", stops.Load(), unexpected.Load())
	}
}
