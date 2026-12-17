package provision

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"hegel.dev/go/hegel"
	"srv/internal/host"
	"srv/internal/store"
	"srv/internal/vmrunner"
	"srv/test/lifecycle"
)

// A backup contains generation A. A guest can change the live generation
// between attempts. Only a commit or an explicit new restore selects A.
type restoreMachine struct {
	p                        *Provisioner
	backup, root, disk, live string
	pending, committed       bool
}

func restoreCheck(tc hegel.TestCase, err error) {
	if err != nil {
		tc.Errorf("restore: %v", err)
	}
}

func (m *restoreMachine) RuleWrite(tc hegel.TestCase) {
	tc.Assume(!m.pending)
	m.live = hegel.Draw(tc, hegel.SampledFrom([]string{"B", "C", "D"}))
	writeGeneration(tc, m.disk, m.root, m.live)
}

func writeGeneration(tc hegel.TestCase, disk, root, value string) {
	restoreCheck(tc, os.WriteFile(disk, []byte(strings.Repeat(value, 512)), 0660))
	restoreCheck(tc, os.WriteFile(filepath.Join(root, "db/data.img"), []byte(strings.Repeat(strings.ToLower(value), 512)), 0660))
}

func (m *restoreMachine) RuleInterrupt(tc hegel.TestCase) {
	tc.Assume(!m.pending)
	ctx := context.Background()
	inst, err := m.p.store.GetInstance(ctx, "demo")
	restoreCheck(tc, err)
	op := blockOperation{Request: vmrunner.BlockRequest{Action: "restore-vm", Name: "demo", ID: m.backup, OperationID: uuid.NewString()}}
	restoreCheck(tc, op.beginRestore(m.root, inst, []string{m.disk}))
	m.pending, m.committed = true, false
	cut := hegel.Draw(tc, hegel.SampledFrom([]string{"intent", "copy", "prepared", "root", "exchange", "commit", "cleanup"}))
	tc.Event("restore-cut/" + cut)
	if cut == "intent" {
		return
	}
	stage := op.stage(m.root)
	restoreCheck(tc, os.MkdirAll(filepath.Join(stage, "db"), 0770))
	writeGeneration(tc, op.Restore.Files[0].stage(op.Request.OperationID), stage, "A")
	if cut == "copy" {
		return
	}
	restoreCheck(tc, op.prepareRestore(m.root, stage))
	if cut == "prepared" {
		return
	}
	if cut == "root" {
		restoreCheck(tc, op.Restore.Files[0].publish(op.Request.OperationID))
		return
	}
	restoreCheck(tc, op.publishRestore(m.root))
	if cut == "exchange" {
		return
	}
	restoreCheck(tc, m.p.store.CommitRestore(ctx, inst, op.Request.OperationID))
	m.live, m.committed = "A", true
	if cut == "cleanup" {
		restoreCheck(tc, op.Restore.Files[0].finish(op.Request.OperationID, true))
		restoreCheck(tc, os.RemoveAll(stage))
	}
}

func (m *restoreMachine) RuleInterruptRecovery(tc hegel.TestCase) {
	tc.Assume(m.pending)
	op, err := readBlockOperation(m.root, "demo")
	restoreCheck(tc, err)
	// Simulate another stop after rollback of the volume tree or after
	// cleanup of the disk, before removing the live marker.
	if !m.committed && op.Restore.NewTree != 0 {
		live, err := restoreInode(m.root, true)
		restoreCheck(tc, err)
		if live == op.Restore.NewTree {
			v := volumeRestore{root: m.root, stage: op.stage(m.root), published: true}
			restoreCheck(tc, v.exchange())
			tc.Event("restore-interrupted-rollback")
			return
		}
	}
	restoreCheck(tc, op.Restore.Files[0].finish(op.Request.OperationID, m.committed))
}

func (m *restoreMachine) RuleDeletePending(tc hegel.TestCase) {
	tc.Assume(m.pending)
	if _, err := m.p.DeleteBackup(context.Background(), "demo", m.backup); err == nil || !strings.Contains(err.Error(), "pending VM restore") {
		tc.Errorf("expected pending restore fence, got %v", err)
	}
	_, _, err := m.p.readBackupManifest("demo", m.backup)
	restoreCheck(tc, err)
}

func (m *restoreMachine) RuleRestart(tc hegel.TestCase) {
	if m.pending {
		tc.Event("restore-recover")
	}
	restoreCheck(tc, m.p.RestoreInstance(context.Background(), "demo"))
	m.pending = false
}

func (m *restoreMachine) RuleRetry(tc hegel.TestCase) {
	tc.Assume(m.pending)
	// Simulate a newer write to an already committed image before the
	// cleanup response arrives. A retry must not replay the backup.
	if m.committed {
		m.live = "E"
		writeGeneration(tc, m.disk, m.root, m.live)
	} else {
		m.live = "A"
	}
	_, _, err := m.p.RestoreBackup(context.Background(), "demo", m.backup)
	restoreCheck(tc, err)
	m.pending = false
	tc.Event("restore-retry")
}

func (m *restoreMachine) InvariantGeneration(tc hegel.TestCase) {
	if m.pending {
		if _, err := m.p.Start(context.Background(), "demo"); !errors.Is(err, ErrStartRejected) || !strings.Contains(err.Error(), "pending block operation") {
			tc.Errorf("unfenced restore: %v", err)
		}
		return
	}
	volumes, err := m.p.ListVolumes("demo")
	restoreCheck(tc, err)
	if len(volumes) != 1 || volumes[0].ID != "db" {
		tc.Errorf("inventory: %v", volumes)
	}
	for _, file := range []struct{ path, want string }{{m.disk, m.live}, {filepath.Join(m.root, "db/data.img"), strings.ToLower(m.live)}} {
		got, err := os.ReadFile(file.path)
		if err != nil || string(got) != strings.Repeat(file.want, 512) {
			tc.Errorf("%s: expected %s, got %.8q: %v", file.path, file.want, got, err)
		}
	}
	for _, dir := range []string{filepath.Dir(m.disk), filepath.Dir(m.root)} {
		if paths, err := filepath.Glob(filepath.Join(dir, ".srv-*")); err != nil || len(paths) > 0 {
			tc.Errorf("restore residue: %v, %v", paths, err)
		}
	}
}

func TestRestoreStateMachine(t *testing.T) {
	p, dir := volumeBackupFixture(t)
	inst, err := p.store.GetInstance(t.Context(), "demo")
	if err != nil {
		t.Fatal(err)
	}
	steps, opts := lifecycle.Profile(t, 12, 10, 30)
	hegel.Test(t, func(ht *hegel.T) {
		st, err := store.Open(filepath.Join(ht.TempDir(), "state.db"))
		restoreCheck(ht, err)
		defer st.Close()
		restoreCheck(ht, st.CreateInstance(t.Context(), inst))
		restoreCheck(ht, os.RemoveAll(dir))
		root := filepath.Join(dir, "volumes")
		restoreCheck(ht, os.MkdirAll(filepath.Join(root, "db"), 0770))
		restoreCheck(ht, os.MkdirAll(filepath.Dir(inst.RootFSPath), 0770))
		caseVM := &Provisioner{cfg: p.cfg, store: st, vmRunner: p.vmRunner, readFilesystemUsage: func(string) (host.FilesystemUsage, error) {
			return host.FilesystemUsage{Available: 1 << 40}, nil
		}}
		writeGeneration(ht, inst.RootFSPath, root, "A")
		defer os.RemoveAll(filepath.Join(p.cfg.BackupsDir(), "demo"))
		backup, err := caseVM.CreateBackup(t.Context(), "demo")
		restoreCheck(ht, err)
		m := &restoreMachine{p: caseVM, backup: backup.ID, root: root, disk: inst.RootFSPath}
		m.RuleWrite(ht)
		m.RuleInterrupt(ht)
		hegel.RunStateful(ht, m, hegel.WithStatefulStepCount(steps), hegel.WithAlwaysCheckInvariants("InvariantGeneration"))
		m.RuleRestart(ht)
		m.InvariantGeneration(ht)
	}, opts...)
}
