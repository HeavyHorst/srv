package vmrunner

import (
	"path/filepath"
	"testing"

	"github.com/google/uuid"
)

func TestHARejoinDisplacedDisable(t *testing.T) {
	ctx := t.Context()
	s, job := preCopyFixture(t, 0, "disable")
	s.config.HA.ManagementNodeID = "management"
	job.Set.Topology = s.config.HA.Digest()
	job.Action = "precopy-reserve"
	job.PreCopy.Owner.BootID = uuid.NewString()
	old := job
	old.PreCopy, old.Action, old.OperationID = nil, "owned", job.PreCopy.Previous
	dir := filepath.Join(s.haRoot(), old.Set.ResourceID)
	if err := (haRecord{Request: old, Step: "owned", BootID: job.PreCopy.Owner.BootID}).write(dir); err != nil {
		t.Fatal(err)
	}
	j, err := s.readPreCopy(job.Name)
	if err != nil {
		t.Fatal(err)
	}
	j.Active = &job
	if err := atomicColdJSON(s.preCopyPath(job.Name), j, 0600); err != nil {
		t.Fatal(err)
	}
	q := old
	q.Action, q.OperationID, q.Set.Source, q.Generation = "rejoin-isolate", uuid.NewString(), 1, old.Generation+1
	q.Rejoin = &HARejoin{Previous: old.OperationID, Resources: []string{old.Set.ResourceID}}
	if _, err := s.applyHARequest(ctx, q, &job); err == nil {
		t.Fatal("normal boot accepted displaced reservation")
	}
	s.haMaintenance = true
	if _, err := s.applyHA(ctx, q); err == nil {
		t.Fatal("unbound rejoin passed preparation fence")
	}
	q.TakeoverBoot = uuid.NewString()
	abort := job
	p := *job.PreCopy
	p.AbortID = uuid.NewString()
	abort.Action, abort.PreCopy = "precopy-abort", &p
	if _, err := s.applyHA(ctx, abort); err == nil {
		t.Fatal("maintenance permitted generic abort")
	}
	for _, change := range []func(*HARequest, *HARequest){
		func(q, job *HARequest) { q.TakeoverBoot = "" },
		func(q, job *HARequest) { q.Generation++ },
		func(q, job *HARequest) { q.Rejoin.Previous = uuid.NewString() },
		func(q, job *HARequest) { q.Rejoin.Resources = nil },
		func(q, job *HARequest) { job.OperationID = uuid.NewString() },
		func(q, job *HARequest) { job.PreCopy.Direction = "enable" },
		func(q, job *HARequest) { job.PreCopy.Binding = receiptKey("other") },
	} {
		bad, other, proof, prep := q, job, *q.Rejoin, *job.PreCopy
		bad.Rejoin, other.PreCopy = &proof, &prep
		change(&bad, &other)
		if _, err := s.applyHARequest(ctx, bad, &other); err == nil || s.checkPreCopyFence(job.Name) == nil {
			t.Fatal("invalid request cleared preparation")
		}
	}
	q.Action = "rejoin-preflight"
	if r, err := s.applyHARequest(ctx, q, &job); err != nil || r.Step != "eligible" || s.checkPreCopyFence(job.Name) == nil {
		t.Fatal("preflight must be read-only", r, err)
	}
	q.Action = "rejoin-isolate"
	for range 2 {
		r, err := s.applyHARequest(ctx, q, &job)
		if err != nil || r.Step != "invalidated" || r.Previous != job.OperationID || s.matchHAFence(q) != nil {
			t.Fatal(r, err)
		}
		j, err = s.readPreCopy(job.Name)
		if err != nil || j.Active != nil || j.Aborted[job.OperationID].Digest == "" {
			t.Fatal(j, err)
		}
	}
	// SQLite rolled back after isolation. Only the exact same rejoin and
	// the closed preparation may reconstruct its reservation.
	isolated := q
	isolated.Action, isolated.Rejoin, isolated.TakeoverBoot = "recover-standby", nil, ""
	boot, err := hostBootID()
	if err != nil {
		t.Fatal(err)
	}
	if err := (haRecord{Request: isolated, Step: "isolated", BootID: boot}).write(dir); err != nil {
		t.Fatal(err)
	}
	if r, err := s.applyHARequest(ctx, q, &job); err != nil || r.Step != "invalidated" || r.Previous != job.OperationID {
		t.Fatal("lost SQLite rejoin", r, err)
	}
	other := job
	other.OperationID = uuid.NewString()
	if _, err := s.applyHARequest(ctx, q, &other); err == nil {
		t.Fatal("missing tombstone accepted")
	}
	q.OperationID = uuid.NewString()
	if _, err := s.applyHARequest(ctx, q, &job); err == nil {
		t.Fatal("new rejoin accepted after isolation")
	}
}
