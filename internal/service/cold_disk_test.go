package service

import (
	"bytes"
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
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"srv/internal/model"
	"srv/internal/provision"
	"srv/internal/storage"
	"srv/internal/vmrunner"
)

func TestColdRetentionEligibility(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name     string
		age      time.Duration
		state    string
		disabled bool
		busy     bool
		snapshot bool
		wantDue  bool
	}{
		{name: "old", age: 72 * time.Hour, state: model.StateStopped, wantDue: true},
		{name: "boundary", age: 48 * time.Hour, state: model.StateStopped, wantDue: true},
		{name: "not-yet", age: 48*time.Hour - time.Nanosecond, state: model.StateStopped},
		{name: "running", age: 72 * time.Hour, state: model.StateReady},
		{name: "disabled", age: 72 * time.Hour, state: model.StateStopped, disabled: true},
		{name: "busy", age: 72 * time.Hour, state: model.StateStopped, busy: true},
		{name: "snapshot", age: 72 * time.Hour, state: model.StateStopped, snapshot: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := loadServiceTestConfig(t, nil)
			cfg.ColdStorageHost = "storage.example"
			cfg.ColdStorageRetention = 48 * time.Hour
			if tc.disabled {
				cfg.ColdStorageRetention = 0
			}
			// An unavailable runner must surface an error for due disks only.
			cfg.VMRunnerSocketPath = filepath.Join(t.TempDir(), "absent.sock")
			st := newServiceTestStore(t)
			var logs bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&logs, nil))
			p, err := provision.New(cfg, logger, st)
			if err != nil {
				t.Fatal(err)
			}
			a := &App{cfg: cfg, store: st, log: logger, provisioner: p, snapshotOn: tc.snapshot}
			inst := serviceTestInstance("alpha", tc.state, now.Add(-tc.age))
			inst.UpdatedAt = now.Add(-tc.age)
			if err := st.CreateInstance(ctx, inst); err != nil {
				t.Fatal(err)
			}
			// Mutable metadata is not the retention clock.
			inst.UpdatedAt = now
			if err := st.UpdateInstance(ctx, inst); err != nil {
				t.Fatal(err)
			}
			if tc.busy {
				unlock := a.lockInstance(inst.Name)
				defer unlock()
			}
			a.offloadExpiredDisks(ctx, now)
			if got := strings.Contains(logs.String(), "cold retention offload failed"); got != tc.wantDue {
				t.Fatalf("due = %v, want %v; logs: %s", got, tc.wantDue, logs.String())
			}
			stored, err := st.GetInstance(ctx, inst.Name)
			if err != nil || !reflect.DeepEqual(stored, inst) {
				t.Fatalf("runner failure changed instance: %+v, %v", stored, err)
			}
		})
	}
}

func TestColdRetentionOffloadsAfterBoundCachePause(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cfg := loadServiceTestConfig(t, nil)
	cfg.ColdStorageHost, cfg.ColdStorageRetention = "storage.example", 48*time.Hour
	inst := serviceTestInstance("retained-orb", model.StateReady, time.Now().UTC().Add(-time.Hour))
	inst.ID, inst.Kind, inst.Image = uuid.NewString(), model.KindOrb, "amp-orb"
	disk := filepath.Join(cfg.InstancesDir(), inst.Name, "disk")
	inst.RootFSPath = filepath.Join(disk, "rootfs.img")
	if err := os.MkdirAll(disk, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(inst.RootFSPath, []byte("fixture disk"), 0600); err != nil {
		t.Fatal(err)
	}
	wantDisk := storage.SubvolumeIdentity{UUID: uuid.NewString(), ID: "256"}
	inspect := storage.InspectSubvolume
	t.Cleanup(func() { storage.InspectSubvolume = inspect })
	storage.InspectSubvolume = func(_ context.Context, path string) (storage.SubvolumeIdentity, error) {
		if path != disk {
			t.Errorf("inspected %s, want %s", path, disk)
		}
		return wantDisk, nil
	}
	dir, err := os.MkdirTemp("", "srv-retention-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	cfg.VMRunnerSocketPath = filepath.Join(dir, "runner.sock")
	cfg.NetHelperSocketPath, cfg.OutboundInterface = cfg.VMRunnerSocketPath, "fixture0"
	ln, err := net.Listen("unix", cfg.VMRunnerSocketPath)
	if err != nil {
		t.Fatal(err)
	}
	stops, offloads := make(chan vmrunner.StopRequest, 2), make(chan vmrunner.ColdRequest, 2)
	reached, release := make(chan struct{}, 1), make(chan struct{})
	hydrates := make(chan vmrunner.ColdRequest, 2)
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/vm/stop":
			var q vmrunner.StopRequest
			if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
				t.Error(err)
			}
			stops <- q
			w.WriteHeader(http.StatusNoContent)
		case "/network/cleanup-v2":
			io.WriteString(w, "{}")
		case "/vm/cold-disk-v1":
			var q vmrunner.ColdRequest
			if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
				t.Error(err)
			}
			if q.Action == "offload" {
				reached <- struct{}{}
				select {
				case <-release:
				case <-ctx.Done():
					return
				}
				offloads <- q
			}
			if q.Action == "hydrate" {
				hydrates <- q
				// Leave the disk cold: start must not proceed to network or VM setup.
			}
			phase := "hot"
			if len(offloads) != 0 {
				phase = "cold"
			}
			_ = json.NewEncoder(w).Encode(vmrunner.ColdStatus{Phase: phase})
		default:
			t.Errorf("unexpected runner request %s", r.URL.Path)
			http.Error(w, "unexpected runner request", http.StatusBadRequest)
		}
	})}
	go server.Serve(ln)
	t.Cleanup(func() { _ = server.Close() })
	st := newServiceTestStore(t)
	if err := st.CreateInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	a := &App{cfg: cfg, store: st, backendID: "backend-one", log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	a.provisioner, err = provision.New(cfg, a.log, st)
	if err != nil {
		t.Fatal(err)
	}
	id, actor := uuid.NewString(), model.Actor{UserLogin: inst.CreatedByUser}
	args := []string{"stop", inst.Name, "--cache-state", "--expect", id, inst.ID, inst.CreatedAt.Format(time.RFC3339Nano), a.backendID, inst.Image}
	if _, err := a.cmdStop(ctx, actor, args, outputFormatJSON); err != nil {
		t.Fatal(err)
	}
	if len(stops) != 1 {
		t.Fatalf("got %d runner stops, want one", len(stops))
	}
	if q := <-stops; !q.CacheState || q.SaveState || q.InstanceID != inst.ID {
		t.Fatalf("unexpected stop: %+v", q)
	}
	if receipt, err := st.GetLifecycleRequest(ctx, id, actor.UserLogin); err != nil || receipt.Phase != "done" {
		t.Fatalf("bound stop receipt: %+v, %v", receipt, err)
	}
	since, err := st.StoppedSince(ctx, inst.ID)
	if err != nil || since.IsZero() {
		t.Fatalf("missing stop time: %v, %v", since, err)
	}
	due := since.Add(cfg.ColdStorageRetention)
	a.offloadExpiredDisks(ctx, due.Add(-time.Nanosecond))
	if len(offloads) != 0 {
		t.Fatal("disk offloaded before retention expired")
	}
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		a.offloadExpiredDisks(ctx, due)
	}()
	select {
	case <-reached:
	case <-finished:
		t.Fatal("retention did not reach offload")
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	start := queueBoundStart(t, ctx, a, inst, uuid.NewString())
	close(release)
	<-finished
	if err := <-start; err == nil || !strings.Contains(err.Error(), "hydration did not produce a hot disk") {
		t.Fatal("queued start did not respect the newly cold disk", err)
	}
	if len(hydrates) != 1 || (<-hydrates).InstanceID != inst.ID {
		t.Fatal("expected one hydration attempt for the offloaded instance")
	}
	if current, err := st.GetInstance(ctx, inst.Name); err != nil || current.State != model.StateStopped || current.FirecrackerPID != 0 {
		t.Fatal("failed hydration did not preserve stopped state", current, err)
	}
	if len(offloads) != 1 {
		t.Fatalf("got %d offloads at the deadline, want one", len(offloads))
	}
	a.offloadExpiredDisks(ctx, due.Add(time.Minute))
	if len(offloads) != 1 {
		t.Fatalf("got %d offloads, want one", len(offloads))
	}
	if q := <-offloads; q.Name != inst.Name || q.InstanceID != inst.ID || q.ExpectedDisk != wantDisk {
		t.Fatalf("offload used the wrong disk identity: %+v", q)
	}
}

// Keep the real vmrunner.Client transport and its strict wire validation;
// only the privileged runner is replaced. No journal means hot, not proof
// that the caller's local rootfs exists.
func serviceTestHotColdDiskSocket(t *testing.T) string {
	t.Helper()
	return serviceTestColdRunner(t, func(w http.ResponseWriter, r *http.Request) {
		var q vmrunner.ColdRequest
		if r.URL.Path != "/vm/cold-disk-v1" || json.NewDecoder(r.Body).Decode(&q) != nil || q.Action != "status" || q.Name == "" || q.InstanceID == "" {
			t.Errorf("unexpected runner request: %s %+v", r.URL.Path, q)
			http.Error(w, "unexpected runner request", http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(vmrunner.ColdStatus{Phase: "hot", Remote: false, JournalPresent: false})
	})
}

func serviceTestColdRunner(t *testing.T, handler http.HandlerFunc) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "srv-cold-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "runner.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: handler}
	done := make(chan struct{})
	go func() { defer close(done); _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close(); <-done })
	return socket
}

func TestBoundStartQueuedBehindMigrationPrepare(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cfg := loadServiceTestConfig(t, nil)
	st := newServiceTestStore(t)
	i := serviceTestInstance("source", model.StateStopped, time.Now().UTC())
	i.ID, i.Kind, i.Image = uuid.NewString(), model.KindOrb, "amp-orb"
	i.RootFSPath = filepath.Join(cfg.InstancesDir(), i.Name, "disk", "rootfs.img")
	if err := os.MkdirAll(filepath.Dir(i.RootFSPath), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(i.RootFSPath, []byte("source"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateInstance(ctx, i); err != nil {
		t.Fatal(err)
	}
	reached, release := make(chan struct{}, 1), make(chan struct{})
	cfg.VMRunnerSocketPath = serviceTestColdRunner(t, func(w http.ResponseWriter, r *http.Request) {
		var q vmrunner.ColdRequest
		if r.URL.Path != "/vm/cold-disk-v1" || json.NewDecoder(r.Body).Decode(&q) != nil || q.Action != "status" || q.InstanceID != i.ID {
			t.Errorf("unexpected runner request: %s %+v", r.URL.Path, q)
			http.Error(w, "unexpected runner request", http.StatusBadRequest)
			return
		}
		reached <- struct{}{}
		select {
		case <-release:
			_ = json.NewEncoder(w).Encode(vmrunner.ColdStatus{Phase: "hot"})
		case <-ctx.Done():
		}
	})
	a := &App{cfg: cfg, store: st, backendID: "backend", log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	var err error
	a.provisioner, err = provision.New(cfg, a.log, st)
	if err != nil {
		t.Fatal(err)
	}
	prepared := make(chan error, 1)
	go func() {
		args := []string{"migration", "prepare", i.Name, "target", "migration-token"}
		_, err := a.dispatch(ctx, model.Actor{UserLogin: i.CreatedByUser}, commandRequest{args: args, format: outputFormatJSON})
		prepared <- err
	}()
	select {
	case <-reached:
	case err := <-prepared:
		t.Fatal("prepare did not reach disk inspection", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	id := uuid.NewString()
	start := queueBoundStart(t, ctx, a, i, id)
	close(release)
	if err := <-prepared; err != nil {
		t.Fatal(err)
	}
	if err := <-start; err == nil || !strings.Contains(err.Error(), "migration excludes bound orb operations") {
		t.Fatal("queued start missed the migration fence", err)
	}
	if _, err := st.GetLifecycleRequest(ctx, id, i.CreatedByUser); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("fenced start reached admission", err)
	}
	if m, err := st.GetMigration(ctx, i.ID); err != nil || m.Phase != "prepared" || m.Token != "migration-token" || m.WasRunning {
		t.Fatal("unexpected migration", m, err)
	}
}

func TestColdDiskMutationsFailClosedWithoutRunner(t *testing.T) {
	for _, args := range [][]string{
		{"resize", "alpha", "--cpus", "4"},
		{"fsck", "alpha"},
		{"migration", "prepare", "alpha", "destination", "token"},
	} {
		t.Run(args[0], func(t *testing.T) {
			ctx := context.Background()
			cfg := loadServiceTestConfig(t, nil)
			cfg.VMRunnerSocketPath = filepath.Join(t.TempDir(), "absent.sock")
			st := newServiceTestStore(t)
			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			p, err := provision.New(cfg, logger, st)
			if err != nil {
				t.Fatal(err)
			}
			a := &App{cfg: cfg, store: st, log: logger, provisioner: p}
			inst := serviceTestInstance("alpha", model.StateStopped, time.Now().UTC())
			inst.RootFSPath = filepath.Join(t.TempDir(), "rootfs.img")
			if err := os.WriteFile(inst.RootFSPath, []byte("rootfs"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := st.CreateInstance(ctx, inst); err != nil {
				t.Fatal(err)
			}
			before, err := st.GetInstance(ctx, inst.Name)
			if err != nil {
				t.Fatal(err)
			}
			result, err := a.dispatch(ctx, model.Actor{UserLogin: inst.CreatedByUser}, commandRequest{args: args})
			if err == nil || !strings.Contains(err.Error(), "call vm runner") || result.exitCode == 0 {
				t.Fatalf("unavailable authoritative runner must reject mutation: %+v %v", result, err)
			}
			after, err := st.GetInstance(ctx, inst.Name)
			if err != nil || !reflect.DeepEqual(before, after) {
				t.Fatalf("failed mutation changed instance: before=%+v after=%+v err=%v", before, after, err)
			}
			data, err := os.ReadFile(inst.RootFSPath)
			if err != nil || string(data) != "rootfs" {
				t.Fatalf("failed mutation changed rootfs: %q %v", data, err)
			}
		})
	}
}

func TestSnapshotRejectsAllColdMarkers(t *testing.T) {
	for _, marker := range []string{`{"phase":"hot","remote":true}`, `{"phase":"cold","remote":true}`, "invalid"} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "cold-disk.json"), []byte(marker), 0600); err != nil {
			t.Fatal(err)
		}
		_, err := snapshotDiskImage(dir, true, func(string) (bool, error) { t.Fatal("must reject before probing disk"); return false, nil })
		if err == nil || !strings.Contains(err.Error(), "cold disk marker") {
			t.Fatalf("marker %s: %v", marker, err)
		}
	}
}
