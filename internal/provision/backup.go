package provision

import (
	"archive/tar"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/klauspost/compress/zstd"
	"golang.org/x/sys/unix"

	"srv/internal/format"
	"srv/internal/model"
	"srv/internal/offsite"
	"srv/internal/storage"
	"srv/internal/transfer"
	"srv/internal/vmrunner"
)

const (
	backupManifestVersion   = 1
	volumeBackupVersion     = 2
	indexedBackupVersion    = 3
	portableManifestVersion = 2
	nativeBlockVersion      = 7
	managedRootVersion      = 8
	packedNativeVersion     = 9
	indexedNativeVersion    = 10
	portableManifestMaxSize = 1 << 20
	portableLogMaxSize      = 256 << 20
	backupManifestName      = "manifest.json"
	backupStageName         = ".pending"
	backupRootFSName        = "rootfs.img"
	backupSerialLogName     = "serial.log"
	backupFirecrackerName   = "firecracker.log"
)

type BackupInfo struct {
	Volumes           []VolumeInfo
	ID                string
	Name              string
	CreatedAt         time.Time
	Path              string
	RootFSSizeBytes   int64
	VCPUCount         int64
	MemoryMiB         int64
	HasSerialLog      bool
	HasFirecrackerLog bool
}

type PortableArtifactInfo struct {
	ManagedRoot       bool
	CreatedByUser     string
	MemoryMode        string
	Name              string
	MigrationToken    string
	ExportedAt        time.Time
	RootFSSizeBytes   int64
	VCPUCount         int64
	MemoryMiB         int64
	HasSerialLog      bool
	HasFirecrackerLog bool
}

type ImportProgress struct {
	Name           string
	CompletedBytes int64
	TotalBytes     int64
}

type backupManifest struct {
	Index          *backupIndex `json:"index,omitempty"`
	deltas         map[string]*backupDelta
	Pools          []string          `json:"pools,omitempty"`
	ManagedVolumes []string          `json:"managed_volumes,omitempty"`
	Generation     string            `json:"generation,omitempty"`
	Trees          map[string]string `json:"trees,omitempty"`
	Version        int               `json:"version"`
	ID             string            `json:"id"`
	CreatedAt      time.Time         `json:"created_at"`
	Instance       model.Instance    `json:"instance"`
	Files          backupFiles       `json:"files"`
	Volumes        []VolumeInfo      `json:"volumes,omitempty"`
}

type backupFiles struct {
	RootFS         string `json:"rootfs"`
	SerialLog      string `json:"serial_log,omitempty"`
	FirecrackerLog string `json:"firecracker_log,omitempty"`
}

type portableManifest struct {
	ManagedRoot    bool                    `json:"managed_root,omitempty"`
	Volumes        []VolumeInfo            `json:"volumes,omitempty"`
	Version        int                     `json:"version"`
	MigrationToken string                  `json:"migration_token,omitempty"`
	BackupSeriesID string                  `json:"backup_series_id,omitempty"`
	OffsiteBinding string                  `json:"offsite_binding,omitempty"`
	ReleaseKey     string                  `json:"release_key,omitempty"`
	ExportedAt     time.Time               `json:"exported_at"`
	Instance       portableInstance        `json:"instance"`
	Files          backupFiles             `json:"files"`
	NativeDisk     *vmrunner.MigrationDisk `json:"native_disk,omitempty"`
	NativeBlocks   map[string]bool         `json:"native_blocks,omitempty"`
}

type portableInstance struct {
	Kind            string    `json:"kind,omitempty"`
	GuestNetwork    string    `json:"guest_network,omitempty"`
	MemoryMode      string    `json:"memory_mode,omitempty"`
	ID              string    `json:"id,omitempty"`
	Name            string    `json:"name"`
	Image           string    `json:"image,omitempty"`
	CreatedAt       time.Time `json:"created_at"`
	CreatedByUser   string    `json:"created_by_user,omitempty"`
	CreatedByNode   string    `json:"created_by_node,omitempty"`
	VCPUCount       int64     `json:"vcpu_count"`
	MemoryMiB       int64     `json:"memory_mib"`
	RootFSSizeBytes int64     `json:"rootfs_size_bytes"`
	TailscaleName   string    `json:"tailscale_name,omitempty"`
	TailscaleIP     string    `json:"tailscale_ip,omitempty"`
}

type stagedRestoreFile struct {
	dest string
	tmp  string
}

type stagedFiles []stagedRestoreFile

func (files *stagedFiles) cleanup() {
	for _, file := range *files {
		_ = os.Remove(file.tmp)
	}
}

type replacedRestoreFile struct {
	dest     string
	original string
	hadFile  bool
}

func (p *Provisioner) backupLayout(ctx context.Context, inst *model.Instance) (bool, error) {
	if inst.RootFSBinding.Managed() {
		return false, nil
	}
	if inst.RootFSPath == filepath.Join(p.cfg.InstancesDir(), inst.Name, backupRootFSName) {
		return true, storage.ValidatePath(inst.RootFSPath)
	}
	return false, p.ensureDiskLayout(ctx, inst)
}

func (p *Provisioner) CreateBackup(ctx context.Context, name string) (BackupInfo, error) {
	if _, err := p.requireBackupVM(ctx, name); err != nil {
		return BackupInfo{}, err
	}
	inst, err := p.requireExistingInstance(ctx, name)
	if err != nil {
		return BackupInfo{}, err
	}
	legacy, err := p.backupLayout(ctx, &inst)
	if err != nil {
		return BackupInfo{}, err
	}
	if inst.FirecrackerPID > 0 && p.log != nil {
		p.log.Warn("creating crash-consistent backup of running VM; stop the VM first for a fully safe backup", "name", name, "pid", inst.FirecrackerPID)
	}

	createdAt := time.Now().UTC()
	backupID := createdAt.Format("20060102T150405.000000000Z")
	final, err := p.backupDir(name, backupID)
	if err != nil {
		return BackupInfo{}, err
	}
	// The instance lock makes any previous unpublished generation abandoned.
	backupDir := filepath.Join(filepath.Dir(final), backupStageName)
	if err := storage.ValidatePath(backupDir); err != nil {
		return BackupInfo{}, err
	}
	if err := removePathAll(backupDir); err != nil {
		return BackupInfo{}, err
	}
	if err := p.checkDiskBudget(0); err != nil {
		return BackupInfo{}, err
	}
	if err := os.MkdirAll(filepath.Dir(backupDir), 0o770); err != nil {
		return BackupInfo{}, fmt.Errorf("create backups directory: %w", err)
	}
	if err := os.Mkdir(backupDir, 0o770); err != nil {
		return BackupInfo{}, fmt.Errorf("create backup directory %s: %w", backupDir, err)
	}

	cleanup := true
	defer func() {
		if cleanup {
			_ = removePathAll(backupDir)
		}
	}()

	manifest := backupManifest{
		Version:   indexedBackupVersion,
		ID:        backupID,
		CreatedAt: createdAt,
		Instance:  inst,
		Trees:     make(map[string]string),
		Files: backupFiles{
			RootFS: filepath.Join("disk", backupRootFSName),
		},
	}
	sourceDisk := filepath.Dir(inst.RootFSPath)
	if legacy {
		// A live legacy guest cannot be migrated. Keep its source untouched,
		// capture a crash-consistent reflink into a visible backup-owned stage,
		// and publish the same readonly disk layout as modern backups.
		sourceDisk = filepath.Join(backupDir, "writable")
		if err := storage.CreateSubvolume(ctx, sourceDisk); err != nil {
			return BackupInfo{}, err
		}
		image := filepath.Join(sourceDisk, "rootfs.img")
		if err := p.cloneRootFS(ctx, inst.RootFSPath, image); err != nil {
			return BackupInfo{}, err
		}
		if err := storage.SyncPath(image); err != nil {
			return BackupInfo{}, err
		}
	}
	if !inst.RootFSBinding.Managed() {
		if err := storage.SnapshotSubvolume(ctx, sourceDisk, filepath.Join(backupDir, "disk"), true); err != nil {
			return BackupInfo{}, fmt.Errorf("backup rootfs for %q: %w", name, err)
		}
	}
	if legacy {
		if err := removePathAll(sourceDisk); err != nil {
			return BackupInfo{}, err
		}
	}
	// Generation is assigned before streaming. Even on a lost confirmation
	// reply, abandoning pending slots cannot remove a confirmed parent.
	confirmed := false
	defer func() {
		if !confirmed && manifest.Generation != "" {
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer cancel()
			if err := p.releaseLocalLVs(cleanupCtx, manifest, false); err != nil && p.log != nil {
				p.log.Warn("abandon incremental backup", "name", name, "err", err)
			}
		}
	}()
	confirm, err := p.backupVolumes(ctx, &manifest, backupDir)
	if err != nil {
		return BackupInfo{}, fmt.Errorf("backup volumes for %q: %w", name, err)
	}
	if manifest.Generation == "" {
		manifest.Generation = uuid.NewString()
	}
	if err := manifest.buildBackupIndex(ctx, backupDir); err != nil {
		return BackupInfo{}, fmt.Errorf("index backup for %q: %w", name, err)
	}

	serialCopied, err := cloneBackupFileIfPresent(ctx, inst.SerialLogPath, filepath.Join(backupDir, backupSerialLogName))
	if err != nil {
		return BackupInfo{}, fmt.Errorf("backup serial log for %q: %w", name, err)
	}
	if serialCopied {
		manifest.Files.SerialLog = backupSerialLogName
	}
	fcCopied, err := cloneBackupFileIfPresent(ctx, inst.LogPath, filepath.Join(backupDir, backupFirecrackerName))
	if err != nil {
		return BackupInfo{}, fmt.Errorf("backup firecracker log for %q: %w", name, err)
	}
	if fcCopied {
		manifest.Files.FirecrackerLog = backupFirecrackerName
	}

	payload, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return BackupInfo{}, fmt.Errorf("marshal backup manifest: %w", err)
	}
	for _, file := range []string{manifest.Files.SerialLog, manifest.Files.FirecrackerLog} {
		if file != "" {
			if err := storage.SyncPath(filepath.Join(backupDir, file)); err != nil {
				return BackupInfo{}, err
			}
		}
	}
	// The entire directory is still private until the rename below.
	f, err := os.OpenFile(filepath.Join(backupDir, backupManifestName), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0640)
	if err != nil {
		return BackupInfo{}, err
	}
	_, err = f.Write(payload)
	if err := errors.Join(err, f.Chmod(0640), f.Sync(), f.Close(), storage.SyncPath(backupDir)); err != nil {
		return BackupInfo{}, fmt.Errorf("write backup manifest: %w", err)
	}

	if err := manifest.checkParentAge(time.Now()); err != nil {
		return BackupInfo{}, err
	}
	if err := os.Rename(backupDir, final); err != nil {
		return BackupInfo{}, err
	}
	backupDir = final
	cleanup = false
	if err := storage.SyncPath(filepath.Dir(backupDir)); err != nil {
		return BackupInfo{}, err
	}
	if confirm != nil {
		if err := confirm(); err == nil {
			confirmed = true
		} else if p.log != nil {
			p.log.Warn("backup published; incremental reference not confirmed", "name", name, "err", err)
		}
	}
	info := backupInfoFromManifest(backupDir, manifest)
	p.recordEvent(inst.ID, "backup", "instance backup created", map[string]any{"backup_id": info.ID, "path": info.Path})
	return info, nil
}

func (p *Provisioner) ListBackups(ctx context.Context, name string) ([]BackupInfo, error) {
	if _, err := p.requireBackupVM(ctx, name); err != nil {
		return nil, err
	}
	instanceBackupsDir, err := p.instanceBackupsDir(name)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(instanceBackupsDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("list backups for %q: %w", name, err)
	}

	backups := make([]BackupInfo, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() || entry.Name() == backupStageName {
			continue
		}
		manifest, backupDir, err := p.readBackupManifest(name, entry.Name())
		if err != nil {
			if p.log != nil {
				p.log.Warn("skip unreadable backup manifest", "name", name, "backup_id", entry.Name(), "err", err)
			}
			continue
		}
		backups = append(backups, backupInfoFromManifest(backupDir, manifest))
	}

	sort.Slice(backups, func(i, j int) bool {
		if backups[i].CreatedAt.Equal(backups[j].CreatedAt) {
			return backups[i].ID > backups[j].ID
		}
		return backups[i].CreatedAt.After(backups[j].CreatedAt)
	})
	return backups, nil
}

func (p *Provisioner) DeleteBackup(ctx context.Context, name, backupID string) (BackupInfo, error) {
	if err := p.store.CheckHAFence(ctx, name); err != nil {
		return BackupInfo{}, err
	}
	inst, err := p.requireBackupVM(ctx, name)
	if err != nil {
		return BackupInfo{}, err
	}
	if inst.State == model.StateDeleted {
		return BackupInfo{}, fmt.Errorf("instance %q is deleted", name)
	}

	manifest, backupDir, err := p.readBackupManifest(name, backupID)
	if err != nil {
		return BackupInfo{}, err
	}
	if manifest.Instance.Name != name {
		return BackupInfo{}, fmt.Errorf("backup %q belongs to instance %q, not %q", backupID, manifest.Instance.Name, name)
	}
	if manifest.ID != backupID {
		return BackupInfo{}, fmt.Errorf("backup directory %q contains manifest for backup %q", backupID, manifest.ID)
	}

	root, err := p.volumesDir(name)
	if err != nil {
		return BackupInfo{}, err
	}
	if op, err := readBlockOperation(root, name); err != nil {
		return BackupInfo{}, err
	} else if op != nil && op.Request.Action == "restore-vm" && op.Request.ID == backupID {
		return BackupInfo{}, errors.New("backup is needed by a pending VM restore")
	}
	// Retire before unlinking so a failed or lost reply leaves the manifest
	// available for a retry. If unlink fails, the next capture just reads more.
	if err := p.releaseLocalLVs(ctx, manifest, true); err != nil {
		return BackupInfo{}, fmt.Errorf("retire backup %q for %q: %w", backupID, name, err)
	}
	info := backupInfoFromManifest(backupDir, manifest)
	if err := removePathAll(backupDir); err != nil {
		return BackupInfo{}, fmt.Errorf("delete backup %q for %q: %w", backupID, name, err)
	}
	p.recordEvent(inst.ID, "backup", "instance backup deleted", map[string]any{"backup_id": info.ID, "path": info.Path})
	return info, nil
}

func (p *Provisioner) RestoreBackup(ctx context.Context, name, backupID string) (model.Instance, BackupInfo, error) {
	return p.RestoreBackupWithTargets(ctx, name, backupID, nil)
}

func (p *Provisioner) RestoreBackupWithTargets(ctx context.Context, name, backupID string, targets map[string]string) (model.Instance, BackupInfo, error) {
	ctx = transfer.WithPriority(ctx, transfer.Restore)
	data := make(map[string]string)
	for id, target := range targets {
		if id != "@rootfs" {
			data[id] = target
		} else if !validName.MatchString(target) {
			return model.Instance{}, BackupInfo{}, errors.New("expected a root storage pool or btrfs")
		}
	}
	if _, err := ValidateVolumeTargets(data); err != nil {
		return model.Instance{}, BackupInfo{}, err
	}
	inst, info, err := p.restoreImages(ctx, name, backupID, targets)
	// Only an explicitly confirmed RAW target is written in place, after
	// committing the recoverable image. Never replay RAW writes at startup.
	for id, target := range data {
		if _, device := splitVolumeTarget(target); device == "" {
			delete(data, id)
		}
	}
	if err == nil && len(data) > 0 {
		if e := p.ApplyVolumeTargets(ctx, name, data); e != nil {
			err = fmt.Errorf("VM restored and stopped; finish storage placement with volume move: %w", e)
		}
	}
	return inst, info, err
}

func (p *Provisioner) restoreImages(ctx context.Context, name, backupID string, targets map[string]string) (model.Instance, BackupInfo, error) {
	if _, err := p.requireBackupVM(ctx, name); err != nil {
		return model.Instance{}, BackupInfo{}, err
	}
	if err := p.checkDiskBudget(0); err != nil {
		return model.Instance{}, BackupInfo{}, err
	}
	if err := p.migrationFence(ctx, name); err != nil {
		return model.Instance{}, BackupInfo{}, err
	}
	inst, err := p.requireStoppedInstance(ctx, name)
	if err != nil {
		return model.Instance{}, BackupInfo{}, err
	}
	manifest, backupDir, err := p.readBackupManifest(name, backupID)
	if err != nil {
		return model.Instance{}, BackupInfo{}, err
	}
	if manifest.Instance.Name != name {
		return model.Instance{}, BackupInfo{}, fmt.Errorf("backup %q belongs to instance %q, not %q", backupID, manifest.Instance.Name, name)
	}
	if manifest.Instance.ID != inst.ID {
		return model.Instance{}, BackupInfo{}, fmt.Errorf("backup %q belongs to a different instance record for %q; restoring onto a recreated VM is not supported", backupID, name)
	}
	if manifest.ID != backupID {
		return model.Instance{}, BackupInfo{}, fmt.Errorf("backup directory %q contains manifest for backup %q", backupID, manifest.ID)
	}
	if manifest.Version == indexedBackupVersion {
		if err := p.verifyBackup(ctx, manifest, backupDir); err != nil {
			return model.Instance{}, BackupInfo{}, err
		}
	}
	if err := p.store.RevokeMigrationStart(ctx, inst.ID); err != nil {
		return model.Instance{}, BackupInfo{}, err
	}
	for id := range targets {
		if id != "@rootfs" && !slices.ContainsFunc(manifest.Volumes, func(v VolumeInfo) bool { return v.ID == id }) {
			return model.Instance{}, BackupInfo{}, fmt.Errorf("volume %q is not in backup %q", id, backupID)
		}
	}
	root, err := p.volumesDir(name)
	if err != nil {
		return model.Instance{}, BackupInfo{}, err
	}
	if op, err := readBlockOperation(root, name); err != nil {
		return model.Instance{}, BackupInfo{}, err
	} else if op != nil {
		if err := p.volumeFence(ctx, name); err != nil {
			return model.Instance{}, BackupInfo{}, err
		}
		if done, err := p.recoverBlock(ctx, root, *op, vmrunner.BlockRequest{Action: "restore-vm", ID: backupID}); done || err != nil {
			if err == nil {
				// This retry only completed cleanup. Never report success for
				// a different placement or silently replay the backup.
				for id, target := range targets {
					pool, _ := splitVolumeTarget(target)
					var actual string
					if id == "@rootfs" {
						actual = inst.RootFSBinding.Pool
					} else if op.Restore != nil {
						actual = op.Restore.Allocations[id].Storage
					}
					if pool != actual {
						err = fmt.Errorf("previous restore already committed with different storage for %s", id)
						break
					}
				}
			}
			return inst, backupInfoFromManifest(backupDir, manifest), err
		}
	}
	op := blockOperation{Request: vmrunner.BlockRequest{Action: "restore-vm", Name: name, ID: backupID, OperationID: uuid.NewString()}}
	if err := p.planRestoreRoot(ctx, &inst, &op, manifest.Instance.RootFSSizeBytes, targets["@rootfs"]); err != nil {
		return model.Instance{}, BackupInfo{}, err
	}
	type restoreFile struct {
		backupPath string
		dest       string
		label      string
	}
	files := []restoreFile{
		{backupPath: manifest.Files.SerialLog, dest: inst.SerialLogPath, label: "serial log"},
		{backupPath: manifest.Files.FirecrackerLog, dest: inst.LogPath, label: "firecracker log"},
	}
	if op.Restore.Root == nil {
		files = append(files, restoreFile{backupPath: manifest.Files.RootFS, dest: inst.RootFSPath, label: "rootfs"})
	}
	var destinations []string
	for _, target := range files {
		if target.backupPath != "" {
			destinations = append(destinations, target.dest)
		}
	}
	if err := op.beginRestore(root, inst, destinations); err != nil {
		return model.Instance{}, BackupInfo{}, err
	}
	abort := func(cause error) (model.Instance, BackupInfo, error) {
		pending, err := readBlockOperation(root, name)
		if err == nil && pending != nil {
			_, err = p.reconcileVMRestore(context.WithoutCancel(ctx), root, *pending)
		}
		return model.Instance{}, BackupInfo{}, errors.Join(cause, err)
	}
	volumes, err := p.stageVolumeRestore(ctx, name, backupDir, manifest, targets, op)
	if err != nil {
		return abort(fmt.Errorf("stage volumes for %q: %w", name, err))
	}
	for _, target := range files {
		if target.backupPath == "" {
			continue
		}
		src := filepath.Join(backupDir, target.backupPath)
		if err := storage.ValidatePath(src); err != nil {
			return abort(err)
		}
		tmp := (restoreEntry{Dest: target.dest}).stage(op.Request.OperationID)
		if err := reflinkCloneFile(ctx, src, tmp); err != nil {
			return abort(fmt.Errorf("restore %s for %q from backup %q: %w", target.label, name, backupID, err))
		}
		if err := os.Chmod(tmp, 0660); err != nil {
			return abort(err)
		}
		restoreCheckpoint("cloning")
	}

	restored := inst
	restored.Kind = manifest.Instance.Kind
	restored.Image = manifest.Instance.Image
	restored.KernelPath = manifest.Instance.KernelPath
	restored.InitrdPath = manifest.Instance.InitrdPath
	restored.VCPUCount = manifest.Instance.VCPUCount
	restored.MemoryMiB = manifest.Instance.MemoryMiB
	restored.RootFSSizeBytes = manifest.Instance.RootFSSizeBytes
	restored.TailscaleName = manifest.Instance.TailscaleName
	restored.TailscaleIP = manifest.Instance.TailscaleIP
	restored.State = model.StateStopped
	restored.FirecrackerPID = 0
	restored.LastError = ""
	restored.DeletedAt = nil
	restored.UpdatedAt = time.Now().UTC()
	if volumes.stage != "" {
		op.Releases = make(map[string]vmrunner.BlockVolume)
		op.ImageSizes = make(map[string]int64)
		for _, v := range volumes.replaced {
			op.Releases[v.ID] = v.Block
		}
		for _, v := range manifest.Volumes {
			if _, replaced := op.Releases[v.ID]; replaced {
				op.ImageSizes[v.ID] = v.SizeBytes
			}
		}
	}
	if err := p.stageRestoreTargets(ctx, root, &restored, op, filepath.Join(backupDir, manifest.Files.RootFS), manifest.Volumes, targets); err != nil {
		return abort(err)
	}
	if err := ctx.Err(); err != nil {
		return abort(err)
	}
	if err := op.prepareRestore(root, volumes.stage); err != nil {
		return abort(err)
	}
	info := backupInfoFromManifest(backupDir, manifest)
	if err := p.commitVMRestore(ctx, root, inst, restored, op); err != nil {
		return restored, info, err
	}
	p.recordEvent(restored.ID, "backup", "instance restored from backup", map[string]any{"backup_id": info.ID, "path": info.Path})
	return restored, info, nil
}

// Reject Orbs before runtime reconciliation or touching backup/disk contents.
// Legacy Orb backups survive deletion and may be cleaned up manually.
func (p *Provisioner) requireBackupVM(ctx context.Context, name string) (model.Instance, error) {
	inst, err := p.store.GetInstance(ctx, name)
	if err != nil {
		return model.Instance{}, err
	}
	if inst.KindName() != model.KindVM {
		return model.Instance{}, errors.New("backup and restore are only supported for normal VMs, not Orbs")
	}
	return inst, nil
}

func (p *Provisioner) requireStoppedInstance(ctx context.Context, name string) (model.Instance, error) {
	if err := p.ramStateFence(name); err != nil {
		return model.Instance{}, err
	}
	inst, err := p.requireExistingInstance(ctx, name)
	if err != nil {
		return model.Instance{}, err
	}
	receipt, receiptErr := p.store.GetImportReceipt(ctx, inst.ID)
	if receiptErr != nil && !errors.Is(receiptErr, sql.ErrNoRows) {
		return model.Instance{}, receiptErr
	}
	if receiptErr == nil && receipt.Phase != "imported" {
		return model.Instance{}, fmt.Errorf("instance %q is fenced by incomplete import", name)
	}
	if inst.FirecrackerPID > 0 {
		return model.Instance{}, fmt.Errorf("instance %q must be stopped before backup or restore", name)
	}
	if inst.State != model.StateStopped {
		return model.Instance{}, fmt.Errorf("instance %q must be stopped before backup or restore (current state: %s)", name, inst.State)
	}
	return inst, nil
}

func (p *Provisioner) requireExistingInstance(ctx context.Context, name string) (model.Instance, error) {
	if err := p.store.CheckHAFence(ctx, name); err != nil {
		return model.Instance{}, err
	}
	if err := p.upgradeFence(name); err != nil {
		return model.Instance{}, err
	}
	inst, err := p.ReconcileInstanceRuntime(ctx, name)
	if err != nil {
		return model.Instance{}, err
	}
	if inst.State == model.StateDeleted {
		return model.Instance{}, fmt.Errorf("instance %q is deleted", name)
	}
	if inst.State == model.StateStopping || inst.State == model.StateDeleting {
		return model.Instance{}, fmt.Errorf("instance %q has unfinished lifecycle cleanup (%s)", name, inst.State)
	}
	if inst.RootFSMove != "" {
		return model.Instance{}, rootPending(inst)
	}
	// Callers hold the lifecycle lock through hydration and disk consumption.
	// Running backups may use a hot disk, but must never restore over a runtime.
	if inst.State == model.StateStopped && inst.FirecrackerPID == 0 {
		err = p.hydrateColdDisk(ctx, inst)
	} else {
		err = p.coldDiskFence(ctx, inst, false)
	}
	if err != nil {
		return model.Instance{}, err
	}
	if inst.RootFSBinding.Managed() {
		return inst, nil
	}
	if inst.RootFSPath == "" {
		return model.Instance{}, fmt.Errorf("instance %q is missing a rootfs path", name)
	}
	if _, err := os.Stat(inst.RootFSPath); err != nil {
		return model.Instance{}, fmt.Errorf("stat rootfs %s: %w", inst.RootFSPath, err)
	}
	return inst, nil
}

func (p *Provisioner) instanceBackupsDir(name string) (string, error) {
	instanceBackupsDir, err := directChildPath(p.cfg.BackupsDir(), name)
	if err != nil {
		return "", fmt.Errorf("resolve backups directory for %q: %w", name, err)
	}
	return instanceBackupsDir, nil
}

func (p *Provisioner) backupDir(name, backupID string) (string, error) {
	if backupID == backupStageName {
		return "", errors.New("unpublished backup")
	}
	instanceBackupsDir, err := p.instanceBackupsDir(name)
	if err != nil {
		return "", err
	}
	backupDir, err := directChildPath(instanceBackupsDir, backupID)
	if err != nil {
		return "", fmt.Errorf("resolve backup directory for %q backup %q: %w", name, backupID, err)
	}
	return backupDir, nil
}

func (p *Provisioner) readBackupManifest(name, backupID string) (backupManifest, string, error) {
	backupDir, err := p.backupDir(name, backupID)
	if err != nil {
		return backupManifest{}, "", err
	}
	path := filepath.Join(backupDir, backupManifestName)
	if err := storage.ValidatePath(path); err != nil {
		return backupManifest{}, "", err
	}
	payload, err := os.ReadFile(path)
	if err != nil {
		return backupManifest{}, "", fmt.Errorf("read backup manifest for %q backup %q: %w", name, backupID, err)
	}
	var manifest backupManifest
	if err := json.Unmarshal(payload, &manifest); err != nil {
		return backupManifest{}, "", fmt.Errorf("parse backup manifest for %q backup %q: %w", name, backupID, err)
	}
	switch manifest.Version {
	case indexedBackupVersion:
		if err := manifest.validateBackupIndex(name, backupID); err != nil {
			return backupManifest{}, "", err
		}
	case backupManifestVersion, volumeBackupVersion:
		if (manifest.Version == volumeBackupVersion) != (len(manifest.Volumes) > 0) {
			return backupManifest{}, "", fmt.Errorf("backup %q has inconsistent volume metadata", backupID)
		}
		for _, marker := range []string{backupIndexDir, backupReceiptName} {
			if _, err := os.Lstat(filepath.Join(backupDir, marker)); manifest.Index != nil || len(manifest.Pools) > 0 || !errors.Is(err, os.ErrNotExist) {
				return backupManifest{}, "", fmt.Errorf("backup %q has unexpected index", backupID)
			}
		}
	default:
		return backupManifest{}, "", fmt.Errorf("backup %q uses unsupported manifest version %d", backupID, manifest.Version)
	}
	f := manifest.Files
	if (f.RootFS != backupRootFSName && f.RootFS != filepath.Join("disk", backupRootFSName)) ||
		(f.SerialLog != "" && f.SerialLog != backupSerialLogName) || (f.FirecrackerLog != "" && f.FirecrackerLog != backupFirecrackerName) {
		return backupManifest{}, "", fmt.Errorf("backup %q has invalid file entries", backupID)
	}
	return manifest, backupDir, nil
}

func backupInfoFromManifest(path string, manifest backupManifest) BackupInfo {
	return BackupInfo{
		Volumes:           manifest.Volumes,
		ID:                manifest.ID,
		Name:              manifest.Instance.Name,
		CreatedAt:         manifest.CreatedAt,
		Path:              path,
		RootFSSizeBytes:   manifest.Instance.RootFSSizeBytes,
		VCPUCount:         manifest.Instance.VCPUCount,
		MemoryMiB:         manifest.Instance.MemoryMiB,
		HasSerialLog:      manifest.Files.SerialLog != "",
		HasFirecrackerLog: manifest.Files.FirecrackerLog != "",
	}
}

func (p *Provisioner) ExportInstance(ctx context.Context, name string, w io.Writer) (PortableArtifactInfo, error) {
	return p.exportInstance(ctx, name, w, nil)
}

// Packed transfers carry every disk via Btrfs send/receive. Legacy native
// transfers send only the root separately and keep volumes in this stream.
func (p *Provisioner) ExportNativeMetadata(ctx context.Context, name string, w io.Writer, transfer vmrunner.MigrationDisk) (PortableArtifactInfo, error) {
	return p.exportInstance(ctx, name, w, &transfer)
}

func (p *Provisioner) exportInstance(ctx context.Context, name string, w io.Writer, native *vmrunner.MigrationDisk) (PortableArtifactInfo, error) {
	inst, err := p.requireStoppedInstance(ctx, name)
	if err != nil {
		return PortableArtifactInfo{}, err
	}

	exportedAt := time.Now().UTC()
	manifest := portableManifestFromInstance(exportedAt, inst)
	if native != nil && native.Layout == "" && manifest.ManagedRoot {
		return PortableArtifactInfo{}, errors.New("managed roots require portable cold migration")
	}
	volumeRoot, err := p.volumesDir(name)
	if err != nil {
		return PortableArtifactInfo{}, err
	}
	manifest.Volumes, err = readVolumes(volumeRoot, true)
	if err != nil {
		return PortableArtifactInfo{}, err
	}
	for i := range manifest.Volumes {
		manifest.Volumes[i].BackupPolicy = ""
	}
	if len(manifest.Volumes) > 0 {
		manifest.Version = max(manifest.Version, 6) // Older readers must reject rather than silently omit disks.
	}
	migration, migrationErr := p.store.GetMigration(ctx, inst.ID)
	if migrationErr != nil && !errors.Is(migrationErr, sql.ErrNoRows) {
		return PortableArtifactInfo{}, migrationErr
	}
	if migrationErr == nil && migration.Phase != "aborted" {
		if migration.Phase == "released" && native != nil && native.ReleaseHash != "" {
			q := vmrunner.MigrationDiskRequest{Action: "release-key", Name: name, InstanceID: inst.ID, Token: migration.Token, Transfer: *native}
			result, err := p.migrationDiskRPC(ctx, q, nil, nil)
			if err != nil {
				return PortableArtifactInfo{}, err
			}
			manifest.ReleaseKey = result.ReleaseKey
		} else if migration.Phase != "prepared" {
			return PortableArtifactInfo{}, fmt.Errorf("export requires a prepared migration, not %s", migration.Phase)
		}
		manifest.MigrationToken = migration.Token
		manifest.BackupSeriesID = inst.BackupSeries()
		manifest.OffsiteBinding = migration.OffsiteBinding
		manifest.Instance.ID = inst.ID // Required for the destination receipt.
	}
	if native != nil {
		if manifest.MigrationToken == "" || native.Disk.ID != manifest.MigrationToken || native.Layout == "" && native.Disk.Size != inst.RootFSSizeBytes {
			return PortableArtifactInfo{}, errors.New("native metadata requires the prepared migration disk")
		}
		manifest.NativeDisk = native
		if native.Layout != "" {
			manifest.Version = packedNativeVersion
			if native.Index != nil {
				q := vmrunner.MigrationDiskRequest{Action: "index-final", Name: name, InstanceID: inst.ID, Token: migration.Token, Transfer: *native}
				if _, err := p.migrationDiskRPC(ctx, q, nil, nil); err != nil {
					return PortableArtifactInfo{}, fmt.Errorf("final source verification: %w", err)
				}
				manifest.Version = indexedNativeVersion
			}
		} else {
			manifest.NativeBlocks = make(map[string]bool)
			for _, v := range manifest.Volumes {
				if v.Block.Token != "" {
					manifest.NativeBlocks[v.ID] = true
					manifest.Version = nativeBlockVersion
				}
			}
		}
	}
	if err := manifest.validate(); err != nil {
		return PortableArtifactInfo{}, err
	}
	serialPresent, err := regularFileExists(inst.SerialLogPath)
	if err != nil {
		return PortableArtifactInfo{}, fmt.Errorf("stat serial log for %q: %w", name, err)
	}
	if serialPresent {
		manifest.Files.SerialLog = backupSerialLogName
	}
	fcPresent, err := regularFileExists(inst.LogPath)
	if err != nil {
		return PortableArtifactInfo{}, fmt.Errorf("stat firecracker log for %q: %w", name, err)
	}
	if fcPresent {
		manifest.Files.FirecrackerLog = backupFirecrackerName
	}

	var logs exportLogs
	info, err := logs.write(ctx, w, manifest, inst, volumeRoot, func(v VolumeInfo, w io.Writer) error { return p.streamBlock(ctx, name, v, w) })
	if err != nil {
		return PortableArtifactInfo{}, err
	}
	p.recordEvent(inst.ID, "export", "instance exported as portable artifact", map[string]any{
		"exported_at":               info.ExportedAt,
		"has_serial_log":            info.HasSerialLog,
		"has_firecracker_log":       info.HasFirecrackerLog,
		"rootfs_size_bytes":         info.RootFSSizeBytes,
		"serial_log_truncated":      logs.serialTruncated,
		"firecracker_log_truncated": logs.firecrackerTruncated,
	})
	return info, nil
}

type exportLogs struct{ serialTruncated, firecrackerTruncated bool }

// Packed disk bytes have already been admitted and received separately.
func (m portableManifest) streamDiskHeaders(yield func(*tar.Header, VolumeInfo) bool) {
	if m.Version < packedNativeVersion {
		m.diskHeaders(yield)
	}
}

// diskHeaders yields the rootfs (zero VolumeInfo) and each volume image in
// archive order. File-backed exports use the file's actual size and mtime.
func (m portableManifest) diskHeaders(yield func(*tar.Header, VolumeInfo) bool) {
	header := func(name string, size int64) *tar.Header {
		return &tar.Header{Name: name, Mode: 0660, Size: size, ModTime: m.ExportedAt}
	}
	if m.NativeDisk == nil && !yield(header(m.Files.RootFS, m.Instance.RootFSSizeBytes), VolumeInfo{}) {
		return
	}
	for _, v := range m.Volumes {
		for _, file := range v.images() {
			if !yield(header(filepath.Join("volumes", v.ID, file), v.SizeBytes), v) {
				return
			}
		}
	}
}

func (logs *exportLogs) write(ctx context.Context, w io.Writer, manifest portableManifest, inst model.Instance, volumeRoot string, copyBlock func(VolumeInfo, io.Writer) error) (PortableArtifactInfo, error) {
	payload, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return PortableArtifactInfo{}, fmt.Errorf("marshal portable artifact manifest: %w", err)
	}

	if len(payload) > portableManifestMaxSize {
		return PortableArtifactInfo{}, errors.New("portable artifact manifest exceeds size limit")
	}
	tw, zw, err := newPortableArtifactTarWriter(w)
	if err != nil {
		return PortableArtifactInfo{}, err
	}
	if err := writeTarBytes(tw, backupManifestName, payload, 0o640, manifest.ExportedAt); err != nil {
		_ = closePortableArtifactTarWriter(tw, zw)
		return PortableArtifactInfo{}, fmt.Errorf("write portable artifact manifest: %w", err)
	}
	for hdr, v := range manifest.streamDiskHeaders {
		file := filepath.Base(hdr.Name)
		switch {
		case v.ID == "" && manifest.ManagedRoot:
			if err = tw.WriteHeader(hdr); err == nil {
				err = copyBlock(rootVolume(inst, inst.RootFSBinding), tw)
			}
		case v.ID == "":
			err = writeTarFile(ctx, tw, hdr.Name, inst.RootFSPath, 0660)
		case file == "data.img" && v.Block.Token != "":
			if manifest.NativeBlocks[v.ID] {
				continue
			}
			if err = tw.WriteHeader(hdr); err == nil {
				err = copyBlock(v, tw)
			}
		default:
			err = writeTarFile(ctx, tw, hdr.Name, filepath.Join(volumeRoot, v.ID, file), 0660)
		}
		if err != nil {
			_ = closePortableArtifactTarWriter(tw, zw)
			return PortableArtifactInfo{}, fmt.Errorf("write %s to portable artifact: %w", hdr.Name, err)
		}
	}
	if manifest.Files.SerialLog != "" {
		logs.serialTruncated, err = writeTarFileTail(ctx, tw, manifest.Files.SerialLog, inst.SerialLogPath, 0o660, portableLogMaxSize)
		if err != nil {
			_ = closePortableArtifactTarWriter(tw, zw)
			return PortableArtifactInfo{}, fmt.Errorf("write serial log to portable artifact: %w", err)
		}
	}
	if manifest.Files.FirecrackerLog != "" {
		logs.firecrackerTruncated, err = writeTarFileTail(ctx, tw, manifest.Files.FirecrackerLog, inst.LogPath, 0o660, portableLogMaxSize)
		if err != nil {
			_ = closePortableArtifactTarWriter(tw, zw)
			return PortableArtifactInfo{}, fmt.Errorf("write firecracker log to portable artifact: %w", err)
		}
	}
	// Version 7 appends chunk streams in manifest order after tar EOF,
	// inside the same checksummed zstd frame. No device paths cross hosts.
	err = tw.Close()
	for _, v := range manifest.Volumes {
		if err == nil && manifest.NativeBlocks[v.ID] {
			err = sendMigrationBlock(zw, v, copyBlock)
		}
	}
	if err := errors.Join(err, zw.Close()); err != nil {
		return PortableArtifactInfo{}, fmt.Errorf("finalize portable artifact stream: %w", err)
	}
	return portableArtifactInfoFromManifest(manifest), nil
}

func PeekPortableArtifactInfo(r io.Reader) (PortableArtifactInfo, io.Reader, error) {
	var prefix bytes.Buffer
	tr, zr, err := newPortableArtifactTarReader(io.TeeReader(r, &prefix), zstd.WithDecoderConcurrency(1))
	if err != nil {
		return PortableArtifactInfo{}, nil, err
	}
	manifest, err := readPortableManifest(tr)
	if err != nil {
		zr.Close()
		return PortableArtifactInfo{}, nil, err
	}
	zr.Close()
	replayPrefix := append([]byte(nil), prefix.Bytes()...)
	return portableArtifactInfoFromManifest(manifest), io.MultiReader(bytes.NewReader(replayPrefix), r), nil
}

func (p *Provisioner) ImportInstance(ctx context.Context, actor model.Actor, r io.Reader, progressFns ...func(ImportProgress)) (model.Instance, PortableArtifactInfo, error) {
	return p.ImportInstanceWithOptions(ctx, actor, r, ImportOptions{}, progressFns...)
}

type ImportOptions struct {
	OffsiteBinding  string
	SparseCutover   bool
	Storage         string
	MemoryPoolName  string
	FixedMemory     bool
	MigrationPeer   string
	offsiteRestore  bool
	nativeMigration bool
}

// ImportNativeMetadata is only called after trusted-frontend authentication.
// Normal portable imports cannot select a staged migration disk.
func (p *Provisioner) ImportNativeMetadata(ctx context.Context, actor model.Actor, r io.Reader, opts ImportOptions) (model.Instance, PortableArtifactInfo, error) {
	opts.nativeMigration = true
	return p.ImportInstanceWithOptions(ctx, actor, r, opts)
}

func (opts ImportOptions) Validate(pooledSource bool) error {
	if opts.Storage != "" && !validName.MatchString(opts.Storage) {
		return errors.New("--storage requires a pool alias or btrfs")
	}
	if opts.MemoryPoolName != "" && opts.FixedMemory {
		return errors.New("--pool and --fixed-memory are mutually exclusive")
	}
	if pooledSource && opts.MemoryPoolName == "" && !opts.FixedMemory {
		return errors.New("pooled source requires --pool TARGET_POOL or --fixed-memory")
	}
	return nil
}

func (p *Provisioner) ImportInstanceWithOptions(ctx context.Context, actor model.Actor, r io.Reader, opts ImportOptions, progressFns ...func(ImportProgress)) (model.Instance, PortableArtifactInfo, error) {
	verifyStream := opts.nativeMigration || opts.Storage != ""
	var decoderOpts []zstd.DOption
	if verifyStream {
		// Do not wait on a background reader when rejecting a live SSH stream.
		decoderOpts = append(decoderOpts, zstd.WithDecoderConcurrency(1))
	}
	tr, zr, err := newPortableArtifactTarReader(r, decoderOpts...)
	if err != nil {
		return model.Instance{}, PortableArtifactInfo{}, err
	}
	defer zr.Close()
	manifest, err := readPortableManifest(tr)
	if err != nil {
		return model.Instance{}, PortableArtifactInfo{}, err
	}
	// Authenticated migrations with --storage share this entry point with
	// portable cold transfers. Storage alone never authorizes publication.
	if opts.MigrationPeer != "" && opts.Storage != "" && manifest.NativeDisk != nil {
		if manifest.NativeDisk.Layout == "" && opts.Storage == "btrfs" {
			opts.Storage = "" // An explicit image target needs no conversion.
		}
		opts.nativeMigration = true
	}
	if opts.nativeMigration != (manifest.NativeDisk != nil) {
		return model.Instance{}, PortableArtifactInfo{}, errors.New("native migration metadata requires the internal trusted-frontend path")
	}
	if manifest.Version >= packedNativeVersion && manifest.NativeDisk.Storage != opts.Storage {
		return model.Instance{}, PortableArtifactInfo{}, errors.New("migration destination storage changed")
	}
	if opts.MigrationPeer != "" && (manifest.MigrationToken == "" || manifest.Instance.ID == "" || !opts.nativeMigration && opts.Storage == "") {
		return model.Instance{}, PortableArtifactInfo{}, errors.New("missing cold migration identity or destination storage")
	}
	if manifest.NativeDisk != nil && manifest.Version < packedNativeVersion && (manifest.MigrationToken == "" || manifest.NativeDisk.Disk.ID != manifest.MigrationToken || manifest.NativeDisk.Disk.Size != manifest.Instance.RootFSSizeBytes) {
		return model.Instance{}, PortableArtifactInfo{}, errors.New("native disk does not match the migration manifest")
	}
	var progress func(ImportProgress)
	if len(progressFns) > 0 {
		progress = progressFns[0]
	}
	return p.importManifest(ctx, actor, manifest, opts, func(ctx context.Context, stage stageImportFile) error {
		type target struct {
			name, label string
			size        int64 // zero for size-limited logs
		}
		targets := make(map[string]target)
		var blocks []target
		for hdr, v := range manifest.streamDiskHeaders {
			t := target{hdr.Name, hdr.Name, hdr.Size}
			if v.ID == "" {
				t.label = "rootfs"
			} else if manifest.NativeBlocks[v.ID] && filepath.Base(hdr.Name) == "data.img" {
				blocks = append(blocks, t)
				continue
			}
			targets[hdr.Name] = t
		}
		if name := manifest.Files.SerialLog; name != "" {
			targets[name] = target{name, "serial log", 0}
		}
		if name := manifest.Files.FirecrackerLog; name != "" {
			targets[name] = target{name, "firecracker log", 0}
		}
		seen := make(map[string]bool, len(targets))
		for {
			hdr, err := tr.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return fmt.Errorf("read portable artifact entry: %w", err)
			}
			t, ok := targets[hdr.Name]
			if !ok {
				return fmt.Errorf("portable artifact contains unexpected entry %q", hdr.Name)
			}
			if seen[hdr.Name] {
				return fmt.Errorf("portable artifact entry %q appears more than once", hdr.Name)
			}
			if !isRegularTarEntry(hdr) {
				return fmt.Errorf("portable artifact entry %q is not a regular file", hdr.Name)
			}
			if hdr.Size < 0 {
				return fmt.Errorf("portable artifact entry %q has invalid size %d", hdr.Name, hdr.Size)
			}
			if t.size > 0 && hdr.Size != t.size {
				return fmt.Errorf("portable artifact %s size %d does not match manifest size %d", t.label, hdr.Size, t.size)
			}
			if t.size == 0 && hdr.Size > portableLogMaxSize {
				return fmt.Errorf("portable artifact %s is too large: %s exceeds %s", t.label, format.BinarySize(hdr.Size), format.BinarySize(portableLogMaxSize))
			}
			entry := io.Reader(tr)
			if progress != nil {
				progress(ImportProgress{Name: hdr.Name, TotalBytes: hdr.Size})
				entry = &importProgressReader{src: tr, name: hdr.Name, total: hdr.Size, progress: progress}
			}
			if err := stage(t.name, func(tmp *os.File) error { return copySparse(ctx, tmp, entry) }); err != nil {
				return fmt.Errorf("stage %s from portable artifact: %w", t.label, err)
			}
			seen[t.name] = true
		}
		for _, t := range blocks {
			if err := stage(t.name, func(tmp *os.File) error {
				return receiveMigrationBlock(ctx, zr, tmp, t.size, t.label, progress)
			}); err != nil {
				return fmt.Errorf("stage %s from native migration: %w", t.label, err)
			}
		}
		if verifyStream {
			// Tar EOF can precede the checksum or a producer error.
			if n, err := io.Copy(io.Discard, zr); err != nil || n != 0 {
				return errors.Join(errors.New("invalid end of backup stream"), err)
			}
		}
		for name, t := range targets {
			if !seen[name] {
				return fmt.Errorf("portable artifact is missing %s entry %q", t.label, name)
			}
		}
		return nil
	})
}

type stageImportFile func(name string, write func(*os.File) error) error

// Only mutate the private clone published by the runner. Stage every volume
// before truncating the root so the normal import commit syncs all images and
// attach markers under the same importing receipt.
func (m portableManifest) unpackMigrationDisk(ctx context.Context, path string, stage stageImportFile) error {
	if err := storage.ValidatePath(path); err != nil {
		return err
	}
	root, err := os.OpenFile(path, os.O_RDWR|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer root.Close()
	var st unix.Stat_t
	if err := unix.Fstat(int(root.Fd()), &st); err != nil {
		return err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1 || st.Size != m.NativeDisk.Disk.Size {
		return errors.New("published migration disk is not a private regular file of the expected size")
	}
	offset := vmrunner.MigrationSpan(m.Instance.RootFSSizeBytes)
	for hdr := range m.diskHeaders {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := stage(hdr.Name, func(dst *os.File) error {
			return cloneMigrationRange(ctx, dst, root, offset, hdr.Size)
		}); err != nil {
			return fmt.Errorf("stage %s: %w", hdr.Name, err)
		}
		offset += vmrunner.MigrationSpan(hdr.Size)
	}
	if offset != st.Size {
		return errors.New("packed migration ranges do not cover the disk")
	}
	if err := root.Truncate(m.Instance.RootFSSizeBytes); err != nil {
		return err
	}
	return root.Sync()
}

func cloneMigrationRange(ctx context.Context, dst, src *os.File, offset, size int64) error {
	err := unix.IoctlFileCloneRange(int(dst.Fd()), &unix.FileCloneRange{
		Src_fd: int64(src.Fd()), Src_offset: uint64(offset), Src_length: uint64(vmrunner.MigrationSpan(size)),
	})
	if err == nil {
		return dst.Truncate(size)
	} else {
		if err != unix.EOPNOTSUPP && err != unix.ENOTTY {
			return err
		}
		if err := storage.CheckDiskSpace(dst.Name(), size); err != nil {
			return err
		}
		if err := dst.Truncate(0); err != nil {
			return err
		}
		if err := copySparse(ctx, dst, transfer.Reader(ctx, io.NewSectionReader(src, offset, size), transfer.Read, "")); err != nil {
			return err
		}
	}
	st, err := dst.Stat()
	if err != nil {
		return err
	}
	if st.Size() != size {
		return errors.New("incomplete migration range")
	}
	return nil
}

// Both sources stage only validated manifest paths, after admission and before
// publishing any file. Returning an error rolls back the whole reservation.
func (p *Provisioner) importManifest(ctx context.Context, actor model.Actor, manifest portableManifest, opts ImportOptions, read func(context.Context, stageImportFile) error) (model.Instance, PortableArtifactInfo, error) {
	info := portableArtifactInfoFromManifest(manifest)
	if err := opts.Validate(manifest.Instance.MemoryMode == "pool"); err != nil {
		return model.Instance{}, info, err
	}
	if manifest.ManagedRoot && opts.Storage == "" {
		return model.Instance{}, info, errors.New("managed root requires explicit --storage POOL or --storage btrfs")
	}
	if opts.Storage != "" && (manifest.Instance.Kind == model.KindOrb || manifest.NativeDisk != nil && manifest.Version < packedNativeVersion) {
		return model.Instance{}, info, errors.New("--storage requires a portable VM image")
	}

	targetName := manifest.Instance.Name
	if err := p.store.CheckHAFence(ctx, targetName); err != nil {
		return model.Instance{}, info, err
	}
	if opts.offsiteRestore {
		if existing, found, err := p.store.FindInstance(ctx, targetName); err != nil {
			return model.Instance{}, info, err
		} else if found && existing.State != model.StateDeleted {
			return model.Instance{}, info, fmt.Errorf("restore refuses to replace existing instance %q", targetName)
		}
	}
	if !validName.MatchString(targetName) {
		return model.Instance{}, PortableArtifactInfo{}, fmt.Errorf("invalid instance name %q", targetName)
	}
	// Portable imports may replay an exported migration manifest. Only an
	// authenticated stream can reserve a series, never an ordinary restore.
	receipt := model.ImportReceipt{Token: info.MigrationToken, SourceInstanceID: manifest.Instance.ID, ExportedAt: info.ExportedAt.Format(time.RFC3339Nano), Phase: "importing"}
	if opts.MigrationPeer != "" && !opts.offsiteRestore {
		binding, err := offsite.BindingFor(ctx, targetName)
		if err != nil {
			return model.Instance{}, info, err
		}
		if binding != manifest.OffsiteBinding || binding != "" && manifest.BackupSeriesID == "" {
			return model.Instance{}, info, errors.New("migration offsite store, policy or series mismatch")
		}
		if manifest.BackupSeriesID != "" {
			receipt.MigrationPeer, receipt.BackupSeriesID, receipt.OffsiteBinding = opts.MigrationPeer, manifest.BackupSeriesID, binding
		}
	}
	if manifest.Instance.RootFSSizeBytes <= 0 {
		return model.Instance{}, PortableArtifactInfo{}, errors.New("portable artifact manifest is missing rootfs_size_bytes")
	}
	image, err := p.cfg.ResolveImage(manifest.Instance.Image)
	if err != nil {
		return model.Instance{}, PortableArtifactInfo{}, err
	}
	resolvedVCPUCount := p.effectiveVCPUCount(model.Instance{VCPUCount: manifest.Instance.VCPUCount})
	resolvedMemoryMiB := p.effectiveMemoryMiB(model.Instance{MemoryMiB: manifest.Instance.MemoryMiB})
	if err := validateMachineShape(resolvedVCPUCount, resolvedMemoryMiB); err != nil {
		return model.Instance{}, PortableArtifactInfo{}, fmt.Errorf("portable artifact machine shape: %w", err)
	}

	if _, _, err := p.checkInstanceDirReusable(ctx, targetName); err != nil {
		return model.Instance{}, PortableArtifactInfo{}, err
	}
	if err := p.checkRootPool(ctx, targetName, opts.Storage, manifest.Instance.RootFSSizeBytes); err != nil {
		return model.Instance{}, info, err
	}
	// This host admits one bulk writer at a time. Wait without admissionMu:
	// ordinary lifecycle work must remain available during long imports.
	var native *storage.Cutover
	if opts.MigrationPeer != "" || opts.nativeMigration && manifest.NativeDisk != nil {
		native = &storage.Cutover{Name: targetName, SourceID: manifest.Instance.ID, Token: manifest.MigrationToken, Peer: opts.MigrationPeer}
	}
	ctx, releasePayload, err := p.acquirePayload(ctx, native)
	if err != nil {
		return model.Instance{}, PortableArtifactInfo{}, err
	}
	defer releasePayload()
	payload := int64(0)
	for hdr := range manifest.streamDiskHeaders {
		if payload > math.MaxInt64-hdr.Size {
			return model.Instance{}, PortableArtifactInfo{}, errors.New("portable payload size overflows")
		}
		payload += hdr.Size
	}
	for _, log := range []string{manifest.Files.SerialLog, manifest.Files.FirecrackerLog} {
		if log != "" {
			if payload > math.MaxInt64-portableLogMaxSize {
				return model.Instance{}, PortableArtifactInfo{}, errors.New("portable payload size overflows")
			}
			payload += portableLogMaxSize
		}
	}
	usage, measured, err := p.filesystemUsage(p.cfg.InstancesDir())
	if err != nil {
		return model.Instance{}, PortableArtifactInfo{}, err
	}
	if !measured {
		return model.Instance{}, PortableArtifactInfo{}, errors.New("disk admission requires measured available space")
	}
	if err := storage.CheckAvailableSpace(usage.Available, payload); err != nil {
		return model.Instance{}, PortableArtifactInfo{}, err
	}

	var (
		instanceDir string
		imported    model.Instance
	)
	if err := func() error {
		p.admissionMu.Lock()
		defer p.admissionMu.Unlock()

		memoryMode, poolID := "fixed", ""
		if opts.MemoryPoolName != "" {
			pool, err := p.requireMemoryPoolByName(ctx, opts.MemoryPoolName)
			if err != nil {
				return err
			}
			if err := ensureMemoryPoolSupportsGuestMemory(pool, resolvedMemoryMiB); err != nil {
				return err
			}
			memoryMode, poolID = "pool", pool.ID
		}
		preparedDir, err := p.prepareInstanceDir(ctx, targetName)
		if err != nil {
			return err
		}
		instanceDir = preparedDir
		if manifest.NativeDisk == nil {
			if err := storage.CreateSubvolume(ctx, filepath.Join(instanceDir, "disk")); err != nil {
				return errors.Join(err, cleanupInstanceTree(ctx, instanceDir))
			}
		}

		networkCIDR, hostAddr, guestAddr, gateway, err := p.allocateNetwork(ctx)
		if err != nil {
			_ = cleanupInstanceTree(ctx, instanceDir)
			return err
		}

		now := time.Now().UTC()
		// An import is a new local incarnation, even when a migration returns
		// to its original host. Never reuse an ID fenced by runner deletion;
		// the receipt below retains the source ID for migration verification.
		imported = model.Instance{
			MemoryMode:      memoryMode,
			MemoryPoolID:    poolID,
			ID:              uuid.NewString(),
			Kind:            manifest.Instance.Kind,
			GuestNetwork:    manifest.Instance.GuestNetwork,
			Name:            targetName,
			Image:           manifest.Instance.Image,
			State:           model.StateProvisioning,
			CreatedAt:       manifest.Instance.CreatedAt,
			UpdatedAt:       now,
			CreatedByUser:   firstNonEmpty(manifest.Instance.CreatedByUser, actor.UserLogin),
			CreatedByNode:   firstNonEmpty(manifest.Instance.CreatedByNode, actor.NodeName),
			VCPUCount:       resolvedVCPUCount,
			MemoryMiB:       resolvedMemoryMiB,
			RootFSSizeBytes: manifest.Instance.RootFSSizeBytes,
			RootFSPath:      filepath.Join(instanceDir, "disk", backupRootFSName),
			KernelPath:      image.Kernel,
			InitrdPath:      image.Initrd,
			SocketPath:      filepath.Join(instanceDir, "firecracker.sock"),
			LogPath:         filepath.Join(instanceDir, backupFirecrackerName),
			SerialLogPath:   filepath.Join(instanceDir, backupSerialLogName),
			TapDevice:       tapName(targetName),
			GuestMAC:        guestMAC(targetName),
			NetworkCIDR:     networkCIDR,
			HostAddr:        hostAddr,
			GuestAddr:       guestAddr,
			GatewayAddr:     gateway,
			TailscaleName:   manifest.Instance.TailscaleName,
			TailscaleIP:     manifest.Instance.TailscaleIP,
		}
		// Persist a destination fence before making the reservation visible.
		// Crash recovery must never boot a partially imported rootfs.
		receipt.InstanceID = imported.ID
		if err := p.store.ReserveImportReceipt(ctx, receipt); err != nil {
			_ = cleanupInstanceTree(ctx, instanceDir)
			return err
		}
		if err := p.store.CreateInstance(ctx, imported); err != nil {
			_ = cleanupInstanceTree(ctx, instanceDir)
			return fmt.Errorf("create imported instance %q reservation: %w", targetName, err)
		}
		return nil
	}(); err != nil {
		return model.Instance{}, PortableArtifactInfo{}, err
	}

	cleanupReservation := true
	defer func() {
		if !cleanupReservation {
			return
		}
		_ = p.store.DeleteInstance(context.Background(), imported.Name)
		_ = cleanupInstanceTree(ctx, instanceDir)
	}()

	var staged stagedFiles
	defer staged.cleanup()

	stageFile := func(name string, write func(*os.File) error) error {
		dest := filepath.Join(instanceDir, name)
		if name == manifest.Files.RootFS {
			dest = imported.RootFSPath
		}
		file, err := stageRestoreFile(dest, 0660, write)
		if err == nil {
			staged = append(staged, file)
		}
		return err
	}
	if err := read(ctx, stageFile); err != nil {
		return model.Instance{}, info, err
	}

	var stage vmrunner.MigrationDiskRequest
	if manifest.NativeDisk != nil {
		stage = vmrunner.MigrationDiskRequest{
			Action: "publish", Name: imported.Name, InstanceID: imported.ID, SourceID: manifest.Instance.ID,
			Token: manifest.MigrationToken, Transfer: *manifest.NativeDisk, ReleaseKey: manifest.ReleaseKey,
			ReceiverLogin: actor.UserLogin, ReceiverPeer: opts.MigrationPeer,
		}
		if _, err := p.migrationDiskRPC(ctx, stage, nil, nil); err != nil {
			return model.Instance{}, PortableArtifactInfo{}, err
		}
		if manifest.Version >= packedNativeVersion {
			if err := manifest.unpackMigrationDisk(ctx, imported.RootFSPath, stageFile); err != nil {
				return model.Instance{}, info, fmt.Errorf("unpack migration disk: %w", err)
			}
		}
	}
	if _, err := commitStagedRestoreFiles(staged); err != nil {
		return model.Instance{}, PortableArtifactInfo{}, fmt.Errorf("commit portable artifact files for %q: %w", targetName, err)
	}
	// The SQLite receipt must not become durable before the disk payload and
	// renamed directory entries it certifies.
	for _, file := range staged {
		if err := storage.SyncPath(file.dest); err != nil {
			return model.Instance{}, PortableArtifactInfo{}, err
		}
	}
	var dirs []string
	for _, v := range manifest.Volumes {
		dir := filepath.Join(instanceDir, "volumes", v.ID)
		if v.Attached {
			marker := filepath.Join(dir, "attached")
			if err := os.WriteFile(marker, nil, 0600); err != nil {
				return model.Instance{}, PortableArtifactInfo{}, err
			}
			if err := storage.SyncPath(marker); err != nil {
				return model.Instance{}, PortableArtifactInfo{}, err
			}
		}
		if err := os.Chmod(dir, 0770); err != nil {
			return model.Instance{}, PortableArtifactInfo{}, err
		}
		dirs = append(dirs, dir)
	}
	if len(manifest.Volumes) > 0 {
		root := filepath.Join(instanceDir, "volumes")
		if err := os.Chmod(root, 0770); err != nil {
			return model.Instance{}, PortableArtifactInfo{}, err
		}
		dirs = append(dirs, root)
	}
	for _, path := range append(dirs, filepath.Dir(imported.RootFSPath), instanceDir, filepath.Dir(instanceDir)) {
		if err := storage.SyncPath(path); err != nil {
			return model.Instance{}, PortableArtifactInfo{}, err
		}
	}
	if opts.Storage != "" && opts.Storage != "btrfs" {
		// Keep the importing receipt fenced through allocation and verified
		// readback. Never erase the only allocation journal on a lost reply.
		if err := p.importRootLV(ctx, &imported, opts.Storage, &cleanupReservation); err != nil {
			return model.Instance{}, info, err
		}
	}
	imported.State = model.StateStopped
	imported.FirecrackerPID = 0
	imported.LastError = ""
	imported.DeletedAt = nil
	imported.UpdatedAt = time.Now().UTC()
	if err := p.store.FinalizeImport(ctx, imported.ID, imported.UpdatedAt); err != nil {
		return model.Instance{}, PortableArtifactInfo{}, fmt.Errorf("finalize imported instance %q: %w", targetName, err)
	}

	cleanupReservation = false
	if manifest.NativeDisk != nil {
		// Publication and the SQLite receipt are durable. Cleanup failure must
		// not turn the committed import into an uncommitted result.
		stage.Action = "discard"
		if _, err := p.migrationDiskRPC(ctx, stage, nil, nil); err != nil {
			p.log.Warn("committed migration retains transfer object; administrator cleanup required", "name", imported.Name, "token", manifest.MigrationToken, "err", err)
		}
	}
	p.recordEvent(imported.ID, "import", "instance imported from portable artifact", map[string]any{
		"source_name":         manifest.Instance.Name,
		"source_instance_id":  manifest.Instance.ID,
		"exported_at":         info.ExportedAt,
		"has_serial_log":      info.HasSerialLog,
		"has_firecracker_log": info.HasFirecrackerLog,
	})
	return imported, info, nil
}

func portableManifestFromInstance(exportedAt time.Time, inst model.Instance) portableManifest {
	version := portableManifestVersion
	if inst.ImageName() == "arch" {
		version = 1
	}
	if inst.UsesMemoryPool() {
		version = 3
	}
	if inst.KindName() == model.KindOrb {
		version = 4 // Older servers must not silently import an orb as a Tailscale VM.
	}
	if inst.GuestNetwork != model.GuestNetworkTailnet {
		version = 5 // Nor a guest without Tailscale.
	}
	if inst.RootFSBinding.Managed() {
		version = managedRootVersion
		// Do not export the local root claim's incarnation key in ordinary
		// archives. A prepared migration adds its source ID separately.
		inst.ID = ""
	}
	return portableManifest{
		ManagedRoot: inst.RootFSBinding.Managed(),
		Version:     version,
		ExportedAt:  exportedAt,
		Instance: portableInstance{
			Kind:            inst.Kind,
			GuestNetwork:    inst.GuestNetwork,
			MemoryMode:      inst.MemoryMode,
			ID:              inst.ID,
			Name:            inst.Name,
			Image:           inst.Image,
			CreatedAt:       inst.CreatedAt,
			CreatedByUser:   inst.CreatedByUser,
			CreatedByNode:   inst.CreatedByNode,
			VCPUCount:       inst.VCPUCount,
			MemoryMiB:       inst.MemoryMiB,
			RootFSSizeBytes: inst.RootFSSizeBytes,
			TailscaleName:   inst.TailscaleName,
			TailscaleIP:     inst.TailscaleIP,
		},
		Files: backupFiles{RootFS: backupRootFSName},
	}
}

func portableArtifactInfoFromManifest(manifest portableManifest) PortableArtifactInfo {
	return PortableArtifactInfo{
		ManagedRoot:       manifest.ManagedRoot,
		CreatedByUser:     manifest.Instance.CreatedByUser,
		MemoryMode:        manifest.Instance.MemoryMode,
		Name:              manifest.Instance.Name,
		MigrationToken:    manifest.MigrationToken,
		ExportedAt:        manifest.ExportedAt,
		RootFSSizeBytes:   manifest.Instance.RootFSSizeBytes,
		VCPUCount:         manifest.Instance.VCPUCount,
		MemoryMiB:         manifest.Instance.MemoryMiB,
		HasSerialLog:      manifest.Files.SerialLog != "",
		HasFirecrackerLog: manifest.Files.FirecrackerLog != "",
	}
}

func readPortableManifest(tr *tar.Reader) (portableManifest, error) {
	hdr, err := tr.Next()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return portableManifest{}, errors.New("portable artifact stream is empty")
		}
		return portableManifest{}, fmt.Errorf("read portable artifact manifest: %w", err)
	}
	if hdr.Name != backupManifestName {
		return portableManifest{}, fmt.Errorf("portable artifact must begin with %s, found %q", backupManifestName, hdr.Name)
	}
	if !isRegularTarEntry(hdr) {
		return portableManifest{}, errors.New("portable artifact manifest is not a regular file")
	}
	if hdr.Size <= 0 {
		return portableManifest{}, errors.New("portable artifact manifest is empty")
	}
	if hdr.Size > portableManifestMaxSize {
		return portableManifest{}, fmt.Errorf("portable artifact manifest is too large: %d bytes", hdr.Size)
	}
	payload, err := io.ReadAll(io.LimitReader(tr, hdr.Size))
	if err != nil {
		return portableManifest{}, fmt.Errorf("read portable artifact manifest payload: %w", err)
	}
	var manifest portableManifest
	if err := json.Unmarshal(payload, &manifest); err != nil {
		return portableManifest{}, fmt.Errorf("parse portable artifact manifest: %w", err)
	}
	if err := manifest.validate(); err != nil {
		return portableManifest{}, err
	}
	return manifest, nil
}

func (m portableManifest) validate() error {
	if m.Version < 1 || m.Version > indexedNativeVersion {
		return fmt.Errorf("portable artifact uses unsupported manifest version %d", m.Version)
	}
	if (m.Version >= packedNativeVersion) != (m.NativeDisk != nil && m.NativeDisk.Layout != "") {
		return errors.New("packed disks require native migration version 9 or 10")
	}
	if (m.Version == indexedNativeVersion) != (m.NativeDisk != nil && m.NativeDisk.Index != nil) {
		return errors.New("indexed disks require native migration version 10")
	}
	if m.NativeDisk != nil {
		if !m.NativeDisk.AllowsRelease(m.ReleaseKey) {
			return errors.New("missing or mismatched migration release")
		}
		if err := m.NativeDisk.ValidateIndex(); err != nil {
			return err
		}
	}
	if m.Version >= packedNativeVersion {
		d := m.NativeDisk
		if m.Instance.Kind == model.KindOrb || m.Instance.ID == "" || m.MigrationToken == "" || d.Disk.ID != m.MigrationToken || d.Base != nil || d.Disk.Parent != "" || m.NativeBlocks != nil || len(d.SetID) != 64 || d.Previous == "" || d.Previous == d.Disk.ID {
			return errors.New("invalid packed migration identity or disk metadata")
		}
		layout, size, err := migrationLayout(m.Instance.RootFSSizeBytes, m.Volumes)
		if err != nil {
			return err
		}
		if layout != d.Layout || size != d.Disk.Size {
			return errors.New("packed migration disk does not match the manifest layout or size")
		}
		if d.Index != nil {
			plan := vmrunner.MigrationPlan{Parts: []vmrunner.MigrationPart{{Size: m.Instance.RootFSSizeBytes}}}
			for _, v := range m.Volumes {
				for i := range v.images() {
					plan.Parts = append(plan.Parts, vmrunner.MigrationPart{ID: v.ID, Size: v.SizeBytes, Backup: i != 0})
				}
			}
			if !slices.Equal(plan.Geometry(), d.Index.Disks) {
				return errors.New("block index does not match manifest disks")
			}
		}
	} else if (m.Version == managedRootVersion) != m.ManagedRoot || m.ManagedRoot && (m.NativeDisk != nil || m.Instance.Kind == model.KindOrb) {
		return errors.New("managed root requires portable VM manifest version 8")
	}
	if (m.Version == nativeBlockVersion) != (len(m.NativeBlocks) > 0) || len(m.NativeBlocks) > 0 && m.NativeDisk == nil {
		return errors.New("chunked volumes require native migration version 7")
	}
	if len(m.Volumes) > 0 && (m.Version < 6 || m.Instance.Kind == model.KindOrb) {
		return errors.New("volumes require a VM and portable manifest version 6")
	}
	volumes := make(model.DiskInventory)
	attached := 0
	for _, v := range m.Volumes {
		if err := volumes.AddVolume(v.ID, v.SizeBytes); err != nil {
			return err
		}
		if v.Attached {
			attached++
		}
	}
	for id, chunked := range m.NativeBlocks {
		if !chunked || volumes["volume-"+id] == 0 {
			return fmt.Errorf("invalid native block volume %q", id)
		}
	}
	if attached > maxAttachedVolumes {
		return errors.New("too many attached volumes")
	}
	if m.Instance.Kind != "" && m.Instance.Kind != model.KindVM && m.Instance.Kind != model.KindOrb {
		return errors.New("invalid portable workload kind")
	}
	if m.Instance.Kind == model.KindOrb && m.Version < 4 {
		return errors.New("orb artifacts require portable manifest version 4")
	}
	if !model.ValidGuestNetwork(m.Instance.GuestNetwork) || (m.Instance.GuestNetwork != model.GuestNetworkTailnet && (m.Version < 5 || (model.Instance{Kind: m.Instance.Kind}).KindName() != model.KindVM)) {
		return errors.New("guest network requires an ordinary VM and portable manifest version 5")
	}
	if m.Instance.MemoryMode != "" && m.Instance.MemoryMode != "fixed" && m.Instance.MemoryMode != "pool" {
		return errors.New("invalid portable memory mode")
	}
	if m.Instance.MemoryMode == "pool" && m.Version < 3 {
		return errors.New("pooled artifacts require portable manifest version 3")
	}
	if m.Version == 1 && m.Instance.Image != "" && m.Instance.Image != "arch" {
		return errors.New("non-Arch images require portable manifest version 2")
	}
	if m.ExportedAt.IsZero() {
		return errors.New("portable artifact manifest is missing exported_at")
	}
	if m.Instance.Name == "" {
		return errors.New("portable artifact manifest is missing instance name")
	}
	if m.Instance.CreatedAt.IsZero() {
		return errors.New("portable artifact manifest is missing instance created_at")
	}
	if m.Files.RootFS == "" {
		return errors.New("portable artifact manifest is missing a rootfs entry")
	}
	if m.Files.RootFS != backupRootFSName {
		return fmt.Errorf("portable artifact rootfs entry must be %q, got %q", backupRootFSName, m.Files.RootFS)
	}
	if m.Files.SerialLog != "" && m.Files.SerialLog != backupSerialLogName {
		return fmt.Errorf("portable artifact serial log entry must be %q, got %q", backupSerialLogName, m.Files.SerialLog)
	}
	if m.Files.FirecrackerLog != "" && m.Files.FirecrackerLog != backupFirecrackerName {
		return fmt.Errorf("portable artifact firecracker log entry must be %q, got %q", backupFirecrackerName, m.Files.FirecrackerLog)
	}
	return nil
}

func regularFileExists(path string) (bool, error) {
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	if info.IsDir() {
		return false, fmt.Errorf("%s is a directory", path)
	}
	return true, nil
}

func newPortableArtifactTarWriter(w io.Writer) (*tar.Writer, *zstd.Encoder, error) {
	zw, err := zstd.NewWriter(w)
	if err != nil {
		return nil, nil, fmt.Errorf("create portable artifact compressor: %w", err)
	}
	return tar.NewWriter(zw), zw, nil
}

func closePortableArtifactTarWriter(tw *tar.Writer, zw *zstd.Encoder) error {
	if err := tw.Close(); err != nil {
		_ = zw.Close()
		return err
	}
	return zw.Close()
}

func newPortableArtifactTarReader(r io.Reader, opts ...zstd.DOption) (*tar.Reader, *zstd.Decoder, error) {
	zr, err := zstd.NewReader(r, opts...)
	if err != nil {
		return nil, nil, fmt.Errorf("open portable artifact stream: %w", err)
	}
	return tar.NewReader(zr), zr, nil
}

func writeTarBytes(tw *tar.Writer, name string, payload []byte, mode os.FileMode, modTime time.Time) error {
	if err := tw.WriteHeader(&tar.Header{
		Name:    name,
		Mode:    int64(mode),
		Size:    int64(len(payload)),
		ModTime: modTime,
	}); err != nil {
		return err
	}
	_, err := tw.Write(payload)
	return err
}

func writeTarFile(ctx context.Context, tw *tar.Writer, name, path string, mode os.FileMode) error {
	_, err := writeTarFileTail(ctx, tw, name, path, mode, 0)
	return err
}

func writeTarFileTail(ctx context.Context, tw *tar.Writer, name, path string, mode os.FileMode, maxBytes int64) (bool, error) {
	file, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		return false, err
	}
	if info.IsDir() {
		return false, fmt.Errorf("%s is a directory", path)
	}

	size := info.Size()
	offset := int64(0)
	truncated := false
	if maxBytes > 0 && size > maxBytes {
		offset = size - maxBytes
		size = maxBytes
		truncated = true
	}
	if offset > 0 {
		if _, err := file.Seek(offset, io.SeekStart); err != nil {
			return false, err
		}
	}
	if err := tw.WriteHeader(&tar.Header{
		Name:    name,
		Mode:    int64(mode),
		Size:    size,
		ModTime: info.ModTime(),
	}); err != nil {
		return false, err
	}
	if _, err := io.CopyN(tw, transfer.Reader(ctx, file, transfer.Read, ""), size); err != nil {
		return false, err
	}
	return truncated, nil
}

func isRegularTarEntry(hdr *tar.Header) bool {
	return hdr.Typeflag == tar.TypeReg || hdr.Typeflag == 0
}

func cloneBackupFileIfPresent(ctx context.Context, src, dest string) (bool, error) {
	info, err := os.Stat(src)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	if info.IsDir() {
		return false, fmt.Errorf("source %s is a directory", src)
	}
	if err := reflinkCloneFile(ctx, src, dest); err != nil {
		return false, err
	}
	return true, nil
}

func prepareStagedRestoreFile(ctx context.Context, src, dest string, mode os.FileMode) (stagedRestoreFile, error) {
	if _, err := os.Stat(src); err != nil {
		return stagedRestoreFile{}, err
	}
	return stageRestoreFile(dest, mode, func(tmp *os.File) error {
		return reflinkCloneFile(ctx, src, tmp.Name())
	})
}

// Both tar and raw block streams expand holes into zeros. The destination
// must be a new file; finish with Truncate to preserve a trailing hole.
type sparseImage struct {
	file *os.File
	size int64
}

// Store parts can span 16 MiB. Keep the same hole granularity as tar imports.
var zeroBlock [128 << 10]byte

func (s *sparseImage) Write(data []byte) (int, error) {
	for off := 0; off < len(data); off += len(zeroBlock) {
		b := data[off:min(off+len(zeroBlock), len(data))]
		if !bytes.Equal(b, zeroBlock[:len(b)]) {
			if n, err := s.file.WriteAt(b, s.size); err != nil {
				return off + n, err
			}
		}
		s.size += int64(len(b))
	}
	return len(data), nil
}

func copySparse(ctx context.Context, dst *os.File, src io.Reader) error {
	s := &sparseImage{file: dst}
	if _, err := io.CopyBuffer(transfer.Writer(ctx, s, transfer.Write, ""), src, make([]byte, len(zeroBlock))); err != nil {
		return err
	}
	return dst.Truncate(s.size)
}

func stageRestoreFile(dest string, mode os.FileMode, write func(*os.File) error) (stagedRestoreFile, error) {
	if err := os.MkdirAll(filepath.Dir(dest), 0o770); err != nil {
		return stagedRestoreFile{}, fmt.Errorf("create destination directory: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(dest), ".srv-restore-*")
	if err != nil {
		return stagedRestoreFile{}, fmt.Errorf("create temporary restore file: %w", err)
	}
	tmpPath := tmp.Name()
	if err := write(tmp); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return stagedRestoreFile{}, fmt.Errorf("write temporary restore file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return stagedRestoreFile{}, fmt.Errorf("close temporary restore file: %w", err)
	}
	if mode != 0 {
		if err := os.Chmod(tmpPath, mode); err != nil {
			_ = os.Remove(tmpPath)
			return stagedRestoreFile{}, fmt.Errorf("set restored file permissions: %w", err)
		}
	}
	return stagedRestoreFile{dest: dest, tmp: tmpPath}, nil
}

type importProgressReader struct {
	src       io.Reader
	name      string
	total     int64
	completed int64
	progress  func(ImportProgress)
}

func (r *importProgressReader) Read(p []byte) (int, error) {
	n, err := r.src.Read(p)
	if n > 0 {
		r.completed += int64(n)
		r.progress(ImportProgress{Name: r.name, CompletedBytes: r.completed, TotalBytes: r.total})
	}
	return n, err
}

func commitStagedRestoreFiles(files []stagedRestoreFile) ([]replacedRestoreFile, error) {
	replaced := make([]replacedRestoreFile, 0, len(files))
	rollback := func(commitErr error) ([]replacedRestoreFile, error) {
		if rollbackErr := rollbackCommittedRestoreFiles(replaced); rollbackErr != nil {
			// Keep every remaining recovery copy when rollback is uncertain.
			return nil, errors.Join(commitErr, rollbackErr)
		}
		return nil, errors.Join(commitErr, cleanupReplacedRestoreFiles(replaced))
	}

	for _, file := range files {
		replacedFile, err := moveAsideRestoreDestination(file.dest)
		if err != nil {
			return rollback(err)
		}
		replaced = append(replaced, replacedFile)
		if err := os.Rename(file.tmp, file.dest); err != nil {
			return rollback(fmt.Errorf("replace %s: %w", file.dest, err))
		}
	}
	return replaced, nil
}

func rollbackCommittedRestoreFiles(files []replacedRestoreFile) error {
	var errs []error
	for i := len(files) - 1; i >= 0; i-- {
		file := files[i]
		if file.hadFile {
			// Rename directly over the replacement: failure must leave both the
			// destination and the recovery hardlink untouched.
			if err := os.Rename(file.original, file.dest); err != nil {
				errs = append(errs, fmt.Errorf("restore original destination %s from recovery copy %s: %w", file.dest, file.original, err))
			}
		} else if err := os.Remove(file.dest); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, fmt.Errorf("remove restored destination %s: %w", file.dest, err))
		}
	}
	return errors.Join(errs...)
}

// Call only after a successful commit or a fully successful rollback. Renaming
// two links to the same inode can leave the recovery link in place.
func cleanupReplacedRestoreFiles(files []replacedRestoreFile) error {
	var errs []error
	for _, file := range files {
		if !file.hadFile {
			continue
		}
		if err := os.Remove(file.original); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, fmt.Errorf("remove rollback copy %s: %w", file.original, err))
		}
	}
	return errors.Join(errs...)
}

func moveAsideRestoreDestination(dest string) (replacedRestoreFile, error) {
	info, err := os.Stat(dest)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return replacedRestoreFile{dest: dest}, nil
		}
		return replacedRestoreFile{}, fmt.Errorf("stat existing destination %s: %w", dest, err)
	}
	if info.IsDir() {
		return replacedRestoreFile{}, fmt.Errorf("existing destination %s is a directory", dest)
	}

	tmp, err := os.CreateTemp(filepath.Dir(dest), ".srv-restore-old-*")
	if err != nil {
		return replacedRestoreFile{}, fmt.Errorf("reserve rollback path for %s: %w", dest, err)
	}
	original := tmp.Name()
	if err := tmp.Close(); err != nil {
		_ = os.Remove(original)
		return replacedRestoreFile{}, fmt.Errorf("close rollback path for %s: %w", dest, err)
	}
	if err := os.Remove(original); err != nil && !errors.Is(err, os.ErrNotExist) {
		return replacedRestoreFile{}, fmt.Errorf("prepare rollback path for %s: %w", dest, err)
	}
	if err := os.Link(dest, original); err != nil {
		return replacedRestoreFile{}, fmt.Errorf("link existing destination %s for rollback: %w", dest, err)
	}
	return replacedRestoreFile{dest: dest, original: original, hadFile: true}, nil
}
