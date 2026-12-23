package service

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"srv/internal/model"
	"srv/internal/nethelper"
	"srv/internal/provision"
	"srv/internal/vmrunner"
)

func TestFinishHARejoinStopGuards(t *testing.T) {
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		t.Fatal(err)
	}
	for _, scenario := range []string{"normal boot", "same boot", "missing attempt", "missing boot", "strict save", "deleting", "orb"} {
		t.Run(scenario, func(t *testing.T) {
			a := &App{haMaintenance: scenario != "normal boot"} // No RPC allowed.
			i := serviceTestInstance("returning", model.StateStopping, time.Now())
			i.StartBootID, i.StartRequestID = uuid.NewString(), uuid.NewString()
			switch scenario {
			case "same boot":
				i.StartBootID = strings.TrimSpace(string(boot))
			case "missing attempt":
				i.StartRequestID = ""
			case "missing boot":
				i.StartBootID = ""
			case "strict save":
				i.StopSaveState = true
			case "deleting":
				i.State = model.StateDeleting
			case "orb":
				i.Kind = model.KindOrb
			}
			if _, err := a.finishHARejoinStop(t.Context(), i); err == nil {
				t.Fatal("unexpected recovery")
			}
		})
	}
}

func TestFinishHARejoinStop(t *testing.T) {
	for _, scenario := range []string{"absent", "pid cleared", "running", "unknown", "receipt error", "cleanup retry", "changed boot", "changed intent"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			st := newServiceTestStore(t)
			i := serviceTestInstance("returning", model.StateStopping, time.Now().UTC())
			i.StartBootID, i.StartRequestID, i.LastError = uuid.NewString(), uuid.NewString(), "pending stop"
			if scenario != "pid cleared" {
				i.FirecrackerPID = os.Getpid() // A recycled PID must not drive recovery.
			}
			if err := st.CreateInstance(ctx, i); err != nil {
				t.Fatal(err)
			}
			cfg := loadServiceTestConfig(t, nil)
			var attempts, cleanups atomic.Int32
			cfg.VMRunnerSocketPath = serviceTestColdRunner(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/vm/start-result":
					var q vmrunner.StartResultRequest
					if json.NewDecoder(r.Body).Decode(&q) != nil || q.Name != i.Name || q.InstanceID != i.ID || q.RequestID != i.StartRequestID || q.HostBootID != i.StartBootID {
						t.Errorf("wrong receipt: %+v", q)
					}
					attempts.Add(1)
					result := vmrunner.StartResponse{Outcome: vmrunner.StartAbsent}
					switch scenario {
					case "running":
						result.Outcome, result.PID = vmrunner.StartRunning, i.FirecrackerPID
					case "unknown":
						result.Outcome = vmrunner.StartUnknown
					case "receipt error":
						http.Error(w, "wrong receipt", 409)
						return
					}
					_ = json.NewEncoder(w).Encode(result)
				case "/network/cleanup-v2":
					var q nethelper.CleanupRequest
					if json.NewDecoder(r.Body).Decode(&q) != nil || q.InstanceID != i.ID || q.TapDevice != i.TapDevice || q.NetworkCIDR != i.NetworkCIDR {
						t.Errorf("wrong cleanup: %+v", q)
					}
					if cleanups.Add(1) == 1 && scenario == "cleanup retry" {
						http.Error(w, "cleanup failed", 500)
						return
					}
					if scenario == "changed boot" || scenario == "changed intent" {
						changed := i
						if scenario == "changed boot" {
							changed.StartBootID = uuid.NewString()
						} else {
							changed.StopSaveState = true
						}
						if err := st.UpdateInstance(ctx, changed); err != nil {
							t.Error(err)
						}
					}
					w.WriteHeader(204)
				default:
					t.Errorf("unexpected RPC: %s", r.URL.Path)
				}
			})
			cfg.NetHelperSocketPath = cfg.VMRunnerSocketPath
			p, err := provision.New(cfg, slog.Default(), st)
			if err != nil {
				t.Fatal(err)
			}
			a := &App{store: st, provisioner: p, haMaintenance: true}
			_, err = a.finishHARejoinStop(ctx, i)
			got, readErr := st.GetInstance(ctx, i.Name)
			if readErr != nil || attempts.Load() != 1 {
				t.Fatalf("read=%v attempts=%d", readErr, attempts.Load())
			}
			if scenario != "absent" && scenario != "pid cleared" {
				if err == nil || got.State != i.State || got.FirecrackerPID != i.FirecrackerPID || got.LastError != i.LastError || !got.UpdatedAt.Equal(i.UpdatedAt) {
					t.Fatalf("stop was not preserved: %+v, %v", got, err)
				}
				switch scenario {
				case "cleanup retry":
					_, err = a.finishHARejoinStop(ctx, got)
					got, readErr = st.GetInstance(ctx, i.Name)
				case "changed boot", "changed intent":
					if cleanups.Load() != 1 || (got.StartBootID == i.StartBootID && !got.StopSaveState) {
						t.Fatal("concurrent change not preserved")
					}
					return
				default:
					if cleanups.Load() != 0 {
						t.Fatal("cleanup without absence")
					}
					return
				}
			}
			if err != nil || readErr != nil || got.State != model.StateStopped || got.FirecrackerPID != 0 || got.LastError != "" || got.StartRequestID != i.StartRequestID || got.StartBootID != i.StartBootID || cleanups.Load() != attempts.Load() {
				t.Fatalf("stop not completed: %+v, %v, %v", got, err, readErr)
			}
		})
	}
}
