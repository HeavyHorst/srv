package vmrunner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const poolReportPath = "/vm/pool-report-v1"

// PoolReport is an observation, never an allocation receipt. Groups and
// pools are indexed by resolved LVM name, not by user-facing alias.
type PoolReport struct {
	Measured time.Time
	Aliases  map[string]string
	Groups   map[string]VGCapacity
	Pools    map[string]PoolObservation
}

type PoolObservation struct {
	Thin   *ThinCapacity
	Unit   int64
	Budget PoolBudget
	Error  string
	// Rounded resource minima in bytes, not deducted from Budget.
	MinVG, MinData, MinMetadata int64
	SnapshotUsedPercent         *float64 // maximum active classic snapshot, thick only
}

func (o PoolObservation) validLimits() bool {
	if o.MinVG < 0 || o.MinData < 0 || o.MinMetadata < 0 {
		return false
	}
	if o.Thin != nil {
		return o.MinVG == 0 && o.MinData%o.Thin.Chunk == 0 && o.MinMetadata%mappingBytes == 0 && o.SnapshotUsedPercent == nil
	}
	p := o.SnapshotUsedPercent
	return o.MinVG%o.Unit == 0 && o.MinData == 0 && o.MinMetadata == 0 && (p == nil || *p >= 0 && *p <= 100)
}

func (o *PoolObservation) observeLimits(opt poolOptions, volumes map[string]haCaptureLV) error {
	if o.Thin != nil {
		o.MinData = roundUpToMultiple(int64(opt.MinData), o.Thin.Chunk)
		o.MinMetadata = roundUpToMultiple(int64(opt.MinMetadata), mappingBytes)
	} else {
		o.MinVG = roundUpToMultiple(int64(opt.MinVG), o.Unit)
		for _, lv := range volumes {
			if lv.attr[0] != 's' && lv.attr[0] != 'S' || lv.attr[4] == '-' {
				continue
			}
			used, err := strconv.ParseFloat(lv.dataPercent, 64)
			if lv.attr[4] != 'a' || lv.attr[8] != '-' || lv.pool != "" || err != nil || !(used >= 0 && used <= 100) {
				return errors.New("unknown classic snapshot usage")
			}
			if o.SnapshotUsedPercent == nil || used > *o.SnapshotUsedPercent {
				o.SnapshotUsedPercent = &used
			}
		}
	}
	if !o.validLimits() {
		return errors.New("invalid or overflowing pool minimum")
	}
	return nil
}

func (c *Client) PoolReport(ctx context.Context) (PoolReport, error) {
	var report PoolReport
	if err := c.post(ctx, poolReportPath, struct{}{}, &report); err != nil {
		return PoolReport{}, err
	}
	if report.Measured.IsZero() || report.Groups == nil || report.Pools == nil {
		return PoolReport{}, errors.New("invalid pool report")
	}
	for _, target := range report.Aliases {
		if _, ok := report.Pools[target]; !ok {
			return PoolReport{}, errors.New("missing pool observation")
		}
	}
	for target, o := range report.Pools {
		vg, _, thin := strings.Cut(target, "/")
		g := report.Groups[vg]
		if o.Error != "" {
			if o.Budget.Remaining != 0 || o.Budget.fits() || o.SnapshotUsedPercent != nil {
				return PoolReport{}, errors.New("invalid failed observation")
			}
			continue
		}
		if !poolNameRE.MatchString(target) || !g.valid() || thin != (o.Thin != nil) || o.Unit <= 0 || o.Unit%g.Extent != 0 || !o.Thin.validFor(g) {
			return PoolReport{}, errors.New("invalid pool identity or geometry")
		}
		if !o.validLimits() {
			return PoolReport{}, errors.New("invalid pool limits")
		}
		s := poolSample{VG: g, Thin: o.Thin, Unit: o.Unit}
		var b PoolBudget
		s.account(&b, &b.Promised, o.Budget.Promised, 1)
		s.account(&b, &b.Demand, o.Budget.Demand, 1)
		s.account(&b, &b.Reserve, o.Budget.Reserve, 1)
		if b.Overflow || b != o.Budget {
			return PoolReport{}, errors.New("inconsistent pool budget")
		}
	}
	return report, nil
}

func (s *Server) handlePoolReport(w http.ResponseWriter, r *http.Request) {
	p, err := readBlockPolicy()
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		respondError(w, 500, err)
		return
	}
	ctx, cancel := context.WithTimeout(haProbeContext(r.Context()), 10*time.Second)
	defer cancel()
	report, err := s.poolReport(ctx, p, blockDir)
	if err != nil {
		respondError(w, 500, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(report)
}

func (s *Server) poolReport(ctx context.Context, p blockPolicy, dir string) (PoolReport, error) {
	r := PoolReport{Measured: time.Now(), Aliases: p.Pools, Groups: make(map[string]VGCapacity), Pools: make(map[string]PoolObservation)}
	var replicaTarget string
	if h := s.config.HA; h != nil {
		node, err := s.haNode()
		if err != nil {
			return PoolReport{}, err
		}
		if node == 2 {
			r.Aliases = nil
			return r, nil
		}
		replicaTarget, err = p.target(BlockVolume{Storage: h.Data[node].Pool})
		if err != nil {
			return PoolReport{}, err
		}
	}
	if err := p.validateAliases(); err != nil {
		return PoolReport{}, err
	}
	if len(p.Pools) == 0 {
		return r, nil
	}
	holds, err := readPoolHolds(dir)
	if err != nil {
		return PoolReport{}, err
	}
	type inventory struct {
		volumes map[string]haCaptureLV
		err     error
	}
	inventories := make(map[string]inventory)
	// A thick receipt may discharge a promise only if the allocation was
	// already visible BEFORE measuring free extents, even with VG aliases.
	var replicaVG string
	if replicaTarget != "" && !strings.Contains(replicaTarget, "/") {
		id, count, err := vgIdentityAndCount(ctx, replicaTarget)
		if err != nil {
			return PoolReport{}, err
		}
		replicaVG = id
		volumes := make(map[string]haCaptureLV)
		if count != "0" {
			volumes, err = readVGInventory(ctx, replicaTarget, strings.ReplaceAll(id, "-", ""), true)
			if err != nil || strconv.Itoa(len(volumes)) != count {
				return PoolReport{}, errors.Join(err, errors.New("inconsistent HA VG inventory"))
			}
		}
		inventories[replicaTarget] = inventory{volumes: volumes}
	}
	for alias := range p.Pools {
		target, err := p.target(BlockVolume{Storage: alias})
		if err != nil {
			return PoolReport{}, err
		}
		if _, ok := r.Pools[target]; ok {
			continue
		}
		c, err := checkPoolSpace(ctx, dir, target, r.Groups)
		o := PoolObservation{Thin: c.Thin, Unit: c.Unit}
		vg, _, _ := strings.Cut(target, "/")
		if err == nil && (!c.VG.valid() || !c.Thin.validFor(c.VG) || vg == replicaTarget && replicaVG != "" && replicaVG != c.VG.UUID) {
			err = errors.New("invalid or changed pool identity")
		}
		inv, sampled := inventories[vg]
		if err == nil && !sampled {
			inv.volumes, inv.err = readVGInventory(ctx, vg, strings.ReplaceAll(c.VG.UUID, "-", ""), true)
			inventories[vg] = inv
		}
		if err == nil {
			err = inv.err
		}
		if err == nil {
			err = s.projectWrites(&c, holds, inv.volumes, target == replicaTarget)
		}
		if err == nil && !c.Budget.Overflow {
			err = o.observeLimits(p.Options[alias], inv.volumes)
		}
		if err != nil {
			o = PoolObservation{Thin: c.Thin, Unit: c.Unit, Error: err.Error()}
		} else {
			o.Budget = c.Budget
			if c.Budget.Overflow {
				o.Error = "pool reservation overflow"
			}
		}
		r.Pools[target] = o
	}
	return r, ctx.Err()
}

// A full rewrite of every thin LV covers shared chunks, foreign writers,
// retained snapshots and resync. Do not count the same replica from a hold
// and a journal. A hold without a matching journal remains outstanding.
func (c *poolCheck) projectThin(volumes map[string]haCaptureLV) error {
	if _, pool, thin := strings.Cut(c.Target, "/"); thin {
		if volumes[pool].id != c.Thin.UUID {
			return errors.New("thin pool changed during inventory")
		}
		for _, lv := range volumes {
			if lv.pool != pool {
				continue
			}
			if lv.attr[0] != 'V' {
				return errors.New("unexpected thin volume")
			}
			c.account(&c.Budget, &c.Budget.Demand, lv.size, c.Thin.Chunk)
		}
	}
	return nil
}

func (s *Server) projectWrites(c *poolCheck, holds haPoolHolds, volumes map[string]haCaptureLV, replica bool) error {
	if err := c.projectThin(volumes); err != nil {
		return err
	}
	seen := make(map[string]bool)
	if replica {
		entries, err := os.ReadDir(s.haRoot())
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		for _, entry := range entries {
			r, err := readHARecord(filepath.Join(s.haRoot(), entry.Name()))
			if err != nil {
				return err
			}
			if r.Step == "retired" || r.Step == "purged" {
				continue
			}
			set := r.Request.Set
			key := haSpaceKey(set)
			if set.Topology != s.config.HA.Digest() || len(set.Sizes) == 0 || holds[key].Pool != "" && holds[key].Pool != c.Target {
				return errors.New("unknown HA storage promise")
			}
			need, err := r.outstandingReplica(c.poolSample, volumes)
			if err != nil {
				return err
			}
			c.hold(need)
			seen[key] = true
		}
	}
	for key, h := range holds {
		c.hold(h.Sources[c.Target])
		if !seen[key] && h.Pool == c.Target {
			c.hold(h.Replica)
		}
	}
	return nil
}

// Only a matching receipt discharges a promise. The VG already excludes
// allocated extents; possible thin writes are budgeted independently.
func (r haRecord) outstandingReplica(s poolSample, volumes map[string]haCaptureLV) (int64, error) {
	vg, pool, _ := strings.Cut(s.Target, "/")
	var total int64
	for i, size := range r.Request.Set.Sizes {
		need, err := haReplicaSize(size, s.Unit)
		if err != nil {
			return 0, err
		}
		if i < len(r.LVs) {
			name := fmt.Sprintf("srv-ha-%s-%d", r.Request.Set.ResourceID, i)
			lv, allocated := volumes[name], r.LVs[i]
			if allocated.Path == "/dev/"+vg+"/"+name && allocated.UUID == lv.id && allocated.Size == need && lv.size == need && lv.pool == pool {
				continue
			}
		}
		if need > math.MaxInt64-total {
			return 0, errors.New("HA storage promise overflow")
		}
		total += need
	}
	return total, nil
}
