package provision

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"
	"srv/internal/model"
	"srv/internal/storage"
	"srv/internal/vmrunner"
)

type restoreRoot struct {
	From, To      model.RootFSBinding
	OldSize, Size int64
	Pool          string
	Image         storage.SubvolumeIdentity
}

func (p *Provisioner) planRestoreRoot(ctx context.Context, inst *model.Instance, op *blockOperation, size int64, pool string) error {
	if inst.RootFSMove != "" {
		return rootPending(*inst)
	}
	if pool == "" {
		pool = inst.RootFSBinding.Pool
	} else if pool == "btrfs" {
		pool = ""
	}
	op.Restore = &restoreJournal{Allocations: make(map[string]vmrunner.BlockRequest)}
	if !inst.RootFSBinding.Managed() {
		if err := p.ensureDiskLayout(ctx, inst); err != nil || pool == "" {
			return err
		}
	}
	if err := p.offlineStorageFence(ctx, *inst, true); err != nil {
		return err
	}
	disk := filepath.Join(p.cfg.InstancesDir(), inst.Name, "disk")
	if inst.RootFSPath != filepath.Join(disk, "rootfs.img") || size <= 0 || size%512 != 0 || !inst.RootFSBinding.Valid() {
		return errors.New("invalid restore rootfs path, size or binding")
	}
	r := &restoreRoot{From: inst.RootFSBinding, OldSize: inst.RootFSSizeBytes, Size: size, Pool: pool}
	op.Restore.Root = r
	if r.From.Managed() {
		if err := absentPath(disk); err != nil {
			return err
		}
	} else {
		if busy, err := p.baseRootFSInUse(inst.RootFSPath); err != nil || busy {
			return errors.New("cannot prove root image is free of loop devices")
		}
		id, err := storage.ValidateDiskSubvolume(ctx, disk)
		if err != nil {
			return err
		}
		r.Image = id
	}
	return p.checkRootPool(ctx, inst.Name, pool, size)
}

func (p *Provisioner) stageRestoreTargets(ctx context.Context, root string, inst *model.Instance, op blockOperation, src string, volumes []VolumeInfo, targets map[string]string) error {
	if r := op.Restore.Root; r != nil {
		if err := storage.ValidatePath(src); err != nil {
			return err
		}
		if r.Pool == "" {
			if err := op.restoreRootImage(ctx, root, filepath.Dir(inst.RootFSPath), src); err != nil {
				return err
			}
		} else {
			old := rootVolume(*inst, r.From)
			old.Block.SizeBytes = r.OldSize
			b, err := p.restoreLV(ctx, root, op, old.ID, r.Pool, src, r.Size, old.Block, true)
			if err != nil {
				return fmt.Errorf("restore rootfs to %s: %w", r.Pool, err)
			}
			r.To = model.RootFSBinding{Pool: r.Pool, Token: b.Token}
		}
		inst.RootFSBinding = r.To
	}
	for _, v := range volumes {
		old := op.Releases[v.ID]
		pool := old.Storage
		if target, ok := targets[v.ID]; ok {
			pool, _ = splitVolumeTarget(target)
		}
		if pool == "" {
			continue
		}
		dir := filepath.Join(op.stage(root), v.ID)
		path := filepath.Join(dir, "data.img")
		b, err := p.restoreLV(ctx, root, op, v.ID, pool, path, v.SizeBytes, old, false)
		if err != nil {
			return fmt.Errorf("restore volume %s to %s: %w", v.ID, pool, err)
		}
		if err := writeBinding(dir, b); err != nil {
			return err
		}
		if err := os.Remove(path); err != nil {
			return err
		}
		if err := storage.SyncPath(dir); err != nil {
			return err
		}
	}
	return nil
}

// Allocate under a fresh operation per disk. Never use an existing claim as
// a write target, even if the backup has exactly the live size and pool.
func (p *Provisioner) restoreLV(ctx context.Context, root string, op blockOperation, id, pool, src string, size int64, old vmrunner.BlockVolume, driveZero bool) (vmrunner.BlockVolume, error) {
	var empty vmrunner.BlockVolume
	if !validName.MatchString(pool) || pool == "btrfs" {
		return empty, errors.New("invalid storage pool; specify a restore target")
	}
	ctx, release, err := p.acquirePayload(ctx, nil)
	if err != nil {
		return empty, err
	}
	defer release()
	f, fs, err := openLVImage(src, size, driveZero)
	if err != nil {
		return empty, err
	}
	defer f.Close()
	write, err := p.imageWriter(ctx, f)
	if err != nil {
		return empty, err
	}
	q := vmrunner.BlockRequest{Name: op.Request.Name, ID: id, Action: "create", OperationID: uuid.NewString(), Storage: pool, SizeBytes: size, Image: true, FS: fs}
	if old.Token != "" {
		q.Replaces = &old
	}
	op.Restore.Allocations[id] = q
	if err := op.save(root); err != nil {
		return empty, err
	}
	b, err := p.blockRequest(ctx, q)
	if err != nil {
		return empty, err
	}
	if !matchesFreshLV(q, b, old.Token, driveZero) {
		return empty, errors.New("restore allocation does not match requested fresh LV")
	}
	q.Block = b
	op.Restore.Allocations[id] = q
	if err := op.save(root); err != nil {
		return empty, err
	}
	q.Action, q.Replaces = "target", nil
	if err := write(q); err != nil {
		return empty, err
	}
	return b, nil
}

// A managed root has no disk subvolume. Record the new identity before
// populating it; SQLite still selects the LV on either side of the rename.
func (op blockOperation) restoreRootImage(ctx context.Context, root, disk, src string) error {
	r := op.Restore.Root
	stage := disk + "-" + op.Request.OperationID
	if err := storage.CreateSubvolume(ctx, stage); err != nil {
		return err
	}
	id, err := storage.InspectSubvolume(ctx, stage)
	if err != nil {
		return err
	}
	r.Image = id
	if err := op.save(root); err != nil {
		return err
	}
	if err := cloneVolumeImage(ctx, src, filepath.Join(stage, "rootfs.img"), r.Size); err != nil {
		return err
	}
	if err := storage.SyncPath(stage); err != nil {
		return err
	}
	if err := unix.Renameat2(unix.AT_FDCWD, stage, unix.AT_FDCWD, disk, unix.RENAME_NOREPLACE); err != nil {
		return err
	}
	return storage.SyncPath(filepath.Dir(disk))
}

func (j *restoreJournal) checkRoot(inst model.Instance, committed bool) error {
	r := j.Root
	if r == nil {
		return nil
	}
	want, size := r.From, r.OldSize
	if committed {
		want, size = r.To, r.Size
		if want.Pool != r.Pool || want.Token == r.From.Token || want.Managed() && j.Allocations[vmrunner.RootClaimID(inst.ID)].Block != rootVolume(inst, want).Block {
			return errors.New("missing or conflicting restored root")
		}
	}
	if !r.From.Valid() || !r.To.Valid() || inst.RootFSMove != "" || inst.RootFSBinding != want || inst.RootFSSizeBytes != size {
		return errors.New("cannot confirm authoritative restore root")
	}
	return nil
}

// The live tree has already been exchanged back on rollback. Verify it
// against the allocation intents before asking the runner to cancel anything.
func (p *Provisioner) reconcileRestoreTargets(ctx context.Context, root string, inst model.Instance, op blockOperation, committed bool) error {
	j := op.Restore
	if len(j.Allocations) == 0 && j.Root == nil {
		return nil
	}
	if r := j.Root; r != nil && !inst.RootFSBinding.Managed() {
		id, err := storage.ValidateDiskSubvolume(ctx, filepath.Dir(inst.RootFSPath))
		if err != nil || id != r.Image {
			return errors.New("cannot confirm authoritative disk subvolume")
		}
		if committed {
			if err := checkImageSize(inst.RootFSPath, r.Size); err != nil {
				return err
			}
		}
	}
	volumes, err := readInventory(root, true, true)
	if err != nil {
		return err
	}
	live := make(map[string]vmrunner.BlockVolume)
	for _, v := range volumes {
		live[v.ID] = v.Block
	}
	rootID := vmrunner.RootClaimID(inst.ID)
	if inst.RootFSBinding.Managed() {
		live[rootID] = rootVolume(inst, inst.RootFSBinding).Block
	}
	for id, q := range j.Allocations {
		if q.ID != id || q.Name != inst.Name || !q.Image || q.Device != "" || q.Action != "create" || q.OperationID == "" ||
			!(volumeID.MatchString(id) || id == rootID && j.Root != nil) {
			return errors.New("invalid restore allocation")
		}
		old := vmrunner.BlockVolume{}
		if q.Replaces != nil {
			old = *q.Replaces
		}
		if committed {
			if q.Block.Token == "" || q.Block.Token == old.Token || live[id] != q.Block ||
				q.Block.SizeBytes != q.SizeBytes || q.Block.Storage != q.Storage || id != rootID && op.Releases[id] != old {
				return fmt.Errorf("cannot confirm restored LV for %s", id)
			}
		} else if live[id] != old || old.Token != "" && old.Token == q.Block.Token {
			return fmt.Errorf("cannot confirm original claim for %s", id)
		}
	}
	if committed {
		// Verify all successors before retiring any predecessor. An image
		// has no claim whose release would check the replacement LV.
		for id, alloc := range j.Allocations {
			q := vmrunner.BlockRequest{Name: inst.Name, ID: id, Action: "verify-root", OperationID: alloc.OperationID, Block: alloc.Block}
			if got, err := p.blockRequest(ctx, q); err != nil || got != q.Block {
				return errors.Join(err, fmt.Errorf("cannot confirm restored LV for %s", id))
			}
		}
		return nil
	}
	if err := storage.SyncPath(filepath.Dir(root)); err != nil {
		return err
	}
	for _, q := range j.Allocations {
		q.Action, q.Block = "cancel", vmrunner.BlockVolume{}
		if _, err := p.blockRequest(ctx, q); err != nil {
			return fmt.Errorf("cancel restore allocation %s: %w", q.ID, err)
		}
	}
	if r := j.Root; r != nil && r.From.Managed() && r.Pool == "" {
		disk := filepath.Dir(inst.RootFSPath)
		stage := disk + "-" + op.Request.OperationID
		if r.Image.UUID == "" {
			// Crash between subvolume creation and recording its identity.
			entries, err := os.ReadDir(stage)
			if errors.Is(err, os.ErrNotExist) {
				return absentPath(disk)
			}
			if err != nil || len(entries) != 0 {
				return errors.New("unexpected unrecorded rootfs stage")
			}
			r.Image, err = storage.InspectSubvolume(ctx, stage)
			if err != nil {
				return err
			}
			return removeRootImage(ctx, stage, r.Image)
		}
		return errors.Join(removeRootImage(ctx, stage, r.Image), removeRootImage(ctx, disk, r.Image))
	}
	return nil
}
