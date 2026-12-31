package vmrunner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
	"srv/internal/diskhash"
	"srv/internal/storage"
)

// Separate replicas from source holds: placement already charges replicas
// from the HA journals. Other registry users need both, even after restart.
type haPoolHold struct {
	Pool    string
	Replica int64
	Sources map[string]int64
}

type haPoolHolds map[string]haPoolHold

func haSpaceKey(set HASet) string { return receiptKey(set.ResourceID + "/" + set.RequestID) }

func poolHoldsPath(dir string) string { return filepath.Join(dir, "ha-space-v1.json") }

func readPoolHolds(dir string) (haPoolHolds, error) {
	holds := make(haPoolHolds)
	b, err := readBackupFile(poolHoldsPath(dir))
	if errors.Is(err, os.ErrNotExist) {
		return holds, nil
	}
	if err != nil {
		return nil, err
	}
	if json.Unmarshal(b, &holds) != nil || holds == nil {
		return nil, errors.New("invalid HA pool reservations")
	}
	for key, h := range holds {
		if len(key) != 64 || h.Replica <= 0 || !poolNameRE.MatchString(h.Pool) || h.Sources == nil {
			return nil, errors.New("invalid HA replica reservation")
		}
		for target, n := range h.Sources {
			if n <= 0 || !poolNameRE.MatchString(target) {
				return nil, errors.New("invalid HA source reservation")
			}
		}
	}
	return holds, nil
}

func (holds haPoolHolds) available(free int64, target, except string, includeReplicas bool) int64 {
	for key, h := range holds {
		if key == except {
			continue
		}
		free = max(0, free-h.Sources[target])
		if includeReplicas && h.Pool == target {
			free = max(0, free-h.Replica)
		}
	}
	return free
}

type poolServerKey struct{}

// Only an ordinary virtual data LV may overcommit, never a physical write.
func admitVirtualSpace(ctx context.Context, dir, target string, size int64) error {
	return admitAllocation(ctx, dir, target, true, nil, size)
}

func admitPoolSpace(ctx context.Context, dir, target string, sizes ...int64) error {
	return admitAllocation(ctx, dir, target, false, nil, sizes...)
}

// Registry lock held. The HA pool remains protected after handoff, when
// the staging hold is gone but the live replicas can still be rewritten.
func admitAllocation(ctx context.Context, dir, target string, virtual bool, rewrite *blockClaim, sizes ...int64) error {
	if len(sizes) == 0 {
		return errors.New("invalid allocation size")
	}
	holds, err := readPoolHolds(dir)
	if err != nil {
		return err
	}
	owner, _ := ctx.Value(haSnapshotOwner{}).(string)
	promised := math.MaxInt64 - holds.sourceAvailable(math.MaxInt64, target, owner)
	shared := promised != 0 || owner != ""
	if s, ok := ctx.Value(poolServerKey{}).(*Server); ok {
		node, err := s.haNode()
		if err != nil {
			return err
		}
		if node != 2 {
			p, _ := ctx.Value(poolPolicyKey{}).(blockPolicy)
			pool, err := p.target(BlockVolume{Storage: s.config.HA.Data[node].Pool})
			if err != nil {
				return err
			}
			shared = shared || target == pool
		}
	}
	c, err := checkPoolSpace(ctx, dir, target, nil)
	if err != nil {
		return err
	}
	c.hold(promised)
	unit := c.Unit
	// Local physical writes map chunks. Keep the common extent/chunk unit
	// for HA cuts and virtual lvcreate/lvextend that LVM may round up.
	if c.Thin != nil && !virtual && owner == "" {
		unit = c.Thin.Chunk
		if rewrite != nil && rewrite.Target == target && sizes[0] >= rewrite.Block.SizeBytes {
			if key := rewrite.rewriteKey(); key != "" {
				c.rewrites[key] = rewrite.Block.SizeBytes
			}
		}
	}
	if err := c.prepare(ctx, shared); err != nil {
		return err
	}
	for _, size := range sizes {
		if size <= 0 {
			return errors.New("invalid allocation size")
		}
		if !virtual || shared || c.Thin == nil {
			c.account(&c.Budget, &c.Budget.Demand, size, unit)
		}
	}
	if err := c.admit(ctx); err != nil {
		return fmt.Errorf("insufficient capacity after HA reservations on %s: %w", target, err)
	}
	return nil
}

type haSnapshotOwner struct{}

// Only after verifyLVs: every local replica is already allocated. Count its
// full thin rewrite via inventory, not again from the staging hold. Keep all
// source promises until handoff releases them.
func (d haDRBD) checkRoundCapacity(ctx context.Context) error {
	return (blockRegistry{blockDir, loadBlockState}).checkReplicaCapacity(ctx, d, true)
}

func (r blockRegistry) checkReplicaCapacity(ctx context.Context, d haDRBD, staged bool) error {
	if d.node == 2 {
		return nil
	}
	return r.withLock(ctx, unix.LOCK_SH, true, func(ctx context.Context, p blockPolicy, _ blockClaims) error {
		target, err := p.target(BlockVolume{Storage: d.h.Data[d.node].Pool})
		if err != nil {
			return err
		}
		holds, err := readPoolHolds(r.dir)
		if err != nil {
			return err
		}
		pools := map[string]int64{target: 0}
		if staged {
			key := haSpaceKey(d.set)
			h := holds[key]
			if h.Pool != target {
				return errors.New("missing or changed HA pool reservation")
			}
			h.Replica = 0
			holds[key] = h
			pools = h.Sources
			if _, ok := pools[target]; !ok {
				pools[target] = 0
			}
		}
		for pool := range pools {
			if err := checkHAPoolFence(r.dir, pool); err != nil {
				return err
			}
			c, err := checkPoolSpace(ctx, r.dir, pool, nil)
			if err != nil {
				return err
			}
			if err := c.prepare(ctx, true); err != nil {
				return err
			}
			c.hold(math.MaxInt64 - holds.available(math.MaxInt64, pool, "", true))
			if err := c.admit(ctx); err != nil {
				return fmt.Errorf("HA round capacity on %s: %w", pool, err)
			}
		}
		return nil
	})
}

// Images in different subvolumes may still share the same free space.
type haDiskDemand map[string]int64

func (d haDiskDemand) charge(path string, amount, copies int64) error {
	id, err := storage.DiskSpaceID(path)
	if err != nil {
		return err
	}
	if amount <= 0 || amount > (math.MaxInt64-d[id])/copies {
		return errors.New("HA disk reservation overflow")
	}
	d[id] += copies * amount
	return storage.CheckDiskSpace(path, d[id])
}

func (s *Server) roundDiskSpace(q HARequest) (map[string]int64, error) {
	layout, err := haCopyLayout(q)
	if err != nil {
		return nil, err
	}
	n, err := diskhash.Size(layout)
	if err != nil {
		return nil, err
	}
	data := filepath.Dir(s.config.InstancesDir)
	charges := make(haDiskDemand)
	if err := charges.charge(s.haRoot(), n, 2); err != nil {
		return nil, err
	}
	if err := charges.charge(s.haRoot(), storage.PackMetadataBytes, 1); err != nil {
		return nil, err
	}
	var images int64
	for _, d := range q.Disks {
		if d.Block.Token == "" {
			images += d.Block.SizeBytes
		}
	}
	if images != 0 {
		if err := charges.charge(data, images, 3); err != nil {
			return nil, err
		}
		if err := charges.charge(data, storage.PackMetadataBytes, 1); err != nil {
			return nil, err
		}
	}
	return charges, nil
}

// The HA root and name locks protect placement publication. Take payload
// before registry as in copyHARound. Publish the pool receipt last: without
// it even an interrupted reserve cannot proceed to lvcreate. Purge removes
// either or both receipts idempotently after the last LV is gone.
func (s *Server) changeRoundSpace(ctx context.Context, node int, q HARequest, release bool) error {
	return s.updateRoundSpace(ctx, blockRegistry{blockDir, loadBlockState}, node, q, release)
}

func (s *Server) updateRoundSpace(ctx context.Context, registry blockRegistry, node int, q HARequest, release bool) error {
	// Rebuild exactly the same charges on a lost reply, but never repair a
	// missing receipt or overwrite a conflicting one during a status read.
	status := q.Action == "reserve-status"
	key := haSpaceKey(q.Set)
	data := filepath.Dir(s.config.InstancesDir)
	var jobs storage.DiskReservations
	source := node == q.Set.Source && q.PreCopy != nil
	if source {
		acquire := storage.AcquirePayload
		if release {
			// Handoff releases the source reservation while the VM is stopped.
			acquire = storage.TryPayload
		} else {
			leave, err := s.receives.Enter(nil)
			if err != nil {
				return err
			}
			defer leave()
		}
		var unlock func()
		var err error
		ctx, unlock, err = acquire(storage.WithDiskReservation(ctx, key), data)
		if err != nil {
			return err
		}
		defer unlock()
		jobs, err = storage.ReadDiskReservations(data)
		if err != nil {
			return err
		}
		if release {
			delete(jobs, key)
		} else {
			charge, err := s.roundDiskSpace(q)
			if err != nil {
				return err
			}
			if old := jobs[key]; (status || old != nil) && !reflect.DeepEqual(old, charge) {
				return errors.New("HA filesystem reservation changed")
			}
			jobs[key] = charge
		}
	}
	lock := unix.LOCK_EX
	if status {
		lock = unix.LOCK_SH
	}
	return registry.withLock(ctx, lock, !release, func(ctx context.Context, p blockPolicy, claims blockClaims) error {
		holds, err := readPoolHolds(registry.dir)
		if err != nil {
			return err
		}
		if release {
			delete(holds, key)
		} else {
			// Combine ordinary HA promises with the resolved pre-copy holds.
			// Do not double charge targets already in the block ledger.
			entries, err := os.ReadDir(s.haRoot())
			if err != nil {
				return err
			}
			var other []int64
			for _, e := range entries {
				if e.Name() == q.Set.ResourceID {
					continue
				}
				r, err := readHARecord(filepath.Join(s.haRoot(), e.Name()))
				if err != nil {
					return err
				}
				if _, ok := holds[haSpaceKey(r.Request.Set)]; !ok && r.Step != "retired" && r.Step != "purged" {
					other = append(other, r.Request.Set.Sizes...)
				}
			}
			h, err := holds.plan(ctx, registry.dir, p, claims, s.config.HA.Data[node].Pool, q, source, other)
			if err != nil {
				return err
			}
			if old, ok := holds[key]; (status || ok) && !reflect.DeepEqual(old, h) {
				return errors.New("HA pool reservation changed")
			}
			holds[key] = h
		}
		if status {
			// withLock already synced the registry after taking the flock.
			if jobs != nil {
				return syncColdStateDir(filepath.Dir(storage.DiskReservationPath(data)))
			}
			return nil
		}
		// Both checks finish before either publication. An uncertain rename
		// leaves the placement journal as cleanup authority, never a new LV.
		if jobs != nil {
			if err := atomicColdJSON(storage.DiskReservationPath(data), jobs, 0644); err != nil {
				return err
			}
		}
		return atomicColdJSON(poolHoldsPath(registry.dir), holds, 0600)
	})
}

// Called on each data host after the first verified copy. Only credit
// allocations observed locally on the verified, exclusively held backing
// devices. Unknown mapping counts leave the conservative promise intact.
func (registry blockRegistry) settleReplica(ctx context.Context, set HASet, lvs []haLV) error {
	var reserve int64
	for i, lv := range lvs {
		status, err := blockCommand(ctx, "dmsetup", "status", "--noflush", lv.Path)
		fields := strings.Fields(status)
		if err != nil || len(fields) != 5 || fields[0] != "0" || fields[1] != strconv.FormatInt(lv.Size/512, 10) || fields[2] != "thin" {
			return ctx.Err()
		}
		mapped, err := strconv.ParseInt(fields[3], 10, 64)
		if err != nil || mapped < set.Sizes[i]/512 || mapped > lv.Size/512 {
			return nil
		}
		reserve += lv.Size - set.Sizes[i]
	}
	return registry.withLock(ctx, unix.LOCK_EX, false, func(_ context.Context, _ blockPolicy, _ blockClaims) error {
		holds, err := readPoolHolds(registry.dir)
		if err != nil {
			return err
		}
		key := haSpaceKey(set)
		h := holds[key]
		if reserve <= 0 || h.Replica < reserve || !strings.Contains(h.Pool, "/") {
			return errors.New("invalid HA thin replica reservation")
		}
		h.Replica = reserve
		holds[key] = h
		return atomicColdJSON(poolHoldsPath(registry.dir), holds, 0600)
	})
}

// Rebuild the budget under the registry lock before each round. Planning
// charges replicas explicitly; snapshot creation must retain the owner's
// outstanding thin replica promise instead.
func haPoolBudget(ctx context.Context, dir string, available func(int64, string) int64) (charge func(string, int64, bool) (int64, error), finish func() error) {
	remaining := make(map[string]poolCheck)
	charge = func(target string, size int64, snapshot bool) (int64, error) {
		cap, ok := remaining[target]
		if !ok {
			if err := checkHAPoolFence(dir, target); err != nil {
				return 0, err
			}
			var err error
			cap, err = checkPoolSpace(ctx, dir, target, nil)
			if err != nil {
				return 0, err
			}
			cap.hold(math.MaxInt64 - available(math.MaxInt64, target))
			if err := cap.prepare(ctx, true); err != nil {
				return 0, err
			}
		}
		n, err := haReplicaSize(size, cap.Unit)
		if err != nil {
			return 0, err
		}
		// Thin mappings can diverge for live, parent and candidate. Thick
		// keeps only one COW snapshot and the previous verified index.
		copies := int64(1)
		if snapshot && cap.Thin != nil {
			copies = 3
		}
		cap.charge(n, copies)
		remaining[target] = cap
		if cap.Budget.Overflow {
			return 0, errors.New("HA pool reservation overflow")
		}
		return copies * n, nil
	}
	return charge, func() error {
		var failures []error
		for target, cap := range remaining {
			if err := cap.admit(ctx); err != nil {
				failures = append(failures, fmt.Errorf("insufficient combined HA capacity on %s: %w", target, err))
			}
		}
		return errors.Join(failures...)
	}
}

func (claims blockClaims) haSnapshotOrigin(p blockPolicy, req BlockRequest) (blockClaim, error) {
	c, err := claims.lookup(p, req)
	if err != nil {
		return blockClaim{}, err
	}
	if !req.validBlockRequest() || c.SnapshotToken != "" || c.SnapshotMigration != "" || c.checkSnapshotOrigin() != nil {
		return blockClaim{}, errors.New("invalid or busy HA snapshot origin")
	}
	return c, nil
}

func (holds haPoolHolds) plan(ctx context.Context, dir string, p blockPolicy, claims blockClaims, pool string, q HARequest, source bool, other []int64) (haPoolHold, error) {
	target, err := p.target(BlockVolume{Storage: pool})
	h := haPoolHold{Pool: target, Sources: make(map[string]int64)}
	if err != nil {
		return h, err
	}
	owner := haSpaceKey(q.Set)
	charge, finish := haPoolBudget(ctx, dir, func(free int64, target string) int64 {
		return holds.available(free, target, owner, true)
	})
	for _, size := range other {
		if _, err := charge(target, size, false); err != nil {
			return h, err
		}
	}
	for _, size := range q.Set.Sizes {
		n, err := charge(target, size, false)
		if err != nil {
			return h, err
		}
		h.Replica += n
	}
	if source {
		for _, d := range q.Disks {
			if d.Block.Token == "" {
				continue
			}
			c, err := claims.haSnapshotOrigin(p, BlockRequest{Name: q.Name, ID: d.ID, Block: d.Block, Action: "snapshot"})
			if err != nil {
				return h, err
			}
			n, err := charge(c.Target, d.Block.SizeBytes, true)
			if err != nil {
				return h, err
			}
			h.Sources[c.Target] += n
		}
	}
	return h, finish()
}
