package provision

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"

	"github.com/google/uuid"
	"srv/internal/format"
	"srv/internal/model"
	"srv/internal/storage"
	"srv/internal/vmrunner"
)

var volumeID = model.VolumeID

const maxAttachedVolumes = 8

type VolumeInfo struct {
	ID           string               `json:"id"`
	SizeBytes    int64                `json:"size_bytes"`
	Attached     bool                 `json:"attached"`
	Backup       bool                 `json:"backup"`
	BackupPolicy string               `json:"backup_policy,omitempty"`
	Block        vmrunner.BlockVolume `json:"-"`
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
	return readVolumes(root, false)
}

// Only the live inventory may contain host bindings. A restored tree must
// always be self-contained, even when restored on the original host.
func readVolumes(root string, live bool) ([]VolumeInfo, error) {
	return readInventory(root, live, false)
}

func readInventory(root string, live, pendingRestore bool) ([]VolumeInfo, error) {
	if err := storage.ValidatePath(root); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(root)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	volumes := make([]VolumeInfo, 0, len(entries))
	for _, entry := range entries {
		if pendingRestore && entry.Name() == blockMarker {
			continue
		}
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
		var image, mirror bool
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
			case ".backup-mirror":
				mirror = true
			case "backup-policy":
				if !live || info.Size() == 0 || info.Size() > 16 {
					return nil, fmt.Errorf("invalid backup policy file: %s", path)
				}
				data, err := os.ReadFile(path)
				if err != nil {
					return nil, err
				}
				v.BackupPolicy = string(data)
			case "data.img":
				image = true
				v.SizeBytes = info.Size()
			case "device.json":
				if !live || info.Size() > 4096 {
					return nil, fmt.Errorf("unexpected block binding: %s", path)
				}
				data, err := os.ReadFile(path)
				if err != nil {
					return nil, err
				}
				if err := json.Unmarshal(data, &v.Block); err != nil || v.Block.Token == "" || (v.Block.Device == "") == (v.Block.Storage == "") {
					return nil, fmt.Errorf("invalid block binding: %s", path)
				}
				v.SizeBytes = v.Block.SizeBytes
			case "backup.img":
				v.Backup, backupSize = true, info.Size()
			case "attached":
				v.Attached = true
			default:
				return nil, fmt.Errorf("unexpected volume file: %s", path)
			}
		}
		if image == (v.Block.Token != "") || v.SizeBytes <= 0 || v.SizeBytes%512 != 0 || (v.Backup && backupSize != v.SizeBytes) {
			return nil, fmt.Errorf("missing or inconsistent volume image for %q", v.ID)
		}
		if mirror && v.Block.Token == "" || !validBackupPolicy(v.BackupPolicy, v.Block.Device) {
			return nil, fmt.Errorf("invalid backup metadata for %q", v.ID)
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
	return readVolumes(root, true)
}

func (p *Provisioner) AttachedVolumes(name string) ([]string, error) {
	volumes, err := p.ListVolumes(name)
	if err != nil {
		return nil, err
	}
	return attachedVolumeIDs(volumes)
}

func attachedVolumeIDs(volumes []VolumeInfo) ([]string, error) {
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
	if inst.RootFSMove != "" {
		return rootPending(inst)
	}
	return p.offlineStorageFence(ctx, inst, false)
}

func (p *Provisioner) offlineStorageFence(ctx context.Context, inst model.Instance, movingRoot bool) error {
	name := inst.Name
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
	if err := p.coldDiskFence(ctx, inst, movingRoot); err != nil {
		return err
	}
	// Even a failed change or journal replay can publish a different disk
	// set without changing UpdatedAt. Revoke before any filesystem writes.
	return p.store.RevokeMigrationStart(ctx, inst.ID)
}

// ChangeVolume runs under the caller's instance lifecycle lock and command gate.
func (p *Provisioner) ChangeVolume(ctx context.Context, name, action, id string, size int64, options ...VolumeOptions) error {
	var opts VolumeOptions
	if len(options) > 0 {
		opts = options[0]
	}
	if opts.BackupPolicy == "default" {
		opts.BackupPolicy = ""
	}
	if !validBackupPolicy(opts.BackupPolicy, opts.Device) || opts.BackupPolicy != "" && action != "policy" && action != "create" && opts.Device == "" {
		return errors.New("expected snapshot (images or LVM), offline, exclude or default backup policy")
	}
	if opts.Device != "" {
		if action != "attach" || opts.Storage != "" || opts.FS != "" || size != 0 {
			return errors.New("raw devices can only be attached without formatting or sizing")
		}
		action = "claim"
	} else if action == "claim" || action != "create" && (opts.FS != "" || opts.Storage != "") {
		return errors.New("invalid volume options")
	}
	if action == "create" {
		if opts.FS == "" {
			opts.FS = "ext4"
		}
		if opts.FS != "ext4" && opts.FS != "xfs" {
			return errors.New("expected ext4 or xfs")
		}
		if size < 16*format.MiB || size%512 != 0 {
			return errors.New("volume size must be at least 16 MiB and a multiple of 512 bytes")
		}
	}
	if !volumeID.MatchString(id) {
		return fmt.Errorf("invalid volume ID %q: expected %s", id, volumeID)
	}
	root, err := p.volumesDir(name)
	if err != nil {
		return err
	}
	// A native LVM snapshot never changes the running guest's attachment.
	// Keep the idle fence for all other operations, including recovery.
	if action == "backup" {
		inst, err := p.requireBackupVM(ctx, name)
		if err != nil {
			return err
		}
		if inst.State == model.StateReady && inst.FirecrackerPID > 0 {
			if err := p.migrationFence(ctx, name); err != nil {
				return err
			}
			volumes, err := readVolumes(root, true)
			if err != nil {
				return err
			}
			for _, v := range volumes {
				if v.ID == id && v.Block.Storage != "" && !v.NeedsOfflineBackup() {
					if err := p.store.RevokeMigrationStart(ctx, inst.ID); err != nil {
						return err
					}
					return p.backupBlockSlot(ctx, name, filepath.Join(root, id), v)
				}
			}
		}
	}
	if err := p.volumeFence(ctx, name); err != nil {
		return err
	}
	req := vmrunner.BlockRequest{Name: name, ID: id, Action: action, Storage: opts.Storage, Device: opts.Device, FS: opts.FS, SizeBytes: size}
	if pending, err := readBlockOperation(root, name); err != nil {
		return err
	} else if pending != nil {
		if (action == "create" || action == "claim") && pending.BackupPolicy != opts.BackupPolicy {
			return errors.New("retry with the original backup policy")
		}
		if done, err := p.recoverBlock(ctx, root, *pending, req); done || err != nil {
			return err
		}
	}
	volumes, err := readVolumes(root, true)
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
	creating := action == "create" || action == "claim"
	if creating && current.ID != "" {
		return fmt.Errorf("volume %q already exists", id)
	}
	if !creating && current.ID == "" {
		return fmt.Errorf("volume %q does not exist", id)
	}
	if (creating || action == "attach" && !current.Attached) && attached >= maxAttachedVolumes {
		return errors.New("at most eight volumes may be attached")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	dir := filepath.Join(root, id)
	marker := filepath.Join(dir, "attached")
	switch action {
	case "create", "claim":
		if opts.Storage == "" && opts.Device == "" {
			var release func()
			ctx, release, err = p.acquirePayload(ctx, nil)
			if err != nil {
				return err
			}
			defer release()
			if err := p.checkDiskBudget(0); err != nil {
				return err
			}
		}
		return p.createVolume(ctx, dir, req, opts.BackupPolicy)
	case "policy":
		if !validBackupPolicy(opts.BackupPolicy, current.Block.Device) {
			return errors.New("RAW volumes require offline or exclude backup policy")
		}
		return writeVolumePolicy(dir, opts.BackupPolicy)
	case "grow":
		if current.Block.Storage == "" || current.Backup || size <= current.SizeBytes || size%512 != 0 {
			return errors.New("grow requires an LVM volume without a backup slot and a larger sector-aligned size")
		}
		req.Block, req.OperationID = current.Block, uuid.NewString()
		op := blockOperation{Request: req}
		if err := op.save(root); err != nil {
			return err
		}
		return p.finishGrow(ctx, root, op)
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
		if current.Block.Token != "" {
			if action == "restore" {
				return p.restoreBlock(ctx, name, dir, current)
			}
			return p.backupBlockSlot(ctx, name, dir, current)
		}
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
		if err := checkImageSize(stage.tmp, current.SizeBytes); err != nil {
			return err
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
		if current.Block.Token != "" {
			return p.deleteBlock(ctx, root, name, current)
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

func initVolumeStage(dir string, attached bool, policy string) error {
	if err := os.Chmod(dir, 0770); err != nil {
		return err
	}
	if attached {
		if err := os.WriteFile(filepath.Join(dir, "attached"), nil, 0600); err != nil {
			return err
		}
	}
	return writeVolumePolicy(dir, policy)
}

func (p *Provisioner) createVolume(ctx context.Context, dir string, req vmrunner.BlockRequest, policy string) error {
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
	if req.Storage != "" || req.Device != "" {
		req.OperationID = uuid.NewString()
		op := blockOperation{Request: req, BackupPolicy: policy}
		if err := op.save(root); err != nil {
			return err
		}
		return p.finishCreate(ctx, root, op, false)
	}
	stage, err := os.MkdirTemp(root, ".create-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	if err := initVolumeStage(stage, true, policy); err != nil {
		return err
	}
	if err := formatVolumeImage(ctx, stage, req.SizeBytes, req.FS); err != nil {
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

func formatVolumeImage(ctx context.Context, stage string, size int64, fs string) error {
	image := filepath.Join(stage, "data.img")
	f, err := os.OpenFile(image, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0660)
	if err != nil {
		return err
	}
	if err := errors.Join(f.Truncate(size), f.Chmod(0660), f.Close()); err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, "mkfs.ext4", "-q", "-F", image)
	if fs == "xfs" {
		cmd = exec.CommandContext(ctx, "mkfs.xfs", "-q", "-f", image)
	}
	storage.InheritLocks(ctx, cmd)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("format volume: %w: %s", err, out)
	}
	if err := storage.SyncPath(image); err != nil {
		return err
	}
	return storage.SyncPath(stage)
}
