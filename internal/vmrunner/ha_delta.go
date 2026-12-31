package vmrunner

import (
	"context"
	"errors"
	"strings"
	"time"
)

// HADeltaRequest is an offer from the locked store, in binding order. An
// empty offer asks for a new baseline, never for an implicit local parent.
type HADeltaRequest struct {
	Parent      string
	IndexHashes []string
	FullReadAt  []int64
}

func (q *HADeltaRequest) valid(b HALiveBackup) bool {
	if q == nil || b.Binding.PreCopy != nil || b.ManifestID == "" {
		return false
	}
	if q.Parent == "" {
		return len(q.IndexHashes) == 0 && len(q.FullReadAt) == 0
	}
	return canonicalColdUUID(q.Parent) && q.Parent != b.ManifestID && validHAIndexes(q.IndexHashes, len(b.Binding.Disks)) && len(q.FullReadAt) == len(q.IndexHashes)
}

func (q *HADeltaRequest) fresh(at time.Time) bool {
	if q == nil || q.Parent == "" || len(q.FullReadAt) == 0 {
		return false
	}
	for _, full := range q.FullReadAt {
		if full <= 0 || full > at.Unix() || at.Unix()-full >= 7*24*60*60 {
			return false
		}
	}
	return true
}

type haDiskPlan struct {
	mode   string
	ranges []backupRange
}

// The registry lock protects both snapshots until thin_delta has released
// its metadata root. Compare backing mappings, not DRBD's peer bitmap: even
// writes by a completed resync go through the same local thin origin.
func (b *haBackupIntent) compareHAReference(ctx context.Context, disks []haCaptureDisk, ref *haReference, at time.Time) ([]haDiskPlan, error) {
	sizes := b.Binding.Set.Sizes
	if len(sizes) == 0 || len(disks) != len(sizes) || !b.Delta.valid(b.HALiveBackup) {
		return nil, errors.New("invalid HA delta capture")
	}
	pool := disks[0].pool
	mode := "full"
	if b.keepReference && pool.uuid != "" {
		mode = "base"
	}
	plans := make([]haDiskPlan, len(sizes))
	for i, size := range sizes {
		plans[i] = haDiskPlan{mode, []backupRange{{0, size}}}
	}
	if ref == nil || mode == "full" || !b.Delta.fresh(at) {
		return plans, nil
	}
	if len(ref.Disks) != len(sizes) || !b.matchesParent(ref) {
		return nil, errors.New("HA delta reference changed")
	}
	for i, disk := range disks {
		left := ref.Disks[i]
		right, err := disk.origin.thinIdentity(ctx, pool, b.ManifestID, true)
		o := disk.receipt
		if err != nil || right.Identity != "dm/uuid:LVM-"+o.VG+strings.ReplaceAll(o.SnapshotUUID, "-", "") ||
			left.PoolUUID != right.PoolUUID || left.ThinID == right.ThinID || left.Size != right.Size || right.Size <= sizes[i] {
			return nil, errors.Join(err, errors.New("invalid HA thin comparison pair"))
		}
		ranges, ok, err := pool.delta(ctx, disks[0].registry, left, right, &backupProbe{})
		if err != nil || ctx.Err() != nil {
			return nil, errors.Join(err, ctx.Err())
		}
		// No disk mode has been sent yet. An unsupported report can still
		// use the complete pinned image; it is never an empty difference.
		if ok {
			plans[i] = haDiskPlan{"delta", offsiteRanges(ranges, sizes[i])}
		}
	}
	return plans, nil
}
