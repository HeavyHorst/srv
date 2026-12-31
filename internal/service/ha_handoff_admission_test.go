package service

import (
	"encoding/json"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	gssh "github.com/gliderlabs/ssh"
	"github.com/google/uuid"
	"srv/internal/config"
	"srv/internal/model"
	"srv/internal/provision"
	"srv/internal/store"
	"srv/internal/vmrunner"
)

func TestHAHandoffAdmission(t *testing.T) {
	ctx := t.Context()
	h := &config.HA{Data: [2]config.HANode{{Name: "a", Pool: "fast"}, {Name: "b", Pool: "bulk"}}}
	owner := App{cfg: loadServiceTestConfig(t, nil), migrationDial: (&net.Dialer{}).DialContext}
	peer := App{cfg: loadServiceTestConfig(t, nil), store: newServiceTestStore(t)}
	var legacy, full [2]atomic.Bool
	for i, app := range []*App{&owner, &peer} {
		app.cfg.HA, app.cfg.Hostname = h, h.Data[i].Name
		app.cfg.VMRunnerSocketPath = serviceTestColdRunner(t, func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/vm/ha-inventory-v1":
				_ = json.NewEncoder(w).Encode(vmrunner.HAInventory{Version: "9.2.21", PoolAdmission: !legacy[i].Load(), AllocationUnit: 4096, UsedMinors: []int{}, UsedPorts: []int{}, Resources: []vmrunner.HAResource{}})
			case "/vm/pool-report-v1":
				var promised int64
				if full[i].Load() {
					promised = 50
				}
				_ = json.NewEncoder(w).Encode(testHAReplicaReport(h.Data[i].Pool, promised))
			default:
				t.Error("unexpected runner mutation", r.URL.Path)
			}
		})
	}
	const actor = "node:id-a"
	var oldService atomic.Bool
	testHAPeer(t, &h.Data[1], func(s gssh.Session) {
		var req haBinding
		if json.NewDecoder(s).Decode(&req) != nil {
			_ = s.Exit(1)
			return
		}
		if oldService.Load() {
			if req.PoolPreflight {
				_ = s.Exit(1) // Old services reject unknown fields.
				return
			}
			_ = json.NewEncoder(s).Encode(vmrunner.HAResult{Set: req.Request.Set, Step: "standby", Previous: req.Previous, BootID: "boot", PoolAdmission: true})
			return
		}
		res, err := peer.peerTransition(s.Context(), req, actor)
		if err != nil {
			_ = s.Exit(1)
			return
		}
		_ = json.NewEncoder(s).Encode(res)
	})
	vm := serviceTestInstance("db", model.StateReady, time.Now())
	b := haBinding{Config: []byte(`{}`)}
	b.bindEnable(vm, uuid.NewString(), 0, h.Digest(), []provision.VolumeInfo{{ID: "root", SizeBytes: 4096}})
	b.Request.Set.ResourceID = uuid.NewString()
	b.Request.Action = "standby"
	op := store.HAOperation{HAEnableRequest: store.HAEnableRequest{ID: b.Request.OperationID, Actor: actor, InstanceID: vm.ID, Name: vm.Name, Source: "a", Target: "b", Topology: h.Digest()}, ResourceID: b.Request.Set.ResourceID, Generation: 1, Action: "enable"}
	identity := store.HAStandbyIdentity{CIDR: "172.28.0.0/30", MAC: "02:fc:aa:bb:cc:01", BackupSeries: "db"}
	if err := peer.store.BeginHAStandby(ctx, op, identity); err != nil {
		t.Fatal(err)
	}
	op, err := peer.store.HAForName(ctx, vm.Name)
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []string{"staging", "reserved", "allocated", "configured", "ready", "standby"} {
		phase := "running"
		if step == "standby" {
			phase = "completed"
		}
		if err := peer.advanceHA(ctx, &op, b, step, phase); err != nil {
			t.Fatal(err)
		}
	}
	b.Previous, b.Request.OperationID = op.ID, uuid.NewString()
	for _, action := range []string{"disable", "switch"} {
		for _, flag := range []*atomic.Bool{&legacy[0], &legacy[1], &oldService} {
			flag.Store(true)
			if err := owner.preflightHAHandoff(ctx, b, action); err == nil {
				t.Fatal(action, "accepted a legacy participant")
			}
			if err := owner.preflightHAHandoff(ctx, b, "recover"); err != nil {
				t.Fatal("blocked recovery", err)
			}
			flag.Store(false)
		}
	}
	if err := owner.preflightHAHandoff(ctx, b, "disable"); err != nil {
		t.Fatal(err)
	}
	next, fresh, err := peer.store.BeginHATransition(ctx, op, b.Request.OperationID, actor, "switch")
	if err != nil || !fresh {
		t.Fatal(fresh, err)
	}
	if err := peer.advanceHA(ctx, &next, b, "prepared", "running"); err != nil {
		t.Fatal(err)
	}
	for i := range full {
		if err := owner.confirmHAPreparation(ctx, "switch", b); err != nil {
			t.Fatal(err)
		}
		full[i].Store(true)
		if err := owner.confirmHAPreparation(ctx, "switch", b); err == nil {
			t.Fatal("ignored new pressure on node", i)
		}
		full[i].Store(false)
	}
}
