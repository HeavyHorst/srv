package store

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	"github.com/google/uuid"

	"srv/internal/model"
)

func transitionTestHA(t testing.TB, s *Store, prev HAOperation, id, action string) HAOperation {
	t.Helper()
	op, fresh, err := s.BeginHATransition(t.Context(), prev, id, "ops", action)
	want := prev
	want.ID, want.Actor, want.Action, want.Phase = id, "ops", action, "pending"
	if action == "switch" {
		want.Source, want.Target = prev.Target, prev.Source
		want.Generation++
	}
	if err != nil || !fresh || op != want {
		t.Fatal("unexpected transition", op, fresh, err)
	}
	return op
}

func TestHARejectSwitch(t *testing.T) {
	ctx := t.Context()
	s := newTestStore(t)
	owner := advanceTestHA(t, s, beginTestHA(t, s), "reserved", "allocated", "configured", "ready", "bootstrap", "synced", "copied", "owned")
	op := transitionTestHA(t, s, owner, uuid.NewString(), "switch")
	stale := owner
	stale.Payload = "{}"
	if s.RejectHASwitch(ctx, op, stale) == nil {
		t.Fatal("restored stale owner")
	}
	if err := s.RejectHASwitch(ctx, op, owner); err != nil {
		t.Fatal(err)
	}
	if got, err := s.HAForName(ctx, owner.Name); err != nil || got != owner {
		t.Fatal("lost original owner", got, err)
	}
	if got, fresh, err := s.BeginHATransition(ctx, owner, op.ID, op.Actor, "switch"); err != nil || fresh || got.Phase != "failed" {
		t.Fatal("replayed rejected switch", got, fresh, err)
	}
	next := transitionTestHA(t, s, owner, uuid.NewString(), "switch")
	active := advanceTestHA(t, s, next, "releasing")
	if s.RejectHASwitch(ctx, next, owner) == nil || s.RejectHASwitch(ctx, active, owner) == nil {
		t.Fatal("rolled back after release began")
	}
}

func TestHASwitchRoundTrip(t *testing.T) {
	ctx := t.Context()
	a, b := newTestStore(t), newTestStore(t)
	initial := beginTestHA(t, a)
	inst, err := a.GetInstance(ctx, initial.Name)
	if err != nil {
		t.Fatal(err)
	}
	identity := HAStandbyIdentity{inst.NetworkCIDR, inst.GuestMAC, inst.TailnetNodeID, inst.BackupSeries()}
	if err := b.BeginHAStandby(ctx, initial, identity); err != nil {
		t.Fatal(err)
	}
	owner := advanceTestHA(t, a, initial, "reserved", "allocated", "configured", "ready", "bootstrap", "synced", "copied", "owned")
	peer := advanceTestHA(t, b, initial, "reserved", "allocated", "configured", "ready", "standby")
	for range 2 {
		id := uuid.NewString()
		old := transitionTestHA(t, a, owner, id, "switch")
		next := transitionTestHA(t, b, peer, id, "switch")
		if b.MaterializeHA(ctx, next, inst, VMPolicy{}) == nil {
			t.Fatal("materialized before preparation")
		}
		next = advanceTestHA(t, b, next, "prepared")
		if next.Generation == 2 {
			if _, err := b.AdvanceHA(ctx, next, "acquiring", "running", "{}"); err == nil {
				t.Fatal("acquired without an instance")
			}
			stale := next
			stale.Payload = "{}"
			wrong := inst
			wrong.BackupSeriesID = uuid.NewString()
			if b.MaterializeHA(ctx, stale, inst, VMPolicy{}) == nil || b.MaterializeHA(ctx, next, wrong, VMPolicy{}) == nil ||
				b.MaterializeHA(ctx, next, inst, VMPolicy{Restart: "invalid"}) == nil {
				t.Fatal("accepted stale or invalid materialization")
			}
			if _, err := b.GetInstance(ctx, inst.Name); !errors.Is(err, sql.ErrNoRows) || b.CreateInstance(ctx, inst) == nil {
				t.Fatal("failed materialization changed reservation", err)
			}
		}
		policy := VMPolicy{Restart: "always", ShutdownSeconds: 32}
		if err := b.MaterializeHA(ctx, next, inst, policy); err != nil {
			t.Fatal(err)
		}
		if err := b.MaterializeHA(ctx, next, inst, VMPolicy{}); err != nil {
			t.Fatal(err)
		}
		if next.Generation == 3 {
			policy = VMPolicy{} // Original local configuration survives the return.
		}
		if got, err := b.VMPolicy(ctx, inst.ID); err != nil || got != policy {
			t.Fatal(got, err)
		}
		old = advanceTestHA(t, a, old, "releasing", "released")
		if old.Generation == 2 {
			if err := a.InterruptHA(ctx); err != nil {
				t.Fatal(err)
			}
			old.Phase = "recovery_required"
			stale := old
			stale.Payload = "{}"
			if _, err := a.ConfirmHARelease(ctx, stale, "{}"); err == nil {
				t.Fatal("stale release confirmation")
			}
			if _, err := a.AdvanceHA(ctx, old, "standby", "completed", "{}"); err == nil {
				t.Fatal("resumed interrupted switch")
			}
			peer, err = a.ConfirmHARelease(ctx, old, "{}")
			if err != nil || peer.Step != "standby" || peer.Phase != "completed" {
				t.Fatal(peer, err)
			}
			if _, err := a.ConfirmHARelease(ctx, old, "{}"); err == nil {
				t.Fatal("confirmed release twice")
			}
		} else {
			peer = advanceTestHA(t, a, old, "standby")
		}
		next = advanceTestHA(t, b, next, "acquiring")
		if next.Generation == 2 {
			next = advanceTestHA(t, b, next, "starting")
			if states, err := b.HAStates(ctx); err != nil || states[inst.ID] != "running" {
				t.Fatal("routed before guest readiness", states, err)
			}
		}
		owner = advanceTestHA(t, b, next, "owned")
		if got, err := a.GetInstance(ctx, inst.Name); err != nil || got != inst || a.CheckHAFence(ctx, inst.Name) == nil {
			t.Fatal("lost fenced standby", got, err)
		}
		a, b = b, a
		id = uuid.NewString()
		owner = advanceTestHA(t, a, transitionTestHA(t, a, owner, id, "recover"), "recovering", "owned")
		peer = advanceTestHA(t, b, transitionTestHA(t, b, peer, id, "recover"), "recovering", "standby")
	}
	for s, prev := range map[*Store]HAOperation{a: owner, b: peer} {
		d, fresh, err := s.BeginHAFollowup(ctx, prev.ResourceID, 3, uuid.NewString(), "ops", "disable")
		if err != nil || !fresh || d.Payload != prev.Payload {
			t.Fatal(d, err)
		}
		if s == a {
			d = advanceTestHA(t, s, d, "returning", "restored", "demoted")
		}
		d = advanceTestHA(t, s, d, "down")
		if s == b {
			busy := inst
			busy.State = model.StateReady
			if err := s.UpdateInstance(ctx, busy); err != nil {
				t.Fatal(err)
			}
			if _, err := s.AdvanceHA(ctx, d, "retired", "completed", "{}"); err == nil || s.CheckHAFence(ctx, inst.Name) == nil {
				t.Fatal("retired active standby")
			}
			if err := s.UpdateInstance(ctx, inst); err != nil {
				t.Fatal(err)
			}
		}
		advanceTestHA(t, s, d, "retired")
		got, err := s.GetInstance(ctx, inst.Name)
		if err != nil || got != inst || (s.CheckHAFence(ctx, inst.Name) != nil) != (s == b) {
			t.Fatal("invalid retirement", got, err)
		}
		reuse := initial
		reuse.ID, reuse.ResourceID = uuid.NewString(), uuid.NewString()
		if s == b && s.BeginHAStandby(ctx, reuse, identity) == nil {
			t.Fatal("reused unpurged standby")
		}
		p, fresh, err := s.BeginHAFollowup(ctx, prev.ResourceID, 3, uuid.NewString(), "ops", "purge")
		if err != nil || !fresh {
			t.Fatal(p, err)
		}
		advanceTestHA(t, s, p, "purged")
		if s == b {
			wrong := identity
			wrong.BackupSeries = uuid.NewString()
			if s.BeginHAStandby(ctx, reuse, wrong) == nil || s.CheckHAFence(ctx, inst.Name) == nil {
				t.Fatal("lost standby fence after purge")
			}
			retired, err := s.HAForName(ctx, inst.Name)
			if err != nil || s.BeginHAStandby(ctx, reuse, identity) != nil {
				t.Fatal("cannot reserve retained standby", err)
			}
			attempt := advanceTestHA(t, s, reuse, "staging")
			if s.RejectHAEnable(ctx, attempt, &wrong) == nil || s.RejectHAEnable(ctx, attempt, nil) == nil {
				t.Fatal("accepted wrong standby identity or role")
			}
			if err := s.RejectHAEnable(ctx, attempt, &identity); err != nil {
				t.Fatal(err)
			}
			if got, err := s.HAForName(ctx, inst.Name); err != nil || got != retired || s.CheckHAFence(ctx, inst.Name) == nil || s.BeginHAStandby(ctx, reuse, identity) == nil {
				t.Fatal("lost retired standby after refusal", got, err)
			}
			reuse.ID = uuid.NewString()
			if s.BeginHAStandby(ctx, reuse, identity) == nil {
				t.Fatal("reused rejected resource")
			}
			reuse.ResourceID = uuid.NewString()
			for range 2 {
				if err := s.BeginHAStandby(ctx, reuse, identity); err != nil {
					t.Fatal(err)
				}
			}
			advanceTestHA(t, s, reuse, "reserved", "allocated", "configured", "ready", "standby")
		}
	}
}

func TestHATransitionCAS(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "srv.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	first := advanceTestHA(t, s, beginTestHA(t, s), "reserved", "allocated", "configured", "ready", "bootstrap", "synced", "copied", "owned")
	id := uuid.NewString()
	stale := first
	stale.Payload = "{}"
	if _, _, err := s.BeginHATransition(ctx, stale, id, "ops", "recover"); err == nil {
		t.Fatal("stale receipt")
	}
	op := transitionTestHA(t, s, first, id, "recover")
	op = advanceTestHA(t, s, op, "recovering")
	op, err = s.AdvanceHA(ctx, op, op.Step, op.Phase, "{}")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AdvanceHA(ctx, op, "standby", "completed", "{}"); err == nil {
		t.Fatal("recovery changed owner")
	}
	op = advanceTestHA(t, s, op, "owned")
	if got, fresh, err := s.BeginHATransition(ctx, first, id, "ops", "recover"); err != nil || fresh || got != op {
		t.Fatal("wrong replay", got, fresh, err)
	}
	if _, _, err := s.BeginHATransition(ctx, op, id, "ops", "recover"); err == nil {
		t.Fatal("replay with different predecessor")
	}
	if _, _, err := s.BeginHATransition(ctx, first, uuid.NewString(), "ops", "recover"); err == nil {
		t.Fatal("stale predecessor from same generation")
	}
	other, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	results := make(chan error, 2)
	for db, action := range map[*Store]string{s: "switch", other: "recover"} {
		go func() {
			_, _, err := db.BeginHATransition(ctx, op, uuid.NewString(), "ops", action)
			results <- err
		}()
	}
	if a, b := <-results, <-results; (a == nil) == (b == nil) {
		t.Fatal("expected one transition winner", a, b)
	}
}
