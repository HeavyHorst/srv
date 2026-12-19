package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"srv/internal/model"
	"srv/internal/provision"
	"srv/internal/store"
	"srv/internal/vmrunner"
)

type cacheStopReconcileFixture struct {
	a            *App
	st           *store.Store
	i            model.Instance
	id           string
	actor        model.Actor
	guestExited  atomic.Bool
	proven       atomic.Bool
	blockProof   atomic.Bool
	proofStarted chan struct{}
	stops        atomic.Int32
	unexpected   atomic.Int32
}

// The fixture's first bound stop fails as if the guest outlived the runner's
// wait. Later stops succeed only while proven is set.
func newCacheStopReconcileFixture(t *testing.T, ctx context.Context) *cacheStopReconcileFixture {
	cfg := loadServiceTestConfig(t, nil)
	f := &cacheStopReconcileFixture{id: uuid.NewString(), proofStarted: make(chan struct{})}
	f.proven.Store(true)
	dir, err := os.MkdirTemp("", "srv-stop-reconcile-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	st, err := store.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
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
	id := f.id
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/vm/start-result":
			if f.guestExited.Load() {
				_ = json.NewEncoder(w).Encode(vmrunner.StartResponse{Outcome: vmrunner.StartAbsent})
				return
			}
			_ = json.NewEncoder(w).Encode(vmrunner.StartResponse{Outcome: vmrunner.StartRunning, PID: os.Getpid()})
		case "/vm/cache-stop-v1":
			var q vmrunner.StopRequest
			if err := json.NewDecoder(r.Body).Decode(&q); err != nil || q.CacheStopID != id || q.RequestID != i.StartRequestID || q.InstanceID != i.ID {
				f.unexpected.Add(1)
			}
			if f.stops.Add(1) == 1 {
				http.Error(w, "process did not exit before timeout", http.StatusInternalServerError)
				return
			}
			if f.blockProof.Load() {
				close(f.proofStarted)
				select {
				case <-r.Context().Done():
				case <-ctx.Done():
				}
				return
			}
			if !f.proven.Load() {
				http.Error(w, "runtime closed without proof of this cache stop", http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case "/network/cleanup-v2":
			w.WriteHeader(http.StatusNoContent)
		default:
			f.unexpected.Add(1)
			http.Error(w, "unexpected helper request", http.StatusBadRequest)
		}
	})}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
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
	f.a, f.st, f.i, f.actor = a, st, i, actor
	return f
}

func TestPreCopyRejectsExitedGuestBeforeFence(t *testing.T) {
	ctx := t.Context()
	f := newCacheStopReconcileFixture(t, ctx)
	i := serviceTestInstance("demo", model.StateReady, time.Now().UTC())
	i.ID, i.Kind = uuid.NewString(), model.KindVM
	i.StartRequestID, i.StartBootID, i.FirecrackerPID = uuid.NewString(), uuid.NewString(), os.Getpid()
	if err := f.st.CreateInstance(ctx, i); err != nil {
		t.Fatal(err)
	}
	f.guestExited.Store(true)
	args := []string{"migration", "prepare", i.Name, "target", uuid.NewString(), "--expect", i.ID, "--expect-start", i.StartRequestID}
	if _, err := f.a.cmdMigration(ctx, f.actor, args, ""); err == nil || !strings.Contains(err.Error(), "VM stopped or restarted") {
		t.Fatalf("prepare: %v", err)
	}
	if m, err := f.st.GetMigration(ctx, i.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("unexpected migration: %+v, %v", m, err)
	}
}

func TestReconcileCancelsBlockedCacheStopProof(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	f := newCacheStopReconcileFixture(t, ctx)
	f.guestExited.Store(true)
	f.blockProof.Store(true)
	sweep, stop := context.WithCancel(ctx)
	defer stop()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.a.reconcileInstances(sweep)
	}()
	select {
	case <-f.proofStarted:
	case <-ctx.Done():
		t.Fatal("proof request never reached runner")
	}
	stop()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("runner proof ignored sweep cancellation")
	}
	if r, err := f.st.GetLifecycleRequest(ctx, f.id, f.actor.UserLogin); err != nil || r.Phase != "executing" {
		t.Fatalf("cancelled proof changed receipt: %+v %v", r, err)
	}
	f.blockProof.Store(false)
	f.a.reconcileInstances(ctx)
	if r, err := f.st.GetLifecycleRequest(ctx, f.id, f.actor.UserLogin); err != nil || r.Phase != "done" {
		t.Fatalf("next sweep could not finish stop: %+v %v", r, err)
	}
}

func TestReconcileFinishesCacheStopAfterSlowGuestExits(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	f := newCacheStopReconcileFixture(t, ctx)
	a, st, i, id, actor := f.a, f.st, f.i, f.id, f.actor
	stops, unexpected := &f.stops, &f.unexpected

	a.reconcileInstances(ctx)
	if got := stops.Load(); got != 1 {
		t.Fatalf("reconciliation stopped a VM the runner still reports running: %d stop calls", got)
	}
	if r, err := st.GetLifecycleRequest(ctx, id, actor.UserLogin); err != nil || r.Phase != "executing" {
		t.Fatalf("pause receipt before guest exit: %+v %v", r, err)
	}

	f.guestExited.Store(true)
	a.reconcileInstances(ctx)
	inst, err := st.GetInstance(ctx, i.Name)
	if err != nil || inst.State != model.StateStopped || inst.FirecrackerPID != 0 {
		t.Fatalf("instance after guest exit and reconciliation: state=%s pid=%d err=%v", inst.State, inst.FirecrackerPID, err)
	}
	if r, err := st.GetLifecycleRequest(ctx, id, actor.UserLogin); err != nil || r.Phase != "done" {
		t.Fatalf("pause receipt after reconciliation: %+v %v", r, err)
	}
	if stops.Load() != 2 || unexpected.Load() != 0 {
		t.Fatalf("want one stop and one proof check, no foreign runner calls: stops=%d unexpected=%d", stops.Load(), unexpected.Load())
	}
}

func TestReconcileLeavesUnprovableCacheStopUntouched(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	f := newCacheStopReconcileFixture(t, ctx)
	f.guestExited.Store(true)
	f.proven.Store(false)
	before, err := f.st.GetInstance(ctx, f.i.Name)
	if err != nil {
		t.Fatal(err)
	}
	events, err := f.st.ListEvents(ctx, f.i.ID, 1000)
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		f.a.reconcileInstances(ctx)
	}
	after, err := f.st.GetInstance(ctx, f.i.Name)
	if err != nil || after.State != model.StateStopping || !after.UpdatedAt.Equal(before.UpdatedAt) {
		t.Fatalf("unprovable stop changed the instance: before=%s %s after=%s %s err=%v", before.State, before.UpdatedAt, after.State, after.UpdatedAt, err)
	}
	if got, err := f.st.ListEvents(ctx, f.i.ID, 1000); err != nil || len(got) != len(events) {
		t.Fatalf("unprovable stop added events on each pass: %d -> %d, %v", len(events), len(got), err)
	}
	if r, err := f.st.GetLifecycleRequest(ctx, f.id, f.actor.UserLogin); err != nil || r.Phase != "executing" {
		t.Fatalf("unprovable stop changed the pause receipt: %+v %v", r, err)
	}
}
