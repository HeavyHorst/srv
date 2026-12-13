package provision

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"syscall"

	"srv/internal/format"
	"srv/internal/model"
	"srv/internal/storage"
)

var volumeID = regexp.MustCompile(`^[a-z][a-z0-9-]{0,30}$`)

const maxAttachedVolumes = 8

type VolumeInfo struct {
	ID        string `json:"id"`
	SizeBytes int64  `json:"size_bytes"`
	Attached  bool   `json:"attached"`
	Backup    bool   `json:"backup"`
}

func (v VolumeInfo) images() []string {
	if v.Backup {
		return []string{"data.img", "backup.img"}
	}
	return []string{"data.img"}
}

func (p *Provisioner) volumesDir(name string) (string, error) {
	dir, err := p.instanceDir(name)
	if err != nil {
		return "", err
	}
	root := filepath.Join(dir, "volumes")
	return root, storage.ValidatePath(root)
}

// ReadVolumes rejects unknown contents rather than silently omitting a disk at boot or
// deleting unrelated files along with a volume. ReadDir sorts by ID.
func ReadVolumes(root string) ([]VolumeInfo, error) {
	if err := storage.ValidatePath(root); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(root)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	volumes := make([]VolumeInfo, 0, len(entries))
	for _, entry := range entries {
		v := VolumeInfo{ID: entry.Name()}
		dir := filepath.Join(root, v.ID)
		if !entry.IsDir() || !volumeID.MatchString(v.ID) {
			return nil, fmt.Errorf("unexpected volume entry %q", v.ID)
		}
		files, err := os.ReadDir(dir)
		if err != nil {
			return nil, err
		}
		var backupSize int64
		for _, file := range files {
			path := filepath.Join(dir, file.Name())
			if err := storage.ValidatePath(path); err != nil {
				return nil, err
			}
			info, err := file.Info()
			if err != nil {
				return nil, err
			}
			if !info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Nlink != 1 {
				return nil, fmt.Errorf("expected private regular volume file: %s", path)
			}
			switch file.Name() {
			case "data.img":
				v.SizeBytes = info.Size()
			case "backup.img":
				v.Backup, backupSize = true, info.Size()
			case "attached":
				v.Attached = true
			default:
				return nil, fmt.Errorf("unexpected volume file: %s", path)
			}
		}
		if v.SizeBytes == 0 || v.SizeBytes%512 != 0 || (v.Backup && backupSize != v.SizeBytes) {
			return nil, fmt.Errorf("missing or inconsistent volume image for %q", v.ID)
		}
		volumes = append(volumes, v)
	}
	return volumes, nil
}

func (p *Provisioner) ListVolumes(name string) ([]VolumeInfo, error) {
	root, err := p.volumesDir(name)
	if err != nil {
		return nil, err
	}
	return ReadVolumes(root)
}

func (p *Provisioner) AttachedVolumes(name string) ([]string, error) {
	volumes, err := p.ListVolumes(name)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, v := range volumes {
		if v.Attached {
			ids = append(ids, v.ID)
		}
	}
	if len(ids) > maxAttachedVolumes {
		return nil, errors.New("more than eight volumes attached")
	}
	return ids, nil
}

func (p *Provisioner) CheckNoVolumes(name string) error {
	volumes, err := p.ListVolumes(name)
	if err != nil {
		return err
	}
	if len(volumes) != 0 {
		return fmt.Errorf("instance %q still owns data volumes (including detached volumes); see volume list %s", name, name)
	}
	return nil
}

func (p *Provisioner) volumeFence(ctx context.Context, name string) error {
	inst, err := p.store.GetInstance(ctx, name)
	if err != nil {
		return err
	}
	if inst.KindName() != model.KindVM || inst.State != model.StateStopped || inst.FirecrackerPID != 0 {
		return errors.New("volume changes require a stopped VM")
	}
	if err := p.migrationFence(ctx, name); err != nil {
		return err
	}
	if err := p.ramStateFence(name); err != nil {
		return err
	}
	dir, err := p.instanceDir(name)
	if err != nil {
		return err
	}
	if err := absentPath(filepath.Join(dir, "disk-migration.json")); err != nil {
		return fmt.Errorf("disk migration recovery required: %w", err)
	}
	proof, ok := p.vmRunner.(interface {
		VerifyInstanceIdle(context.Context, string) error
	})
	if !ok {
		return errors.New("volume changes require idle-runtime proof")
	}
	if err := proof.VerifyInstanceIdle(ctx, name); err != nil {
		return err
	}
	return p.coldDiskFence(ctx, inst, false)
}

// ChangeVolume runs under the caller's instance lifecycle lock and command gate.
func (p *Provisioner) ChangeVolume(ctx context.Context, name, action, id string, size int64) error {
	if !volumeID.MatchString(id) {
		return fmt.Errorf("invalid volume ID %q: expected %s", id, volumeID)
	}
	root, err := p.volumesDir(name)
	if err != nil {
		return err
	}
	if err := p.volumeFence(ctx, name); err != nil {
		return err
	}
	volumes, err := ReadVolumes(root)
	if err != nil {
		return err
	}
	var current VolumeInfo
	attached := 0
	for _, v := range volumes {
		if v.ID == id {
			current = v
		}
		if v.Attached {
			attached++
		}
	}
	if action == "create" && current.ID != "" {
		return fmt.Errorf("volume %q already exists", id)
	}
	if action != "create" && current.ID == "" {
		return fmt.Errorf("volume %q does not exist", id)
	}
	if (action == "create" || action == "attach" && !current.Attached) && attached >= maxAttachedVolumes {
		return errors.New("at most eight volumes may be attached")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	dir := filepath.Join(root, id)
	marker := filepath.Join(dir, "attached")
	switch action {
	case "create":
		ctx, release, err := storage.AcquirePayload(ctx, p.cfg.DataDirAbs())
		if err != nil {
			return err
		}
		defer release()
		if err := p.ensureHostDiskCapacity(ctx, name, 0); err != nil {
			return err
		}
		return createVolume(ctx, dir, size)
	case "attach":
		if !current.Attached {
			if err := os.WriteFile(marker, nil, 0600); err != nil {
				return err
			}
		}
	case "detach":
		if current.Attached {
			if err := os.Remove(marker); err != nil {
				return err
			}
		}
	case "backup", "restore":
		src, dst := filepath.Join(dir, "data.img"), filepath.Join(dir, "backup.img")
		if action == "restore" {
			if !current.Backup {
				return errors.New("no volume backup available")
			}
			src, dst = dst, src
		}
		stage, err := prepareStagedRestoreFile(ctx, src, dst, 0660)
		if err != nil {
			return err
		}
		defer os.Remove(stage.tmp)
		info, err := os.Lstat(stage.tmp)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || info.Size() != current.SizeBytes {
			return errors.New("incomplete volume clone; destination unchanged")
		}
		if err := storage.SyncPath(stage.tmp); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := os.Rename(stage.tmp, dst); err != nil {
			return err
		}
	case "delete":
		if current.Attached {
			return errors.New("detach the volume before deleting it")
		}
		// Unpublish both images together. Never leave a partially deleted
		// directory masquerading as an intact volume.
		trash := filepath.Join(root, ".delete-"+id)
		if err := os.Rename(dir, trash); err != nil {
			return err
		}
		if err := storage.SyncPath(root); err != nil {
			return fmt.Errorf("volume moved to %s; cleanup pending: %w", trash, err)
		}
		if err := os.RemoveAll(trash); err != nil {
			return err
		}
		dir = root
	default:
		return fmt.Errorf("unknown volume action %q", action)
	}
	if err := storage.SyncPath(dir); err != nil {
		return fmt.Errorf("volume %s applied but sync failed: %w", action, err)
	}
	return nil
}

func createVolume(ctx context.Context, dir string, size int64) error {
	if size < 16*format.MiB || size%512 != 0 {
		return errors.New("volume size must be at least 16 MiB and a multiple of 512 bytes")
	}
	root := filepath.Dir(dir)
	if err := os.Mkdir(root, 0770); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	if err := os.Chmod(root, 0770); err != nil {
		return err
	}
	if err := storage.SyncPath(filepath.Dir(root)); err != nil {
		return err
	}
	stage, err := os.MkdirTemp(root, ".create-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	if err := os.Chmod(stage, 0770); err != nil {
		return err
	}
	image := filepath.Join(stage, "data.img")
	f, err := os.OpenFile(image, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0660)
	if err != nil {
		return err
	}
	if err := errors.Join(f.Truncate(size), f.Chmod(0660), f.Close()); err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, "mkfs.ext4", "-q", "-F", image)
	storage.InheritLocks(ctx, cmd)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("format volume: %w: %s", err, out)
	}
	if err := storage.SyncPath(image); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(stage, "attached"), nil, 0600); err != nil {
		return err
	}
	if err := storage.SyncPath(stage); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.Rename(stage, dir); err != nil {
		return err
	}
	if err := storage.SyncPath(root); err != nil {
		return fmt.Errorf("volume created but sync failed: %w", err)
	}
	return nil
}
