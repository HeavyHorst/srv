package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"srv/internal/model"
	"srv/internal/provision"
	"srv/internal/vmrunner"
)

func TestPoolLevels(t *testing.T) {
	for _, tc := range []struct{ used, left, reserve, level int64 }{
		{699, 301, 0, 0}, {700, 300, 0, 1}, {849, 151, 0, 1}, {850, 150, 0, 2},
		{899, 101, 0, 2}, {900, 100, 0, 3}, {400, 101, 0, 0}, {400, 100, 0, 3},
		{400, 200, 200, 0}, {400, 199, 200, 3}, {400, -1, 0, 3},
	} {
		p := poolResource{Used: new(float64(tc.used) / 10), poolBytes: &poolBytes{Size: 1000, Free: 1000 - tc.used, Reserve: tc.reserve}}
		p.assess(poolResource{}, tc.left, 1)
		if p.Level != int(tc.level) || p.Allocatable != max(0, tc.left-tc.reserve) {
			t.Fatalf("%+v: %+v", tc, p)
		}
	}
}

func recoverySamples(t *testing.T, m *poolMonitor, g *vmrunner.VGCapacity, reserve int64) func(int64, int) poolResource {
	now := time.Unix(1000, 0)
	return func(free int64, level int) poolResource {
		t.Helper()
		now = now.Add(poolInterval)
		g.FreeExtents = free
		o := vmrunner.PoolObservation{Unit: 1, MinVG: reserve, Budget: vmrunner.PoolBudget{VGLeft: free}}
		if free < 0 {
			o = vmrunner.PoolObservation{Error: "lvs failed"}
		}
		m.update(vmrunner.PoolReport{Measured: now, Aliases: map[string]string{"fast": "vg"},
			Groups: map[string]vmrunner.VGCapacity{"vg": *g}, Pools: map[string]vmrunner.PoolObservation{"vg": o}}, nil, now)
		p := m.status(now).Resources[0]
		if p.Level != level {
			t.Fatalf("free %d: want %d, got %+v", free, level, p)
		}
		return p
	}
}

func TestPoolReviewReason(t *testing.T) {
	var m poolMonitor
	now := time.Now()
	m.update(vmrunner.PoolReport{Measured: now, Aliases: map[string]string{"fast": "vg"},
		Pools: map[string]vmrunner.PoolObservation{"vg": {Error: vmrunner.PoolReviewRequired + ": private resource ID"}}}, nil, now)
	p := m.status(now).Resources[0]
	if p.Level != 4 || p.Reason != vmrunner.PoolReviewRequired || p.poolBytes != nil {
		t.Fatal(p)
	}
}

func TestPoolRecovery(t *testing.T) {
	var m poolMonitor
	g := vmrunner.VGCapacity{UUID: "one", Extent: 1, TotalExtents: 100}
	sample := recoverySamples(t, &m, &g, 20)
	start := sample(19, 3)
	for range 12 {
		sample(22, 3)
	}
	for range 10 {
		sample(23, 3)
	}
	if sample(23, 1).epoch != start.last {
		t.Fatal("lost contiguous measurements")
	}
	for range 10 {
		sample(33, 1)
	}
	m.update(vmrunner.PoolReport{}, errors.New("runner down"), m.measured)
	if p := sample(33, 1); p.epoch != p.last {
		t.Fatal("bridged outage")
	}
	for range 9 {
		sample(33, 1)
	}
	sample(33, 0)
	sample(10, 3)
	g.TotalExtents = 200
	if p := sample(110, 3); p.epoch != p.last {
		t.Fatal("bridged resize")
	}
	g.UUID = "two"
	if p := sample(110, 0); p.epoch != p.last {
		t.Fatal("bridged replacement")
	}
}

func TestPoolRecoveryAfterMeasurementFailure(t *testing.T) {
	sample := recoverySamples(t, &poolMonitor{}, &vmrunner.VGCapacity{UUID: "one", Extent: 1, TotalExtents: 100}, 0)
	sample(9, 3)
	sample(-1, 5)
	if p := sample(11, 3); p.epoch != p.last {
		t.Fatal("bridged failed measurement")
	}
	for range 10 {
		sample(16, 3)
	}
	sample(16, 2)
	for range 10 {
		sample(31, 2)
	}
	sample(33, 1)
	for range 9 {
		sample(33, 1)
	}
	sample(33, 0)
}

func TestPoolMonitor(t *testing.T) {
	var m poolMonitor
	now := time.Now()
	thin := vmrunner.ThinCapacity{UUID: "private", MetadataUUID: "secret", Active: true, Writable: true, Healthy: true, Zeroing: true,
		Data: vmrunner.PoolSpace{Bytes: 1000, FreeBytes: 600, UsedPercent: 40}, Metadata: vmrunner.PoolSpace{Bytes: 6400, FreeBytes: 960, UsedPercent: 85}}
	r := vmrunner.PoolReport{Measured: now, Aliases: map[string]string{"fast": "vg/thin", "z": "vg/thin", "slow": "vg"}, Groups: map[string]vmrunner.VGCapacity{"vg": {UUID: "private", Extent: 1, TotalExtents: 100}}, Pools: map[string]vmrunner.PoolObservation{
		"vg/thin": {Thin: &thin, Unit: 10, MinData: 50, Budget: vmrunner.PoolBudget{DataLeft: 257, MetadataLeft: 896}},
		"vg":      {Unit: 1, SnapshotUsedPercent: new(71.0)},
	}}
	m.update(r, nil, now)
	s := m.status(now)
	if !s.Up || len(s.Resources) != 4 || !slices.Equal(s.Resources[0].Aliases, []string{"fast", "z"}) {
		t.Fatal(s)
	}
	for i, want := range []int{0, 2, 1, 3} {
		if s.Resources[i].Level != want {
			t.Fatal(s.Resources[i])
		}
	}
	out := metricFamilies{}
	m.collect(out, now)
	if !slices.Contains(out["pool_allocatable_bytes"], `{pool="fast",resource="data"} 200`) || len(out["pool_reserve_bytes"]) != 1 || strings.Contains(fmt.Sprint(out), "private") || strings.Contains(fmt.Sprint(out), "secret") {
		t.Fatal(out)
	}
	if !m.status(now.Add(59*time.Second)).Up || m.status(now.Add(time.Minute)).Up {
		t.Fatal("incorrect freshness")
	}
	r.Measured = now.Add(poolInterval)
	thin.Writable = false
	r.Pools["vg/thin"] = vmrunner.PoolObservation{Thin: &thin, Error: "secret"}
	m.update(r, nil, r.Measured)
	s = m.status(r.Measured)
	p := s.Resources[0]
	b, err := json.Marshal(p)
	if err != nil || strings.Contains(string(b), "bytes") || strings.Contains(string(b), "secret") || p.Reason != "read-only" || *p.Age != 30 || s.Resources[2].Level != 1 {
		t.Fatal(string(b), err)
	}
	out = metricFamilies{}
	m.collect(out, now.Add(2*poolInterval))
	if len(out["pool_free_bytes"]) != 1 || len(out["pool_up"]) != 4 {
		t.Fatal(out)
	}
}

func TestPoolAdminStatus(t *testing.T) {
	a := App{cfg: loadServiceTestConfig(t, nil), store: newServiceTestStore(t)}
	a.cfg.AdminUsers = []string{"ops"}
	var err error
	a.provisioner, err = provision.New(a.cfg, slog.Default(), a.store)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	a.poolMonitor.update(vmrunner.PoolReport{Measured: now, Aliases: map[string]string{"local-pool": "vg"}, Pools: map[string]vmrunner.PoolObservation{"vg": {Error: "secret"}}}, nil, now)
	for _, user := range []string{"ops", "guest"} {
		for _, format := range []outputFormat{outputFormatJSON, outputFormatText} {
			res, err := a.cmdStatus(t.Context(), model.Actor{UserLogin: user}, []string{"status"}, format)
			if err != nil || strings.Contains(res.stdout, "local-pool") != (user == "ops") || strings.Contains(res.stdout, "secret") {
				t.Fatal(err, res.stdout)
			}
		}
	}
}
