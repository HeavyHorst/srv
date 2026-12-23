package service

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"srv/internal/config"
	"srv/internal/model"
	"srv/internal/store"
	"srv/internal/vmrunner"
)

func TestHALiveRejoinStatus(t *testing.T) {
	h := &config.HA{Data: [2]config.HANode{{Name: "a", Pool: "fast"}, {Name: "b", Pool: "fast"}}}
	a := App{cfg: config.Config{Hostname: "b", HA: h}, log: slog.Default()}
	a.cfg.VMRunnerSocketPath = serviceTestColdRunner(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/vm/ha-inventory-v1" {
			t.Error("unexpected runner command", r.URL.Path)
		}
		_ = json.NewEncoder(w).Encode(vmrunner.HAInventory{
			Version: "9.2.21", AllocationUnit: 4096, UsedMinors: []int{}, UsedPorts: []int{},
			Resources: []vmrunner.HAResource{{Name: "srv-r", Volumes: []vmrunner.HAVolume{
				{Number: 1, Quorum: "yes", Disk: "UpToDate", Peers: map[int]vmrunner.HAPeerVolume{0: {Disk: "UpToDate", Replication: "Established"}}, OutOfSyncKiB: map[int]uint64{0: 0}},
				{Number: 0, Quorum: "yes", Disk: "UpToDate", Peers: map[int]vmrunner.HAPeerVolume{0: {Replication: "SyncSource"}}, OutOfSyncKiB: map[int]uint64{0: 4096}},
				{Number: 2, Quorum: "yes", Disk: "UpToDate", Peers: map[int]vmrunner.HAPeerVolume{0: {Disk: "UpToDate", Replication: "Established"}}, OutOfSyncKiB: map[int]uint64{2: 99}},
			}}},
		})
	})
	op := store.HAOperation{
		HAEnableRequest: store.HAEnableRequest{Name: "pg", Source: "b", Target: "a", Topology: h.Digest()},
		Action:          "rejoin", ResourceID: "r", Phase: "recovery_required", Step: "connecting",
		Payload: `{"live_rejoin":{},"request":{"set":{"source":1,"resource_id":"r","sizes":[1,2,3]}}}`,
	}
	read := func() map[string]any {
		t.Helper()
		result, err := a.haBindingStatus(t.Context(), commandRequest{format: outputFormatJSON}, op, "running")
		var out map[string]any
		if err != nil || json.Unmarshal([]byte(result.stdout), &out) != nil {
			t.Fatal(result, err)
		}
		return out
	}
	out := read()
	if out["owner"] != "b" || out["live_rejoin"] != true || out["step"] != "connecting" || out["rejoin_status"] != "syncing" || out["blocking_volume"] != float64(0) || out["reason"] != "resync_in_progress" {
		t.Fatal(out)
	}
	volumes := out["volumes"].([]any)
	if len(volumes) != 3 {
		t.Fatal(volumes)
	}
	for i, want := range []any{float64(4096), float64(0), "unknown"} {
		v := volumes[i].(map[string]any)
		if v["number"] != float64(i) || v["remaining_kib"] != want {
			t.Fatal(v)
		}
	}
	text, err := a.haBindingStatus(t.Context(), commandRequest{}, op, "running")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"(connecting), owner b", "live_rejoin: true", "rejoin_status: syncing", "reason: resync_in_progress", "blocking_volume: 0", "volume 0: SyncSource, remaining_kib: 4096", "remaining_kib: unknown"} {
		if !strings.Contains(text.stdout, want) {
			t.Errorf("missing %q in %s", want, text.stdout)
		}
	}
	op.Step = "isolated"
	if out := read(); out["rejoin_status"] != "isolated" || out["blocking_volume"] != nil {
		t.Fatal(out)
	}
	op.Step = "connecting"
	a.cfg.VMRunnerSocketPath = ""
	if out := read(); out["owner"] != "b" || out["rejoin_status"] != "connecting" || out["reason"] != "inventory_unavailable" || out["volumes"].([]any)[0].(map[string]any)["remaining_kib"] != "unknown" {
		t.Fatal(out)
	}
	op.Phase, op.Step = "completed", "owned"
	if out := read(); out["owner"] != "b" || out["rejoin_status"] != nil || out["live_rejoin"] != nil {
		t.Fatal(out)
	}
	op.Phase, op.Step, op.Payload = "running", "reserved", `{}`
	if out := read(); out["owner"] != "unknown" || out["live_rejoin"] != nil || out["volumes"] != nil {
		t.Fatal(out)
	}
}

func TestHALiveRejoinStatusReturningPeer(t *testing.T) {
	ctx := t.Context()
	h := &config.HA{Data: [2]config.HANode{{Name: "a", Pool: "fast"}, {Name: "b", Pool: "fast"}}}
	a := App{cfg: config.Config{Hostname: "a", HA: h, AdminUsers: []string{"ops"}}, haMaintenance: true, store: newServiceTestStore(t), log: slog.Default()}
	vm := serviceTestInstance("pg", model.StateStopped, time.Now().UTC())
	vm.ID, vm.GuestNetwork = uuid.NewString(), model.GuestNetworkHost
	if err := a.store.CreateInstance(ctx, vm); err != nil {
		t.Fatal(err)
	}
	op, _, err := a.store.BeginHAEnable(ctx, store.HAEnableRequest{ID: uuid.NewString(), Actor: "ops", InstanceID: vm.ID, Name: vm.Name, Source: "a", Target: "b", Topology: h.Digest()})
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []string{"reserved", "allocated", "configured", "ready", "bootstrap", "synced", "copied", "owned"} {
		phase := "running"
		if step == "owned" {
			phase = "completed"
		}
		op, err = a.store.AdvanceHA(ctx, op, step, phase, `{}`)
		if err != nil {
			t.Fatal(err)
		}
	}
	payload := fmt.Sprintf(`{"live_rejoin":{"version":1,"owner":{"request_id":"start","boot_id":"b","pid":42,"ticks":99},"boots":["a","b","w"]},"request":{"set":{"source":1,"resource_id":%q,"sizes":[1,2]}}}`, op.ResourceID)
	op, err = a.store.BeginHARejoin(ctx, op, uuid.NewString(), "ops", "b", payload)
	if err != nil {
		t.Fatal(err)
	}
	op, err = a.store.MarkHAIsolated(ctx, op)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, connection, first, second, quorum, status, reason string
		blocking                                                int
	}{
		{"partial", "Connected", "Established", "SyncTarget", "yes", "syncing", "resync_in_progress", 1},
		{"paused", "Connected", "SyncTarget", "PausedSyncT", "yes", "syncing", "PausedSyncT", 1},
		{"only paused", "Connected", "Established", "PausedSyncT", "yes", "isolated", "PausedSyncT", 1},
		{"missing", "Connected", "", "SyncTarget", "yes", "syncing", "volume_missing", 0},
		{"no quorum", "Connected", "SyncTarget", "Established", "no", "syncing", "no_quorum", 1},
		{"unknown quorum", "Connected", "Established", "SyncTarget", "", "syncing", "no_quorum", 1},
		{"disconnected", "StandAlone", "Off", "Off", "no", "isolated", "", -1},
		{"wrong direction", "Connected", "Established", "SyncSource", "yes", "isolated", "SyncSource", 1},
		{"runner confirmation pending", "Connected", "Established", "Established", "yes", "isolated", "", -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := vmrunner.HAResource{Name: "srv-" + op.ResourceID, Connections: map[int]string{1: tc.connection, 2: "Connected"}}
			for i := 1; i >= 0; i-- {
				rep := []string{tc.first, tc.second}[i]
				if rep == "" {
					continue
				}
				v := vmrunner.HAVolume{Number: i, Quorum: "yes", Disk: "UpToDate", Peers: map[int]vmrunner.HAPeerVolume{1: {Disk: "UpToDate", Replication: rep}}, OutOfSyncKiB: map[int]uint64{1: 0, 2: 99}}
				if i == 1 {
					v.Quorum = tc.quorum
				}
				if rep == "SyncTarget" || rep == "PausedSyncT" {
					v.Disk, v.OutOfSyncKiB[1] = "Inconsistent", 4096
				}
				r.Volumes = append(r.Volumes, v)
			}
			a.cfg.VMRunnerSocketPath = serviceTestColdRunner(t, func(w http.ResponseWriter, _ *http.Request) {
				_ = json.NewEncoder(w).Encode(vmrunner.HAInventory{Version: "9.2.21", AllocationUnit: 4096, UsedMinors: []int{}, UsedPorts: []int{}, Resources: []vmrunner.HAResource{r}})
			})
			actor := model.Actor{UserLogin: "ops"}
			req := commandRequest{args: strings.Fields("ha status pg"), format: outputFormatJSON}
			res, err := a.dispatch(ctx, actor, req)
			var out map[string]any
			if err != nil || json.Unmarshal([]byte(res.stdout), &out) != nil {
				t.Fatal(res, err)
			}
			if out["step"] != "isolated" || out["owner"] != "b" || out["rejoin_status"] != tc.status {
				t.Fatal(out)
			}
			req.format = outputFormatText
			res, err = a.dispatch(ctx, actor, req)
			if err != nil || !strings.Contains(res.stdout, "running (isolated), owner b") || !strings.Contains(res.stdout, "rejoin_status: "+tc.status) {
				t.Fatal(res, err)
			}
			if tc.blocking < 0 {
				if out["reason"] != nil || out["blocking_volume"] != nil || strings.Contains(res.stdout, "reason:") || strings.Contains(res.stdout, "blocking_volume:") {
					t.Fatal(out, res.stdout)
				}
			} else if out["reason"] != tc.reason || out["blocking_volume"] != float64(tc.blocking) || !strings.Contains(res.stdout, fmt.Sprintf("reason: %s, blocking_volume: %d", tc.reason, tc.blocking)) {
				t.Fatal(out, res.stdout)
			}
			if tc.second == "SyncTarget" && (out["volumes"].([]any)[1].(map[string]any)["remaining_kib"] != float64(4096) || !strings.Contains(res.stdout, "volume 1: SyncTarget, remaining_kib: 4096")) {
				t.Fatal(out, res.stdout)
			}
		})
	}
	if current, err := a.store.HAForName(ctx, vm.Name); err != nil || current != op {
		t.Fatal("status changed journal", current, err)
	}
}
