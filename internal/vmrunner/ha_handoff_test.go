package vmrunner

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/google/uuid"
	"srv/internal/diskhash"
)

func TestHAHandoffStandby(t *testing.T) {
	oldInspect, oldRelease := inspectHandoff, releaseHandoffSpace
	t.Cleanup(func() { inspectHandoff, releaseHandoffSpace = oldInspect, oldRelease })
	for _, node := range []int{1, 2} {
		s, job := preCopyFixture(t, 1, "enable")
		job.Action = "precopy-reserve"
		if node == 2 {
			s.config.HA.Witness.Name, s.config.HAHost = "witness", "witness"
			job = HARequest{Action: job.Action, Set: job.Set, Generation: 1, OperationID: job.OperationID}
			job.Set.Topology = s.config.HA.Digest()
		} else {
			requirePreCopy(t, s, job, "reserved")
		}
		q := job
		q.Action, q.PreCopy, q.Set.Nodes = "synced", nil, testDRBD(t, node).set.Nodes
		dir := filepath.Join(s.haRoot(), job.Set.ResourceID)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		boot, err := hostBootID()
		if err != nil {
			t.Fatal(err)
		}
		r := haRecord{Request: q, BootID: boot, Step: "synced", RoundTarget: &haTargetState{Activating: true, Configuring: true}}
		if err := r.write(dir); err != nil {
			t.Fatal(err)
		}
		var lost = errors.New("lost quorum")
		checks := 0
		inspectHandoff = func(d haDRBD, _ context.Context, r haRecord, _ []uint64, admission bool) error {
			if admission != (checks < 2) {
				t.Fatal("capacity gate must precede the durable decision and never block recovery")
			}
			if d.node != node || !reflect.DeepEqual(d.set, q.Set) {
				t.Fatal("misplaced check")
			}
			checks++
			if checks == 3 {
				return lost
			}
			return nil
		}
		releaseHandoffSpace = func(s *Server, _ context.Context, n int, j HARequest, release bool) error {
			if n != 1 || !release || !reflect.DeepEqual(j, job) || s.matchHAFence(q) != nil || s.checkPreCopyFence(q.Name) == nil {
				t.Fatal("unsafe release")
			}
			return nil
		}
		req := HARoundRequest{Job: job, Set: q.Set, ID: uuid.NewString(), Action: "commit-probe", Round: 2, Parent: uuid.NewString(), Digest: receiptKey("live")}
		apply := func(req HARoundRequest, step string) {
			t.Helper()
			got, err := s.applyHARound(t.Context(), req)
			if err != nil || got.Step != step || got.BootID != boot || !reflect.DeepEqual(got.Set, q.Set) {
				t.Fatal(got, err)
			}
		}
		apply(req, "gated")
		req.Action, req.Parent, req.Digest = "adopt", req.ID, receiptKey("final")
		if _, err := s.applyHARound(t.Context(), req); !errors.Is(err, lost) {
			t.Fatal(err)
		}
		activate := req
		activate.Action = "activate"
		if _, err := s.haHandoff(t.Context(), node, activate); err == nil {
			t.Fatal("activated incomplete adoption")
		}
		for _, action := range []string{"down", "adopt"} {
			stale := req
			stale.Action, stale.Digest = action, receiptKey("other")
			if _, err := s.applyHARound(t.Context(), stale); err == nil {
				t.Fatal("accepted conflicting decision", action)
			}
		}
		apply(req, "adopted")
		apply(req, "adopted")
		if node == 1 && (s.matchHAFence(q) != nil || s.checkPreCopyFence(job.Name) != nil) {
			t.Fatal("missing standby fence or leaked pre-copy fence")
		}
		current, err := readHARecord(dir)
		if err != nil || current.RoundTarget != nil || current.Request.PreCopy != nil {
			t.Fatal(current, err)
		}
		switchReq := q
		switchReq.Action, switchReq.OperationID = "switch-check", uuid.NewString()
		takeover := q
		takeover.Action = "takeover-check"
		for _, check := range []HARequest{switchReq, takeover} {
			if _, err := current.next(check, node); err == nil {
				t.Fatal("eligible before activation", check.Action)
			}
		}
		stale := activate
		stale.Digest = receiptKey("other")
		if _, err := s.haHandoff(t.Context(), node, stale); err == nil {
			t.Fatal("activated mismatched decision")
		}
		checks = 2
		if _, err := s.haHandoff(t.Context(), node, activate); !errors.Is(err, lost) {
			t.Fatal("activated unhealthy replica", err)
		}
		if current, err = readHARecord(dir); err != nil || current.Step != "adopted" {
			t.Fatal(current, err)
		}
		for range 2 {
			got, err := s.haHandoff(t.Context(), node, activate)
			if err != nil || got.Step != "standby" || got.BootID != boot || !reflect.DeepEqual(got.Set, q.Set) {
				t.Fatal(got, err)
			}
		}
		if current, err = readHARecord(dir); err != nil || current.Step != "standby" {
			t.Fatal(current, err)
		}
		if _, err := current.next(takeover, node); err != nil {
			t.Fatal("ordinary takeover blocked", err)
		}
		if _, err := current.next(switchReq, node); err != nil {
			t.Fatal("ordinary switch blocked", err)
		}
		checks = 2
		if _, err := s.haHandoff(t.Context(), node, activate); !errors.Is(err, lost) {
			t.Fatal("replayed unhealthy receipt", err)
		}
		current.Request.OperationID = switchReq.OperationID
		if err := current.write(dir); err != nil {
			t.Fatal(err)
		}
		if _, err := s.haHandoff(t.Context(), node, activate); err == nil {
			t.Fatal("replayed superseded receipt")
		}
	}
}

func TestHAHandoffImageAcrossStop(t *testing.T) {
	s, _, _ := newRunnerShutdownTestServer(t)
	q := haCopyFixture()
	q.Disks[1].Block = BlockVolume{SizeBytes: 1024}
	root := filepath.Join(s.config.InstancesDir, q.Name)
	paths := []string{filepath.Join(root, "disk", "rootfs.img"), filepath.Join(root, "volumes", q.Disks[1].ID, "data.img")}
	for i, p := range paths {
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, make([]byte, q.Set.Sizes[i]), 0600); err != nil {
			t.Fatal(err)
		}
	}
	mockHARoundDrives(t, s, q.Name, paths[0])
	ids, err := s.haRoundOrigins(q, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	haDriveStat = func(string) (os.FileInfo, error) { t.Fatal("jailed drive used after stop"); return nil, nil }
	if _, err := s.haRoundOrigins(q, ids, true); err != nil {
		t.Fatal(err)
	}
	for i, p := range paths {
		writer, err := os.OpenFile(p, os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.haRoundOrigins(q, ids, true); err == nil {
			t.Fatal("open writer", p)
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(p, p+".old"); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, make([]byte, q.Set.Sizes[i]), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := s.haRoundOrigins(q, ids, true); err == nil {
			t.Fatal("accepted replacement", p)
		}
		if err := os.Rename(p+".old", p); err != nil {
			t.Fatal(err)
		}
	}
}

func TestHAHandoffSourceSealed(t *testing.T) {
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
	req := HARoundRequest{Job: job, Set: q.Set, Action: "final", ID: uuid.NewString(), Round: 2, Parent: uuid.NewString(), Digest: receiptKey("live")}
	state := haRoundJournal{Job: job.OperationID, Round: 2, Parent: req.Parent, Digest: req.Digest, Sequences: []uint64{1, 2}, Origins: make([]haImageIdentity, 2)}
	save := func() {
		if err := atomicColdJSON(filepath.Join(dir, "copy-v1.json"), state, 0600); err != nil {
			t.Fatal(err)
		}
		if err := atomicColdJSON(filepath.Join(dir, "copy-intent.json"), state.Parent, 0600); err != nil {
			t.Fatal(err)
		}
	}
	save()
	if _, err := s.applyHARound(t.Context(), req); err == nil {
		t.Fatal("final while running")
	}
	adopt := req
	adopt.ID, adopt.Action = req.Parent, "adopt"
	if _, err := s.applyHARound(t.Context(), adopt); err == nil {
		t.Fatal("adopted a live round")
	}
	abort, p := job, *job.PreCopy
	p.AbortID = uuid.NewString()
	abort.Action, abort.PreCopy = "precopy-abort-check", &p
	if _, err := s.preCopyAbortCheck(abort); err != nil {
		t.Fatal(err)
	}
	state.Parent, state.Digest = req.ID, receiptKey("final")
	state.Final = &haFinalReceipt{Binding: req.handoffBinding(), Data: HADataResult{Digest: state.Digest, Disks: make([]HADataDisk, 2)}}
	save()
	if _, err := s.preCopyAbortCheck(abort); err == nil {
		t.Fatal("admitted abort after seal")
	}
	for _, action := range []string{"cleanup", "demote", "copy", "final"} {
		stale := HARoundRequest{Job: job, Set: q.Set, Action: action, ID: uuid.NewString()}
		if _, err := s.applyHARound(t.Context(), stale); err == nil {
			t.Fatal("rollback admitted", action)
		}
	}
	if got, err := readHARoundJournal(dir, req); err != nil || !reflect.DeepEqual(got, state) {
		t.Fatal(got, err)
	}
}

func TestHAHandoffOwner(t *testing.T) {
	s, job := preCopyFixture(t, 1, "enable")
	s.config.HAHost = s.config.HA.Data[0].Name
	job.Action = "precopy-reserve"
	o := &job.PreCopy.Owner
	o.PID = 1 << 29 // no process on this boot
	unlock, err := s.lockName(job.Name)
	if err != nil {
		t.Fatal(err)
	}
	r := startReceipt{StartResultRequest: StartResultRequest{job.Name, job.InstanceID, o.RequestID, o.BootID}, State: "closed", PID: o.PID, Ticks: o.Ticks}
	if err := s.writeReceipt(r); err != nil {
		t.Fatal(err)
	}
	if err := atomicColdJSON(s.preCopyPath(job.Name), preCopyJournal{Version: 1, Name: job.Name, Active: &job, Aborted: map[string]preCopyAbort{}}, 0600); err != nil {
		t.Fatal(err)
	}
	unlock()
	dir := filepath.Join(s.haRoot(), job.Set.ResourceID)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	q := job
	q.Action, q.PreCopy, q.Set.Nodes = "synced", nil, testDRBD(t, 0).set.Nodes
	if err := (haRecord{Request: q, Step: "synced", BootID: o.BootID, RoundTarget: &haTargetState{}}).write(dir); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(s.config.InstancesDir, q.Name)
	paths := []string{filepath.Join(root, "disk", "rootfs.img"), filepath.Join(root, "volumes", q.Disks[1].ID, "data.img")}
	for i, p := range paths {
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, make([]byte, q.Set.Sizes[i]), 0600); err != nil {
			t.Fatal(err)
		}
	}
	mockHARoundDrives(t, s, q.Name, paths[0])
	ids, err := s.haRoundOrigins(q, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	req := HARoundRequest{Job: job, Set: q.Set, Action: "final", ID: uuid.NewString(), Round: 2, Parent: uuid.NewString(), Digest: receiptKey("live")}
	layout, err := haCopyLayout(job)
	if err != nil {
		t.Fatal(err)
	}
	var index bytes.Buffer
	digest, _, err := diskhash.Build(t.Context(), bytes.NewReader(make([]byte, q.Set.Sizes[0]+q.Set.Sizes[1])), layout, nil, nil, &index)
	if err != nil {
		t.Fatal(err)
	}
	key, err := haRoundBinding(job, req.ID)
	if err != nil {
		t.Fatal(err)
	}
	proof := haRoundProof{Binding: key, Digest: digest, Sequences: []uint64{1, 2}, Images: make([]imageRef, 2), Thin: make([]backupRef, 2)}
	proof.Checksum = proof.checksum()
	data := HADataResult{Digest: digest}
	for i, d := range job.Disks {
		data.Disks = append(data.Disks, HADataDisk{ID: d.ID, VerifiedBytes: q.Set.Sizes[i]})
	}
	state := haRoundJournal{Job: job.OperationID, Round: 2, Parent: req.ID, Digest: digest, Sequences: proof.Sequences, Origins: ids, Final: &haFinalReceipt{Binding: req.handoffBinding(), Data: data}}
	path := haRoundPath(dir, req.ID)
	for p, v := range map[string]any{filepath.Join(dir, "copy-v1.json"): state, filepath.Join(dir, "copy-intent.json"): req.ID, path + ".owner": key, path + ".verified": proof} {
		if err := atomicColdJSON(p, v, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(path+".index", index.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	oldInspect, oldRelease := inspectHandoff, releaseHandoffSpace
	t.Cleanup(func() { inspectHandoff, releaseHandoffSpace = oldInspect, oldRelease })
	inspectHandoff = func(d haDRBD, _ context.Context, _ haRecord, seq []uint64, _ bool) error {
		if d.node != 0 || !reflect.DeepEqual(seq, proof.Sequences) {
			t.Fatal("changed pins")
		}
		return nil
	}
	if got, err := s.applyHARound(t.Context(), req); err != nil || got.Step != "verified" || !reflect.DeepEqual(got.Data, &data) {
		t.Fatal(got, err)
	}
	interrupted := errors.New("interrupted after snapshot release")
	releaseHandoffSpace = func(s *Server, _ context.Context, n int, j HARequest, release bool) error {
		if n != 0 || !release || s.matchHAFence(j) != nil || s.checkPreCopyFence(j.Name) == nil {
			t.Fatal("unfenced release")
		}
		return interrupted
	}
	req.Action, req.Parent, req.Digest = "adopt", req.ID, digest
	if _, err := s.applyHARound(t.Context(), req); !errors.Is(err, interrupted) {
		t.Fatal(err)
	}
	if _, err := os.Stat(path + ".owner"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("leaked pin", err)
	}
	interrupted = nil
	for range 2 {
		if got, err := s.applyHARound(t.Context(), req); err != nil || got.Step != "owned" || got.Digest != digest || got.BootID != o.BootID {
			t.Fatal(got, err)
		}
	}
	if s.matchHAFence(job) != nil || s.checkPreCopyFence(job.Name) != nil {
		t.Fatal("unsafe ownership fence")
	}
	q.Action = "owned"
	if current, err := readHARecord(dir); err != nil || current.RoundTarget != nil || !reflect.DeepEqual(current.Request, q) {
		t.Fatal(current, err)
	}
}
