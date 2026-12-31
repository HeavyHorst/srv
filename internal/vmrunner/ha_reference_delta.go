package vmrunner

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
)

func (b HALiveBackup) sameSource(other HALiveBackup) bool {
	return b.StoreID == other.StoreID && b.SeriesID == other.SeriesID && b.Owner == other.Owner &&
		reflect.DeepEqual(b.Binding, other.Binding)
}

func (b HALiveBackup) matchesParent(ref *haReference) bool {
	return ref != nil && !ref.Removing && b.Delta != nil && b.Delta.Parent != "" &&
		b.Delta.Parent == ref.Backup.ManifestID && b.ManifestID != b.Delta.Parent && b.JobID != ref.Backup.JobID &&
		validHAIndexes(ref.IndexHashes, len(b.Binding.Disks)) && slices.Equal(b.Delta.IndexHashes, ref.IndexHashes) &&
		b.sameSource(ref.Backup.HALiveBackup)
}

// A monitor inventory can straddle lvremove. Sample gone before starting
// the report and removing after it: only overlapping reports may see either
// state, and even then no third descendant is permitted.
type haParentCut struct {
	ref            *haReference
	removing, gone atomic.Bool
}

func haDescendants(got, a, b string) bool {
	if a == "" || b == "" {
		return got == a+b
	}
	return got == a+","+b || got == b+","+a
}

func (p *haParentCut) matchesInventory(i int, cut *haBackupOrigin, origin haCaptureLV, volumes map[string]haCaptureLV) bool {
	if p == nil {
		return origin.descendants == cut.Snapshot
	}
	o := p.ref.Backup.Origins[i]
	lv, ok := volumes[o.Snapshot]
	if !ok {
		return p.removing.Load() && origin.descendants == cut.Snapshot
	}
	tags := strings.Split(lv.tags, ",")
	return haDescendants(origin.descendants, cut.Snapshot, o.Snapshot) && lv.id == o.SnapshotUUID &&
		lv.origin == o.UUID && lv.pool == origin.pool && lv.size == origin.size && lv.attr == inactiveHAThin && lv.descendants == "" &&
		len(tags) == 2 && slices.Contains(tags, o.Tag) && slices.Contains(tags, "srv."+p.ref.Disks[i].Token)
}

func (ref *haReference) replicaDisks(disks []haCaptureDisk) []haCaptureDisk {
	old := slices.Clone(disks)
	for i := range old {
		old[i].receipt = &ref.Backup.Origins[i]
		old[i].origin.SnapshotToken = ref.Disks[i].Token
	}
	return old
}

// Prove the exact union first. Project the same VG report onto each receipt
// so the single-set checks (including absence by mapper UUID) apply unchanged.
func (b *haBackupIntent) inspectHAPair(ctx context.Context, disks []haCaptureDisk, claims blockClaims, ref *haReference, pinned bool) (current, previous []haCaptureDisk, err error) {
	if ref.Backup.JobID != b.ReferenceJob || ref.IndexHashes == nil || !b.sameSource(ref.Backup.HALiveBackup) {
		return nil, nil, errors.New("conflicting HA parent receipt")
	}
	pool, err := disks[0].origin.readBackupPool(ctx)
	if err != nil || pool.uuid != ref.Disks[0].PoolUUID || pinned && pool != disks[0].pool {
		return nil, nil, errors.Join(err, errors.New("HA comparison pool changed"))
	}
	if err := pool.checkHAMetadata(ctx, disks[0].registry); err != nil {
		return nil, nil, err
	}
	newLVs, err := disks[0].inventory(ctx)
	if err != nil {
		return nil, nil, err
	}
	mappers, err := haMapperReport(ctx)
	if err != nil {
		return nil, nil, err
	}
	oldLVs := maps.Clone(newLVs)
	old := ref.replicaDisks(disks)
	old[0].pool = pool
	oldIDs := make(map[string]bool, len(old))
	for _, d := range old {
		oldIDs[d.receipt.SnapshotUUID] = true
	}
	for i, d := range disks {
		if err := claims.available(d.origin); err != nil {
			return nil, nil, err
		}
		n, o := d.receipt, old[i].receipt
		name := filepath.Base(d.origin.lv())
		lv := newLVs[name]
		a, c := "", ""
		if _, ok := newLVs[n.Snapshot]; ok {
			a = n.Snapshot
		}
		if _, ok := oldLVs[o.Snapshot]; ok {
			c = o.Snapshot
		}
		if n.UUID != o.UUID || n.VG != o.VG || oldIDs[n.SnapshotUUID] || !haDescendants(lv.descendants, a, c) {
			return nil, nil, errors.New("unexpected HA comparison descendants")
		}
		delete(newLVs, o.Snapshot)
		delete(oldLVs, n.Snapshot)
		lv.descendants = a
		newLVs[name] = lv
		lv.descendants = c
		oldLVs[name] = lv
	}
	if err := ref.Backup.checkSnapshotReport(ctx, old, claims, ref, oldLVs, mappers, false, &previous); err != nil {
		return nil, nil, err
	}
	err = b.checkSnapshotReport(ctx, disks, claims, nil, newLVs, mappers, pinned, &current)
	return current, previous, err
}

// Never resume a comparison. Keep an intact parent, but finish a deletion
// already authorized by a durable Removing marker, even after a partial cut.
func (b *haBackupIntent) abortHADelta(ctx context.Context, dir string, disks []haCaptureDisk, claims blockClaims, ref *haReference) error {
	current, _, err := b.inspectHAPair(ctx, disks, claims, ref, false)
	if err != nil {
		return err
	}
	if len(current) != 0 {
		if err := removeHASnapshots(ctx, current, claims); err != nil {
			return err
		}
		left, _, err := b.inspectHAPair(ctx, disks, claims, ref, false)
		if err != nil || len(left) != 0 {
			return errors.Join(err, errors.New("HA comparison cleanup incomplete"))
		}
	}
	if ref.Removing {
		return ref.drop(ctx, dir, ref.replicaDisks(disks), claims)
	}
	return nil
}

func (s *Server) prepareHADelta(ctx context.Context, b *haBackupIntent, at time.Time) ([]haDiskPlan, error) {
	if b.Delta == nil {
		return nil, nil // v1 streams the complete disks without frames.
	}
	if len(b.disks) == 0 {
		return nil, errors.New("missing HA cut")
	}
	registry := s.haRecoveryRegistry
	parent := b.disks[0].parent
	if parent == nil {
		return b.compareHAReference(ctx, b.disks, nil, at)
	}
	var plans []haDiskPlan
	err := registry.withLock(ctx, unix.LOCK_EX, true, func(ctx context.Context, p blockPolicy, claims blockClaims) error {
		d := b.guard
		f := haPoolReservation{b.disks[0].origin.Target, filepath.Join(d.dir, "backup-v1.json"), b.JobID}
		if err := f.verify(registry.dir); err != nil {
			return err
		}
		r, err := readHARecord(d.dir)
		if err != nil || !slices.Equal(r.LVs, d.lvs) {
			return errors.Join(err, errors.New("HA comparison replicas changed"))
		}
		ref, err := s.readHAReference(d.dir, r)
		if err != nil || !reflect.DeepEqual(ref, parent.ref) || !b.matchesParent(ref) {
			return errors.Join(err, errors.New("HA parent changed"))
		}
		// Use fresh claims and private disk handles. The concurrent monitor
		// updates remaining and ReserveBytes on the original intent.
		disks, err := b.bindReplicas(registry.dir, p, claims, d.h.Data[d.node].Pool, d.lvs)
		if err != nil || disks[0].origin.Target != f.Target || !p.trackBackup(f.Target) {
			return errors.Join(err, errors.New("HA comparison policy changed"))
		}
		disks[0].pool, disks[0].reserve, disks[0].parent = b.disks[0].pool, b.disks[0].reserve, parent
		if _, _, err := b.inspectHAPair(ctx, disks, claims, ref, true); err != nil {
			return err
		}
		if err := checkHACapacity(ctx, s.haRoot(), d.set, disks); err != nil {
			return err
		}
		plans, err = b.compareHAReference(ctx, disks, ref, at)
		if err != nil {
			return err
		}
		if err := checkHACapacity(ctx, s.haRoot(), d.set, disks); err != nil {
			return err
		}
		_, previous, err := b.inspectHAPair(ctx, disks, claims, ref, true)
		if err != nil {
			return err
		}
		path := filepath.Join(d.dir, haReferenceFile)
		if err := ctx.Err(); err != nil {
			return err
		}
		ref.Removing = true
		if err := atomicColdJSON(path, ref, 0600); err != nil {
			return err
		}
		parent.ref.Removing = true
		parent.removing.Store(true)
		if err := removeHASnapshots(ctx, previous, claims); err != nil {
			return err
		}
		_, left, err := b.inspectHAPair(ctx, disks, claims, ref, true)
		if err != nil || len(left) != 0 {
			return errors.Join(err, errors.New("HA parent removal incomplete"))
		}
		if err := os.Remove(path); err != nil {
			return err
		}
		parent.gone.Store(true)
		return syncDirectory(d.dir)
	})
	if err != nil {
		return nil, err
	}
	return plans, nil
}
