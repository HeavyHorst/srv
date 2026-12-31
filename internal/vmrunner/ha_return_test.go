package vmrunner

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"srv/internal/diskhash"
	"srv/internal/transfer"
)

func TestHAReturnDeadline(t *testing.T) {
	const mib = 1 << 20
	for _, tc := range []struct {
		name                string
		host                [4]int64
		snapshot, candidate transfer.Group
		delta, reject       bool
	}{
		{"shared host", [4]int64{64 * mib}, transfer.Group{Read: "256MiB/s"}, transfer.Group{}, false, true},
		{"shared default", [4]int64{}, transfer.Group{}, transfer.Group{Read: "64MiB/s"}, false, true},
		{"snapshot read", [4]int64{}, transfer.Group{Read: "32MiB/s"}, transfer.Group{}, false, true},
		{"serialized reads", [4]int64{}, transfer.Group{Read: "64MiB/s"}, transfer.Group{Read: "256MiB/s"}, false, true},
		{"independent directions", [4]int64{128 * mib, 128 * mib}, transfer.Group{}, transfer.Group{}, false, false},
		{"candidate write", [4]int64{}, transfer.Group{}, transfer.Group{Write: "32MiB/s"}, false, true},
		{"delta index", [4]int64{128 * mib}, transfer.Group{}, transfer.Group{}, true, true},
		{"delta writes unknown", [4]int64{0, 1}, transfer.Group{}, transfer.Group{}, true, false},
		{"unrelated limits", [4]int64{0, 0, 1, 1}, transfer.Group{Write: "1B/s"}, transfer.Group{}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			groups := map[string]transfer.Group{"default": tc.candidate}
			pools := map[string]string{}
			if tc.snapshot != (transfer.Group{}) {
				groups["snap"], pools["fast"] = tc.snapshot, "snap"
			}
			s, err := transfer.New(transfer.Limits{Rates: tc.host, Concurrency: 1}, groups, pools)
			if err != nil {
				t.Fatal(err)
			}
			err = checkHAReturnDeadline(s.Budget, "fast", []int64{50 << 30, 50 << 30}, tc.delta)
			if (err != nil) != tc.reject {
				t.Fatalf("reject=%v, got %v", tc.reject, err)
			}
		})
	}
	for _, rate := range []int64{1, math.MaxInt64} {
		b := transfer.Budget{Rates: map[string][4]int64{"": {rate}}}
		if err := checkHAReturnDeadline(b, "fast", []int64{1 << 62}, true); (err != nil) != (rate == 1) {
			t.Fatal(rate, err)
		}
	}
}

func TestHAReturnDeadlineBoundary(t *testing.T) {
	// At 1 MiB/s the two full passes fit just below 900 MiB. A delta
	// needs an additional index scan even when no writes are necessary.
	b := transfer.Budget{Rates: map[string][4]int64{"": {1 << 20}}}
	for _, tc := range []struct {
		delta bool
		limit int64
	}{{false, 900 << 20}, {true, 600 << 20}} {
		for _, offset := range []int64{-512, 0, 512} {
			err := checkHAReturnDeadline(b, "fast", []int64{1 << 20, tc.limit - (1 << 20) + offset}, tc.delta)
			if (err == nil) != (offset < 0) {
				t.Fatalf("wrong return deadline: delta=%t offset=%d", tc.delta, offset)
			}
		}
	}
}

func TestHAReturnDeadlineBeforeCapture(t *testing.T) {
	s, q := preCopyFixture(t, 0, "disable")
	q.Action = "precopy-reserve"
	requirePreCopy(t, s, q, "reserved")
	s.transfers = &transfer.Scheduler{Budget: transfer.Budget{Rates: map[string][4]int64{"": {1}}}}
	req := haReturnRequest{Job: q, ID: uuid.NewString()}
	if data, err := s.runHAReturn(t.Context(), req, nil); err != nil || data != nil {
		t.Fatal(data, err)
	}
	_, err := s.runHAReturn(t.Context(), req, func(context.Context, string, func(context.Context, []haCopyFile) error) error {
		t.Fatal("entered capture")
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "stream timeout") {
		t.Fatal(err)
	}
	if j, err := s.readPreCopy(q.Name); err != nil || j.Return != nil {
		t.Fatal(j, err)
	}
}

func TestHAReturnPrivateSet(t *testing.T) {
	s, q := preCopyFixture(t, 0, "disable")
	q.Action = "precopy-reserve"
	requirePreCopy(t, s, q, "reserved")
	layout, err := haCopyLayout(q)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	src := haCopyFiles(t, layout, "fast")
	if _, err := src[0].file.WriteAt([]byte{1}, diskhash.BlockSize); err != nil {
		t.Fatal(err)
	}
	j, err := s.readPreCopy(q.Name)
	if err != nil {
		t.Fatal(err)
	}
	j.Return = &haReturnState{ID: uuid.NewString(), Dirty: true}
	first, err := s.copyHAReturn(ctx, j, src, "")
	if err != nil {
		t.Fatal(err)
	}
	for i, d := range first.Disks {
		if d.ReadBytes != layout[i].Size || d.WrittenBytes != d.ReadBytes || d.VerifiedBytes != d.ReadBytes {
			t.Fatal(d)
		}
	}
	if _, err := src[0].file.WriteAt([]byte{0}, diskhash.BlockSize); err != nil {
		t.Fatal(err)
	}
	if _, err := src[1].file.WriteAt([]byte{7}, 3); err != nil {
		t.Fatal(err)
	}
	final, err := s.copyHAReturn(ctx, j, src, first.Digest)
	if err != nil || final.Digest == first.Digest || final.Disks[0].WrittenBytes != 512 || final.Disks[1].WrittenBytes != 1024 || final.Disks[0].VerifiedBytes != layout[0].Size {
		t.Fatal(final, err)
	}
	originals := haCopyFiles(t, layout, "fast")
	started := false
	begin := func() error { started = true; return nil }
	if _, err := compareHAReturn(ctx, layout, src, originals, "", first.Digest, begin); err == nil || started {
		t.Fatal("changed source reached restore intent")
	}
	restored, err := compareHAReturn(ctx, layout, src, originals, "", final.Digest, begin)
	if err != nil || !started || restored.Digest != final.Digest || restored.Disks[0].WrittenBytes != 0 || restored.Disks[1].WrittenBytes != 1024 {
		t.Fatal(restored, err)
	}
	if err := os.WriteFile(s.returnPath(q, 1), make([]byte, 1024), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.copyHAReturn(ctx, j, src, final.Digest); err == nil {
		t.Fatal("changed detached candidate was accepted")
	}
}

func TestHAReturnInterruptedDiskIO(t *testing.T) {
	for _, tc := range []struct {
		name      string
		direction transfer.Direction
		disk      int
	}{
		{"write-root", transfer.Write, 0}, {"write-data", transfer.Write, 1},
		{"readback-root", transfer.Read, 0}, {"readback-data", transfer.Read, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, q := preCopyFixture(t, 0, "disable")
			q.Action = "precopy-reserve"
			requirePreCopy(t, s, q, "reserved")
			j, err := s.readPreCopy(q.Name)
			if err != nil {
				t.Fatal(err)
			}
			layout, err := haCopyLayout(q)
			if err != nil {
				t.Fatal(err)
			}
			src := haCopyFiles(t, layout, "snapshot")
			for i := range src {
				if _, err := src[i].file.WriteAt([]byte{byte(i + 1)}, layout[i].Size-1); err != nil {
					t.Fatal(err)
				}
			}
			// Only private candidates use the default pool. Their first read
			// in a full round is the independent readback after all Sync calls.
			failAt := int64(diskhash.BlockSize)
			if tc.disk == 1 {
				failAt = layout[0].Size
			}
			var offset int64
			failed := errors.New("candidate I/O interrupted")
			ctx := transfer.WithGrant(t.Context(), func(_ context.Context, r transfer.Request) error {
				if r.Pool == "" && r.Direction == tc.direction {
					if offset == failAt {
						return failed
					}
					offset += int64(r.Bytes)
				}
				return nil
			}, "ha")
			req := haReturnRequest{Job: q, ID: uuid.NewString()}
			got, err := s.performHAReturn(ctx, req, j, func(ctx context.Context, _ string, copySet func(context.Context, []haCopyFile) error) error {
				return copySet(ctx, src)
			})
			if got != nil || !errors.Is(err, failed) {
				t.Fatal(got, err)
			}
			for range 2 {
				s = NewServer(s.log, s.config)
				if data, err := s.runHAReturn(t.Context(), req, nil); data != nil || err == nil || !strings.Contains(err.Error(), "abort required") {
					t.Fatal(data, err)
				}
				j, err := s.readPreCopy(q.Name)
				if err != nil || j.Return == nil || !j.Return.Dirty || j.Return.Data.Digest != "" || j.Disable != nil || s.matchHAFence(q) != nil || s.checkLocalDiskLocked(q.Name) == nil {
					t.Fatal("lost interrupted return fence", j, err)
				}
				for i := range src {
					want := byte(i + 1)
					if tc.direction == transfer.Write && i >= tc.disk {
						want = 0
					}
					b, err := os.ReadFile(s.returnPath(q, i))
					if err != nil || int64(len(b)) != layout[i].Size || b[len(b)-1] != want {
						t.Fatalf("unexpected candidate at disk %d: %v", i, err)
					}
				}
			}
			q.Action, q.PreCopy.AbortID = "precopy-abort", uuid.NewString()
			requirePreCopy(t, s, q, "aborted")
		})
	}
}

func TestHAReturnFenceAndReplay(t *testing.T) {
	s, q := preCopyFixture(t, 0, "disable")
	q.Action = "precopy-reserve"
	requirePreCopy(t, s, q, "reserved")
	ctx := t.Context()
	c := receiptHTTPClient(t, s.Handler())
	id := uuid.NewString()
	if data, err := c.HAReturnReceipt(ctx, q, id, 0); err != nil || data != nil {
		t.Fatal(data, err)
	}
	j, err := s.readPreCopy(q.Name)
	if err != nil {
		t.Fatal(err)
	}
	j.Return = &haReturnState{ID: id, Dirty: true}
	if err := s.saveHAReturn(j); err != nil {
		t.Fatal(err)
	}
	if _, err := c.HAReturnReceipt(ctx, q, id, 0); err == nil {
		t.Fatal("resumed dirty copy")
	}
	layout, err := haCopyLayout(q)
	if err != nil {
		t.Fatal(err)
	}
	data, err := s.copyHAReturn(ctx, j, haCopyFiles(t, layout, "fast"), "")
	if err != nil {
		t.Fatal(err)
	}
	j.Return.Data, j.Return.Dirty = data, false
	if err := s.saveHAReturn(j); err != nil {
		t.Fatal(err)
	}
	// A lost response must not make the old receipt replayable under a
	// different owner, even when the original guest is still running.
	dir := filepath.Join(s.haRoot(), q.Set.ResourceID)
	owner, err := readHARecord(dir)
	if err != nil {
		t.Fatal(err)
	}
	other := owner
	other.Request.OperationID = uuid.NewString()
	if err := other.write(dir); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		s = NewServer(s.log, s.config)
		c = receiptHTTPClient(t, s.Handler())
		if got, err := c.HAReturnReceipt(ctx, q, id, 0); got != nil || err == nil || !strings.Contains(err.Error(), "owner changed") {
			t.Fatal(got, err)
		}
	}
	if err := owner.write(dir); err != nil {
		t.Fatal(err)
	}
	if got, err := c.HAReturnReceipt(ctx, q, id, 0); err != nil || !reflect.DeepEqual(got, &data) {
		t.Fatal(got, err)
	}
	if _, err := c.HAReturnReceipt(ctx, q, uuid.NewString(), 0); err == nil {
		t.Fatal("replayed another request")
	}
	if _, err := c.FinalHAReturn(ctx, q, uuid.NewString(), 1, data.Digest); err == nil {
		t.Fatal("finalized running guest")
	}
	abort := uuid.NewString()
	j.Return.Closing = receiptKey(abort)
	if err := s.saveHAReturn(j); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(s.returnPath(q, 0)); err != nil {
		t.Fatal(err)
	}
	if _, err := c.HAReturnReceipt(ctx, q, id, 0); err == nil {
		t.Fatal("replayed partially removed set")
	}
	q.Action, q.PreCopy.AbortID = "precopy-abort", abort
	requirePreCopy(t, s, q, "aborted")
	requirePreCopy(t, s, q, "aborted")
	for i := range layout {
		if _, err := os.Stat(s.returnPath(q, i)); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("left private disk", i, err)
		}
	}
	if err := s.matchHAFence(q); err != nil || s.checkLocalDiskLocked(q.Name) == nil {
		t.Fatal("abort lost owner fence", err)
	}
}

func TestHAReturnCloseProof(t *testing.T) {
	for _, action := range []string{"precopy-release", "precopy-abort"} {
		t.Run(action, func(t *testing.T) {
			s, q := preCopyFixture(t, 0, "disable")
			q.Action = "precopy-reserve"
			requirePreCopy(t, s, q, "reserved")
			j, err := s.readPreCopy(q.Name)
			if err != nil {
				t.Fatal(err)
			}
			id := uuid.NewString()
			j.Return = &haReturnState{ID: id, Dirty: true}
			layout, err := haCopyLayout(q)
			if err != nil {
				t.Fatal(err)
			}
			data, err := s.copyHAReturn(t.Context(), j, haCopyFiles(t, layout, "fast"), "")
			if err != nil {
				t.Fatal(err)
			}
			j.Return.Data, j.Return.Dirty, j.Return.Parent, j.Return.Round = data, false, receiptKey("parent"), 1
			if err := s.saveHAReturn(j); err != nil {
				t.Fatal(err)
			}
			// Even if the IDs coincide, only an explicit release installs the fence.
			q.Action, q.PreCopy.AbortID = action, id
			step, want := "aborted", ""
			if action == "precopy-release" {
				step, want = "released", data.Digest
			}
			requirePreCopy(t, s, q, step)
			requirePreCopy(t, s, q, step)
			closed, err := s.readPreCopy(q.Name)
			if err != nil || closed.Active != nil || closed.Return != nil || (closed.Disable != nil) != (want != "") || closed.Aborted[q.OperationID].Verified != want {
				t.Fatal(closed, err)
			}
			if err := s.matchHAFence(q); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestHAReturnCandidateOwnership(t *testing.T) {
	for _, mode := range []string{"collision", "replacement"} {
		t.Run(mode, func(t *testing.T) {
			s, q := preCopyFixture(t, 0, "disable")
			q.Action = "precopy-reserve"
			requirePreCopy(t, s, q, "reserved")
			j, err := s.readPreCopy(q.Name)
			if err != nil {
				t.Fatal(err)
			}
			layout, err := haCopyLayout(q)
			if err != nil {
				t.Fatal(err)
			}
			path := s.returnPath(q, 1)
			sentinel := make([]byte, layout[1].Size)
			if mode == "collision" {
				sentinel[0] = 42
				if err := os.WriteFile(path, sentinel, 0600); err != nil {
					t.Fatal(err)
				}
			}
			j.Return = &haReturnState{ID: uuid.NewString(), Dirty: true}
			src := haCopyFiles(t, layout, "fast")
			data, err := s.copyHAReturn(t.Context(), j, src, "")
			if mode == "collision" {
				if !errors.Is(err, os.ErrExist) {
					t.Fatal(err)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				j.Return.Data, j.Return.Dirty = data, false
				if err := s.saveHAReturn(j); err != nil {
					t.Fatal(err)
				}
				// Same bytes, size and mode, different inode.
				if err := os.WriteFile(path+".other", sentinel, 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(path+".other", path); err != nil {
					t.Fatal(err)
				}
				if _, err := s.copyHAReturn(t.Context(), j, src, data.Digest); err == nil {
					t.Fatal("reused replacement")
				}
			}
			q.Action, q.PreCopy.AbortID = "precopy-abort", uuid.NewString()
			for range 2 {
				s = NewServer(s.log, s.config)
				if _, err := s.applyHA(t.Context(), q); err == nil || s.checkPreCopyFence(q.Name) == nil {
					t.Fatal("released reservation with unknown candidate")
				}
				if got, err := os.ReadFile(path); err != nil || !reflect.DeepEqual(got, sentinel) {
					t.Fatal("changed unknown file", err)
				}
			}
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			requirePreCopy(t, s, q, "aborted")
			if _, err := os.Stat(s.returnPath(q, 0)); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("left owned disk", err)
			}
		})
	}
}

func TestHAReturnFailedCapture(t *testing.T) {
	s, q := preCopyFixture(t, 0, "disable")
	q.Action = "precopy-reserve"
	requirePreCopy(t, s, q, "reserved")
	j, err := s.readPreCopy(q.Name)
	if err != nil {
		t.Fatal(err)
	}
	req := haReturnRequest{Job: q, ID: uuid.NewString()}
	lost := errors.New("lost freeze acknowledgment")
	d := testDRBD(t, 0)
	d.dir = filepath.Join(s.haRoot(), q.Set.ResourceID)
	owner, err := readHARecord(d.dir)
	if err != nil {
		t.Fatal(err)
	}
	intent := haBackupIntent{guard: &d, HALiveBackup: HALiveBackup{
		Binding: owner.Request, Owner: q.PreCopy.Owner, JobID: req.ID, SeriesID: q.PreCopy.Series,
		StoreID: uuid.NewString(), ManifestID: q.OperationID,
	}}
	for i, lv := range d.lvs {
		intent.addOrigin(i, strings.Repeat("d", 32), lv.UUID)
	}
	got, err := s.performHAReturn(t.Context(), req, j, func(ctx context.Context, dir string, copySet func(context.Context, []haCopyFile) error) error {
		return captureSet(ctx, &intent, nil, &haCut{}, func(step, reply string) error {
			if step != "freeze" {
				t.Fatal(step)
			}
			return lost
		}, time.Now().Add(haCutWindow), func([]pinnedSnapshot) error {
			t.Fatal("published unconfirmed capture")
			return nil
		})
	})
	if got != nil || !errors.Is(err, lost) {
		t.Fatal(got, err)
	}
	s = NewServer(s.log, s.config)
	j, err = s.readPreCopy(q.Name)
	if err != nil || j.Return == nil || !j.Return.Dirty || j.Return.Data.Digest != "" || j.Disable != nil {
		t.Fatal(j, err)
	}
	for i := range q.Disks {
		if _, err := os.Stat(s.returnPath(q, i)); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("unexpected private disk", i, err)
		}
	}
	if got, err := s.runHAReturn(t.Context(), req, nil); got != nil || err == nil || !strings.Contains(err.Error(), "guest thaw not confirmed") {
		t.Fatal("missing recovery fence", got, err)
	}
	if s.checkPreCopyFence(q.Name) == nil || s.matchHAFence(q) != nil || s.recoverBackupIntent(d.dir, false) == nil {
		t.Fatal("lost recovery state")
	}
}
