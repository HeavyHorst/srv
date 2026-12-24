package vmrunner

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
)

func TestHALineage(t *testing.T) {
	d := testDRBD(t, 1)
	gi := func(current, bitmap uint64) string {
		return fmt.Sprintf("%016X:%016X:8000000000000010:0000000000000000:1:1:1:1:0:0:0:0:0:0:0:1", current, bitmap)
	}
	const old = 0x8000000000000010
	const next = 0xFFFFFFFFFFFFFFFE
	a, b := make([]HAGeneration, 2), make([]HAGeneration, 2)
	for i, size := range d.set.Sizes {
		a[i] = HAGeneration{ResourceID: d.set.ResourceID, RequestID: d.set.RequestID, Role: "Secondary", Volume: i, Count: 2,
			Size: size, GI: gi(old, 0), Digest: strings.Repeat("a", 64)}
		b[i] = a[i]
		b[i].Node, b[i].Role = 1, "Primary"
	}
	b[0].GI, b[0].OutOfSync, b[0].Digest = gi(next|1, old|1), 4, ""
	b[1].GI = gi(old|1, 0)
	a[1].OutOfSync = 4096 // AL replay does not prove different content.
	encoded, err := json.Marshal(b)
	var owner []HAGeneration
	if err != nil || json.Unmarshal(encoded, &owner) != nil || !slices.Equal(owner, b) {
		t.Fatal("lost generation information over JSON")
	}
	if err := CheckHALineage(owner, a); err != nil {
		t.Fatal(err)
	}
	live := HALiveOwner{RequestID: "start", BootID: "boot", PID: 101, Ticks: 99}
	r := haRecord{Request: HARequest{OperationID: "op", Generation: 8}, LiveOwner: &live, LiveStopped: true}
	g := HALiveGrant{OperationID: "op", Generation: 8, Owner: live, Stopped: true, Lineage: owner}
	p := HARejoin{Stopped: true, Grant: &g}
	if err := r.checkDirection(&p, a); err != nil {
		t.Fatal("stopped grant with mixed digest and direct lineage", err)
	}
	g.Stopped = false
	if r.checkDirection(&p, a) == nil {
		t.Fatal("accepted stale live grant")
	}
	g.Stopped = true
	g.Owner.Ticks++
	if r.checkDirection(&p, a) == nil {
		t.Fatal("lost original start binding")
	}
	g.Owner = live
	owner[0].OutOfSync, owner[0].Digest = 0, a[0].Digest
	if err := CheckHALineage(owner, a); err != nil {
		t.Fatalf("unchanged payload with direct bitmap: %v", err)
	}
	owner[0].Digest = strings.Repeat("b", 64)
	if CheckHALineage(owner, a) == nil || r.checkDirection(&p, a) == nil {
		t.Fatal("accepted different payload without a delta")
	}
	if CheckHALineage(a, b) == nil || CheckHALineage(nil, nil) == nil || CheckHALineage(b[:1], a[:1]) == nil || CheckHALineage(b, a[:1]) == nil {
		t.Fatal("accepted reversed or incomplete lineage")
	}
	for name, change := range map[string]func(a, b []HAGeneration){
		"foreign":                      func(a, b []HAGeneration) { a[0].ResourceID = d.set.RequestID },
		"other allocation":             func(a, b []HAGeneration) { b[1].RequestID = d.set.ResourceID },
		"duplicate":                    func(a, b []HAGeneration) { a[1].Volume = 0 },
		"wrong peer":                   func(a, b []HAGeneration) { b[1].Node = 0 },
		"resized":                      func(a, b []HAGeneration) { a[1].Size += 512 },
		"history only":                 func(a, b []HAGeneration) { b[0].GI = gi(next, 0) },
		"wrong bitmap":                 func(a, b []HAGeneration) { b[0].GI = gi(next, old+2) },
		"reverse":                      func(a, b []HAGeneration) { a[0].GI = gi(old, next) },
		"dirty missing":                func(a, b []HAGeneration) { b[0].OutOfSync = 0 },
		"same UUID but different data": func(a, b []HAGeneration) { a[1].Digest = strings.Repeat("b", 64) },
		"no content proof":             func(a, b []HAGeneration) { a[1].Digest, b[1].Digest = "", "" },
		"same UUID with bitmap":        func(a, b []HAGeneration) { b[1].GI = gi(old, next) },
		"new":                          func(a, b []HAGeneration) { a[1].GI, b[1].GI = gi(4, 0), gi(5, 0) },
		"zero":                         func(a, b []HAGeneration) { b[0].GI = gi(1, old) },
		"malformed":                    func(a, b []HAGeneration) { b[0].GI += ":0" },
		"two lines":                    func(a, b []HAGeneration) { b[0].GI += "\n" + b[0].GI },
		"invalid flags":                func(a, b []HAGeneration) { b[0].GI = strings.TrimSuffix(b[0].GI, "1") + "2" },
	} {
		x, y := slices.Clone(a), slices.Clone(b)
		change(x, y)
		if CheckHALineage(y, x) == nil {
			t.Errorf("accepted %s", name)
		}
	}
	for _, field := range []int{4, 5, 10, 14, 15} {
		bad := slices.Clone(b)
		f := strings.Split(bad[0].GI, ":")
		f[field] = map[string]string{"0": "1", "1": "0"}[f[field]]
		bad[0].GI = strings.Join(f, ":")
		if CheckHALineage(bad, a) == nil {
			t.Errorf("accepted unsafe GI field %d", field)
		}
	}
}

func TestHALiveLineage(t *testing.T) {
	d := testDRBD(t, 0)
	d.live = true
	d.lvs = nil // Neither side may access a backing LV, even for zero delta.
	t.Setenv("PATH", d.dir)
	const setup = `#!/bin/sh
[ "$1" = get-gi ] || exit 1
if [ "$3" = 1 ]; then
    ids=FFFFFFFFFFFFFFFF:8000000000000011
else
    ids=8000000000000010:0000000000000000
fi
if [ -n "$CHANGE" ] && [ "$4" = 1 ]; then
    if [ -f "$CHANGE" ]; then ids=8000000000000012:0000000000000000; fi
    : > "$CHANGE"
fi
echo "$ids:8000000000000010:0000000000000000:1:1:1:1:0:0:0:0:0:0:0:1"
`
	if err := os.WriteFile(d.dir+"/drbdsetup", []byte(setup), 0700); err != nil {
		t.Fatal(err)
	}
	stats := []haLineageStat{{dirty: 4}, {}}
	owner, err := d.readGenerations(t.Context(), stats)
	if err != nil {
		t.Fatal(err)
	}
	d.node = 1
	returning, err := d.readGenerations(t.Context(), stats)
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckHALiveLineage(owner, returning); err == nil || !strings.Contains(err.Error(), "needs_stopped_rejoin") {
		t.Fatalf("zero delta: %v", err)
	}
	owner[1].OutOfSync = 4
	if err := CheckHALiveLineage(owner, returning); err != nil {
		t.Fatal(err)
	}
	live := HALiveOwner{RequestID: "start", BootID: "boot", PID: 12, Ticks: 99}
	r := haRecord{Request: HARequest{OperationID: "op", Generation: 3}, LiveOwner: &live}
	grant := HALiveGrant{OperationID: "op", Generation: 3, Owner: live, Lineage: owner}
	if err := r.checkDirection(&HARejoin{Grant: &grant}, returning); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*HARejoin){
		"preflight":        func(p *HARejoin) { p.Owner, p.Grant = owner, nil },
		"mixed proofs":     func(p *HARejoin) { p.Owner = owner },
		"wrong operation":  func(p *HARejoin) { p.Grant.OperationID = "other" },
		"wrong generation": func(p *HARejoin) { p.Grant.Generation++ },
		"other process":    func(p *HARejoin) { p.Grant.Owner.Ticks++ },
		"missing lineage":  func(p *HARejoin) { p.Grant.Lineage = nil },
	} {
		g := grant
		proof := HARejoin{Grant: &g}
		change(&proof)
		if r.checkDirection(&proof, returning) == nil {
			t.Errorf("accepted %s", name)
		}
	}
	for _, side := range [][]HAGeneration{owner, returning} {
		side[1].Digest = strings.Repeat("a", 64)
		if CheckHALiveLineage(owner, returning) == nil {
			t.Fatal("accepted live digest")
		}
		side[1].Digest = ""
	}
	owner[0].GI = returning[0].GI
	if err := CheckHALiveLineage(owner, returning); err == nil || !strings.Contains(err.Error(), "needs_stopped_rejoin") {
		t.Fatalf("equal generation despite dirty blocks: %v", err)
	}
	returning[1].GI = owner[1].GI
	if err := CheckHALiveLineage(owner, returning); err == nil || strings.Contains(err.Error(), "needs_stopped_rejoin") {
		t.Fatalf("divergent bitmap after equal volume: %v", err)
	}
	for node := range 2 {
		d.node = node
		t.Setenv("CHANGE", fmt.Sprintf("%s/change%d", d.dir, node))
		if _, err := d.readGenerations(t.Context(), stats); err == nil || !strings.Contains(err.Error(), "generation changed") {
			t.Fatalf("node %d UUID change: %v", node, err)
		}
	}
}

func TestHALineageStatus(t *testing.T) {
	d := testDRBD(t, 0)
	d.set.Source = 1
	const volumes = `[{"volume":1,"replication-state":"Off","peer-disk-state":"DUnknown","pending":0,"unacked":0,"out-of-sync":12},
	{"volume":0,"replication-state":"Off","peer-disk-state":"DUnknown","pending":0,"unacked":0,"out-of-sync":4}]`
	isolated := fmt.Sprintf(`[{"name":%q,"node-id":0,"role":"Secondary","devices":[
	{"volume":0,"minor":0,"disk-state":"Consistent","written":0,"upper-pending":0,"lower-pending":0},
	{"volume":1,"minor":1,"disk-state":"UpToDate","written":0,"upper-pending":0,"lower-pending":0}],
	"connections":[{"peer-node-id":1,"connection-state":"StandAlone","peer-role":"Unknown","peer_devices":%s},
	{"peer-node-id":2,"connection-state":"StandAlone","peer-role":"Unknown","peer_devices":%s}]}]`, d.name(), volumes, volumes)
	if _, err := d.parseLineageStatus(isolated); err != nil {
		t.Fatal(err)
	}
	for from, to := range map[string]string{"StandAlone": "Connecting", "Secondary": "Primary", "Consistent": "Inconsistent", `"volume":0,`: "", `"minor":0,`: "", `"pending":0`: `"pending":1`, `"volume":1`: `"volume":0`, `"out-of-sync":12`: `"other":12`, `"peer-node-id":1`: `"peer-node-id":2`} {
		if _, err := d.parseLineageStatus(strings.Replace(isolated, from, to, 1)); err == nil {
			t.Errorf("accepted %s -> %s", from, to)
		}
	}
	d.set.Source = 0
	owner := strings.NewReplacer("Secondary", "Primary", "Consistent", "UpToDate", `1,"connection-state":"StandAlone"`, `1,"connection-state":"Connecting"`,
		`2,"connection-state":"StandAlone","peer-role":"Unknown","peer_devices":`+volumes,
		`2,"connection-state":"Connected","peer-role":"Secondary","peer_devices":`+strings.NewReplacer("Off", "Established", "DUnknown", "Diskless", "12", "0").Replace(volumes)).Replace(isolated)
	if stats, err := d.parseLineageStatus(owner); err != nil || stats[0].dirty != 4 || stats[1].dirty != 12 {
		t.Fatalf("owner: %+v %v", stats, err)
	}
	if _, err := d.parseLineageStatus(strings.Replace(owner, "Connected", "Connecting", 1)); err == nil {
		t.Fatal("accepted disconnected witness")
	}
	for _, tc := range []struct {
		status string
		source int
		live   bool
		busy   bool
	}{{owner, 0, true, true}, {owner, 0, false, false}, {isolated, 1, true, false}} {
		d.set.Source, d.live = tc.source, tc.live
		for _, key := range []string{"upper-pending", "lower-pending", "pending", "unacked"} {
			field := fmt.Sprintf(`"%s":`, key)
			if _, err := d.parseLineageStatus(strings.Replace(tc.status, field+"0", field+"1", 1)); (err == nil) != tc.busy {
				t.Errorf("live=%t source=%d %s: %v", d.live, tc.source, key, err)
			}
			if _, err := d.parseLineageStatus(strings.Replace(tc.status, field, `"missing":`, 1)); err == nil {
				t.Errorf("accepted missing %s", key)
			}
		}
		before := haLineageStat{written: 8, dirty: 4, disk: "UpToDate"}
		for _, after := range []haLineageStat{{12, 4, "UpToDate"}, {8, 8, "UpToDate"}} {
			if d.stableLineageStat(before, after) != tc.busy || d.stableLineageStat(after, before) {
				t.Errorf("live=%t source=%d unexpected counter policy: %+v", d.live, tc.source, after)
			}
		}
	}
}

func TestHALineageIsolatedCommands(t *testing.T) {
	d := testDRBD(t, 0)
	if _, err := d.connectRejoin(t.Context()); d.attachIsolated(t.Context()) == nil || err == nil {
		t.Fatal("owner may not rejoin itself")
	}
	d.set.Source = 1
	t.Setenv("PATH", d.dir)
	t.Setenv("CALLS", d.dir+"/calls")
	if err := os.WriteFile(d.dir+"/drbdadm", []byte("#!/bin/sh\necho \"$@\" >> \"$CALLS\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := d.upIsolated(t.Context()); err != nil {
		t.Fatal(err)
	}
	var want string
	for _, action := range strings.Fields("new-resource new-minor new-peer new-path peer-device-options attach") {
		want += "-c " + d.path() + " " + action + " " + d.name() + "\n"
	}
	if calls, err := os.ReadFile(d.dir + "/calls"); err != nil || string(calls) != want {
		t.Fatalf("unexpected isolated DRBD commands: %s %v", calls, err)
	}
}

func TestHALineageReconnect(t *testing.T) {
	d := testDRBD(t, 0)
	d.set.Source = 1
	isolated := strings.NewReplacer("pilot", d.name(), "minor:5", "minor:1", ".3:7790", ".3:7791",
		"ipv6:[::1]:7791", "ipv4:192.0.2.1:7789", "ipv6:[::2]:7792", "ipv4:192.0.2.2:7790",
		"Connecting", "StandAlone", "Connected role:Secondary", "StandAlone role:Unknown", "established:yes", "established:no",
		"Established peer-disk:Diskless", "Off peer-disk:DUnknown").Replace(haEvents)
	syncing := strings.NewReplacer("conn-name:b connection:StandAlone role:Unknown", "conn-name:b connection:Connected role:Primary",
		"conn-name:b volume:1 replication:Off peer-disk:DUnknown", "conn-name:b volume:1 replication:SyncTarget peer-disk:UpToDate",
		"conn-name:b volume:0 replication:Off peer-disk:DUnknown", "conn-name:b volume:0 replication:Established peer-disk:UpToDate",
		".2:7790 established:no", ".2:7790 established:yes").Replace(isolated)
	for events, want := range map[string][]int{isolated: {1, 2}, syncing: {2}, strings.ReplaceAll(syncing, "StandAlone", "Connecting"): nil} {
		if peers, err := d.rejoinPeers(events); err != nil || !slices.Equal(peers, want) {
			t.Fatalf("rejoin peers: got %v %v, want %v", peers, err, want)
		}
	}
	for _, state := range []string{"SyncSource", "PausedSyncT"} {
		if _, err := d.rejoinPeers(strings.Replace(syncing, "SyncTarget", state, 1)); err == nil {
			t.Fatalf("accepted %s on retry", state)
		}
	}
	for _, bad := range []string{
		strings.Replace(syncing, "role:Primary", "role:Secondary", 1),
		strings.Replace(syncing, "peer-disk:UpToDate", "peer-disk:Inconsistent", 1),
		strings.Replace(isolated, "replication:Off", "replication:SyncSource", 1),
		strings.Replace(isolated, "role:Unknown", "role:Secondary", 1),
	} {
		if _, err := d.rejoinPeers(bad); err == nil {
			t.Fatal("accepted ambiguous reconnect", bad)
		}
	}
}

func TestHALiveRejoinTarget(t *testing.T) {
	d := testDRBD(t, 0)
	d.set.Source, d.live = 1, true
	syncing := strings.NewReplacer("pilot", d.name(), "minor:5", "minor:1", ".3:7790", ".3:7791",
		"ipv6:[::1]:7791", "ipv4:192.0.2.1:7789", "ipv6:[::2]:7792", "ipv4:192.0.2.2:7790",
		"suspended:quorum", "suspended:no", "quorum:no", "quorum:yes", "established:no", "established:yes",
		"Connecting role:Unknown", "Connected role:Primary",
		"volume:1 replication:Off peer-disk:DUnknown", "volume:1 replication:SyncTarget peer-disk:UpToDate",
		"volume:0 replication:Off peer-disk:DUnknown", "volume:0 replication:Established peer-disk:UpToDate").Replace(haEvents)
	dependency := strings.Replace(syncing, "volume:1 replication:Established peer-disk:Diskless peer-client:yes resync-suspended:no", "volume:1 replication:Established peer-disk:Diskless peer-client:yes resync-suspended:dependency", 1)
	if dependency == syncing || d.checkEvents(dependency, "live-target") != errRejoinSyncing {
		t.Fatal("rejected diskless witness during target sync")
	}
	for _, state := range []string{"StartingSyncT", "WFBitMapT", "WFSyncUUID", "SyncTarget"} {
		events := strings.Replace(syncing, "SyncTarget", state, 1)
		if err := d.checkEvents(events, "live-target"); err != errRejoinSyncing || d.checkEvents(events, "rejoin") == nil {
			t.Fatalf("expected progress, not completion for %s: %v", state, err)
		}
	}
	if err := d.checkEvents(strings.Replace(syncing, "Connected role:Primary", "Connecting role:Unknown", 1), "live-target"); err != errRejoinNegotiating {
		t.Fatalf("expected connection negotiation, got %v", err)
	}
	synced := strings.NewReplacer("Inconsistent", "UpToDate", "SyncTarget", "Established").Replace(syncing)
	if err := d.checkEvents(synced, "live-target"); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{
		strings.Replace(syncing, "SyncTarget", "SyncSource", 1),
		strings.ReplaceAll(dependency, "peer-client:yes resync-suspended:no", "peer-client:yes resync-suspended:dependency"),
		strings.Replace(dependency, "suspended:dependency", "suspended:user,dependency", 1),
		strings.Replace(syncing, "SyncTarget", "PausedSyncT", 1),
		strings.Replace(syncing, "SyncTarget", "Established", 1),
		strings.Replace(syncing, "suspended:no", "suspended:quorum", 1),
		strings.Replace(syncing, "peer-client:no resync-suspended:no", "peer-client:no resync-suspended:user", 1),
		strings.Replace(syncing, "peer-disk:UpToDate", "peer-disk:Inconsistent", 1),
		strings.Replace(syncing, "peer-disk:Diskless", "peer-disk:UpToDate", 1),
		strings.Replace(syncing, "established:yes", "established:no", 1),
		strings.Replace(synced, "force-io-failures:no", "force-io-failures:yes", 1),
		strings.Replace(synced, "quorum:yes", "quorum:no", 1),
	} {
		if err := d.checkEvents(bad, "live-target"); err == nil || err == errRejoinSyncing || err == errRejoinNegotiating {
			t.Fatalf("expected strict failure, got %v for %s", err, bad)
		}
	}
}
