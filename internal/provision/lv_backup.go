package provision

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"
	"srv/internal/model"
	"srv/internal/storage"
	"srv/internal/transfer"
	"srv/internal/vmrunner"
)

func snapshotLV(v VolumeInfo) bool { return v.Block.Storage != "" && !v.NeedsOfflineBackup() }

func snapshotRequests(i model.Instance, volumes []VolumeInfo) []vmrunner.BlockRequest {
	var requests []vmrunner.BlockRequest
	if i.RootFSBinding.Managed() {
		requests = append(requests, rootVolume(i, i.RootFSBinding).blockRequest(i.Name, "snapshot"))
	}
	for _, v := range volumes {
		if snapshotLV(v) {
			requests = append(requests, v.blockRequest(i.Name, "snapshot"))
		}
	}
	return requests
}

func sealBackupTree(ctx context.Context, dest string) error {
	if err := storage.SnapshotSubvolume(ctx, dest+".work", dest, true); err != nil {
		return err
	}
	return removePathAll(dest + ".work")
}

// Only the exact read-only tree published for this generation may supply
// unchanged bytes. A replacement at the same path is not a valid parent.
func (p *Provisioner) previousTrees(ctx context.Context, inst model.Instance, dir string, pools []string) (string, map[string]*backupDelta) {
	entries, err := os.ReadDir(filepath.Dir(dir))
	if err != nil {
		return "", nil
	}
	for n := len(entries) - 1; n >= 0; n-- {
		e := entries[n]
		if !e.IsDir() || e.Name() == filepath.Base(dir) {
			continue
		}
		m, base, err := p.readBackupManifest(inst.Name, e.Name())
		if err != nil || m.Version != indexedBackupVersion || m.Instance.ID != inst.ID || m.checkBackupTrees(ctx, base) != nil {
			return "", nil
		}
		// Include the local Btrfs store and both sets of LV pools. An
		// unreadable policy requires a full copy, not a guessed default.
		age, err := vmrunner.FullVerifyAge(slices.Concat([]string{""}, pools, m.Pools)...)
		verified := m.lastFullVerification(base)
		if err != nil || !freshBackup(verified, time.Now(), age) {
			return "", nil
		}
		deltas := make(map[string]*backupDelta)
		for _, d := range m.backupDisks() {
			if err := d.checkIndex(base); err != nil {
				return "", nil
			}
			if slices.Contains(m.Index.Parents, d.ID) {
				deltas[d.ID] = &backupDelta{base: base, disk: d, verified: verified, maxAge: age}
			}
		}
		if len(deltas) == 0 {
			return "", nil
		}
		epoch := backupEpoch(base)
		if epoch == "" {
			epoch = uuid.NewString()
			if err := publishBackupEpoch(base, epoch); err != nil {
				return "", nil
			}
		}
		for _, delta := range deltas {
			delta.epoch = epoch
		}
		return m.Generation, deltas
	}
	return "", nil
}

type backupReleaser interface {
	ReleaseBackup(context.Context, string, string, bool) error
}

func (p *Provisioner) releaseLocalLVs(ctx context.Context, m backupManifest, invalidate bool) error {
	if m.Generation == "" || m.Version == indexedBackupVersion && len(m.Pools) == 0 {
		return nil
	}
	runner, ok := p.vmRunner.(backupReleaser)
	if !ok {
		return errors.New("runner lacks LV backup release support")
	}
	return runner.ReleaseBackup(ctx, m.Instance.Name, m.Generation, invalidate)
}

func (p *Provisioner) captureLocalLVs(ctx context.Context, m *backupManifest, dir string, requests []vmrunner.BlockRequest) (func() error, error) {
	runner, ok := p.vmRunner.(interface {
		backupReleaser
		BackupBlocks(context.Context, string, string, []vmrunner.BlockRequest, map[string]string, func(string, int64, int64, io.Reader) error) error
		ConfirmBackup(context.Context, string, string, []vmrunner.BlockRequest) error
	})
	if !ok {
		return nil, errors.New("runner lacks grouped LV backup support")
	}
	for _, q := range requests {
		m.Pools = append(m.Pools, q.Block.Storage)
	}
	previous, candidates := p.previousTrees(ctx, m.Instance, dir, m.Pools)
	m.Index = &backupIndex{}
	m.deltas = make(map[string]*backupDelta)
	parents := make(map[string]string)
	files := make(map[string]*os.File)
	created := make(map[string]bool)
	for _, q := range requests {
		tree, leaf := "volumes", ".lv-"+q.ID
		if q.ID == vmrunner.RootClaimID(m.Instance.ID) {
			tree, leaf = "disk", backupRootFSName
		}
		stage := filepath.Join(dir, tree+".work")
		if !created[tree] {
			if err := storage.CreateSubvolume(ctx, stage); err != nil {
				return nil, err
			}
			created[tree] = true
		}
		f, err := os.OpenFile(filepath.Join(stage, leaf), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0660)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		files[q.ID] = f
		if checksummedBackupLV(f) {
			m.Index.Parents = append(m.Index.Parents, q.ID)
			if delta := candidates[q.ID]; delta != nil && delta.disk.Size == q.Block.SizeBytes && delta.clone(f) {
				parents[q.ID] = previous
				m.deltas[q.ID] = delta
			}
		}
		if parents[q.ID] == "" {
			if err := f.Truncate(0); err != nil {
				return nil, err
			}
			if err := f.Truncate(q.Block.SizeBytes); err != nil {
				return nil, err
			}
		}
	}
	buf, old := make([]byte, len(zeroBlock)), make([]byte, len(zeroBlock))
	var window storage.WriteWindow
	m.Generation = uuid.NewString()
	err := runner.BackupBlocks(ctx, m.Instance.Name, m.Generation, requests, parents, func(id string, off, length int64, data io.Reader) error {
		return applyLVRangeWindow(ctx, files[id], m.deltas[id], off, length, data, buf, old, &window)
	})
	if err != nil {
		return nil, err
	}
	for _, f := range files {
		if err := errors.Join(f.Chmod(0660), f.Sync()); err != nil {
			return nil, err
		}
	}
	if created["disk"] {
		if err := sealBackupTree(ctx, filepath.Join(dir, "disk")); err != nil {
			return nil, err
		}
	}
	return func() error {
		if err := m.checkParentAge(time.Now()); err != nil {
			return err
		}
		return runner.ConfirmBackup(ctx, m.Instance.Name, m.Generation, requests)
	}, nil
}

// The runner bounds and orders frames. Full streams over a reflink compare
// locally, so unchanged extents stay shared even without thin tracking.
func applyLVRange(ctx context.Context, f *os.File, delta *backupDelta, off, length int64, data io.Reader, buf, old []byte) error {
	return applyLVRangeWindow(ctx, f, delta, off, length, data, buf, old, &storage.WriteWindow{})
}

func applyLVRangeWindow(ctx context.Context, f *os.File, delta *backupDelta, off, length int64, data io.Reader, buf, old []byte, window *storage.WriteWindow) error {
	cloned := delta != nil
	if data == nil {
		if !cloned {
			return nil
		}
		if err := unix.Fallocate(int(f.Fd()), unix.FALLOC_FL_PUNCH_HOLE|unix.FALLOC_FL_KEEP_SIZE, off, length); err != nil {
			return err
		}
		delta.changed(off, length)
		return nil
	}
	read := transfer.Reader(ctx, io.NewSectionReader(f, off, length), transfer.Read, "")
	var write io.Writer
	for length > 0 {
		n := min(int64(len(buf)), length)
		block := buf[:n]
		if _, err := io.ReadFull(data, block); err != nil {
			return err
		}
		if cloned {
			if _, err := io.ReadFull(read, old[:n]); err != nil {
				return err
			}
		}
		unchanged := cloned && bytes.Equal(block, old[:n])
		if unchanged || bytes.Equal(block, zeroBlock[:n]) {
			write = nil
			if cloned && !unchanged {
				if err := unix.Fallocate(int(f.Fd()), unix.FALLOC_FL_PUNCH_HOLE|unix.FALLOC_FL_KEEP_SIZE, off, n); err != nil {
					return err
				}
			}
		} else {
			if write == nil {
				write = transfer.Writer(ctx, io.NewOffsetWriter(f, off), transfer.Write, "")
			}
			if err := window.Reserve(f, n); err != nil {
				return err
			}
			if _, err := write.Write(block); err != nil {
				return err
			}
		}
		if cloned && !unchanged {
			delta.changed(off, n)
		}
		off += n
		length -= n
	}
	return ctx.Err()
}
