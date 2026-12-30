package store

import (
	"database/sql"
	"errors"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"srv/internal/model"
)

func syncCommitJob(t testing.TB, s *Store, job HAOperation) HAOperation {
	t.Helper()
	ctx, id := t.Context(), uuid.NewString()
	job, err := s.BeginHARound(ctx, job, id, job.Actor, job.Round)
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []string{"copying", "dirty", "prepared"} {
		job, err = s.SaveHARound(ctx, job, id, step, `{"live":true}`)
		if err != nil {
			t.Fatal(err)
		}
	}
	return job
}

func disableCommitJob(t testing.TB, s *Store) (HAOperation, HAOperation) {
	t.Helper()
	ctx := t.Context()
	prev := advanceTestHA(t, s, beginTestHA(t, s), "reserved", "allocated", "configured", "ready", "bootstrap", "synced", "copied", "owned")
	inst, err := s.GetInstance(ctx, prev.Name)
	if err != nil {
		t.Fatal(err)
	}
	inst.State, inst.StartRequestID, inst.StartBootID, inst.FirecrackerPID = model.StateReady, uuid.NewString(), uuid.NewString(), 1234
	if err := s.UpdateInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	job := prev
	job.ID, job.Action, job.Step, job.Phase = uuid.NewString(), "precopy-disable", "preparing", "pending"
	if err := s.BeginHAPreCopy(ctx, job, prev.ID, &inst, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.SetHAPreCopyPhase(ctx, job, "running"); err != nil {
		t.Fatal(err)
	}
	job.Phase = "running"
	return syncCommitJob(t, s, job), prev
}

func advanceCommitJob(t testing.TB, s *Store, job HAOperation, id, until string) HAOperation {
	t.Helper()
	ctx := t.Context()
	job, err := s.BeginHACommit(ctx, job, id, job.Round-1)
	if err != nil || job.Step != "stopping" {
		t.Fatal(job, err)
	}
	if until == job.Step {
		return job
	}
	if _, err := s.SaveHACommit(ctx, job, id, "stopped", `{}`); err == nil {
		t.Fatal("accepted running source")
	}
	inst, err := s.GetInstance(ctx, job.Name)
	if err != nil {
		t.Fatal(err)
	}
	inst.State, inst.FirecrackerPID = model.StateStopped, 0
	if err := s.UpdateInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SaveHACommit(ctx, job, id, "verified", `{}`); err == nil {
		t.Fatal("skipped final copy")
	}
	for _, step := range []string{"stopped", "finalizing", "verified", "committing"} {
		data := fmt.Sprintf(`{"step":%q}`, step)
		if step == "committing" {
			data = job.RoundData
		}
		job, err = s.SaveHACommit(ctx, job, id, step, data)
		if err != nil || job.Step != step || job.RoundData != data {
			t.Fatal(job, err)
		}
		if job.Step == until {
			return job
		}
	}
	t.Fatal("missing step", until)
	return job
}

func TestHACommitAdmission(t *testing.T) {
	ctx, s := t.Context(), newTestStore(t)
	job := runningHARoundSource(t, s)
	for _, requested := range []int64{0, 0, 1} {
		id := uuid.NewString()
		for range 2 {
			if err := s.RejectHACommit(ctx, job, id, requested); err != nil {
				t.Fatal(err)
			}
		}
		got, err := s.HAOperation(ctx, id)
		want := fmt.Sprintf(`{"version":1,"operation_id":%q,"round":%d}`, job.ID, requested)
		if err != nil || got.Action != "precopy-commit" || got.Payload != want || got.Step != "blocked" || got.Phase != "blocked" || got.Round != job.Round || got.RoundData != job.RoundData {
			t.Fatal(got, err)
		}
		if _, err := s.BeginHACommit(ctx, job, id, requested); err == nil {
			t.Fatal("reused blocked request")
		}
		job = syncCommitJob(t, s, job)
	}
	id := uuid.NewString()
	stale := job
	stale.Actor = "unrelated"
	if s.RejectHACommit(ctx, stale, id, 2) == nil || s.RejectHACommit(ctx, job, id, 3) == nil {
		t.Fatal("recorded stale rejection")
	}
	if _, err := s.BeginHACommit(ctx, stale, id, 2); err == nil {
		t.Fatal("changed actor")
	}
	inst, err := s.GetInstance(ctx, job.Name)
	if err != nil {
		t.Fatal(err)
	}
	inst.StartRequestID = uuid.NewString()
	if err := s.UpdateInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BeginHACommit(ctx, job, id, 2); err == nil {
		t.Fatal("accepted changed start")
	}
	if _, err := s.HAOperation(ctx, id); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("leaked receipt", err)
	}
}

func TestHACommitCompetingActions(t *testing.T) {
	ctx, s := t.Context(), newTestStore(t)
	prepared := syncCommitJob(t, s, runningHARoundSource(t, s))
	blocked, id := uuid.NewString(), uuid.NewString()
	if err := s.RejectHACommit(ctx, prepared, blocked, prepared.Round-1); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BeginHACommit(ctx, prepared, id, prepared.Round); err == nil {
		t.Fatal("accepted wrong commit round")
	}
	job := advanceCommitJob(t, s, prepared, id, "stopping")
	// All three contenders read the prepared snapshot before stop won.
	other := uuid.NewString()
	if _, err := s.BeginHARound(ctx, prepared, other, prepared.Actor, prepared.Round); err == nil {
		t.Fatal("sync displaced active commit")
	}
	if _, err := s.BeginHACommit(ctx, prepared, other, prepared.Round-1); err == nil {
		t.Fatal("granted second stop")
	}
	if s.BeginHAPreCopyAbort(ctx, prepared, other, prepared.Actor) == nil || s.BeginHAPreCopyAbort(ctx, job, other, job.Actor) == nil {
		t.Fatal("aborted active stop")
	}
	if _, err := s.HAOperation(ctx, other); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("leaked competing receipt", err)
	}
	if _, err := s.SaveHACommit(ctx, job, blocked, "recovery_required", ""); err == nil {
		t.Fatal("accepted blocked receipt for active commit")
	}
	if got, err := s.HAForName(ctx, job.Name); err != nil || got != job {
		t.Fatal(got, err)
	}
}

func TestHACommitDecision(t *testing.T) {
	for _, direction := range []string{"enable", "disable"} {
		t.Run(direction, func(t *testing.T) {
			ctx, s, id := t.Context(), newTestStore(t), uuid.NewString()
			var job, prev HAOperation
			if direction == "enable" {
				job = syncCommitJob(t, s, runningHARoundSource(t, s))
			} else {
				job, prev = disableCommitJob(t, s)
			}
			job = advanceCommitJob(t, s, job, id, "committing")
			if err := s.InterruptHA(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err := s.FinishHACommit(ctx, job, id, `{}`); err == nil {
				t.Fatal("accepted stale completion")
			}
			job.Phase = "recovery_required"
			if s.BeginHAPreCopyAbort(ctx, job, uuid.NewString(), job.Actor) == nil || s.CheckHAFence(ctx, job.Name) == nil {
				t.Fatal("released decision")
			}
			if _, err := s.DisplacedHAOwner(ctx, job, prev.ID); err == nil {
				t.Fatal("resurrected displaced owner")
			}
			job, err := s.SaveHACommit(ctx, job, id, "committing", `{"confirmed":true}`)
			if err != nil || job.Phase != "recovery_required" {
				t.Fatal(job, err)
			}
			if _, err := s.FinishHACommit(ctx, job, uuid.NewString(), `{}`); err == nil {
				t.Fatal("accepted wrong receipt")
			}
			done, err := s.FinishHACommit(ctx, job, id, `{"binding":true}`)
			if err != nil || done.ID != job.ID || done.Action != direction || done.Phase != "completed" || done.Payload != `{"binding":true}` {
				t.Fatal(done, err)
			}
			r, err := s.HAOperation(ctx, id)
			if err != nil || r.Actor != job.Actor || r.Action != "precopy-commit" || r.Payload != fmt.Sprintf(`{"version":1,"operation_id":%q,"round":0}`, job.ID) || r.Round != 1 || r.RoundData != job.RoundData || r.Phase != "completed" || r.Step != done.Step {
				t.Fatal(r, err)
			}
			if direction == "disable" {
				if got, err := s.HARetired(ctx, job.ResourceID); err != nil || got != done || done.Step != "retired" || s.CheckHAFence(ctx, job.Name) != nil {
					t.Fatal(got, err)
				}
			} else if _, fresh, err := s.BeginHATransition(ctx, done, uuid.NewString(), job.Actor, "switch"); err != nil || !fresh || done.Step != "owned" {
				t.Fatal(done, err)
			}
		})
	}
}

func TestHACommitLostFinalResponse(t *testing.T) {
	ctx, s, id := t.Context(), newTestStore(t), uuid.NewString()
	job := advanceCommitJob(t, s, syncCommitJob(t, s, runningHARoundSource(t, s)), id, "finalizing")
	if err := s.InterruptHA(ctx); err != nil {
		t.Fatal(err)
	}
	job.Phase = "recovery_required"
	if _, err := s.SaveHACommit(ctx, job, uuid.NewString(), "verified", `{}`); err == nil {
		t.Fatal("accepted unrelated final response")
	}
	verified, err := s.SaveHACommit(ctx, job, id, "verified", `{"digest":"original"}`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SaveHACommit(ctx, verified, id, "committing", `{"digest":"different"}`); err == nil {
		t.Fatal("changed verified proof")
	}
	if _, err := s.SaveHACommit(ctx, verified, id, "committing", verified.RoundData); err != nil {
		t.Fatal(err)
	}
}

func TestHACommitInterruptedAbort(t *testing.T) {
	for _, step := range []string{"stopping", "stopped", "finalizing", "verified"} {
		t.Run(step, func(t *testing.T) {
			ctx, s, id := t.Context(), newTestStore(t), uuid.NewString()
			job := advanceCommitJob(t, s, syncCommitJob(t, s, runningHARoundSource(t, s)), id, step)
			paused, err := s.SaveHACommit(ctx, job, id, "recovery_required", "")
			job.Phase = "recovery_required"
			if err != nil || paused != job {
				t.Fatal(paused, err)
			}
			if _, err := s.SaveHACommit(ctx, paused, id, "committing", `{}`); err == nil {
				t.Fatal("resumed before decision")
			}
			abort := uuid.NewString()
			if err := s.BeginHAPreCopyAbort(ctx, paused, abort, job.Actor); err != nil {
				t.Fatal(err)
			}
			if err := s.FinishHAPreCopyAbort(ctx, paused, abort, job.Actor); err != nil {
				t.Fatal(err)
			}
			if r, err := s.HAOperation(ctx, id); err != nil || r.Phase != "aborted" || r.RoundData != job.RoundData {
				t.Fatal(r, err)
			}
		})
	}
}

func TestHACommitDisplacedRejoin(t *testing.T) {
	ctx, s := t.Context(), newTestStore(t)
	job, prev := disableCommitJob(t, s)
	if err := s.InterruptHA(ctx); err != nil {
		t.Fatal(err)
	}
	job.Phase = "recovery_required"
	op, err := s.BeginDisplacedHARejoin(ctx, prev, job, uuid.NewString(), "node:b", prev.Target, `{}`)
	if err != nil || op.Source != prev.Target || op.Generation != prev.Generation+1 {
		t.Fatal(op, err)
	}
	if got, err := s.HAForName(ctx, job.Name); err != nil || got != op {
		t.Fatal(got, err)
	}
}

func TestHACommitStandby(t *testing.T) {
	ctx, peer := t.Context(), newTestStore(t)
	job, inst := testHAPreCopy()
	identity := HAStandbyIdentity{inst.NetworkCIDR, inst.GuestMAC, inst.TailnetNodeID, inst.BackupSeries()}
	if err := peer.BeginHAPreCopy(ctx, job, "", nil, &identity); err != nil {
		t.Fatal(err)
	}
	if err := peer.SetHAPreCopyPhase(ctx, job, "running"); err != nil {
		t.Fatal(err)
	}
	if peer.AdoptHAStandby(ctx, job, `{}`) == nil {
		t.Fatal("adopted stale reservation")
	}
	job.Phase = "running"
	if err := peer.AdoptHAStandby(ctx, job, `{}`); err != nil {
		t.Fatal(err)
	}
	op, err := peer.HAForName(ctx, job.Name)
	if err != nil || op.Action != "enable" || op.ID != job.ID || op.Step != "standby" || op.Phase != "completed" || op.Payload != `{}` {
		t.Fatal(op, err)
	}
	if _, err := peer.BeginHATakeover(ctx, op, uuid.NewString(), "ops"); err != nil {
		t.Fatal(err)
	}
}
