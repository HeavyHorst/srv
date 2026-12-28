package store

import (
	"testing"

	"github.com/google/uuid"
	"srv/internal/model"
)

func TestHARejoinDisplacedAbort(t *testing.T) {
	ctx := t.Context()
	s := newTestStore(t)
	old := advanceTestHA(t, s, beginTestHA(t, s), "reserved", "allocated", "configured", "ready", "bootstrap", "synced", "copied", "owned")
	inst, err := s.GetInstance(ctx, old.Name)
	if err != nil {
		t.Fatal(err)
	}
	inst.State, inst.StartRequestID, inst.StartBootID, inst.FirecrackerPID = model.StateReady, uuid.NewString(), uuid.NewString(), 1234
	if err := s.UpdateInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	job := old
	job.ID, job.Action, job.Step, job.Phase = uuid.NewString(), "precopy-disable", "preparing", "pending"
	if err := s.BeginHAPreCopy(ctx, job, old.ID, &inst, nil); err != nil {
		t.Fatal(err)
	}
	abort := uuid.NewString()
	if err := s.BeginHAPreCopyAbort(ctx, job, abort, job.Actor); err != nil {
		t.Fatal(err)
	}
	if err := s.InterruptHA(ctx); err != nil {
		t.Fatal(err)
	}
	job.Phase, job.Step = "recovery_required", "aborting"
	if _, err := s.DisplacedHAOwner(ctx, job, uuid.NewString()); err == nil {
		t.Fatal("accepted unrelated predecessor")
	}
	for _, owner := range []string{old.Source, old.Target} {
		id := uuid.NewString()
		if owner == old.Target {
			id = abort
		}
		if _, err := s.BeginDisplacedHARejoin(ctx, old, job, id, "node:b", owner, `{}`); err == nil {
			t.Fatal("accepted wrong owner or reused ID")
		}
		if got, err := s.HAForName(ctx, job.Name); err != nil || got != job {
			t.Fatal("failed reservation released binding", got, err)
		}
	}
	op, err := s.BeginDisplacedHARejoin(ctx, old, job, uuid.NewString(), "node:b", old.Target, `{}`)
	if err != nil || op.Generation != old.Generation+1 || op.Source != old.Target || op.Step != "reserved" {
		t.Fatal(op, err)
	}
	for _, id := range []string{job.ID, abort} {
		if got, err := s.HAOperation(ctx, id); err != nil || got.Step != "aborted" || got.Phase != "aborted" {
			t.Fatal(got, err)
		}
	}
	if got, err := s.HAForName(ctx, job.Name); err != nil || got != op {
		t.Fatal("wrong rejoin binding", got, err)
	}
}
