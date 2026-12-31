package vmrunner

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"time"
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

// account runs alongside the existing checks. No decision or reservation
// depends on the shadow result. Round each allocation before accumulating.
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

func (b PoolBudget) compare(target string, allowed bool) {
	if b.Limiting == "unknown" || b.Limiting == "" {
		slog.Warn("LVM capacity shadow unavailable", "target", target, "overflow", b.Overflow)
		return
	}
	if allowed != b.fits() {
		slog.Warn("LVM capacity shadow mismatch", "target", target, "allowed", allowed, "budget", b)
	}
}

func (b PoolBudget) String() string {
	return fmt.Sprintf("limit=%s promised=%d demand=%d reserve=%d remaining=%d shortfall(vg=%d data=%d metadata=%d)", b.Limiting, b.Promised, b.Demand, b.Reserve, b.Remaining, -min(0, b.VGLeft), -min(0, b.DataLeft), -min(0, b.MetadataLeft))
}

type poolCheck struct {
	poolSample
	Budget PoolBudget
}

// Include virtual writes even when the existing policy allows overcommit.
// Failure to collect extra evidence must never change that policy.
func (c *poolCheck) observeWrites(ctx context.Context) {
	if c.Thin == nil {
		return
	}
	ctx, cancel := context.WithTimeout(haProbeContext(ctx), 2*time.Second)
	defer cancel()
	vg, _, _ := strings.Cut(c.Target, "/")
	volumes, err := haVGInventory(ctx, vg, strings.ReplaceAll(c.VG.UUID, "-", ""))
	if err != nil || !c.Thin.validFor(c.VG) || c.projectThin(volumes) != nil {
		c.Budget = PoolBudget{Limiting: "unknown"}
	}
}

func observeAllocation(ctx context.Context, dir, target string, size, promised int64) PoolBudget {
	ctx, cancel := context.WithTimeout(haProbeContext(ctx), 2*time.Second)
	defer cancel()
	c, err := checkPoolSpace(ctx, dir, target, nil)
	if err != nil {
		return PoolBudget{Limiting: "unknown"}
	}
	c.hold(promised)
	c.observeWrites(ctx)
	c.account(&c.Budget, &c.Budget.Demand, size, c.Unit)
	return c.Budget
}

// As in poolCapacity, observe writers before LVM so a finishing write
// cannot disappear from both the outstanding and physical byte counts.
func checkPoolSpace(ctx context.Context, dir, target string, groups map[string]VGCapacity) (poolCheck, error) {
	var sizes []int64
	if strings.Contains(target, "/") {
		var err error
		sizes, err = thinWrites(dir, target, false)
		if err != nil {
			return poolCheck{}, err
		}
	}
	s, err := samplePool(ctx, target, groups)
	c := poolCheck{poolSample: s}
	if err != nil {
		return c, err
	}
	c.account(&c.Budget, &c.Budget.Promised, 0, c.Unit)
	for _, size := range sizes {
		units := (size-1)/c.Unit + 1
		c.Free -= min(units, c.Free/c.Unit) * c.Unit
		c.account(&c.Budget, &c.Budget.Promised, size, c.Unit)
	}
	return c, nil
}

func (c *poolCheck) hold(amount int64) {
	c.Free = max(0, c.Free-amount)
	c.account(&c.Budget, &c.Budget.Promised, amount, 1)
}

func (c *poolCheck) charge(amount, copies int64) bool {
	allowed := amount > 0 && amount <= c.Free/copies
	for range copies {
		c.account(&c.Budget, &c.Budget.Demand, amount, c.Unit)
	}
	c.Budget.compare(c.Target, allowed)
	if allowed {
		c.Free -= amount * copies
	}
	return allowed
}
