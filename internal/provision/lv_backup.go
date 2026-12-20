package provision

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"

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

func (m *backupManifest) sealTree(ctx context.Context, dest string) error {
	if err := storage.SnapshotSubvolume(ctx, dest+".work", dest, true); err != nil {
		return err
	}
	id, err := storage.InspectSubvolume(ctx, dest)
	if err != nil {
		return err
	}
	m.Trees[filepath.Base(dest)] = id.UUID
	return removePathAll(dest + ".work")
}

// Only the exact read-only tree published for this generation may supply
// unchanged bytes. A replacement at the same path is not a valid parent.
func (p *Provisioner) previousTrees(ctx context.Context, inst model.Instance, dir string) (string, map[string]string) {
	trees := make(map[string]string)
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
		if err != nil || m.ID != e.Name() || m.Instance.ID != inst.ID || m.Instance.Name != inst.Name || uuid.Validate(m.Generation) != nil {
			continue
		}
		for _, tree := range []string{"disk", "volumes"} {
			path := filepath.Join(base, tree)
			if id, err := storage.InspectSubvolume(ctx, path); err == nil && id.UUID != "" && id.UUID == m.Trees[tree] && storage.RequireReadonly(ctx, path) == nil {
				trees[tree] = path
			}
		}
		return m.Generation, trees
	}
	return "", nil
}

type backupReleaser interface {
	ReleaseBackup(context.Context, string, string, bool) error
}

func (p *Provisioner) releaseLocalLVs(ctx context.Context, m backupManifest, invalidate bool) error {
	if m.Generation == "" {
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
	previous, trees := p.previousTrees(ctx, m.Instance, dir)
	parents := make(map[string]string)
	files := make(map[string]*os.File)
	created := make(map[string]bool)
	for _, q := range requests {
		tree, rel, leaf := "volumes", filepath.Join(q.ID, "data.img"), ".lv-"+q.ID
		if q.ID == vmrunner.RootClaimID(m.Instance.ID) {
			tree, rel, leaf = "disk", backupRootFSName, backupRootFSName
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
		if trees[tree] != "" {
			base, err := storage.OpenNoSymlinks(filepath.Join(trees[tree], rel), unix.O_RDONLY|unix.O_NONBLOCK)
			if err == nil {
				if st, err := base.Stat(); err == nil && st.Mode().IsRegular() && st.Size() == q.Block.SizeBytes && unix.IoctlFileClone(int(f.Fd()), int(base.Fd())) == nil {
					parents[q.ID] = previous
				}
				base.Close()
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
	m.Generation, m.Trees = uuid.NewString(), make(map[string]string)
	err := runner.BackupBlocks(ctx, m.Instance.Name, m.Generation, requests, parents, func(id string, off, length int64, data io.Reader) error {
		return applyLVRange(ctx, files[id], parents[id] != "", off, length, data, buf, old)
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
		if err := m.sealTree(ctx, filepath.Join(dir, "disk")); err != nil {
			return nil, err
		}
	}
	return func() error { return runner.ConfirmBackup(ctx, m.Instance.Name, m.Generation, requests) }, nil
}

// The runner bounds and orders frames. Full streams over a reflink compare
// locally, so unchanged extents stay shared even without thin tracking.
func applyLVRange(ctx context.Context, f *os.File, cloned bool, off, length int64, data io.Reader, buf, old []byte) error {
	if data == nil {
		if !cloned {
			return nil
		}
		return unix.Fallocate(int(f.Fd()), unix.FALLOC_FL_PUNCH_HOLE|unix.FALLOC_FL_KEEP_SIZE, off, length)
	}
	read := transfer.Reader(ctx, io.NewSectionReader(f, off, length), transfer.Read, "")
	var write io.Writer
	var checked int64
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
			if off+n > checked {
				// Budget at most 8 MiB. Near the runtime floor only the
				// current block must fit: the rest may be holes or shared.
				window := min(length, 8<<20)
				if err := storage.CheckDiskSpace(f.Name(), window); err != nil {
					if window == n || storage.CheckDiskSpace(f.Name(), n) != nil {
						return err
					}
					window = n
				}
				checked = off + window
			}
			if _, err := write.Write(block); err != nil {
				return err
			}
		}
		off += n
		length -= n
	}
	return ctx.Err()
}
