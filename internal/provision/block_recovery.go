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

type blockKind string
type blockPhase uint8

const (
	blockCreate    blockKind = "create"
	blockClaim     blockKind = "claim"
	blockGrow      blockKind = "grow"
	blockDelete    blockKind = "delete"
	blockRestore   blockKind = "restore"
	blockRestoreVM blockKind = "restore-vm"
	blockTarget    blockKind = "target"
)

const (
	blockPending blockPhase = iota
	blockVerified
	blockCancelling
	blockInspecting // runner only; never persisted
)

type blockOperation struct {
	Request      vmrunner.BlockRequest
	Restore      *restoreJournal                 `json:",omitempty"`
	BackupPolicy string                          `json:",omitempty"`
	Releases     map[string]vmrunner.BlockVolume `json:",omitempty"`
	ImageSizes   map[string]int64                `json:",omitempty"`
}

// Action is the only durable encoding. Legacy cancel markers retain the
// allocation parameters, including the device alias for a claim.
func (op blockOperation) state() (blockKind, blockPhase) {
	switch k := blockKind(op.Request.Action); k {
	case blockCreate, blockClaim, blockGrow, blockDelete, blockRestore, blockRestoreVM, blockTarget:
		return k, blockPending
	case "target-verified":
		return blockTarget, blockVerified
	case "target-cancel":
		return blockTarget, blockCancelling
	case "inspect-grow":
		return blockGrow, blockInspecting
	case "cancel":
		if op.Request.Device != "" {
			return blockClaim, blockCancelling
		}
		return blockCreate, blockCancelling
	}
	return "", blockPending
}

func (op blockOperation) markerKind() blockKind {
	k, phase := op.state()
	if phase == blockInspecting {
		return ""
	}
	return k
}

// Derive the next marker or transient runner request without changing the intent.
func (op blockOperation) next(to blockPhase) (blockOperation, error) {
	k, from := op.state()
	switch {
	case k == blockTarget && from == blockPending && to == blockVerified:
		op.Request.Action = "target-verified"
	case k == blockTarget && to == blockCancelling:
		op.Request.Action = "target-cancel"
	case (k == blockCreate || k == blockClaim) && to == blockCancelling:
		op.Request.Action = "cancel"
	case k == blockGrow && from == blockPending && to == blockInspecting:
		op.Request.Action = "inspect-grow"
	default:
		return blockOperation{}, fmt.Errorf("invalid block transition from %q to phase %d", op.Request.Action, to)
	}
	return op, nil
}

func (op blockOperation) stage(root string) string {
	if op.markerKind() == blockRestoreVM {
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
	k := op.markerKind()
	if err != nil || id == uuid.Nil || id.String() != q.OperationID || q.Name != name || k == "" || k != blockRestoreVM && !volumeID.MatchString(q.ID) {
		return nil, errors.New("invalid pending block operation")
	}
	return &op, nil
}

func (op blockOperation) save(root string) error {
	if op.markerKind() == "" {
		return fmt.Errorf("invalid block marker action %q", op.Request.Action)
	}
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

func (op blockOperation) transition(root string, phase blockPhase) error {
	next, err := op.next(phase)
	if err != nil {
		return err
	}
	return next.save(root)
}

func (op blockOperation) clear(root string) error {
	if err := os.RemoveAll(op.stage(root)); err != nil {
		return err
	}
	// The exchanged VM tree is a sibling of volumes. Persist its removal
	// before losing the only durable link to this restore's operation ID.
	if op.markerKind() == blockRestoreVM {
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
	if _, phase := op.state(); cancel || phase == blockCancelling {
		if err := op.transition(root, blockCancelling); err != nil {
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
	k, phase := op.state()
	switch k {
	case blockGrow:
		if same && retry.SizeBytes == q.SizeBytes {
			return true, p.finishGrow(ctx, root, op)
		}
		// Reconcile the actual size without retrying a failed allocation.
		inspect, err := op.next(blockInspecting)
		if err != nil {
			return true, err
		}
		return false, p.finishGrow(ctx, root, inspect)
	case blockCreate, blockClaim:
		if retry == q && phase == blockPending {
			return true, p.finishCreate(ctx, root, op, false)
		}
		if startup || retry.Action == "delete" && retry.ID == q.ID {
			_, err := os.Lstat(filepath.Join(root, q.ID))
			return true, p.finishCreate(ctx, root, op, !startup || err != nil)
		}
	case blockDelete:
		if startup || same {
			return true, p.finishDelete(ctx, root, op)
		}
	case blockRestore:
		if startup || same {
			if _, err := os.Lstat(filepath.Join(root, q.ID, "device.json")); err == nil {
				// The old tree is still live: publication never happened or rolled back.
				return false, op.clear(root)
			} else if !errors.Is(err, os.ErrNotExist) {
				return true, err
			}
			return true, p.finishRestore(ctx, root, op)
		}
	case blockRestoreVM:
		if !startup && !same {
			break
		}
		return p.reconcileVMRestore(ctx, root, op)
	}
	return true, fmt.Errorf("pending block operation %s %s; retry it first", q.Action, q.ID)
}
