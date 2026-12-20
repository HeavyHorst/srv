package provision

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/unix"
	"srv/internal/model"
	"srv/internal/storage"
	"srv/internal/vmrunner"
)

// ReapSnapshotBackupStages requires the exclusive snapshot command barrier.
// No backup can still be writing a private generation. Validate the entire
// stage before authorizing RemoveTree, which can also delete subvolumes.
func (p *Provisioner) ReapSnapshotBackupStages(ctx context.Context, instances []model.Instance) error {
	base := p.cfg.BackupsDir()
	if err := storage.ValidatePath(base); err != nil {
		return err
	}
owners:
	for _, inst := range instances {
		if !validName.MatchString(inst.Name) {
			return fmt.Errorf("invalid backup owner %q", inst.Name)
		}
		dir := filepath.Join(base, inst.Name)
		stage := filepath.Join(dir, backupStageName)
		for _, path := range []string{base, dir, stage} {
			st, err := backupStageStat(path)
			if errors.Is(err, os.ErrNotExist) {
				continue owners
			}
			if err != nil {
				return err
			}
			if st.Mode&unix.S_IFMT != unix.S_IFDIR || st.Ino == 256 {
				return fmt.Errorf("unexpected backup directory %s", path)
			}
		}
		err := filepath.WalkDir(stage, func(path string, _ os.DirEntry, err error) error {
			if err != nil || path == stage {
				return err
			}
			st, err := backupStageStat(path)
			if err != nil {
				return err
			}
			if !backupStageEntry(strings.TrimPrefix(path, stage+"/"), st) {
				return fmt.Errorf("unexpected backup stage entry %s", path)
			}
			return ctx.Err()
		})
		if err != nil {
			return err
		}
		if err := storage.RemoveTree(ctx, stage); err != nil {
			return err
		}
	}
	return nil
}

func backupStageStat(path string) (unix.Statx_t, error) {
	var st unix.Statx_t
	if err := unix.Statx(unix.AT_FDCWD, path, unix.AT_SYMLINK_NOFOLLOW, unix.STATX_BASIC_STATS, &st); err != nil {
		return st, err
	}
	if st.Attributes_mask&unix.STATX_ATTR_MOUNT_ROOT == 0 || st.Attributes&unix.STATX_ATTR_MOUNT_ROOT != 0 {
		return st, fmt.Errorf("cannot exclude mount at %s", path)
	}
	return st, nil
}

func backupStageEntry(rel string, st unix.Statx_t) bool {
	dir := st.Mode&unix.S_IFMT == unix.S_IFDIR
	file := st.Mode&unix.S_IFMT == unix.S_IFREG
	tree, leaf, nested := strings.Cut(rel, "/")
	if !nested {
		switch tree {
		case "disk", "disk.work", "writable", "volumes.work":
			return dir && st.Ino == 256
		case "volumes": // ordinary image copies or a sealed LV subvolume
			return dir
		case backupManifestName, backupSerialLogName, backupFirecrackerName:
			return file
		}
		return file && strings.HasPrefix(tree, ".copy-") && backupScratch.MatchString(tree)
	}
	if tree != "volumes" && tree != "volumes.work" {
		return file && leaf == backupRootFSName
	}
	id, name, child := strings.Cut(leaf, "/")
	if child {
		return file && volumeID.MatchString(id) && (name == "data.img" || name == "attached")
	}
	if file && tree == "volumes.work" {
		id, lv := strings.CutPrefix(leaf, ".lv-")
		return lv && volumeID.MatchString(id) || strings.HasPrefix(leaf, ".copy-") && backupScratch.MatchString(leaf)
	}
	return dir && st.Ino != 256 && volumeID.MatchString(id)
}

// MaterializeSnapshotInstance runs under the snapshot barrier in the private
// writable root component. Pin every online LV before streaming the first one.
func (p *Provisioner) MaterializeSnapshotInstance(ctx context.Context, root string, inst model.Instance) error {
	if inst.RootFSMove != "" {
		return rootPending(inst)
	}
	dir := filepath.Join(root, "instances", inst.Name)
	volumes, err := readVolumes(filepath.Join(dir, "volumes"), true)
	if err != nil {
		return err
	}
	// A portable image cannot unlock or resume a source host's saved LVs.
	if inst.RootFSBinding.Managed() || slices.ContainsFunc(volumes, func(v VolumeInfo) bool { return v.Attached && v.Block.Storage != "" }) {
		if err := p.ramStateFence(inst.Name); err != nil {
			return fmt.Errorf("snapshot %s: %w", inst.Name, err)
		}
	}
	if (inst.State != model.StateStopped || inst.FirecrackerPID != 0) && slices.ContainsFunc(volumes, VolumeInfo.NeedsOfflineBackup) {
		return fmt.Errorf("stop VM %q before snapshotting offline volumes", inst.Name)
	}
	volumes = slices.DeleteFunc(volumes, func(v VolumeInfo) bool { return v.BackupPolicy == "exclude" })
	requests := snapshotRequests(inst, volumes)
	if len(requests) > 0 {
		runner, ok := p.vmRunner.(interface {
			SnapshotBlocks(context.Context, string, []vmrunner.BlockRequest, func() error, func(string, int64, io.Reader) error) error
		})
		if !ok {
			return errors.New("runner lacks grouped LVM snapshots")
		}
		next := 0
		err := runner.SnapshotBlocks(ctx, inst.Name, requests, ctx.Err, func(id string, size int64, r io.Reader) error {
			if next >= len(requests) || requests[next].ID != id || requests[next].Block.SizeBytes != size {
				return errors.New("unexpected disk in host snapshot")
			}
			next++
			// Use the supported legacy layout: the root component contains
			// the image, not a nested subvolume with invented lineage.
			path := filepath.Join(dir, "rootfs.img")
			if id != vmrunner.RootClaimID(inst.ID) {
				path = filepath.Join(dir, "volumes", id, "data.img")
			}
			f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0660)
			if err != nil {
				return err
			}
			err = writeBlockImage(ctx, f, id, size, func(w io.Writer) error {
				_, err := io.CopyN(w, r, size)
				return err
			})
			if err := errors.Join(err, f.Chmod(0660), f.Sync(), f.Close()); err != nil {
				return err
			}
			if id != vmrunner.RootClaimID(inst.ID) {
				if err := os.Remove(filepath.Join(filepath.Dir(path), ".backup-mirror")); err != nil && !errors.Is(err, os.ErrNotExist) {
					return err
				}
				return os.Remove(filepath.Join(filepath.Dir(path), "device.json"))
			}
			return nil
		})
		if err != nil {
			return fmt.Errorf("snapshot %s: %w", inst.Name, err)
		}
		if next != len(requests) {
			return io.ErrUnexpectedEOF
		}
	}
	// The remaining bindings are offline copies or excluded volumes. Strip
	// local policies and validate the complete image tree, including slots.
	return p.MaterializeSnapshotVolumes(ctx, root, inst.Name)
}
