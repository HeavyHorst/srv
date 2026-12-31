package vmrunner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"
	"srv/internal/diskhash"
	"srv/internal/storage"
)

type haRoundSources struct {
	files   []haCopyFile
	lvs     []*backupDisk
	changes []diskhash.Range
	origins []haImageIdentity
	stopped bool
}

// Keep reflinks on the instance filesystem even when the HA journal is on
// a separate mount. A private group is owned before the first subvolume cut.
func (s *Server) haRoundImages(binding string) string {
	return filepath.Join(filepath.Dir(s.config.InstancesDir), ".ha-round-"+binding)
}

func (s *Server) haRoundImage(binding string, i int) string {
	return filepath.Join(s.haRoundImages(binding), strconv.Itoa(i), "disk")
}

// Migration slots are shared with ordinary migration. Do not let an external
// round ID select another job's references, even on a failed first pin.
func haRoundLVGeneration(binding string) string {
	if binding == "" {
		return ""
	}
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("srv/ha-round/"+binding)).String()
}

// Fill the caller's preallocated disk slots in place: its deferred cleanup
// owns that slice even when only some of the pins succeed.
func (r *haRoundSources) pin(ctx context.Context, s *Server, q HARequest, proof *haRoundProof, old haRoundProof) error {
	var imageSize int64
	for _, d := range q.Disks {
		if d.Block.Token == "" {
			imageSize += d.Block.SizeBytes // checked by haCopyLayout
		} else {
			r.lvs = append(r.lvs, &backupDisk{generation: haRoundLVGeneration(proof.Binding), parent: haRoundLVGeneration(old.Binding), request: BlockRequest{Name: q.Name, ID: d.ID, Action: "snapshot", Block: d.Block}})
		}
	}
	if imageSize != 0 {
		root := s.haRoundImages(proof.Binding)
		available, err := storage.AvailableDiskSpace(filepath.Dir(root))
		if err != nil {
			return err
		}
		// Leave room for the live image and two fully divergent cuts.
		if imageSize > (available-storage.PackMetadataBytes-storage.DiskRuntimeFloorBytes)/3 {
			return errors.New("insufficient HA Btrfs snapshot capacity")
		}
		if err := os.Mkdir(root, 0700); err != nil {
			return err
		}
		if err := syncDirectory(filepath.Dir(root)); err != nil {
			return err
		}
	}
	if len(r.lvs) != 0 {
		if err := withBlockRegistry(ctx, unix.LOCK_EX, true, func(ctx context.Context, p blockPolicy, claims blockClaims) error {
			return r.pinLVs(ctx, p, claims, q, proof, old)
		}); err != nil {
			return err
		}
	}
	var base int64
	for i, d := range q.Disks {
		if err := ctx.Err(); err != nil {
			return err
		}
		if d.Block.Token == "" {
			if err := r.pinImage(ctx, s, q, i, base, proof, old); err != nil {
				return err
			}
		}
		base += d.Block.SizeBytes
	}
	return nil
}

var haDriveStat = os.Lstat

// Detached volumes have no jail slot. Count attached block devices too: the
// numbering is Firecracker's drive order, not the HA disk manifest index.
func (s *Server) openHARoundImage(q HARequest, i int, stopped bool) (*os.File, error) {
	d := q.Disks[i]
	src := OffsiteImageRequest{Name: q.Name, Size: d.Block.SizeBytes, Stage: "disk", ID: "rootfs.img"}
	if i != 0 {
		src.Stage, src.ID = filepath.Join("volumes", d.ID), "data.img"
	}
	f, err := src.openPinned(s.config.InstancesDir)
	if err == nil && stopped {
		// A read lease cannot be granted while any process has the file
		// open for writing. The name fence excludes new managed writers.
		if _, err := unix.FcntlInt(f.Fd(), unix.F_SETLEASE, unix.F_RDLCK); err != nil {
			f.Close()
			return nil, fmt.Errorf("HA image not idle: %w", err)
		}
		return f, nil
	}
	if err != nil || i != 0 && !d.Attached {
		return f, err
	}
	jail, err := resolveJailerRuntimePaths(s.config.JailerBaseDir, s.config.FirecrackerBinary, q.Name)
	if err != nil {
		f.Close()
		return nil, err
	}
	slot := 0
	for j, disk := range q.Disks[:i] {
		if j == 0 || disk.Attached {
			slot++
		}
	}
	mounted, err := haDriveStat(filepath.Join(jail.RootDir, fmt.Sprintf("drive-%d", slot)))
	pinned, statErr := f.Stat()
	if err != nil || statErr != nil || !os.SameFile(pinned, mounted) {
		f.Close()
		return nil, errors.Join(err, statErr, fmt.Errorf("HA image %s no longer matches jailed drive %d", d.ID, slot))
	}
	return f, nil
}

func (r *haRoundSources) pinImage(ctx context.Context, s *Server, q HARequest, i int, base int64, proof *haRoundProof, old haRoundProof) error {
	f, err := s.openHARoundImage(q, i, r.stopped)
	if err != nil {
		return err
	}
	defer f.Close()
	if r.origins != nil {
		id, err := haImageID(f)
		if err != nil || id != r.origins[i] {
			return errors.Join(err, errors.New("HA image replaced before snapshot"))
		}
	}
	var parent string
	if old.Binding != "" {
		parent = s.haRoundImage(old.Binding, i)
		if !old.Images[i].matches(ctx, parent) {
			return errors.New("HA Btrfs parent changed")
		}
	}
	path := s.haRoundImage(proof.Binding, i)
	ref, err := cloneOffsiteImage(ctx, f, parent, path)
	if err != nil {
		return err
	}
	if ref.Size != q.Disks[i].Block.SizeBytes || parent != "" && ref.Filesystem != old.Images[i].Filesystem {
		return errors.New("HA image geometry or filesystem changed")
	}
	proof.Images[i] = ref
	r.files[i].file, err = storage.OpenNoSymlinks(filepath.Join(path, "rootfs.img"), unix.O_RDONLY|unix.O_NONBLOCK)
	if err != nil {
		return err
	}
	if parent != "" {
		ranges, _, err := offsiteImageDelta(ctx, parent, path, old.Images[i].UUID, ref.UUID, ref.Size)
		if err == nil {
			for _, change := range ranges {
				change.Offset += base
				r.changes = append(r.changes, change)
			}
			return nil
		}
	}
	r.changes = append(r.changes, diskhash.Range{Offset: base, Length: ref.Size})
	return ctx.Err()
}

func (holds haPoolHolds) sourceAvailable(free int64, target, owner string) int64 {
	free = holds.available(free, target, owner, true)
	if h := holds[owner]; h.Pool == target && strings.Contains(target, "/") {
		free = max(0, free-h.Replica)
	}
	return free
}

// Account for all disks sharing a physical target before creating any LV.
// The budget includes thin metadata and rounds to allocation boundaries.
func (r *haRoundSources) pinLVs(ctx context.Context, p blockPolicy, claims blockClaims, q HARequest, proof *haRoundProof, old haRoundProof) error {
	holds, err := readPoolHolds(filepath.Dir(backupRegistry))
	if err != nil {
		return err
	}
	owner, _ := ctx.Value(haSnapshotOwner{}).(string)
	charge, finish := haPoolBudget(ctx, filepath.Dir(backupRegistry), func(free int64, target string) int64 {
		return holds.sourceAvailable(free, target, owner)
	})
	cow := make(map[string]int64)
	for _, d := range r.lvs {
		c, err := claims.haSnapshotOrigin(p, d.request)
		if err != nil {
			return err
		}
		need, err := charge(c.Target, c.Block.SizeBytes, true)
		if err != nil {
			return err
		}
		if !strings.Contains(c.Target, "/") {
			cow[c.Block.Token] = need
		}
	}
	if err := finish(); err != nil {
		return err
	}
	var base int64
	j := 0
	for i, disk := range q.Disks {
		start := base
		base += disk.Block.SizeBytes
		if disk.Block.Token == "" {
			continue
		}
		d := r.lvs[j]
		j++
		c := claims[disk.Block.Token]
		var err error
		if d.parent != "" && strings.Contains(c.Target, "/") && (old.Thin[i].Generation != d.parent || !slices.Contains(c.MigrationRefs[:], old.Thin[i])) {
			return errors.New("HA thin parent binding changed")
		}
		if r.stopped {
			err = d.pinFinalLV(ctx, c, old.Thin[i])
		} else if size := cow[c.Block.Token]; size != 0 {
			d.file, err = pinHAThick(ctx, claims, c, d.generation, size)
		} else {
			err = d.pinMigration(ctx, p, claims, true, nil)
		}
		r.files[i] = haCopyFile{file: d.file, pool: disk.Block.Storage}
		if err != nil {
			return err
		}
		if !r.stopped {
			proof.Thin[i] = d.ref
		}
		if !d.delta {
			r.changes = append(r.changes, diskhash.Range{Offset: start, Length: disk.Block.SizeBytes})
			continue
		}
		// applyMigration also turns removed thin mappings into reads.
		if err := d.applyMigration(ctx, func(_ io.ReaderAt, off, length int64) error {
			r.changes = append(r.changes, diskhash.Range{Offset: start + off, Length: length})
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

// After stop the name fence excludes managed writers. Hold the idle origin
// exclusively through readback. The sealed final index is never a live parent.
func (d *backupDisk) pinFinalLV(ctx context.Context, c blockClaim, parent backupRef) error {
	var err error
	d.file, err = c.open(ctx, false)
	if err != nil {
		return err
	}
	// Buffered guest writes can be readable before DM reports the mapping.
	if err := d.file.Sync(); err != nil {
		return err
	}
	var pool thinPool
	d.ref, pool, err = c.finalOrigin(ctx)
	if err != nil || d.ref.ThinID == 0 {
		return err // thick: compare every block
	}
	c.SnapshotToken = parent.Token
	left, err := c.backupIdentity(ctx, pool, d.parent, false)
	if err != nil || left != parent || left.ThinID == d.ref.ThinID {
		return errors.Join(err, errors.New("HA final thin parent changed"))
	}
	d.ranges, d.delta, err = pool.delta(ctx, blockDir, left, d.ref, &d.probe)
	return err
}

func (c blockClaim) finalOrigin(ctx context.Context) (backupRef, thinPool, error) {
	ref := backupRef{Token: c.Block.Token, Identity: c.Identity, Size: c.Block.SizeBytes}
	if !strings.Contains(c.Target, "/") {
		return ref, thinPool{}, nil
	}
	pool, err := c.backupPool(ctx)
	if err != nil || pool.pressure {
		return ref, pool, errors.Join(err, errors.New("HA final thin pool unavailable"))
	}
	table, err := blockCommand(ctx, "dmsetup", "table", "-j", fmt.Sprint(unix.Major(c.Rdev)), "-m", fmt.Sprint(unix.Minor(c.Rdev)))
	if err != nil {
		return ref, pool, err
	}
	dev, id := thinOriginMapping(table, ref.Size)
	if id == 0 {
		return ref, pool, errors.New("invalid HA thin mapping")
	}
	uuid, err := os.ReadFile("/sys/dev/block/" + dev + "/dm/uuid")
	if err != nil || strings.TrimSpace(string(uuid)) != pool.uuid+"-tpool" {
		return ref, pool, errors.Join(err, errors.New("HA thin pool changed"))
	}
	ref.PoolUUID, ref.ThinID = pool.uuid, id
	return ref, pool, nil
}

func thinOriginMapping(table string, size int64) (string, int64) {
	// Require a single full-length thin target, with no external origin.
	f := strings.Fields(table)
	if len(f) != 5 || table != fmt.Sprintf("0 %d thin %s %s", size/512, f[3], f[4]) || strings.ContainsAny(f[3], "/.") {
		return "", 0
	}
	id, err := strconv.ParseUint(f[4], 10, 24)
	if err != nil || id == 0 {
		return "", 0
	}
	return f[3], int64(id)
}

// Ordinary migration reserves only 25% COW. Use the HA full-size margin and
// fixed chunk geometry, retaining the migration registry's crash recovery.
func pinHAThick(ctx context.Context, claims blockClaims, c blockClaim, generation string, cow int64) (*os.File, error) {
	if err := checkHAPoolFence(filepath.Dir(backupRegistry), c.Target); err != nil {
		return nil, err
	}
	origin, err := os.Open("/dev/" + c.lv())
	if err != nil {
		return nil, err
	}
	defer origin.Close()
	if err := c.inspect(ctx, int(origin.Fd()), 0, false, false); err != nil {
		return nil, err
	}
	c.SnapshotToken, c.SnapshotMigration = uuid.NewString(), generation
	claims[c.Block.Token] = c
	if err := atomicColdJSON(backupRegistry, claims, 0600); err != nil {
		return nil, err
	}
	snap := c.snapshotLV()
	if _, err := blockCommand(ctx, "lvcreate", "-y", "-s", "-p", "r", "-a", "y", "--addtag", "srv."+c.SnapshotToken, "-n", filepath.Base(snap.lv()), "-c", "64K", "-L", fmt.Sprintf("%dB", cow), c.lv()); err != nil {
		return nil, err
	}
	status, err := c.snapshotStatus(ctx)
	if err != nil {
		return nil, err
	}
	if err := status.healthy(); err != nil {
		return nil, err
	}
	snap.Identity = status.identity
	return snap.open(ctx, false)
}

func (r *haRoundSources) finish(ctx context.Context, s *Server, proof haRoundProof) error {
	if r.stopped && len(r.lvs) != 0 {
		err := withBlockRegistry(ctx, unix.LOCK_EX, true, func(ctx context.Context, p blockPolicy, claims blockClaims) error {
			for _, d := range r.lvs {
				c, err := claims.haSnapshotOrigin(p, d.request)
				if err != nil {
					return err
				}
				if err := c.inspect(ctx, int(d.file.Fd()), 0, true, false); err != nil {
					return err
				}
				if ref, _, err := c.finalOrigin(ctx); err != nil || ref != d.ref {
					return errors.Join(err, errors.New("HA final origin changed"))
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	if err := closeHACopyFiles(r.files); err != nil {
		return err
	}
	for i, ref := range proof.Images {
		if ref.UUID == "" {
			continue
		}
		path := s.haRoundImage(proof.Binding, i)
		if !ref.matches(ctx, path) {
			return errors.New("HA image changed during copy")
		}
		if err := syncDirectory(filepath.Dir(path)); err != nil {
			return err
		}
		if err := syncDirectory(s.haRoundImages(proof.Binding)); err != nil {
			return err
		}
	}
	if len(r.lvs) == 0 || r.stopped {
		return ctx.Err()
	}
	return withBlockRegistry(ctx, unix.LOCK_EX, true, func(ctx context.Context, p blockPolicy, claims blockClaims) error {
		for _, d := range r.lvs {
			if err := d.finishMigration(ctx, p, claims, backupRegistry); err != nil {
				return err
			}
		}
		return nil
	})
}
