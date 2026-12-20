package provision

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"
	"srv/internal/model"
	"srv/internal/storage"
	"srv/internal/transfer"
	"srv/internal/vmrunner"
)

var errRootMove = errors.New("rootfs move pending; repeat disk move with the original target")

func requireImageRoot(i model.Instance) error {
	if i.RootFSMove != "" {
		return rootPending(i)
	}
	if i.RootFSBinding.Managed() {
		return fmt.Errorf("operation requires an image rootfs; run disk move %s --storage btrfs first", i.Name)
	}
	return nil
}

func (p *Provisioner) SnapshotInstances(ctx context.Context) ([]model.Instance, error) {
	instances, err := p.store.ListInstances(ctx, false)
	if err != nil {
		return nil, fmt.Errorf("snapshot instance inventory: %w", err)
	}
	for _, i := range instances {
		if err := requireImageRoot(i); err != nil {
			return nil, err
		}
	}
	return instances, nil
}

func rootVolume(i model.Instance, b model.RootFSBinding) VolumeInfo {
	return VolumeInfo{ID: vmrunner.RootClaimID(i.ID), SizeBytes: i.RootFSSizeBytes, Block: vmrunner.BlockVolume{Storage: b.Pool, Token: b.Token, FS: "ext4", SizeBytes: i.RootFSSizeBytes}}
}

// The base is reflinked. Budget the expansion of the temporary image only.
func rootStagingBytes(pool string, base, size int64) int64 {
	if pool == "" || pool == "btrfs" {
		return 0
	}
	return size - base
}

func (p *Provisioner) checkRootPool(ctx context.Context, name, pool string, size int64) error {
	if pool == "" || pool == "btrfs" {
		return nil
	}
	_, err := p.blockRequest(ctx, vmrunner.BlockRequest{Name: name, Action: "root-capacity", Storage: pool, SizeBytes: size})
	return err
}

func growIntent(size int64) string { return fmt.Sprintf("grow:%d", size) }

func rootPending(i model.Instance) error {
	if size, ok := strings.CutPrefix(i.RootFSMove, "grow:"); ok {
		return fmt.Errorf("rootfs grow pending; repeat resize %s --rootfs-size %sB", i.Name, size)
	}
	return errRootMove
}

func (p *Provisioner) growRootLV(ctx context.Context, i model.Instance, size int64) error {
	if size < i.RootFSSizeBytes {
		return errors.New("cannot shrink a root LV")
	}
	if size == i.RootFSSizeBytes {
		return nil
	}
	if i.RootFSMove == "" {
		if err := p.store.UpdateRootFS(ctx, &i, i.RootFSBinding, growIntent(size), i.RootFSSizeBytes); err != nil {
			return err
		}
	}
	q := rootVolume(i, i.RootFSBinding).blockRequest(i.Name, "grow")
	q.SizeBytes = size
	b, err := p.blockRequest(ctx, q)
	if err != nil {
		// A refused preflight must not strand a healthy VM. Only the
		// original claim AND the original device size prove nothing grew.
		if errors.Is(err, vmrunner.ErrBlockRejected) {
			q.Action = "verify-root"
			if old, e := p.blockRequest(ctx, q); e == nil && old == q.Block {
				return errors.Join(err, p.store.UpdateRootFS(ctx, &i, i.RootFSBinding, "", i.RootFSSizeBytes))
			}
		}
		return err
	}
	q.Block.SizeBytes = size
	if b != q.Block {
		return errors.New("unexpected root LV after grow")
	}
	return p.store.UpdateRootFS(ctx, &i, i.RootFSBinding, "", size)
}

type rootMove struct {
	Instance, Operation, Target string
	Size                        int64
	From, To                    model.RootFSBinding
	Image                       storage.SubvolumeIdentity
	Digest                      []byte
}

func (p *Provisioner) saveRootMove(ctx context.Context, i *model.Instance, m rootMove, binding model.RootFSBinding) error {
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return p.store.UpdateRootFS(ctx, i, binding, string(data), m.Size)
}

// MoveRootFS runs under the instance lifecycle lock. The switch and the new
// claim are one SQLite write. Never recopy after that write, even if the
// caller lost the response to the subsequent release.
func (p *Provisioner) MoveRootFS(ctx context.Context, name, target string) (model.Instance, error) {
	i, err := p.store.GetInstance(ctx, name)
	if err != nil {
		return i, err
	}
	if !validName.MatchString(target) {
		return i, errors.New("expected a storage pool or btrfs")
	}
	if target == "btrfs" {
		target = ""
	}
	if err := p.offlineStorageFence(ctx, i, true); err != nil {
		return i, err
	}
	root, err := p.volumesDir(name)
	if err != nil {
		return i, err
	}
	if op, err := readBlockOperation(root, name); err != nil {
		return i, err
	} else if op != nil {
		return i, errors.New("finish pending volume operation first")
	}
	var m rootMove
	if i.RootFSMove == "" {
		if target == i.RootFSBinding.Pool {
			return i, nil
		}
		m = rootMove{Instance: i.ID, Operation: uuid.NewString(), Target: target, Size: i.RootFSSizeBytes, From: i.RootFSBinding}
		if !m.From.Managed() {
			if err := p.ensureDiskLayout(ctx, &i); err != nil {
				return i, err
			}
			if busy, err := p.baseRootFSInUse(i.RootFSPath); err != nil || busy {
				return i, errors.New("cannot prove root image is free of loop devices")
			}
			m.Image, err = storage.ValidateDiskSubvolume(ctx, filepath.Dir(i.RootFSPath))
			if err != nil {
				return i, err
			}
			actual, err := p.rootFSSize(i.RootFSPath)
			if err != nil {
				return i, err
			}
			if m.Size != 0 && m.Size != actual {
				return i, errors.New("rootfs size differs from the stored size")
			}
			m.Size = actual
		}
		if err := p.checkRootPool(ctx, name, target, m.Size); err != nil {
			return i, err
		}
	} else {
		if strings.HasPrefix(i.RootFSMove, "grow:") {
			return i, rootPending(i)
		}
		if err := json.Unmarshal([]byte(i.RootFSMove), &m); err != nil {
			return i, err
		}
		op, e := uuid.Parse(m.Operation)
		if e != nil || op == uuid.Nil || op.String() != m.Operation || m.Instance != i.ID || m.Size != i.RootFSSizeBytes || !m.From.Valid() || !m.To.Valid() || m.From.Pool == m.Target || m.Target == "btrfs" || m.Target != "" && !validName.MatchString(m.Target) ||
			i.RootFSBinding != m.From && (i.RootFSBinding != m.To || m.To.Pool != m.Target) {
			return i, errors.New("invalid rootfs move journal")
		}
		if target != m.Target && !(target == m.From.Pool && i.RootFSBinding == m.From) {
			return i, errRootMove
		}
	}
	disk := filepath.Join(p.cfg.InstancesDir(), name, "disk")
	if i.RootFSPath != filepath.Join(disk, "rootfs.img") {
		return i, errors.New("unexpected rootfs path")
	}
	ctx, release, err := p.acquirePayload(ctx, nil)
	if err != nil {
		return i, err
	}
	defer release()
	if i.RootFSMove == "" {
		if target == "" {
			if err := absentPath(disk); err != nil {
				return i, err
			}
			if err := storage.CheckDiskSpace(filepath.Dir(disk), m.Size); err != nil {
				return i, err
			}
		}
		if err := p.saveRootMove(ctx, &i, m, m.From); err != nil {
			return i, err
		}
	}
	if i.RootFSBinding == m.From {
		if target == m.From.Pool {
			err = p.cancelRootMove(ctx, &i, m, disk)
			return i, err
		}
		if target == "" {
			err = p.moveToImage(ctx, &i, &m, disk)
		} else {
			m.To, err = p.moveToLV(ctx, i, m)
		}
		if err != nil {
			if errors.Is(err, vmrunner.ErrBlockRejected) {
				err = errors.Join(err, p.cancelRootMove(ctx, &i, m, disk))
			}
			return i, err
		}
		if err := p.saveRootMove(ctx, &i, m, m.To); err != nil {
			return i, err
		}
	}
	if m.From.Managed() {
		err = p.releaseBlock(ctx, name, rootVolume(i, m.From))
	} else {
		err = removeRootImage(ctx, disk, m.Image)
	}
	if err != nil {
		return i, err
	}
	err = p.store.UpdateRootFS(ctx, &i, i.RootFSBinding, "", m.Size)
	return i, err
}

func removeRootImage(ctx context.Context, path string, id storage.SubvolumeIdentity) error {
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		if err != nil {
			return err
		}
		if err := storage.DeleteSubvolume(ctx, path, id); err != nil {
			return err
		}
	}
	return storage.SyncPath(filepath.Dir(path))
}

func (m rootMove) allocation(i model.Instance, action string) vmrunner.BlockRequest {
	return vmrunner.BlockRequest{Name: i.Name, ID: vmrunner.RootClaimID(i.ID), Action: action, OperationID: m.Operation, Image: true, FS: "ext4", Storage: m.Target, SizeBytes: m.Size}
}

func (p *Provisioner) cancelRootMove(ctx context.Context, i *model.Instance, m rootMove, disk string) error {
	if m.Target != "" {
		if _, err := p.blockRequest(ctx, m.allocation(*i, "cancel")); err != nil {
			return err
		}
	} else {
		if m.Image.UUID == "" {
			stage := disk + "-" + m.Operation
			if _, err := os.Lstat(stage); !errors.Is(err, os.ErrNotExist) {
				if err := p.identifyRootStage(ctx, i, &m, stage); err != nil {
					return err
				}
			}
		}
		for _, path := range []string{disk, disk + "-" + m.Operation} {
			if err := removeRootImage(ctx, path, m.Image); err != nil {
				return err
			}
		}
	}
	return p.store.UpdateRootFS(ctx, i, m.From, "", m.Size)
}

func (p *Provisioner) moveToLV(ctx context.Context, i model.Instance, m rootMove) (model.RootFSBinding, error) {
	var to model.RootFSBinding
	var write func(vmrunner.BlockRequest) error
	if !m.From.Managed() {
		id, err := storage.ValidateDiskSubvolume(ctx, filepath.Dir(i.RootFSPath))
		if err != nil || id != m.Image {
			return to, errors.New("rootfs image identity changed")
		}
		f, err := storage.OpenNoSymlinks(i.RootFSPath, unix.O_RDONLY)
		if err != nil {
			return to, err
		}
		defer f.Close()
		st, err := f.Stat()
		if err != nil {
			return to, err
		}
		fs, err := imageFilesystem(f, st.Size())
		if err != nil || fs != "ext4" || st.Size() != m.Size {
			return to, errors.New("expected an exact-size ext4 rootfs image")
		}
		write, err = p.imageWriter(ctx, f)
		if err != nil {
			return to, err
		}
	}
	b, err := p.blockRequest(ctx, m.allocation(i, "create"))
	if err != nil {
		return to, err
	}
	to = model.RootFSBinding{Pool: m.Target, Token: b.Token}
	q := rootVolume(i, to).blockRequest(i.Name, "target")
	if !to.Valid() || b != q.Block || b.Token == m.From.Token {
		return to, fmt.Errorf("%w: rootfs allocation mismatch", vmrunner.ErrBlockRejected)
	}
	q.OperationID, q.Storage, q.SizeBytes = m.Operation, m.Target, m.Size
	if write != nil {
		return to, write(q)
	}
	src := rootVolume(i, m.From).Block
	q.Action, q.Source = "copy-root", &src
	_, err = p.blockRequest(ctx, q)
	return to, err
}

func (p *Provisioner) identifyRootStage(ctx context.Context, i *model.Instance, m *rootMove, stage string) error {
	id, err := storage.InspectSubvolume(ctx, stage)
	if err != nil {
		return err
	}
	if m.Image.UUID != "" {
		if id != m.Image {
			return errors.New("rootfs stage identity changed")
		}
		return nil
	}
	entries, err := os.ReadDir(stage)
	if err != nil || len(entries) != 0 {
		return errors.New("expected empty rootfs stage")
	}
	m.Image = id
	if err := storage.SyncPath(filepath.Dir(stage)); err != nil {
		return err
	}
	return p.saveRootMove(ctx, i, *m, m.From)
}

func (m rootMove) verifyImage(ctx context.Context, f *os.File) error {
	st, err := f.Stat()
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() || st.Size() != m.Size || len(m.Digest) != sha256.Size {
		return errors.New("unexpected rootfs size or missing digest")
	}
	return transfer.VerifyReadback(ctx, f, m.Size, "", m.Digest)
}

func (p *Provisioner) moveToImage(ctx context.Context, i *model.Instance, m *rootMove, disk string) error {
	stage := disk + "-" + m.Operation
	_, err := os.Lstat(disk)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err == nil || len(m.Digest) != 0 {
		// The digest is durable before rename. On either side of that cut,
		// verify the recorded copy without reading the source LV again.
		if err == nil {
			stage = disk
		}
		id, err := storage.ValidateDiskSubvolume(ctx, stage)
		if err != nil || id != m.Image {
			return errors.New("unexpected rootfs at destination")
		}
		f, err := storage.OpenNoSymlinks(filepath.Join(stage, "rootfs.img"), unix.O_RDONLY)
		if err != nil {
			return err
		}
		defer f.Close()
		if err := m.verifyImage(ctx, f); err != nil {
			return err
		}
	} else if err := p.stageRootImage(ctx, i, m, stage); err != nil {
		return err
	}
	if stage != disk {
		if err := unix.Renameat2(unix.AT_FDCWD, stage, unix.AT_FDCWD, disk, unix.RENAME_NOREPLACE); err != nil {
			return err
		}
	}
	return storage.SyncPath(filepath.Dir(disk))
}

func (p *Provisioner) stageRootImage(ctx context.Context, i *model.Instance, m *rootMove, stage string) error {
	if _, err := os.Lstat(stage); errors.Is(err, os.ErrNotExist) && m.Image.UUID == "" {
		if err := storage.CreateSubvolume(ctx, stage); err != nil {
			return err
		}
	}
	if err := p.identifyRootStage(ctx, i, m, stage); err != nil {
		return err
	}
	path := filepath.Join(stage, "rootfs.img")
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := storage.CheckDiskSpace(stage, m.Size); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0660)
	if err != nil {
		return err
	}
	defer f.Close()
	src := rootVolume(*i, m.From)
	want := sha256.New()
	if err := writeBlockImage(ctx, f, src.ID, m.Size, func(w io.Writer) error {
		return p.streamBlock(ctx, i.Name, src, io.MultiWriter(w, want))
	}); err != nil {
		return err
	}
	if err := errors.Join(f.Chmod(0660), f.Sync(), storage.SyncPath(stage)); err != nil {
		return err
	}
	m.Digest = want.Sum(nil)
	if err := m.verifyImage(ctx, f); err != nil {
		return err
	}
	return p.saveRootMove(ctx, i, *m, m.From)
}
