package vmrunner

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
)

// The first journal precedes the hold. Only its own reservation transaction
// may fill that gap. Other writers and read-only observations must wait.
type publishingPoolHold struct{}

const PoolReviewRequired = "storage receipts disagree; operator review required"

var errPoolReview = errors.New(PoolReviewRequired)

// Reconcile on every admission, including the first after a restart. Never
// acquire the HA root lock from inside the registry or repair a receipt from
// a sample. Atomic journal replacement can at worst cause a transient refusal.
func (s *Server) reconcilePool(ctx context.Context, p blockPolicy, c poolSample, holds haPoolHolds, volumes map[string]haCaptureLV) (map[string]haRecord, error) {
	node, err := s.haNode()
	if err != nil || node == 2 {
		return nil, err
	}
	pool, err := p.target(BlockVolume{Storage: s.config.HA.Data[node].Pool})
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(s.haRoot())
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	seen := make(map[string]haRecord)
	topology := s.config.HA.Digest()
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		r, err := readHARecord(filepath.Join(s.haRoot(), entry.Name()))
		if err != nil {
			if c.Target == pool {
				return nil, fmt.Errorf("%w: unreadable journal %s", errPoolReview, entry.Name())
			}
			continue
		}
		if r.Step == "purged" || r.Step == "retired" {
			continue
		}
		set := r.Request.Set
		if c.Target == pool && set.Topology != topology {
			return nil, fmt.Errorf("%w: topology changed", errPoolReview)
		}
		key := haSpaceKey(set)
		h, held := holds[key]
		if !held && r.Step == "reserved" && r.Pending == "" && len(r.LVs) == 0 && ctx.Value(publishingPoolHold{}) == key {
			continue
		}
		// A local virtual allocation normally skips inventory. After handoff
		// the LV receipts may be the only evidence of the original HA pool.
		if volumes == nil && c.Target != pool {
			vg, _, _ := strings.Cut(c.Target, "/")
			for _, lv := range r.LVs {
				if strings.HasPrefix(lv.Path, "/dev/"+vg+"/") {
					volumes, err = haVGInventory(ctx, vg, strings.ReplaceAll(c.VG.UUID, "-", ""))
					if err != nil {
						return nil, fmt.Errorf("%w: %w", errPoolReview, err)
					}
					break
				}
			}
		}
		if !r.matchesPool(p, node, pool, c, h, volumes) {
			return nil, fmt.Errorf("%w: %s on %s", errPoolReview, set.ResourceID, c.Target)
		}
		seen[key] = r
	}
	for key, h := range holds {
		if _, ok := seen[key]; !ok && (h.Pool == c.Target || h.Sources[c.Target] != 0) {
			return nil, fmt.Errorf("%w: unmatched hold on %s", errPoolReview, c.Target)
		}
	}
	return seen, nil
}

func (r haRecord) matchesPool(p blockPolicy, node int, pool string, c poolSample, h haPoolHold, volumes map[string]haCaptureLV) bool {
	set := r.Request.Set
	var source int64
	var targets map[string]bool
	if r.RoundTarget != nil && node == set.Source {
		targets = make(map[string]bool)
		for _, d := range r.Request.Disks {
			if d.Block.Token == "" {
				continue
			}
			target := p.Pools[d.Block.Storage]
			if c.Target == pool && (target == "" || h.Sources[target] == 0) {
				return false
			}
			targets[target] = true
			if target != c.Target {
				continue
			}
			n, err := haReplicaSize(d.Block.SizeBytes, c.Unit)
			copies := int64(1)
			if c.Thin != nil {
				copies = 3
			}
			if err != nil || n > (math.MaxInt64-source)/copies {
				return false
			}
			source += copies * n
		}
	}
	if source != h.Sources[c.Target] || h.Pool == c.Target && pool != c.Target {
		return false
	}
	if pool != c.Target {
		// Legacy paths identify the VG but not the thin pool. Only a
		// matching live UUID can prove the replica is on another target.
		vg, thin, _ := strings.Cut(c.Target, "/")
		for _, lv := range r.LVs {
			if name, ok := strings.CutPrefix(lv.Path, "/dev/"+vg+"/"); ok {
				v, found := volumes[name]
				if !found || v.id != lv.UUID || v.pool == thin {
					return false
				}
			}
		}
		return true
	}
	// Round checks visit the replica pool and every listed source. Prove
	// that the ledger has not silently dropped an entire source pool.
	if len(targets) != len(h.Sources) {
		return false
	}
	staged := r.RoundTarget != nil
	switch r.Step {
	case "reserved", "allocated", "configured", "linked", "ready", "initialized", "synced", "copied":
		staged = true
	}
	if staged != (h.Pool == pool) || len(set.Sizes) == 0 || len(r.LVs) > len(set.Sizes) || r.Step != "reserved" && len(r.LVs) != len(set.Sizes) {
		return false
	}
	var full, overhead int64
	vg, thin, _ := strings.Cut(pool, "/")
	for i, size := range set.Sizes {
		n, err := haReplicaSize(size, c.Unit)
		if err != nil || n > math.MaxInt64-full {
			return false
		}
		full += n
		overhead += n - size
		token := fmt.Sprintf("ha-%s-%d", set.ResourceID, i)
		name := "srv-" + token
		v, found := volumes[name]
		if i >= len(r.LVs) {
			// No durable UUID: never adopt by name or tags.
			if found {
				return false
			}
			continue
		}
		lv := r.LVs[i]
		if !found || lv.Path != "/dev/"+vg+"/"+name || lv.UUID != v.id || lv.Size != n || v.size != n ||
			v.pool != thin || v.origin != "" || !replicaTagsMatch(v.tags, token, set.RequestID) {
			return false
		}
	}
	return !staged || h.Replica == full || r.RoundTarget != nil && r.Step == "synced" && c.Thin != nil && h.Replica == overhead
}
