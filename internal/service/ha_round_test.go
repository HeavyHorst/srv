package service

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"reflect"
	"strings"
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

func TestHARoundPeerTeardownReusedID(t *testing.T) {
	ctx := t.Context()
	a := App{cfg: loadServiceTestConfig(t, nil), store: newServiceTestStore(t)}
	a.cfg.Hostname = "b"
	a.cfg.HA = &config.HA{Data: [2]config.HANode{{Name: "a", NodeID: "id-a"}, {Name: "b"}}}
	vm := serviceTestInstance("db", model.StateReady, time.Now())
	b := haBinding{Config: []byte(fmt.Sprintf(`{"name":"db","instance_id":%q,"root_bytes":4096,"backup_series":"db"}`, vm.ID))}
	b.bindEnable(vm, uuid.NewString(), 0, a.cfg.HA.Digest(), []provision.VolumeInfo{{ID: "root", SizeBytes: 4096}})
	b.Request.Action = "precopy-reserve"
	b.Request.Set.ResourceID = uuid.NewString()
	b.Request.PreCopy = &vmrunner.HAPreCopy{Version: 1, Direction: "enable", Series: "db", Actor: "ops"}
	b.Round = &vmrunner.HARoundRequest{ID: uuid.NewString(), Set: b.Request.Set}
	b.Round.Set.Nodes[1] = vmrunner.HAPlacement{Port: 7789, Minors: []int{1}}

	// After a restore, a different standby acquired the original job ID.
	other := store.HAOperation{HAEnableRequest: store.HAEnableRequest{ID: b.Request.OperationID, Actor: "node:id-a", InstanceID: uuid.NewString(), Name: "other", Source: "a", Target: "b", Topology: b.Request.Set.Topology}, ResourceID: uuid.NewString(), Generation: 1, Action: "precopy-enable", Phase: "pending", Step: "preparing", Payload: "{}"}
	identity := store.HAStandbyIdentity{CIDR: "172.28.0.0/30", MAC: "02:fc:aa:bb:cc:01", BackupSeries: "other"}
	if err := a.store.BeginHAPreCopy(ctx, other, "", nil, &identity); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	a.cfg.VMRunnerSocketPath = serviceTestColdRunner(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var q vmrunner.HARoundRequest
		if r.URL.Path != "/vm/ha-round-v1" || json.NewDecoder(r.Body).Decode(&q) != nil || !reflect.DeepEqual(q.Job, b.Request) || !reflect.DeepEqual(q.Set, b.Round.Set) || q.ID != b.Round.ID {
			http.Error(w, "wrong runner evidence", http.StatusConflict)
			return
		}
		_ = json.NewEncoder(w).Encode(vmrunner.HAResult{RoundID: q.ID, RoundAction: q.Action, Set: q.Set})
	})
	b.Round.Action = "allocate"
	if _, err := a.applyPeerHA(ctx, b); err == nil || calls.Load() != 0 {
		t.Fatal("unrelated job authorized allocation", err)
	}
	for i, action := range []string{"down", "purge"} {
		b.Round.Action = action
		unlock := a.lockInstance(vm.Name)
		wait, cancel := context.WithTimeout(ctx, 3*time.Second)
		done := make(chan error, 1)
		go func() {
			_, err := a.applyPeerHA(ctx, b)
			done <- err
			cancel()
		}()
		queued := waitInstanceRefs(wait, &a, vm.Name, 2)
		unlock()
		if err := <-done; queued != nil || err != nil || calls.Load() != int32(i+1) {
			t.Fatal(action, queued, err, calls.Load())
		}
		if got, err := a.store.HAForName(ctx, other.Name); err != nil || got != other {
			t.Fatal(action, "changed unrelated standby", got, err)
		}
	}
}

func TestHARoundSchedulerProbeFailures(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	a := App{cfg: loadServiceTestConfig(t, nil), log: slog.Default(), store: newServiceTestStore(t), migrationDial: (&net.Dialer{}).DialContext}
	a.cfg.Hostname = "a"
	a.cfg.HA = &config.HA{Data: [2]config.HANode{{Name: "a"}, {Name: "b"}}}
	var refused, unavailable atomic.Int32
	testHAPeer(t, &a.cfg.HA.Data[1], func(s gssh.Session) {
		var b haBinding
		if json.NewDecoder(s).Decode(&b) != nil || b.Request.Name != "restarted" {
			t.Error("unexpected peer probe")
		}
		refused.Add(1)
		_ = s.Exit(1) // Peer daemon fenced its reservation on restart.
	})
	blocked := make(chan struct{}, 1)
	a.cfg.VMRunnerSocketPath = serviceTestColdRunner(t, func(w http.ResponseWriter, r *http.Request) {
		var q vmrunner.HARoundRequest
		if json.NewDecoder(r.Body).Decode(&q) != nil || q.Action != "probe" {
			t.Error("probe failure allowed setup")
			return
		}
		boot := "original"
		switch q.Job.Name {
		case "slow":
			blocked <- struct{}{}
			<-r.Context().Done()
			return
		case "rebooted":
			boot = "new"
		case "unavailable":
			unavailable.Add(1)
			panic(http.ErrAbortHandler)
		}
		_ = json.NewEncoder(w).Encode(vmrunner.HAResult{Set: q.Set, RoundID: q.ID, RoundAction: q.Action, Step: "supported", BootID: boot})
	})
	for i, name := range []string{"slow", "restarted", "rebooted", "unavailable"} {
		vm := serviceTestInstance(name, model.StateReady, time.Now())
		vm.StartRequestID, vm.StartBootID, vm.FirecrackerPID = uuid.NewString(), uuid.NewString(), 1234+i
		vm.NetworkCIDR, vm.GuestMAC = fmt.Sprintf("172.28.%d.0/30", i), fmt.Sprintf("02:fc:aa:bb:cc:%02x", i)
		if err := a.store.CreateInstance(ctx, vm); err != nil {
			t.Fatal(err)
		}
		key := store.HAEnableRequest{ID: uuid.NewString(), Actor: "ops", InstanceID: vm.ID, Name: name, Source: "a", Target: "b", Topology: a.cfg.HA.Digest()}
		b := haBinding{Interval: time.Second}
		b.bindEnable(vm, key.ID, 0, key.Topology, []provision.VolumeInfo{{ID: "root", SizeBytes: 4096}})
		b.Request.Set.ResourceID = uuid.NewString()
		b.Request.PreCopy = &vmrunner.HAPreCopy{Version: 1, Direction: "enable", Actor: key.Actor}
		set := b.Request.Set
		payload, _ := json.Marshal(b)
		op := store.HAOperation{HAEnableRequest: key, ResourceID: set.ResourceID, Generation: 1, Phase: "pending", Step: "preparing", Action: "precopy-enable", Payload: string(payload)}
		if err := a.store.BeginHAPreCopy(ctx, op, "", &vm, nil); err != nil {
			t.Fatal(err)
		}
		if err := a.store.SetHAPreCopyPhase(ctx, op, "running"); err != nil {
			t.Fatal(err)
		}
		op.Phase = "running"
		id := uuid.NewString()
		op, err := a.store.BeginHARound(ctx, op, id, key.Actor, 0)
		if err != nil {
			t.Fatal(err)
		}
		state, _ := json.Marshal(haRoundState{Set: set, Parent: id, Boots: [3]string{"original", "b", "w"}, Result: &vmrunner.HADataResult{}})
		for _, step := range []string{"copying", "dirty", "prepared"} {
			op, err = a.store.SaveHARound(ctx, op, id, step, string(state))
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	done := make(chan error, 1)
	go func() { done <- a.watchHARounds(ctx) }()
	defer func() { cancel(); <-done }()
	select {
	case <-blocked:
	case <-time.After(5 * time.Second):
		t.Fatal("no scheduled probe")
	}
	// Let two further ticks pass while one guest's probe is still blocked.
	time.Sleep(2200 * time.Millisecond)
	if refused.Load() != 1 || unavailable.Load() != 1 {
		t.Fatal("unexpected probe counts", refused.Load(), unavailable.Load())
	}
	for name, phase := range map[string]string{"slow": "running", "restarted": "recovery_required", "rebooted": "recovery_required", "unavailable": "running"} {
		op, err := a.store.HAForName(ctx, name)
		if err != nil || op.Phase != phase || op.Round != 1 {
			t.Fatal(name, op.Phase, op.Round, err)
		}
	}
}

func TestHARoundBudget(t *testing.T) {
	start := time.Unix(100, 0)
	s := haRoundState{Started: start, Confirmed: start.Add(2 * time.Second), Set: vmrunner.HASet{Sizes: []int64{16 << 20}}, Result: &vmrunner.HADataResult{Disks: []vmrunner.HADataDisk{{WrittenBytes: 4 << 20}}}}
	if got := s.estimate(time.Time{}, time.Hour); !strings.HasPrefix(got, "unknown") {
		t.Fatal("priced first round", got)
	}
	previous := start.Add(-time.Minute)
	if got := s.estimate(previous, 20*time.Second); got != "20s" {
		t.Fatal("rejected exact budget", got)
	}
	if got := s.estimate(previous, 20*time.Second-time.Nanosecond); !strings.HasPrefix(got, "over budget:") {
		t.Fatal("accepted insufficient budget", got)
	}
	if got := s.estimate(start.Add(-time.Second), 0); got != "not converging" {
		t.Fatal("ignored dirty growth", got)
	}
	s.Result.Disks[0].WrittenBytes = 16 << 20
	if got := s.estimate(previous, time.Hour); got != "not converging" {
		t.Fatal("accepted full rewrite", got)
	}
}
