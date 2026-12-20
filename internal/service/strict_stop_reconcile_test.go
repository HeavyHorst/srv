package service

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"srv/internal/model"
	"srv/internal/provision"
	"srv/internal/store"
	"srv/internal/vmrunner"
)

func TestStrictStopSweep(t *testing.T) {
	for _, scenario := range []string{"preflight-rejected", "lost-response-running", "lost-response-exited"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			cfg := loadServiceTestConfig(t, nil)
			inst := serviceTestInstance("strict", model.StateReady, time.Now().UTC())
			inst.StartRequestID, inst.StartBootID, inst.FirecrackerPID = "start-attempt", "host-boot", os.Getpid()
			var strict, plain atomic.Int32
			cfg.VMRunnerSocketPath = serviceTestColdRunner(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/vm/start-result":
					result := vmrunner.StartResponse{Outcome: vmrunner.StartRunning, PID: os.Getpid()}
					if scenario == "lost-response-exited" && strict.Load() > 0 {
						result = vmrunner.StartResponse{Outcome: vmrunner.StartAbsent}
					}
					_ = json.NewEncoder(w).Encode(result)
				case "/vm/stop-state-v1":
					var req vmrunner.StopRequest
					pid := inst.FirecrackerPID
					if scenario == "lost-response-exited" && strict.Load() > 0 {
						pid = 0
					}
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Name != inst.Name || req.PID != pid || !req.SaveState || req.CacheState || req.InstanceID != inst.ID || req.RequestID != inst.StartRequestID || req.HostBootID != inst.StartBootID {
						t.Errorf("wrong save request: %+v, %v", req, err)
					}
					n := strict.Add(1)
					if scenario == "preflight-rejected" {
						http.Error(w, "unsupported RAM layout", http.StatusInternalServerError)
						return
					}
					if n == 1 {
						panic(http.ErrAbortHandler) // Drop the connection before sending a response.
					}
					w.WriteHeader(http.StatusNoContent)
				case "/vm/stop":
					plain.Add(1)
					w.WriteHeader(http.StatusNoContent)
				case "/network/cleanup-v2":
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Errorf("unexpected request: %s", r.URL.Path)
				}
			})
			cfg.NetHelperSocketPath = cfg.VMRunnerSocketPath
			db := filepath.Join(t.TempDir(), "state.db")
			open := func() *App {
				st, err := store.Open(db)
				if err != nil {
					t.Fatal(err)
				}
				a := &App{cfg: cfg, store: st, log: slog.Default()}
				a.provisioner, err = provision.New(cfg, a.log, st)
				if err != nil {
					t.Fatal(err)
				}
				return a
			}
			a := open()
			if err := a.store.CreateInstance(ctx, inst); err != nil {
				t.Fatal(err)
			}
			if _, err := a.provisioner.StopWithOptions(ctx, inst.Name, provision.StopOptions{SaveState: true}); err == nil || strict.Load() != 1 {
				t.Fatalf("expected failed strict stop, requests=%d err=%v", strict.Load(), err)
			}
			if err := a.store.Close(); err != nil {
				t.Fatal(err)
			}
			a = open()
			defer a.store.Close()
			if err := a.provisioner.RestoreInstance(ctx, inst.Name); err != nil {
				t.Fatal(err)
			}
			a.reconcileInstances(ctx)
			if plain.Load() != 0 || strict.Load() != 2 {
				t.Fatalf("after sweep: %d strict stops, %d plain", strict.Load(), plain.Load())
			}
			got, err := a.store.GetInstance(ctx, inst.Name)
			if scenario == "preflight-rejected" {
				if err != nil || got.State != model.StateStopping || !got.StopSaveState || got.FirecrackerPID != inst.FirecrackerPID {
					t.Fatalf("rejected save: %+v, %v", got, err)
				}
				actor := model.Actor{UserLogin: inst.CreatedByUser}
				if _, err := a.cmdRestart(ctx, actor, []string{"restart", inst.Name}, outputFormatJSON); err == nil || !strings.Contains(err.Error(), "pending RAM save") || plain.Load() != 0 {
					t.Fatalf("restart during save: %d plain stops, %v", plain.Load(), err)
				}
				got, err = a.provisioner.Stop(ctx, inst.Name)
				if plain.Load() != 1 {
					t.Fatalf("explicit stop: %d plain stops, %v", plain.Load(), err)
				}
			}
			if err != nil || got.State != model.StateStopped || got.StopSaveState || got.FirecrackerPID != 0 {
				t.Fatalf("stop completion: %+v, %v", got, err)
			}
		})
	}
}
