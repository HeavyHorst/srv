package vmrunner

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"
)

func preCopyFixture(t *testing.T, node int, direction string) (*Server, HARequest) {
	t.Helper()
	s, _, _ := newRunnerShutdownTestServer(t)
	d := testDRBD(t, node)
	d.h.Data[0].Name, d.h.Data[1].Name = "source", "peer"
	d.h.PortMin, d.h.PortMax, d.h.MinorMax = 7789, 7791, 5
	s.config.HA, s.config.HAHost = d.h, d.h.Data[node].Name
	q := haCopyFixture()
	d.set.Sizes, d.set.Topology, d.set.ConfigHash = q.Set.Sizes, d.h.Digest(), strings.Repeat("ab", 32)
	q.Set, q.Action, q.Generation, q.OperationID = d.set, "precopy-check", 1, uuid.NewString()
	boot := receiptRequest(t).HostBootID
	q.PreCopy = &HAPreCopy{Version: 1, Direction: direction, Actor: "admin", Series: uuid.NewString(), Binding: receiptKey("binding"), Owner: HALiveOwner{RequestID: uuid.NewString(), BootID: boot, PID: 123, Ticks: 234}}
	if node == 1 {
		for i, d := range q.Disks {
			q.Disks[i].Block = BlockVolume{SizeBytes: d.Block.SizeBytes}
		}
	}
	if direction == "disable" {
		q.PreCopy.Previous = q.Set.RequestID
		if err := s.installHAStartFence(t.Context(), q.fence()); err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(s.haRoot(), q.Set.ResourceID)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		old := q
		old.PreCopy, old.OperationID, old.Action = nil, q.PreCopy.Previous, []string{"owned", "standby"}[node]
		if err := (haRecord{Request: old, Step: old.Action, BootID: boot}).write(dir); err != nil {
			t.Fatal(err)
		}
	} else {
		q.Set.RequestID, q.Set.Nodes = q.OperationID, [3]HAPlacement{}
	}
	if node == 0 {
		pid, _ := startReceiptSocketProcess(t, s.config, q.Name)
		owner, err := ObserveHALiveOwner(q.PreCopy.Owner.RequestID, boot, pid)
		if err != nil {
			t.Fatal(err)
		}
		q.PreCopy.Owner = owner
		r := startReceipt{StartResultRequest: StartResultRequest{q.Name, q.InstanceID, owner.RequestID, boot}, PID: pid, Ticks: owner.Ticks, State: "started", Digest: receiptKey("start")}
		if direction == "disable" {
			r.HAResource, r.HAGeneration = q.Set.ResourceID, q.Generation
		}
		unlock, err := s.lockName(q.Name)
		if err != nil {
			t.Fatal(err)
		}
		defer unlock()
		if err := s.writeReceipt(r); err != nil {
			t.Fatal(err)
		}
	}
	return s, q
}

func requirePreCopy(t *testing.T, s *Server, q HARequest, step string) {
	t.Helper()
	result, err := s.applyHA(t.Context(), q)
	if err != nil || result.Step != step || !reflect.DeepEqual(result.PreCopy, q.PreCopy) || !reflect.DeepEqual(q.Set, result.Set) {
		t.Fatal(q.Action, result, err)
	}
}

func TestHAPreCopyDisableLocks(t *testing.T) {
	var job struct {
		Config   ServerConfig
		Request  HARequest
		Registry string
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	if payload := os.Getenv("SRV_TEST_PRECOPY_DISABLE"); payload != "" {
		must(json.Unmarshal([]byte(payload), &job))
		s := NewServer(nil, job.Config)
		s.haRecoveryRegistry = blockRegistry{job.Registry, func(bool) (blockPolicy, blockClaims, error) {
			return blockPolicy{Pools: map[string]string{"fast": "vg/thin"}}, blockClaims{}, nil
		}}
		_, err := s.applyHA(t.Context(), job.Request)
		t.Fatalf("unexpected reserve exit: %v", err)
	}

	s, q := preCopyFixture(t, 0, "disable")
	b, d, old := backupRecoveryFixture(t)
	s.config.HA, s.config.HAHost = d.h, d.h.Data[0].Name
	old.InstanceID, old.Disks = q.InstanceID, q.Disks
	q.Action, q.Set, q.Generation, q.PreCopy.Previous = "precopy-reserve", old.Set, old.Generation, old.OperationID
	must(writeRecoveryOwner(s, b, old, q.PreCopy.Owner, "started"))
	dir := filepath.Join(s.haRoot(), q.Set.ResourceID)
	must((haRecord{Request: old, BootID: b.Owner.BootID, Step: "owned", LVs: d.lvs}).write(dir))
	b.Phase, b.Expires = "cleanup_pending", time.Now().UTC()
	ref := haReference{}
	for i := range b.Origins {
		o := &b.Origins[i]
		o.SnapshotUUID = recoveryIDs[i]
		ref.Disks = append(ref.Disks, backupRef{b.ManifestID, strings.TrimPrefix(o.Snapshot, "srv-"), "dm/uuid:LVM-" + o.VG + strings.ReplaceAll(o.SnapshotUUID, "-", ""), "LVM-" + o.VG + "lv", d.lvs[i].Size, 7})
	}
	ref.Backup = *b
	must(atomicColdJSON(filepath.Join(dir, haReferenceFile), ref, 0600))

	// Like LVM, close inherited descriptors. The waiting shell must keep
	// both locks until the reference cleanup command exits.
	script := `#!/bin/sh
exec 3>&- 4>&- 5>&-
: > "$READY"
while test -f "$READY"; do /bin/sleep 0.01; done
`
	must(os.WriteFile(filepath.Join(os.Getenv("PATH"), "lvs"), []byte(script), 0700))
	job.Config, job.Request, job.Registry = s.config, q, t.TempDir()
	payload, err := json.Marshal(job)
	must(err)
	ready := filepath.Join(job.Registry, "ready")
	child := startCrashChild(t, t.Name(), "SRV_TEST_PRECOPY_DISABLE="+string(payload), "READY="+ready)
	child.waitReady(t, ready)
	defer os.Remove(ready)
	child.killAndWait(t)
	var locks []*os.File
	for _, path := range []string{dir, filepath.Join(s.receiptDir(q.Name), "lock")} {
		f, err := os.Open(path)
		must(err)
		defer f.Close()
		locks = append(locks, f)
		if err := unix.Flock(int(f.Fd()), unix.LOCK_SH|unix.LOCK_NB); !errors.Is(err, unix.EWOULDBLOCK) {
			t.Errorf("%s not held after runner death: %v", path, err)
		}
	}
	must(os.Remove(ready))
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	for _, f := range locks {
		must(flockContext(ctx, f, unix.LOCK_EX))
	}
}

func TestHAPreCopyRecoveryAndRollback(t *testing.T) {
	for _, direction := range []string{"enable", "disable"} {
		t.Run(direction, func(t *testing.T) {
			s, q := preCopyFixture(t, 0, direction)
			ctx := t.Context()
			q.PreCopy.Owner.Ticks++
			if _, err := s.applyHA(ctx, q); err == nil {
				t.Fatal("stale runtime")
			}
			q.PreCopy.Owner.Ticks--
			if direction == "enable" {
				if _, err := s.applyHA(ctx, q); err == nil {
					t.Fatal("accepted unregistered detached LV")
				}
				q.Disks[1].Block = BlockVolume{SizeBytes: q.Set.Sizes[1]}
			}
			requirePreCopy(t, s, q, "checked")
			if _, err := os.Stat(s.preCopyPath(q.Name)); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("check wrote a journal")
			}
			q.Action = "precopy-reserve"
			requirePreCopy(t, s, q, "reserved")
			s = NewServer(s.log, s.config)
			requirePreCopy(t, s, q, "reserved")
			c := receiptHTTPClient(t, s.Handler())
			if c.CheckHAUnbound(ctx, q.Name) == nil {
				t.Fatal("unbound backup allowed")
			}
			stop := StopRequest{Name: q.Name, InstanceID: q.InstanceID, RequestID: q.PreCopy.Owner.RequestID, HostBootID: q.PreCopy.Owner.BootID, SaveState: true}
			if err := s.receiptStop(ctx, stop); err == nil || !strings.Contains(err.Error(), "pre-copy") {
				t.Fatal("RAM save", err)
			}
			stop.SaveState = false
			if err := s.receiptStop(ctx, stop); err != nil {
				t.Fatal(err)
			}
			requirePreCopy(t, s, q, "reserved")
			if s.checkStartFencesLocked(StartRequest{Name: q.Name, InstanceID: uuid.NewString()}) == nil || s.checkLocalDiskLocked(q.Name) == nil {
				t.Fatal("stale database reopened VM")
			}
			q.Action, q.PreCopy.AbortID = "precopy-abort", uuid.NewString()
			q.PreCopy.Actor = "other"
			if _, err := s.applyHA(ctx, q); err == nil || s.checkPreCopyFence(q.Name) == nil {
				t.Fatal("changed binding released name")
			}
			q.PreCopy.Actor = "admin"
			requirePreCopy(t, s, q, "aborted")
			s = NewServer(s.log, s.config)
			requirePreCopy(t, s, q, "aborted")
			if err := s.checkPreCopyFence(q.Name); err != nil {
				t.Fatal(err)
			}
			if direction == "disable" && s.matchHAFence(q) != nil {
				t.Fatal("rollback removed owner fence")
			}
			q.PreCopy.AbortID = uuid.NewString()
			if _, err := s.applyHA(ctx, q); err == nil {
				t.Fatal("changed abort ID")
			}
		})
	}
}

func TestHAPreCopyAbortAfterRoundRollback(t *testing.T) {
	for _, phase := range []string{"prepared", "dirty"} {
		t.Run(phase, func(t *testing.T) {
			s, job := preCopyFixture(t, 0, "enable")
			job.Action = "precopy-reserve"
			job.Disks[1].Block = BlockVolume{SizeBytes: job.Set.Sizes[1]}
			requirePreCopy(t, s, job, "reserved")
			ctx := t.Context()
			check := job
			p := *job.PreCopy
			p.AbortID = uuid.NewString()
			check.PreCopy, check.Action = &p, "precopy-abort-check"
			requirePreCopy(t, s, check, "abort-checked")
			if check.validate(s.config.HA, 1) == nil {
				t.Fatal("peer accepted source-only placement lookup")
			}
			dir := filepath.Join(s.haRoot(), job.Set.ResourceID)
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			placed := job
			placed.Set.Nodes = testDRBD(t, 0).set.Nodes
			placed.PreCopy, placed.Action = nil, "synced"
			r := haRecord{Request: placed, Step: "synced", BootID: p.Owner.BootID, RoundTarget: &haTargetState{Activating: true, Configuring: true}}
			if err := r.write(dir); err != nil {
				t.Fatal(err)
			}
			state := haRoundJournal{Job: job.OperationID, Parent: uuid.NewString(), Round: 1, Digest: receiptKey("parent"), Sequences: []uint64{1, 2}}
			intent := state.Parent
			if phase == "dirty" {
				state.Candidate = uuid.NewString()
				intent = state.Candidate
			}
			if err := atomicColdJSON(filepath.Join(dir, "copy-intent.json"), intent, 0600); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "copy-v1.json")
			if err := atomicColdJSON(path, state, 0600); err != nil {
				t.Fatal(err)
			}
			s = NewServer(s.log, s.config)
			if _, err := s.applyHA(ctx, job); err == nil {
				t.Fatal("reopened reservation with existing target")
			}
			p.Owner.Ticks++
			if _, err := s.applyHA(ctx, check); err == nil {
				t.Fatal("accepted wrong owner")
			}
			p.Owner.Ticks--
			abort := check
			abort.Action = "precopy-abort"
			for range 2 {
				got, err := s.applyHA(ctx, check)
				if err != nil || !check.MatchesPreCopy(got) || !reflect.DeepEqual(got.Set, placed.Set) {
					t.Fatal(got, err)
				}
				q := HARoundRequest{Job: job, Set: got.Set, ID: p.AbortID, Action: "cleanup"}
				if _, err := s.applyHARound(ctx, q); err != nil {
					t.Fatal(err)
				}
				data, err := os.ReadFile(path)
				var closed haRoundJournal
				if err != nil || json.Unmarshal(data, &closed) != nil || !closed.Closed || closed.Parent != "" || closed.Candidate != "" {
					t.Fatal(closed, err)
				}
				// Stand in for privileged DRBD teardown, then lose the abort reply.
				r.Step, r.Request.Action, r.RoundTarget.AbortID = "purged", "purge", p.AbortID
				if err := r.write(dir); err != nil {
					t.Fatal(err)
				}
				requirePreCopy(t, s, abort, "aborted")
				s = NewServer(s.log, s.config)
			}
			p.AbortID = uuid.NewString()
			if _, err := s.applyHA(ctx, check); err == nil {
				t.Fatal("accepted different abort after replay")
			}
		})
	}
}

func TestHAPreCopyPeerExistingLock(t *testing.T) {
	s, q := preCopyFixture(t, 1, "enable")
	unlock, err := s.lockName(q.Name)
	if err != nil {
		t.Fatal(err)
	}
	unlock()
	claims := blockClaims{}
	old := checkPreCopyPeerClaims
	t.Cleanup(func() { checkPreCopyPeerClaims = old })
	checkPreCopyPeerClaims = func(source haSourceRequest, ctx context.Context, mounted map[string]string, pid int) error {
		return source.verifyClaims(ctx, blockPolicy{}, claims, mounted, pid)
	}
	t.Run("orphan", func(t *testing.T) {
		token := uuid.NewString()
		claims[token] = blockClaim{Name: q.Name, ID: q.Disks[1].ID}
		defer delete(claims, token)
		for _, action := range []string{"precopy-check", "precopy-reserve"} {
			q.Action = action
			if _, err := s.applyHA(t.Context(), q); err == nil || !strings.Contains(err.Error(), "unexpected HA source claim") {
				t.Errorf("%s: expected claim conflict, got %v", action, err)
			}
		}
		if _, err := os.Stat(s.preCopyPath(q.Name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("claim conflict left a journal")
		}
	})
	t.Run("vacant", func(t *testing.T) {
		q.Action = "precopy-check"
		requirePreCopy(t, s, q, "checked")
		q.Action = "precopy-reserve"
		requirePreCopy(t, s, q, "reserved")
	})
}

func TestHAPreCopyPeerTombstone(t *testing.T) {
	s, q := preCopyFixture(t, 1, "enable")
	ctx := t.Context()
	requirePreCopy(t, s, q, "checked")
	if _, err := os.Stat(s.receiptDir(q.Name)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("read-only check created state")
	}
	q.Disks[1].Block = haCopyFixture().Disks[1].Block
	if _, err := s.applyHA(ctx, q); err == nil {
		t.Fatal("peer received local claim")
	}
	q.Disks[1].Block = BlockVolume{SizeBytes: q.Set.Sizes[1]}
	q.Action, q.PreCopy.AbortID = "precopy-abort", uuid.NewString()
	requirePreCopy(t, s, q, "aborted")
	s = NewServer(s.log, s.config)
	q.Action, q.PreCopy.AbortID = "precopy-reserve", ""
	if _, err := s.applyHA(ctx, q); err == nil {
		t.Fatal("delayed reserve")
	}
	q.OperationID, q.Set.ResourceID = uuid.NewString(), uuid.NewString()
	q.Set.RequestID = q.OperationID
	requirePreCopy(t, s, q, "reserved")
	if err := s.installHAStartFence(ctx, q.fence()); err == nil {
		t.Fatal("concurrent HA enable")
	}
	q.PreCopy.Binding = receiptKey("changed")
	if _, err := s.applyHA(ctx, q); err == nil {
		t.Fatal("changed binding")
	}
}

func TestHAPreCopyLostReserveReceipt(t *testing.T) {
	s, q := preCopyFixture(t, 1, "enable")
	q.Action = "precopy-reserve"
	_, release, err := s.lockMigrationSource(t.Context(), q.Name)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.applyHA(t.Context(), q)
	release()
	if err == nil {
		t.Fatal("reserved during migration stream")
	}
	old := syncColdStateDir
	t.Cleanup(func() { syncColdStateDir = old })
	failure := errors.New("after rename")
	syncColdStateDir = func(string) error { return failure }
	if _, err := s.applyHA(t.Context(), q); !errors.Is(err, failure) {
		t.Fatal(err)
	}
	syncColdStateDir = old
	s = NewServer(s.log, s.config)
	if s.checkLocalDiskLocked(q.Name) == nil {
		t.Fatal("ambiguous reserve left name open")
	}
	requirePreCopy(t, s, q, "reserved")
	if err := os.WriteFile(s.preCopyPath(q.Name), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	q.Action, q.PreCopy.AbortID = "precopy-abort", uuid.NewString()
	if _, err := s.applyHA(t.Context(), q); err == nil || s.checkLocalDiskLocked(q.Name) == nil {
		t.Fatal("corrupt journal cleared from caller state")
	}
}

func TestHAPreCopyStandbyTakeover(t *testing.T) {
	s, q := preCopyFixture(t, 1, "disable")
	q.Action = "precopy-reserve"
	q.PreCopy.Previous = uuid.NewString()
	if _, err := s.applyHA(t.Context(), q); err == nil {
		t.Fatal("wrong predecessor")
	}
	q.PreCopy.Previous = q.Set.RequestID
	requirePreCopy(t, s, q, "reserved")
	takeover := q
	takeover.Generation++
	takeover.Set.Source = 1
	if err := s.invalidatePreCopy(takeover); err != nil {
		t.Fatal(err)
	}
	if s.checkPreCopyFence(q.Name) != nil || s.matchHAFence(q) != nil {
		t.Fatal("takeover lost HA fence or retained preparation")
	}
	if _, err := s.applyHA(t.Context(), q); err == nil {
		t.Fatal("reopened preparation")
	}
	q.Action, q.PreCopy.AbortID = "precopy-abort", uuid.NewString()
	requirePreCopy(t, s, q, "aborted")
}

func TestHAPreCopyProtocol(t *testing.T) {
	s, q := preCopyFixture(t, 1, "enable")
	c := receiptHTTPClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(HAResult{Step: "checked", Set: q.Set})
	}))
	if _, err := c.ApplyHA(t.Context(), q); err == nil {
		t.Fatal("old runner accepted")
	}
	q.Action = "precopy-commit"
	if _, err := s.applyHA(t.Context(), q); err == nil {
		t.Fatal("round zero commit")
	}
	q.Action = "precopy-check"
	q.Disks, q.Name, q.InstanceID = nil, "", ""
	if err := q.validate(s.config.HA, 2); err == nil {
		t.Fatal("witness accepted preparation")
	}
}
