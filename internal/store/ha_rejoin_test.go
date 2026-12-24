package store

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestHARejoin(t *testing.T) {
	for _, takeover := range []bool{true, false} {
		ctx := t.Context()
		a, b := newTestStore(t), newTestStore(t)
		initial := beginTestHA(t, a)
		inst, err := a.GetInstance(ctx, initial.Name)
		if err != nil {
			t.Fatal(err)
		}
		if err := b.BeginHAStandby(ctx, initial, HAStandbyIdentity{inst.NetworkCIDR, inst.GuestMAC, inst.TailnetNodeID, inst.BackupSeries()}); err != nil {
			t.Fatal(err)
		}
		old := advanceTestHA(t, a, initial, "reserved", "allocated", "configured", "ready", "bootstrap", "synced", "copied", "owned")
		peer := advanceTestHA(t, b, initial, "reserved", "allocated", "configured", "ready", "standby")
		if _, err := b.BeginHARejoin(ctx, peer, uuid.NewString(), "ops", peer.Target, `{}`); err == nil {
			t.Fatal("standby claimed ownership")
		}
		if takeover {
			pending, err := b.BeginHATakeover(ctx, peer, uuid.NewString(), "ops")
			if err != nil {
				t.Fatal(err)
			}
			promoting, err := b.PromoteHATakeover(ctx, pending, `{"proof":true}`)
			if err != nil {
				t.Fatal(err)
			}
			if err := b.MaterializeHA(ctx, promoting, inst, VMPolicy{}); err != nil {
				t.Fatal(err)
			}
			peer, err = b.AdvanceHA(ctx, promoting, "owned", "completed", promoting.Payload)
			if err != nil {
				t.Fatal(err)
			}
		} else {
			// The other direction already has the surviving owner and no VM on the standby.
			a, b, old, peer = b, a, peer, old
		}
		id := uuid.NewString()
		for _, tc := range []struct {
			s           *Store
			prev        HAOperation
			step, wrong string
		}{{a, old, "standby", "owned"}, {b, peer, "owned", "standby"}} {
			s := tc.s
			if takeover {
				if _, err := s.db.ExecContext(ctx, `UPDATE instances SET state='running', firecracker_pid=42 WHERE id=?`, inst.ID); err != nil {
					t.Fatal(err)
				}
			}
			want := tc.prev
			want.Source, want.Target, want.Generation = peer.Source, peer.Target, peer.Generation
			want.ID, want.Actor, want.Payload = id, "admin", `{"binding":"`+id+`"}`
			want.Action, want.Phase, want.Step = "rejoin", "running", "reserved"
			op, err := s.BeginHARejoin(ctx, tc.prev, id, want.Actor, peer.Source, want.Payload)
			if err != nil || op != want {
				t.Fatal(op, err)
			}
			if _, err := s.CompleteHARejoin(ctx, op, tc.step); err == nil {
				t.Fatal("completed before isolation")
			}
			for _, step := range []string{"reserved", "isolated"} {
				if takeover {
					if err := s.InterruptHA(ctx); err != nil {
						t.Fatal(err)
					}
					if _, err := s.MarkHAIsolated(ctx, op); err == nil {
						t.Fatal("marked stale receipt")
					}
					if _, err := s.CompleteHARejoin(ctx, op, tc.step); err == nil {
						t.Fatal("completed stale receipt")
					}
					want.Phase = "recovery_required"
					op, err = s.HAForName(ctx, inst.Name)
					if err != nil || op != want {
						t.Fatal(op, err)
					}
				}
				if step == "reserved" {
					want.Phase, want.Step = "running", "isolated"
					op, err = s.MarkHAIsolated(ctx, op)
					if err != nil || op != want {
						t.Fatal(op, err)
					}
				}
			}
			if _, err := s.MarkHAConnecting(ctx, op); err == nil {
				t.Fatal("connected a stopped rejoin")
			}
			if _, err := s.CompleteHARejoin(ctx, op, tc.wrong); err == nil {
				t.Fatal("wrong role", tc.wrong)
			}
			if takeover && s == a {
				if _, err := s.CompleteHARejoin(ctx, op, tc.step); err == nil {
					t.Fatal("completed with stale runtime")
				}
				if _, err := s.db.ExecContext(ctx, `UPDATE instances SET state='stopped', firecracker_pid=0 WHERE id=?`, inst.ID); err != nil {
					t.Fatal(err)
				}
			}
			want.Phase, want.Step = "completed", tc.step
			if got, err := s.CompleteHARejoin(ctx, op, tc.step); err != nil || got != want {
				t.Fatal(got, err)
			}
			if _, err := s.CompleteHARejoin(ctx, op, tc.step); err == nil {
				t.Fatal("duplicate completion")
			}
		}
	}
}

const livePayload = `{"live_rejoin":{"version":1,"owner":{"request_id":"start","boot_id":"boot","pid":42,"ticks":77},"boots":["boot","peer","witness"]}}`

func TestHARejoinStopped(t *testing.T) {
	for _, step := range []string{"reserved", "isolated", "connecting"} {
		t.Run(step, func(t *testing.T) {
			ctx := t.Context()
			s := newTestStore(t)
			prev := advanceTestHA(t, s, beginTestHA(t, s), "reserved", "allocated", "configured", "ready", "bootstrap", "synced", "copied", "owned")
			set := func(state string, pid int) {
				t.Helper()
				if _, err := s.db.ExecContext(ctx, `UPDATE instances SET state=?, firecracker_pid=?, start_request_id='start', start_boot_id='boot' WHERE id=?`, state, pid, prev.InstanceID); err != nil {
					t.Fatal(err)
				}
			}
			set("ready", 42)
			payload := strings.TrimSuffix(livePayload, `}}`) + `,"extra":9007199254740993},"config":{"x":true}}`
			stopped := strings.Replace(payload, `"extra":9007199254740993`, `"extra":9007199254740993,"stopped":true`, 1)
			id := uuid.NewString()
			if _, err := s.BeginHARejoin(ctx, prev, id, "ops", prev.Source, stopped); err == nil {
				t.Fatal("reserved stopped receipt against ready VM")
			}
			op, err := s.BeginHARejoin(ctx, prev, id, "ops", prev.Source, payload)
			if err != nil {
				t.Fatal(err)
			}
			if step != "reserved" {
				op, err = s.MarkHAIsolated(ctx, op)
				if err != nil {
					t.Fatal(err)
				}
			}
			if step == "connecting" {
				op, err = s.MarkHAConnecting(ctx, op)
				if err != nil {
					t.Fatal(err)
				}
			}
			if _, err := s.MarkHARejoinStopped(ctx, op); err == nil {
				t.Fatal("marked ready VM stopped")
			}
			set("stopped", 42)
			if _, err := s.MarkHARejoinStopped(ctx, op); err == nil {
				t.Fatal("ignored stale PID")
			}
			set("stopped", 0)
			forged := op
			forged.Actor = "other"
			if _, err := s.MarkHARejoinStopped(ctx, forged); err == nil {
				t.Fatal("accepted changed actor")
			}
			want := op
			want.Payload = stopped
			if got, err := s.MarkHARejoinStopped(ctx, op); err != nil || got != want {
				t.Fatal(got, err)
			}
			if _, err := s.MarkHARejoinStopped(ctx, op); err == nil {
				t.Fatal("accepted stale payload")
			}
			advance := func(op HAOperation) (HAOperation, error) {
				switch op.Step {
				case "reserved":
					return s.MarkHAIsolated(ctx, op)
				case "isolated":
					return s.MarkHAConnecting(ctx, op)
				default:
					return s.CompleteHARejoin(ctx, op, "owned")
				}
			}
			set("ready", 42)
			for _, stale := range []HAOperation{op, want} {
				if _, err := advance(stale); err == nil {
					t.Fatal("accepted old start after stop", stale)
				}
			}
			if got, err := s.HAForName(ctx, op.Name); err != nil || got != want {
				t.Fatal(got, err)
			}
			set("stopped", 0)
			if got, err := advance(want); err != nil || got.Payload != stopped || !got.LiveRejoin {
				t.Fatal(got, err)
			}
		})
	}
}

func TestHARejoinStoppedCatchUp(t *testing.T) {
	ctx := t.Context()
	a, b := newTestStore(t), newTestStore(t)
	initial := beginTestHA(t, a)
	inst, err := a.GetInstance(ctx, initial.Name)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.BeginHAStandby(ctx, initial, HAStandbyIdentity{inst.NetworkCIDR, inst.GuestMAC, inst.TailnetNodeID, inst.BackupSeries()}); err != nil {
		t.Fatal(err)
	}
	owner := advanceTestHA(t, a, initial, "reserved", "allocated", "configured", "ready", "bootstrap", "synced", "copied", "owned")
	peer := advanceTestHA(t, b, initial, "reserved", "allocated", "configured", "ready", "standby")
	stopped := strings.TrimSuffix(livePayload, `}}`) + `,"stopped":true}}`
	id := uuid.NewString()
	op, err := a.BeginHARejoin(ctx, owner, id, "ops", owner.Source, stopped)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := a.RestoreHAConnecting(ctx, op); err != nil || got.Payload != stopped || got.Step != "connecting" {
		t.Fatal(got, err)
	}
	op, err = b.BeginHARejoin(ctx, peer, id, "node", owner.Source, livePayload)
	if err != nil {
		t.Fatal(err)
	}
	op, err = b.MarkHARejoinStopped(ctx, op)
	if err != nil || op.Payload != stopped {
		t.Fatal(op, err)
	}
	op, err = b.MarkHAIsolated(ctx, op)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := b.CompleteHARejoin(ctx, op, "standby"); err != nil || got.Payload != stopped {
		t.Fatal(got, err)
	}
}

func TestHARejoinLiveOwner(t *testing.T) {
	ctx := t.Context()
	s := newTestStore(t)
	prev := advanceTestHA(t, s, beginTestHA(t, s), "reserved", "allocated", "configured", "ready", "bootstrap", "synced", "copied", "owned")
	id := uuid.NewString()
	set := func(fields string) {
		t.Helper()
		if _, err := s.db.ExecContext(ctx, `UPDATE instances SET `+fields+` WHERE id=?`, prev.InstanceID); err != nil {
			t.Fatal(err)
		}
	}
	set(`start_request_id='start', start_boot_id='boot', firecracker_pid=42`)
	if _, err := s.BeginHARejoin(ctx, prev, id, "ops", prev.Source, livePayload); err == nil {
		t.Fatal("reserved non-ready owner")
	}
	set(`state='ready'`)
	for _, payload := range []string{
		`{"live_rejoin":null}`,
		strings.Replace(livePayload, `"version":1`, `"version":2`, 1),
		strings.Replace(livePayload, `,"witness"`, "", 1),
		strings.Replace(livePayload, `"ticks":77`, `"ticks":0`, 1),
	} {
		if _, err := s.BeginHARejoin(ctx, prev, id, "ops", prev.Source, payload); err == nil {
			t.Fatal("accepted invalid live binding", payload)
		}
	}
	op, err := s.BeginHARejoin(ctx, prev, id, "ops", prev.Source, livePayload)
	if err != nil || !op.LiveRejoin {
		t.Fatal(op, err)
	}
	set(`start_request_id='other'`)
	if _, err := s.RestoreHAConnecting(ctx, op); err == nil {
		t.Fatal("restored authorization for a new start")
	}
	if _, err := s.MarkHAIsolated(ctx, op); err == nil {
		t.Fatal("isolated changed start")
	}
	set(`start_request_id='start'`)
	op, err = s.MarkHAIsolated(ctx, op)
	if err != nil {
		t.Fatal(err)
	}
	for _, live := range []bool{true, false} {
		forged := op
		forged.LiveRejoin = live
		if _, err := s.CompleteHARejoin(ctx, forged, "owned"); err == nil {
			t.Fatal("skipped connecting")
		}
	}
	set(`start_boot_id='other'`)
	if _, err := s.MarkHAConnecting(ctx, op); err == nil {
		t.Fatal("connected changed boot")
	}
	set(`start_boot_id='boot'`)
	op, err = s.AdvanceHA(ctx, op, op.Step, "recovery_required", op.Payload)
	if err != nil {
		t.Fatal(err)
	}
	op, err = s.MarkHAConnecting(ctx, op)
	if err != nil || op.Step != "connecting" || op.Phase != "running" {
		t.Fatal(op, err)
	}
	if err := s.InterruptHA(ctx); err != nil {
		t.Fatal(err)
	}
	op.Phase = "recovery_required"
	if got, err := s.HAForName(ctx, prev.Name); err != nil || got != op {
		t.Fatal(got, err)
	}
	set(`firecracker_pid=43`)
	if _, err := s.CompleteHARejoin(ctx, op, "owned"); err == nil {
		t.Fatal("completed changed PID")
	}
	set(`state='stopped', firecracker_pid=0, restart_policy='always', restart_due=100`)
	if ok, err := s.BeginRestart(ctx, op.InstanceID, time.Unix(100, 0)); err != nil || ok {
		t.Fatal("automatic start during live rejoin", ok, err)
	}
	if p, err := s.VMPolicy(ctx, op.InstanceID); err != nil || p.RestartDue != 100 {
		t.Fatal("fenced restart changed deadline", p, err)
	}
	set(`state='ready', firecracker_pid=42`)
	op, err = s.CompleteHARejoin(ctx, op, "owned")
	if err != nil || !op.LiveRejoin || op.Payload != livePayload {
		t.Fatal(op, err)
	}
	data, err := json.Marshal(op)
	var replay HAOperation
	if err != nil || json.Unmarshal(data, &replay) != nil || !replay.LiveRejoin || replay.Payload != "" {
		t.Fatal(string(data), err)
	}
	set(`state='stopped', firecracker_pid=0, restart_due=100`)
	if ok, err := s.BeginRestart(ctx, op.InstanceID, time.Unix(100, 0)); err != nil || !ok {
		t.Fatal("blocked due restart after completion", ok, err)
	}
}

func TestHARejoinLiveDisplacedOwner(t *testing.T) {
	ctx := t.Context()
	s := newTestStore(t)
	prev := advanceTestHA(t, s, beginTestHA(t, s), "reserved", "allocated", "configured", "ready", "bootstrap", "synced", "copied", "owned")
	op, err := s.BeginHARejoin(ctx, prev, uuid.NewString(), "ops", prev.Target, livePayload)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.BeginHATransition(ctx, prev, uuid.NewString(), "ops", "recover"); err == nil {
		t.Fatal("recovery during rejoin")
	}
	if _, err := s.RestoreHAConnecting(ctx, op); err == nil {
		t.Fatal("displaced owner restored authorization")
	}
	op, err = s.MarkHAIsolated(ctx, op)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.MarkHAConnecting(ctx, op); err == nil {
		t.Fatal("displaced owner authorized connection")
	}
	op, err = s.CompleteHARejoin(ctx, op, "standby")
	if err != nil || !op.LiveRejoin || op.Generation != prev.Generation+1 {
		t.Fatal(op, err)
	}
}

func TestHARejoinReservation(t *testing.T) {
	ctx := t.Context()
	s := newTestStore(t)
	prev := advanceTestHA(t, s, beginTestHA(t, s), "reserved", "allocated", "configured", "ready", "bootstrap", "synced", "copied", "owned")
	id := uuid.NewString()
	stale := prev
	stale.Payload = "{}"
	for _, bad := range []struct {
		prev                      HAOperation
		id, actor, owner, payload string
	}{
		{stale, id, "ops", "b", `{"new":true}`},
		{prev, prev.ID, "ops", "b", "{}"},
		{prev, "bad", "ops", "b", "{}"},
		{prev, id, "", "b", "{}"},
		{prev, id, "ops", "c", "{}"},
		{prev, id, "ops", "b", "{"},
		{prev, id, "ops", "b", prev.Payload},
	} {
		if _, err := s.BeginHARejoin(ctx, bad.prev, bad.id, bad.actor, bad.owner, bad.payload); err == nil {
			t.Fatal("accepted invalid rejoin", bad)
		}
	}
	op, err := s.BeginHARejoin(ctx, prev, id, "ops", "b", "{}")
	if err != nil || s.CheckHAFence(ctx, prev.Name) == nil {
		t.Fatal("missing reservation", err)
	}
	for _, retry := range []string{id, uuid.NewString()} {
		if _, err := s.BeginHARejoin(ctx, prev, retry, "ops", "b", "{}"); err == nil {
			t.Fatal("reused predecessor")
		}
	}
	if _, _, err := s.BeginHATransition(ctx, prev, uuid.NewString(), "ops", "switch"); err == nil {
		t.Fatal("switched during rejoin")
	}
	if _, _, err := s.BeginHAFollowup(ctx, prev.ResourceID, op.Generation, uuid.NewString(), "ops", "disable"); err == nil {
		t.Fatal("disabled during rejoin")
	}
	if _, err := s.AdvanceHA(ctx, op, op.Step, "running", `{"changed":true}`); err == nil {
		t.Fatal("changed rejoin payload")
	}
	other := standbyRequest("cache")
	if err := s.BeginHAStandby(ctx, other, HAStandbyIdentity{CIDR: "172.29.1.0/30", MAC: "02:fc:aa:bb:cc:01", BackupSeries: other.InstanceID}); err != nil {
		t.Fatal(err)
	}
	other, err = s.HAForName(ctx, other.Name)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := s.HABindings(ctx); err != nil || !slices.Equal(got, []HAOperation{other, op}) {
		t.Fatal(got, err)
	}
}
