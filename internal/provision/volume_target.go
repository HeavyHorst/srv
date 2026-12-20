package provision

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"
	"srv/internal/storage"
	"srv/internal/transfer"
	"srv/internal/vmrunner"
)

func splitVolumeTarget(target string) (pool, device string) {
	if alias, raw := strings.CutPrefix(target, "raw:"); raw {
		return "", alias
	}
	if target == "btrfs" {
		return "", ""
	}
	return target, ""
}

// ValidateVolumeTargets reports whether the caller must confirm a RAW overwrite.
func ValidateVolumeTargets(targets map[string]string) (bool, error) {
	raw := make(map[string]bool)
	for id, target := range targets {
		alias, device := strings.CutPrefix(target, "raw:")
		if !volumeID.MatchString(id) || !validName.MatchString(alias) || device && raw[alias] {
			return false, fmt.Errorf("invalid or duplicate volume target %q=%q", id, target)
		}
		if device {
			raw[alias] = true
		}
	}
	return len(raw) != 0, nil
}

// ApplyVolumeTargets runs under the caller's instance lock. Each conversion
// commits independently; replay skips already published destinations. Never
// resume an interrupted write at startup or infer raw consent from a marker.
func (p *Provisioner) ApplyVolumeTargets(ctx context.Context, name string, targets map[string]string) error {
	if len(targets) == 0 {
		return nil
	}
	if _, err := ValidateVolumeTargets(targets); err != nil {
		return err
	}
	root, err := p.volumesDir(name)
	if err != nil {
		return err
	}
	if err := p.volumeFence(ctx, name); err != nil {
		return err
	}
	if op, err := readBlockOperation(root, name); err != nil {
		return err
	} else if op != nil {
		q := op.Request
		// Only a standalone move back to the retained image can abandon a
		// pending write. The operation marker fences boot until commit.
		if len(targets) == 1 && targets[q.ID] == "btrfs" && (q.Action == "target" || q.Action == "target-verified" || q.Action == "target-cancel") {
			if q.Action == "target" {
				if err := absentPath(filepath.Join(root, q.ID, "device.json")); err != nil {
					return err
				}
			}
			op.Request.Action = "target-cancel"
			return p.finishVolumeTarget(ctx, root, *op)
		}
		if q.Action == "target-cancel" {
			return fmt.Errorf("pending target cancellation for %s; retry with btrfs", q.ID)
		}
		pool, device := splitVolumeTarget(targets[q.ID])
		if (q.Action != "target" && q.Action != "target-verified") || pool == "" && device == "" || q.Storage != pool || q.Device != device {
			return fmt.Errorf("pending block operation %s %s; retry it with the original destination", q.Action, q.ID)
		}
		if err := p.finishVolumeTarget(ctx, root, *op); err != nil {
			return err
		}
	}
	volumes, err := readVolumes(root, true)
	if err != nil {
		return err
	}
	var pending []blockOperation
	found := 0
	for _, v := range volumes {
		target, ok := targets[v.ID]
		if !ok {
			continue
		}
		found++
		pool, device := splitVolumeTarget(target)
		if pool == v.Block.Storage && device == v.Block.Device {
			continue
		}
		if v.Block.Token != "" {
			return fmt.Errorf("volume %q is not an image", v.ID)
		}
		q := vmrunner.BlockRequest{Name: name, ID: v.ID, OperationID: uuid.NewString(), Action: "target", Storage: pool, Device: device, SizeBytes: v.SizeBytes, Image: pool != ""}
		pending = append(pending, blockOperation{Request: q, BackupPolicy: v.BackupPolicy})
	}
	if found != len(targets) {
		return errors.New("unknown volume in storage targets")
	}
	for _, op := range pending {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := p.finishVolumeTarget(ctx, root, op); err != nil {
			return fmt.Errorf("target volume %s: %w", op.Request.ID, err)
		}
	}
	return nil
}

func (op blockOperation) matchesTarget(b vmrunner.BlockVolume) bool {
	q := op.Request
	return b.Token != "" && b.Storage == q.Storage && b.Device == q.Device && b.SizeBytes == q.SizeBytes && q.SizeBytes > 0
}

// Signatures are descriptive only. Never format or reject an opaque image.
func imageFilesystem(f io.ReaderAt, size int64) (string, error) {
	var magic [4]byte
	if _, err := f.ReadAt(magic[:], 0); err != nil {
		return "", err
	}
	if string(magic[:]) == "XFSB" {
		return "xfs", nil
	}
	// ext2 and ext3 share s_magic. Require the ext4 extents feature in
	// s_feature_incompat rather than guessing for older filesystems.
	var sb [0x61]byte
	if size >= 1024+int64(len(sb)) {
		if _, err := f.ReadAt(sb[:], 1024); err != nil {
			return "", err
		}
		if sb[0x38] == 0x53 && sb[0x39] == 0xef && sb[0x60]&0x40 != 0 {
			return "ext4", nil
		}
	}
	return "unknown", nil
}

// Reconstruct the same allocation for a new request, a lost reply or a cancellation.
func (op *blockOperation) targetAllocation(f io.ReaderAt) (vmrunner.BlockRequest, error) {
	q := &op.Request
	if q.Storage != "" && q.FS == "" && q.Block.Token == "" {
		fs, err := imageFilesystem(f, q.SizeBytes)
		if err != nil {
			return vmrunner.BlockRequest{}, err
		}
		if !q.Image && fs == "unknown" {
			// Old pending markers requested ext4 for every non-XFS image.
			fs = "ext4"
		}
		q.FS = fs
	}
	alloc := *q
	alloc.Block = vmrunner.BlockVolume{}
	alloc.Action = "create"
	if q.Device != "" {
		alloc.Action, alloc.SizeBytes = "claim", 0
	} else if q.Block.Token != "" {
		alloc.FS = q.Block.FS
	}
	return alloc, nil
}

func (p *Provisioner) imageWriter(ctx context.Context, f *os.File) (func(vmrunner.BlockRequest) error, error) {
	runner, ok := p.vmRunner.(interface {
		WriteVolumeTarget(context.Context, vmrunner.BlockRequest, io.Reader) error
	})
	if !ok {
		return nil, errors.New("runner does not support volume targets")
	}
	return func(q vmrunner.BlockRequest) error {
		return runner.WriteVolumeTarget(ctx, q, transfer.Reader(ctx, f, transfer.Read, ""))
	}, nil
}

func (p *Provisioner) writeTarget(ctx context.Context, root string, op *blockOperation, f *os.File) error {
	write, err := p.imageWriter(ctx, f)
	if err != nil {
		return err
	}
	q := &op.Request
	if q.Block.Token == "" {
		alloc, err := op.targetAllocation(f)
		if err != nil {
			return err
		}
		// Journal the detected type before allocation and the claim before writing.
		if err := op.save(root); err != nil {
			return err
		}
		b, err := p.blockRequest(ctx, alloc)
		if err == nil && (!op.matchesTarget(b) || b.FS != alloc.FS) {
			err = fmt.Errorf("%w: expected exact target and size %d, got size %d", vmrunner.ErrBlockRejected, q.SizeBytes, b.SizeBytes)
		}
		if errors.Is(err, vmrunner.ErrBlockRejected) {
			return errors.Join(err, p.cancelVolumeTarget(context.WithoutCancel(ctx), root, *op, alloc))
		}
		if err != nil {
			return err
		}
		q.Block = b
		if err := op.save(root); err != nil {
			return err
		}
	}
	if err := write(*q); err != nil {
		return err
	}
	return op.transition(root, "target-verified")
}

func (p *Provisioner) finishVolumeTarget(ctx context.Context, root string, op blockOperation) error {
	q := &op.Request
	dir := filepath.Join(root, q.ID)
	path := filepath.Join(dir, "data.img")
	if err := storage.ValidatePath(path); err != nil {
		return err
	}
	binding := filepath.Join(dir, "device.json")
	if st, err := os.Lstat(binding); err == nil {
		if q.Action == "target" || !st.Mode().IsRegular() || st.Size() > 4096 || q.Block.Token == "" {
			return errors.New("unexpected volume target binding")
		}
		data, err := os.ReadFile(binding)
		var current vmrunner.BlockVolume
		if err != nil || json.Unmarshal(data, &current) != nil || current != q.Block {
			return errors.New("volume target binding does not match pending claim")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	// Only a verified target can have progressed past unlinking the image.
	f, err := storage.OpenNoSymlinks(path, unix.O_RDONLY|unix.O_NONBLOCK)
	if err == nil {
		defer f.Close()
	} else if q.Action != "target-verified" || !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if q.Action == "target" || q.Action == "target-cancel" {
		st, err := f.Stat()
		if err != nil {
			return err
		}
		if !st.Mode().IsRegular() || st.Sys().(*syscall.Stat_t).Nlink != 1 || st.Size() != q.SizeBytes || q.SizeBytes <= 0 || q.SizeBytes%512 != 0 {
			return errors.New("invalid volume target source image")
		}
		if q.Action == "target-cancel" {
			alloc, err := op.targetAllocation(f)
			if err != nil {
				return err
			}
			if q.Block != (vmrunner.BlockVolume{}) && (!op.matchesTarget(q.Block) || q.Block.FS != alloc.FS) {
				return errors.New("invalid pending volume target")
			}
			if err := errors.Join(f.Sync(), storage.SyncPath(dir)); err != nil {
				return err
			}
			return p.cancelVolumeTarget(ctx, root, op, alloc)
		}
		if err := p.writeTarget(ctx, root, &op, f); err != nil {
			return err
		}
	} else if f != nil {
		// A verified target may have disappeared or changed since the crash.
		// Replay checks the current claim and contents without writing again.
		want, got := sha256.New(), sha256.New()
		if n, err := io.Copy(want, transfer.Reader(ctx, f, transfer.Read, "")); err != nil || n != q.SizeBytes {
			return errors.Join(errors.New("cannot verify retained image"), err)
		}
		if err := p.streamBlock(ctx, q.Name, VolumeInfo{ID: q.ID, Block: q.Block}, got); err != nil {
			return err
		}
		if !bytes.Equal(want.Sum(nil), got.Sum(nil)) {
			return errors.New("volume target changed since verification")
		}
	}
	// The durable marker fences inventory while both files exist. Publish
	// and sync the descriptor before unlinking the only portable image.
	if !op.matchesTarget(q.Block) {
		return errors.New("invalid verified volume target")
	}
	if err := writeBinding(dir, q.Block); err != nil {
		return err
	}
	if q.Device != "" && op.BackupPolicy == "snapshot" {
		if err := writeVolumePolicy(dir, ""); err != nil {
			return err
		}
	}
	if err := removeTargetFile(path); err != nil {
		return err
	}
	return op.clear(root)
}

// A retry after unlink still needs to persist the directory change.
func removeTargetFile(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return storage.SyncPath(filepath.Dir(path))
}

// Cancel by the original allocation UUID and parameters even when the reply
// was lost. Unlike a new claim, this needs neither policy nor a live RAW device.
func (p *Provisioner) cancelVolumeTarget(ctx context.Context, root string, op blockOperation, alloc vmrunner.BlockRequest) error {
	if err := op.transition(root, "target-cancel"); err != nil {
		return err
	}
	// A crash during publication can leave both the image and its binding.
	// Restore the image policy before releasing the matching claim.
	dir := filepath.Join(root, op.Request.ID)
	if op.Request.Device != "" && op.BackupPolicy == "snapshot" {
		if err := writeVolumePolicy(dir, op.BackupPolicy); err != nil {
			return err
		}
	}
	if err := removeTargetFile(filepath.Join(dir, "device.json")); err != nil {
		return err
	}
	return p.finishCancellation(ctx, root, op, alloc)
}
