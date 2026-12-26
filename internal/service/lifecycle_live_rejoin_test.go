package service

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"srv/internal/config"
	"srv/internal/model"
	"srv/internal/provision"
	"srv/internal/store"
	"srv/internal/vmrunner"
)

func TestPendingLiveRejoinLifecycle(t *testing.T) {
	for _, tc := range []struct {
		step, scenario string
	}{
		{"reserved", "stop"}, {"isolated", "stop"}, {"connecting", "stop"}, {"connecting", "guest exit"},
		{"isolated", "lost reply"}, {"isolated", "pid cleared"},
		{"connecting", "lost reply"}, {"connecting", "pid cleared"},
	} {
		t.Run(tc.step+"/"+tc.scenario, func(t *testing.T) {
			interrupted := tc.scenario == "lost reply" || tc.scenario == "pid cleared"
			ctx := t.Context()
			st := newServiceTestStore(t)
			cfg := loadServiceTestConfig(t, nil)
			cfg.Hostname, cfg.HA = "a", &config.HA{}
			cfg.ColdStorageHost, cfg.ColdStorageAfterStop = "cold", true
			vm := serviceTestInstance("guest", model.StateStopped, time.Now().UTC())
			vm.ID, vm.GuestNetwork = uuid.NewString(), model.GuestNetworkHost
			if err := st.CreateInstance(ctx, vm); err != nil {
				t.Fatal(err)
			}
			if err := st.SetVMPolicy(ctx, vm.ID, store.VMPolicy{Restart: "always"}); err != nil {
				t.Fatal(err)
			}
			op, _, err := st.BeginHAEnable(ctx, store.HAEnableRequest{ID: uuid.NewString(), Actor: "ops", InstanceID: vm.ID, Name: vm.Name, Source: "a", Target: "b", Topology: cfg.HA.Digest()})
			if err != nil {
				t.Fatal(err)
			}
			for _, s := range []string{"reserved", "allocated", "configured", "ready", "bootstrap", "synced", "copied", "owned"} {
				phase := "running"
				if s == "owned" {
					phase = "completed"
				}
				op, err = st.AdvanceHA(ctx, op, s, phase, `{}`)
				if err != nil {
					t.Fatal(err)
				}
			}
			vm.State, vm.StartRequestID, vm.StartBootID, vm.FirecrackerPID = model.StateReady, uuid.NewString(), uuid.NewString(), os.Getpid()
			if err := st.UpdateInstance(ctx, vm); err != nil {
				t.Fatal(err)
			}
			payload := fmt.Sprintf(`{"live_rejoin":{"version":1,"owner":{"request_id":%q,"boot_id":%q,"pid":%d,"ticks":99},"boots":[%q,%q,%q]}}`, vm.StartRequestID, vm.StartBootID, vm.FirecrackerPID, vm.StartBootID, uuid.NewString(), uuid.NewString())
			op, err = st.BeginHARejoin(ctx, op, uuid.NewString(), "ops", cfg.Hostname, payload)
			if err == nil && tc.step != "reserved" {
				op, err = st.MarkHAIsolated(ctx, op)
			}
			if err == nil && tc.step == "connecting" {
				op, err = st.MarkHAConnecting(ctx, op)
			}
			if err != nil {
				t.Fatal(err)
			}

			var absent atomic.Bool
			var stops, observations, cleanups atomic.Int32
			cfg.VMRunnerSocketPath = serviceTestColdRunner(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/vm/start-result":
					var q vmrunner.StartResultRequest
					if json.NewDecoder(r.Body).Decode(&q) != nil || q.InstanceID != vm.ID || q.RequestID != vm.StartRequestID || q.HostBootID != vm.StartBootID {
						t.Errorf("wrong attempt: %+v", q)
					}
					observations.Add(1)
					result := vmrunner.StartResponse{Outcome: vmrunner.StartRunning, PID: vm.FirecrackerPID}
					if absent.Load() {
						result = vmrunner.StartResponse{Outcome: vmrunner.StartAbsent}
					}
					_ = json.NewEncoder(w).Encode(result)
				case "/vm/stop":
					var q vmrunner.StopRequest
					if json.NewDecoder(r.Body).Decode(&q) != nil || q.InstanceID != vm.ID || q.RequestID != vm.StartRequestID || q.HostBootID != vm.StartBootID || q.PID != vm.FirecrackerPID {
						t.Errorf("wrong stop: %+v", q)
					}
					stops.Add(1)
					absent.Store(true)
					if interrupted {
						http.Error(w, "lost stop reply", http.StatusBadGateway)
						return
					}
					w.WriteHeader(204)
				case "/network/cleanup-v2":
					if !absent.Load() {
						t.Error("cleaned up running guest")
					}
					cleanups.Add(1)
					w.WriteHeader(204)
				default:
					t.Errorf("unexpected RPC %s", r.URL.Path)
				}
			})
			cfg.NetHelperSocketPath = cfg.VMRunnerSocketPath
			newApp := func() *App {
				p, err := provision.New(cfg, slog.Default(), st)
				if err != nil {
					t.Fatal(err)
				}
				return &App{cfg: cfg, store: st, log: slog.Default(), provisioner: p}
			}
			a := newApp()
			if _, err := a.provisioner.ReconcileInstance(ctx, vm.Name); err != nil {
				t.Fatal(err)
			}
			if !interrupted {
				if err := st.InterruptHA(ctx); err != nil {
					t.Fatal(err)
				}
				op.Phase = "recovery_required"
			}
			a.restoreInstances(ctx)
			a.reconcileInstances(ctx)
			if observations.Load() != 3 || stops.Load() != 0 {
				t.Fatalf("observations=%d stops=%d", observations.Load(), stops.Load())
			}
			command := func(args ...string) error {
				_, err := a.dispatch(ctx, model.Actor{UserLogin: vm.CreatedByUser}, commandRequest{args: args})
				return err
			}
			if err := command("inspect", vm.Name); err != nil {
				t.Fatal(err)
			}
			for _, args := range [][]string{{"restart", vm.Name}, {"start", vm.Name}, {"stop", vm.Name, "--save-state"}, {"stop", vm.Name, "--cache-state"}, {"backup", "create", vm.Name}} {
				if err := command(args...); err == nil || !strings.Contains(err.Error(), "HA") {
					t.Fatalf("%v not fenced: %v", args, err)
				}
			}
			if got, err := st.GetInstance(ctx, vm.Name); err != nil || got.State != vm.State || got.FirecrackerPID != vm.FirecrackerPID || stops.Load() != 0 {
				t.Fatalf("owner disturbed: %+v %v", got, err)
			}
			changed := vm
			changed.StartRequestID = uuid.NewString()
			if err := st.UpdateInstance(ctx, changed); err != nil {
				t.Fatal(err)
			}
			if err := command("stop", vm.Name); err == nil || stops.Load() != 0 {
				t.Fatal("stopped another start attempt", err)
			}
			if err := st.UpdateInstance(ctx, vm); err != nil {
				t.Fatal(err)
			}
			if interrupted {
				if err := command("stop", vm.Name); err == nil || stops.Load() != 1 {
					t.Fatalf("expected interrupted stop: %v stops=%d", err, stops.Load())
				}
				wantPID := vm.FirecrackerPID
				if tc.scenario == "pid cleared" {
					a.reconcileInstances(ctx)
					wantPID = 0
				}
				if got, err := st.GetInstance(ctx, vm.Name); err != nil || got.State != model.StateStopping || got.FirecrackerPID != wantPID || got.LastError == "" {
					t.Fatalf("lost stop intent: %+v %v", got, err)
				}
				a = newApp()
				if err := st.InterruptHA(ctx); err != nil {
					t.Fatal(err)
				}
				op.Phase = "recovery_required"
				a.restoreInstances(ctx)
				a.reconcileInstances(ctx)
				if got, err := st.GetInstance(ctx, vm.Name); err != nil || got.State != model.StateStopping || got.FirecrackerPID != 0 || stops.Load() != 1 {
					t.Fatalf("startup changed stop intent: %+v %v stops=%d", got, err, stops.Load())
				}
				if policy, err := st.VMPolicy(ctx, vm.ID); err != nil || policy.RestartDue != 0 {
					t.Fatal("restart queued before retry", policy, err)
				}
				if err := command("restart", vm.Name); err == nil || !strings.Contains(err.Error(), "HA") {
					t.Fatal("interrupted stop not fenced", err)
				}
				before, cleaned := observations.Load(), cleanups.Load()
				if err := command("stop", vm.Name); err != nil || stops.Load() != 1 || observations.Load() <= before || cleanups.Load() <= cleaned {
					t.Fatalf("retry: %v stops=%d observations=%d cleanups=%d", err, stops.Load(), observations.Load()-before, cleanups.Load()-cleaned)
				}
			} else if tc.scenario == "guest exit" {
				absent.Store(true)
			} else if err := command("stop", vm.Name); err != nil || stops.Load() != 1 {
				t.Fatalf("explicit stop: %v stops=%d", err, stops.Load())
			}
			a.restoreInstances(ctx)
			got, err := a.provisioner.ReconcileInstance(ctx, vm.Name)
			if err != nil || got.State != model.StateStopped || got.FirecrackerPID != 0 || got.LastError != "" || got.StartRequestID != vm.StartRequestID || got.StartBootID != vm.StartBootID || got.BackupSeries() != vm.BackupSeries() {
				t.Fatalf("stopped owner: %+v %v", got, err)
			}
			if policy, err := st.VMPolicy(ctx, vm.ID); err != nil || policy.RestartDue != 0 {
				t.Fatal(policy, err)
			}
			if owner, eligible, err := a.scheduleOwner(ctx, got); err != nil || owner.ID == "" || eligible {
				t.Fatal("scheduled pending owner", owner.ID, eligible, err)
			}
			if err := a.provisioner.CheckHABackupMaintenance(ctx, got, "store", "policy"); err == nil || !strings.Contains(err.Error(), "ownership") {
				t.Fatal("offsite backup not fenced", err)
			}
			for _, action := range []string{"start", "restart", "delete"} {
				if err := command(action, vm.Name); err == nil || !strings.Contains(err.Error(), "HA") {
					t.Fatalf("%s not fenced: %v", action, err)
				}
			}
			if bound, err := st.HAForName(ctx, vm.Name); err != nil || bound != op {
				t.Fatal("changed rejoin", bound, err)
			}
		})
	}
}
