package provision

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"
	"srv/internal/storage"
	"srv/internal/vmrunner"
)

// One durable operation per VM, serialized by the instance lock. The marker
// deliberately fences normal inventory, boot, migration and snapshots until
// both the live directory and the runner agree. It never travels in an export.
const blockMarker = ".block-operation.json"
const maxBlockMarker = 1 << 20

type blockOperation struct {
	Request      vmrunner.BlockRequest
	Restore      *restoreJournal                 `json:",omitempty"`
	BackupPolicy string                          `json:",omitempty"`
	Releases     map[string]vmrunner.BlockVolume `json:",omitempty"`
	ImageSizes   map[string]int64                `json:",omitempty"`
}

func (op blockOperation) stage(root string) string {
	if op.Request.Action == "restore-vm" {
		return filepath.Join(filepath.Dir(root), ".srv-volumes-"+op.Request.OperationID)
	}
	return filepath.Join(root, ".pending-"+op.Request.OperationID)
}

func readBlockOperation(root, name string) (*blockOperation, error) {
	path := filepath.Join(root, blockMarker)
	if err := storage.ValidatePath(path); err != nil {
		return nil, err
	}
	st, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() || st.Size() > maxBlockMarker {
		return nil, errors.New("invalid block operation marker")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var op blockOperation
	if err := json.Unmarshal(data, &op); err != nil {
		return nil, err
	}
	q := op.Request
	id, err := uuid.Parse(q.OperationID)
	if err != nil || id == uuid.Nil || id.String() != q.OperationID || q.Name != name || q.Action != "restore-vm" && !volumeID.MatchString(q.ID) {
		return nil, errors.New("invalid pending block operation")
	}
	return &op, nil
}

func (op blockOperation) save(root string) error {
	data, err := json.Marshal(op)
	if err != nil {
		return err
	}
	if len(data) > maxBlockMarker {
		return errors.New("block operation too large for recovery")
	}
	return publishVolumeFile(root, filepath.Join(root, blockMarker), ".block-intent-", func(f *os.File) error {
		_, err := f.Write(data)
		return err
	})
}

func (op *blockOperation) transition(root, action string) error {
	op.Request.Action = action
	return op.save(root)
}

func (op blockOperation) clear(root string) error {
	if err := os.RemoveAll(op.stage(root)); err != nil {
		return err
	}
	// The exchanged VM tree is a sibling of volumes. Persist its removal
	// before losing the only durable link to this restore's operation ID.
	if op.Request.Action == "restore-vm" {
		if err := storage.SyncPath(filepath.Dir(root)); err != nil {
			return err
		}
	}
	if err := os.Remove(filepath.Join(root, blockMarker)); err != nil {
		return err
	}
	return storage.SyncPath(root)
}

// Keep the cancellation marker until the runner confirms the original allocation is gone.
func (p *Provisioner) finishCancellation(ctx context.Context, root string, op blockOperation, alloc vmrunner.BlockRequest) error {
	alloc.Action = "cancel"
	if _, err := p.blockRequest(ctx, alloc); err != nil {
		return err
	}
	return op.clear(root)
}

func (p *Provisioner) finishCreate(ctx context.Context, root string, op blockOperation, cancel bool) error {
	q := op.Request
	dir := filepath.Join(root, q.ID)
	if _, err := os.Lstat(dir); err == nil {
		// Crash after rename. Never cancel a published claim.
		if err := storage.SyncPath(root); err != nil {
			return err
		}
		if err := op.clear(root); err != nil {
			return err
		}
		if cancel {
			return errors.New("volume was already published; detach before deleting")
		}
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if cancel || q.Action == "cancel" {
		if err := op.transition(root, "cancel"); err != nil {
			return err
		}
		return p.finishCancellation(ctx, root, op, q)
	}
	// A transport error is ambiguous. Retain the operation UUID for retry.
	b, err := p.blockRequest(ctx, q)
	if err != nil {
		if errors.Is(err, vmrunner.ErrBlockRejected) {
			return errors.Join(err, p.finishCreate(context.WithoutCancel(ctx), root, op, true))
		}
		return err
	}
	stage := op.stage(root)
	if err := os.RemoveAll(stage); err != nil {
		return err
	}
	if err := os.Mkdir(stage, 0770); err != nil {
		return err
	}
	if err := initVolumeStage(stage, true, op.BackupPolicy); err != nil {
		return err
	}
	if err := writeBinding(stage, b); err != nil {
		return err
	}
	if err := unix.Renameat2(unix.AT_FDCWD, stage, unix.AT_FDCWD, dir, unix.RENAME_NOREPLACE); err != nil {
		return err
	}
	if err := storage.SyncPath(root); err != nil {
		return err
	}
	return op.clear(root)
}

func (p *Provisioner) finishGrow(ctx context.Context, root string, op blockOperation) error {
	b, err := p.blockRequest(ctx, op.Request)
	if err != nil {
		return err
	}
	if err := writeBinding(filepath.Join(root, op.Request.ID), b); err != nil {
		return err
	}
	return op.clear(root)
}

// Unpublish first. The marker contains the descriptor even if removing the
// old tree fails halfway through or the runner's response is lost.
func (p *Provisioner) finishDelete(ctx context.Context, root string, op blockOperation) error {
	q := op.Request
	dir := filepath.Join(root, q.ID)
	if _, err := os.Lstat(dir); err == nil {
		if err := unix.Renameat2(unix.AT_FDCWD, dir, unix.AT_FDCWD, op.stage(root), unix.RENAME_NOREPLACE); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := storage.SyncPath(root); err != nil {
		return err
	}
	if err := p.releaseBlock(ctx, q.Name, VolumeInfo{ID: q.ID, Block: q.Block}); err != nil {
		return err
	}
	return op.clear(root)
}

func (p *Provisioner) finishRestore(ctx context.Context, root string, op blockOperation) error {
	// Sync before releasing even on retry after a failed publication sync.
	if err := storage.SyncPath(filepath.Dir(root)); err != nil {
		return err
	}
	if err := storage.SyncPath(root); err != nil {
		return err
	}
	// Validate every replacement before releasing even the first device.
	for id, b := range op.Releases {
		if !volumeID.MatchString(id) || b.Token == "" {
			return errors.New("invalid pending block release")
		}
		if op.Restore != nil && op.Restore.Allocations[id].Block.Token != "" {
			// reconcileRestoreTargets already matched the live descriptor.
			continue
		}
		if err := absentPath(filepath.Join(root, id, "device.json")); err != nil {
			return err
		}
		path := filepath.Join(root, id, "data.img")
		if err := storage.ValidatePath(path); err != nil {
			return err
		}
		st, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if !st.Mode().IsRegular() || st.Size() <= 0 || st.Size() != op.ImageSizes[id] {
			return fmt.Errorf("invalid restored image for %q; retaining block claims", id)
		}
	}
	release := func(id string, b vmrunner.BlockVolume) error {
		q := vmrunner.BlockRequest{Name: op.Request.Name, ID: id, Action: "release", Block: b}
		if op.Restore != nil {
			q.OperationID = op.Restore.Allocations[id].OperationID
		}
		if _, err := p.blockRequest(ctx, q); err != nil {
			return fmt.Errorf("restore committed; block cleanup pending for %s: %w", id, err)
		}
		return nil
	}
	if op.Restore != nil && op.Restore.Root != nil {
		r := op.Restore.Root
		if r.From.Managed() {
			old := vmrunner.BlockVolume{Storage: r.From.Pool, Token: r.From.Token, SizeBytes: r.OldSize, FS: "ext4"}
			if err := release(vmrunner.RootClaimID(op.Restore.InstanceID), old); err != nil {
				return err
			}
		} else if err := removeRootImage(ctx, filepath.Join(filepath.Dir(root), "disk"), r.Image); err != nil {
			return err
		}
	}
	for id, b := range op.Releases {
		if err := release(id, b); err != nil {
			return err
		}
	}
	return op.clear(root)
}

// Called under the instance lock, before autostart or retry. Never create a
// new binding on boot: an unpublished request might never have reached the
// runner and an operator might since have reassigned the alias.
func (p *Provisioner) recoverBlock(ctx context.Context, root string, op blockOperation, retry vmrunner.BlockRequest) (bool, error) {
	q := op.Request
	startup := retry.Action == ""
	retry.OperationID = q.OperationID
	same := retry.Action == q.Action && retry.ID == q.ID
	switch q.Action {
	case "grow":
		if same && retry.SizeBytes == q.SizeBytes {
			return true, p.finishGrow(ctx, root, op)
		}
		// Reconcile the actual size without retrying a failed allocation.
		op.Request.Action = "inspect-grow"
		return false, p.finishGrow(ctx, root, op)
	case "create", "claim", "cancel":
		if retry == q && q.Action != "cancel" {
			return true, p.finishCreate(ctx, root, op, false)
		}
		if startup || retry.Action == "delete" && retry.ID == q.ID {
			_, err := os.Lstat(filepath.Join(root, q.ID))
			return true, p.finishCreate(ctx, root, op, !startup || err != nil)
		}
	case "delete":
		if startup || same {
			return true, p.finishDelete(ctx, root, op)
		}
	case "restore":
		if startup || same {
			if _, err := os.Lstat(filepath.Join(root, q.ID, "device.json")); err == nil {
				// The old tree is still live: publication never happened or rolled back.
				return false, op.clear(root)
			} else if !errors.Is(err, os.ErrNotExist) {
				return true, err
			}
			return true, p.finishRestore(ctx, root, op)
		}
	case "restore-vm":
		if !startup && !same {
			break
		}
		return p.reconcileVMRestore(ctx, root, op)
	}
	return true, fmt.Errorf("pending block operation %s %s; retry it first", q.Action, q.ID)
}
