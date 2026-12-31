package vmrunner

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestPoolReport(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("ID", captureID)
	t.Setenv("VG", captureVG)
	const other = "Other1-0000-1111-2222-3333-4444-555555"
	t.Setenv("OTHER", other)
	for tool, script := range map[string]string{
		"lvm": `case "$*" in *spare) echo "4194304:17:32:$OTHER";; *) echo "4194304:3:256:$VG";; esac`,
		"lvs": `case "$*" in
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
	holds := haPoolHolds{receiptKey("a"): {Pool: "vg", Replica: 8 << 20, Sources: map[string]int64{"vg/fast": 12 << 20}}}
	if err := atomicColdJSON(poolHoldsPath(dir), holds, 0600); err != nil {
		t.Fatal(err)
	}
	r, err := s.poolReport(t.Context(), p, dir)
	if err != nil || len(r.Groups) != 2 || len(r.Pools) != 5 || r.Pools["vg/missing"].Error == "" || r.Pools["vg"].Budget.Remaining != 4<<20 || r.Pools["spare"].Budget.Remaining != 68<<20 {
		t.Fatalf("%+v %v", r, err)
	}
	b := r.Pools["vg/fast"].Budget
	if b.Demand != 65*65536 || b.Promised != 12<<20 || b.DataLeft <= 0 || b.MetadataLeft != 162*64-257*64 || b.Limiting != "metadata" || b.fits() {
		t.Fatal(b)
	}
	if slow := r.Pools["vg/slow"].Budget; slow.Demand != 0 || slow.Limiting != "data" || slow.Remaining != 100<<20 {
		t.Fatal(slow)
	}
	if err := admitPoolSpace(t.Context(), dir, "vg/slow", 120<<20); err != nil {
		t.Fatal("observation changed overcommit policy", err)
	}
	if b := observeAllocation(t.Context(), t.TempDir(), "vg/fast", 8<<20, 0); b.fits() || b.Demand != 65*65536+8<<20 || b.MetadataLeft >= 0 {
		t.Fatal(b)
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
		"lvs": `echo "$VG:1:$LV:$ID::88080384:-wi-a-----:::"; : > "$PATH/allocated"`,
	} {
		if err := os.WriteFile(filepath.Join(dir, tool), []byte("#!/bin/sh\n"+script+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	volumes := map[string]haCaptureLV{name: {id: captureID, size: 84 << 20}}
	holds := haPoolHolds{haSpaceKey(d.set): {Pool: "vg", Replica: 232 << 20, Sources: map[string]int64{"vg": 4 << 20}}}
	for _, tc := range []struct {
		id, count       string
		want, remaining int64
	}{{"", "0", 236, 168}, {captureID, "1", 152, 168}, {"changed", "1", 236, 84}} {
		if tc.id != "" {
			r.LVs = []haLV{{Path: "/dev/vg/" + name, UUID: tc.id, Size: 84 << 20}}
		}
		if err := r.write(dir); err != nil {
			t.Fatal(err)
		}
		t.Setenv("COUNT", tc.count)
		report, err := s.poolReport(t.Context(), blockPolicy{Pools: map[string]string{"local": "vg"}}, t.TempDir())
		if err != nil || report.Pools["vg"].Error != "" || report.Pools["vg"].Budget.Remaining != tc.remaining<<20 {
			t.Fatal(tc, report, err)
		}
		c := poolCheck{poolSample: poolSample{Target: "vg", Unit: 4 << 20, VG: VGCapacity{Extent: 4 << 20, FreeExtents: 50}}}
		if err := s.projectWrites(&c, holds, volumes, true); err != nil || c.Budget.Promised != tc.want<<20 || c.Budget.VGLeft != (200-tc.want)<<20 {
			t.Fatal(tc, c.Budget, err)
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

// Opt-in, read-only on an isolated QEMU pool. Count actual commands,
// including accidental repeats for aliases, and check the kernel independently.
func TestPoolCapacityLab(t *testing.T) {
	target := os.Getenv("SRV_CAPACITY_LAB")
	if target == "" {
		t.Skip("run test/qemu/run.py capacity")
	}
	vg, _, _ := strings.Cut(target, "/")
	p := blockPolicy{Pools: map[string]string{"first": target, "second": target, "thick": vg}}
	dir := t.TempDir()
	log := filepath.Join(dir, "commands")
	for _, name := range []string{"lvm", "lvs"} {
		path, err := exec.LookPath(name)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\necho "+name+" >> "+log+"\nexec "+path+" \"$@\"\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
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
		if err != nil || o.Error != "" || o.Thin == nil || len(r.Groups) != 1 || len(r.Pools) != 2 || o.Budget.Demand != demand || o.Budget.fits() != wantFit {
			t.Fatalf("report: %+v %v", r, err)
		}
	}
	b, err := os.ReadFile(log)
	if err != nil || strings.Count(string(b), "lvs\n") != 2*len(times) || strings.Count(string(b), "lvm\n") != len(times) {
		t.Fatalf("commands: %s %v", b, err)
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
