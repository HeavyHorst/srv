package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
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
	"srv/internal/transfer"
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

func TestHAReturnPeerReplay(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "peer.db")
	a := App{cfg: loadServiceTestConfig(t, nil), store: newServiceTestStoreAt(t, path)}
	a.cfg.Hostname = "b"
	a.cfg.HA = &config.HA{Data: [2]config.HANode{{Name: "a", NodeID: "id-a"}, {Name: "b"}}}
	vm := serviceTestInstance("db", model.StateReady, time.Now())
	b := haBinding{Config: []byte(fmt.Sprintf(`{"name":"db","instance_id":%q,"root_bytes":4096,"backup_series":"db"}`, vm.ID))}
	b.bindEnable(vm, uuid.NewString(), 0, a.cfg.HA.Digest(), []provision.VolumeInfo{{ID: "root", SizeBytes: 4096}})
	b.Request.Set.ResourceID = uuid.NewString()
	b.Request.Action = "standby"
	op := store.HAOperation{HAEnableRequest: store.HAEnableRequest{ID: b.Request.OperationID, Actor: "node:id-a", InstanceID: vm.ID, Name: vm.Name, Source: "a", Target: "b", Topology: b.Request.Set.Topology}, ResourceID: b.Request.Set.ResourceID, Generation: 1, Action: "enable"}
	identity := store.HAStandbyIdentity{CIDR: "172.28.0.0/30", MAC: "02:fc:aa:bb:cc:01", BackupSeries: "db"}
	if err := a.store.BeginHAStandby(ctx, op, identity); err != nil {
		t.Fatal(err)
	}
	op, err := a.store.HAForName(ctx, vm.Name)
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []string{"staging", "reserved", "allocated", "configured", "ready", "standby"} {
		phase := "running"
		if step == "standby" {
			phase = "completed"
		}
		if err := a.advanceHA(ctx, &op, b, step, phase); err != nil {
			t.Fatal(err)
		}
	}
	var calls atomic.Int32
	var aborted, sealed atomic.Value
	a.cfg.VMRunnerSocketPath = serviceTestColdRunner(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var q vmrunner.HARequest
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
			t.Error(err)
			return
		}
		if q.Action == "precopy-abort" && q.OperationID == sealed.Load() {
			http.Error(w, "already sealed", http.StatusConflict)
			return
		}
		if q.Action == "precopy-abort" && aborted.CompareAndSwap(nil, q.OperationID) {
			http.Error(w, "lost abort reply", http.StatusInternalServerError)
			return
		}
		if q.Action == "precopy-release" {
			if q.OperationID == aborted.Load() || q.ReturnProof == nil || q.ReturnProof.Commit != q.PreCopy.AbortID {
				http.Error(w, "invalid release", http.StatusConflict)
				return
			}
			sealed.Store(q.OperationID)
		}
		step := map[string]string{"precopy-check": "checked", "precopy-reserve": "reserved", "precopy-abort": "aborted", "precopy-release": "released", "down": "down", "retire": "retired"}[q.Action]
		_ = json.NewEncoder(w).Encode(vmrunner.HAResult{Set: q.Set, BootID: "boot", Step: step, PreCopy: q.PreCopy})
	})
	b.Previous, b.Request.OperationID = op.ID, uuid.NewString()
	b.Request.PreCopy = &vmrunner.HAPreCopy{Version: 1, Direction: "disable", Series: "db", Previous: op.ID, Binding: strings.Repeat("a", 64)}
	b.Request.Action = "precopy-check"
	b.ReturnBinding = b.Request.PreCopy.Binding
	if _, err := a.applyPeerHA(ctx, b); err == nil || calls.Load() != 0 {
		t.Fatal("missing claim accepted")
	}
	b.ReturnBinding = ""
	cancel := b
	cancel.Request.OperationID, cancel.Request.Action = uuid.NewString(), "precopy-reserve"
	a.cfg.HAPreCopyAdmission = "enable"
	if _, err := a.applyPeerHA(ctx, cancel); err == nil || !strings.Contains(err.Error(), "precopy_admission_closed") || calls.Load() != 0 {
		t.Fatal("new reverse reservation during drain", err)
	}
	a.cfg.HAPreCopyAdmission = "disable"
	if _, err := a.applyPeerHA(ctx, cancel); err != nil {
		t.Fatal(err)
	}
	p := *cancel.Request.PreCopy
	p.AbortID = uuid.NewString()
	cancel.Request.PreCopy, cancel.Request.Action = &p, "precopy-abort"
	if _, err := a.applyPeerHA(ctx, cancel); err == nil {
		t.Fatal("missing abort reply accepted")
	}
	decision := cancel
	decision.Request.Action = "disable-reserve"
	decision.Request.PreCopy = nil
	decision.ReturnBinding, decision.ReturnCommit, decision.Digest = p.Binding, uuid.NewString(), strings.Repeat("c", 64)
	if _, err := a.applyPeerHA(ctx, decision); err == nil {
		t.Fatal("decision displaced standby after interrupted abort")
	}
	decision.Request.Action = "precopy-release"
	proof := p
	proof.AbortID = decision.ReturnCommit
	decision.Request.PreCopy = &proof
	if _, err := a.applyPeerHA(ctx, decision); err == nil {
		t.Fatal("released an aborted reservation")
	}
	for range 2 {
		if _, err := a.applyPeerHA(ctx, cancel); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := a.applyPeerHA(ctx, decision); err == nil {
		t.Fatal("delayed decision revived cancelled claim")
	}
	for _, action := range []string{"precopy-check", "precopy-reserve", "precopy-reserve", "precopy-check"} {
		b.Request.Action = action
		if _, err := a.applyPeerHA(ctx, b); err != nil {
			t.Fatal(action, err)
		}
		if got, err := a.store.HAForName(ctx, vm.Name); err != nil || got != op {
			t.Fatal("lost standby", got, err)
		}
		if action == "precopy-reserve" {
			b.ReturnBinding = b.Request.PreCopy.Binding
			a.cfg.HAPreCopyAdmission = "none" // Replays and the decision must still work.
			old := b
			old.Request.Action = "precopy-check"
			old.SealBeforeBind = false
			if _, err := a.applyPeerHA(ctx, old); err == nil || !strings.Contains(err.Error(), "incompatible") {
				t.Fatal("legacy coordinator passed stop gate", err)
			}
			b.SealBeforeBind = true
		}
	}
	b.SealBeforeBind = false
	b.Digest, b.ReturnCommit = strings.Repeat("b", 64), uuid.NewString()
	b.Request.PreCopy.AbortID = b.ReturnCommit
	// Lose the peer transaction after the runner sealed the return and the
	// transaction updated ha_bindings. Only the identical release may proceed.
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, `CREATE TRIGGER lose_bind BEFORE UPDATE OF action ON ha_operations
		WHEN OLD.action='reserve-disable' AND NEW.action='disable' BEGIN SELECT RAISE(ABORT, 'lost binding'); END`); err != nil {
		t.Fatal(err)
	}
	b.Request.Action = "precopy-release"
	if _, err := a.applyPeerHA(ctx, b); err == nil || !strings.Contains(err.Error(), "lost binding") || sealed.Load() != b.Request.OperationID {
		t.Fatal("expected sealed release with failed binding", err)
	}
	if _, err := db.ExecContext(ctx, `DROP TRIGGER lose_bind`); err != nil {
		t.Fatal(err)
	}
	abort := b
	abort.Request.Action, abort.ReturnBinding, abort.ReturnCommit, abort.Digest = "precopy-abort", "", "", ""
	if _, err := a.applyPeerHA(ctx, abort); err == nil || !strings.Contains(err.Error(), "unconfirmed peer HA abort") {
		t.Fatal("sealed return must reject abort", err)
	}
	if got, err := a.store.HAForName(ctx, vm.Name); err != nil || got != op {
		t.Fatal("lost standby after failed binding", got, err)
	}
	for _, action := range []string{"precopy-release", "down", "retire"} {
		if action != "precopy-release" {
			b.Request.PreCopy = nil
		}
		b.Request.Action = action
		if _, err := a.applyPeerHA(ctx, b); err != nil {
			t.Fatal(action, err)
		}
		before := calls.Load()
		bad := b
		bad.Digest = strings.Repeat("c", 64)
		if _, err := a.applyPeerHA(ctx, bad); err == nil || before != calls.Load() {
			t.Fatal(action, "changed digest accepted")
		}
		if err := a.store.InterruptHA(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := a.applyPeerHA(ctx, b); err != nil {
			t.Fatal(action, "lost reply", err)
		}
	}
	if got, err := a.store.HARetired(ctx, op.ResourceID); err != nil || got.ID != b.Request.OperationID {
		t.Fatal(got, err)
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
		_ = json.NewEncoder(w).Encode(vmrunner.HAResult{Set: q.Set, RoundID: q.ID, RoundAction: q.Action, Step: "supported", BootID: boot, PoolAdmission: true})
	})
	for i, name := range []string{"slow", "restarted", "rebooted", "unavailable"} {
		preparedHAEnable(t, &a, name, i)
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

func runningHAEnable(t *testing.T, a *App, name string, i int) (store.HAOperation, haBinding) {
	t.Helper()
	ctx := t.Context()
	vm := serviceTestInstance(name, model.StateReady, time.Now())
	vm.StartRequestID, vm.StartBootID, vm.FirecrackerPID = uuid.NewString(), uuid.NewString(), 1234+i
	vm.NetworkCIDR, vm.GuestMAC = fmt.Sprintf("172.28.%d.0/30", i), fmt.Sprintf("02:fc:aa:bb:cc:%02x", i)
	if err := a.store.CreateInstance(ctx, vm); err != nil {
		t.Fatal(err)
	}
	key := store.HAEnableRequest{ID: uuid.NewString(), Actor: "ops", InstanceID: vm.ID, Name: name, Source: "a", Target: "b", Topology: a.cfg.HA.Digest()}
	b := haBinding{Interval: time.Second, Config: []byte(fmt.Sprintf(`{"name":%q,"instance_id":%q,"root_bytes":4096,"backup_series":"db","cidr":%q,"mac":%q}`, name, vm.ID, vm.NetworkCIDR, vm.GuestMAC))}
	b.bindEnable(vm, key.ID, 0, key.Topology, []provision.VolumeInfo{{ID: "root", SizeBytes: 4096}})
	b.Request.Set.ResourceID = uuid.NewString()
	b.Request.PreCopy = &vmrunner.HAPreCopy{Version: 1, Direction: "enable", Actor: key.Actor, Series: "db"}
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
	return op, b
}

func preparedHAEnable(t *testing.T, a *App, name string, i int) (store.HAOperation, haBinding) {
	t.Helper()
	ctx := t.Context()
	op, b := runningHAEnable(t, a, name, i)
	id := uuid.NewString()
	op, err := a.store.BeginHARound(ctx, op, id, op.Actor, 0)
	if err != nil {
		t.Fatal(err)
	}
	state, _ := json.Marshal(haRoundState{Set: b.Request.Set, Parent: id, Started: time.Now().Add(-time.Hour), FullPass: time.Minute, Boots: [3]string{"original", "b", "w"}, Result: &vmrunner.HADataResult{}})
	for _, step := range []string{"copying", "dirty", "prepared"} {
		op, err = a.store.SaveHARound(ctx, op, id, step, string(state))
		if err != nil {
			t.Fatal(err)
		}
	}
	return op, b
}

func TestHARoundAllocationRetry(t *testing.T) {
	for _, lost := range []string{"allocate-0", "allocate-1", "allocate-2", "configure-2"} {
		t.Run(lost, func(t *testing.T) {
			ctx := t.Context()
			a := App{cfg: loadServiceTestConfig(t, nil), store: newServiceTestStore(t), log: slog.Default(), migrationDial: (&net.Dialer{}).DialContext}
			a.cfg.Hostname = "a"
			a.cfg.HA = &config.HA{Data: [2]config.HANode{{Name: "a"}, {Name: "b"}}, Witness: config.HANode{Name: "w"}}
			id := uuid.NewString()
			placements := [3]vmrunner.HAPlacement{}
			for i := range placements {
				placements[i] = vmrunner.HAPlacement{Port: 7789 + i, Minors: []int{i}}
			}
			var dropped, reboot atomic.Bool
			var reserves, allocations, configures, copies atomic.Int32
			reply := func(node int, q vmrunner.HARoundRequest) *vmrunner.HAResult {
				if q.ID != id || q.Round != 0 || q.Digest != "" || q.Action != "check" && q.Parent != "" {
					t.Error("unexpected round", q)
				}
				steps := map[string]string{"probe": "supported", "reserve": "reserved", "allocate": "allocated", "configure": "configured", "link": "linked", "ready": "ready", "bootstrap": "initialized", "synced": "synced", "check": "checked", "copy": "prepared"}
				r := vmrunner.HAResult{Step: steps[q.Action], RoundID: q.ID, RoundAction: q.Action, Set: q.Set, BootID: fmt.Sprint(node), PoolAdmission: true, WitnessFirst: true}
				switch q.Action {
				case "probe":
					if reboot.Load() && node == 2 {
						r.BootID = "restarted"
					}
				case "reserve":
					reserves.Add(1)
					r.Set.Nodes[node] = placements[node]
				case "allocate":
					allocations.Add(1)
					if !reflect.DeepEqual(q.Set.Nodes, placements) {
						t.Error("lost saved placement", q.Set)
					}
				case "configure":
					configures.Add(1)
				case "copy":
					copies.Add(1)
					r.Data = &vmrunner.HADataResult{Digest: strings.Repeat("a", 64), Disks: []vmrunner.HADataDisk{{ID: "root", WrittenBytes: 4096, ReadBytes: 4096, VerifiedBytes: 4096}}}
				}
				if fmt.Sprintf("%s-%d", q.Action, node) == lost && !dropped.Swap(true) {
					return nil
				}
				return &r
			}
			standby := App{cfg: a.cfg, store: newServiceTestStore(t)}
			standby.cfg.Hostname = "b"
			var peerCalls atomic.Int32
			var badBoot, badJournal atomic.Bool
			standby.cfg.VMRunnerSocketPath = serviceTestColdRunner(t, func(w http.ResponseWriter, r *http.Request) {
				peerCalls.Add(1)
				var q vmrunner.HARoundRequest
				if json.NewDecoder(r.Body).Decode(&q) != nil {
					t.Error("unexpected standby request")
					return
				}
				if badJournal.Load() && q.Action == "allocate" {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusConflict)
					_ = json.NewEncoder(w).Encode(map[string]string{"error": "HA allocation receipt mismatch"})
					return
				}
				if res := reply(1, q); res != nil {
					if badBoot.Load() {
						res.BootID = "restarted"
					}
					_ = json.NewEncoder(w).Encode(res)
				}
			})
			for i, peer := range []*config.HANode{&a.cfg.HA.Data[1], &a.cfg.HA.Witness} {
				testHAPeer(t, peer, func(s gssh.Session) {
					var b haBinding
					if json.NewDecoder(s).Decode(&b) != nil || b.Round == nil {
						t.Error("unexpected peer request")
						return
					}
					if i == 0 {
						r, err := standby.applyPeerHA(ctx, b)
						if err == nil {
							_ = json.NewEncoder(s).Encode(r)
						} else {
							t.Log(err)
							_ = s.Exit(1)
						}
						return
					}
					if r := reply(i+1, *b.Round); r != nil {
						_ = json.NewEncoder(s).Encode(r)
					}
				})
			}
			a.cfg.VMRunnerSocketPath = serviceTestColdRunner(t, func(w http.ResponseWriter, r *http.Request) {
				var q vmrunner.HARoundRequest
				if json.NewDecoder(r.Body).Decode(&q) != nil {
					t.Error("unexpected runner request")
					return
				}
				if res := reply(0, q); res != nil {
					_ = json.NewEncoder(w).Encode(res)
				}
			})
			op, b := runningHAEnable(t, &a, "db", 0)
			peer := op
			peer.Actor, peer.Phase = "node:", "pending"
			var identity store.HAStandbyIdentity
			if err := json.Unmarshal(b.Config, &identity); err != nil {
				t.Fatal(err)
			}
			if err := standby.store.BeginHAPreCopy(ctx, peer, "", nil, &identity); err != nil {
				t.Fatal(err)
			}
			if err := standby.store.SetHAPreCopyPhase(ctx, peer, "running"); err != nil {
				t.Fatal(err)
			}
			run := func(request string) error {
				_, err := a.cmdHAPreCopy(ctx, op.Actor, commandRequest{args: []string{"ha", "sync", op.ID, "--round", "0", "--request-id", request}})
				return err
			}
			if err := run(id); err == nil || !dropped.Load() {
				t.Fatal("expected lost reply", err)
			}
			if err := standby.store.InterruptHA(ctx); err != nil {
				t.Fatal(err)
			}
			before := allocations.Load()
			if err := run(uuid.NewString()); err == nil {
				t.Fatal("new sync accepted")
			}
			if lost == "configure-2" {
				if err := run(id); err == nil || configures.Load() != 1 || allocations.Load() != before || reserves.Load() != 3 {
					t.Fatal("retried beyond allocation", err)
				}
				return
			}
			interrupted, err := standby.store.HAForName(ctx, op.Name)
			if err != nil || interrupted.Phase != "recovery_required" || interrupted.RoundData == "" {
				t.Fatal("missing interrupted standby", interrupted, err)
			}
			b.Request.Action = "precopy-reserve"
			round := vmrunner.HARoundRequest{ID: id, Action: "allocate", Set: b.Request.Set}
			round.Set.Nodes = placements
			for _, field := range []string{"job", "sync", "placement", "round", "parent", "digest", "reserve", "configure", "check"} {
				bad, q := b, round
				bad.Round = &q
				switch field {
				case "job":
					bad.Interval++
				case "sync":
					q.ID = uuid.NewString()
				case "placement":
					q.Set.Nodes[2].Port++
				case "round":
					q.Round++
				case "parent":
					q.Parent = id
				case "digest":
					q.Digest = strings.Repeat("a", 64)
				default:
					q.Action = field
				}
				calls := peerCalls.Load()
				if _, err := standby.applyPeerHA(ctx, bad); err == nil || calls != peerCalls.Load() {
					t.Fatal("invalid standby replay reached runner", field, err)
				}
			}
			b.Round = &round
			badJournal.Store(true)
			if _, err := standby.applyPeerHA(ctx, b); err == nil || !strings.Contains(err.Error(), "receipt mismatch") {
				t.Fatal("ignored target journal", err)
			}
			badJournal.Store(false)
			badBoot.Store(true)
			round.Action = "probe"
			if _, err := standby.applyPeerHA(ctx, b); err == nil {
				t.Fatal("changed standby boot accepted")
			}
			badBoot.Store(false)
			reboot.Store(true)
			if err := run(id); err == nil || !strings.Contains(err.Error(), "host restarted") || allocations.Load() != before {
				t.Fatal("changed boot accepted", err)
			}
			if got, err := standby.store.HAForName(ctx, op.Name); err != nil || got != interrupted {
				t.Fatal("probe or failed allocation unfenced standby", got, err)
			}
			reboot.Store(false)
			for range 2 {
				if err := run(id); err != nil {
					t.Fatal(err)
				}
			}
			if got, err := a.store.HAOperation(ctx, id); err != nil || got.Phase != "completed" || got.Step != "prepared" || got.Round != 1 || reserves.Load() != 3 || allocations.Load() != before+3 || configures.Load() != 3 || copies.Load() != 1 {
				t.Fatal("unexpected sync replay", got, err, reserves.Load(), allocations.Load(), configures.Load(), copies.Load())
			}
			if got, err := standby.store.HAForName(ctx, op.Name); err != nil || got.Phase != "running" || got.RoundData != "" {
				t.Fatal("standby allocation window not closed", got, err)
			}
			if err := standby.store.InterruptHA(ctx); err != nil {
				t.Fatal(err)
			}
			round.Action = "allocate"
			if _, err := standby.applyPeerHA(ctx, b); err == nil || allocations.Load() != before+3 {
				t.Fatal("reopened configured standby", err)
			}
		})
	}
}

func TestHACommitLegacySource(t *testing.T) {
	a := App{cfg: loadServiceTestConfig(t, nil), store: newServiceTestStore(t), migrationDial: (&net.Dialer{}).DialContext}
	a.cfg.Hostname = "a"
	a.cfg.HA = &config.HA{Data: [2]config.HANode{{Name: "a"}, {Name: "b"}}, Witness: config.HANode{Name: "w"}}
	reply := func(q vmrunner.HARoundRequest, boot string) vmrunner.HAResult {
		step := map[string]string{"probe": "supported", "check": "checked", "copy": "prepared", "commit-probe": "gated"}[q.Action]
		r := vmrunner.HAResult{Step: step, RoundID: q.ID, RoundAction: q.Action, Set: q.Set, BootID: boot, PoolAdmission: true}
		if q.Action == "copy" {
			r.Data = &vmrunner.HADataResult{Digest: strings.Repeat("a", 64), Disks: []vmrunner.HADataDisk{{ID: "root"}}}
		}
		return r
	}
	for _, peer := range []*config.HANode{&a.cfg.HA.Data[1], &a.cfg.HA.Witness} {
		testHAPeer(t, peer, func(s gssh.Session) {
			var b haBinding
			if json.NewDecoder(s).Decode(&b) != nil || b.Round == nil {
				t.Error("unexpected HA probe")
				return
			}
			_ = json.NewEncoder(s).Encode(reply(*b.Round, peer.Name))
		})
	}
	a.cfg.VMRunnerSocketPath = serviceTestColdRunner(t, func(w http.ResponseWriter, r *http.Request) {
		var q vmrunner.HARoundRequest
		if r.URL.Path != "/vm/ha-round-v1" || json.NewDecoder(r.Body).Decode(&q) != nil {
			t.Error("unexpected guest action", r.URL.Path)
			return
		}
		_ = json.NewEncoder(w).Encode(reply(q, "original"))
	})
	op, b := preparedHAEnable(t, &a, "db", 0)
	b.Budget = time.Minute
	got, err := a.commitHA(t.Context(), op, b, uuid.NewString(), op.Round)
	if err == nil || !strings.Contains(err.Error(), "invalid HA round commit-probe receipt on node 0") || got.Step != "prepared" || got.Round != 2 {
		t.Fatal("legacy source did not block before stop", got.Step, got.Round, err)
	}
	if vm, err := a.store.GetInstance(t.Context(), op.Name); err != nil || vm.State != model.StateReady || vm.FirecrackerPID != 1234 {
		t.Fatal("guest changed", vm.State, vm.FirecrackerPID, err)
	}
}

func TestHARoundBudget(t *testing.T) {
	start := time.Unix(100, 0)
	s := haRoundState{Started: start, Confirmed: start.Add(2 * time.Second), Set: vmrunner.HASet{Sizes: []int64{16 << 20}}, Result: &vmrunner.HADataResult{Disks: []vmrunner.HADataDisk{{WrittenBytes: 4 << 20}}}}
	b := haBinding{Request: vmrunner.HARequest{PreCopy: &vmrunner.HAPreCopy{Direction: "enable"}, Disks: []vmrunner.HADisk{{}}}}
	estimate := func(previous time.Time, budget time.Duration) string {
		b.Budget = budget
		return s.estimate(previous, b, "ha", transfer.Budget{})
	}
	if got := estimate(time.Time{}, time.Hour); !strings.HasPrefix(got, "unknown") {
		t.Fatal("priced first round", got)
	}
	previous := start.Add(-time.Minute)
	if got := estimate(previous, time.Hour); !strings.HasPrefix(got, "unknown") {
		t.Fatal("accepted legacy round without full pass", got)
	}
	if got := estimate(previous, 0); got != "20s" {
		t.Fatal("blocked unbudgeted legacy round", got)
	}
	s.FullPass = 2 * time.Second
	if got := estimate(previous, 20*time.Second); got != "20s" {
		t.Fatal("rejected exact budget", got)
	}
	if got := estimate(previous, 20*time.Second-time.Nanosecond); !strings.HasPrefix(got, "over budget:") {
		t.Fatal("accepted insufficient budget", got)
	}
	if got := estimate(start.Add(-time.Second), 0); got != "not converging" {
		t.Fatal("ignored dirty growth", got)
	}
	s.Result.Disks[0].WrittenBytes = 16 << 20
	if got := estimate(previous, time.Hour); got != "not converging" {
		t.Fatal("accepted full rewrite", got)
	}
}

func TestHARoundIdleEnable(t *testing.T) {
	// A large, idle Btrfs image and thin LV need no target readback.
	start := time.Unix(10000, 0)
	s := haRoundState{Started: start, Confirmed: start.Add(time.Second), FullPass: 25 * time.Minute,
		Set: vmrunner.HASet{Sizes: []int64{32 << 30, 96 << 30}}, Result: &vmrunner.HADataResult{Disks: []vmrunner.HADataDisk{{}, {}}}}
	b := haBinding{Budget: time.Minute, Request: vmrunner.HARequest{PreCopy: &vmrunner.HAPreCopy{Direction: "enable"},
		Disks: []vmrunner.HADisk{{}, {Block: vmrunner.BlockVolume{Token: "lv", Storage: "thin"}}}}}
	previous := start.Add(-time.Hour)
	limits := transfer.Budget{Rates: map[string][4]int64{"ha": {64 << 20}}}
	if got := s.estimate(previous, b, "ha", limits); got != "17.5s" {
		t.Fatal("charged idle enable for a full scan", got)
	}
	// 1280 MiB of readback at 64 MiB/s alone raises the estimate to 65s.
	s.Result.Disks[1] = vmrunner.HADataDisk{ReadBytes: 1280 << 20, WrittenBytes: 1280 << 20, VerifiedBytes: 1280 << 20}
	if got := s.estimate(previous, b, "ha", limits); !strings.HasPrefix(got, "over budget:") {
		t.Fatal("ignored changed-block readback", got)
	}
	s.Result.Disks[1] = vmrunner.HADataDisk{ReadBytes: 96 << 30}
	limits.Rates["thin"] = [4]int64{64 << 20}
	if got := s.estimate(previous, b, "ha", limits); !strings.HasPrefix(got, "over budget:") {
		t.Fatal("ignored source scan without writes", got)
	}
}

func TestHARoundDisableStaleOriginal(t *testing.T) {
	const size = 32 << 30
	start := time.Unix(10000, 0)
	s := haRoundState{Started: start, Confirmed: start.Add(3 * time.Minute), FullPass: 4 * time.Minute,
		Set: vmrunner.HASet{Sizes: []int64{size}}, Result: &vmrunner.HADataResult{Disks: []vmrunner.HADataDisk{{ReadBytes: size, VerifiedBytes: size}}}}
	b := haBinding{Budget: 8 * time.Minute, Request: vmrunner.HARequest{PreCopy: &vmrunner.HAPreCopy{Direction: "disable"}, Disks: []vmrunner.HADisk{{}}}}
	previous := start.Add(-time.Hour)
	if got := s.estimate(previous, b, "ha", transfer.Budget{}); !strings.HasPrefix(got, "over budget:") {
		t.Fatal("ignored additional stopped reads and restore", got)
	}
	// An unchanged private candidate says nothing about the original LV.
	b.Request.Disks[0].Block = vmrunner.BlockVolume{Token: "lv", Storage: "slow"}
	b.Budget = 30 * time.Minute
	limits := transfer.Budget{Rates: map[string][4]int64{"": {512 << 20, 512 << 20}, "slow": {128 << 20, -1}}}
	if got := s.estimate(previous, b, "ha", limits); !strings.HasPrefix(got, "unknown") {
		t.Fatal("priced unmeasured original writes", got)
	}
	limits.Rates["slow"] = [4]int64{128 << 20, 16 << 20}
	if got := s.estimate(previous, b, "ha", limits); !strings.HasPrefix(got, "over budget:") {
		t.Fatal("ignored full original rewrite", got)
	}
	b.Budget = time.Hour
	// Candidate: 3*64s. Restore and retire: 2*64s + 3*256s + 2048s.
	if got := s.estimate(previous, b, "ha", limits); got != (15*time.Second + 288*time.Second + 2944*time.Second).String() {
		t.Fatal("incorrect stopped I/O accounting", got)
	}
}
