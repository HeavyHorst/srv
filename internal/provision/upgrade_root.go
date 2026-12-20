package provision

import (
	"context"
	"errors"
	"path/filepath"

	"github.com/google/uuid"

	"srv/internal/model"
)

// A pending restore may still own either root. Do not capture or replace it.
func (p *Provisioner) checkManagedRootOperation(inst model.Instance) error {
	root, err := p.volumesDir(inst.Name)
	if err != nil {
		return err
	}
	if op, err := readBlockOperation(root, inst.Name); err != nil {
		return err
	} else if op != nil {
		return errors.New("finish pending volume operation first")
	}
	return absentPath(filepath.Join(filepath.Dir(root), "disk-migration.json"))
}

func (p *Provisioner) copyUpgradeRoot(ctx context.Context, inst model.Instance, dest string) error {
	if !inst.RootFSBinding.Managed() {
		return cloneUpgradeFile(ctx, inst.RootFSPath, dest, true)
	}
	ctx, release, err := p.acquirePayload(ctx, nil)
	if err != nil {
		return err
	}
	defer release()
	return p.materializeRoot(ctx, inst, dest)
}

// The upgrade journal fences starts until both the root and boot pair are
// committed. SQLite's binding is the decision point, including on a lost reply.
func (p *Provisioner) switchUpgradeDisk(ctx context.Context, i *model.Instance, path string, j *upgradeJournal, prepared string, rollback bool) error {
	if !i.RootFSBinding.Managed() {
		if err := j.transition(path, upgradeFilePending, nil); err != nil {
			return err
		}
		return replaceUpgradeDisk(ctx, prepared, i.RootFSPath)
	}
	ctx, release, err := p.acquirePayload(ctx, nil)
	if err != nil {
		return err
	}
	defer release()
	f, _, err := openLVImage(prepared, i.RootFSSizeBytes, true)
	if err != nil {
		return err
	}
	defer f.Close()
	write, err := p.imageWriter(ctx, f)
	if err != nil {
		return err
	}
	m := &rootMove{Instance: i.ID, Operation: uuid.NewString(), Target: i.RootFSBinding.Pool, Size: i.RootFSSizeBytes, From: i.RootFSBinding}
	phase := upgradeRootPending
	if rollback {
		phase = rollbackRootPending
	}
	if err := j.transition(path, phase, m); err != nil {
		return err
	}
	alloc := m.allocation(*i, "create")
	old := rootVolume(*i, m.From).Block
	alloc.Replaces = &old
	b, err := p.blockRequest(ctx, alloc)
	if err != nil {
		return err
	}
	if !matchesFreshLV(alloc, b, old.Token, true) {
		return errors.New("invalid upgrade root allocation")
	}
	m.To = model.RootFSBinding{Pool: m.Target, Token: b.Token}
	if err := writeUpgrade(path, *j); err != nil {
		return err
	}
	q := rootVolume(*i, m.To).blockRequest(i.Name, "target")
	q.OperationID, q.Storage, q.SizeBytes = m.Operation, m.Target, m.Size
	if err := write(q); err != nil {
		return err
	}
	if err := p.store.UpdateRootFS(ctx, i, m.To, "", m.Size); err != nil {
		return err
	}
	_, err = p.recoverUpgradeRoot(ctx, *i, *j)
	return err
}

// Before the switch cancel only the exact allocation; afterwards release only
// the predecessor. Return whether the selected disk already has old modules,
// so rollback can finish without another allocation or disk write.
func (p *Provisioner) recoverUpgradeRoot(ctx context.Context, i model.Instance, j upgradeJournal) (bool, error) {
	phase := j.phase()
	if !phase.rootPending() {
		return false, errors.New("invalid upgrade root phase")
	}
	m := j.Root
	op, err := uuid.Parse(m.Operation)
	if err != nil || op == uuid.Nil || op.String() != m.Operation || m.Instance != i.ID || m.Size != i.RootFSSizeBytes ||
		!i.RootFSBinding.Managed() || m.Target != i.RootFSBinding.Pool || !m.From.Valid() || m.From.Pool != m.Target ||
		!m.To.Valid() || m.To == m.From || m.To.Managed() && m.To.Pool != m.Target {
		return false, errors.New("invalid upgrade root journal")
	}
	switched := i.RootFSBinding == m.To
	if !switched && i.RootFSBinding != m.From {
		return false, errors.New("upgrade root binding changed")
	}
	q := rootVolume(i, m.From).blockRequest(i.Name, "release")
	q.OperationID = m.Operation
	if !switched {
		q = m.allocation(i, "cancel")
		old := rootVolume(i, m.From).Block
		q.Replaces = &old
	}
	_, err = p.blockRequest(ctx, q)
	// Old modules are on the source of an upgrade or the target of a rollback.
	return switched == (phase == rollbackRootPending), err
}
