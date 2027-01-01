package vmrunner

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
)

// All quantities are bytes in the respective resource. A negative balance
// is a shortfall, not zero free space. Overflow invalidates the observation.
type PoolBudget struct {
	Promised, Demand, Reserve      int64
	VGLeft, DataLeft, MetadataLeft int64
	Remaining                      int64
	Limiting                       string
	Overflow                       bool
}

// Round each allocation before accumulating. Overflow poisons the whole check.
func (s poolSample) account(b *PoolBudget, category *int64, amount, unit int64) {
	if b.Limiting == "unknown" {
		return
	}
	if amount < 0 || unit <= 0 || amount > 0 && (amount-1)/unit >= (math.MaxInt64-b.Promised-b.Demand-b.Reserve)/unit {
		*b = PoolBudget{Overflow: true, Limiting: "unknown"}
		return
	}
	if amount > 0 {
		*category += ((amount-1)/unit + 1) * unit
	}
	total := b.Promised + b.Demand + b.Reserve
	if p := s.Thin; p != nil {
		chunks := total / p.Chunk
		if total%p.Chunk != 0 {
			chunks++
		}
		b.DataLeft = p.Data.FreeBytes - total
		b.MetadataLeft = p.Metadata.FreeBytes - chunks*mappingBytes
		b.Remaining, b.Limiting = max(0, b.DataLeft), "data"
		if b.MetadataLeft < 0 || b.MetadataLeft/mappingBytes < b.Remaining/p.Chunk {
			b.Remaining, b.Limiting = max(0, b.MetadataLeft)/mappingBytes*p.Chunk, "metadata"
		}
	} else {
		b.VGLeft = s.VG.FreeExtents*s.VG.Extent - total
		b.Remaining, b.Limiting = max(0, b.VGLeft), "vg"
	}
	b.Remaining -= b.Remaining % s.Unit
}

func (b PoolBudget) fits() bool {
	return !b.Overflow && b.Limiting != "" && b.Limiting != "unknown" && b.VGLeft >= 0 && b.DataLeft >= 0 && b.MetadataLeft >= 0
}

func (b PoolBudget) String() string {
	return fmt.Sprintf("limit=%s promised=%d demand=%d reserve=%d remaining=%d shortfall(vg=%d data=%d metadata=%d)", b.Limiting, b.Promised, b.Demand, b.Reserve, b.Remaining, -min(0, b.VGLeft), -min(0, b.DataLeft), -min(0, b.MetadataLeft))
}

type poolCheck struct {
	poolSample
	dir       string
	inventory map[string]haCaptureLV
	confirmed map[string]haRecord
	Budget    PoolBudget
	limits    PoolObservation
	rewrites  map[string]int64
}

type poolPolicyKey struct{}

func withPoolPolicy(ctx context.Context, p blockPolicy) context.Context {
	return context.WithValue(ctx, poolPolicyKey{}, p)
}

// Use the registry's policy snapshot. Stream monitors outside the registry
// must reload policy rather than relying on a cached monitoring report.
func (c *poolCheck) prepare(ctx context.Context, full bool) error {
	p, ok := ctx.Value(poolPolicyKey{}).(blockPolicy)
	if !ok {
		var err error
		p, err = readBlockPolicy()
		if err != nil {
			return err
		}
	}
	if err := p.validateAliases(); err != nil {
		return err
	}
	if !c.VG.valid() || !c.Thin.validFor(c.VG) || c.Unit <= 0 {
		return errors.New("invalid pool identity or geometry")
	}
	var alias string
	for name, target := range p.Pools {
		if target == c.Target {
			alias = name
			break
		}
	}
	if alias == "" {
		return errors.New("pool no longer configured")
	}
	volumes := c.inventory
	vg, pool, _ := strings.Cut(c.Target, "/")
	if c.Thin == nil && volumes == nil || c.Thin != nil && full {
		var err error
		volumes, err = readVGInventory(ctx, vg, strings.ReplaceAll(c.VG.UUID, "-", ""), c.Thin == nil)
		if err != nil {
			return err
		}
	}
	if s, ok := ctx.Value(poolServerKey{}).(*Server); ok {
		holds, err := readPoolHolds(c.dir)
		if err != nil {
			return err
		}
		records, err := s.reconcilePool(ctx, p, c.poolSample, holds, volumes)
		if err != nil {
			return err
		}
		if c.inventory != nil || c.Thin != nil && full {
			c.confirmed = records
		}
	}
	if c.Thin == nil || full {
		// Keep the full lease (or the larger post-grow demand), not a
		// second rewrite of the same LV. Never credit a name alone.
		if len(c.rewrites) != 0 {
			for name, lv := range volumes {
				token, managed := strings.CutPrefix(name, "srv-")
				if !managed || lv.pool != pool || lv.attr[0] != 'V' || !slices.Contains(strings.Split(lv.tags, ","), "srv."+token) {
					continue
				}
				identity := "dm/uuid:LVM-" + strings.ReplaceAll(c.VG.UUID+lv.id, "-", "")
				if c.rewrites[receiptKey(token+":"+identity)] == lv.size {
					delete(volumes, name)
				}
			}
		}
		if err := c.projectThin(volumes); err != nil {
			return err
		}
	}
	c.limits = PoolObservation{Thin: c.Thin, Unit: c.Unit}
	c.Free = c.Budget.Remaining
	return c.limits.observeLimits(p.Options[alias], volumes)
}

func (c *poolCheck) admit(ctx context.Context) error {
	if c.limits.Unit == 0 {
		if err := c.prepare(ctx, false); err != nil {
			return err
		}
	}
	c.limits.Budget = c.Budget
	return c.limits.Admit(c.VG)
}

// Admit checks one fresh observation. The backup margin protects the same
// space as the configured minimum and the 90% stop, not an additional write.
func (o PoolObservation) Admit(g VGCapacity) error {
	b := o.Budget
	if !o.validBudget(g) {
		return errors.New("pool capacity unavailable")
	}
	var failures []error
	check := func(name string, size, left, minimum int64) {
		// At exactly 90% used, even one more allocation is forbidden.
		if required := max(size/10+1, minimum); left < required {
			failures = append(failures, fmt.Errorf("%s needs %d free bytes, projected %d", name, required, left))
		}
	}
	if !b.fits() {
		failures = append(failures, fmt.Errorf("insufficient capacity: %s", b))
	}
	if t := o.Thin; t != nil {
		var writes PoolBudget
		s := poolSample{Thin: t, Unit: o.Unit}
		s.account(&writes, &writes.Demand, b.Promised+b.Demand, 1)
		check("data", t.Data.Bytes, writes.DataLeft, o.MinData)
		check("metadata", t.Metadata.Bytes, writes.MetadataLeft, o.MinMetadata)
	} else {
		check("vg", g.TotalExtents*g.Extent, b.VGLeft+b.Reserve, o.MinVG)
		if o.SnapshotUsedPercent != nil && *o.SnapshotUsedPercent >= 90 {
			failures = append(failures, errors.New("classic snapshot usage >= 90%"))
		}
	}
	return errors.Join(failures...)
}

// As in poolCapacity, observe writers before LVM so a finishing write
// cannot disappear from both the outstanding and physical byte counts.
func checkPoolSpace(ctx context.Context, dir, target string, groups map[string]VGCapacity) (poolCheck, error) {
	var sizes []int64
	var rewrites map[string]int64
	var inventory map[string]haCaptureLV
	var id string
	if strings.Contains(target, "/") {
		var err error
		rewrites = make(map[string]int64)
		sizes, err = thinWrites(dir, target, false, rewrites)
		if err != nil {
			return poolCheck{}, err
		}
	} else if groups == nil && ctx.Value(poolServerKey{}) != nil {
		// The report samples once per VG itself. For admission, establish
		// which thick allocations exist before reading free extents.
		var err error
		id, inventory, err = thickInventory(ctx, target)
		if err != nil {
			return poolCheck{}, err
		}
	}
	s, err := samplePool(ctx, target, groups)
	c := poolCheck{poolSample: s, rewrites: rewrites, dir: dir, inventory: inventory}
	if err != nil {
		return c, err
	}
	if id != "" && id != s.VG.UUID {
		return c, errors.New("VG changed during inventory")
	}
	c.account(&c.Budget, &c.Budget.Promised, 0, c.Unit)
	for _, size := range sizes {
		c.account(&c.Budget, &c.Budget.Promised, size, c.Thin.Chunk)
	}
	c.Free = c.Budget.Remaining // Round the remainder to HA units only once.
	return c, nil
}

// The VG sample excludes allocated extents. A full thin projection already
// charges the entire LV, including the overhead left after settlement.
func (c *poolCheck) outstanding(holds haPoolHolds) haPoolHolds {
	if len(c.confirmed) == 0 {
		return holds
	}
	out := maps.Clone(holds)
	for key, h := range out {
		if h.Pool == c.Target && h.Replica != 0 {
			for _, lv := range c.confirmed[key].LVs {
				h.Replica = max(0, h.Replica-lv.Size)
			}
			out[key] = h
		}
	}
	return out
}

func (c *poolCheck) hold(amount int64) {
	c.Free = max(0, c.Free-amount)
	c.account(&c.Budget, &c.Budget.Promised, amount, 1)
}

func (c *poolCheck) charge(amount, copies int64) {
	for range copies {
		c.account(&c.Budget, &c.Budget.Demand, amount, c.Unit)
	}
}
