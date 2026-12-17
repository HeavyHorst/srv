package provision

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"golang.org/x/sys/unix"

	"srv/internal/storage"
	"srv/internal/vmrunner"
)

func (p *Provisioner) backupVolumes(ctx context.Context, name, backupDir string) ([]VolumeInfo, error) {
	root, err := p.volumesDir(name)
	if err != nil {
		return nil, err
	}
	volumes, err := p.backupSources(ctx, name, root)
	if err != nil || len(volumes) == 0 {
		return nil, err
	}
	if slices.ContainsFunc(volumes, func(v VolumeInfo) bool { return v.Block.Token != "" }) {
		var release func()
		ctx, release, err = storage.AcquirePayload(ctx, p.cfg.DataDirAbs())
		if err != nil {
			return nil, err
		}
		defer release()
	}
	dest := filepath.Join(backupDir, "volumes")
	if err := os.Mkdir(dest, 0770); err != nil {
		return nil, err
	}
	if err := p.cloneVolumeTree(ctx, name, dest, root, volumes, "", nil); err != nil {
		return nil, err
	}
	return ReadVolumes(dest)
}

// All copies remain private until the containing volume tree is published.
func cloneVolumeImage(ctx context.Context, src, dest string, size int64) error {
	if err := reflinkCloneFile(ctx, src, dest); err != nil {
		return err
	}
	if err := checkImageSize(dest, size); err != nil {
		return err
	}
	if err := os.Chmod(dest, 0660); err != nil {
		return err
	}
	return storage.SyncPath(dest)
}

func checkImageSize(path string, size int64) error {
	st, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() || size <= 0 || st.Size() != size {
		return fmt.Errorf("incomplete clone: inconsistent volume image %q (expected %d bytes, got %d, mode %s)", filepath.Base(path), size, st.Size(), st.Mode())
	}
	return nil
}

// Build in a private directory. On restore the snapshot wins by ID, but
// additional disks and all backup slots come from the current VM.
func (p *Provisioner) cloneVolumeTree(ctx context.Context, name, dest, src string, snapshot []VolumeInfo, live string, current []VolumeInfo) error {
	type source struct {
		VolumeInfo
		root    string
		capture VolumeInfo
	}
	want := make(map[string]source, len(snapshot)+len(current))
	for _, v := range current {
		want[v.ID] = source{VolumeInfo: v, root: live}
	}
	for _, v := range snapshot {
		if v.Backup {
			return fmt.Errorf("unexpected backup slot in snapshot for %q", v.ID)
		}
		old := want[v.ID]
		if old.Backup && old.SizeBytes != v.SizeBytes {
			return fmt.Errorf("volume %q would invalidate its local backup", v.ID)
		}
		// Capture with the original policy, but keep bindings and policy local.
		out := v
		out.Backup, out.BackupPolicy = old.Backup, old.BackupPolicy
		out.Block = vmrunner.BlockVolume{}
		want[v.ID] = source{VolumeInfo: out, root: src, capture: v}
	}
	attached := 0
	for _, v := range want {
		if v.Attached {
			attached++
		}
	}
	if attached > maxAttachedVolumes {
		return errors.New("more than eight volumes attached")
	}
	if err := os.Chmod(dest, 0770); err != nil {
		return err
	}
	for id, v := range want {
		dir := filepath.Join(dest, id)
		if err := os.Mkdir(dir, 0770); err != nil {
			return err
		}
		if err := initVolumeStage(dir, v.Attached, v.BackupPolicy); err != nil {
			return err
		}
		path := filepath.Join(dir, "data.img")
		var err error
		switch {
		case v.capture.Block.Token != "":
			err = p.copyBlockImage(ctx, name, v.capture, path)
		case v.Block.Token != "":
			// Extra live disks retain their original binding across restore.
			err = writeBinding(dir, v.Block)
		default:
			err = cloneVolumeImage(ctx, filepath.Join(v.root, id, "data.img"), path, v.SizeBytes)
		}
		if err != nil {
			return fmt.Errorf("clone volume %q data.img: %w", id, err)
		}
		if v.Backup {
			if err := cloneVolumeImage(ctx, filepath.Join(live, id, "backup.img"), filepath.Join(dir, "backup.img"), v.SizeBytes); err != nil {
				return fmt.Errorf("clone volume %q backup.img: %w", id, err)
			}
		}
		if err := storage.SyncPath(dir); err != nil {
			return err
		}
	}
	got, err := readVolumes(dest, live != "")
	if err != nil {
		return err
	}
	if len(got) != len(want) {
		return errors.New("incomplete volume tree")
	}
	for _, v := range got {
		if want[v.ID].VolumeInfo != v {
			return fmt.Errorf("incomplete clone of volume %q", v.ID)
		}
	}
	return storage.SyncPath(dest)
}

type volumeRestore struct {
	replaced    []VolumeInfo
	root, stage string
	published   bool
}

func (p *Provisioner) stageVolumeRestore(ctx context.Context, name, backupDir string, volumes []VolumeInfo, op blockOperation) (*volumeRestore, error) {
	if len(volumes) == 0 {
		return &volumeRestore{}, nil
	}
	if err := p.volumeFence(ctx, name); err != nil {
		return nil, err
	}
	src := filepath.Join(backupDir, "volumes")
	if err := storage.ValidatePath(src); err != nil {
		return nil, err
	}
	// Only use manifest IDs after matching the complete, validated disk tree.
	actual, err := ReadVolumes(src)
	if err != nil {
		return nil, err
	}
	if !slices.Equal(actual, volumes) {
		return nil, errors.New("backup volumes do not match manifest")
	}
	root, err := p.volumesDir(name)
	if err != nil {
		return nil, err
	}
	current, err := readInventory(root, true, true)
	if err != nil {
		return nil, err
	}
	r := &volumeRestore{root: root}
	for _, v := range current {
		if v.Block.Token != "" && slices.ContainsFunc(volumes, func(s VolumeInfo) bool { return s.ID == v.ID }) {
			r.replaced = append(r.replaced, v)
		}
	}
	r.stage = op.stage(root)
	if err := os.Mkdir(r.stage, 0700); err != nil {
		return nil, err
	}
	if err := p.cloneVolumeTree(ctx, name, r.stage, src, volumes, root, current); err != nil {
		return nil, err
	}
	return r, nil
}

// Exchange whole trees so the old disks remain available until SQLite commits.
func (r *volumeRestore) exchange() error {
	if err := unix.Renameat2(unix.AT_FDCWD, r.stage, unix.AT_FDCWD, r.root, unix.RENAME_EXCHANGE); err != nil {
		return err
	}
	r.published = !r.published
	return storage.SyncPath(filepath.Dir(r.root))
}
