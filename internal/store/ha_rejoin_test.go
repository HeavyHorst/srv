package store

import (
	"slices"
	"testing"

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
