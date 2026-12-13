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
)

func (p *Provisioner) backupVolumes(ctx context.Context, name, backupDir string) ([]VolumeInfo, error) {
	root, err := p.volumesDir(name)
	if err != nil {
		return nil, err
	}
	volumes, err := ReadVolumes(root)
	if err != nil || len(volumes) == 0 {
		return nil, err
	}
	// The independent, single-volume rollback slot is local to the VM.
	for i := range volumes {
		volumes[i].Backup = false
	}
	dest := filepath.Join(backupDir, "volumes")
	if err := os.Mkdir(dest, 0770); err != nil {
		return nil, err
	}
	if err := cloneVolumeTree(ctx, dest, root, volumes, "", nil); err != nil {
		return nil, err
	}
	return volumes, nil
}

// Build in a private directory. On restore the snapshot wins by ID, but
// additional disks and all backup slots come from the current VM.
func cloneVolumeTree(ctx context.Context, dest, src string, snapshot []VolumeInfo, live string, current []VolumeInfo) error {
	type source struct {
		VolumeInfo
		root string
	}
	want := make(map[string]source, len(snapshot)+len(current))
	for _, v := range current {
		want[v.ID] = source{v, live}
	}
	for _, v := range snapshot {
		if v.Backup {
			return fmt.Errorf("unexpected backup slot in snapshot for %q", v.ID)
		}
		if old := want[v.ID]; old.Backup {
			if old.SizeBytes != v.SizeBytes {
				return fmt.Errorf("volume %q would invalidate its local backup", v.ID)
			}
			v.Backup = true
		}
		want[v.ID] = source{v, src}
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
		if err := os.Chmod(dir, 0770); err != nil {
			return err
		}
		for _, file := range v.images() {
			root := v.root
			if file == "backup.img" {
				root = live
			}
			path := filepath.Join(dir, file)
			if err := reflinkCloneFile(ctx, filepath.Join(root, id, file), path); err != nil {
				return fmt.Errorf("clone volume %q %s: %w", id, file, err)
			}
			if err := os.Chmod(path, 0660); err != nil {
				return err
			}
			if err := storage.SyncPath(path); err != nil {
				return err
			}
		}
		if v.Attached {
			if err := os.WriteFile(filepath.Join(dir, "attached"), nil, 0600); err != nil {
				return err
			}
		}
		if err := storage.SyncPath(dir); err != nil {
			return err
		}
	}
	got, err := ReadVolumes(dest)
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
	root, stage string
	existed     bool
	published   bool
}

func (p *Provisioner) stageVolumeRestore(ctx context.Context, name, backupDir string, volumes []VolumeInfo) (*volumeRestore, error) {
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
	current, err := ReadVolumes(root)
	if err != nil {
		return nil, err
	}
	_, err = os.Lstat(root)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	r := &volumeRestore{root: root, existed: err == nil}
	r.stage, err = os.MkdirTemp(filepath.Dir(root), ".srv-volumes-*")
	if err != nil {
		return nil, err
	}
	if err := cloneVolumeTree(ctx, r.stage, src, volumes, root, current); err != nil {
		return nil, errors.Join(err, r.cleanup())
	}
	return r, nil
}

// Exchange whole trees so the old disks remain available until SQLite commits.
func (r *volumeRestore) swap(from, to string) error {
	flags := unix.RENAME_NOREPLACE
	if r.existed {
		flags = unix.RENAME_EXCHANGE
	}
	return unix.Renameat2(unix.AT_FDCWD, from, unix.AT_FDCWD, to, uint(flags))
}

func (r *volumeRestore) publish() error {
	if r.stage == "" {
		return nil
	}
	if err := r.swap(r.stage, r.root); err != nil {
		return err
	}
	r.published = true
	return storage.SyncPath(filepath.Dir(r.root))
}

func (r *volumeRestore) rollback() error {
	if !r.published {
		return nil
	}
	if err := r.swap(r.root, r.stage); err != nil {
		stage := r.stage
		r.stage = "" // Never clean up a recovery copy on rollback failure.
		return fmt.Errorf("rollback volumes at %s (stage %s): %w", r.root, stage, err)
	}
	return storage.SyncPath(filepath.Dir(r.root))
}

func (r *volumeRestore) cleanup() error {
	if r.stage == "" {
		return nil
	}
	return os.RemoveAll(r.stage)
}
