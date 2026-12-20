package provision

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/google/uuid"

	"srv/internal/model"
)

func TestUpgradeJournalMatrix(t *testing.T) {
	p := &Provisioner{cfg: loadProvisionTestConfig(t, nil)}
	dir, err := p.instanceDir("demo")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "upgrade.json")
	valid := map[int]upgradePhase{0: upgradeReady, 1: upgradeFilePending, 2: upgradeFinalized, 5: upgradeRootPending, 13: rollbackRootPending}
	edges := map[upgradePhase][]upgradePhase{
		upgradeReady:        {upgradeFilePending, upgradeRootPending, rollbackRootPending, upgradeFinalized},
		upgradeFilePending:  {upgradeReady, upgradeFilePending, rollbackRootPending},
		upgradeRootPending:  {upgradeReady, rollbackRootPending},
		rollbackRootPending: {upgradeReady, rollbackRootPending},
	}
	for bits := range 16 {
		j := upgradeJournal{InstanceID: "id", Directory: "upgrade-old", Pending: bits&1 != 0, Finalized: bits&2 != 0, RollingBack: bits&8 != 0}
		if bits&4 != 0 {
			j.Root = &rootMove{}
		}
		if err := writeUpgrade(path, j); err != nil {
			t.Fatal(err)
		}
		from := valid[bits]
		got, err := p.readUpgrade("demo")
		if got.phase() != from || (err != nil) != (from == upgradeInvalid) || (p.upgradeFence("demo") == nil) != (bits == 0 || bits == 2) {
			t.Fatalf("flags %04b: phase %d, error %v", bits, got.phase(), err)
		}
		for next := upgradeInvalid; next <= upgradeFinalized; next++ {
			for _, root := range []*rootMove{nil, {}} {
				candidate := j
				ok := slices.Contains(edges[from], next) && (root != nil) == (next == upgradeRootPending || next == rollbackRootPending)
				err := candidate.transition(path, next, root)
				if (err == nil) != ok || ok && candidate.phase() != next || !ok && candidate != j {
					t.Fatalf("%04b -> %d (root %v): %+v, %v", bits, next, root, candidate, err)
				}
			}
		}
	}
}

// Each byte selects a direction and crash point. Discard in-memory state
// after publication, then replay cleanup twice against the simulated binding.
func FuzzUpgradeJournalCrash(f *testing.F) {
	f.Add([]byte{0, 1, 2, 3, 4, 5, 6, 7})
	f.Add([]byte{4, 0, 2, 4}) // Switched upgrade, two interrupted rollbacks, then success.
	f.Fuzz(func(t *testing.T, steps []byte) {
		r := &rootRunner{}
		p := &Provisioner{vmRunner: r}
		path := filepath.Join(t.TempDir(), "upgrade.json")
		binding := func() model.RootFSBinding { return model.RootFSBinding{Pool: "thin", Token: uuid.NewString()} }
		i := model.Instance{ID: uuid.NewString(), Name: "demo", RootFSBinding: binding(), RootFSSizeBytes: 4096}
		j := upgradeJournal{InstanceID: i.ID, Directory: "upgrade-old"}
		for _, step := range steps[:min(len(steps), 16)] {
			phase := upgradeRootPending
			if j.Pending || step&1 != 0 {
				phase = rollbackRootPending
			}
			m := &rootMove{Instance: i.ID, From: i.RootFSBinding, Target: "thin", Operation: uuid.NewString(), Size: i.RootFSSizeBytes}
			point := step >> 1 & 3
			if point != 0 {
				m.To = binding()
			}
			if err := j.transition(path, phase, m); err != nil {
				t.Fatal(err)
			}
			r.requests = nil
			action, oldModules := "cancel", phase == upgradeRootPending
			if point == 2 {
				i.RootFSBinding, action, oldModules = m.To, "release", phase == rollbackRootPending
			} else if point == 3 {
				foreign := i
				foreign.RootFSBinding = binding()
				if _, err := p.recoverUpgradeRoot(t.Context(), foreign, j); err == nil || len(r.requests) != 0 {
					t.Fatal("foreign binding accepted")
				}
			}
			for range 2 {
				data, err := os.ReadFile(path)
				j = upgradeJournal{}
				if err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal(data, &j); err != nil {
					t.Fatal(err)
				}
				done, err := p.recoverUpgradeRoot(t.Context(), i, j)
				if err != nil || done != oldModules {
					t.Fatalf("step %d: done=%v, %v", step, done, err)
				}
			}
			if len(r.requests) != 2 || !reflect.DeepEqual(r.requests[0], r.requests[1]) || r.requests[0].Action != action || r.requests[0].OperationID != m.Operation {
				t.Fatalf("step %d: %+v", step, r.requests)
			}
			if oldModules {
				if err := j.transition(path, upgradeReady, nil); err != nil {
					t.Fatal(err)
				}
			}
		}
	})
}
