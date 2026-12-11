package service

import (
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
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"hegel.dev/go/hegel"
	"srv/internal/model"
	"srv/internal/provision"
	"srv/internal/store"
	"srv/internal/vmrunner"
	"srv/test/lifecycle"
)

func waitInstanceRefs(ctx context.Context, a *App, name string, want int) error {
	for {
		a.lockMu.Lock()
		refs := 0
		if entry := a.locks[name]; entry != nil {
			refs = entry.refs
		}
		a.lockMu.Unlock()
		if refs == want {
			return nil
		}
		if ctx.Err() != nil {
			return fmt.Errorf("waiting for %d lock references for %s, got %d: %w", want, name, refs, ctx.Err())
		}
		runtime.Gosched()
	}
}

func queueBoundStart(t *testing.T, ctx context.Context, a *App, i model.Instance, id string) <-chan error {
	t.Helper()
	args := []string{"start", i.Name, "--expect", id, i.ID, i.CreatedAt.Format(time.RFC3339Nano), a.backendID, i.Image}
	done := make(chan error, 1)
	go func() {
		_, err := a.dispatch(ctx, model.Actor{UserLogin: i.CreatedByUser}, commandRequest{args: args, format: outputFormatJSON})
		done <- err
	}()
	if err := waitInstanceRefs(ctx, a, i.Name, 2); err != nil {
		t.Fatal(err)
	}
	return done
}

func TestConcurrentCacheStopLifecycle(t *testing.T) {
	cfg := loadServiceTestConfig(t, nil)
	limit, opts := lifecycle.Profile(t, 20, 4, 10)
	hegel.Test(t, func(ht *hegel.T) {
		// Requests contend while the original command holds the instance lock
		// inside the runner RPC. The order after release need not be FIFO:
		// every competing mutation must be refused while the stop is unresolved.
		commands := hegel.Draw(ht, hegel.Lists(hegel.SampledFrom([]string{"inspect", "stop", "delete", "migration", "foreign-resume"})).MinSize(1).MaxSize(limit))
		retries := hegel.Draw(ht, hegel.Integers(1, limit))
		ht.Event(fmt.Sprintf("queued-retries/%d", retries))
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		dir, err := os.MkdirTemp("", "srv-pause-race-")
		if err != nil {
			ht.Fatal(err)
		}
		defer os.RemoveAll(dir)
		st, err := store.Open(filepath.Join(dir, "state.db"))
		if err != nil {
			ht.Fatal(err)
		}
		defer st.Close()
		i := serviceTestInstance("orb", model.StateReady, time.Now().UTC())
		i.ID, i.Kind, i.Image = uuid.NewString(), model.KindOrb, "amp-orb"
		i.StartRequestID, i.StartBootID, i.FirecrackerPID = uuid.NewString(), uuid.NewString(), os.Getpid()
		if err := st.CreateInstance(ctx, i); err != nil {
			ht.Fatal(err)
		}
		cfg := cfg
		cfg.VMRunnerSocketPath = filepath.Join(dir, "runner.sock")
		cfg.NetHelperSocketPath, cfg.OutboundInterface = cfg.VMRunnerSocketPath, "fixture0"
		ln, err := net.Listen("unix", cfg.VMRunnerSocketPath)
		if err != nil {
			ht.Fatal(err)
		}
		var stops, unexpected atomic.Int32
		reached, release := make(chan struct{}), make(chan struct{})
		retryReached, retryRelease := make(chan struct{}), make(chan struct{})
		id := uuid.NewString()
		srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/vm/start-result":
				_ = json.NewEncoder(w).Encode(vmrunner.StartResponse{Outcome: vmrunner.StartRunning, PID: os.Getpid()})
			case "/vm/cache-stop-v1":
				var q vmrunner.StopRequest
				if err := json.NewDecoder(r.Body).Decode(&q); err != nil || q.CacheStopID != id || q.RequestID != i.StartRequestID || q.HostBootID != i.StartBootID || q.InstanceID != i.ID {
					unexpected.Add(1)
				}
				switch stops.Add(1) {
				case 1:
					close(reached)
					select {
					case <-release:
					case <-ctx.Done():
					}
					http.Error(w, "shutdown failed", http.StatusInternalServerError)
					return
				case 2:
					close(retryReached)
					select {
					case <-retryRelease:
					case <-ctx.Done():
					}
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
			ht.Fatal(err)
		}
		a.provisioner.SetCleanup(a.backendID, a.closeInstanceGateways)
		actor := model.Actor{UserLogin: i.CreatedByUser}
		binding := []string{"--expect", id, i.ID, i.CreatedAt.Format(time.RFC3339Nano), a.backendID, i.Image}
		var workers sync.WaitGroup
		defer func() { cancel(); workers.Wait() }()
		run := func(args ...string) <-chan error {
			done := make(chan error, 1)
			workers.Add(1)
			go func() {
				defer workers.Done()
				result, err := a.dispatch(ctx, actor, commandRequest{args: args, format: outputFormatJSON})
				if args[0] == "inspect" && err == nil {
					var info struct{ Instance model.Instance }
					if json.Unmarshal([]byte(result.stdout), &info) != nil || info.Instance.ID != i.ID || info.Instance.State != model.StateStopping {
						err = fmt.Errorf("inspect lost pending stop state: %s", result.stdout)
					}
				}
				done <- err
			}()
			return done
		}
		stop := run(append([]string{"stop", i.Name, "--cache-state"}, binding...)...)
		select {
		case <-reached:
		case err := <-stop:
			ht.Fatal("stop did not reach the runner", err)
		case <-ctx.Done():
			ht.Fatal(ctx.Err())
		}
		waiters := make([]<-chan error, 0, len(commands))
		foreignID := uuid.NewString()
		for _, cmd := range commands {
			ht.Event("contender/" + cmd)
			switch cmd {
			case "foreign-resume":
				waiters = append(waiters, run("stop", i.Name, "--resume-cache-stop", "--expect", foreignID, i.ID, binding[3], a.backendID, i.Image))
			case "migration":
				waiters = append(waiters, run("migration", "prepare", i.Name, "target", "migration-token"))
			default:
				waiters = append(waiters, run(cmd, i.Name))
			}
		}
		if err := waitInstanceRefs(ctx, a, i.Name, len(commands)+1); err != nil {
			ht.Fatal(commands, err)
		}
		close(release)
		if err := <-stop; err == nil {
			ht.Fatal("initial stop unexpectedly succeeded")
		}
		for n, done := range waiters {
			err := <-done
			switch commands[n] {
			case "inspect":
				if err != nil {
					ht.Fatal(err)
				}
			case "foreign-resume":
				if !errors.Is(err, sql.ErrNoRows) {
					ht.Fatal("unexpected foreign resume result", err)
				}
			default:
				if err == nil || !strings.Contains(err.Error(), "original cache stop") {
					ht.Fatalf("unexpected outcome for %s: %v", commands[n], err)
				}
			}
		}
		if err := st.CheckCleanupFence(ctx, i.ID); err != nil {
			ht.Fatal("delete fenced the original stop", err)
		}
		if m, err := st.GetMigration(ctx, i.ID); !errors.Is(err, sql.ErrNoRows) {
			ht.Fatal("migration fenced the original stop", m, err)
		}
		if start, boot, err := st.OrbCacheStopAttempt(ctx, id); err != nil || start != i.StartRequestID || boot != i.StartBootID {
			ht.Fatal("pending stop binding changed", start, boot, err)
		}
		if current, err := st.GetInstance(ctx, i.Name); err != nil || current.ID != i.ID || current.State != model.StateStopping || current.FirecrackerPID != i.FirecrackerPID || current.StartRequestID != i.StartRequestID || current.StartBootID != i.StartBootID {
			ht.Fatal("contenders changed the pending instance", current, err)
		}
		resume := append([]string{"stop", i.Name, "--resume-cache-stop"}, binding...)
		a1 := run(resume...)
		select {
		case <-retryReached:
		case err := <-a1:
			ht.Fatal("original retry did not reach the runner", err)
		case <-ctx.Done():
			ht.Fatal(ctx.Err())
		}
		duplicates := make([]<-chan error, retries)
		for n := range duplicates {
			duplicates[n] = run(resume...)
		}
		if err := waitInstanceRefs(ctx, a, i.Name, retries+1); err != nil {
			ht.Fatal(err)
		}
		close(retryRelease)
		if err := <-a1; err != nil {
			ht.Fatal("original retry failed", err)
		}
		for _, done := range duplicates {
			if err := <-done; err == nil || !strings.Contains(err.Error(), "no matching executing stop") {
				ht.Fatal("unexpected duplicate retry result", err)
			}
		}
		if stops.Load() != 2 || unexpected.Load() != 0 {
			ht.Fatal("expected exactly one successful retry and no foreign RPC", stops.Load(), unexpected.Load())
		}
		if receipt, err := st.GetLifecycleRequest(ctx, id, actor.UserLogin); err != nil || receipt.Phase != "done" {
			ht.Fatal("original stop did not finish", receipt, err)
		}
		if current, err := st.GetInstance(ctx, i.Name); err != nil || current.ID != i.ID || current.State != model.StateStopped || current.FirecrackerPID != 0 || current.StartRequestID != i.StartRequestID || current.StartBootID != i.StartBootID {
			ht.Fatal("stop receipt does not match final instance state", current, err)
		}
	}, opts...)
}
