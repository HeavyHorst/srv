package vmrunner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

func (p MigrationPlan) checkLVReserves(ctx context.Context, name, instanceID, parent string) error {
	for _, part := range p.Parts {
		if part.Block.Token != "" {
			return withBlockRegistry(ctx, unix.LOCK_SH, true, func(ctx context.Context, policy blockPolicy, claims blockClaims) error {
				return p.checkLVClaims(ctx, name, instanceID, parent, policy, claims)
			})
		}
	}
	return nil // File-only plans need no local registry.
}

func (p MigrationPlan) checkLVClaims(ctx context.Context, name, instanceID, parent string, policy blockPolicy, claims blockClaims) error {
	for _, part := range p.Parts {
		if part.Block.Token == "" {
			continue
		}
		id := part.ID
		if id == "" {
			id = RootClaimID(instanceID)
		}
		q := BlockRequest{Name: name, ID: id, Action: "snapshot", Block: part.Block}
		if !q.validBlockRequest() || q.Block.SizeBytes%512 != 0 {
			return errors.New("invalid migration snapshot request")
		}
		c, err := claims.lookup(policy, q)
		if err != nil {
			return err
		}
		if err := c.checkSnapshotOrigin(); err != nil {
			return err
		}
		if strings.Contains(c.Target, "/") {
			if _, err := c.migrationSlot(""); err != nil {
				return err
			}
			// Reservation recovery belongs to pinMigration under the exclusive lock.
			pool, err := c.readBackupPool(ctx)
			if err != nil {
				return err
			}
			if pool.pressure {
				return errors.New("thin pool pressure before migration")
			}
			ref := c.MigrationRefs[0]
			if ref.Generation != parent {
				ref = c.MigrationRefs[1]
			}
			if parent == "" || ref.Generation != parent {
				return errors.New("missing thin migration parent; sync again before cutover")
			}
			c.SnapshotToken = ref.Token
			actual, err := c.backupIdentity(ctx, pool, parent, false)
			if err != nil || actual != ref {
				return errors.New("thin migration parent unavailable or changed; verify the LV before retrying")
			}
			if _, err := exec.LookPath("thin_delta"); err != nil {
				return err
			}
			current, err := pool.reservation(ctx)
			if err != nil {
				return err
			}
			if current.Root != "-" {
				return errors.New("thin pool metadata reservation already held")
			}
			holds, err := readPoolHolds(blockDir)
			if err == nil {
				observeAllocation(ctx, blockDir, c.Target, c.Block.SizeBytes, math.MaxInt64-holds.available(math.MaxInt64, c.Target, "", true)).compare(c.Target, true)
			} else {
				PoolBudget{}.compare(c.Target, true)
			}
			continue
		}
		// Each thick snapshot is removed before the next disk is copied.
		s, err := samplePool(ctx, c.Target, nil)
		if err != nil {
			return err
		}
		need := c.snapshotSectors() * 512
		var b PoolBudget
		s.account(&b, &b.Demand, need, s.Unit)
		allowed := 1+(need-1)/s.Unit <= s.VG.FreeExtents
		b.compare(c.Target, allowed)
		if !allowed {
			return fmt.Errorf("insufficient free VG extents for migration snapshot: %s", b)
		}
	}
	return nil
}

// The caller holds the VM lock and provides the private image of parent.
// Only the snapshot operations, never the image copy, hold the registry lock.
func copyMigrationLV(ctx context.Context, q BlockRequest, generation, parent string, live bool, apply func(io.ReaderAt, int64, int64) error) (method string, err error) {
	return copyMigrationLVStat(ctx, q, generation, parent, live, apply, nil)
}

func copyMigrationLVStat(ctx context.Context, q BlockRequest, generation, parent string, live bool, apply func(io.ReaderAt, int64, int64) error, stat *MigrationDiskStat) (method string, err error) {
	if q.Action != "snapshot" || !q.validBlockRequest() || q.Block.Device != "" || !canonicalColdUUID(generation) ||
		parent != "" && (!canonicalColdUUID(parent) || parent == generation) {
		return "", errors.New("invalid migration snapshot request")
	}
	d := backupDisk{request: q, generation: generation, parent: parent}
	defer func() {
		if d.file != nil {
			err = errors.Join(err, d.file.Close())
		}
		if d.pinned {
			// A failed directory sync may already have published the ref.
			err = errors.Join(err, withBlockRegistry(context.WithoutCancel(ctx), unix.LOCK_EX, false, func(ctx context.Context, _ blockPolicy, claims blockClaims) error {
				c := claims[q.Block.Token]
				if c.Name != q.Name || c.ID != q.ID || c.Block != q.Block {
					return errors.New("migration claim changed during copy")
				}
				return claims.dropMigrationRefs(ctx, &c, generation, backupRegistry)
			}))
		}
	}()
	if err := withBlockRegistry(ctx, unix.LOCK_EX, true, func(ctx context.Context, p blockPolicy, claims blockClaims) error {
		return d.pinMigration(ctx, p, claims, live, stat)
	}); err != nil {
		return "", err
	}
	if parent != "" && d.ref.Token != "" && !d.delta {
		return "", errors.New("thin delta unavailable; refusing full scan")
	}
	if d.delta && stat != nil && stat.Logical > 0 {
		e := migrationEstimate{size: stat.Logical}
		for _, r := range d.ranges {
			if err := e.add(r.Offset, max(r.Length, -r.Length)); err != nil {
				return "", err
			}
		}
		stat.EstimatedBytes, stat.EstimateSource = e.total, "thin-delta"
	}
	if err := d.applyMigration(ctx, apply); err != nil {
		return "", err
	}
	err = d.file.Close()
	d.file = nil
	if err != nil {
		return "", err
	}
	if !d.pinned {
		return "thick-origin", nil
	}
	if err := withBlockRegistry(ctx, unix.LOCK_EX, true, func(ctx context.Context, p blockPolicy, claims blockClaims) error {
		return d.finishMigration(ctx, p, claims, backupRegistry)
	}); err != nil {
		return "", err
	}
	d.pinned = false
	switch {
	case d.delta:
		return "thin-delta", nil
	case d.ref.Token != "":
		return "thin-full", nil
	case parent != "":
		return "thick-compare", nil
	default:
		return "thick-full", nil
	}
}

func (d *backupDisk) applyMigration(ctx context.Context, apply func(io.ReaderAt, int64, int64) error) error {
	for _, r := range d.ranges {
		if err := ctx.Err(); err != nil {
			return err
		}
		// The backup wire format encodes discards with a negative length.
		// Read those ranges too so old image data is overwritten with zeros.
		if r.Length < 0 {
			r.Length = -r.Length
		}
		if err := apply(d.file, r.Offset, r.Length); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func (d *backupDisk) pinMigration(ctx context.Context, p blockPolicy, claims blockClaims, live bool, stat *MigrationDiskStat) error {
	c, err := claims.lookup(p, d.request)
	if err != nil {
		return err
	}
	if c.SnapshotToken != "" {
		if err := claims.removeSnapshot(ctx, &c, backupRegistry, false); err != nil {
			return err
		}
	}
	thin := strings.Contains(c.Target, "/")
	d.ranges = []backupRange{{0, c.Block.SizeBytes}}
	if !live && !thin {
		// The stopped VM stays locked. An exclusive read of the idle origin
		// needs no COW allocation and still compares the entire disk.
		if err := c.checkSnapshotOrigin(); err != nil {
			return err
		}
		d.file, err = c.open(ctx, false)
		return err
	}
	var pool thinPool
	var parent backupRef
	if thin {
		if _, err := c.migrationSlot(d.generation); err != nil {
			return err
		}
		for _, ref := range c.MigrationRefs {
			if d.parent != "" && ref.Generation == d.parent {
				parent = ref
			}
		}
		pool, err = c.backupPool(ctx)
		if err != nil {
			return err
		}
		if pool.pressure {
			return errors.New("thin pool pressure before migration")
		}
	}
	c.SnapshotMigration = d.generation
	d.file, err = claims.createSnapshot(ctx, c, backupRegistry, parent.Token == "")
	if err != nil {
		return err
	}
	d.pinned = true
	if !thin {
		return nil
	}
	c = claims[c.Block.Token]
	d.ref, err = c.backupIdentity(ctx, pool, d.generation, d.file != nil)
	if err != nil {
		return err
	}
	if parent.Token != "" {
		return d.compareParent(ctx, c, parent)
	}
	if stat != nil && stat.Logical > 0 {
		// Query the pinned read-only device, not the pool or moving origin.
		var st unix.Stat_t
		if err := unix.Fstat(int(d.file.Fd()), &st); err != nil {
			return err
		}
		status, err := blockCommand(ctx, "dmsetup", "status", "--noflush", "-j", strconv.Itoa(int(unix.Major(st.Rdev))), "-m", strconv.Itoa(int(unix.Minor(st.Rdev))))
		if err == nil {
			return stat.estimateThin(status, pool.chunk)
		}
	}
	return nil
}

// DM reports mapped sectors and the highest mapped sector, not positions.
// Allow each chunk to touch distinct comparison blocks, capped by the last
// possible block. A contiguous or exactly aligned mapping pays no extra.
func (s *MigrationDiskStat) estimateThin(status string, chunk int64) error {
	f := strings.Fields(status)
	if len(f) != 5 || f[0] != "0" || f[2] != "thin" {
		return nil // Unknown status format: retain the logical estimate.
	}
	sectors := s.Logical / 512
	if f[1] != strconv.FormatInt(sectors, 10) || chunk < 65536 || chunk > 1<<30 || chunk%65536 != 0 {
		return errors.New("invalid migration thin snapshot geometry")
	}
	mapped, err := strconv.ParseInt(f[3], 10, 64)
	blocks := 1 + (s.Logical-1)/chunk
	if err != nil || mapped < 0 || mapped%(chunk/512) != 0 || mapped/(chunk/512) > blocks {
		return errors.New("invalid migration thin mapping count")
	}
	if mapped == 0 && f[4] == "-" {
		s.EstimatedBytes, s.EstimateSource = 0, "thin-mapped"
		return nil
	}
	high, err := strconv.ParseInt(f[4], 10, 64)
	if err != nil || mapped == 0 || high < mapped-1 || high/(chunk/512) >= blocks {
		return errors.New("invalid highest mapped migration sector")
	}
	limit := s.Logical
	if high < sectors-1 {
		end := (high + 1) * 512
		limit = end + min((-end)&(migrationChunk-1), s.Logical-end)
	}
	perChunk := (chunk + migrationChunk - 1) &^ (migrationChunk - 1)
	if count := mapped / (chunk / 512); count <= limit/perChunk {
		limit = count * perChunk
	}
	s.EstimatedBytes, s.EstimateSource = limit, "thin-mapped"
	return nil
}

func (d *backupDisk) finishMigration(ctx context.Context, p blockPolicy, claims blockClaims, registry string) error {
	c, err := claims.lookup(p, d.request)
	if err != nil {
		return err
	}
	if c.SnapshotMigration != d.generation || c.SnapshotToken == "" {
		return errors.New("migration snapshot changed during copy")
	}
	if d.ref.Token == "" {
		return claims.removeSnapshot(ctx, &c, registry, true)
	}
	slot, err := c.migrationSlot(d.generation)
	if err != nil {
		return err
	}
	pool, err := c.backupPool(ctx)
	if err != nil {
		return err
	}
	if pool.pressure {
		return errors.New("thin pool pressure during migration")
	}
	if err := c.setBackupActive(ctx, pool, d.ref, false); err != nil {
		return err
	}
	c.MigrationRefs[slot] = d.ref
	c.SnapshotToken, c.SnapshotMigration = "", ""
	claims[c.Block.Token] = c
	return atomicColdJSON(registry, claims, 0600)
}

func (c blockClaim) hasMigrationToken(token string) bool {
	return c.MigrationRefs[0].Token == token || c.MigrationRefs[1].Token == token
}

func (c blockClaim) validMigrationRef(i int) bool {
	ref, other := c.MigrationRefs[i], c.MigrationRefs[1-i]
	return canonicalColdUUID(ref.Generation) && canonicalColdUUID(ref.Token) && ref.Identity != "" &&
		ref.Token != c.SnapshotToken && !c.hasBackupToken(ref.Token) &&
		ref.Token != other.Token && ref.Generation != other.Generation
}

func (c blockClaim) migrationSlot(generation string) (int, error) {
	slot := -1
	for i, ref := range c.MigrationRefs {
		if ref == (backupRef{}) {
			slot = i
		} else if ref.Generation == generation || !c.validMigrationRef(i) {
			return -1, errors.New("ambiguous or reused migration reference")
		}
	}
	if slot < 0 {
		return -1, errors.New("release previous migration generation before copying another")
	}
	return slot, nil
}

func releaseMigrationLVs(ctx context.Context, name, generation string) error {
	if !validName.MatchString(name) || !canonicalColdUUID(generation) {
		return errors.New("invalid migration snapshot release")
	}
	// Source cleanup also runs on hosts without a block registry.
	if _, err := os.Lstat(blockDir); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return withBlockRegistry(ctx, unix.LOCK_EX, false, func(ctx context.Context, _ blockPolicy, claims blockClaims) error {
		return claims.releaseMigration(ctx, name, generation, backupRegistry)
	})
}

func (claims blockClaims) releaseMigration(ctx context.Context, name, generation, registry string) error {
	var result error
	for token, c := range claims {
		if c.Name != name || c.SnapshotMigration != generation && c.MigrationRefs[0].Generation != generation && c.MigrationRefs[1].Generation != generation {
			continue
		}
		if token == "" || token != c.Block.Token || c.Identity == "" || c.State != "" {
			result = errors.Join(result, errors.New("invalid migration origin claim"))
			continue
		}
		result = errors.Join(result, claims.dropMigrationRefs(ctx, &c, generation, registry))
	}
	return result
}

// Only origin destruction or resize passes an empty generation (drop both).
func (claims blockClaims) dropMigrationRefs(ctx context.Context, c *blockClaim, generation, registry string) error {
	if c.SnapshotMigration != "" && (generation == "" || c.SnapshotMigration == generation) {
		if err := claims.removeSnapshot(ctx, c, registry, false); err != nil {
			return err
		}
	}
	for i, ref := range c.MigrationRefs {
		if ref == (backupRef{}) || generation != "" && ref.Generation != generation {
			continue
		}
		if !c.validMigrationRef(i) {
			return errors.New("ambiguous migration snapshot ownership")
		}
		old := *c
		old.SnapshotToken = ref.Token
		if err := claims.deleteSnapshotLV(ctx, old, ref.Identity, nil); err != nil {
			return err
		}
		c.MigrationRefs[i] = backupRef{}
		claims[c.Block.Token] = *c
		if err := atomicColdJSON(registry, claims, 0600); err != nil {
			return err
		}
	}
	return nil
}
