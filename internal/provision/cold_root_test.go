package provision

import (
	"context"
	"errors"
	"testing"

	"srv/internal/vmrunner"
)

type managedColdRunner struct {
	*rootRunner
	phase   string
	fail    bool
	want    vmrunner.BlockVolume
	actions []string
}

func (r *managedColdRunner) ColdDisk(_ context.Context, q vmrunner.ColdRequest) (vmrunner.ColdStatus, error) {
	r.actions = append(r.actions, q.Action)
	if q.Root == nil || *q.Root != r.want || q.ExpectedDisk.UUID != "" {
		return vmrunner.ColdStatus{}, errors.New("wrong cold root binding")
	}
	switch q.Action {
	case "purge":
		return vmrunner.ColdStatus{Phase: "hot"}, nil
	case "offload":
		r.phase = "cold"
	case "hydrate":
		if r.fail {
			r.phase = "restoring"
			return vmrunner.ColdStatus{}, errors.New("interrupted download")
		}
		r.phase = "hot"
	}
	return vmrunner.ColdStatus{Phase: r.phase, Remote: true, JournalPresent: true}, nil
}

func TestColdRootAutomaticHydration(t *testing.T) {
	p, runner, binding := rootFixture(t)
	i, err := p.store.GetInstance(t.Context(), "demo")
	if err != nil {
		t.Fatal(err)
	}
	p.cfg.ColdStorageHost = "cold.example"
	r := &managedColdRunner{rootRunner: runner, phase: "hot", want: rootVolume(i, binding).Block}
	p.vmRunner = r
	if status, err := p.ColdDisk(t.Context(), i.Name, "offload"); err != nil || status.Phase != "cold" {
		t.Fatal(status, err)
	}
	r.fail = true
	if _, err := p.CheckRootFS(t.Context(), i.Name); err == nil || r.phase != "restoring" || len(r.requests) != 0 {
		t.Fatalf("used unverified LV: %v, %+v", err, r.requests)
	}
	r.fail = false
	if _, err := p.CheckRootFS(t.Context(), i.Name); err != nil {
		t.Fatal(err)
	}
	if len(r.requests) != 1 || r.requests[0].Action != "check" || r.requests[0].Block != r.want || r.phase != "hot" {
		t.Fatalf("wrong root after automatic recovery: %+v", r.requests)
	}
}
