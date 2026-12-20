package provision

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
	"srv/internal/model"
	"srv/internal/storage"
	"srv/internal/vmrunner"
)

// Both volume trees carry the same intent. Their inode numbers distinguish
// either side of the atomic exchange, even during a second crash in rollback.
// Only SQLite decides which generation to keep.
type restoreJournal struct {
	InstanceID       string
	OldTree, NewTree uint64
	CreatedRoot      bool
	Files            []restoreEntry
	Root             *restoreRoot                     `json:",omitempty"`
	Allocations      map[string]vmrunner.BlockRequest `json:",omitempty"`
}

type restoreEntry struct {
	Dest     string
	Old, New uint64
}

func (f restoreEntry) stage(id string) string {
	return filepath.Join(filepath.Dir(f.Dest), ".srv-restore-old-"+id+"-"+filepath.Base(f.Dest))
}

func restoreInode(path string, directory bool) (uint64, error) {
	if err := storage.ValidatePath(path); err != nil {
		return 0, err
	}
	st, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if directory && !st.IsDir() || !directory && !st.Mode().IsRegular() {
		return 0, fmt.Errorf("unexpected restore object %s", path)
	}
	return st.Sys().(*syscall.Stat_t).Ino, nil
}

func (op *blockOperation) beginRestore(root string, inst model.Instance, destinations []string) error {
	if op.Restore == nil {
		op.Restore = &restoreJournal{}
	}
	journal := op.Restore
	journal.InstanceID = inst.ID
	var err error
	journal.OldTree, err = restoreInode(root, true)
	if err != nil {
		return err
	}
	if journal.OldTree == 0 {
		if err := os.Mkdir(root, 0770); err != nil {
			return err
		}
		journal.CreatedRoot = true
		journal.OldTree, err = restoreInode(root, true)
		if err != nil {
			return err
		}
	}
	for _, dest := range destinations {
		entry := restoreEntry{Dest: dest}
		entry.Old, err = restoreInode(dest, false)
		if err != nil {
			return err
		}
		if err := absentPath(entry.stage(op.Request.OperationID)); err != nil {
			return err
		}
		journal.Files = append(journal.Files, entry)
	}
	if err := storage.SyncPath(filepath.Dir(root)); err != nil {
		return err
	}
	return op.save(root)
}

// Before the second intent is durable no exchange is permitted. A crash
// during cloning therefore only requires removing UUID-scoped scratch files.
func (op blockOperation) prepareRestore(root, stage string) error {
	journal := op.Restore
	for i, entry := range journal.Files {
		tmp := entry.stage(op.Request.OperationID)
		ino, err := restoreInode(tmp, false)
		if err != nil || ino == 0 {
			return fmt.Errorf("missing restore stage %q: %w", tmp, errors.Join(err, os.ErrNotExist))
		}
		journal.Files[i].New = ino
		if err := storage.SyncPath(tmp); err != nil {
			return err
		}
		if err := storage.SyncPath(filepath.Dir(tmp)); err != nil {
			return err
		}
	}
	if stage != "" {
		var err error
		journal.NewTree, err = restoreInode(stage, true)
		if err != nil {
			return err
		}
		if err := op.save(stage); err != nil {
			return err
		}
	}
	if err := storage.SyncPath(filepath.Dir(root)); err != nil {
		return err
	}
	return op.save(root)
}

// Only the isolated crash-test subprocess replaces this observer.
var restoreCheckpoint = func(string) {}

func (p *Provisioner) commitVMRestore(ctx context.Context, root string, prev, inst model.Instance, op blockOperation) error {
	restoreCheckpoint("prepared")
	err := op.publishRestore(root)
	if err == nil {
		restoreCheckpoint("exchange")
		if op.Restore.Root != nil {
			err = p.store.CommitRootRestore(ctx, prev, inst, op.Request.OperationID)
		} else {
			err = p.store.CommitRestore(ctx, inst, op.Request.OperationID)
		}
		if err == nil {
			restoreCheckpoint("committed")
		}
	}
	// A failed or cancelled UPDATE may have reached SQLite. Use the same
	// durable decision as startup rather than guessing from the returned error.
	committed, recoveryErr := p.reconcileVMRestore(context.WithoutCancel(ctx), root, op)
	if !committed && recoveryErr != nil && err != nil {
		return errors.Join(err, fmt.Errorf("file rollback failed: %w", recoveryErr))
	}
	return errors.Join(err, recoveryErr)
}

func (op blockOperation) publishRestore(root string) error {
	for _, f := range op.Restore.Files {
		dir := filepath.Dir(f.Dest)
		if err := f.publish(op.Request.OperationID); err != nil {
			return err
		}
		if err := storage.SyncPath(dir); err != nil {
			return err
		}
		restoreCheckpoint("partial")
	}
	restoreCheckpoint("root")
	if op.Restore.NewTree == 0 {
		return nil
	}
	return (&volumeRestore{root: root, stage: op.stage(root)}).exchange()
}

func (f restoreEntry) publish(id string) error {
	flags := unix.RENAME_EXCHANGE
	if f.Old == 0 {
		flags = unix.RENAME_NOREPLACE
	}
	return unix.Renameat2(unix.AT_FDCWD, f.stage(id), unix.AT_FDCWD, f.Dest, uint(flags))
}

// RestoreNeedsAdmin checks both live claims and those hidden by an exchange.
// Leave the marker intact: restoreImages must distinguish cleanup from replay.
func (p *Provisioner) RestoreNeedsAdmin(name, backupID string) (bool, error) {
	root, err := p.volumesDir(name)
	if err != nil {
		return false, err
	}
	op, err := readBlockOperation(root, name)
	if err != nil {
		return false, err
	}
	if op != nil {
		if op.Request.Action != "restore-vm" || op.Request.ID != backupID {
			return false, errors.New("another volume operation is pending")
		}
		if len(op.Releases) != 0 || op.Restore != nil && (op.Restore.Root != nil || len(op.Restore.Allocations) != 0) {
			return true, nil
		}
	}
	inst, err := p.store.GetInstance(context.Background(), name)
	if err != nil || inst.RootFSBinding.Managed() {
		return inst.RootFSBinding.Managed(), err
	}
	volumes, err := readInventory(root, true, op != nil)
	for _, v := range volumes {
		if v.Block.Token != "" {
			return true, nil
		}
	}
	return false, err
}

func (p *Provisioner) reconcileVMRestore(ctx context.Context, root string, op blockOperation) (bool, error) {
	q, j := op.Request, op.Restore
	committed, err := p.store.RestoreCommitted(ctx, q.Name, q.OperationID)
	if err != nil {
		return false, err
	}
	if j == nil {
		if !committed {
			return false, errors.New("cannot confirm database commit of VM restore; retaining block claims")
		}
		return true, p.finishRestore(ctx, root, op)
	}
	inst, err := p.store.GetInstance(ctx, q.Name)
	if err != nil {
		return committed, err
	}
	if inst.ID != j.InstanceID || j.OldTree == 0 || len(j.Files) == 0 && j.Root == nil {
		return committed, errors.New("invalid VM restore journal")
	}
	if err := j.checkRoot(inst, committed); err != nil {
		return committed, err
	}
	live, err := restoreInode(root, true)
	if err != nil {
		return committed, err
	}
	stage := op.stage(root)
	other, err := restoreInode(stage, true)
	if err != nil {
		return committed, err
	}
	if j.NewTree != 0 && live == j.NewTree {
		if !committed && other != j.OldTree || committed && other != 0 && other != j.OldTree {
			return committed, errors.New("cannot confirm original volume tree")
		}
		if !committed {
			v := volumeRestore{root: root, stage: stage, published: true}
			if err := v.exchange(); err != nil {
				return false, err
			}
		}
	} else if live != j.OldTree || other != 0 && other != j.NewTree && (j.NewTree != 0 || len(j.Files) > 0 && j.Files[0].New != 0) || committed && j.NewTree != 0 {
		return committed, errors.New("cannot confirm restored volume tree")
	}
	var fileErr error
	for _, f := range j.Files {
		if (j.Root != nil || f.Dest != inst.RootFSPath) && f.Dest != inst.LogPath && f.Dest != inst.SerialLogPath {
			return committed, errors.New("unexpected restore destination")
		}
		fileErr = errors.Join(fileErr, f.finish(q.OperationID, committed))
	}
	if fileErr != nil {
		return committed, fileErr
	}
	if err := p.reconcileRestoreTargets(ctx, root, inst, op, committed); err != nil {
		return committed, err
	}
	if committed {
		return true, p.finishRestore(ctx, root, op)
	}
	if err := op.clear(root); err != nil {
		return false, err
	}
	if j.CreatedRoot {
		return false, os.Remove(root)
	}
	return false, nil
}

func (f restoreEntry) finish(id string, committed bool) error {
	dir := filepath.Dir(f.Dest)
	current, err := restoreInode(f.Dest, false)
	if err != nil {
		return err
	}
	tmp := f.stage(id)
	other, err := restoreInode(tmp, false)
	if err != nil {
		return err
	}
	switch {
	case !committed && current == f.Old && (f.New == 0 || other == f.New || other == 0),
		committed && f.New != 0 && current == f.New && (other == f.Old || other == 0):
		if other != 0 {
			err = os.Remove(tmp)
		}
	case !committed && f.New != 0 && current == f.New && other == f.Old:
		if f.Old == 0 {
			err = os.Remove(f.Dest)
		} else {
			err = os.Rename(tmp, f.Dest)
		}
	default:
		return fmt.Errorf("unexpected restore file identity: %s", f.Dest)
	}
	if err != nil {
		return err
	}
	return storage.SyncPath(dir)
}
