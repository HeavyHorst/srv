package vmrunner

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"
)

const haEvents = `exists resource name:pilot role:Secondary suspended:quorum force-io-failures:no may_promote:no promotion_score:0
exists connection name:pilot peer-node-id:2 conn-name:witness connection:Connected role:Secondary
exists connection name:pilot peer-node-id:1 conn-name:b connection:Connecting role:Unknown
exists device name:pilot volume:1 minor:5 backing_dev:/dev/vdb disk:Inconsistent client:no quorum:no
exists device name:pilot volume:0 minor:0 backing_dev:/dev/vda disk:UpToDate client:no quorum:yes
exists peer-device name:pilot peer-node-id:2 conn-name:witness volume:1 replication:Established peer-disk:Diskless peer-client:yes resync-suspended:no
exists peer-device name:pilot peer-node-id:2 conn-name:witness volume:0 replication:Established peer-disk:Diskless peer-client:yes resync-suspended:no
exists path name:pilot peer-node-id:2 conn-name:witness local:ipv4:192.0.2.1:7789 peer:ipv4:192.0.2.3:7790 established:yes
exists peer-device name:pilot peer-node-id:1 conn-name:b volume:1 replication:Off peer-disk:DUnknown peer-client:no resync-suspended:no
exists peer-device name:pilot peer-node-id:1 conn-name:b volume:0 replication:Off peer-disk:DUnknown peer-client:no resync-suspended:no
exists path name:pilot peer-node-id:1 conn-name:b local:ipv6:[::1]:7791 peer:ipv6:[::2]:7792 established:no
exists -
`

func TestHAVersionAndClient(t *testing.T) {
	for version, valid := range map[string]bool{
		"9.0.100": false, "9.1.99": false, "9.2.20": false, "9.2.21": true, "9.2.22": true,
		"9.3.0": true, "9.10.0": true, "9.2.21-rc1": false, "9.2.21 ": false,
		"8.9.99": false, "10.0.0": false, "9.1": false, "9.1.x": false, "9.1.0-rc1": false,
		"9.0.+18": false, "9.1.0 ": false, "9.18446744073709551616.0": false,
	} {
		if ValidHAVersion(version) != valid {
			t.Errorf("version %q: expected valid=%v", version, valid)
		}
	}
	for _, tc := range []struct {
		version    string
		unit, free int64
		valid      bool
	}{
		{"9.2.20", 4096, 4096, false}, {"9.2.21", 4096, 0, true},
		{"9.2.21", 0, 0, false}, {"9.2.21", 4096, 4095, false},
	} {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprintf(w, `{"version":%q,"allocation_unit":%d,"free_bytes":%d,"resources":[],"used_ports":[],"used_minors":[]}`, tc.version, tc.unit, tc.free)
		}))
		c := Client{httpClient: s.Client(), baseURL: s.URL}
		_, err := c.HAInventory(t.Context(), "fast")
		s.Close()
		if (err == nil) != tc.valid {
			t.Errorf("%+v: %v", tc, err)
		}
	}
}

func TestHAEvents(t *testing.T) {
	empty, err := parseDRBDEvents("exists -\n")
	if err != nil || empty.Resources == nil || len(empty.Resources) != 0 {
		t.Fatal(empty, err)
	}
	inv, err := parseDRBDEvents(haEvents)
	if err != nil || !slices.Equal(inv.UsedMinors, []int{0, 5}) || !slices.Equal(inv.UsedPorts, []int{7789, 7791}) || len(inv.Resources) != 1 {
		t.Fatal(inv, err)
	}
	r := inv.Resources[0]
	if r.Name != "pilot" || r.Role != "Secondary" || r.Suspended != "quorum" || r.Connections[1] != "Connecting" || r.Connections[2] != "Connected" || len(r.Volumes) != 2 {
		t.Fatal(r)
	}
	if r.PeerRoles[1] != "Unknown" || r.PeerRoles[2] != "Secondary" {
		t.Fatal(r.PeerRoles)
	}
	v := r.Volumes[0]
	if v.Number != 0 || v.Minor != 0 || v.Disk != "UpToDate" || v.Quorum != "yes" || v.Peers[2].Disk != "Diskless" || v.Peers[1].Replication != "Off" || r.Volumes[1].Quorum != "no" {
		t.Fatal(r.Volumes)
	}
}

func TestHAEventsOptionalPeerRole(t *testing.T) {
	events := strings.NewReplacer("Connecting role:Unknown", "Connected role:Primary", "Connected role:Secondary", "Connected").Replace(haEvents)
	inv, err := parseDRBDEvents(events)
	if err != nil || len(inv.Resources[0].PeerRoles) != 1 || inv.Resources[0].PeerRoles[1] != "Primary" {
		t.Fatal(inv, err)
	}
}

func TestHAInventoryReceipts(t *testing.T) {
	d := testDRBD(t, 1)
	d.h.Data[1].Name = "b"
	d.set.Source, d.set.Topology = 1, d.h.Digest()
	s := &Server{config: ServerConfig{JailerBaseDir: d.dir, HA: d.h, HAHost: "b"}}
	boot, err := hostBootID()
	if err != nil {
		t.Fatal(err)
	}
	q := HARequest{Set: d.set, Name: "guest", InstanceID: uuid.NewString(), Generation: 2, OperationID: uuid.NewString()}
	r := haRecord{Request: q, Step: "standby", Pending: "takeover", BootID: boot, Digest: "private-proof"}
	dir := filepath.Join(s.haRoot(), d.set.ResourceID)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := r.write(dir); err != nil {
		t.Fatal(err)
	}
	lock, err := lockHADir(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	resources := []HAResource{{Name: d.set.ResourceID}, {Name: "srv-../" + d.set.ResourceID}, {Name: "srv-" + uuid.NewString()}}
	if got := s.observeHAReceipts(t.Context(), resources); len(got) != 0 {
		t.Fatal(got)
	}
	resources = append(resources, HAResource{Name: d.name()})
	want := HAReceipt{Step: "standby", Pending: true, CurrentBoot: true, Generation: 2, InstanceID: q.InstanceID, Source: 1, Topology: d.set.Topology}
	want.OperationHash = sha256.Sum256([]byte(q.OperationID))
	got := s.observeHAReceipts(t.Context(), resources)
	if len(got) != 1 || got[d.set.ResourceID] != want {
		t.Fatal(got)
	}
	data, err := json.Marshal(HAInventory{Receipts: got})
	if err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{boot, r.Digest, r.Pending, q.OperationID, q.Set.RequestID, q.Name} {
		if strings.Contains(string(data), private) {
			t.Fatal("inventory exposed private journal data")
		}
	}
	if _, err := os.Stat(s.receiptDir(q.Name)); !os.IsNotExist(err) {
		t.Fatal("observation created a receipt directory", err)
	}
	if err := os.MkdirAll(s.receiptDir(q.Name), 0700); err != nil {
		t.Fatal(err)
	}
	if err := atomicColdJSON(s.haFencePath(q.Name), q.fence(), 0600); err != nil {
		t.Fatal(err)
	}
	r.Step, r.Pending, r.BootID = "owned", "", uuid.NewString()
	if err := r.write(dir); err != nil {
		t.Fatal(err)
	}
	want.Step, want.Pending, want.CurrentBoot, want.FenceOK = "owned", false, false, true
	if got := s.observeHAReceipts(t.Context(), resources); got[d.set.ResourceID] != want {
		t.Fatal(got)
	}
	for _, phase := range []string{"capturing", "cleanup_pending"} {
		for _, ttl := range []time.Duration{-time.Second, time.Second * 10} {
			intent := haBackupIntent{Phase: phase, Expires: time.Now().UTC().Add(ttl)}
			if err := atomicColdJSON(filepath.Join(dir, "backup-v1.json"), intent, 0600); err != nil {
				t.Fatal(err)
			}
			if s.observeHAReceipts(t.Context(), resources)[d.set.ResourceID].BackupBlocked != (ttl < 0) {
				t.Fatal("wrong alarm under inherited lock", phase, ttl)
			}
		}
	}
	lock.Close()
	if !s.observeHAReceipts(t.Context(), resources)[d.set.ResourceID].BackupBlocked {
		t.Fatal("missing abandoned capture alarm")
	}
	s.config.HA = nil
	if got := s.observeHAReceipts(t.Context(), resources); got != nil {
		t.Fatal(got)
	}
}

func TestHAEventsRemainingKiB(t *testing.T) {
	events := strings.NewReplacer(
		"volume:1 replication:Off", "volume:1 replication:SyncTarget out-of-sync:4096",
		"volume:0 replication:Off", "volume:0 replication:Established out-of-sync:0",
		"volume:0 replication:Established", "volume:0 replication:Established out-of-sync:-1",
	).Replace(haEvents)
	inv, err := parseDRBDEvents(events)
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []uint64{0, 4096} {
		stats := inv.Resources[0].Volumes[i].OutOfSyncKiB
		if got, ok := stats[1]; !ok || got != want || len(stats) != 1 {
			t.Fatalf("volume %d: got %v, want only peer 1 with %d KiB", i, stats, want)
		}
	}
}

func TestHAPaths(t *testing.T) {
	const extra = "exists path name:pilot peer-node-id:1 local:ipv6:[2001:0DB8::1]:65535 peer:ipv6:[2001:db8:0::2]:1 established:yes\n"
	inv, err := parseDRBDEvents(strings.Replace(haEvents, "exists -", extra+"exists -", 1))
	if err != nil {
		t.Fatal(err)
	}
	paths := inv.Resources[0].Paths
	if !slices.Equal(paths[1], []HAPath{{"::1", "::2"}, {"2001:db8::1", "2001:db8::2"}}) ||
		!slices.Equal(paths[2], []HAPath{{"192.0.2.1", "192.0.2.3"}}) || !slices.Equal(inv.UsedPorts, []int{7789, 7791, 65535}) {
		t.Fatal(paths, inv.UsedPorts)
	}
}

func TestHAEventsFailClosed(t *testing.T) {
	for _, bad := range []string{"", "exists -\nexists -\n", strings.TrimSuffix(haEvents, "exists -\n"),
		strings.Replace(haEvents, "minor:5", "minor:0", 1), strings.Replace(haEvents, "minor:5", "minor:-1", 1),
		strings.Replace(haEvents, "quorum:no", "", 1), strings.Replace(haEvents, "volume:1", "volume:0", 1),
		strings.Replace(haEvents, "peer-node-id:2", "peer-node-id:3", 1), strings.Replace(haEvents, "7789", "65536", 1),
		strings.Replace(haEvents, "7792", "0", 1), strings.Replace(haEvents, "[::1]", "[::1%eth0]", 1),
		strings.Replace(haEvents, "peer-disk:Diskless", "peer-disk:Diskless peer-disk:DUnknown", 1)} {
		if _, err := parseDRBDEvents(bad); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
}

func TestHATCPPorts(t *testing.T) {
	const header = "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n"
	const row = "   1: 00000000:1E6D 0100007F:0016 01 00000000:00000000 00:00000000 00000000 0 0 194\n"
	var inv HAInventory
	if err := inv.addTCPPorts(strings.NewReader(header + row)); err != nil || !slices.Equal(inv.UsedPorts, []int{7789}) {
		t.Fatal(inv, err)
	}
	for _, bad := range []string{"", header + "0: 0000:", header + strings.Replace(row, "1E6D", "oops", 1)} {
		if inv.addTCPPorts(strings.NewReader(bad)) == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
}

func TestHAMissingTCP6(t *testing.T) {
	const path = "/proc/net/tcp6"
	missing := &os.PathError{Op: "open", Path: path, Err: unix.ENOENT}
	unsupported := func(int, int, int) (int, error) { return -1, unix.EAFNOSUPPORT }
	if !canSkipTCP6(path, missing, unsupported) || canSkipTCP6(path, unix.EACCES, unsupported) || canSkipTCP6("/proc/net/tcp", missing, unsupported) {
		t.Fatal("only missing tcp6 may be skipped on IPv4-only hosts")
	}
	for _, err := range []error{nil, unix.EPERM, unix.EACCES, unix.EMFILE} {
		if canSkipTCP6(path, missing, func(int, int, int) (int, error) { return -1, err }) {
			t.Fatalf("skipped tcp6 after socket returned %v", err)
		}
	}
}

func TestHAInventoryPool(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	for tool, report := range map[string]string{"lvm": `"$GROUP"`, "lvs": `"$POOL"`} {
		if err := os.WriteFile(filepath.Join(dir, tool), []byte("#!/bin/sh\necho "+report+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("GROUP", "4194304:3:64:a")
	t.Setenv("POOL", "a:p:m:pool:twi-a-tz--:10.00:99.50:65536:16777216:1048576")
	for target, want := range map[string]int64{"vg": 12 << 20, "vg/pool": 4 << 20} {
		got, unit, err := poolCapacity(t.Context(), dir, target)
		if err != nil || got != want || unit != 4<<20 {
			t.Fatal(target, got, unit, err)
		}
	}
	const report = ":0:0:196608:33554432:1048576"
	t.Setenv("POOL", "a:p:m:pool:twi-aotz--"+report)
	if got, unit, err := poolCapacity(t.Context(), dir, "vg/pool"); err != nil || got != 24<<20 || unit != 12<<20 {
		t.Fatal(got, unit, err)
	}
	t.Setenv("GROUP", "9223372036854775807:2:64:a")
	for _, target := range []string{"vg", "vg/pool"} {
		if _, _, err := poolCapacity(t.Context(), dir, target); err == nil {
			t.Fatal("accepted overflow", target)
		}
	}
	t.Setenv("GROUP", "4194304:3:64:a")
	for _, attr := range []string{"tri-a-tz--", "twi---tz--", "twi-s-tz--", "twi-a-tzD-", "twi-a-tzM-", "twi-a-tzF-"} {
		t.Setenv("POOL", "a:p:m:pool:"+attr+report)
		if _, _, err := poolCapacity(t.Context(), dir, "vg/pool"); err == nil {
			t.Fatal("accepted unusable pool", attr)
		}
	}
}

func TestHAInventoryRejectsRawArguments(t *testing.T) {
	h := NewServer(nil, ServerConfig{}).Handler()
	for _, body := range []string{`{"pool":"vg/lv"}`, `{"pool":"btrfs"}`, `{"pool":"fast","resource":"pilot"}`, `{"pool":"fast"}{}`} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, haInventoryEndpoint, strings.NewReader(body)))
		if w.Code != http.StatusBadRequest {
			t.Fatal(body, w.Code)
		}
	}
}
