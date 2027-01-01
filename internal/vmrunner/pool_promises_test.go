package vmrunner

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestPoolConcurrentPromises(t *testing.T) {
	d := testDRBD(t, 0)
	d.h.Data[0].Name, d.h.Data[0].Pool = "alpha", "ha"
	d.set.Topology = d.h.Digest()
	cfg := ServerConfig{HA: d.h, HAHost: "alpha", JailerBaseDir: t.TempDir()}
	s := NewServer(nil, cfg)
	ctx := context.WithValue(t.Context(), poolServerKey{}, s)
	q := HARequest{Action: "reserve", Set: d.set}
	path := filepath.Join(s.haRoot(), d.set.ResourceID)
	if err := os.MkdirAll(s.haRoot(), 0700); err != nil {
		t.Fatal(err)
	}
	const target = "vg/pool"
	p := blockPolicy{Pools: map[string]string{"ha": target, "local": target}}
	r := blockRegistry{t.TempDir(), func(bool) (blockPolicy, blockClaims, error) { return p, nil, nil }}
	installAdmissionLVM(t, r.dir, 4<<20, 0, 128, "a:p:m:pool:twi-aotz--:0:0:65536:314572800:67108864")
	// LVM's percentage guard takes one chunk. With 232 MiB of replicas
	// the next write hits 90% at 38 MiB minus that chunk, on either alias.
	const stop = 38<<20 - 65536
	var w thinWrite
	defer w.close()
	local := func(ctx context.Context, size int64) error {
		return r.withLock(ctx, unix.LOCK_EX, true, func(ctx context.Context, p blockPolicy, _ blockClaims) error {
			b := BlockVolume{Storage: "local", SizeBytes: size}
			pool, err := p.target(b)
			if err != nil {
				return err
			}
			return w.begin(ctx, r.dir, blockClaim{Block: b, Target: pool})
		})
	}
	haDone := make(chan error, 1)
	go func() {
		record := haRecord{Request: q, Step: "reserved"}
		if err := record.publishLocked(path); err != nil {
			haDone <- err
			return
		}
		haDone <- s.updateRoundSpace(ctx, r, 0, q, false)
	}()
	localErr := local(ctx, stop)
	haErr := <-haDone
	if (localErr == nil) == (haErr == nil) {
		t.Fatal("expected exactly one promise", localErr, haErr)
	}
	if haErr != nil {
		if !strings.Contains(haErr.Error(), "insufficient combined") {
			t.Fatal(haErr)
		}
		if holds, err := readPoolHolds(r.dir); err != nil || len(holds) != 0 {
			t.Fatal("rejected HA request published a promise", holds, err)
		}
		w.close()
		if err := s.updateRoundSpace(ctx, r, 0, q, false); err != nil {
			t.Fatal(err)
		}
	} else if !errors.Is(localErr, errPoolReview) && !strings.Contains(localErr.Error(), "after HA reservations") {
		t.Fatal(localErr)
	}

	// Lose the reply and query from a fresh runner twice. Status must
	// neither grant another hold nor consume the original's space again.
	q.Action = "reserve-status"
	for range 2 {
		s = NewServer(nil, cfg)
		ctx = context.WithValue(t.Context(), poolServerKey{}, s)
		if err := s.updateRoundSpace(ctx, r, 0, q, false); err != nil {
			t.Fatal(err)
		}
		holds, err := readPoolHolds(r.dir)
		if err != nil || len(holds) != 1 || holds[haSpaceKey(q.Set)].Replica != 232<<20 {
			t.Fatal("wrong recovered promise", holds, err)
		}
		if err := local(ctx, stop); err == nil || !strings.Contains(err.Error(), "data needs") {
			t.Fatal("lost HA charge after restart", err)
		}
		if err := local(ctx, stop-65536); err != nil {
			t.Fatal("double HA charge after restart", err)
		}
		w.close()
	}
}

func TestThinReplicaAdmission(t *testing.T) {
	d := testDRBD(t, 0)
	d.h.Data[0].Name, d.h.Data[0].Pool = "alpha", "ha"
	d.h.PortMin, d.h.PortMax, d.h.MinorMax = 7789, 7792, 5
	d.set.Topology = d.h.Digest()
	s := NewServer(nil, ServerConfig{HA: d.h, HAHost: "alpha", JailerBaseDir: t.TempDir()})
	dir := filepath.Join(s.haRoot(), d.set.ResourceID)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	const target = "vg/pool"
	p := blockPolicy{Pools: map[string]string{"ha": target, "local": target}}
	ctx := withPoolPolicy(context.WithValue(t.Context(), poolServerKey{}, s), p)
	reg := blockRegistry{t.TempDir(), func(bool) (blockPolicy, blockClaims, error) { return p, nil, nil }}
	installAdmissionLVM(t, reg.dir, 4<<20, 0, 128, "a:p:m:pool:twi-aotz--:0:0:65536:419430400:67108864")
	if err := atomicColdJSON(poolHoldsPath(reg.dir), haPoolHolds{haSpaceKey(d.set): {Pool: target, Replica: 232 << 20, Sources: map[string]int64{}}}, 0600); err != nil {
		t.Fatal(err)
	}
	r := haRecord{Request: HARequest{Set: d.set}, Step: "reserved", Pending: "allocate"}
	next := HASet{ResourceID: "next", RequestID: "new", Sizes: []int64{104 << 20}}
	rows := captureVG + ":COUNT:pool:" + captureID + "::419430400:twi-aotz--:::"
	for i, size := range []int64{84 << 20, 148 << 20} {
		name := fmt.Sprintf("srv-ha-%s-%d", d.set.ResourceID, i)
		rows += fmt.Sprintf("\n%s:COUNT:%s:%s:pool:%d:Vwi-aotz--::srv.%s,srv.request.%s:", captureVG, name, d.lvs[i].UUID, size, name[4:], d.set.RequestID)
		r.LVs = append(r.LVs, haLV{Path: "/dev/vg/" + name, UUID: d.lvs[i].UUID, Size: size})
		if err := r.write(dir); err != nil {
			t.Fatal(err)
		}
		script := `#!/bin/sh
case "$*" in *lv_descendants*) echo '` + strings.ReplaceAll(rows, "COUNT", fmt.Sprint(i+2)) + `';; *) echo '` + captureVG + `:` + captureID + `:Meta01-0000-1111-2222-3333-4444-555555:pool:twi-aotz--:0:0:65536:419430400:67108864';; esac`
		if err := os.WriteFile(filepath.Join(reg.dir, "lvs"), []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
		// 232 MiB plus 124 fits; another extent reaches the 90% stop.
		if err := admitPoolSpace(ctx, reg.dir, target, 124<<20); err != nil {
			t.Errorf("prefix %d: %v", i+1, err)
		}
		if err := admitPoolSpace(ctx, reg.dir, target, 128<<20); err == nil {
			t.Fatal("lost replica demand")
		}
		var inv HAInventory
		if err := reg.reserveCapacity(ctx, "ha", &inv); err != nil {
			t.Fatal(err)
		}
		if _, err := haPlacementFor(d.h, 0, next, []HASet{d.set}, inv); err != nil {
			t.Errorf("placement: %v", err)
		}
	}
}

func TestPoolResourceLimits(t *testing.T) {
	const unit = 65536
	g := VGCapacity{UUID: captureVG, Extent: unit, TotalExtents: 100, FreeExtents: 100}
	for _, resource := range []string{"vg", "data", "metadata"} {
		t.Run(resource, func(t *testing.T) {
			s := poolSample{VG: g, Unit: unit}
			if resource != "vg" {
				s.Thin = &ThinCapacity{VGUUID: captureVG, UUID: captureID, MetadataUUID: "Meta01-0000-1111-2222-3333-4444-555555",
					Active: true, Writable: true, Healthy: true, Zeroing: true, Chunk: unit,
					Data: PoolSpace{Bytes: 100 * unit, FreeBytes: 100 * unit}, Metadata: PoolSpace{Bytes: 100 * 64, FreeBytes: 100 * 64}}
				if resource == "data" {
					s.Thin.Metadata = PoolSpace{Bytes: 200 * 64, FreeBytes: 200 * 64}
				} else {
					s.Thin.Data = PoolSpace{Bytes: 200 * unit, FreeBytes: 200 * unit}
				}
			}
			for _, delta := range []int64{-1, 0, 1} {
				o := PoolObservation{Unit: unit, Thin: s.Thin}
				s.account(&o.Budget, &o.Budget.Promised, 10*unit, unit)
				s.account(&o.Budget, &o.Budget.Demand, (80+delta)*unit, unit)
				if err := o.Admit(g); (err == nil) != (delta < 0) {
					t.Fatal("90% boundary", delta, err)
				}
				o.Budget = PoolBudget{}
				s.account(&o.Budget, &o.Budget.Demand, 80*unit, unit)
				var opt poolOptions
				switch resource {
				case "vg":
					opt.MinVG = minimumBytes(20*unit + delta)
				case "data":
					opt.MinData = minimumBytes(20*unit + delta)
				case "metadata":
					opt.MinMetadata = minimumBytes(20*64 + delta)
				}
				if err := o.observeLimits(opt, nil); err != nil {
					t.Fatal(err)
				}
				if err := o.Admit(g); (err == nil) != (delta <= 0) {
					t.Fatal("absolute minimum boundary", delta, err)
				}
			}
		})
	}
	for _, delta := range []int64{-1, 0, 1} {
		var b PoolBudget
		s := poolSample{VG: g, Unit: unit}
		s.account(&b, &b.Promised, math.MaxInt64/unit*unit-unit, unit)
		s.account(&b, &b.Demand, unit+delta, unit)
		if b.Overflow != (delta > 0) || b.fits() {
			t.Fatal("rounded sum overflow", delta, b)
		}
	}
}
