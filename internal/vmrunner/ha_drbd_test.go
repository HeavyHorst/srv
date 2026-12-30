package vmrunner

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"

	"srv/internal/config"
)

func testDRBD(t *testing.T, node int) haDRBD {
	d := haDRBD{dir: t.TempDir(), node: node, h: &config.HA{}, set: HASet{
		ResourceID: "01234567-1111-4222-8333-123456789abc", RequestID: "01234567-1111-4222-8333-123456789abd",
		Sizes: []int64{64 << 20, 128 << 20},
	}}
	d.h.Data[0].ReplicationIP = "192.0.2.1"
	d.h.Data[1].ReplicationIP = "192.0.2.2"
	d.h.Witness.ReplicationIP = "192.0.2.3"
	for i := range d.set.Nodes {
		d.set.Nodes[i] = HAPlacement{Port: 7789 + i, Minors: []int{2 * i, 2*i + 1}}
	}
	if node != 2 {
		for i := range d.set.Sizes {
			d.lvs = append(d.lvs, haLV{Path: fmt.Sprintf("/dev/vg%d/lv%d", node, i), UUID: fmt.Sprintf("abcdef-1234-5678-abcd-efgh-1234-56789%d", i)})
		}
	}
	return d
}

func TestHADRBDConfig(t *testing.T) {
	for node := range 3 {
		d := testDRBD(t, node)
		if err := d.publish(); err != nil {
			t.Fatal(err)
		}
		if err := d.publish(); !os.IsExist(err) {
			t.Fatalf("replaced config: %v", err)
		}
		b, err := os.ReadFile(d.path())
		if err != nil {
			t.Fatal(err)
		}
		if strings.Count(string(b), "disk none;") != 2 || strings.Count(string(b), "disk /dev/vg") != len(d.lvs) {
			t.Fatal(string(b))
		}
		if node != 0 && (d.bootstrap(t.Context()) == nil || d.demote(t.Context()) == nil) {
			t.Fatal("non-source promotion or demotion")
		}
	}
	d := testDRBD(t, 2)
	d.lvs = testDRBD(t, 0).lvs
	if err := d.publish(); err == nil {
		t.Fatal("accepted witness backing")
	}
}

func TestHADRBDCreateMetadataUsesPinnedDisks(t *testing.T) {
	d := testDRBD(t, 0)
	var pins []*os.File
	for i := range d.lvs {
		path := fmt.Sprintf("%s/lv%d", d.dir, i)
		d.lvs[i].Path = path
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
		pin, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer pin.Close()
		pins = append(pins, pin)
		if checkDRBDBacking(d.lvs[i], pin, true) == nil || checkDRBDBacking(d.lvs[i], pin, false) == nil {
			t.Fatal("accepted regular file as LV")
		}
	}
	if err := d.publish(); err != nil {
		t.Fatal(err)
	}
	// Swap both names inside the command, after even the last path check.
	t.Setenv("DISKS", d.dir)
	t.Setenv("PATH", d.dir+":"+os.Getenv("PATH"))
	const script = `#!/bin/sh
set -eu
test "$1" = -c && test "$3" = create-md || exit 1
for i in 0 1; do
    mv "$DISKS/lv$i" "$DISKS/original$i"
    printf replacement > "$DISKS/lv$i"
done
while read -r kind volume rest; do
    case "$kind:$rest" in
        volume:*' disk /proc/'*)
            path=${rest#* disk }
            printf 'metadata%s' "$volume" > "${path%%;*}" ;;
    esac
done < "$2"
`
	if err := os.WriteFile(d.dir+"/drbdadm", []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	if err := d.createMetadata(t.Context(), pins); err != nil {
		t.Fatal(err)
	}
	for i, lv := range d.lvs {
		if b, err := os.ReadFile(lv.Path); err != nil || string(b) != "replacement" {
			t.Fatalf("replacement %d: %q, %v", i, b, err)
		}
		if b, err := os.ReadFile(fmt.Sprintf("%s/original%d", d.dir, i)); err != nil || string(b) != fmt.Sprintf("metadata%d", i) {
			t.Fatalf("original %d: %q, %v", i, b, err)
		}
	}
	if b, err := os.ReadFile(d.path()); err != nil || strings.Contains(string(b), "/proc/") {
		t.Fatalf("persistent config changed: %s, %v", b, err)
	}
}

func TestHADRBDDryRun(t *testing.T) {
	if _, err := exec.LookPath("drbdadm"); err != nil {
		t.Skip("drbd-utils not installed")
	}
	for node := range 3 {
		d := testDRBD(t, node)
		if err := d.publish(); err != nil {
			t.Fatal(err)
		}
		if err := d.adm(t.Context(), "-d", "up"); err != nil {
			t.Fatal(err)
		}
		commands := []string{"up", "down"}
		if node != 2 {
			commands = append(commands, "create-md")
		}
		if node == 0 {
			commands = append(commands, "primary --force", "secondary")
		}
		for _, command := range commands {
			args := append([]string{"-d", "-c", d.path()}, strings.Fields(command)...)
			cmd := exec.CommandContext(t.Context(), "drbdadm", append(args, d.name())...)
			b, err := cmd.CombinedOutput()
			s := string(b)
			if err != nil || strings.Contains(s, "/dev/null/remote-") || node == 2 && strings.Contains(s, "drbdmeta ") {
				t.Fatalf("%s: %v %s", command, err, s)
			}
			if command == "up" {
				if !strings.Contains(s, fmt.Sprintf("new-resource %s %d ", d.name(), node)) || strings.Count(s, " attach ") != len(d.lvs) || strings.Count(s, "--protocol=C") != 2 {
					t.Fatal(s)
				}
				for i, lv := range d.lvs {
					if !strings.Contains(s, fmt.Sprintf("attach %d %s %s internal --size=%ds", d.set.Nodes[node].Minors[i], lv.Path, lv.Path, d.set.Sizes[i]/512)) {
						t.Fatal(s)
					}
				}
			}
		}
	}
}

func TestHADRBDShow(t *testing.T) {
	d := testDRBD(t, 0)
	const policy = `"always-asbp":false,"rr-conflict":"disconnect","after-sb-0pri":"disconnect","after-sb-1pri":"disconnect","after-sb-2pri":"disconnect"`
	show := `[{"resource":"` + d.name() + `","options":{"auto-promote":false,"quorum":"majority","on-no-quorum":"suspend-io","on-no-data-accessible":"suspend-io"},
	"_this_host":{"node-id":0,"volumes":[
	{"volume_nr":0,"device_minor":0,"backing-disk":"/dev/vg0/lv0","meta-disk":"internal","disk":{"size":"131072s","disk-flushes":true,"md-flushes":true}},
	{"volume_nr":1,"device_minor":1,"backing-disk":"/dev/vg0/lv1","meta-disk":"internal","disk":{"size":"262144s","disk-flushes":true,"md-flushes":true}}]},
	"connections":[
	{"_peer_node_id":1,"path":{"_this_host":"ipv4 192.0.2.1:7789","_remote_host":"ipv4 192.0.2.2:7790"},"net":{"protocol":"C","allow-two-primaries":false,` + policy + `},"volumes":[{"volume_nr":0,"disk":{"bitmap":true}},{"volume_nr":1,"disk":{"bitmap":true}}]},
	{"_peer_node_id":2,"path":{"_this_host":"ipv4 192.0.2.1:7789","_remote_host":"ipv4 192.0.2.3:7791"},"net":{"protocol":"C","allow-two-primaries":false,` + policy + `},"volumes":[{"volume_nr":0,"disk":{"bitmap":false}},{"volume_nr":1,"disk":{"bitmap":false}}]}]}]`
	if err := d.checkShow(show); err != nil {
		t.Fatal(err)
	}
	for _, replacement := range []string{"", `"always-asbp":true,`} {
		if d.checkShow(strings.Replace(show, `"always-asbp":false,`, replacement, 1)) == nil {
			t.Errorf("accepted missing or enabled always-asbp: %s", replacement)
		}
	}
	for _, key := range []string{"rr-conflict", "after-sb-0pri", "after-sb-1pri", "after-sb-2pri"} {
		for _, value := range []string{"ignored", "discard-secondary"} {
			if d.checkShow(strings.Replace(show, key+`":"disconnect`, key+`":"`+value, 1)) == nil {
				t.Errorf("accepted %s=%s", key, value)
			}
		}
	}
	for from, to := range map[string]string{`"auto-promote":false`: `"auto-promote":true`, `"allow-two-primaries":false`: `"allow-two-primaries":true`, `"node-id":0,`: "", `"device_minor":0,`: "", "majority": "off", "suspend-io": "io-error", "262144s": "262143s", "/dev/vg0/lv1": "/dev/vg0/lv0", "7791": "7792", `"C"`: `"A"`, `"bitmap":false`: `"bitmap":true`, `"volume_nr":1`: `"volume_nr":0`} {
		if d.checkShow(strings.Replace(show, from, to, 1)) == nil {
			t.Errorf("accepted change to %s", from)
		}
	}
}

func TestHATakeoverEvents(t *testing.T) {
	for _, node := range []int{0, 2} {
		d := testDRBD(t, node)
		d.set.Source = 1
		absent := strings.NewReplacer("pilot", d.name(), "suspended:quorum", "suspended:no",
			"minor:5", "minor:1", "Inconsistent", "UpToDate", "quorum:no", "quorum:yes",
			".3:7790", ".3:7791", "ipv6:[::1]:7791", "ipv4:192.0.2.1:7789", "ipv6:[::2]:7792", "ipv4:192.0.2.2:7790").Replace(haEvents)
		if node == 2 {
			absent = strings.NewReplacer("peer-node-id:2", "peer-node-id:0", "conn-name:witness", "conn-name:a",
				"minor:0", "minor:4", "minor:1", "minor:5", "disk:UpToDate client:no", "disk:Diskless client:yes",
				"peer-disk:Diskless peer-client:yes", "peer-disk:UpToDate peer-client:no",
				".1:7789", ".3:7791", ".3:7791", ".1:7789").Replace(absent)
		}
		connected := strings.NewReplacer("Connecting role:Unknown", "Connected role:Primary", "established:no", "established:yes",
			"replication:Off peer-disk:DUnknown", "replication:Established peer-disk:UpToDate").Replace(absent)
		if err := d.checkEvents(connected, "takeover-check"); err != nil {
			t.Fatalf("node %d connected: %v", node, err)
		}
		if err := d.checkEvents(absent, "takeover-check"); err != errOwnerAbsent {
			t.Fatalf("node %d absent: %v", node, err)
		}
		for _, phase := range []string{"synced", "secondary", "recover"} {
			if d.checkEvents(absent, phase) == nil {
				t.Fatalf("node %d accepted absent owner in %s", node, phase)
			}
		}
		for from, to := range map[string]string{
			"Connecting": "StandAlone", "Unknown": "Primary", "established:no": "established:yes",
			"DUnknown": "UpToDate", "Off": "Established", "quorum:yes": "quorum:no", "UpToDate": "Outdated",
			"Connected": "Connecting", "Connected role:Secondary": "Connected role:Primary", "role:Secondary": "role:Primary",
			"suspended:no": "suspended:quorum", "Established": "SyncSource", "7790": "7792",
		} {
			err := d.checkEvents(strings.Replace(absent, from, to, 1), "takeover-check")
			if err == nil || err == errOwnerAbsent {
				t.Errorf("node %d accepted change to %s", node, from)
			}
		}
		if node == 2 {
			continue
		}
		d.set.Source = node
		primary := strings.Replace(absent, "role:Secondary", "role:Primary", 1)
		if d.checkEvents(primary, "synced") == nil {
			t.Fatal("ordinary owner accepted absent peer")
		}
		if err := d.checkEvents(strings.Replace(primary, "Connecting", "StandAlone", 1), "live-source"); err == nil || !strings.Contains(err.Error(), "manual") {
			t.Fatal("owner-side StandAlone requires manual recovery", err)
		}
		for _, state := range []string{"Connecting", "Unconnected"} {
			lost := strings.Replace(primary, "Connecting", state, 1)
			if err := d.checkEvents(lost, "live-source"); err != nil {
				t.Fatal(state, err)
			}
			for _, disk := range []string{"Inconsistent", "Outdated"} {
				interrupted := strings.Replace(lost, "DUnknown", disk, 1)
				if d.checkEvents(interrupted, "live-source") != nil || d.checkEvents(interrupted, "rejoin") == nil ||
					d.checkEvents(strings.Replace(interrupted, "Off", "SyncTarget", 1), "live-source") == nil {
					t.Fatal("interrupted target must only permit forward recovery", state, disk)
				}
			}
			if d.checkEvents(strings.Replace(lost, "Off", "SyncTarget", 1), "live-source") == nil || d.checkEvents(lost, "rejoin") == nil {
				t.Fatal("accepted reversed or incomplete source", state)
			}
		}
		for _, phase := range []string{"takeover-secondary", "takeover-primary", "takeover-pinned"} {
			want, wrong := primary, absent
			if phase == "takeover-secondary" {
				want, wrong = absent, primary
			}
			if err := d.checkEvents(want, phase); err != nil {
				t.Fatal(phase, err)
			}
			if d.checkEvents(wrong, phase) == nil {
				t.Fatal(phase, "accepted wrong role")
			}
			for from, to := range map[string]string{
				"Connecting": "Connected", "Unknown": "Secondary", "established:no": "established:yes",
				"DUnknown": "UpToDate", "Off": "Established", "quorum:yes": "quorum:no", "UpToDate": "Outdated",
				"Connected": "Connecting", "Connected role:Secondary": "Connected role:Primary", "Diskless": "UpToDate",
				"suspended:no": "suspended:quorum", "Established": "SyncSource", "minor:1": "minor:3",
			} {
				if d.checkEvents(strings.Replace(want, from, to, 1), phase) == nil {
					t.Errorf("%s accepted change to %s", phase, from)
				}
			}
		}
	}
}

func haInitialEvents(d haDRBD) string {
	return strings.NewReplacer("pilot", d.name(), "suspended:quorum", "suspended:no", "Connecting role:Unknown", "Connected role:Secondary", "minor:5", "minor:1", "UpToDate", "Inconsistent", "quorum:no", "quorum:yes", "replication:Off", "replication:Established", "DUnknown", "Inconsistent", ".3:7790", ".3:7791", "ipv6:[::1]:7791", "ipv4:192.0.2.1:7789", "ipv6:[::2]:7792", "ipv4:192.0.2.2:7790", "established:no", "established:yes").Replace(haEvents)
}

func TestHADRBDStates(t *testing.T) {
	d := testDRBD(t, 0)
	barrier := strings.NewReplacer("pilot", d.name(), "Connecting", "StandAlone", "minor:5", "minor:1", "UpToDate", "Inconsistent", "quorum:yes", "quorum:no", ".3:7790", ".3:7791", "ipv6:[::1]:7791", "ipv4:192.0.2.1:7789", "ipv6:[::2]:7792", "ipv4:192.0.2.2:7790").Replace(haEvents)
	if err := d.checkEvents(barrier, "initial-witness"); err != nil {
		t.Fatal(err)
	}
	if d.checkEvents(barrier, "initial") == nil {
		t.Fatal("witness alone authorized bootstrap")
	}
	for from, to := range map[string]string{
		"StandAlone": "Connecting", "Connected": "Connecting", "Established": "Off", "Diskless": "UpToDate",
		"Inconsistent": "UpToDate", "Secondary": "Primary", "established:no": "established:yes", "Off": "PausedSyncS",
	} {
		if d.checkEvents(strings.Replace(barrier, from, to, 1), "initial-witness") == nil {
			t.Errorf("accepted %s instead of %s before data link", to, from)
		}
	}
	initial := haInitialEvents(d)
	if err := d.checkEvents(initial, "initial"); err != nil {
		t.Fatal(err)
	}
	synced := strings.Replace(strings.ReplaceAll(initial, "Inconsistent", "UpToDate"), "role:Secondary", "role:Primary", 1)
	if err := d.checkEvents(synced, "synced"); err != nil {
		t.Fatal(err)
	}
	syncing := strings.Replace(synced, "replication:Established peer-disk:UpToDate", "replication:SyncSource peer-disk:Inconsistent", 1)
	stats := strings.ReplaceAll(synced, "peer-client:no", "peer-client:no out-of-sync:0")
	if err := d.checkEvents(stats, "backup-live"); err != nil {
		t.Fatal(err)
	}
	for _, rejected := range []string{synced, barrier, initial,
		strings.Replace(stats, "out-of-sync:0", "", 1),
		strings.Replace(stats, "out-of-sync:0", "out-of-sync:4", 1),
		strings.Replace(stats, "out-of-sync:0", "out-of-sync:invalid", 1),
		strings.Replace(stats, "replication:Established peer-disk:UpToDate", "replication:SyncSource peer-disk:Inconsistent", 1),
		strings.Replace(stats, "suspended:no", "suspended:user", 1),
		strings.Replace(stats, "quorum:yes", "quorum:no", 1),
		strings.ReplaceAll(stats, "Connected", "Connecting"),
		strings.Replace(stats, "role:Primary", "role:Secondary", 1),
		strings.Replace(stats, "peer-disk:Diskless", "peer-disk:DUnknown", 1),
	} {
		if d.checkEvents(rejected, "backup-live") == nil {
			t.Fatal("unsafe live backup", rejected)
		}
	}
	if err := d.checkEvents(syncing, "live-source"); err != nil {
		t.Fatal(err)
	}
	if d.checkEvents(syncing, "rejoin") == nil || d.checkEvents(strings.Replace(syncing, "SyncSource", "SyncTarget", 1), "live-source") == nil {
		t.Fatal("accepted incomplete resync as final or owner as target")
	}
	if d.checkEvents(synced, "down") == nil || d.checkEvents(synced, "initial") == nil || d.checkEvents(initial, "synced") == nil {
		t.Fatal("accepted wrong phase")
	}
	secondary := strings.Replace(synced, "role:Primary", "role:Secondary", 1)
	for _, phase := range []string{"secondary", "recover", "recover-owner", "recover-up", "attached"} {
		if err := d.checkEvents(secondary, phase); err != nil {
			t.Fatal(phase, err)
		}
	}
	if d.checkEvents(synced, "secondary") == nil || d.checkEvents(synced, "attached") == nil || d.checkEvents(secondary, "synced") == nil {
		t.Fatal("accepted wrong handoff role")
	}
	if d.checkEvents(synced, "recover-owner") != errAlreadyPrimary || d.checkEvents(synced, "recover") != nil || d.checkEvents(synced, "recover-up") != nil {
		t.Fatal("did not recognize original primary")
	}
	peerPrimary := strings.Replace(secondary, "conn-name:b connection:Connected role:Secondary", "conn-name:b connection:Connected role:Primary", 1)
	if d.checkEvents(peerPrimary, "recover") == nil || d.checkEvents(peerPrimary, "recover-up") == nil {
		t.Fatal("accepted wrong primary during recovery")
	}
	peer := d
	peer.set.Source = 1
	if peer.checkEvents(peerPrimary, "recover") != nil || peer.checkEvents(peerPrimary, "secondary") == nil || peer.checkEvents(synced, "recover") == nil {
		t.Fatal("ignored changed owner")
	}
	disconnected := strings.Replace(secondary, "Connected role:Secondary", "Connecting role:Unknown", 1)
	if d.checkEvents(disconnected, "attached") != nil || d.checkEvents(disconnected, "recover") == nil || d.checkEvents(disconnected, "secondary") == nil {
		t.Fatal("confused attach with synchronous status")
	}
	for from, to := range map[string]string{"quorum:yes": "quorum:no", "Connected": "Connecting", "established:yes": "established:no", "role:Secondary": "role:Primary", "peer-disk:Diskless": "peer-disk:UpToDate", "peer-disk:UpToDate": "peer-disk:Outdated", "Established": "SyncSource", "minor:1": "minor:2", "7790": "7791", "exists -": ""} {
		bad := strings.Replace(synced, from, to, 1)
		if d.checkEvents(bad, "synced") == nil || d.checkEvents(bad, "recover") == nil || d.checkEvents(bad, "recover-owner") == errAlreadyPrimary || d.checkEvents(strings.Replace(secondary, from, to, 1), "secondary") == nil {
			t.Errorf("accepted change to %s", from)
		}
	}
}
