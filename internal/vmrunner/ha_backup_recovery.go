package vmrunner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
	"srv/internal/storage"
)

const haBackupRecoveryEndpoint = "/vm/ha-backup-recovery-v1"

// RecoverHABackups reconciles local jobs without trusting the service database.
// It never resumes a stream or changes ownership, DRBD or start receipts.
func (c *Client) RecoverHABackups(ctx context.Context) error {
	return c.post(ctx, haBackupRecoveryEndpoint, struct{}{}, nil)
}

func (s *Server) handleHABackupRecovery(w http.ResponseWriter, r *http.Request) {
	if err := s.recoverHABackups(r.Context()); err != nil {
		respondError(w, http.StatusConflict, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) recoverHABackups(ctx context.Context) error {
	if s.config.HA == nil {
		return nil
	}
	node, err := s.haNode()
	if err != nil || node == 2 {
		return err
	}
	entries, err := os.ReadDir(s.haRoot())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var failures error
	for _, e := range entries {
		if !canonicalColdUUID(e.Name()) {
			continue
		}
		dir := filepath.Join(s.haRoot(), e.Name())
		path := filepath.Join(dir, "backup-v1.json")
		if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
			failures = errors.Join(failures, unmatchedHAFence(s.haRecoveryRegistry.dir, path))
			continue
		}
		// An old lock holder may be a surviving LVM command. Never break
		// its lock or wait indefinitely to serve unrelated resources.
		wait, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := s.recoverHAResource(wait, dir, nil)
		cancel()
		if err != nil {
			failures = errors.Join(failures, fmt.Errorf("HA backup %s: %w", e.Name(), err))
		}
	}
	return failures
}

// The caller still holds the name lock. Never wait for recovery here: it
// must take the resource lock first, and a blocked LVM command must not
// turn a durably confirmed stop into a timeout or an unsuccessful reply.
func (s *Server) recoverAfterHAStop(r startReceipt) {
	if r.State != "closed" || !canonicalColdUUID(r.HAResource) {
		return
	}
	dir := filepath.Join(s.haRoot(), r.HAResource)
	if _, err := os.Lstat(filepath.Join(dir, "backup-v1.json")); errors.Is(err, os.ErrNotExist) {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := s.recoverHAResource(ctx, dir, &r); err != nil {
			s.log.Warn("HA backup recovery after guest exit incomplete", "resource", r.HAResource, "err", err)
		}
	}()
}

func (s *Server) recoverHAResource(ctx context.Context, dir string, stopped *startReceipt) error {
	lock, err := lockHADir(ctx, dir)
	if err != nil {
		return err
	}
	defer lock.Close()
	return s.reconcileBackup(storage.WithInheritedLock(ctx, lock), dir, stopped)
}

func readBackupFile(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("invalid HA backup receipt file")
	}
	return os.ReadFile(path)
}

// A pre-upgrade runner could die after removing the journal but before
// dropping the pool fence. It is not safe to infer a thaw from its absence.
func unmatchedHAFence(dir, journal string) error {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), "ha-capture-") || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		data, err := readBackupFile(filepath.Join(dir, e.Name()))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		var f haPoolReservation
		if err != nil || json.Unmarshal(data, &f) != nil || f.Journal == journal {
			return errors.New("unmatched HA capture fence; manual recovery required")
		}
	}
	return nil
}

// Caller holds the resource lock. The order matches capture: resource,
// lifecycle, registry. The old boot remains evidence of identity, never
// authority to start or even to read a backup on the current boot.
func (s *Server) reconcileBackup(ctx context.Context, dir string, stopped *startReceipt) error {
	registry := s.haRecoveryRegistry
	path := filepath.Join(dir, "backup-v1.json")
	data, err := readBackupFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return unmatchedHAFence(registry.dir, path)
	}
	if err != nil {
		return err
	}
	var b haBackupIntent
	if err := s.decodeBackup(dir, data, &b); err != nil {
		return err
	}
	q := b.Binding
	// A delayed stop must never clean a successor's backup on this resource.
	if stopped != nil && (stopped.State != "closed" || stopped.Name != q.Name || stopped.InstanceID != q.InstanceID ||
		stopped.HAResource != q.Set.ResourceID || stopped.HAGeneration != q.Generation ||
		b.Owner != (HALiveOwner{RequestID: stopped.RequestID, BootID: stopped.HostBootID, PID: stopped.PID, Ticks: stopped.Ticks})) {
		return errors.New("HA backup belongs to another guest attempt")
	}
	ctx, unlock, err := s.lockNameInherited(ctx, q.Name)
	if err != nil {
		return err
	}
	defer unlock()
	r, err := readHARecord(dir)
	if err != nil || r.Step != "owned" || r.Pending != "" || r.BootID != b.Owner.BootID || !reflect.DeepEqual(r.Request, q) || len(r.LVs) != len(b.Origins) {
		return errors.Join(err, errors.New("HA backup owner journal changed"))
	}
	if err := s.matchHAFence(q); err != nil {
		return err
	}
	if b.Phase == "capturing" {
		// Only streaming and cleanup_pending attest a completed thaw. A
		// watchdog deadline, lost SSH or a missing socket proves nothing.
		if err := s.requireGuestExit(&b); err != nil {
			return err
		}
	}
	return registry.withLock(ctx, unix.LOCK_EX, true, func(ctx context.Context, p blockPolicy, claims blockClaims) error {
		pool := s.config.HA.Data[q.Set.Source].Pool
		disks, err := b.bindReplicas(registry.dir, p, claims, pool, r.LVs)
		if err != nil {
			return err
		}
		f := haPoolReservation{disks[0].origin.Target, path, b.JobID}
		_, stat := os.Lstat(haPoolFence(registry.dir, f.Target))
		missing := errors.Is(stat, os.ErrNotExist)
		if !missing || !b.Cleared && b.Phase != "reserved" {
			if err := f.verify(registry.dir); err != nil {
				return err
			}
		}
		ref, err := s.readHAReference(dir, r)
		if err != nil {
			return err
		}
		if ref != nil && ref.Backup.JobID == b.ReferenceJob {
			if err := b.abortHADelta(ctx, dir, disks, claims, ref); err != nil {
				return err
			}
		} else if ref != nil {
			// The runner may die between publishing the candidate and
			// clearing the fence. Never resume or promote that stream.
			if b.Phase != "cleanup_pending" || !reflect.DeepEqual(ref.Backup.HALiveBackup, b.HALiveBackup) || !slices.Equal(ref.Backup.Origins, b.Origins) {
				return errors.New("conflicting HA reference and capture")
			}
			if err := ref.check(ctx, disks, claims, ""); err != nil {
				return err
			}
		} else if err := b.inspectSnapshots(ctx, disks, claims, nil, ""); err != nil {
			return err
		}
		if missing {
			return f.removeJournal(registry.dir)
		}
		return f.clear(registry.dir, &b)
	})
}

func (s *Server) requireGuestExit(b *haBackupIntent) error {
	boot, err := hostBootID()
	if err != nil || !canonicalColdUUID(boot) {
		return errors.New("cannot verify HA backup boot")
	}
	if boot != b.Owner.BootID {
		return nil
	}
	q, owner := b.Binding, b.Owner
	guest, err := s.readReceipt(StartResultRequest{q.Name, q.InstanceID, owner.RequestID, boot})
	if err != nil || guest == nil || guest.State == "accepted" || guest.HAResource != q.Set.ResourceID || guest.HAGeneration != q.Generation || guest.PID != owner.PID || guest.Ticks != owner.Ticks {
		return errors.Join(err, errors.New("unconfirmed guest thaw and start identity"))
	}
	ticks, err := processTicks(owner.PID)
	if errors.Is(err, os.ErrNotExist) || err == nil && ticks != owner.Ticks {
		return nil
	}
	return errors.Join(err, errors.New("guest thaw unconfirmed; old guest may still be running"))
}

// Persist the successful device check before releasing the pool. This closes
// the crash window between the two unlinks without trusting a lone fence.
func (f haPoolReservation) clear(dir string, b *haBackupIntent) error {
	if err := f.verify(dir); err != nil {
		return err
	}
	b.Cleared = true
	if err := b.markCleanup(f.Journal); err != nil {
		return err
	}
	if err := os.Remove(haPoolFence(dir, f.Target)); err != nil {
		return err
	}
	return f.removeJournal(dir)
}

func (f haPoolReservation) removeJournal(dir string) error {
	if err := syncDirectory(dir); err != nil {
		return err
	}
	if err := os.Remove(f.Journal); err != nil {
		return err
	}
	return syncDirectory(filepath.Dir(f.Journal))
}

// Read-only thin LV with activation skip, inactive, unopened and healthy.
// This is only a cleanup state, never a valid snapshot for streaming.
const inactiveHAThin = "Vri---tz-k"

// Preflight the complete set before any mutation. A missing UUID is never
// filled in from a name, even if creation probably succeeded. An already
// removed LV must also have lost all its mappings and descendants.
func (b *haBackupIntent) inspectSnapshots(ctx context.Context, disks []haCaptureDisk, claims blockClaims, ref *haReference, removalPath string) error {
	volumes, err := disks[0].inventory(ctx)
	if err != nil {
		return err
	}
	maps, err := haMapperReport(ctx)
	if err != nil {
		return err
	}
	return b.inspectSnapshotReport(ctx, disks, claims, ref, removalPath, volumes, maps)
}

func (b *haBackupIntent) inspectSnapshotReport(ctx context.Context, disks []haCaptureDisk, claims blockClaims, ref *haReference, removalPath string, volumes map[string]haCaptureLV, maps string) error {
	var pending []haCaptureDisk
	if err := b.checkSnapshotReport(ctx, disks, claims, ref, volumes, maps, false, &pending); err != nil {
		return err
	}
	if ref != nil {
		if removalPath == "" {
			return nil
		}
		ref.Removing = true
		if err := atomicColdJSON(removalPath, ref, 0600); err != nil {
			return err
		}
	}
	if err := removeHASnapshots(ctx, pending, claims); err != nil {
		return err
	}
	return verifyHAOrigins(ctx, disks)
}

// Only remove a preflighted set. The caller verifies the surviving inventory.
func removeHASnapshots(ctx context.Context, pending []haCaptureDisk, claims blockClaims) error {
	for _, d := range slices.Backward(pending) {
		if err := d.remove(ctx, claims); err != nil {
			return err
		}
	}
	return nil
}

func (b *haBackupIntent) checkSnapshotReport(ctx context.Context, disks []haCaptureDisk, claims blockClaims, ref *haReference, volumes map[string]haCaptureLV, maps string, pinned bool, pending *[]haCaptureDisk) error {
	vg, pool, thin := strings.Cut(disks[0].origin.Target, "/")
	for i, d := range disks {
		if err := ctx.Err(); err != nil {
			return err
		}
		o := d.receipt
		name := filepath.Base(d.origin.lv())
		lv, snap := volumes[name], volumes[o.Snapshot]
		tags := strings.Split(lv.tags, ",")
		if lv.id != o.UUID || lv.size != d.origin.Block.SizeBytes || lv.pool != pool || lv.origin != "" || lv.attr[1] != 'w' || lv.attr[4] != 'a' || lv.attr[8] != '-' ||
			!slices.Contains(tags, "srv."+d.origin.Block.Token) || !slices.Contains(tags, "srv.request."+b.Binding.Set.RequestID) {
			return errors.New("HA backup origin ownership changed")
		}
		for n, other := range volumes {
			if n != name && other.id == o.UUID || n != o.Snapshot && (other.id == o.SnapshotUUID || other.origin == o.UUID) {
				return errors.New("unexpected HA backup LV or descendant")
			}
		}
		if snap.id == "" {
			if pinned || ref != nil && !ref.Removing {
				return errors.New("missing HA snapshot or reference")
			}
			if err := d.verifyOrigin(ctx, volumes, maps); err != nil {
				return err
			}
			continue
		}
		snapTags := strings.Split(snap.tags, ",")
		if b.Cleared || snap.id != o.SnapshotUUID || lv.descendants != o.Snapshot || snap.origin != o.UUID || snap.pool != pool || snap.descendants != "" || !pinned && snap.attr[5] != '-' ||
			pinned && (snap.attr[4] != 'a' || snap.attr[5] != 'o' && snap.attr[5] != '-') ||
			len(snapTags) != 2 || !slices.Contains(snapTags, o.Tag) || !slices.Contains(snapTags, "srv."+d.origin.SnapshotToken) ||
			thin && (snap.size != lv.size || lv.attr[0] != 'V' || lv.attr[6:8] != "tz") || !thin && lv.attr[0] != 'o' {
			return errors.New("unsafe or unidentified HA backup snapshot")
		}
		if ref != nil && (!thin || snap.attr != inactiveHAThin) {
			return errors.New("HA reference is not inactive and read-only")
		}
		if !thin {
			extent, _, err := vgCapacity(ctx, vg)
			if err != nil {
				return err
			}
			d.cow, err = haReplicaSize(lv.size, extent)
			if err != nil {
				return err
			}
		}
		d.inactive = thin && snap.attr == inactiveHAThin
		c := d.origin.snapshotLV()
		switch {
		case ref != nil && snap.poolUUID != "":
			// The monitoring report contains all mappings for this host.
			id := ref.Disks[i]
			if snap.poolUUID != id.PoolUUID || lv.poolUUID != id.PoolUUID || snap.thinID != strconv.FormatInt(id.ThinID, 10) {
				return errors.New("HA thin reference mapping changed")
			}
			c.Identity = id.Identity
		default:
			_, status, err := d.status(ctx)
			if err != nil || status.attr != snap.attr || !d.inactive && status.healthy() != nil {
				return errors.Join(err, errors.New("unsafe HA snapshot state"))
			}
			if ref != nil {
				got, err := d.origin.thinIdentity(ctx, disks[0].pool, b.ManifestID, false)
				if err != nil || got != ref.Disks[i] {
					return errors.Join(err, errors.New("HA thin reference changed"))
				}
			}
			c.Identity = status.identity
		}
		if err := claims.available(c); err != nil {
			return err
		}
		if err := verifyBackupMapper(maps, d.origin, "L--w", !thin, "-real"); err != nil {
			return err
		}
		want := "L--r"
		if d.inactive {
			want = "" // Neither the name nor the UUID may have a kernel mapping.
		}
		if err := verifyBackupMapper(maps, c, want, !thin, "-cow"); err != nil {
			return err
		}
		*pending = append(*pending, d)
	}
	return nil
}

func (c blockClaim) mapperName() string {
	return strings.ReplaceAll(strings.ReplaceAll(c.lv(), "-", "--"), "/", "-")
}

func verifyBackupMapper(report string, c blockClaim, attr string, classic bool, suffix string) error {
	name := c.mapperName()
	id := strings.TrimPrefix(c.Identity, "dm/uuid:")
	if id == "" && (attr != "" || classic) {
		return errors.New("missing HA mapper identity")
	}
	found, internal := false, false
	for row := range strings.Lines(report) {
		n, rest, _ := strings.Cut(strings.TrimSpace(row), ":")
		u, a, ok := strings.Cut(rest, ":")
		switch {
		case !ok || n == "" || len(a) != 4:
			return errors.New("invalid HA mapper report")
		case n == name && u == id && a == attr && !found:
			found = true
		case classic && n == name+suffix && u == id+suffix && a == "L--w" && !internal:
			internal = true
		case n == name || strings.HasPrefix(n, name+"-") || id != "" && strings.HasPrefix(u, id):
			return errors.New("unexpected HA backup mapper")
		}
	}
	if found != (attr != "") || classic != internal {
		return errors.New("incomplete HA backup mapper set")
	}
	return nil
}
