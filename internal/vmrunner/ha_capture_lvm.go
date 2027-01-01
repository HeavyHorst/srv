package vmrunner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
	"srv/internal/storage"
	"srv/internal/transfer"
)

// The registry lock excludes allocators only while the runner (or a child)
// lives. Fence the resolved LVM target durably before publishing capturing.
// Aliases for the same pool share a fence. Never recover a stale fence here.
func haPoolFence(dir, target string) string {
	return filepath.Join(dir, "ha-capture-"+receiptKey(target)+".json")
}

func checkHAPoolFence(dir, target string) error {
	if _, err := os.Lstat(haPoolFence(dir, target)); !errors.Is(err, os.ErrNotExist) {
		return errors.Join(err, fmt.Errorf("HA capture fence for %s; manual recovery required", target))
	}
	return nil
}

type haPoolReservation struct{ Target, Journal, JobID string }

func (f haPoolReservation) verify(dir string) error {
	data, err := readBackupFile(haPoolFence(dir, f.Target))
	want, marshalErr := json.Marshal(f)
	if err != nil || marshalErr != nil || !bytes.Equal(data, want) {
		return errors.Join(err, marshalErr, errors.New("HA capture fence changed"))
	}
	return nil
}

func (f haPoolReservation) publish(dir string) error {
	if err := checkHAPoolFence(dir, f.Target); err != nil {
		return err
	}
	return atomicColdJSON(haPoolFence(dir, f.Target), f, 0600)
}

func (f haPoolReservation) release(dir string, intent *haBackupIntent) error {
	if intent.Cleared {
		return f.clear(dir, intent)
	}
	if intent.Phase != "reserved" {
		return errors.New("HA capture fence retained")
	}
	if err := f.verify(dir); err != nil {
		return err
	}
	return errors.Join(os.Remove(haPoolFence(dir, f.Target)), syncDirectory(dir))
}

type haCaptureCut func(context.Context, func(context.Context) ([]pinnedSnapshot, error)) error

// Only the resource and name locks and the durable pool fence span the upload.
// Never pass the cut's inherited lock context to the stream or teardown.
func (r blockRegistry) runHACapture(ctx context.Context, root string, b *haBackupIntent, cut haCaptureCut, stream func() error) error {
	err := r.withHACapacity(ctx, root, b, cut)
	if b.pins == nil {
		return err
	}
	if err == nil && ctx.Err() == nil {
		err = stream()
	}
	b.keepReference = b.keepReference && err == nil && ctx.Err() == nil && b.disks[0].pool.uuid != ""
	return errors.Join(err, r.finishHAStream(context.WithoutCancel(ctx), b), ctx.Err())
}

// Capture and recovery must bind the same replica paths and device identities.
// Only recovery can encounter a snapshot whose UUID is already journalled.
func (b *haBackupIntent) bindReplicas(registry string, p blockPolicy, claims blockClaims, pool string, lvs []haLV) ([]haCaptureDisk, error) {
	set := b.Binding.Set
	if len(lvs) == 0 || len(lvs) != len(b.Origins) || len(lvs) != len(set.Sizes) {
		return nil, errors.New("incomplete HA backup replica set")
	}
	disks := make([]haCaptureDisk, len(lvs))
	for i, lv := range lvs {
		c, err := haReplicaClaim(p, pool, set, i)
		if err != nil {
			return nil, err
		}
		o := &b.Origins[i]
		name, tag := b.snapshotNameTag(i)
		minimum, err := haReplicaSize(set.Sizes[i], 1)
		if err != nil || lv.Size < minimum || lv.UUID != o.UUID || lv.Path != "/dev/"+c.lv() ||
			o.Snapshot != name || o.Tag != tag || b.Phase == "reserved" && o.SnapshotUUID != "" {
			return nil, errors.New("HA backup replica changed")
		}
		c.Identity = "dm/uuid:LVM-" + o.VG + strings.ReplaceAll(o.UUID, "-", "")
		c.Block.SizeBytes, c.SnapshotToken = lv.Size, strings.TrimPrefix(o.Snapshot, "srv-")
		if err := claims.available(c); err != nil {
			return nil, err
		}
		disks[i] = haCaptureDisk{origin: c, receipt: o, registry: registry}
	}
	return disks, nil
}

func (r blockRegistry) lockHACapture(ctx context.Context, haRoot string, fn func(context.Context, blockPolicy, blockClaims) error) error {
	root, err := storage.OpenNoSymlinks(haRoot, unix.O_RDONLY|unix.O_DIRECTORY)
	if err != nil {
		return err
	}
	defer root.Close()
	// reserveHA may itself need the name lock we already hold.
	if err := unix.Flock(int(root.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return fmt.Errorf("HA reservation busy: %w", err)
	}
	ctx = storage.WithInheritedLock(ctx, root)
	return r.withLock(ctx, unix.LOCK_EX, true, fn)
}

// Only the durable pool fence spans freeze/thaw RPCs. Reacquire in the
// same order and rebind claims before creating any snapshots.
func (r blockRegistry) withHACapacity(ctx context.Context, haRoot string, intent *haBackupIntent, use haCaptureCut) error {
	d := intent.guard
	if d == nil || !d.live || d.node != d.set.Source || intent.Phase != "reserved" || len(d.lvs) != len(d.set.Sizes) {
		return errors.New("missing HA capture binding")
	}
	fence := haPoolReservation{Journal: filepath.Join(d.dir, "backup-v1.json"), JobID: intent.JobID}
	var disks []haCaptureDisk
	err := r.lockHACapture(ctx, haRoot, func(ctx context.Context, p blockPolicy, claims blockClaims) error {
		var err error
		disks, err = intent.bindReplicas(r.dir, p, claims, d.h.Data[d.node].Pool, d.lvs)
		if err != nil {
			return err
		}
		intent.keepReference = intent.keepReference && p.trackBackup(disks[0].origin.Target)
		if intent.ReferenceJob != "" && intent.keepReference {
			disks[0].parent = &haParentCut{ref: d.reference}
		}
		err = checkHACapacity(ctx, haRoot, d.set, disks)
		// A retained parent must not prevent a full scan which would fit
		// without it. Only retry admission before freeze, never on an
		// inventory, pressure or identity error.
		if intent.ReferenceJob != "" && (errors.Is(err, errHAReserve) || err == nil && !intent.keepReference) {
			if err := checkHAPoolFence(r.dir, disks[0].origin.Target); err != nil {
				return err
			}
			if err := d.reference.drop(ctx, d.dir, d.reference.replicaDisks(disks), claims); err != nil {
				return err
			}
			intent.ReferenceJob, disks[0].parent = "", nil
			err = checkHACapacity(ctx, haRoot, d.set, disks)
		}
		if err != nil {
			return err
		}
		intent.ReserveBytes = disks[0].remaining
		fence.Target = disks[0].origin.Target
		return fence.publish(r.dir)
	})
	if err != nil {
		return err
	}
	cleanup := context.WithoutCancel(ctx)
	started := false
	pin := func(ctx context.Context) ([]pinnedSnapshot, error) {
		if started || intent.Phase != "capturing" {
			return nil, errors.New("invalid HA capture phase")
		}
		started = true
		var pins []pinnedSnapshot
		err := r.lockHACapture(ctx, haRoot, func(ctx context.Context, p blockPolicy, claims blockClaims) error {
			if err := fence.verify(r.dir); err != nil {
				return err
			}
			fresh, err := intent.bindReplicas(r.dir, p, claims, d.h.Data[d.node].Pool, d.lvs)
			if err != nil || fresh[0].origin.Target != fence.Target || intent.keepReference && !p.trackBackup(fence.Target) {
				return errors.Join(err, errors.New("HA capture policy changed"))
			}
			fresh[0].pool, fresh[0].reserve, fresh[0].parent = disks[0].pool, disks[0].reserve, disks[0].parent
			disks = fresh
			if err := checkHACapacity(ctx, haRoot, d.set, disks); err != nil {
				return err
			}
			intent.ReserveBytes = min(intent.ReserveBytes, disks[0].remaining)
			if parent := disks[0].parent; parent != nil {
				if err := parent.ref.check(ctx, parent.ref.replicaDisks(disks), claims, ""); err != nil {
					return err
				}
			} else {
				for _, disk := range disks {
					if _, err := haReplicaUUID(ctx, disk.origin, d.set.RequestID); err != nil {
						return err
					}
				}
			}
			intent.disks = disks
			pins, err = intent.pinHALVs(ctx, disks, claims, fence.Journal, func() error {
				return r.withLock(cleanup, unix.LOCK_EX, false, func(ctx context.Context, _ blockPolicy, claims blockClaims) error {
					if err := fence.verify(r.dir); err != nil {
						return err
					}
					return intent.removeCut(ctx, disks, claims, d.dir)
				})
			})
			return err
		})
		return pins, err
	}
	err = use(ctx, pin)
	if intent.pins != nil {
		return err // finishHAStream owns teardown.
	}
	return errors.Join(err, r.withLock(cleanup, unix.LOCK_EX, false, func(context.Context, blockPolicy, blockClaims) error {
		return fence.release(r.dir, intent)
	}))
}

// The monitor has joined. Close all readers before waiting for another VM's
// registry operation. Never remove an LV with claims cached before the upload.
func (r blockRegistry) finishHAStream(ctx context.Context, b *haBackupIntent) error {
	if transfer.QEMUHAProbe {
		start := time.Now()
		defer func() { fmt.Printf("HA-CLEANUP %s elapsed_us=%d\n", b.ManifestID, time.Since(start).Microseconds()) }()
	}
	journal := filepath.Join(b.guard.dir, "backup-v1.json")
	err := b.markCleanup(journal)
	for _, pin := range slices.Backward(b.pins) {
		err = errors.Join(err, pin.file.Close())
	}
	fence := haPoolReservation{b.disks[0].origin.Target, journal, b.JobID}
	return r.withLock(ctx, unix.LOCK_EX, false, func(ctx context.Context, _ blockPolicy, claims blockClaims) error {
		if e := fence.verify(r.dir); e != nil {
			return errors.Join(err, e)
		}
		parent := b.disks[0].parent
		if err == nil && b.keepReference && (parent == nil || parent.gone.Load()) {
			if err := b.retainHAReference(ctx, claims); err != nil {
				return err
			}
		} else if err := errors.Join(err, b.removeCut(ctx, b.disks, claims, b.guard.dir)); err != nil {
			return err
		}
		return fence.clear(r.dir, b)
	})
}

func (b *haBackupIntent) removeCut(ctx context.Context, disks []haCaptureDisk, claims blockClaims, dir string) error {
	if parent := disks[0].parent; parent != nil && !parent.gone.Load() {
		return b.abortHADelta(ctx, dir, disks, claims, parent.ref)
	}
	var err error
	for _, disk := range slices.Backward(disks) {
		if e := claims.available(disk.origin); e != nil {
			err = errors.Join(err, e)
			continue
		}
		err = errors.Join(err, disk.remove(ctx, claims))
	}
	return errors.Join(err, verifyHAOrigins(ctx, disks))
}

type haCaptureDisk struct {
	registry string
	origin   blockClaim
	receipt  *haBackupOrigin
	cow      int64
	inactive bool // recovery only: activation-skipped thin snapshot, no mapper
	// The first disk retains the common pool binding and pre-cut reserve.
	pool      thinPool
	parent    *haParentCut
	reserve   int64
	remaining int64
}

// Use a single VG report for both the volume count and the rows. A partial
// inventory can neither bound other writers nor prove a snapshot is gone.
type haCaptureLV struct {
	id, pool, attr, origin, tags, descendants string
	size                                      int64
	poolUUID, thinID                          string
	dataPercent                               string
}

func (d haCaptureDisk) inventory(ctx context.Context) (map[string]haCaptureLV, error) {
	vg, _, _ := strings.Cut(d.origin.Target, "/")
	return haVGInventory(ctx, vg, d.receipt.VG)
}

// Monitoring reads all mappings in one report. Mutations pin the VG UUID
// up front and recheck each snapshot separately before acting on it.
func haVGInventory(ctx context.Context, vg, expected string) (map[string]haCaptureLV, error) {
	return readVGInventory(ctx, vg, expected, false)
}

func vgIdentityAndCount(ctx context.Context, vg string) (string, string, error) {
	row, err := blockCommand(ctx, "lvm", "vgs", "--noheadings", "--separator", ":", "-o", "vg_uuid,lv_count", vg)
	id, count, _ := strings.Cut(row, ":")
	if err == nil && !haLVMID.MatchString(id) {
		err = errors.New("invalid HA VG identity")
	}
	return id, count, err
}

func readVGInventory(ctx context.Context, vg, expected string, usage bool) (map[string]haCaptureLV, error) {
	columns := "vg_uuid,lv_count,lv_name,lv_uuid,pool_lv,lv_size,lv_attr,origin_uuid,lv_tags,lv_descendants"
	if usage {
		columns += ",data_percent"
	} else if expected == "" {
		columns += ",pool_lv_uuid,thin_id"
	}
	fields := strings.Count(columns, ",") + 1
	report, err := blockCommand(ctx, "lvs", "--noheadings", "--units", "b", "--nosuffix", "--separator", ":", "-o", columns, vg)
	if err != nil {
		return nil, err
	}
	if usage && report == "" {
		// An empty lvs report alone proves neither identity nor completeness.
		id, count, err := vgIdentityAndCount(ctx, vg)
		if err != nil || strings.ReplaceAll(id, "-", "") != expected || count != "0" {
			return nil, errors.Join(err, errors.New("unconfirmed empty VG inventory"))
		}
		return map[string]haCaptureLV{}, nil
	}
	rows := strings.Split(report, "\n")
	volumes := make(map[string]haCaptureLV, len(rows))
	for _, row := range rows {
		f := strings.Split(strings.TrimSpace(row), ":")
		if len(f) != fields || !haLVMID.MatchString(f[0]) || expected != "" && strings.ReplaceAll(f[0], "-", "") != expected || f[1] != strconv.Itoa(len(rows)) ||
			f[2] == "" || volumes[f[2]].id != "" || !haLVMID.MatchString(f[3]) || len(f[6]) != 10 {
			return nil, errors.New("invalid HA VG inventory")
		}
		size, err := strconv.ParseInt(f[5], 10, 64)
		if err != nil || size <= 0 || size%512 != 0 {
			return nil, errors.New("invalid HA VG volume size")
		}
		lv := haCaptureLV{id: f[3], pool: f[4], attr: f[6], origin: f[7], tags: f[8], descendants: f[9], size: size}
		if usage {
			lv.dataPercent = f[10]
		} else if expected == "" {
			lv.poolUUID, lv.thinID = "LVM-"+strings.ReplaceAll(f[0]+f[10], "-", ""), f[11]
		}
		volumes[f[2]] = lv
	}
	return volumes, nil
}

var errHAReserve = errors.New("insufficient HA snapshot reserve")

func checkHACapacity(ctx context.Context, root string, set HASet, disks []haCaptureDisk) error {
	c := disks[0].origin
	registry := disks[0].registry
	// Sample removal state before inventory: a concurrent delta cleanup
	// can finish between the report and the descendant check.
	parent := disks[0].parent
	if parent != nil && parent.gone.Load() {
		parent = nil
	}
	holds, err := readPoolHolds(registry)
	if err != nil {
		return err
	}
	// A receipt can discharge a thick promise only if its LV was visible
	// before measuring free extents. The pool fence excludes new writers.
	volumes, err := disks[0].inventory(ctx)
	if err != nil {
		return err
	}
	space, err := checkPoolSpace(ctx, registry, c.Target, nil)
	if err != nil || strings.ReplaceAll(space.VG.UUID, "-", "") != disks[0].receipt.VG {
		return errors.Join(err, errors.New("HA capture VG changed or unavailable"))
	}
	if space.Thin != nil {
		space.inventory = volumes
	}
	if err := space.prepare(ctx, false); err != nil {
		return err
	}
	// Charge replica journals below, not a second time from the ledger.
	for _, h := range holds {
		space.hold(h.Sources[c.Target])
	}
	unit := space.Unit
	// Keep the entry margin through the cut, including during upload.
	streaming := disks[0].receipt.SnapshotUUID != ""
	if !streaming {
		disks[0].reserve = max(disks[0].reserve, space.Budget.Remaining/10, 16<<20)
	}
	if disks[0].reserve < 16<<20 {
		return fmt.Errorf("lost HA operating reserve: %s", space.Budget)
	}
	_, pool, thin := strings.Cut(c.Target, "/")
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		r, err := readHARecord(filepath.Join(root, entry.Name()))
		if err != nil {
			return err
		}
		if r.Step == "retired" || r.Step == "purged" {
			continue
		}
		other := r.Request.Set
		key := haSpaceKey(other)
		if other.Topology != set.Topology || len(other.Sizes) == 0 || holds[key].Pool != "" && holds[key].Pool != c.Target {
			return errors.New("unknown HA storage promise")
		}
		need, err := r.outstandingReplica(space.poolSample, volumes)
		if err != nil {
			return err
		}
		space.hold(need)
		delete(holds, key)
	}
	for _, h := range holds {
		if h.Pool == c.Target {
			space.hold(h.Replica)
		}
	}
	if thin {
		// The pool sample bounds both data and metadata (64 bytes/chunk).
		// Reserve all virtual writes, including foreign volumes, DRBD
		// resync and pre-freeze growth of the origins themselves. Charge
		// the protected set separately below for a full rewrite after cut.
		// Recheck after the LV inventory and journal walk. Neither can
		// substitute for a fresh pressure and identity observation.
		initial, _ := space.Thin.backup(c.Target)
		p, err := c.readBackupPool(ctx)
		if err != nil || p.pressure || p != initial || disks[0].pool.uuid != "" && p != disks[0].pool {
			return errors.Join(err, errors.New("unsafe HA thin pool pressure"))
		}
		if !streaming {
			disks[0].pool = p
		}
	}
	for i, disk := range disks {
		lv := volumes[filepath.Base(disk.origin.lv())]
		o := disk.receipt
		if lv.id != o.UUID || lv.size != disk.origin.Block.SizeBytes || lv.pool != pool || volumes[o.Snapshot].id != o.SnapshotUUID {
			return errors.New("HA origin changed or snapshot already exists")
		}
		if streaming {
			tags := strings.Split(lv.tags, ",")
			if o.SnapshotUUID == "" || lv.origin != "" || !parent.matchesInventory(i, o, lv, volumes) || lv.attr[1] != 'w' || lv.attr[4] != 'a' || lv.attr[8] != '-' ||
				thin && (lv.attr[0] != 'V' || lv.attr[6:8] != "tz") || !thin && lv.attr[0] != 'o' ||
				!slices.Contains(tags, "srv."+disk.origin.Block.Token) || !slices.Contains(tags, "srv.request."+set.RequestID) {
				return errors.New("HA stream origin ownership or health changed")
			}
			// Exempt only a proven immutable cut, never the writable origin.
			snap := volumes[o.Snapshot]
			tags = strings.Split(snap.tags, ",")
			if snap.origin != o.UUID || snap.pool != pool || snap.descendants != "" || snap.attr[1] != 'r' || snap.attr[4] != 'a' || snap.attr[8] != '-' ||
				thin && (snap.attr[0] != 'V' || snap.size != lv.size) || !thin && (snap.attr[0] != 's' || snap.size < lv.size || snap.size > disk.cow) ||
				len(tags) != 2 || !slices.Contains(tags, o.Tag) || !slices.Contains(tags, "srv."+disk.origin.SnapshotToken) {
				return errors.New("HA stream snapshot ownership or health changed")
			}
			delete(volumes, o.Snapshot)
			continue
		}
		// Apply the replica margin again to the *backing* size. At a
		// fixed 64 KiB COW chunk this more than covers a 16-byte exception
		// per chunk, the header and the final metadata chunk.
		need, err := haReplicaSize(disk.origin.Block.SizeBytes, unit)
		if err != nil {
			return err
		}
		space.account(&space.Budget, &space.Budget.Demand, need, unit)
		if !thin {
			disks[i].cow = need
		}
	}
	if err := space.projectThin(volumes); err != nil {
		return err
	}
	// Remaining physical headroom after all promised writes, including
	// the operating margin we require to stay free.
	remaining := space.Budget.Remaining
	space.account(&space.Budget, &space.Budget.Reserve, disks[0].reserve, unit)
	if space.Budget.Overflow {
		return errors.New("HA capture budget overflow")
	}
	if err := space.admit(ctx); err != nil {
		return fmt.Errorf("%w in %s: %w", errHAReserve, c.Target, err)
	}
	disks[0].remaining = remaining
	return nil
}

// Return even unfinished handles: cleanup must wait for the guest thaw.
func (b *haBackupIntent) pinHALVs(ctx context.Context, disks []haCaptureDisk, claims blockClaims, path string, finish func() error) ([]pinnedSnapshot, error) {
	var pins []pinnedSnapshot
	for _, disk := range disks {
		o := disk.receipt
		args := []string{"-y", "-s", "-p", "r", "-a", "y", "-n", o.Snapshot, "--addtag", o.Tag, "--addtag", "srv." + disk.origin.SnapshotToken}
		if disk.cow == 0 {
			args = append(args, "-K")
		} else {
			args = append(args, "-c", "64K", "-L", fmt.Sprintf("%dB", disk.cow))
		}
		pins = append(pins, pinnedSnapshot{finish: finish})
		finish = nil // Close in reverse, then remove the entire set once.
		if _, err := blockCommand(ctx, "lvcreate", append(args, disk.origin.lv())...); err != nil {
			return pins, err
		}
		id, status, err := disk.status(context.WithoutCancel(ctx))
		if err != nil {
			return pins, err
		}
		o.SnapshotUUID = id
		if err := atomicColdJSON(path, b, 0600); err != nil {
			return pins, err
		}
		if err := status.healthy(); err != nil {
			return pins, err
		}
	}
	// Check the whole set after the last creation, not just each disk
	// at its own creation time. The kernel exports origin size even when
	// the classic snapshot's reported LV size is its COW allocation.
	for i, disk := range disks {
		_, status, err := disk.status(ctx)
		if err != nil {
			return pins, err
		}
		if err := status.healthy(); err != nil {
			return pins, err
		}
		snap := disk.origin.snapshotLV()
		snap.Identity = status.identity
		f, err := snap.open(ctx, false)
		if err != nil {
			return pins, err
		}
		pins[i].file = f
		if err := claims.available(snap); err != nil {
			return pins, err
		}
		if ro, err := unix.IoctlGetInt(int(f.Fd()), unix.BLKROGET); err != nil || ro != 1 {
			return pins, errors.New("HA snapshot kernel device not read-only")
		}
	}
	return pins, ctx.Err()
}

func (d haCaptureDisk) status(ctx context.Context) (string, lvSnapshotStatus, error) {
	var status lvSnapshotStatus
	report, err := blockCommand(ctx, "lvs", "--noheadings", "--units", "b", "--nosuffix", "--separator", ":", "-o", "vg_uuid,lv_uuid,origin_uuid,origin,lv_tags,pool_lv,lv_attr,data_percent,lv_size,lv_descendants", d.origin.snapshotLV().lv())
	if err != nil {
		return "", status, err
	}
	f := strings.Split(report, ":")
	o := d.receipt
	_, pool, thin := strings.Cut(d.origin.Target, "/")
	if len(f) != 10 || !haLVMID.MatchString(f[0]) || strings.ReplaceAll(f[0], "-", "") != o.VG || !haLVMID.MatchString(f[1]) || f[1] == o.UUID ||
		o.SnapshotUUID != "" && f[1] != o.SnapshotUUID || f[2] != o.UUID || f[3] != filepath.Base(d.origin.lv()) || f[5] != pool || f[9] != "" ||
		len(f[6]) != 10 || thin && f[6][0] != 'V' || !thin && f[6][0] != 's' {
		return "", status, errors.New("HA snapshot identity or relationship changed")
	}
	tags := strings.Split(f[4], ",")
	if len(tags) != 2 || !slices.Contains(tags, o.Tag) || !slices.Contains(tags, "srv."+d.origin.SnapshotToken) {
		return "", status, errors.New("HA snapshot tags changed")
	}
	size, err := strconv.ParseInt(f[8], 10, 64)
	if err != nil || thin && size != d.origin.Block.SizeBytes || !thin && (size < d.origin.Block.SizeBytes || size > d.cow) {
		return "", status, errors.New("HA snapshot size changed")
	}
	status.identity = "dm/uuid:LVM-" + o.VG + strings.ReplaceAll(f[1], "-", "")
	status.attr, status.percent = f[6], f[7]
	return f[1], status, nil
}

func (d haCaptureDisk) remove(ctx context.Context, claims blockClaims) error {
	snap := d.origin.snapshotLV()
	o := d.receipt
	if o.SnapshotUUID != "" {
		_, status, err := d.status(ctx)
		if err != nil {
			return err
		}
		if d.inactive {
			if status.attr != inactiveHAThin {
				return errors.New("inactive HA snapshot changed before removal")
			}
		} else if err := status.healthy(); err != nil || status.attr[5] != '-' {
			return errors.Join(err, errors.New("unsafe or busy HA snapshot"))
		}
		snap.Identity = status.identity
		if err := claims.available(snap); err != nil {
			return err
		}
		vg, pool, _ := strings.Cut(snap.Target, "/")
		selection := fmt.Sprintf("vg_name=%s && lv_name=%s && lv_uuid=%s && origin_uuid=%s && lv_tags={%s,srv.%s} && lv_descendants=[]", vg, o.Snapshot, o.SnapshotUUID, o.UUID, o.Tag, snap.Block.Token)
		if d.inactive {
			maps, err := haMapperReport(ctx)
			if err != nil {
				return err
			}
			if err := d.verifyOriginOnlyMappers(maps, snap); err != nil {
				return err
			}
			// An inactive device has no open count. Require inactivity again
			// inside LVM's lock, including the exact unopened attr and pool.
			selection += " && lv_active_locally=0 && lv_attr=" + inactiveHAThin + " && pool_lv=" + pool
		} else {
			selection += " && lv_device_open=0"
		}
		if _, err := blockCommand(ctx, "lvremove", "-y", "--select", selection); err != nil {
			return err
		}
	}
	return nil
}

func haMapperReport(ctx context.Context) (string, error) {
	return blockCommand(ctx, "dmsetup", "info", "-c", "--noheadings", "--separator", ":", "-o", "name,uuid,attr")
}

func (d haCaptureDisk) verifyOriginOnlyMappers(report string, snap blockClaim) error {
	if err := verifyBackupMapper(report, d.origin, "L--w", false, ""); err != nil {
		return err
	}
	return verifyBackupMapper(report, snap, "", false, "")
}

func verifyHAOrigins(ctx context.Context, disks []haCaptureDisk) error {
	volumes, err := disks[0].inventory(ctx)
	if err != nil {
		return err
	}
	report, err := haMapperReport(ctx)
	if err != nil {
		return err
	}
	for _, disk := range disks {
		if e := disk.verifyOrigin(ctx, volumes, report); e != nil {
			err = errors.Join(err, fmt.Errorf("%s: %w", disk.origin.lv(), e))
		}
	}
	return err
}

func (d haCaptureDisk) verifyOrigin(ctx context.Context, volumes map[string]haCaptureLV, report string) error {
	o := d.receipt
	lv := volumes[filepath.Base(d.origin.lv())]
	_, pool, thin := strings.Cut(d.origin.Target, "/")
	if lv.id != o.UUID || lv.size != d.origin.Block.SizeBytes || lv.pool != pool || lv.origin != "" || lv.descendants != "" || len(lv.attr) != 10 ||
		lv.attr[1] != 'w' || lv.attr[4] != 'a' || lv.attr[8] != '-' || thin && (lv.attr[0] != 'V' || lv.attr[6:8] != "tz") ||
		!thin && (lv.attr[0] != '-' || lv.attr[6] != '-') || volumes[o.Snapshot].id != "" {
		return errors.New("cannot confirm HA origin restoration")
	}
	for _, other := range volumes {
		if other.id == o.SnapshotUUID || other.origin == o.UUID {
			return errors.New("HA snapshot or descendant still present")
		}
	}
	snap := d.origin.snapshotLV()
	if o.SnapshotUUID != "" {
		snap.Identity = "dm/uuid:LVM-" + o.VG + strings.ReplaceAll(o.SnapshotUUID, "-", "")
	}
	if err := d.verifyOriginOnlyMappers(report, snap); err != nil {
		return err
	}
	status, err := blockCommand(ctx, "dmsetup", "status", "--noflush", d.origin.mapperName())
	if err != nil {
		return err
	}
	// A classic snapshot can leave the public mapper on snapshot-origin
	// even after the LV and its COW device have disappeared.
	var sector int64
	for row := range strings.Lines(status) {
		f := strings.Fields(row)
		if len(f) < 3 || f[0] != strconv.FormatInt(sector, 10) || thin && (f[2] != "thin" || len(f) != 5) || !thin && (f[2] != "linear" || len(f) != 3) {
			return errors.New("unexpected HA origin target")
		}
		if thin {
			_, mappedErr := strconv.ParseUint(f[3], 10, 64)
			_, highestErr := strconv.ParseUint(f[4], 10, 64)
			if mappedErr != nil || highestErr != nil && f[4] != "-" {
				return errors.New("invalid HA thin origin status")
			}
		}
		n, err := strconv.ParseInt(f[1], 10, 64)
		if err != nil || n <= 0 || n > lv.size/512-sector {
			return errors.New("invalid HA origin target length")
		}
		sector += n
	}
	if sector != lv.size/512 {
		return errors.New("incomplete HA origin target")
	}
	return nil
}

func closeHASnapshots(pins []pinnedSnapshot) error {
	var err error
	for _, p := range slices.Backward(pins) {
		if p.file != nil {
			err = errors.Join(err, p.file.Close())
		}
		if p.finish != nil {
			err = errors.Join(err, p.finish())
		}
	}
	return err
}
