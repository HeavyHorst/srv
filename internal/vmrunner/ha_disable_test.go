package vmrunner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"
	"srv/internal/storage"
	"srv/internal/transfer"
)

func checkLostDisableJournal(t *testing.T, s *Server, release HARequest, node int) {
	t.Helper()
	path := s.preCopyPath(release.Name)
	if err := os.Rename(path, path+".lost"); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(s.haRoot(), release.Set.ResourceID)
	for range 2 {
		s = NewServer(s.log, s.config)
		r, err := readHARecord(dir)
		if err != nil {
			t.Fatal(err)
		}
		if node == release.Set.Source {
			start := StartRequest{Name: release.Name, InstanceID: release.InstanceID, HAResource: release.Set.ResourceID, HAGeneration: release.Generation}
			if _, err := s.pinHABootLocked(t.Context(), start); err == nil || !strings.Contains(err.Error(), "ownership not confirmed") {
				t.Fatal("old owner still eligible after loss of name journal", err)
			}
		} else {
			takeover := r.Request
			takeover.Action = "takeover-check"
			if _, err := s.applyHA(t.Context(), takeover); err == nil || !strings.Contains(err.Error(), "missing HA disable journal") {
				t.Fatal("old standby still eligible after loss of name journal", err)
			}
		}
		abort := release
		abort.Action, abort.ReturnProof = "precopy-abort", nil
		if _, err := s.applyHA(t.Context(), abort); err == nil {
			t.Fatal("accepted abort after losing name journal")
		}
		if s.checkLocalDiskLocked(release.Name) == nil {
			t.Fatal("local disks unfenced")
		}
		if _, err := s.applyHA(t.Context(), release); err == nil {
			t.Fatal("release replay recreated lost journal")
		}
	}
	if err := os.Rename(path+".lost", path); err != nil {
		t.Fatal(err)
	}
	// Roll back only the resource decision. The name journal must still
	// reject abort and a different digest before the exact release repairs it.
	sealed, err := readHARecord(dir)
	if err != nil {
		t.Fatal(err)
	}
	old := sealed
	old.Pending, old.Disable = "", nil
	if err := old.write(dir); err != nil {
		t.Fatal(err)
	}
	s = NewServer(s.log, s.config)
	bad := release
	bad.Action, bad.ReturnProof = "precopy-abort", nil
	if _, err := s.applyHA(t.Context(), bad); err == nil {
		t.Fatal("abort after resource rollback")
	}
	if node == release.Set.Source {
		if s.checkStartFencesLocked(StartRequest{Name: release.Name, HAResource: release.Set.ResourceID}) == nil {
			t.Fatal("old owner admitted after resource rollback")
		}
	} else {
		bad = release
		bad.ReturnProof = &HAReturnProof{Commit: release.PreCopy.AbortID, Digest: receiptKey("changed")}
		if _, err := s.applyHA(t.Context(), bad); err == nil {
			t.Fatal("changed release after resource rollback")
		}
	}
	requirePreCopy(t, s, release, "released")
	if got, err := readHARecord(dir); err != nil || !reflect.DeepEqual(got, sealed) {
		t.Fatal("release did not restore the sealed decision", got, err)
	}
}

func releaseDisableSource(t *testing.T, s *Server, job HARequest, digest string) HARequest {
	t.Helper()
	ctx := t.Context()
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
	j.Return = &haReturnState{ID: uuid.NewString(), Parent: receiptKey("parent"), Round: 1,
		Candidates: make([]haImageIdentity, len(job.Disks)), Data: HADataResult{Digest: digest, Disks: make([]HADataDisk, len(job.Disks))}}
	if err := s.saveHAReturn(j); err != nil {
		t.Fatal(err)
	}
	job.Action, job.PreCopy.AbortID = "precopy-release", j.Return.ID
	requirePreCopy(t, s, job, "released")
	return job
}

func TestHADisablePendingRestore(t *testing.T) {
	ctx := t.Context()
	s, q := preCopyFixture(t, 0, "disable")
	layout, err := haCopyLayout(q)
	if err != nil {
		t.Fatal(err)
	}
	src, local := haCopyFiles(t, layout, "primary"), haCopyFiles(t, layout, "local")
	for i := range src {
		if _, err := src[i].file.WriteAt([]byte{byte(i + 1)}, layout[i].Size-1); err != nil {
			t.Fatal(err)
		}
	}
	digest, err := haCopyVerified(ctx, layout, src, nil)
	if err != nil {
		t.Fatal(err)
	}
	q = releaseDisableSource(t, s, q, digest)
	q.ReturnProof = &HAReturnProof{Commit: q.PreCopy.AbortID, Digest: digest}
	q.Action, q.PreCopy = "restore", nil
	dir := filepath.Join(s.haRoot(), q.Set.ResourceID)
	oldAcquire := storage.AcquirePayload
	t.Cleanup(func() { storage.AcquirePayload = oldAcquire })
	storage.AcquirePayload = func(ctx context.Context, _ string) (context.Context, func(), error) {
		return ctx, func() {}, nil
	}
	oldInspect, oldDisks, oldLocal := inspectHAReplay, withHAReturnDisks, replayLocalDigest
	t.Cleanup(func() { inspectHAReplay, withHAReturnDisks, replayLocalDigest = oldInspect, oldDisks, oldLocal })
	failed := errors.New("interrupted before detached write")
	interrupt := true
	var attempts int
	withHAReturnDisks = func(_ *Server, ctx context.Context, _ HARequest, _ func(context.Context) error, use func(context.Context, []haCopyFile, []haCopyFile) error) error {
		attempts++
		if interrupt {
			ctx = transfer.WithGrant(ctx, func(_ context.Context, req transfer.Request) error {
				if req.Direction == transfer.Write && req.Bytes == int(layout[1].Size) {
					return failed
				}
				return nil
			}, "restore")
		}
		return use(ctx, src, local)
	}
	inspectHAReplay = func(_ context.Context, _ haRecord, _ haDRBD, phase string) error {
		if phase != "primary-idle" && phase != "synced" {
			t.Fatal(phase)
		}
		return nil
	}
	replayLocalDigest = func(*Server, context.Context, HARequest) (string, error) {
		return haCopyVerified(ctx, layout, local, nil)
	}
	if _, err := s.applyHA(ctx, q); !errors.Is(err, failed) {
		t.Fatal(err)
	}
	interrupt = false
	pending, err := readHARecord(dir)
	if err != nil || pending.Pending != "restore" || pending.Digest != digest || pending.Step != "owned" {
		t.Fatal(pending, err)
	}
	for i, d := range local {
		var b [1]byte
		if _, err := d.file.ReadAt(b[:], layout[i].Size-1); err != nil || b[0] != byte(1-i) {
			t.Fatal("wrong partial copy", i, b, err)
		}
	}
	if _, err := src[1].file.WriteAt([]byte{3}, 0); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		s = NewServer(s.log, s.config)
		bad := q
		bad.ReturnProof = &HAReturnProof{Commit: uuid.NewString(), Digest: digest}
		if _, err := s.applyHA(ctx, bad); err == nil || !strings.Contains(err.Error(), "return proof") {
			t.Fatal(err)
		}
		if _, err := s.applyHA(ctx, q); err == nil || !strings.Contains(err.Error(), "Primary changed") {
			t.Fatal(err)
		}
		if got, err := readHARecord(dir); err != nil || !reflect.DeepEqual(got, pending) || s.checkLocalDiskLocked(q.Name) == nil {
			t.Fatal("lost pending restore", got, err)
		}
	}
	if _, err := src[1].file.WriteAt([]byte{0}, 0); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		s = NewServer(s.log, s.config)
		if got, err := s.applyHA(ctx, q); err != nil || got.Step != "restored" || got.Digest != digest || attempts != 4 {
			t.Fatal(got, attempts, err)
		}
		if got, err := haCopyVerified(ctx, layout, local, nil); err != nil || got != digest || s.checkLocalDiskLocked(q.Name) == nil {
			t.Fatal(got, err)
		}
	}
}

func TestHADisableRollbackAndReplay(t *testing.T) {
	ctx := t.Context()
	digest := receiptKey("final")
	s, job := preCopyFixture(t, 0, "disable")
	job = releaseDisableSource(t, s, job, digest)
	checkLostDisableJournal(t, s, job, 0)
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
	if err != nil || r.Step != "owned" || r.Pending != "precopy-release" || r.Disable == nil || r.Disable.AbortID != job.PreCopy.AbortID || r.Disable.Verified != digest {
		t.Fatal(r, err)
	}
	oldInspect, oldDigest := inspectHAReplay, replayLocalDigest
	t.Cleanup(func() { inspectHAReplay, replayLocalDigest = oldInspect, oldDigest })
	var phase, local, disconnected string
	inspectHAReplay = func(_ context.Context, _ haRecord, d haDRBD, got string) error {
		if got != phase {
			return errors.New("unexpected DRBD state")
		}
		if phase == "absent" {
			return nil
		}
		events := strings.ReplaceAll(haInitialEvents(d), "Inconsistent", "UpToDate")
		if phase == "primary-idle" {
			events = strings.Replace(events, "role:Secondary", "role:Primary", 1)
		}
		if disconnected != "" {
			link := "conn-name:" + disconnected + " connection:"
			events = strings.Replace(events, link+"Connected", link+"Connecting", 1)
		}
		return d.checkEvents(events, phase)
	}
	replayLocalDigest = func(*Server, context.Context, HARequest) (string, error) { return local, nil }
	for _, step := range []struct{ action, receipt, phase string }{
		{"restore", "restored", "primary-idle"}, {"demote", "demoted", "secondary"}, {"down", "down", "absent"}, {"retire", "retired", "absent"},
	} {
		previous := q
		q.ReturnProof = nil
		q.Action = step.action
		r.Request, r.Digest, r.Pending = q, digest, step.action
		if q.Action == "restore" {
			r.Step, r.Pending = step.receipt, ""
		}
		if err := r.write(dir); err != nil {
			t.Fatal(err)
		}
		if q.Action == "retire" {
			path := s.preCopyPath(q.Name)
			if err := os.Rename(path, path+".lost"); err != nil {
				t.Fatal(err)
			}
			phase, local = step.phase, digest
			for range 2 {
				s = NewServer(s.log, s.config)
				if _, err := s.applyHA(ctx, q); err == nil || s.checkLocalDiskLocked(q.Name) == nil || s.checkStartFencesLocked(StartRequest{Name: q.Name}) == nil {
					t.Fatal("lost retirement fence without name journal", err)
				}
			}
			if err := os.Rename(path+".lost", path); err != nil {
				t.Fatal(err)
			}
		}
		if step.action == "restore" {
			phase, local = step.phase, digest
			for _, proof := range []*HAReturnProof{nil, {Commit: uuid.NewString(), Digest: digest}, {Commit: job.PreCopy.AbortID, Digest: receiptKey("other")}} {
				q.ReturnProof = proof
				if _, err := s.applyHA(ctx, q); err == nil {
					t.Fatal("accepted invalid proof")
				}
			}
			q.ReturnProof = &HAReturnProof{Commit: job.PreCopy.AbortID, Digest: digest}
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
		if step.phase != "absent" {
			phase = step.phase
			for _, peer := range []string{"b", "witness"} {
				disconnected = peer
				for range 2 {
					s = NewServer(s.log, s.config)
					if _, err := s.applyHA(ctx, q); err == nil || !strings.Contains(err.Error(), "unexpected DRBD peer") {
						t.Fatal(q.Action, peer, err)
					}
					if s.checkLocalDiskLocked(job.Name) == nil || s.checkStartFencesLocked(start) == nil {
						t.Fatal("lost disable fence", q.Action, peer)
					}
				}
			}
			disconnected = ""
		}
		phase, local = step.phase, receiptKey("changed")
		if _, err := s.applyHA(ctx, q); err == nil {
			t.Fatal("changed local disk accepted", q.Action)
		}
		if got, err := readHARecord(dir); err != nil || !reflect.DeepEqual(got, r) {
			t.Fatal("failed reconciliation modified pending action", got, err)
		}
		r.Step, r.Pending = step.receipt, ""
		local = digest
		if q.Action == "retire" {
			// Interrupt publication after the resource rename. Neither an
			// uncertain receipt nor a different fence may unlock this name.
			syncDir := syncColdStateDir
			t.Cleanup(func() { syncColdStateDir = syncDir })
			lost := errors.New("lost retirement sync")
			syncColdStateDir = func(path string) error {
				if path != dir || s.matchHAFence(q) != nil {
					t.Fatal("removed fence before durable retirement", path)
				}
				return lost
			}
			if _, err := s.applyHA(ctx, q); !errors.Is(err, lost) {
				t.Fatal(err)
			}
			syncColdStateDir = syncDir
			fence := s.haFencePath(q.Name)
			other := q.fence()
			other.ResourceID = uuid.NewString()
			if err := atomicColdJSON(fence, other, 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := s.applyHA(ctx, q); err == nil || s.checkLocalDiskLocked(q.Name) == nil {
				t.Fatal("accepted unrelated retirement fence", err)
			}
			if err := atomicColdJSON(fence, q.fence(), 0600); err != nil {
				t.Fatal(err)
			}
		}
		for range 2 {
			s = NewServer(s.log, s.config)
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
	q.Action = "backup-check"
	if got, err := s.applyHA(ctx, q); err != nil || got.Step != "backup-clear" {
		t.Fatal("purge backup check after retirement", got, err)
	}
	if err := os.Remove(s.preCopyPath(q.Name)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.applyHA(ctx, q); err == nil {
		t.Fatal("backup check accepted missing retirement proof")
	}
}

func TestHADisablePeerDecisionSurvivesRollback(t *testing.T) {
	s, q := preCopyFixture(t, 1, "disable")
	q.Action = "precopy-reserve"
	requirePreCopy(t, s, q, "reserved")
	q.Action, q.PreCopy.AbortID = "precopy-release", uuid.NewString()
	q.ReturnProof = &HAReturnProof{Commit: q.PreCopy.AbortID, Digest: receiptKey("final")}
	dir := filepath.Join(s.haRoot(), q.Set.ResourceID)
	// Fail between the two journals, after the resource rename but before
	// its directory sync. Even a valid, still-active reservation cannot abort.
	syncDir := syncColdStateDir
	t.Cleanup(func() { syncColdStateDir = syncDir })
	lost := errors.New("lost release sync")
	syncColdStateDir = func(path string) error {
		if path != dir {
			t.Fatal("name journal changed before resource decision", path)
		}
		return lost
	}
	if _, err := s.applyHA(t.Context(), q); !errors.Is(err, lost) {
		t.Fatal(err)
	}
	syncColdStateDir = syncDir
	for range 2 {
		s = NewServer(s.log, s.config)
		bad := q
		bad.ReturnProof = &HAReturnProof{Commit: q.PreCopy.AbortID, Digest: receiptKey("changed")}
		if _, err := s.applyHA(t.Context(), bad); err == nil {
			t.Fatal("rebound release to a different digest")
		}
		bad.Action, bad.ReturnProof = "precopy-abort", nil
		if _, err := s.applyHA(t.Context(), bad); err == nil {
			t.Fatal("aborted partially published decision")
		}
		if j, err := s.readPreCopy(q.Name); err != nil || j.Active == nil || j.Disable != nil {
			t.Fatal(j, err)
		}
	}
	requirePreCopy(t, s, q, "released")
	checkLostDisableJournal(t, s, q, 1)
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
	r, err := readHARecord(dir)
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
	oldInspect := inspectHAReplay
	t.Cleanup(func() { inspectHAReplay = oldInspect })
	inspectHAReplay = func(_ context.Context, _ haRecord, d haDRBD, phase string) error {
		if phase != "absent" || d.node != 1 {
			t.Fatal(d.node, phase)
		}
		return nil
	}
	r.Request, r.Pending = q, "down"
	if err := r.write(dir); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		s = NewServer(s.log, s.config)
		if got, err := s.applyHA(t.Context(), q); err != nil || got.Step != "down" || s.checkLocalDiskLocked(q.Name) == nil {
			t.Fatal(got, err)
		}
	}
	q.Action = "retire"
	r.Request, r.Step, r.Pending = q, "down", "retire"
	if err := s.executeHA(t.Context(), &r, haDRBD{node: 1}); err != nil || s.matchHAFence(q) != nil {
		t.Fatal("released standby before retirement receipt", err)
	}
	r.Step, r.Pending = "retired", ""
	if err := r.write(dir); err != nil {
		t.Fatal(err)
	}
	// Crash after unlink, before closing the name journal.
	if err := os.Remove(s.haFencePath(q.Name)); err != nil || s.checkLocalDiskLocked(q.Name) == nil {
		t.Fatal("lost name fence", err)
	}
	for range 2 {
		s = NewServer(s.log, s.config)
		if got, err := s.applyHA(t.Context(), q); err != nil || got.Step != "retired" || s.checkLocalDiskLocked(q.Name) != nil {
			t.Fatal(got, err)
		}
	}
}

func TestHADisableWitnessPending(t *testing.T) {
	oldInspect := inspectHAReplay
	t.Cleanup(func() { inspectHAReplay = oldInspect })
	present := errors.New("resource still present")
	var absent bool
	inspectHAReplay = func(_ context.Context, _ haRecord, d haDRBD, phase string) error {
		if d.node != 2 || phase != "absent" {
			t.Fatal(d.node, phase)
		}
		if !absent {
			return present
		}
		return nil
	}
	for _, generation := range []int64{1, 2} {
		s, q := preCopyFixture(t, 1, "disable")
		s.config.HA.Witness.Name, s.config.HAHost = "witness", "witness"
		q.Name, q.InstanceID, q.Disks, q.Set.Topology = "", "", nil, s.config.HA.Digest()
		dir := filepath.Join(s.haRoot(), q.Set.ResourceID)
		r := haRecord{BootID: q.PreCopy.Owner.BootID, Step: "standby"}
		q.Generation, q.PreCopy = generation, nil
		for _, step := range []struct{ action, receipt string }{{"down", "down"}, {"retire", "retired"}} {
			q.Action = step.action
			r.Request, r.Pending = q, q.Action
			if err := r.write(dir); err != nil {
				t.Fatal(err)
			}
			absent = false
			if _, err := s.applyHA(t.Context(), q); !errors.Is(err, present) {
				t.Fatal(q.Action, err)
			}
			absent = true
			bad := q
			bad.OperationID = uuid.NewString()
			if _, err := s.applyHA(t.Context(), bad); err == nil {
				t.Fatal("accepted unrelated witness request")
			}
			if got, err := readHARecord(dir); err != nil || !reflect.DeepEqual(got, r) {
				t.Fatal("lost witness intent", got, err)
			}
			r.Step, r.Pending = step.receipt, ""
			for range 2 {
				s = NewServer(s.log, s.config)
				if got, err := s.applyHA(t.Context(), q); err != nil || !reflect.DeepEqual(got, r.result()) {
					t.Fatal(generation, q.Action, got, err)
				}
				if got, err := readHARecord(dir); err != nil || !reflect.DeepEqual(got, r) {
					t.Fatal("incorrect witness receipt", got, err)
				}
			}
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
