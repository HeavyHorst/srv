package vmrunner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"srv/internal/config"
)

func TestHAInitialJournalPublication(t *testing.T) {
	old := reserveHAPlacement
	t.Cleanup(func() { reserveHAPlacement = old })
	reserveHAPlacement = func(_ context.Context, h *config.HA, node int, set HASet, others []HASet) (HAPlacement, error) {
		return haPlacementFor(h, node, set, others, HAInventory{})
	}
	for _, step := range []string{"reserved", "purged"} {
		t.Run(step, func(t *testing.T) {
			d := testDRBD(t, 2)
			d.h.PortMin, d.h.PortMax, d.h.MinorMax = 7789, 7791, 5
			s := &Server{}
			s.config.HA, s.config.JailerBaseDir = d.h, d.dir
			if err := os.Mkdir(s.haRoot(), 0700); err != nil {
				t.Fatal(err)
			}
			d.set.Nodes = [3]HAPlacement{}
			q := HARequest{Action: "reserve", Set: d.set, OperationID: d.set.RequestID, Generation: 1}
			dir := filepath.Join(s.haRoot(), q.Set.ResourceID)
			req := HARoundRequest{Action: "purge", ID: uuid.NewString(), Job: q, Set: q.Set}
			reserve := func(q HARequest) (HAResult, error) {
				return s.reserveHALocked(t.Context(), 2, q, filepath.Join(s.haRoot(), q.Set.ResourceID), nil)
			}
			publish := func() (HAResult, error) {
				if step == "purged" {
					return abortBeforeReserveLocked(2, req, q, dir)
				}
				return reserve(q)
			}
			syncDir := syncColdStateDir
			t.Cleanup(func() { syncColdStateDir = syncDir })
			failure := errors.New("interrupted first record sync")
			var stage string
			syncColdStateDir = func(path string) error {
				stage = path
				if _, err := os.Lstat(dir); !os.IsNotExist(err) || filepath.Dir(path) != d.dir {
					t.Fatalf("premature journal publication: %s, %v", path, err)
				}
				return failure
			}
			if _, err := publish(); !errors.Is(err, failure) {
				t.Fatal(err)
			}
			syncColdStateDir = syncDir
			// A crash just after mkdir would have left this empty directory.
			if err := os.Mkdir(stage, 0700); err != nil {
				t.Fatal(err)
			}
			other := q
			other.Set.ResourceID, other.Set.RequestID = uuid.NewString(), uuid.NewString()
			other.OperationID = other.Set.RequestID
			first, err := reserve(other)
			if err != nil || first.Step != "reserved" {
				t.Fatal(first, err)
			}
			if got, err := publish(); err != nil || got.Step != step {
				t.Fatal(got, err)
			}
			r, err := readHARecord(dir)
			if err != nil || r.Step != step || r.BootID == "" {
				t.Fatal(r, err)
			}
			if step == "purged" {
				if r.RoundTarget == nil || r.RoundTarget.AbortID != req.ID {
					t.Fatal("lost abort binding")
				}
				if _, err := reserve(q); err == nil {
					t.Fatal("resurrected aborted target")
				}
			} else if replay, err := reserve(q); err != nil || replay.Set.Nodes[2].Port == first.Set.Nodes[2].Port {
				t.Fatal(replay, err)
			}
			unknown := filepath.Join(s.haRoot(), ".ha-stage-unknown")
			if err := os.Mkdir(unknown, 0700); err != nil {
				t.Fatal(err)
			}
			if err := r.publishLocked(unknown); !errors.Is(err, os.ErrExist) {
				t.Fatal("did not preserve existing directory", err)
			}
			other.Set.ResourceID, other.Set.RequestID = uuid.NewString(), uuid.NewString()
			other.OperationID = other.Set.RequestID
			if _, err := reserve(other); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("ignored unknown journal entry", err)
			}
		})
	}
}

func TestHARoundJournalRollback(t *testing.T) {
	s, job := preCopyFixture(t, 0, "enable")
	job.Action = "precopy-reserve"
	job.Disks[1].Block = BlockVolume{SizeBytes: job.Set.Sizes[1]}
	requirePreCopy(t, s, job, "reserved")
	dir := filepath.Join(s.haRoot(), job.Set.ResourceID)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	q := job
	q.Action, q.PreCopy, q.Set.Nodes = "synced", nil, testDRBD(t, 0).set.Nodes
	r := haRecord{Request: q, Step: "synced", BootID: job.PreCopy.Owner.BootID, RoundTarget: &haTargetState{}}
	if err := r.write(dir); err != nil {
		t.Fatal(err)
	}
	req := HARoundRequest{Job: job, Set: q.Set, ID: uuid.NewString(), Action: "cleanup", Round: 1}
	path := filepath.Join(dir, "copy-v1.json")
	save := func(path string, value any) {
		t.Helper()
		if err := atomicColdJSON(path, value, 0600); err != nil {
			t.Fatal(err)
		}
	}
	refuse := func(req HARoundRequest, want string) {
		t.Helper()
		if _, err := s.applyHARound(t.Context(), req); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s round %d: want %q, got %v", req.Action, req.Round, want, err)
		}
	}
	refuse(req, "missing HA round journal")
	dirty := haRoundJournal{Job: job.OperationID, Round: 1, Parent: uuid.NewString(), Digest: receiptKey("parent"), Sequences: []uint64{1, 2}, Candidate: uuid.NewString()}
	confirmed := dirty
	confirmed.Candidate = ""
	copyReq := req
	copyReq.Action, copyReq.Parent, copyReq.Digest = "copy", dirty.Parent, dirty.Digest
	save(path, confirmed)
	save(filepath.Join(dir, "copy-intent.json"), confirmed.Parent)
	stale := HARoundRequest{Job: job, Set: q.Set, ID: uuid.NewString(), Action: "copy"}
	refuse(stale, "unconfirmed or dirty")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Replace(string(data), `"Candidate":"",`, "", 1)), 0600); err != nil {
		t.Fatal(err)
	}
	refuse(req, "incomplete HA round journal")
	// SQLite still reports the last confirmed parent after a write failed.
	save(path, dirty)
	save(filepath.Join(dir, "copy-intent.json"), dirty.Candidate)
	refuse(copyReq, "unconfirmed or dirty")
	// Even if the copy journal alone rolls back and no owner remains,
	// that parent can no longer authorize an incremental copy or cleanup.
	save(path, confirmed)
	refuse(copyReq, "unaccounted HA round intent")
	refuse(req, "unaccounted HA round intent")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	req.Round = 0
	refuse(req, "unaccounted HA round intent")
	refuse(stale, "unaccounted HA round intent")
	if err := os.Remove(filepath.Join(dir, "copy-intent.json")); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{dirty.Parent, dirty.Candidate} {
		binding, err := haRoundBinding(job, id)
		if err != nil {
			t.Fatal(err)
		}
		save(haRoundPath(dir, id)+".owner", binding)
		refuse(req, "unaccounted HA round artifact")
	}
	save(path, confirmed)
	refuse(req, "unaccounted HA round artifact")
	incomplete := dirty
	incomplete.Sequences = nil
	for _, invalid := range []any{nil, map[string]string{"Job": job.OperationID}, incomplete} {
		save(path, invalid)
		refuse(req, "invalid HA round journal")
	}
	for _, id := range []string{dirty.Parent, dirty.Candidate} {
		if _, err := os.Stat(haRoundPath(dir, id) + ".owner"); err != nil {
			t.Fatal("lost ownership before validation", err)
		}
	}
	// Restore the complete dirty journal. Replay after candidate release,
	// then again after the closed receipt, even with SQLite back at round 1.
	save(path, dirty)
	save(filepath.Join(dir, "copy-intent.json"), dirty.Candidate)
	if err := s.releaseHARound(t.Context(), job, dir, dirty.Candidate); err != nil {
		t.Fatal(err)
	}
	for _, round := range []int64{0, 1} {
		req.Round = round
		if got, err := s.applyHARound(t.Context(), req); err != nil || got.Step != "clean" {
			t.Fatal(got, err)
		}
	}
	if _, err := os.Stat(haRoundPath(dir, dirty.Parent) + ".owner"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("leaked parent", err)
	}
	refuse(copyReq, "unconfirmed or dirty")
}
