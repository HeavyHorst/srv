package vmrunner

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"hegel.dev/go/hegel"
	"srv/test/lifecycle"
)

// Crash on either side of each lvcreate receipt. The two fixture disks
// (64 and 128 MiB) need 84 and 148 MiB after DRBD overhead and rounding.
func TestPoolStateMachine(t *testing.T) {
	d := testDRBD(t, 0)
	d.h.Data[0].Name, d.h.Data[0].Pool = "alpha", "ha"
	d.set.Topology = d.h.Digest()
	limit, opts := lifecycle.Profile(t, 64, 3, 6)
	hegel.Test(t, func(t *hegel.T) {
		must := func(err error) {
			if err != nil {
				t.Fatal(err)
			}
		}
		cfg := ServerConfig{HA: d.h, HAHost: "alpha", JailerBaseDir: t.TempDir()}
		dir := filepath.Join(NewServer(nil, cfg).haRoot(), d.set.ResourceID)
		must(os.MkdirAll(dir, 0700))
		registry := t.TempDir()
		const unit = 4 << 20
		const full = 232 << 20
		sample := poolSample{Target: "vg", Unit: unit, VG: VGCapacity{Extent: unit, FreeExtents: 128}}
		volumes := map[string]haCaptureLV{}
		var demand int64
		pool, attr := "", "-wi-a-----"
		if hegel.Draw(t, hegel.Booleans()) {
			pool, attr = "thin", "Vwi-a-tz--"
			sample.Target = "vg/thin"
			sample.Thin = &ThinCapacity{UUID: captureID, Chunk: 65536, Data: PoolSpace{FreeBytes: 512 << 20}, Metadata: PoolSpace{FreeBytes: 1 << 20}}
			volumes[pool] = haCaptureLV{id: captureID}
			// Foreign writers also consume mappings, rounded per LV.
			volumes["foreign"] = haCaptureLV{pool: pool, attr: attr, size: unit + 512}
			demand = unit + 65536
		}
		p := blockPolicy{Pools: map[string]string{"ha": sample.Target, "local": sample.Target}}
		steps := []string{"journal", "hold", "first-created", "first-bound", "second-created", "second-bound", "allocated"}
		cut := hegel.Draw(t, hegel.Integers(0, len(steps)-1))
		t.Event(sample.Target + "/" + steps[cut])
		r := haRecord{Request: HARequest{Set: d.set}, Step: "reserved"}
		must(r.write(dir))
		if cut >= 1 {
			holds := haPoolHolds{haSpaceKey(d.set): {Pool: sample.Target, Replica: full, Sources: map[string]int64{}}}
			must(atomicColdJSON(poolHoldsPath(registry), holds, 0600))
		}
		var paid int64
		for i, n := range []int64{84 << 20, 148 << 20} {
			if cut < 2+2*i {
				break
			}
			r.Pending = "allocate"
			must(r.write(dir))
			token := fmt.Sprintf("ha-%s-%d", d.set.ResourceID, i)
			name := "srv-" + token
			volumes[name] = haCaptureLV{id: d.lvs[i].UUID, size: n, pool: pool, attr: attr, tags: "srv." + token + ",srv.request." + d.set.RequestID}
			if sample.Thin == nil {
				sample.VG.FreeExtents -= n / unit
			} else {
				demand += n
			}
			if cut >= 3+2*i {
				r.LVs = append(r.LVs, haLV{Path: "/dev/vg/" + name, UUID: d.lvs[i].UUID, Size: n})
				must(r.write(dir))
				paid += n
			}
		}
		if cut == 6 {
			r.Step, r.Pending = "allocated", ""
			must(r.write(dir))
		}
		blocked := cut == 0 || cut == 2 || cut == 4
		// Only the published hold binds the original target across an alias change.
		if cut > 0 && hegel.Draw(t, hegel.Booleans()) {
			p.Pools["ha"] = "other"
			blocked = true
		}
		restarts := hegel.Draw(t, hegel.Integers(2, limit))
		for range restarts {
			s := NewServer(nil, cfg)
			holds, err := readPoolHolds(registry)
			must(err)
			c := poolCheck{poolSample: sample}
			err = s.projectWrites(t.Context(), p, &c, holds, volumes)
			if blocked {
				if !errors.Is(err, errPoolReview) {
					t.Fatalf("unproven pool charge after %s: %v", steps[cut], err)
				}
				continue
			}
			must(err)
			if got, want := c.Budget.Promised, full-paid; got < want {
				t.Fatalf("lost pool promise: got %d want %d", got, want)
			} else if got > want {
				t.Fatalf("duplicate pool promise: got %d want %d", got, want)
			}
			if c.Budget.Demand != demand {
				t.Fatalf("wrong thin rewrite charge: got %d want %d", c.Budget.Demand, demand)
			}
			if want := (sample.VG.FreeExtents*unit - demand - (full - paid)) / unit * unit; c.Budget.Remaining != want {
				t.Fatal("wrong remaining pool capacity", c.Budget, want)
			}
		}
	}, opts...)
}
