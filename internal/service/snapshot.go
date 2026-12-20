package service

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"srv/internal/hostbackup"
	"srv/internal/model"
	"srv/internal/provision"
	"srv/internal/storage"
	"srv/internal/transfer"
	"srv/internal/vmrunner"
)

const btrfsSubvolumeRootInode = 256

var (
	errSnapshotInProgress = errors.New("snapshot in progress; try again once the current snapshot completes")
	snapshotNow           = func() time.Time { return time.Now().UTC() }
)

type commandGateLease struct {
	app      *App
	snapshot bool
	released bool
}

type dataSnapshotInfo struct {
	ID        string
	Path      string
	CreatedAt time.Time
}

func (a *App) beginCommand() (*commandGateLease, error) {
	return a.enterGate(false)
}

// Streaming commands may have released their lease long before the audit.
// Join the next drain under the same lock that observes the barrier lifting.
func (a *App) beginAudit() *commandGateLease {
	lease, _ := a.enterGate(true)
	return lease
}

func (a *App) enterGate(wait bool) (*commandGateLease, error) {
	a.commandMu.Lock()
	defer a.commandMu.Unlock()
	if a.commandCond == nil {
		a.commandCond = sync.NewCond(&a.commandMu)
	}
	for a.snapshotOn {
		if !wait {
			return nil, errSnapshotInProgress
		}
		a.commandCond.Wait()
	}
	a.inFlight++
	return &commandGateLease{app: a}, nil
}

// A cutover must still admit source and target commands. Snapshot promotion
// would reject them while waiting for the reservation itself to drain.
func (a *App) beginCutover() (release func(), err error) {
	a.commandMu.Lock()
	defer a.commandMu.Unlock()
	if a.snapshotOn || a.cutoverOn {
		return nil, errors.New("host busy with snapshot or cutover")
	}
	a.cutoverOn = true
	return func() {
		a.commandMu.Lock()
		a.cutoverOn = false
		a.commandMu.Unlock()
	}, nil
}

func (l *commandGateLease) PromoteToSnapshot(ctx context.Context) error {
	if l == nil || l.app == nil {
		return errors.New("snapshot gate is unavailable")
	}
	a := l.app
	a.commandMu.Lock()
	defer a.commandMu.Unlock()
	if l.released {
		return errors.New("command gate lease already released")
	}
	if l.snapshot {
		return nil
	}
	if a.snapshotOn {
		return errSnapshotInProgress
	}
	if a.cutoverOn {
		return errors.New("migration cutover in progress; retry snapshot")
	}

	a.snapshotOn = true
	a.inFlight--
	notifyStop := context.AfterFunc(ctx, func() {
		a.commandMu.Lock()
		defer a.commandMu.Unlock()
		a.commandCond.Broadcast()
	})
	defer notifyStop()

	for a.inFlight > 0 {
		if err := ctx.Err(); err != nil {
			a.snapshotOn = false
			a.inFlight++
			a.commandCond.Broadcast()
			return err
		}
		a.commandCond.Wait()
	}

	l.snapshot = true
	return nil
}

func (l *commandGateLease) Release() {
	if l == nil || l.app == nil {
		return
	}
	a := l.app
	a.commandMu.Lock()
	defer a.commandMu.Unlock()
	if l.released {
		return
	}
	l.released = true
	if l.snapshot {
		a.snapshotOn = false
		a.commandCond.Broadcast()
		return
	}
	a.inFlight--
	if a.inFlight == 0 {
		a.commandCond.Broadcast()
	}
}

func (a *App) cmdSnapshot(ctx context.Context, args []string, lease *commandGateLease) (commandResult, error) {
	ctx, err := a.snapshotContext(ctx, args)
	if err != nil {
		return commandFailure(2, err)
	}
	if err := lease.PromoteToSnapshot(ctx); err != nil {
		return commandResult{stderr: fmt.Sprintf("snapshot create: %v\n", err), exitCode: 1}, err
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	info, err := a.createDataSnapshot(ctx)
	if err != nil {
		return commandResult{stderr: fmt.Sprintf("snapshot create: %v\n", err), exitCode: 1}, err
	}
	if a.log != nil {
		a.log.Info("created local data snapshot", "snapshot_id", info.ID, "path", info.Path)
	}

	stdout := fmt.Sprintf(
		"snapshot-created: %s\npath: %s\ncreated-at: %s\nconsistency: control-plane consistent; stopped guests fully safe; running guests crash-consistent per disk only (not across disks)\n",
		info.ID,
		info.Path,
		info.CreatedAt.Format(time.RFC3339),
	)
	return commandResult{stdout: stdout, exitCode: 0}, nil
}

func (a *App) createDataSnapshot(ctx context.Context) (dataSnapshotInfo, error) {
	// External backups also enter here via snapshot create. Check after the
	// command drain so no rootfs move can race the capture.
	instances, err := a.provisioner.SnapshotInstances(ctx)
	if err != nil {
		return dataSnapshotInfo{}, err
	}
	dataDir := a.cfg.DataDirAbs()
	if err := ensureBtrfsSubvolume(dataDir); err != nil {
		return dataSnapshotInfo{}, err
	}
	// A nested archive subvolume is essential: otherwise each root snapshot
	// would capture the manifests and directories of all preceding bundles.
	archive := a.cfg.SnapshotsDir()
	if _, err := os.Lstat(archive); errors.Is(err, os.ErrNotExist) {
		output, err := exec.CommandContext(ctx, "btrfs", "subvolume", "create", archive).CombinedOutput()
		if err != nil {
			return dataSnapshotInfo{}, fmt.Errorf("create snapshot archive: %w: %s", err, output)
		}
	}
	if err := ensureBtrfsSubvolume(archive); err != nil {
		return dataSnapshotInfo{}, fmt.Errorf("snapshot archive must be a dedicated subvolume (migrate any legacy archive first): %w", err)
	}
	if err := a.provisioner.ReapSnapshotBackupStages(ctx, instances); err != nil {
		return dataSnapshotInfo{}, fmt.Errorf("reap interrupted backups: %w", err)
	}
	paths, err := inventorySnapshotDisks(dataDir, snapshotSubvolume, instances...)
	if err != nil {
		return dataSnapshotInfo{}, err
	}
	var blocks, roots []model.Instance
	var capture bool
	for _, inst := range instances {
		if inst.RootFSBinding.Managed() {
			roots = append(roots, inst)
		}
		if inst.State == model.StateDeleted {
			continue
		}
		volumes, err := a.provisioner.ListVolumes(inst.Name)
		if err != nil {
			return dataSnapshotInfo{}, err
		}
		prepare := inst.RootFSBinding.Managed()
		capture = capture || prepare
		for _, v := range volumes {
			if v.NeedsOfflineBackup() && (inst.State != model.StateStopped || inst.FirecrackerPID != 0) {
				return dataSnapshotInfo{}, fmt.Errorf("stop VM %q before snapshotting offline volume %q", inst.Name, v.ID)
			}
			capture = capture || v.Block.Token != "" && v.BackupPolicy != "exclude"
			prepare = prepare || v.Block.Token != "" || v.BackupPolicy != ""
		}
		if prepare {
			blocks = append(blocks, inst)
		}
	}
	if capture {
		var release func()
		ctx, release, err = storage.AcquirePayload(ctx, dataDir)
		if err != nil {
			return dataSnapshotInfo{}, err
		}
		defer release()
	}
	runner := vmrunner.NewClient(a.cfg.VMRunnerSocketPath)
	materialize := len(blocks) != 0 || len(roots) != 0
	snapshot := func(ctx context.Context, source, target string) error {
		// Local LV backups seal their volume tree as a separate, service-owned
		// subvolume. As with its original seal, no privileged runner is needed.
		if source != dataDir && filepath.Base(source) == "volumes" {
			if err := storage.SnapshotSubvolume(ctx, source, target, true); err != nil {
				return err
			}
			return storage.RequireReadonly(ctx, target)
		}
		// Root-only offline snapshots need no runner when there are no devices.
		if os.Geteuid() == 0 && !materialize {
			return createReadonlyBtrfsSnapshot(ctx, source, target)
		}
		rel, err := filepath.Rel(dataDir, source)
		if err != nil {
			return err
		}
		stage := filepath.Base(filepath.Dir(target))
		writable := source == dataDir && materialize
		if err := runner.CreateSnapshot(ctx, stage, rel, filepath.Base(target), writable); err != nil {
			return fmt.Errorf("create snapshot of %s: %w", rel, err)
		}
		if writable {
			id, err := snapshotUUID(ctx, target)
			if err != nil {
				return err
			}
			for _, inst := range blocks {
				if err := a.provisioner.MaterializeSnapshotInstance(ctx, target, inst); err != nil {
					return err
				}
			}
			if err := hostbackup.BindSnapshotImages(ctx, target, roots); err != nil {
				return err
			}
			// Seal the original root in place: a second snapshot would have
			// the staging UUID as its parent, breaking host backup lineage.
			if err := runner.SealSnapshot(ctx, stage, id); err != nil {
				return fmt.Errorf("seal snapshot root: %w", err)
			}
			current, err := snapshotUUID(ctx, target)
			if err != nil {
				return err
			}
			if current != id {
				return errors.New("snapshot root identity changed while sealing")
			}
		}
		return storage.RequireReadonly(ctx, target)
	}
	// With rollback journaling, drained commits are already in app.db.
	return createSnapshotBundle(ctx, dataDir, archive, paths, snapshotNow(), snapshot, syncPathFilesystem, snapshotUUID)
}

type snapshotComponent = hostbackup.Component

func snapshotUUID(ctx context.Context, path string) (string, error) {
	id, err := storage.InspectSubvolume(ctx, path)
	return id.UUID, err
}

type snapshotManifest = hostbackup.Manifest

func snapshotSubvolume(path string) (bool, error) {
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		return false, err
	}
	return st.Ino == btrfsSubvolumeRootInode && st.Mode&unix.S_IFMT == unix.S_IFDIR, nil
}

// Legacy rootfs files remain in the root component until lazy migration. Never
// choose between two layouts or capture an unresolved migration as complete.
func snapshotDiskImage(dir string, allowLegacy bool, isSubvolume func(string) (bool, error)) (string, error) {
	return snapshotDiskLayout(dir, allowLegacy, false, isSubvolume)
}

func snapshotDiskLayout(dir string, allowLegacy, managedRoot bool, isSubvolume func(string) (bool, error)) (string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	for _, entry := range entries {
		if entry.Name() == "cold-disk.json" {
			return "", fmt.Errorf("snapshot inventory: cold disk marker at %s; hydrate and purge remote state first", dir)
		}
		if entry.Name() == "disk-migration.json" || strings.HasPrefix(entry.Name(), ".disk-migration-") || strings.HasPrefix(entry.Name(), ".disk-journal-") {
			return "", fmt.Errorf("snapshot inventory: pending disk migration at %s", dir)
		}
	}
	disk := filepath.Join(dir, "disk")
	legacy := filepath.Join(dir, "rootfs.img")
	_, diskErr := os.Lstat(disk)
	_, legacyErr := os.Lstat(legacy)
	if diskErr != nil && !errors.Is(diskErr, os.ErrNotExist) {
		return "", diskErr
	}
	if legacyErr != nil && !errors.Is(legacyErr, os.ErrNotExist) {
		return "", legacyErr
	}
	var image string
	switch {
	case managedRoot:
		if diskErr == nil || legacyErr == nil {
			return "", fmt.Errorf("snapshot inventory: unexpected image alongside managed root at %s", dir)
		}
		return filepath.Join(disk, "rootfs.img"), nil
	case diskErr == nil && legacyErr == nil:
		return "", fmt.Errorf("snapshot inventory: ambiguous dual disk layout at %s", dir)
	case diskErr == nil:
		ok, err := isSubvolume(disk)
		if err != nil || !ok {
			return "", fmt.Errorf("snapshot inventory: %s requires a disk subvolume (probe: %v)", dir, err)
		}
		image = filepath.Join(disk, "rootfs.img")
	case legacyErr == nil && allowLegacy:
		image = legacy
	default:
		return "", fmt.Errorf("snapshot inventory: missing disk at %s", dir)
	}
	info, err := os.Lstat(image)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return "", fmt.Errorf("snapshot inventory: missing or invalid rootfs at %s", image)
	}
	return image, nil
}

func snapshotJailer(root string) string {
	if base := os.Getenv("SRV_JAILER_BASE_DIR"); base != "" {
		if rel, err := filepath.Rel(root, base); err == nil && filepath.IsLocal(rel) && rel != "." {
			return rel
		}
		return ""
	}
	return "jailer"
}

// BTRFS_IOC_GET_SUBVOL_ROOTREF lists direct child subvolumes even beneath
// directories srv cannot read. The archive's own children are not returned.
func checkSnapshotRootRefs(root string, disks []string) error {
	expected := make(map[string]bool, len(disks)+1)
	for _, path := range append(disks, ".snapshots") {
		id, err := storage.InspectSubvolume(context.Background(), filepath.Join(root, path))
		if err != nil {
			return err
		}
		expected[id.ID] = true
	}
	f, err := storage.OpenNoSymlinks(root, unix.O_RDONLY|unix.O_DIRECTORY)
	if err != nil {
		return err
	}
	defer f.Close()
	// linux/btrfs.h: btrfs_ioctl_get_subvol_rootref_args. On EOVERFLOW
	// the kernel fills the page and advances MinTreeID for the next call.
	var refs struct {
		MinTreeID uint64
		Items     [255]struct{ TreeID, DirID uint64 }
		Count     uint8
		_         [7]byte
	}
	const getRefs = 0xc0000000 | (unsafe.Sizeof(refs) << 16) | (0x94 << 8) | 61
	for {
		_, _, errno := unix.Syscall(unix.SYS_IOCTL, f.Fd(), getRefs, uintptr(unsafe.Pointer(&refs)))
		if errno != 0 && errno != unix.EOVERFLOW {
			return errno
		}
		for _, ref := range refs.Items[:refs.Count] {
			id := strconv.FormatUint(ref.TreeID, 10)
			if !expected[id] {
				return fmt.Errorf("unsupported nested subvolume ID %s", id)
			}
			delete(expected, id)
		}
		if errno == 0 {
			break
		}
	}
	if len(expected) != 0 {
		return errors.New("missing nested subvolume reference")
	}
	return nil
}

// Inventory the live tree, never the archive. Unknown subvolumes, mounts,
// symlinked managed paths and missing disks fail closed rather than silently
// producing an incomplete disaster-recovery bundle.
func inventorySnapshotDisks(root string, isSubvolume func(string) (bool, error), instances ...model.Instance) ([]string, error) {
	pending := make(map[string]model.Instance)
	for _, inst := range instances {
		if inst.State != model.StateDeleted {
			pending[filepath.Join(root, "instances", inst.Name)] = inst
		}
	}
	var paths []string
	jailer := snapshotJailer(root)
	var skippedRuntime bool
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(root, path)
		if err != nil || rel == "." {
			return err
		}
		parts := strings.Split(rel, string(filepath.Separator))
		if len(parts) == 3 && parts[0] == "backups" && parts[2] == ".pending" {
			return fmt.Errorf("snapshot inventory: unresolved backup stage at %s", rel)
		}
		if len(parts) == 3 && parts[0] == "instances" {
			for _, prefix := range []string{".srv-volumes-", ".copy-", ".binding-", ".block-intent-", ".policy-", ".offsite-"} {
				if strings.HasPrefix(parts[2], prefix) {
					return fmt.Errorf("snapshot inventory: unresolved volume stage at %s", rel)
				}
			}
		}
		managed := parts[0] == "instances" || parts[0] == "templates" || parts[0] == "backups" || parts[0] == "image-bases"
		depth := 3
		if parts[0] == "instances" || parts[0] == "image-bases" {
			depth = 2
		}
		storagePath := managed && (len(parts) <= depth || parts[depth] == "disk" || parts[depth] == "rootfs.img" || parts[depth] == "volumes")
		if entry.Type()&os.ModeSymlink != 0 && (storagePath || rel == ".snapshots") {
			return fmt.Errorf("snapshot inventory: symlink at %s", rel)
		}
		if !entry.IsDir() {
			return nil
		}
		var st unix.Stat_t
		if err := unix.Lstat(path, &st); err != nil {
			return err
		}
		subvol, err := isSubvolume(path)
		if err != nil {
			return err
		}
		var parent unix.Stat_t
		if err := unix.Stat(filepath.Dir(path), &parent); err != nil {
			return err
		}
		// Btrfs assigns a distinct st_dev to each subvolume. A non-subvolume
		// device boundary, however, is an unsupported mounted directory.
		if !subvol && st.Dev != parent.Dev {
			return fmt.Errorf("snapshot inventory: foreign filesystem at %s", rel)
		}
		if rel == ".snapshots" {
			if !subvol {
				return errors.New("snapshot archive is not a subvolume")
			}
			return filepath.SkipDir
		}
		if managed && len(parts) == depth {
			if parts[0] == "image-bases" {
				digest, err := hex.DecodeString(parts[1])
				if err != nil || len(digest) != 32 || parts[1] != strings.ToLower(parts[1]) {
					return fmt.Errorf("snapshot inventory: unsupported image base %s", rel)
				}
			}
			inst, known := pending[path]
			expected, err := snapshotDiskLayout(path, parts[0] != "image-bases", inst.RootFSBinding.Managed(), isSubvolume)
			if err != nil {
				return err
			}
			if known && inst.RootFSPath != expected {
				return fmt.Errorf("snapshot inventory: instance %q disk is noncanonical", inst.Name)
			}
			delete(pending, path)
		}
		if subvol {
			if managed && len(parts) == depth+1 && parts[0] == "backups" && parts[depth] == "volumes" {
				if volumes, err := provision.ReadVolumes(path); err != nil || len(volumes) == 0 {
					return fmt.Errorf("snapshot inventory: invalid backup volumes at %s: %v", rel, err)
				}
			} else if !managed || len(parts) != depth+1 || parts[depth] != "disk" {
				return fmt.Errorf("snapshot inventory: unsupported nested subvolume %s", rel)
			}
			paths = append(paths, rel)
		}
		// The runner creates its receipts directory (and, if absent, its
		// parent) as root:0700. Check the filesystem inventory instead.
		if !managed && jailer != "" && (rel == jailer || rel == jailer+"/.start-receipts") && st.Uid == 0 && st.Mode&0777 == 0700 {
			skippedRuntime = true
			return filepath.SkipDir
		}
		return nil // also inspect disk interiors for unsupported nested subvolumes
	})
	if err == nil && len(pending) != 0 {
		return nil, errors.New("snapshot inventory: missing instance directory")
	}
	if err == nil && skippedRuntime {
		if err := checkSnapshotRootRefs(root, paths); err != nil {
			return nil, fmt.Errorf("snapshot inventory: check nested subvolumes under %s: %w", jailer, err)
		}
	}
	return paths, err
}

func createSnapshotBundle(ctx context.Context, dataDir, archive string, disks []string, createdAt time.Time,
	snapshot func(context.Context, string, string) error, syncFS func(string) error,
	inspectUUID func(context.Context, string) (string, error)) (dataSnapshotInfo, error) {
	id := createdAt.Format("20060102T150405.000000000Z")
	path := filepath.Join(archive, id)
	if _, err := os.Lstat(path); err == nil {
		return dataSnapshotInfo{}, fmt.Errorf("snapshot destination %s already exists", path)
	} else if !errors.Is(err, os.ErrNotExist) {
		return dataSnapshotInfo{}, fmt.Errorf("stat snapshot destination %s: %w", path, err)
	}
	stage, err := os.MkdirTemp(archive, ".incomplete-"+id+"-")
	if err != nil {
		return dataSnapshotInfo{}, err
	}
	// Leave failures identifiable for operator cleanup; RemoveAll cannot safely
	// remove readonly subvolumes, and must never be used for archive retention.
	m := snapshotManifest{Version: 1, ID: id, CreatedAt: createdAt, Jailer: snapshotJailer(dataDir),
		Components: []snapshotComponent{{Source: ".", Path: "root"}}}
	for i, disk := range disks {
		m.Components = append(m.Components, snapshotComponent{Source: disk, Path: fmt.Sprintf("disk-%06d", i)})
	}
	payload, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return dataSnapshotInfo{}, err
	}
	if err := os.WriteFile(filepath.Join(stage, "manifest.json"), payload, 0o600); err != nil {
		return dataSnapshotInfo{}, err
	}
	if err := syncFS(dataDir); err != nil {
		return dataSnapshotInfo{}, err
	}
	for i := range m.Components {
		component := &m.Components[i]
		if err := ctx.Err(); err != nil {
			return dataSnapshotInfo{}, err
		}
		source, target := filepath.Join(dataDir, component.Source), filepath.Join(stage, component.Path)
		component.SourceUUID, err = inspectUUID(ctx, source)
		if err != nil || component.SourceUUID == "" {
			return dataSnapshotInfo{}, fmt.Errorf("inspect source identity %s: %v", source, err)
		}
		if err := snapshot(ctx, source, target); err != nil {
			return dataSnapshotInfo{}, fmt.Errorf("incomplete bundle %s: %w", stage, err)
		}
		component.SnapshotUUID, err = inspectUUID(ctx, target)
		if err != nil || component.SnapshotUUID == "" || component.SnapshotUUID == component.SourceUUID {
			return dataSnapshotInfo{}, fmt.Errorf("inspect snapshot identity %s: %v", target, err)
		}
		after, err := inspectUUID(ctx, source)
		if err != nil || after != component.SourceUUID {
			return dataSnapshotInfo{}, fmt.Errorf("source identity changed during snapshot: %s", source)
		}
	}
	payload, err = json.MarshalIndent(m, "", "  ")
	if err != nil {
		return dataSnapshotInfo{}, err
	}
	if err := os.WriteFile(filepath.Join(stage, "manifest.json"), payload, 0o600); err != nil {
		return dataSnapshotInfo{}, err
	}
	if err := syncFS(stage); err != nil {
		return dataSnapshotInfo{}, err
	}
	if err := unix.Renameat2(unix.AT_FDCWD, stage, unix.AT_FDCWD, path, unix.RENAME_NOREPLACE); err != nil {
		return dataSnapshotInfo{}, err
	}
	if err := syncFS(archive); err != nil {
		return dataSnapshotInfo{}, fmt.Errorf("bundle %s published but durability unconfirmed: %w", path, err)
	}
	if err := ctx.Err(); err != nil {
		return dataSnapshotInfo{}, err
	}
	return dataSnapshotInfo{ID: id, Path: path, CreatedAt: createdAt}, nil
}

func (a *App) snapshotContext(ctx context.Context, args []string) (context.Context, error) {
	const usage = "usage: snapshot create [--automatic]"
	if len(args) != 2 && !(len(args) == 3 && args[2] == "--automatic") {
		return nil, errors.New(usage)
	}
	if args[1] != "create" {
		return nil, fmt.Errorf("unknown snapshot action %q\n%s", args[1], usage)
	}
	ctx = a.transferContext(ctx)
	if len(args) == 3 {
		ctx = transfer.WithPriority(ctx, transfer.Backup)
	}
	return ctx, nil
}

func ensureBtrfsSubvolume(path string) error {
	var fs unix.Statfs_t
	if err := unix.Statfs(path, &fs); err != nil {
		return fmt.Errorf("statfs %s: %w", path, err)
	}
	if fs.Type != unix.BTRFS_SUPER_MAGIC {
		return fmt.Errorf("SRV_DATA_DIR %s must be on btrfs; snapshot create requires a btrfs subvolume", path)
	}
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		return fmt.Errorf("stat %s: %w", path, err)
	}
	if st.Ino != btrfsSubvolumeRootInode {
		return fmt.Errorf("SRV_DATA_DIR %s must be a btrfs subvolume root; plain directories are not supported", path)
	}
	return nil
}

func syncPathFilesystem(path string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	if err := unix.Syncfs(int(file.Fd())); err != nil {
		return err
	}
	return nil
}

func createReadonlyBtrfsSnapshot(ctx context.Context, source, target string) error {
	cmd := exec.CommandContext(ctx, "btrfs", "subvolume", "snapshot", "-r", source, target)
	output, err := cmd.CombinedOutput()
	if err == nil {
		return nil
	}
	trimmed := strings.TrimSpace(string(output))
	if trimmed == "" {
		return fmt.Errorf("create readonly btrfs snapshot %s -> %s: %w", source, target, err)
	}
	return fmt.Errorf("create readonly btrfs snapshot %s -> %s: %w: %s", source, target, err, trimmed)
}
