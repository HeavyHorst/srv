package store

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"hegel.dev/go/hegel"
	"srv/internal/model"
	"srv/test/lifecycle"
)

func testHAPreCopy() (HAOperation, model.Instance) {
	op := standbyRequest("pg")
	op.Action, op.Phase, op.Step, op.Payload = "precopy-enable", "pending", "preparing", `{"version":1,"config":{}}`
	inst := testInstance(op.Name, model.StateReady, time.Now().UTC())
	inst.ID, inst.StartRequestID, inst.StartBootID, inst.FirecrackerPID = op.InstanceID, uuid.NewString(), uuid.NewString(), 1234
	return op, inst
}

func TestHAPreCopyStateMachine(t *testing.T) {
	limit, opts := lifecycle.Profile(t, 60, 2, 6)
	hegel.Test(t, func(t *hegel.T) {
		if hegel.Draw(t, hegel.Booleans()) {
			checkHACommitRecovery(t, limit)
			return
		}
		// Before cutover each host can lose its last SQLite updates
		// independently. Abort the peer before releasing the source.
		ctx := t.Context()
		must := func(err error) {
			if err != nil {
				t.Fatal(err)
			}
		}
		op, inst := testHAPreCopy()
		identity := HAStandbyIdentity{inst.NetworkCIDR, inst.GuestMAC, inst.TailnetNodeID, inst.BackupSeries()}
		abort := uuid.NewString()
		cut := hegel.Draw(t, hegel.Integers(0, 3))
		cuts := [2]int{cut, cut}
		rolled := hegel.Draw(t, hegel.Integers(0, 1))
		cuts[rolled] = hegel.Draw(t, hegel.Integers(0, cut))
		if cuts[rolled] < cut {
			t.Event("ha-precopy-rollback/" + []string{"source", "peer"}[rolled])
		}
		var hosts [2]*Store
		for i, stage := range cuts {
			s, err := Open(filepath.Join(t.TempDir(), "srv.db"))
			must(err)
			defer s.Close()
			hosts[i] = s
			if i == 0 {
				must(s.CreateInstance(ctx, inst))
				must(s.BeginHAPreCopy(ctx, op, "", &inst, nil))
			} else {
				must(s.BeginHAPreCopy(ctx, op, "", nil, &identity))
			}
			job := op
			if stage >= 1 {
				must(s.SetHAPreCopyPhase(ctx, job, "running"))
				job.Phase = "running"
			}
			if i == 1 && stage == 3 {
				must(s.ReleaseHAPreCopyStandby(ctx, job))
			}
			if i == 0 && stage >= 2 {
				must(s.BeginHAPreCopyAbort(ctx, job, abort, op.Actor))
			}
			if i == 0 && stage == 3 {
				must(s.FinishHAPreCopyAbort(ctx, job, abort, op.Actor))
			}
			must(s.InterruptHA(ctx))
			if (s.CheckHAFence(ctx, op.Name) != nil) != (stage < 3) {
				t.Fatal("wrong fence after interruption", i, stage)
			}
		}
		for range 2 {
			for _, s := range []*Store{hosts[1], hosts[0]} {
				job, err := s.HAOperation(ctx, op.ID)
				must(err)
				for range hegel.Draw(t, hegel.Integers(1, limit)) {
					stale := job
					switch hegel.Draw(t, hegel.Integers(0, 3)) {
					case 0:
						stale.Generation++
					case 1:
						stale.ResourceID = uuid.NewString()
					case 2:
						stale.Source, stale.Target = stale.Target, stale.Source
					case 3:
						stale.Payload = `{}`
					}
					if s == hosts[1] && s.ReleaseHAPreCopyStandby(ctx, stale) == nil ||
						s == hosts[0] && s.BeginHAPreCopyAbort(ctx, stale, abort, op.Actor) == nil {
						t.Fatal("stale request accepted", stale)
					}
				}
				if s == hosts[0] {
					must(s.BeginHAPreCopyAbort(ctx, job, abort, op.Actor))
					must(s.FinishHAPreCopyAbort(ctx, job, abort, op.Actor))
				} else if job.Step != "aborted" {
					must(s.ReleaseHAPreCopyStandby(ctx, job))
				}
				must(s.InterruptHA(ctx))
				must(s.CheckHAFence(ctx, op.Name))
				if got, err := s.HAOperation(ctx, op.ID); err != nil || got.Phase != "aborted" {
					t.Fatal(got, err)
				}
			}
		}
	}, opts...)
}

// Reopen twice without any runner progress. In particular, committing is
// durable even when the first demotion has not been attempted yet.
func checkHACommitRecovery(t *hegel.T, limit int) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "srv.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s.Close() }()
	var job, prev HAOperation
	if hegel.Draw(t, hegel.Booleans()) {
		job, prev = disableCommitJob(t, s)
	} else {
		job = syncCommitJob(t, s, runningHARoundSource(t, s))
	}
	for range hegel.Draw(t, hegel.Integers(0, limit)) {
		job = syncCommitJob(t, s, job)
	}
	steps := []string{"stopping", "stopped", "finalizing", "verified", "committing"}
	cut := steps[hegel.Draw(t, hegel.Integers(0, len(steps)-1))]
	t.Event(job.Action + "/" + cut)
	id, abort := uuid.NewString(), uuid.NewString()
	job = advanceCommitJob(t, s, job, id, cut)
	now := time.Now()
	if cut != "stopping" {
		if err := s.SetVMPolicy(ctx, job.InstanceID, VMPolicy{Restart: "always"}); err != nil {
			t.Fatal(err)
		}
		if err := s.QueueRestart(ctx, job.InstanceID, false, now); err != nil {
			t.Fatal(err)
		}
	}
	job.Phase = "recovery_required"
	for range 2 {
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		reopened, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		s = reopened
		if err := s.InterruptHA(ctx); err != nil {
			t.Fatal(err)
		}
		if got, err := s.HAForName(ctx, job.Name); err != nil || got != job || s.CheckHAFence(ctx, job.Name) == nil {
			t.Fatal("lost commit binding", got, err)
		}
		r, err := s.HAOperation(ctx, id)
		if err != nil || !r.MatchesPreCopyRequest(job, "commit", job.Round-1) || r.Step != cut || r.Phase != job.Phase || r.Round != job.Round || r.RoundData != job.RoundData {
			t.Fatal("lost commit receipt", r, err)
		}
		if started, err := s.BeginRestart(ctx, job.InstanceID, now); err != nil || started {
			t.Fatal("restart during commit", err)
		}
		if s.CheckHAPreCopyAbort(ctx, job, id, job.Actor) == nil {
			t.Fatal("commit ID accepted for abort")
		}
		if prev.ID != "" {
			got, err := s.DisplacedHAOwner(ctx, job, prev.ID)
			if cut == "committing" && err == nil || cut != "committing" && (err != nil || got != prev) {
				t.Fatal("wrong displaced owner", cut, got, err)
			}
		}
		if cut == "committing" {
			if s.BeginHAPreCopyAbort(ctx, job, abort, job.Actor) == nil {
				t.Fatal("rolled back durable decision")
			}
		} else if err := s.CheckHAPreCopyAbort(ctx, job, abort, job.Actor); err != nil {
			t.Fatal(err)
		}
	}
	if cut == "committing" {
		if _, err := s.FinishHACommit(ctx, job, id, `{}`); err != nil {
			t.Fatal(err)
		}
		return
	}
	if err := s.BeginHAPreCopyAbort(ctx, job, abort, job.Actor); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishHAPreCopyAbort(ctx, job, abort, job.Actor); err != nil {
		t.Fatal(err)
	}
	if got, err := s.HAReservation(ctx, job.Name); err != nil || got != prev.ID {
		t.Fatal("wrong owner after abort", got, err)
	}
}

func TestHAPreCopyAdmission(t *testing.T) {
	ctx := t.Context()
	s, peer := newTestStore(t), newTestStore(t)
	op, inst := testHAPreCopy()
	if err := s.CreateInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.BeginHAEnable(ctx, op.HAEnableRequest); err == nil {
		t.Fatal("offline path accepted running instance")
	}
	for _, change := range []func(*model.Instance){
		func(i *model.Instance) { i.ID = uuid.NewString() },
		func(i *model.Instance) { i.StartBootID = uuid.NewString() },
		func(i *model.Instance) { i.StartRequestID = uuid.NewString() },
		func(i *model.Instance) { i.FirecrackerPID++ },
		func(i *model.Instance) { i.BackupSeriesID = uuid.NewString() },
	} {
		other := inst
		change(&other)
		if err := s.BeginHAPreCopy(ctx, op, "", &other, nil); err == nil {
			t.Fatal("accepted stale start")
		}
	}
	if _, err := s.HAOperation(ctx, op.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("partial reservation", err)
	}
	identity := HAStandbyIdentity{inst.NetworkCIDR, inst.GuestMAC, inst.TailnetNodeID, inst.BackupSeries()}
	for range 2 {
		if err := s.BeginHAPreCopy(ctx, op, "", &inst, nil); err != nil {
			t.Fatal(err)
		}
		if err := peer.BeginHAPreCopy(ctx, op, "", nil, &identity); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := peer.GetInstance(ctx, inst.Name); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("standby materialized", err)
	}
	if peer.CreateInstance(ctx, inst) == nil || peer.MaterializeHA(ctx, op, inst, VMPolicy{}) == nil {
		t.Fatal("created a second VM")
	}
	identity.BackupSeries = uuid.NewString()
	changed := op
	changed.Payload = `{}`
	if peer.BeginHAPreCopy(ctx, op, "", nil, &identity) == nil || s.BeginHAPreCopy(ctx, changed, "", &inst, nil) == nil {
		t.Fatal("changed parameters accepted on replay")
	}
	if _, err := s.AdvanceHA(ctx, op, op.Step, "running", `{}`); err == nil {
		t.Fatal("advanced via offline path")
	}
	inst.StartRequestID = uuid.NewString()
	if err := s.UpdateInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	if s.BeginHAPreCopy(ctx, op, "", &inst, nil) == nil || s.SetHAPreCopyPhase(ctx, op, "running") == nil {
		t.Fatal("new start inherited pre-copy")
	}
	if err := s.SetHAPreCopyPhase(ctx, op, "recovery_required"); err != nil {
		t.Fatal(err)
	}
	if err := peer.SetHAPreCopyPhase(ctx, op, "running"); err != nil {
		t.Fatal(err)
	}
	op.Phase = "running"
	if got, err := peer.BeginHARound(ctx, op, uuid.NewString(), op.Actor, 0); err == nil || got != op {
		t.Fatal("standby admitted a round", got, err)
	}
	if err := peer.ReleaseHAPreCopyStandby(ctx, op); err != nil {
		t.Fatal(err)
	}
	op.Phase = "recovery_required"
	if s.ReleaseHAPreCopyStandby(ctx, op) == nil || s.CheckHAFence(ctx, op.Name) == nil {
		t.Fatal("peer release removed source fence")
	}
	if err := peer.CreateInstance(ctx, inst); err != nil {
		t.Fatal("standby claims still held", err)
	}
}

func TestHAPreCopyRestartAndReceipts(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "srv.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	op, inst := testHAPreCopy()
	if err := s.CreateInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	if err := s.BeginHAPreCopy(ctx, op, "", &inst, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.SetHAPreCopyPhase(ctx, op, "running"); err != nil {
		t.Fatal(err)
	}
	if s.SetHAPreCopyPhase(ctx, op, "running") == nil {
		t.Fatal("second writer admitted")
	}
	op.Phase = "running"
	blocked, abort := uuid.NewString(), uuid.NewString()
	if err := s.RejectHACommit(ctx, op, blocked, 0); err != nil {
		t.Fatal(err)
	}
	receipt, err := s.HAOperation(ctx, blocked)
	if err != nil || receipt.Phase != "blocked" || receipt.Action != "precopy-commit" {
		t.Fatal(receipt, err)
	}
	if _, err := s.BeginHARound(ctx, op, blocked, "ops", 0); err == nil ||
		s.RejectHACommit(ctx, op, blocked, 1) == nil ||
		s.RejectHACommit(ctx, op, op.ID, 0) == nil ||
		s.BeginHAPreCopyAbort(ctx, op, blocked, "ops") == nil || s.FinishHAPreCopyAbort(ctx, op, abort, "ops") == nil {
		t.Fatal("accepted changed action or missing intent")
	}
	if got, err := s.HAForName(ctx, op.Name); err != nil || got != op {
		t.Fatal(got, err)
	}
	if err := s.BeginHAPreCopyAbort(ctx, op, abort, "ops"); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.InterruptHA(ctx); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{op.ID, abort} {
		if got, err := s.HAOperation(ctx, id); err != nil || got.Step != "aborting" || got.Phase != "recovery_required" {
			t.Fatal(got, err)
		}
	}
	if s.FinishHAPreCopyAbort(ctx, op, abort, "ops") == nil || s.BeginHAPreCopyAbort(ctx, op, uuid.NewString(), "ops") == nil || s.BeginHAPreCopyAbort(ctx, op, abort, "other") == nil {
		t.Fatal("abort intent replaced or skipped")
	}
	for range 2 {
		if err := s.BeginHAPreCopyAbort(ctx, op, abort, "ops"); err != nil {
			t.Fatal(err)
		}
		if err := s.FinishHAPreCopyAbort(ctx, op, abort, "ops"); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{op.ID, abort} {
		if got, err := s.HAOperation(ctx, id); err != nil || got.Step != "aborted" || got.Phase != "aborted" {
			t.Fatal(got, err)
		}
	}
	if err := s.RejectHACommit(ctx, op, blocked, 0); err == nil {
		t.Fatal("accepted a write to an aborted job")
	}
	if got, err := s.HAOperation(ctx, blocked); err != nil || got != receipt {
		t.Fatal(got, err)
	}
	next := op
	next.ID, next.ResourceID, next.Phase = uuid.NewString(), uuid.NewString(), "pending"
	if err := s.BeginHAPreCopy(ctx, next, "", &inst, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.SetHAPreCopyPhase(ctx, next, "running"); err != nil {
		t.Fatal(err)
	}
	next.Phase = "running"
	if s.RejectHACommit(ctx, next, blocked, 0) == nil {
		t.Fatal("moved receipt to another preparation")
	}
	if err := s.FinishHAPreCopyAbort(ctx, op, abort, "ops"); err != nil {
		t.Fatal(err)
	}
	if got, err := s.HAForName(ctx, next.Name); err != nil || got != next {
		t.Fatal("replay released a newer fence", got, err)
	}
}

func TestHAPreCopyDisable(t *testing.T) {
	ctx := t.Context()
	s := newTestStore(t)
	prev := advanceTestHA(t, s, beginTestHA(t, s), "reserved", "allocated", "configured", "ready", "bootstrap", "synced", "copied", "owned")
	inst, err := s.GetInstance(ctx, prev.Name)
	if err != nil {
		t.Fatal(err)
	}
	inst.State, inst.StartRequestID, inst.StartBootID, inst.FirecrackerPID = model.StateReady, uuid.NewString(), uuid.NewString(), 1234
	if err := s.UpdateInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	op := prev
	op.ID, op.Action, op.Step, op.Phase = uuid.NewString(), "precopy-disable", "preparing", "pending"
	stale := op
	stale.Generation++
	if s.BeginHAPreCopy(ctx, stale, prev.ID, &inst, nil) == nil || s.BeginHAPreCopy(ctx, op, uuid.NewString(), &inst, nil) == nil {
		t.Fatal("accepted stale owner")
	}
	if err := s.BeginHAPreCopy(ctx, op, prev.ID, &inst, nil); err != nil {
		t.Fatal(err)
	}
	if s.BeginHAPreCopy(ctx, op, uuid.NewString(), &inst, nil) == nil {
		t.Fatal("changed predecessor")
	}
	if _, _, err := s.BeginHATransition(ctx, prev, uuid.NewString(), "ops", "switch"); err == nil {
		t.Fatal("switched while preparing")
	}
	if err := s.SetHAPreCopyPhase(ctx, op, "running"); err != nil {
		t.Fatal(err)
	}
	op.Phase = "running"
	op, err = s.BeginHARound(ctx, op, uuid.NewString(), op.Actor, 0)
	if err != nil || op.Step != "copying" {
		t.Fatal(op, err)
	}
	if err := s.InterruptHA(ctx); err != nil {
		t.Fatal(err)
	}
	if s.SetHAPreCopyPhase(ctx, op, "running") == nil {
		t.Fatal("resumed after restart")
	}
	op.Phase = "recovery_required"
	id := uuid.NewString()
	if err := s.BeginHAPreCopyAbort(ctx, op, id, "ops"); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishHAPreCopyAbort(ctx, op, id, "ops"); err != nil {
		t.Fatal(err)
	}
	if got, err := s.HAForName(ctx, op.Name); err != nil || got != prev {
		t.Fatal("did not restore exact owner", got, err)
	}
}
