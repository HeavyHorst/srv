package vmrunner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/google/uuid"
)

func TestHADisableRollbackAndReplay(t *testing.T) {
	ctx := t.Context()
	s, job := preCopyFixture(t, 0, "disable")
	job.Action = "precopy-reserve"
	requirePreCopy(t, s, job, "reserved")
	o := job.PreCopy.Owner
	if err := s.receiptStop(ctx, StopRequest{Name: job.Name, InstanceID: job.InstanceID, RequestID: o.RequestID, HostBootID: o.BootID}); err != nil {
		t.Fatal(err)
	}
	j, err := s.readPreCopy(job.Name)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a sealed final return and lost reply after candidate cleanup.
	digest := receiptKey("final")
	j.Return = &haReturnState{ID: uuid.NewString(), Parent: receiptKey("parent"), Round: 1,
		Candidates: make([]haImageIdentity, len(job.Disks)), Data: HADataResult{Digest: digest, Disks: make([]HADataDisk, len(job.Disks))}}
	if err := s.saveHAReturn(j); err != nil {
		t.Fatal(err)
	}
	job.Action, job.PreCopy.AbortID = "precopy-release", j.Return.ID
	requirePreCopy(t, s, job, "released")
	s = NewServer(s.log, s.config)
	requirePreCopy(t, s, job, "released")
	start := StartRequest{Name: job.Name, InstanceID: job.InstanceID, HAResource: job.Set.ResourceID, HAGeneration: job.Generation}
	if s.checkStartFencesLocked(start) == nil || s.checkLocalDiskLocked(job.Name) == nil {
		t.Fatal("same-boot rollback admitted old owner or local disk access")
	}
	q := job
	q.PreCopy = nil
	for _, action := range []string{"backup-check", "release", "recover-up", "restore"} {
		bad := q
		bad.Action, bad.OperationID = action, uuid.NewString()
		if _, err := s.applyHA(ctx, bad); err == nil {
			t.Fatal("unrelated action admitted", action)
		}
	}
	dir := filepath.Join(s.haRoot(), q.Set.ResourceID)
	r, err := readHARecord(dir)
	if err != nil || r.Step != "owned" || r.Pending != "" {
		t.Fatal(r, err)
	}
	oldInspect, oldDigest := inspectHAReplay, replayLocalDigest
	t.Cleanup(func() { inspectHAReplay, replayLocalDigest = oldInspect, oldDigest })
	var phase, local string
	inspectHAReplay = func(_ context.Context, _ haRecord, _ haDRBD, got string) error {
		if got != phase {
			return errors.New("unexpected DRBD state")
		}
		return nil
	}
	replayLocalDigest = func(*Server, context.Context, HARequest) (string, error) { return local, nil }
	for _, step := range []struct{ action, receipt, phase string }{
		{"restore", "restored", "primary-idle"}, {"demote", "demoted", "secondary"}, {"down", "down", "absent"}, {"retire", "retired", "absent"},
	} {
		previous := q
		q.ReturnProof = nil
		q.Action = step.action
		r.Request, r.Step, r.Digest = q, step.receipt, digest
		if err := r.write(dir); err != nil {
			t.Fatal(err)
		}
		if q.Action == "retire" {
			if _, err := s.applyHA(ctx, q); err == nil {
				t.Fatal("accepted surviving source fence")
			}
			if err := os.Remove(s.haFencePath(q.Name)); err != nil {
				t.Fatal(err)
			}
			if s.checkLocalDiskLocked(job.Name) == nil {
				t.Fatal("local disk access before retirement confirmation")
			}
		}
		if step.action == "restore" {
			phase, local = step.phase, digest
			for _, proof := range []*HAReturnProof{nil, {Commit: uuid.NewString(), Digest: digest}, {Commit: j.Return.ID, Digest: receiptKey("other")}} {
				q.ReturnProof = proof
				if _, err := s.applyHA(ctx, q); err == nil {
					t.Fatal("accepted invalid proof")
				}
			}
			q.ReturnProof = &HAReturnProof{Commit: j.Return.ID, Digest: digest}
			path := s.preCopyPath(job.Name)
			if err := os.Rename(path, path+".lost"); err != nil {
				t.Fatal(err)
			}
			if _, err := s.applyHA(ctx, q); err == nil {
				t.Fatal("replayed without journal")
			}
			if err := os.Rename(path+".lost", path); err != nil {
				t.Fatal(err)
			}
		}
		phase, local = "wrong", digest
		if _, err := s.applyHA(ctx, q); err == nil {
			t.Fatal("wrong role accepted", q.Action)
		}
		phase, local = step.phase, receiptKey("changed")
		if _, err := s.applyHA(ctx, q); err == nil {
			t.Fatal("changed local disk accepted", q.Action)
		}
		local = digest
		for range 2 {
			if got, err := s.applyHA(ctx, q); err != nil || !reflect.DeepEqual(got, r.result()) {
				t.Fatal(q.Action, got, err)
			}
		}
		if _, err := s.applyHA(ctx, previous); err == nil {
			t.Fatal("replayed predecessor", previous.Action)
		}
		if got, err := readHARecord(dir); err != nil || !reflect.DeepEqual(got, r) {
			t.Fatal("replay modified receipt", got, err)
		}
	}
	if err := s.checkLocalDiskLocked(job.Name); err != nil || s.checkStartFencesLocked(start) == nil {
		t.Fatal("wrong post-retirement admission", err)
	}
}

func TestHADisablePeerDecisionSurvivesRollback(t *testing.T) {
	s, q := preCopyFixture(t, 1, "disable")
	q.Action = "precopy-reserve"
	requirePreCopy(t, s, q, "reserved")
	q.Action, q.PreCopy.AbortID = "precopy-release", uuid.NewString()
	q.ReturnProof = &HAReturnProof{Commit: q.PreCopy.AbortID, Digest: receiptKey("final")}
	requirePreCopy(t, s, q, "released")
	s = NewServer(s.log, s.config)
	requirePreCopy(t, s, q, "released")
	q.ReturnProof, q.Action = nil, "precopy-abort"
	if _, err := s.applyHA(t.Context(), q); err == nil {
		t.Fatal("stale abort released peer")
	}
	j, err := s.readPreCopy(q.Name)
	if err != nil {
		t.Fatal(err)
	}
	r, err := readHARecord(filepath.Join(s.haRoot(), q.Set.ResourceID))
	if err != nil {
		t.Fatal(err)
	}
	q.PreCopy = nil
	for _, action := range []string{"takeover-check", "takeover", "switch-check", "down"} {
		q.Action = action
		if (j.admitDisable(q, r, 1) == nil) != (action == "down") {
			t.Fatal(action)
		}
	}
}

func TestHADisablePeerReplay(t *testing.T) {
	oldInspect := inspectHAReplay
	t.Cleanup(func() { inspectHAReplay = oldInspect })
	inspectHAReplay = func(_ context.Context, _ haRecord, _ haDRBD, phase string) error {
		if phase != "absent" {
			t.Fatal(phase)
		}
		return nil
	}
	for _, node := range []int{1, 2} {
		s, q := preCopyFixture(t, 1, "disable")
		if node == 2 {
			s.config.HA.Witness.Name, s.config.HAHost = "witness", "witness"
			q.Name, q.InstanceID, q.Disks, q.Set.Topology = "", "", nil, s.config.HA.Digest()
		}
		dir := filepath.Join(s.haRoot(), q.Set.ResourceID)
		r := haRecord{BootID: q.PreCopy.Owner.BootID}
		q.Generation, q.PreCopy = 2, nil
		for _, action := range []string{"down", "retire"} {
			q.Action = action
			r.Request, r.Step = q, "down"
			if action == "retire" {
				r.Step, r.RetainedLocal = "retired", node == 1
			}
			if err := r.write(dir); err != nil {
				t.Fatal(err)
			}
			if got, err := s.applyHA(t.Context(), q); err != nil || !reflect.DeepEqual(got, r.result()) {
				t.Fatal(node, action, got, err)
			}
			bad := q
			bad.OperationID = uuid.NewString()
			if _, err := s.applyHA(t.Context(), bad); err == nil {
				t.Fatal("accepted unrelated request", node, action)
			}
		}
		if node == 1 {
			if err := os.Remove(s.haFencePath(q.Name)); err != nil {
				t.Fatal(err)
			}
			if _, err := s.applyHA(t.Context(), q); err == nil {
				t.Fatal("accepted missing standby fence")
			}
		}
		r.RetainedLocal = !r.RetainedLocal
		if err := r.write(dir); err != nil {
			t.Fatal(err)
		}
		if _, err := s.applyHA(t.Context(), q); err == nil {
			t.Fatal("invalid retained-local receipt", node)
		}
	}
}
