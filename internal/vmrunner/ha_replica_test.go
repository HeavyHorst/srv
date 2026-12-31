package vmrunner

import (
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
	"srv/internal/config"
)

func TestHAReplicaPlacement(t *testing.T) {
	h := &config.HA{PortMin: 7789, PortMax: 7792, MinorMin: 0, MinorMax: 5}
	inv := HAInventory{UsedPorts: []int{7789}, UsedMinors: []int{1}, AllocationUnit: 4 << 20, FreeBytes: 3 * (1044 << 20)}
	const dump = `# resource srv-foreign on host: ignored, not stacked
resource srv-foreign {
    on a {
        device /dev/drbd0 minor 0;
        address ipv4 192.0.2.1:7790;
    }
    on b {
        device minor 3;
        address ipv6 [2001:db8::2]:7790;
    }
}`
	if err := haConfiguredIDs(&inv, dump); err != nil {
		t.Fatal(err)
	}
	set := HASet{RequestID: "new", ResourceID: "new", Sizes: []int64{1 << 30, 1 << 30}}
	other := HASet{RequestID: "old", ResourceID: "old", Sizes: []int64{1 << 30}}
	other.Nodes[1] = HAPlacement{Port: 7791, Minors: []int{4}}
	reserve := func(node int) (HAPlacement, error) { return haPlacementFor(h, node, set, []HASet{other}, inv) }
	if p, err := reserve(1); err != nil || p.Port != 7792 || !slices.Equal(p.Minors, []int{2, 5}) {
		t.Fatal(p, err)
	}
	inv.FreeBytes--
	if _, err := reserve(1); err == nil {
		t.Fatal("ignored capacity promised to earlier reservation")
	}
	inv.FreeBytes, inv.AllocationUnit = 0, 0
	if p, err := reserve(2); err != nil || p.Port != 7791 || !slices.Equal(p.Minors, []int{2, 4}) {
		t.Fatal(p, err)
	}
	h.MinorMax = 3
	if _, err := reserve(2); err == nil {
		t.Fatal("reserved partial disk set")
	}
	h.MinorMax, h.PortMax = 5, 7790
	if _, err := reserve(2); err == nil {
		t.Fatal("reused occupied port")
	}
	h.PortMax, set.ResourceID = 7792, "foreign"
	if _, err := reserve(2); err == nil {
		t.Fatal("reused inactive resource")
	}
}

func TestHAReplicaDump(t *testing.T) {
	var inv HAInventory
	if err := haConfiguredIDs(&inv, "device /dev/drbd9;\nhost a address ipv4 192.0.2.2:7800;\nhost b port 7801;\nhost c;\n"); err != nil ||
		!slices.Equal(inv.UsedPorts, []int{7800, 7801}) || !slices.Equal(inv.UsedMinors, []int{9}) {
		t.Fatal(inv, err)
	}
	for _, line := range []string{"device minor -1;", "device /dev/drbdX;", "device minor 1048576;", "address ipv4 192.0.2.1:0;", "host x port 65536;"} {
		if haConfiguredIDs(&inv, line) == nil {
			t.Errorf("accepted %q", line)
		}
	}
}

func TestHAReplicaSize(t *testing.T) {
	if size, err := haReplicaSize(1<<30, 64<<20); err != nil || size != 1088<<20 {
		t.Fatal(size, err)
	}
	for _, pair := range [][2]int64{{0, 1}, {513, 512}, {512, 0}, {math.MaxInt64 - 511, 512}, {1 << 62, 1 << 62}} {
		if _, err := haReplicaSize(pair[0], pair[1]); err == nil {
			t.Fatal("accepted invalid allocation", pair)
		}
	}
}

func TestHAReplicaCreateFailureNeverAdoptsOrRemoves(t *testing.T) {
	set := HASet{RequestID: "00000000-0000-4000-8000-000000000001", ResourceID: "00000000-0000-4000-8000-000000000002", Sizes: []int64{1 << 30}}
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("LOG", filepath.Join(dir, "calls"))
	for tool, script := range map[string]string{
		"lvm":      "echo 4194304:1024:4096:a",
		"lvs":      "echo a:p:m:thin:twi-aotz--:0:0:65536:4294967296:67108864",
		"lvcreate": `echo "$*" >> "$LOG"; echo 'already exists' >&2; exit 5`,
		"lvremove": `echo remove >> "$LOG"; exit 5`,
	} {
		if err := os.WriteFile(filepath.Join(dir, tool), []byte("#!/bin/sh\n"+script+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	r := blockRegistry{dir, func(bool) (blockPolicy, blockClaims, error) {
		return blockPolicy{Pools: map[string]string{"fast": "vg/thin", "bulk": "vg"}}, nil, nil
	}}
	for _, pool := range []string{"fast", "bulk"} {
		p, _, _ := r.load(true)
		holds := haPoolHolds{haSpaceKey(set): {Pool: p.Pools[pool], Replica: 1044 << 20, Sources: map[string]int64{}}}
		if err := atomicColdJSON(poolHoldsPath(dir), holds, 0600); err != nil {
			t.Fatal(err)
		}
		lv, err := r.allocateReplica(t.Context(), pool, set, 0)
		if err == nil || !strings.Contains(err.Error(), "already exists") || lv != (haLV{}) {
			t.Fatal(lv, err)
		}
	}
	prefix := "-y -n srv-ha-" + set.ResourceID + "-0 --addtag srv.ha-" + set.ResourceID + "-0 --addtag srv.request." + set.RequestID
	log, err := os.ReadFile(os.Getenv("LOG"))
	if err != nil || string(log) != prefix+" -V 1094713344B -T vg/thin\n"+prefix+" -L 1094713344B vg\n" {
		t.Fatal(string(log), err)
	}
}

func TestHAReplicaOwnership(t *testing.T) {
	const vg = "GrOuP1-0000-1111-2222-3333-4444-555555"
	const lv = "VoLuMe-0000-1111-2222-3333-4444-555555"
	set := HASet{RequestID: "00000000-0000-4000-8000-000000000001", ResourceID: "00000000-0000-4000-8000-000000000002", Sizes: []int64{1 << 30}}
	p := blockPolicy{Pools: map[string]string{"fast": "vg/thin"}}
	c, err := haReplicaClaim(p, "fast", set, 0)
	if err != nil || c.lv() != "vg/srv-ha-"+set.ResourceID+"-0" {
		t.Fatal(c, err)
	}
	c.Identity = "dm/uuid:LVM-" + strings.ReplaceAll(vg+lv, "-", "")
	base := vg + ":" + lv + ":srv.request." + set.RequestID + ",srv." + c.Block.Token + ":"
	report := base + "Vwi-aotz--:thin::"
	if got, err := haMatchReplica(c, set.RequestID, report); err != nil || got != lv {
		t.Fatal(got, err)
	}
	c.Rdev = unix.Mkdev(253, 12)
	other := c
	other.Rdev = unix.Mkdev(253, 8)
	other.Block.Token += "1"
	otherID := strings.Replace(lv, "1111", "1234", 1)
	other.Identity = "dm/uuid:LVM-" + strings.ReplaceAll(vg+otherID, "-", "")
	first := "vg:" + filepath.Base(c.lv()) + ":253:12:" + report
	second := "vg:" + filepath.Base(other.lv()) + ":253:8:" + strings.NewReplacer(lv, otherID, c.Block.Token, other.Block.Token).Replace(report)
	check := func(rows string) error {
		return matchHAReplicas([]blockClaim{c, other}, []haLV{{UUID: lv}, {UUID: otherID}}, set.RequestID, rows)
	}
	if err := check(second + "\n  " + first); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{first, first + "\n" + first, first + "\n" + strings.Replace(second, ":253:8:", ":253:12:", 1), first + "\n" + strings.Replace(second, otherID, lv, 1)} {
		if check(bad) == nil {
			t.Fatalf("accepted mismatched HA replica set: %s", bad)
		}
	}
	for _, bad := range []string{
		strings.Replace(report, lv, vg, 1), strings.Replace(report, set.RequestID, set.ResourceID, 1),
		strings.Replace(report, c.Block.Token, c.Block.Token+"0", 1), strings.Replace(report, "thin", "other", 1),
		strings.Replace(report, "tz", "t-", 1), report + "snapshot", report + "\n" + report,
	} {
		if _, err := haMatchReplica(c, set.RequestID, bad); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
	c.Target = "vg"
	if got, err := haMatchReplica(c, set.RequestID, base+"-wi-a-----:::"); err != nil || got != lv {
		t.Fatal(got, err)
	}
	set.ResourceID = "../foreign"
	if _, err := haReplicaClaim(p, "fast", set, 0); err == nil {
		t.Fatal("accepted non-canonical resource ID")
	}
}
