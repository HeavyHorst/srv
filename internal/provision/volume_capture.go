package provision

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"golang.org/x/sys/unix"
	"srv/internal/storage"
	"srv/internal/transfer"
	"srv/internal/vmrunner"
)

var backupScratch = regexp.MustCompile(`^\.(copy|offsite|binding|block-intent|policy)-[0-9]+$`)

// Called under the instance lock, including for live backup sources. Only
// unpublished copies are disposable. Never descend into a restore stage.
func cleanupBackupScratch(dir string) error {
	if err := storage.ValidatePath(dir); err != nil {
		return err
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var paths []string
	for _, entry := range entries {
		if !backupScratch.MatchString(entry.Name()) {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		if strings.HasPrefix(entry.Name(), ".offsite-") {
			var st unix.Statx_t
			if err := unix.Statx(unix.AT_FDCWD, path, unix.AT_SYMLINK_NOFOLLOW, unix.STATX_BASIC_STATS, &st); err != nil {
				return err
			}
			if !entry.IsDir() || st.Ino == 256 || st.Attributes_mask&unix.STATX_ATTR_MOUNT_ROOT == 0 || st.Attributes&unix.STATX_ATTR_MOUNT_ROOT != 0 {
				return fmt.Errorf("unexpected offsite stage: %s", path)
			}
			files, err := os.ReadDir(path)
			if err != nil {
				return err
			}
			for _, file := range files {
				id, volume := strings.CutPrefix(file.Name(), "volume-")
				if !file.Type().IsRegular() || file.Name() != "rootfs" && (!volume || !volumeID.MatchString(id)) {
					return fmt.Errorf("unexpected offsite stage entry: %s", filepath.Join(path, file.Name()))
				}
				paths = append(paths, filepath.Join(path, file.Name()))
			}
		} else if !entry.Type().IsRegular() {
			return fmt.Errorf("unexpected volume staging file: %s", path)
		}
		paths = append(paths, path)
	}
	for _, path := range paths {
		if err := os.Remove(path); err != nil {
			return err
		}
	}
	if len(paths) > 0 {
		return storage.SyncPath(dir)
	}
	return nil
}

func validBackupPolicy(policy, device string) bool {
	return policy == "" || policy == "offline" || policy == "exclude" || policy == "snapshot" && device == ""
}

func (v VolumeInfo) NeedsOfflineBackup() bool {
	return v.BackupPolicy == "offline" || v.Block.Device != "" && v.BackupPolicy != "exclude"
}

// VM backups respect local exclusions and omit independent rollback slots.
// Portable exports instead transfer every disk and slot with the VM stopped.
func (p *Provisioner) backupSources(ctx context.Context, name, root string) ([]VolumeInfo, error) {
	volumes, err := readVolumes(root, true)
	if err != nil {
		return nil, err
	}
	volumes = slices.DeleteFunc(volumes, func(v VolumeInfo) bool { return v.BackupPolicy == "exclude" })
	if slices.ContainsFunc(volumes, VolumeInfo.NeedsOfflineBackup) {
		if _, err := p.requireStoppedInstance(ctx, name); err != nil {
			return nil, fmt.Errorf("offline volume backup: %w", err)
		}
	}
	for i := range volumes {
		volumes[i].Backup = false
	}
	return volumes, nil
}

// Policies are local admin decisions. Never adopt exclusions from an import.
func writeVolumePolicy(dir, policy string) error {
	path := filepath.Join(dir, "backup-policy")
	if policy != "" {
		return publishVolumeFile(filepath.Dir(dir), path, ".policy-", func(f *os.File) error {
			_, err := f.WriteString(policy)
			return err
		})
	}
	if err := os.Remove(path); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	return storage.SyncPath(dir)
}

type blockImageWriter struct {
	sparseImage
	limit, reserved int64
}

func (w *blockImageWriter) Write(data []byte) (int, error) {
	if int64(len(data)) > w.limit-w.size {
		return 0, errors.New("oversized block capture")
	}
	if w.reserved < int64(len(data)) {
		w.reserved = min(max(16<<20, int64(len(data))), w.limit-w.size)
		if err := storage.CheckDiskSpace(w.file.Name(), w.reserved); err != nil {
			return 0, err
		}
	}
	w.reserved -= int64(len(data))
	return w.sparseImage.Write(data)
}

func (p *Provisioner) captureBlock(ctx context.Context, name string, v VolumeInfo, w io.Writer) error {
	if v.Block.Storage == "" || v.NeedsOfflineBackup() {
		return p.streamBlock(ctx, name, v, w)
	}
	runner, ok := p.vmRunner.(interface {
		SnapshotBlock(context.Context, vmrunner.BlockRequest, io.Writer) error
	})
	if !ok {
		return errors.New("runner does not support native LVM snapshots")
	}
	return runner.SnapshotBlock(ctx, v.blockRequest(name, ""), w)
}

func writeBlockImage(ctx context.Context, f *os.File, id string, size int64, stream func(io.Writer) error) error {
	w := &blockImageWriter{sparseImage: sparseImage{file: f}, limit: size}
	if err := stream(transfer.Writer(ctx, w, transfer.Write, "")); err != nil {
		return err
	}
	if w.size != size {
		return fmt.Errorf("incomplete capture of %s: got %d, expected %d bytes: %w", id, w.size, size, io.ErrUnexpectedEOF)
	}
	return f.Truncate(size)
}

// The caller holds the payload lock. A short read or ENOSPC must never
// invalidate the previous copy.
func (p *Provisioner) copyBlockImage(ctx context.Context, name string, v VolumeInfo, dest string) error {
	root := filepath.Dir(filepath.Dir(dest))
	// The unpublished backup tree can itself be a subvolume. Keep the
	// temporary file inside it so rename cannot cross a Btrfs boundary.
	if filepath.Base(root) == "volumes.work" {
		root = filepath.Dir(dest)
	}
	return publishVolumeFile(root, dest, ".copy-", func(f *os.File) error {
		if err := writeBlockImage(ctx, f, v.ID, v.SizeBytes, func(w io.Writer) error {
			return p.captureBlock(ctx, name, v, w)
		}); err != nil {
			return err
		}
		return errors.Join(ctx.Err(), f.Chmod(0660))
	})
}
