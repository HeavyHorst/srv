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

func (p *Provisioner) backupVolumes(ctx context.Context, m *backupManifest, backupDir string) (func() error, error) {
	name := m.Instance.Name
	root, err := p.volumesDir(name)
	if err != nil {
		return nil, err
	}
	volumes, err := p.backupSources(ctx, name, root)
	if err != nil {
		return nil, err
	}
	requests := snapshotRequests(m.Instance, volumes)
	for _, v := range volumes {
		if v.Block.Storage != "" {
			m.ManagedVolumes = append(m.ManagedVolumes, v.ID)
		}
	}
	if len(requests) > 0 || slices.ContainsFunc(volumes, func(v VolumeInfo) bool { return v.Block.Token != "" }) {
		var release func()
		ctx, release, err = p.acquirePayload(ctx, nil)
		if err != nil {
			return nil, err
		}
		defer release()
	}
	var confirm func() error
	if len(requests) > 0 {
		confirm, err = p.captureLocalLVs(ctx, m, backupDir, requests)
		if err != nil {
			return nil, err
		}
	}
	if len(volumes) > 0 {
		dest := filepath.Join(backupDir, "volumes")
		stage := dest
		if slices.ContainsFunc(volumes, snapshotLV) {
			stage += ".work"
		} else if err := os.Mkdir(stage, 0770); err != nil {
			return nil, err
		}
		if err := p.cloneVolumeTree(ctx, name, stage, root, volumes, "", nil); err != nil {
			return nil, err
		}
		if stage != dest {
			if err := m.sealTree(ctx, dest); err != nil {
				return nil, err
			}
		}
		m.Volumes, err = ReadVolumes(dest)
	}
	return confirm, err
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
		case snapshotLV(v.capture):
			err = os.Rename(filepath.Join(dest, ".lv-"+id), path)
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

func (p *Provisioner) stageVolumeRestore(ctx context.Context, name, backupDir string, manifest backupManifest, targets map[string]string, op blockOperation) (*volumeRestore, error) {
	volumes := manifest.Volumes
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
	for _, id := range manifest.ManagedVolumes {
		if targets[id] == "" && !slices.ContainsFunc(current, func(v VolumeInfo) bool { return v.ID == id && v.Block.Device == "" }) {
			return nil, fmt.Errorf("volume %q has no storage mapping; specify --volume-storage %s=POOL or %s=btrfs", id, id, id)
		}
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
