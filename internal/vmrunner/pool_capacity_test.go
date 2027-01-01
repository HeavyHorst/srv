package vmrunner

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// Model an empty VG or a VG containing only the named thin pool.
func installAdmissionLVM(t *testing.T, dir string, extent, free, total int64, thinReport string) {
	t.Helper()
	t.Setenv("PATH", dir)
	count, inventory := 0, ""
	if thinReport != "" {
		count = 1
		pool := strings.Split(thinReport, ":")[3]
		thinReport = strings.Replace(thinReport, "a:p:m:", captureVG+":"+captureID+":Meta01-0000-1111-2222-3333-4444-555555:", 1)
		inventory = captureVG + ":1:" + pool + ":" + captureID + "::536870912:twi-aotz--:::"
	}
	for name, script := range map[string]string{
		"lvm": fmt.Sprintf(`case "$*" in *vg_uuid,lv_count*) echo %s:%d;; *) echo %d:%d:%d:%s;; esac`, captureVG, count, extent, free, total, captureVG),
		"lvs": fmt.Sprintf(`case "$*" in *lv_descendants,data_percent*) echo '%s';; *lv_descendants*) echo '%s';; *) echo '%s';; esac`, inventory+strings.Repeat(":0", count), inventory, thinReport),
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPoolMinima(t *testing.T) {
	for _, field := range []string{"min_vg_bytes", "min_data_bytes", "min_metadata_bytes"} {
		for _, raw := range []string{"null", "0", "-1", "1.1", `"1"`, "9223372036854775808"} {
			var opt poolOptions
			if json.Unmarshal([]byte(fmt.Sprintf(`{%q:%s}`, field, raw)), &opt) == nil {
				t.Errorf("accepted %s=%s", field, raw)
			}
		}
	}
	for _, options := range []string{
		`{"vg":{"min_data_bytes":1}}`, `{"vg":{"min_metadata_bytes":1}}`, `{"a":{"min_vg_bytes":1}}`,
		`{"a":{"min_data_bytes":1}}`, `{"a":{"min_metadata_bytes":1},"b":{"min_metadata_bytes":2}}`,
	} {
		p := blockPolicy{Pools: map[string]string{"vg": "vg", "a": "vg/pool", "b": "vg/pool"}}
		if err := json.Unmarshal([]byte(options), &p.Options); err != nil || p.validateAliases() == nil {
			t.Fatal(options, err)
		}
	}
	for _, n := range []minimumBytes{0, 63, 64, 65, math.MaxInt64} {
		o := PoolObservation{Thin: &ThinCapacity{Chunk: 65536}}
		err := o.observeLimits(poolOptions{MinMetadata: n}, nil)
		if (err != nil) != (n == math.MaxInt64) || err == nil && o.MinMetadata != int64(n+63)/64*64 {
			t.Fatal(n, o, err)
		}
	}
}

func TestPoolSnapshotUsage(t *testing.T) {
	for _, tc := range []struct {
		attr, percent string
		want          float64
	}{
		{"swi-a-s---", "0", 0}, {"swi-a-s---", "100", 100}, {"swi---s---", "", -1},
		{"swi-I-s---", "10", -2}, {"swi-a-s---", "NaN", -2}, {"swi-a-s---", "100.1", -2},
	} {
		o := PoolObservation{Unit: 4194304}
		err := o.observeLimits(poolOptions{}, map[string]haCaptureLV{"snap": {attr: tc.attr, dataPercent: tc.percent}})
		if (err != nil) != (tc.want == -2) || (o.SnapshotUsedPercent == nil) != (tc.want < 0) || tc.want >= 0 && *o.SnapshotUsedPercent != tc.want {
			t.Fatal(tc, o, err)
		}
	}
}

func TestPoolReport(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("ID", captureID)
	t.Setenv("VG", captureVG)
	const other = "Other1-0000-1111-2222-3333-4444-555555"
	t.Setenv("OTHER", other)
	for tool, script := range map[string]string{
		"lvm": `case "$*" in *vg_uuid,lv_count*spare) echo "$OTHER:0";; *spare) echo "4194304:17:32:$OTHER";; *) echo "4194304:3:256:$VG";; esac`,
		"lvs": `case "$*" in
		*spare) exit 0;;
		*lv_descendants,data_percent*) echo "$VG:5:fast:$ID::536870912:twi-aotz--::::5"
		echo "$VG:5:slow:$OTHER::536870912:twi-aotz--::::80"
		echo "$VG:5:foreign:$VG:fast:4194816:Vwi-aotz--::::99"
		echo "$VG:5:low:Low000-0000-1111-2222-3333-4444-555555::4194304:sri-a-s---:$VG:::3.11"
		echo "$VG:5:high:High00-0000-1111-2222-3333-4444-555555::4194304:swi-a-s---:$VG:::${USED-85.12}";;
		*vg_uuid,lv_count*) echo "$VG:3:fast:$ID::536870912:twi-aotz--:::"
		echo "$VG:3:slow:$OTHER::536870912:twi-aotz--:::"
		echo "$VG:3:foreign:$VG:fast:4194816:Vwi-aotz--:::";;
		*vg/fast) echo "$VG:${NEWID:-$ID}:Meta01-0000-1111-2222-3333-4444-555555:fast:twi-aotz--:5:99:65536:536870912:1048576";;
		*vg/slow) echo "$VG:$OTHER:Meta02-0000-1111-2222-3333-4444-555555:slow:twi-aotz--:80:10:65536:536870912:1048576";;
		*) exit 1;; esac`,
	} {
		if err := os.WriteFile(filepath.Join(dir, tool), []byte("#!/bin/sh\n"+script+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	s := &Server{}
	p := blockPolicy{Pools: map[string]string{"a": "vg/fast", "b": "vg/fast", "c": "vg/slow", "thick": "vg", "d": "spare", "bad": "vg/missing"}}
	thin := poolOptions{MinData: 65537, MinMetadata: 65}
	p.Options = map[string]poolOptions{"a": thin, "b": thin, "thick": {MinVG: 4194305}}
	holds := haPoolHolds{receiptKey("a"): {Pool: "vg", Replica: 8 << 20, Sources: map[string]int64{"vg/fast": 12 << 20}}}
	if err := atomicColdJSON(poolHoldsPath(dir), holds, 0600); err != nil {
		t.Fatal(err)
	}
	r, err := s.poolReport(t.Context(), p, dir)
	if err != nil || len(r.Groups) != 2 || len(r.Pools) != 5 || r.Pools["vg/missing"].Error == "" || r.Pools["vg"].Budget.Remaining != 4<<20 || r.Pools["spare"].Budget.Remaining != 68<<20 {
		t.Fatalf("%+v %v", r, err)
	}
	if o := r.Pools["vg"]; o.MinVG != 8<<20 || o.SnapshotUsedPercent == nil || *o.SnapshotUsedPercent != 85.12 || r.Pools["spare"].SnapshotUsedPercent != nil {
		t.Fatalf("thick limits: %+v", o)
	}
	if o := r.Pools["vg/fast"]; o.MinData != 131072 || o.MinMetadata != 128 || o.SnapshotUsedPercent != nil {
		t.Fatalf("thin limits: %+v", o)
	}
	b := r.Pools["vg/fast"].Budget
	if b.Demand != 65*65536 || b.Promised != 12<<20 || b.DataLeft <= 0 || b.MetadataLeft != 162*64-257*64 || b.Limiting != "metadata" || b.fits() {
		t.Fatal(b)
	}
	if slow := r.Pools["vg/slow"].Budget; slow.Demand != 0 || slow.Limiting != "data" || slow.Remaining != 100<<20 {
		t.Fatal(slow)
	}
	ctx := withPoolPolicy(t.Context(), p)
	if err := admitVirtualSpace(ctx, dir, "vg/slow", 120<<20); err != nil {
		t.Fatal("observation changed overcommit policy", err)
	}
	if err := admitPoolSpace(ctx, dir, "vg/slow", 120<<20); err == nil {
		t.Fatal("physical writer used virtual overcommit")
	}
	if err := admitPoolSpace(ctx, dir, "vg/fast", 8<<20); err == nil || !strings.Contains(err.Error(), "metadata") {
		t.Fatal("missing metadata shortfall", err)
	}
	for _, broken := range []bool{false, true} {
		if broken {
			delete(r.Groups, "vg")
		}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			json.NewEncoder(w).Encode(r)
		}))
		client := Client{baseURL: server.URL, httpClient: server.Client()}
		_, err := client.PoolReport(t.Context())
		server.Close()
		if (err != nil) != broken {
			t.Fatal(broken, err)
		}
	}
	t.Setenv("USED", "")
	r, err = s.poolReport(t.Context(), p, dir)
	if o := r.Pools["vg"]; err != nil || o.Error == "" || o.SnapshotUsedPercent != nil || o.Budget != (PoolBudget{}) || r.Pools["vg/fast"].Error != "" {
		t.Fatal("missing snapshot usage", r, err)
	}
	t.Setenv("NEWID", other)
	r, err = s.poolReport(t.Context(), p, dir)
	if err != nil || r.Pools["vg/fast"].Error == "" || r.Pools["vg/fast"].Budget.Remaining != 0 || r.Pools["vg/slow"].Error != "" {
		t.Fatal("changed pool identity", r, err)
	}
	p.Options = map[string]poolOptions{"b": {Group: "other"}}
	if _, err := s.poolReport(t.Context(), p, dir); err == nil {
		t.Fatal("conflicting aliases")
	}
}

func TestPoolReportNoStorage(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	s := &Server{}
	if r, err := s.poolReport(t.Context(), blockPolicy{}, dir); err != nil || len(r.Pools) != 0 {
		t.Fatal(r, err)
	}
	s.config.HA = testDRBD(t, 2).h
	s.config.HA.Witness.Name, s.config.HAHost, s.config.JailerBaseDir = "witness", "witness", dir
	if r, err := s.poolReport(t.Context(), blockPolicy{Pools: map[string]string{"x": "vg"}}, dir); err != nil || len(r.Pools) != 0 {
		t.Fatal(r, err)
	}
	if _, err := NewClient(filepath.Join(dir, "missing")).PoolReport(t.Context()); err == nil {
		t.Fatal("missing runner")
	}
}

func TestPoolReportReplica(t *testing.T) {
	d := testDRBD(t, 0)
	d.h.Data[0].Name, d.h.Data[0].Pool = "alpha", "local"
	s := &Server{config: ServerConfig{HA: d.h, HAHost: "alpha", JailerBaseDir: t.TempDir()}}
	d.set.Topology = d.h.Digest()
	r := haRecord{Request: HARequest{Set: d.set}, Step: "reserved"}
	dir := filepath.Join(s.haRoot(), d.set.ResourceID)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	name := "srv-ha-" + d.set.ResourceID + "-0"
	t.Setenv("PATH", dir)
	t.Setenv("VG", captureVG)
	t.Setenv("LV", name)
	t.Setenv("ID", captureID)
	for tool, script := range map[string]string{
		"lvm": `case "$*" in *vg_uuid,lv_count*) echo "$VG:$COUNT";; *)
		if test -e "$PATH/allocated"; then echo "4194304:79:100:$VG"; else echo "4194304:100:100:$VG"; fi;; esac`,
		"lvs": `echo "$VG:1:$LV:$ID::88080384:-wi-a-----::srv.${LV#srv-},srv.request.` + d.set.RequestID + `::"; : > "$PATH/allocated"`,
	} {
		if err := os.WriteFile(filepath.Join(dir, tool), []byte("#!/bin/sh\n"+script+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	registry := t.TempDir()
	holds := haPoolHolds{haSpaceKey(d.set): {Pool: "vg", Replica: 232 << 20, Sources: map[string]int64{}}}
	if err := atomicColdJSON(poolHoldsPath(registry), holds, 0600); err != nil {
		t.Fatal(err)
	}
	p := blockPolicy{Pools: map[string]string{"local": "vg"}}
	ctx := withPoolPolicy(context.WithValue(t.Context(), poolServerKey{}, s), p)
	for _, tc := range []struct {
		id, count       string
		want, remaining int64
	}{{"", "0", 232, 168}, {captureID, "1", 148, 168}, {"changed", "1", 0, 0}} {
		if tc.id != "" {
			r.Pending = "allocate"
			r.LVs = []haLV{{Path: "/dev/vg/" + name, UUID: tc.id, Size: 84 << 20}}
		}
		if err := r.write(dir); err != nil {
			t.Fatal(err)
		}
		t.Setenv("COUNT", tc.count)
		// A 124 MiB allocation leaves 44 MiB. One more extent would
		// reach the 90% stop. The first lvs makes the allocation visible.
		if err := admitPoolSpace(ctx, registry, "vg", 128<<20); err == nil {
			t.Fatal("admitted at 90%", tc)
		}
		if err := admitPoolSpace(ctx, registry, "vg", 124<<20); (err != nil) != (tc.id == "changed") {
			t.Fatal("wrong outstanding replica demand", tc, err)
		}
		if free, unit, err := poolCapacity(ctx, registry, "vg"); err != nil || unit != 4<<20 || free != tc.remaining<<20 {
			t.Fatal("HA inventory", tc, free, unit, err)
		}
		report, err := s.poolReport(t.Context(), p, registry)
		if tc.id == "changed" {
			if err != nil || !strings.Contains(report.Pools["vg"].Error, "operator review") || report.Pools["vg"].Budget.Remaining != 0 {
				t.Fatal(tc, report, err)
			}
		} else if err != nil || report.Pools["vg"].Error != "" || report.Pools["vg"].Budget.Remaining != tc.remaining<<20 || report.Pools["vg"].Budget.Promised != tc.want<<20 {
			t.Fatal(tc, report, err)
		}
	}
}

func TestPoolRestartConflicts(t *testing.T) {
	d := testDRBD(t, 0)
	d.h.Data[0].Name, d.h.Data[0].Pool = "a", "ha"
	d.set.Topology = d.h.Digest()
	s := &Server{config: ServerConfig{HA: d.h, HAHost: "a", JailerBaseDir: t.TempDir()}}
	dir := t.TempDir()
	installAdmissionLVM(t, dir, 4<<20, 500, 512, "")
	p := blockPolicy{Pools: map[string]string{"ha": "vg", "alias": "vg", "bulk": "bulk"}}
	ctx := withPoolPolicy(context.WithValue(t.Context(), poolServerKey{}, s), p)
	path := filepath.Join(s.haRoot(), d.set.ResourceID)
	if err := os.MkdirAll(path, 0700); err != nil {
		t.Fatal(err)
	}
	r := haRecord{Request: HARequest{Set: d.set}, Step: "reserved"}
	if err := r.write(path); err != nil {
		t.Fatal(err)
	}
	key := haSpaceKey(d.set)
	h := haPoolHold{Pool: "vg", Replica: 232 << 20, Sources: map[string]int64{}}
	check := func(holds haPoolHolds, blocked bool) {
		t.Helper()
		if err := atomicColdJSON(poolHoldsPath(dir), holds, 0600); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			err := admitPoolSpace(ctx, dir, "vg", 4<<20)
			if (err != nil) != blocked || blocked && !strings.Contains(err.Error(), "operator review") {
				t.Fatalf("blocked=%t: %v", blocked, err)
			}
			if err := admitPoolSpace(ctx, dir, "bulk", 4<<20); err != nil {
				t.Fatal(err)
			}
			if got, err := readPoolHolds(dir); err != nil || !reflect.DeepEqual(got, holds) {
				t.Fatal(got, err)
			}
		}
	}
	check(haPoolHolds{}, true)
	check(haPoolHolds{key: h}, false)
	check(haPoolHolds{key: h, receiptKey("lost"): h}, true)
	h.Replica -= 4 << 20
	check(haPoolHolds{key: h}, true)
	h.Replica += 4 << 20
	check(haPoolHolds{key: h}, false)
	r.Step = "purged"
	if err := r.write(path); err != nil {
		t.Fatal(err)
	}
	check(haPoolHolds{key: h}, true)
	check(haPoolHolds{}, false)

	r.Step, r.RoundTarget = "reserved", &haTargetState{Capacity: true}
	r.Request.Disks = []HADisk{{Block: BlockVolume{Token: "source", Storage: "bulk", SizeBytes: 64 << 20}}}
	if err := r.write(path); err != nil {
		t.Fatal(err)
	}
	registry := blockRegistry{dir, func(bool) (blockPolicy, blockClaims, error) { return p, nil, nil }}
	for _, amount := range []int64{0, 80 << 20, 84 << 20} {
		if amount != 0 {
			h.Sources["bulk"] = amount
		}
		if err := atomicColdJSON(poolHoldsPath(dir), haPoolHolds{key: h}, 0600); err != nil {
			t.Fatal(err)
		}
		if err := registry.checkReplicaCapacity(ctx, d, true); (err == nil) != (amount == 84<<20) {
			t.Fatal("separate source pool", amount, err)
		}
	}
}

func TestPoolBudgetBoundaries(t *testing.T) {
	s := poolSample{Target: "vg/pool", Unit: 4 << 20, Thin: &ThinCapacity{Chunk: 65536, Data: PoolSpace{FreeBytes: 100 << 30}, Metadata: PoolSpace{FreeBytes: 40 << 20}}}
	var b PoolBudget
	s.account(&b, &b.Promised, 32<<30, s.Unit)
	s.account(&b, &b.Demand, 48<<30, s.Unit)
	s.account(&b, &b.Reserve, 10<<30, 1)
	if b.fits() || b.DataLeft != 10<<30 || b.MetadataLeft != -50<<20 || b.Remaining != 0 {
		t.Fatal(b)
	}
	s.account(&b, &b.Demand, math.MaxInt64, 1)
	if !b.Overflow || b.fits() || b.Remaining != 0 || b.DataLeft != 0 || b.MetadataLeft != 0 || (PoolBudget{}).fits() {
		t.Fatal(b)
	}
	for _, delta := range []int64{-1, 0, 1} {
		b = PoolBudget{}
		s.account(&b, &b.Demand, (40<<30)+delta, s.Unit)
		if b.fits() != (delta <= 0) || delta == 1 && b.MetadataLeft != -4096 {
			t.Fatal(delta, b)
		}
	}
}

func TestPoolAdmission(t *testing.T) {
	const unit = 1 << 20
	g := VGCapacity{UUID: captureVG, Extent: unit, TotalExtents: 100, FreeExtents: 100}
	thin := &ThinCapacity{VGUUID: g.UUID, UUID: captureID, MetadataUUID: "Meta01-0000-1111-2222-3333-4444-555555",
		Active: true, Writable: true, Healthy: true, Zeroing: true, Chunk: unit,
		Data: PoolSpace{Bytes: 100 * unit, FreeBytes: 100 * unit}, Metadata: PoolSpace{Bytes: 100 * 64, FreeBytes: 100 * 64}}
	for _, p := range []*ThinCapacity{nil, thin} {
		s := poolSample{VG: g, Unit: unit, Thin: p}
		for _, tc := range []struct {
			demand, reserve, minimum int64
			pass                     bool
		}{
			{89, 0, 0, true}, {90, 0, 0, false}, {91, 0, 0, false},
			{84, 16, 16, true}, {84, 16, 17, false}, {85, 16, 0, false},
		} {
			o := PoolObservation{Unit: unit, Thin: p}
			if p == nil {
				o.MinVG = tc.minimum * unit
			} else {
				o.MinMetadata = tc.minimum * 64
			}
			s.account(&o.Budget, &o.Budget.Demand, tc.demand*unit, unit)
			s.account(&o.Budget, &o.Budget.Reserve, tc.reserve*unit, unit)
			if err := o.Admit(g); (err == nil) != tc.pass {
				t.Errorf("thin=%t %+v: %v", p != nil, tc, err)
			}
			o.Budget.Remaining++
			if o.Admit(g) == nil {
				t.Fatal("accepted inconsistent budget")
			}
		}
	}
}

// Opt-in, read-only on an isolated QEMU pool. Count actual commands,
// including accidental repeats for aliases, and check the kernel independently.
func countLabCommands(t *testing.T, dir string) string {
	log := filepath.Join(dir, "commands")
	for _, name := range []string{"lvm", "lvs", "lvcreate"} {
		path, err := exec.LookPath(name)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\necho "+name+" >> "+log+"\nexec "+path+" \"$@\"\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	return log
}

func TestPoolCapacityLab(t *testing.T) {
	target := os.Getenv("SRV_CAPACITY_LAB")
	if target == "" {
		t.Skip("run test/qemu/run.py capacity")
	}
	vg, _, _ := strings.Cut(target, "/")
	if target == vg {
		r, err := (&Server{}).poolReport(t.Context(), blockPolicy{Pools: map[string]string{"thick": vg}}, t.TempDir())
		u := r.Pools[vg].SnapshotUsedPercent
		if err != nil || u == nil || *u < 50 || *u > 55 {
			t.Fatalf("expected half-full classic snapshot: %+v %v", r, err)
		}
		t.Logf("classic snapshot maximum: %.2f%%", *u)
		return
	}
	p := blockPolicy{Pools: map[string]string{"first": target, "second": target, "thick": vg}}
	dir := t.TempDir()
	log := countLabCommands(t, dir)
	reports, count := 1, 1
	var demand int64
	wantFit := true
	switch target {
	case "vg/large":
		demand = 512 << 30
	case "vg/pressure":
		demand, wantFit = 16<<30, false
	default:
		n, err := strconv.Atoi(os.Getenv("SRV_CAPACITY_COUNT"))
		if err != nil || n <= 0 {
			t.Fatal("missing LV count")
		}
		reports, count = 30, n
		demand, wantFit = int64(count)*16<<20, count < 100
	}
	// Hold a competing exclusive lock throughout: observation must never
	// wait for the registry or prevent writers from acquiring it.
	lock, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	srv := &Server{}
	var times []time.Duration
	var o PoolObservation
	for range reports {
		start := time.Now()
		r, err := srv.poolReport(t.Context(), p, dir)
		times = append(times, time.Since(start))
		o = r.Pools[target]
		if thick := r.Pools[vg]; thick.Error != "" || thick.SnapshotUsedPercent != nil || !thick.Budget.fits() {
			t.Fatalf("thick observation: %+v", thick)
		}
		if err != nil || o.Error != "" || o.Thin == nil || len(r.Groups) != 1 || len(r.Pools) != 2 || o.Budget.Demand != demand || o.Budget.fits() != wantFit {
			t.Fatalf("report: %+v %v", r, err)
		}
	}
	b, err := os.ReadFile(log)
	if err != nil || strings.Count(string(b), "lvs\n") != 2*len(times) || strings.Count(string(b), "lvm\n") != len(times) {
		t.Fatalf("commands: %s %v", b, err)
	}
	ctx := withPoolPolicy(t.Context(), p)
	if err := admitVirtualSpace(ctx, dir, target, 2<<40); (err == nil) != (target != "vg/pressure") {
		t.Fatalf("virtual admission on %s: %v", target, err)
	}
	if err := admitPoolSpace(ctx, dir, target, 2<<40); err == nil {
		t.Fatal("admitted a physical write larger than the pool")
	}
	if err := admitPoolSpace(ctx, dir, target, 4<<20); (err == nil) != (target != "vg/pressure") {
		t.Fatalf("physical admission on %s: %v", target, err)
	}
	pool, err := o.Thin.backup(target)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.reservation(t.Context()); err != nil {
		t.Fatal(err)
	}
	status, err := blockCommand(t.Context(), "dmsetup", "status", "--noflush", pool.mapper+"-tpool")
	f := strings.Fields(status)
	if err != nil || len(f) < 8 || f[2] != "thin-pool" {
		t.Fatal(status, err)
	}
	t.Logf("pool=%s dmsetup=%s", target, status)
	if target == "vg/large" && (o.Thin.Data.Bytes != 1<<40 || o.Thin.Data.UsedPercent >= 1) {
		t.Fatalf("expected sparse 1 TiB pool: %+v", o.Thin)
	}
	if target == "vg/pressure" && (o.Thin.Metadata.UsedPercent < 90 || !pool.pressure || o.Budget.Limiting != "metadata" || o.Budget.DataLeft <= 0 || o.Budget.MetadataLeft >= 0) {
		t.Fatalf("expected metadata pressure: %+v %s", o.Thin, o.Budget)
	}
	for i, s := range []PoolSpace{o.Thin.Metadata, o.Thin.Data} {
		var used, total int64
		if _, err := fmt.Sscanf(f[4+i], "%d/%d", &used, &total); err != nil || used <= 0 || total <= used {
			t.Fatal(status, err)
		}
		unit := []int64{4096, pool.chunk}[i]
		free := (total - used) * unit
		t.Logf("resource=%s used=%.2f%% physical_free=%d guarded_free=%d diff=%d", []string{"metadata", "data"}[i], s.UsedPercent, free, s.FreeBytes, free-s.FreeBytes)
		if s.Bytes != total*unit || s.FreeBytes > free || free-s.FreeBytes > unit+s.Bytes/5000 {
			t.Fatalf("%s: %+v", status, s)
		}
	}
	if reports == 1 {
		t.Logf("pool=%s reports=1 commands/report=3 %s", target, o.Budget)
		return
	}
	slices.Sort(times)
	t.Logf("LVs=%d reports=%d commands/report=3 p50=%v p95=%v %s", count, len(times), times[14], times[28], o.Budget)
}

func capacityGuest(t *testing.T, key string) string {
	v := os.Getenv(key)
	if v == "" {
		t.Skip("run test/qemu/run.py capacity")
	}
	cmd, err := os.ReadFile("/proc/cmdline")
	if err != nil || !slices.Contains(strings.Fields(string(cmd)), "srv.mode=capacity") {
		t.Fatal("requires disposable capacity guest")
	}
	return v
}

func TestPoolPressureLab(t *testing.T) {
	stage := capacityGuest(t, "SRV_CAPACITY_PRESSURE")
	p := blockPolicy{Pools: map[string]string{"test": "vg/tight", "control": "vg/bench", "thick": "vg"}}
	ctx, dir := withPoolPolicy(t.Context(), p), t.TempDir()
	r, err := (&Server{}).poolReport(ctx, p, dir)
	thin := r.Pools["vg/tight"].Thin
	if err != nil || thin == nil || thin.Data.Bytes != map[string]int64{"disabled": 128, "exhausted": 128, "extended": 192}[stage]<<20 || (thin.Data.UsedPercent >= 90) != (stage != "extended") {
		t.Fatalf("%s: %+v %v", stage, thin, err)
	}
	for target, allow := range map[string]bool{"vg/tight": stage == "extended", "vg/bench": true, "vg": stage != "exhausted"} {
		err := admitPoolSpace(ctx, dir, target, 4<<20)
		if (err == nil) != allow {
			t.Fatalf("%s: %s want allow=%t: %v", stage, target, allow, err)
		}
		t.Logf("%s %s: %v", stage, target, err)
	}
}

func TestPoolLoadLab(t *testing.T) {
	mode := capacityGuest(t, "SRV_CAPACITY_LOAD")
	dir := t.TempDir()
	lock, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	f, err := os.Create("/work/load")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	p := blockPolicy{Pools: map[string]string{"bench": "vg/bench"}}
	srv := &Server{}
	usage := func() (int64, int64) {
		out, err := blockCommand(t.Context(), "dmsetup", "status", "vg-bench-tpool")
		var tx, meta, mt, data, dt int64
		if n, _ := fmt.Sscanf(out, "0 1048576 thin-pool %d %d/%d %d/%d", &tx, &meta, &mt, &data, &dt); n != 5 || err != nil || dt != 8192 || mt <= meta {
			t.Fatal(out, err)
		}
		return data << 16, meta << 12
	}
	log := countLabCommands(t, dir)
	var times []time.Duration
	var freeze, wait time.Duration
	var reports, commands int
	buf := make([]byte, 64<<10)
	for round := range 2 {
		// Forecast each topology out of band, even with monitoring off.
		r, err := srv.poolReport(t.Context(), p, dir)
		o := r.Pools["vg/bench"]
		if err != nil || o.Error != "" || o.Thin == nil || !o.Budget.fits() || o.Budget.Demand != int64(round+1)*128<<20 {
			t.Fatalf("forecast: %+v %v", o, err)
		}
		predD := o.Thin.Data.FreeBytes - o.Budget.DataLeft
		predM := o.Thin.Metadata.FreeBytes - o.Budget.MetadataLeft
		if err := os.Truncate(log, 0); err != nil {
			t.Fatal(err)
		}
		data, meta := usage()
		var peakD, peakM int64
		sample := func() {
			d, m := usage()
			peakD = max(peakD, d-data)
			peakM = max(peakM, m-meta)
		}

		type interval struct{ start, end time.Time }
		var calls, writes []interval
		stop, done := make(chan struct{}), make(chan struct{})
		if mode == "on" {
			go func() {
				defer close(done)
				for {
					start := time.Now()
					r, err := srv.poolReport(t.Context(), p, dir)
					calls = append(calls, interval{start, time.Now()})
					obs := r.Pools["vg/bench"]
					// Inventory can land on either side of lvcreate.
					postCut := round == 0 && obs.Budget.Demand == 2*o.Budget.Demand
					if err != nil || obs.Error != "" || obs.Budget.Demand != o.Budget.Demand && !postCut {
						t.Errorf("invalid report %+v %v", obs, err)
						return
					}
					select {
					case <-stop:
						return
					case <-t.Context().Done():
						return
					default:
					}
				}
			}()
			t.Cleanup(func() { <-done })
			// Wait for an actual LVM invocation, not just goroutine startup.
			for {
				info, err := os.Stat(log)
				if err != nil {
					t.Fatal(err)
				}
				if info.Size() > 0 {
					break
				}
				select {
				case <-done:
					t.Fatal("monitor stopped before invoking LVM")
				case <-time.After(time.Millisecond):
				}
			}
		}
		lockStart := time.Now()
		if err := flockContext(t.Context(), lock, unix.LOCK_EX); err != nil {
			t.Fatal(err)
		}
		lockEnd := time.Now()
		wait = max(wait, lockEnd.Sub(lockStart))
		if err := unix.Flock(int(lock.Fd()), unix.LOCK_UN); err != nil {
			t.Fatal(err)
		}
		for i := range 128 {
			buf[0] = byte(i + 1 + round)
			writeStart := time.Now()
			if _, err := f.WriteAt(buf, int64(i*len(buf))); err != nil {
				t.Fatal(err)
			}
			start := time.Now()
			if err := f.Sync(); err != nil {
				t.Fatal(err)
			}
			end := time.Now()
			times = append(times, end.Sub(start))
			writes = append(writes, interval{writeStart, end})
			sample()
		}
		var cut, thaw interval
		if round == 0 {
			start := time.Now()
			if out, err := blockCommand(t.Context(), "fsfreeze", "-f", "/work"); err != nil {
				t.Fatal(out, err)
			}
			cut.start = time.Now()
			out, cutErr := blockCommand(t.Context(), "lvcreate", "-s", "-n", "cut", "vg/writer")
			cut.end = time.Now()
			thaw.start = cut.end
			if msg, err := blockCommand(context.Background(), "fsfreeze", "-u", "/work"); err != nil {
				t.Fatal(msg, err)
			}
			thaw.end = time.Now()
			freeze = thaw.end.Sub(start)
			if cutErr != nil {
				t.Fatal(out, cutErr)
			}
			sample()
		}
		if mode == "on" {
			close(stop)
			<-done
			overlaps := func(work interval) bool {
				return slices.ContainsFunc(calls, func(c interval) bool {
					return c.start.Before(work.end) && c.end.After(work.start)
				})
			}
			if !overlaps(interval{lockStart, lockEnd}) || !slices.ContainsFunc(writes, overlaps) || round == 0 && (!overlaps(cut) || !overlaps(thaw)) {
				t.Fatalf("phase %d: missing concurrent registry, write, snapshot or thaw report", round)
			}
		}
		b, err := os.ReadFile(log)
		n := len(strings.Fields(string(b)))
		if err != nil || n != 3*len(calls)+1-round || strings.Count(string(b), "lvcreate\n") != 1-round {
			t.Fatalf("phase %d: reports=%d commands=%s %v", round, len(calls), b, err)
		}
		reports += len(calls)
		commands += n
		t.Logf("observe=%s phase=%d reports=%d predicted_data=%d peak_data=%d margin_data=%d predicted_meta=%d peak_meta=%d margin_meta=%d", mode, round, len(calls), predD, peakD, predD-peakD, predM, peakM, predM-peakM)
		if peakD < 8<<20 || peakD > predD || peakM > predM {
			t.Fatalf("phase %d: unexpected allocation for 8 MiB write: %s", round, o.Budget)
		}
	}
	slices.Sort(times)
	t.Logf("observe=%s reports=%d monitor_commands=%d lvm_commands=%d max_lock=%v fsync95=%v fsync99=%v freeze=%v", mode, reports, 3*reports, commands, wait, times[243], times[253], freeze)
}
