package vmrunner

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// drbdsetup show --json --show-defaults. Zero is a valid local/remote
// node ID, volume and minor; a missing field must not stand in for it.
type drbdShow struct {
	Name    string `json:"resource"`
	Options struct {
		Promote  *bool  `json:"auto-promote"`
		Quorum   string `json:"quorum"`
		NoQuorum string `json:"on-no-quorum"`
		NoData   string `json:"on-no-data-accessible"`
	} `json:"options"`
	Host struct {
		ID      *int `json:"node-id"`
		Volumes []struct {
			Number  *int           `json:"volume_nr"`
			Minor   *int           `json:"device_minor"`
			Backing string         `json:"backing-disk"`
			Meta    string         `json:"meta-disk"`
			Disk    jsontext.Value `json:"disk"`
		} `json:"volumes"`
	} `json:"_this_host"`
	Connections []struct {
		ID   *int `json:"_peer_node_id"`
		Path struct {
			Local  string `json:"_this_host"`
			Remote string `json:"_remote_host"`
		} `json:"path"`
		Net struct {
			Protocol   string `json:"protocol"`
			Dual       *bool  `json:"allow-two-primaries"`
			AlwaysASBP *bool  `json:"always-asbp"`
			Conflict   string `json:"rr-conflict"`
			SB0        string `json:"after-sb-0pri"`
			SB1        string `json:"after-sb-1pri"`
			SB2        string `json:"after-sb-2pri"`
		} `json:"net"`
		Volumes []struct {
			Number *int `json:"volume_nr"`
			Disk   struct {
				Bitmap *bool `json:"bitmap"`
			} `json:"disk"`
		} `json:"volumes"`
	} `json:"connections"`
}

func (d haDRBD) checkShow(out string) error {
	var resources []drbdShow
	if err := json.Unmarshal([]byte(out), &resources); err != nil {
		return fmt.Errorf("drbdsetup show: %w", err)
	}
	if len(resources) != 1 || resources[0].Name != d.name() {
		return errors.New("unexpected DRBD resource")
	}
	r := resources[0]
	o := r.Options
	if o.Promote == nil || *o.Promote || o.Quorum != "majority" || o.NoQuorum != "suspend-io" || o.NoData != "suspend-io" {
		return errors.New("unexpected DRBD resource options")
	}
	if r.Host.ID == nil || *r.Host.ID != d.node || len(r.Host.Volumes) != len(d.set.Sizes) || len(r.Connections) != 2 {
		return errors.New("unexpected DRBD topology")
	}
	seen := make(map[int]bool)
	for _, v := range r.Host.Volumes {
		if v.Number == nil || *v.Number < 0 || *v.Number >= len(d.set.Sizes) || seen[*v.Number] || v.Minor == nil || *v.Minor != d.set.Nodes[d.node].Minors[*v.Number] {
			return errors.New("unexpected DRBD volume")
		}
		i := *v.Number
		seen[i] = true
		if d.node == 2 {
			if v.Backing != "" || v.Meta != "" || string(v.Disk) != `"none"` {
				return errors.New("DRBD witness is not diskless")
			}
			continue
		}
		var disk struct {
			Size      string `json:"size"`
			Flushes   bool   `json:"disk-flushes"`
			MDFlushes bool   `json:"md-flushes"`
		}
		if v.Backing != d.lvs[i].Path || v.Meta != "internal" || json.Unmarshal(v.Disk, &disk) != nil || disk.Size != fmt.Sprintf("%ds", d.set.Sizes[i]/512) || !disk.Flushes || !disk.MDFlushes {
			return fmt.Errorf("unexpected DRBD volume %d backing or options", i)
		}
	}
	peers := map[int]bool{d.node: true}
	for _, c := range r.Connections {
		if c.ID == nil || *c.ID < 0 || *c.ID > 2 || peers[*c.ID] || c.Path.Local != d.endpoint(d.node) || c.Path.Remote != d.endpoint(*c.ID) ||
			c.Net.Protocol != "C" || c.Net.Dual == nil || *c.Net.Dual || len(c.Volumes) != len(d.set.Sizes) {
			return errors.New("unexpected DRBD connection or protocol")
		}
		if c.Net.AlwaysASBP == nil || *c.Net.AlwaysASBP || c.Net.Conflict != "disconnect" ||
			c.Net.SB0 != "disconnect" || c.Net.SB1 != "disconnect" || c.Net.SB2 != "disconnect" {
			return errors.New("unsafe DRBD conflict policy")
		}
		peers[*c.ID] = true
		clear(seen)
		for _, v := range c.Volumes {
			if v.Number == nil || *v.Number < 0 || *v.Number >= len(d.set.Sizes) || seen[*v.Number] || v.Disk.Bitmap == nil || *v.Disk.Bitmap != (*c.ID != 2) {
				return errors.New("unexpected DRBD peer bitmap")
			}
			seen[*v.Number] = true
		}
	}
	return nil
}

var errAlreadyPrimary = errors.New("DRBD owner already primary")
var errOwnerAbsent = errors.New("DRBD owner disconnected")
var errRejoinSyncing = errors.New("DRBD rejoin target synchronizing")
var errRejoinNegotiating = errors.New("DRBD rejoin connections negotiating")

func (d haDRBD) checkEvents(out, phase string) error {
	inv, err := parseDRBDEvents(out)
	if err != nil {
		return err
	}
	if len(inv.Resources) != 1 || inv.Resources[0].Name != d.name() {
		return errors.New("missing DRBD resource")
	}
	r := inv.Resources[0]
	attaching := phase == "recover-up" || phase == "attached" || phase == "rejoin-link"
	strict := phase != "down" && !attaching
	// The preflight still names the old owner. Promotion and its receipt
	// name the new owner and require the old owner to remain disconnected.
	absent := -1
	initial := phase == "initial" || phase == "initial-witness"
	suspended, quorum := "no", "yes"
	switch phase {
	case "initial-witness":
		if d.node == 2 || r.Connections[1-d.node] != "StandAlone" {
			return errors.New("expected isolated DRBD data link")
		}
		absent = 1 - d.node
		suspended, quorum = "quorum", "no"
	case "live-target":
		if d.node != 1-d.set.Source || r.Role != "Secondary" {
			return errors.New("expected returning DRBD secondary")
		}
		// connect is asynchronous; the isolated Secondary may still lack
		// quorum. Wait for a strict snapshot, never report this as progress.
		for _, state := range r.Connections {
			if state == "Connecting" || state == "Unconnected" {
				return errRejoinNegotiating
			}
		}
	case "live-source":
		if d.node != d.set.Source || d.node == 2 {
			return errors.New("expected live DRBD owner")
		}
		switch r.Connections[1-d.node] {
		case "StandAlone":
			return errors.New("owner data path StandAlone: manual recovery required on owner before retry")
		case "Connecting", "Unconnected":
			absent = 1 - d.node
		}
	case "takeover-check":
		if d.node == d.set.Source {
			return errors.New("cannot check takeover on DRBD owner")
		}
		if r.Connections[d.set.Source] == "Connecting" {
			absent = d.set.Source
		}
	case "takeover-secondary", "takeover-primary", "takeover-pinned":
		if d.node == 2 || d.node != d.set.Source || r.Connections[1-d.node] != "Connecting" {
			return errors.New("DRBD takeover requires a disconnected former owner")
		}
		absent = 1 - d.node
	}
	roleOK := func(id int, role string) bool {
		if phase == "rejoin-link" && id != d.node {
			if r.Connections[id] != "Connected" {
				return role == "Unknown"
			}
			return id == d.set.Source && role == "Primary" || id == 2 && role == "Secondary"
		}
		if id == absent {
			return role == "Unknown"
		}
		if id != d.set.Source || initial || phase == "down" || phase == "secondary" || phase == "takeover-secondary" || phase == "attached" && id == d.node {
			return role == "Secondary"
		}
		return role == "Primary" || role == "Secondary" && (attaching || phase == "recover" || phase == "recover-owner")
	}
	disk := func(id int) string {
		if id == 2 {
			return "Diskless"
		}
		if initial {
			return "Inconsistent"
		}
		return "UpToDate"
	}
	if !roleOK(d.node, r.Role) || strict && r.Suspended != suspended || len(r.Volumes) != len(d.set.Sizes) || len(r.Connections) != 2 {
		return errors.New("unexpected DRBD role, suspension or topology")
	}
	for peer, state := range r.Connections {
		if peer > 2 || peer == d.node || len(r.Paths[peer]) != 1 || strict && peer != absent && state != "Connected" {
			return fmt.Errorf("unexpected DRBD peer %d state", peer)
		}
	}
	syncing := false
	for i, v := range r.Volumes {
		if phase == "backup-live" {
			if kib, ok := v.OutOfSyncKiB[1-d.node]; !ok || kib != 0 {
				return fmt.Errorf("DRBD volume %d has no confirmed zero out-of-sync count", i)
			}
		}
		target := phase == "live-target" && targetReplication(v.Peers[d.set.Source].Replication)
		localDisk := disk(d.node)
		if target {
			localDisk = "Inconsistent"
			// During bitmap exchange DRBD can still show the old disk state.
			if v.Peers[d.set.Source].Replication != "SyncTarget" && (v.Disk == "Consistent" || v.Disk == "Outdated") {
				localDisk = v.Disk
			}
			syncing = true
		}
		if v.Number != i || v.Minor != d.set.Nodes[d.node].Minors[i] || strict && (v.Quorum != quorum || v.Disk != localDisk) || (v.Disk == "Diskless") != (d.node == 2) {
			return fmt.Errorf("unexpected DRBD volume %d state", i)
		}
		for peer, p := range v.Peers {
			replication, state := "Established", disk(peer)
			if target && peer == d.set.Source {
				replication = p.Replication
			} else if peer == absent {
				replication, state = "Off", "DUnknown"
				// DRBD retains stale target states across a disconnect
				// (sanitize_state). Only a forward resume may accept them.
				if phase == "live-source" && (p.Disk == "Inconsistent" || p.Disk == "Outdated") {
					state = p.Disk
				}
			} else if phase == "live-source" && peer == 1-d.node && p.Disk == "Inconsistent" {
				switch p.Replication {
				case "StartingSyncS", "WFBitMapS", "SyncSource":
					continue
				}
			}
			if strict && (p.Replication != replication || p.Disk != state) {
				return fmt.Errorf("unexpected DRBD volume %d peer %d state: %s/%s", i, peer, p.Replication, p.Disk)
			}
		}
	}
	// Inventory deliberately omits peer roles and path establishment.
	// Read them from the same validated snapshot, not another status call.
	for line := range strings.Lines(out) {
		tokens := strings.Fields(line)
		fields := make(map[string]string)
		for _, t := range tokens[2:] {
			k, v, _ := strings.Cut(t, ":")
			fields[k] = v
		}
		peer, _ := strconv.Atoi(fields["peer-node-id"])
		switch tokens[1] {
		case "connection":
			if !roleOK(peer, fields["role"]) && (strict || fields["role"] != "Unknown" || fields["connection"] == "Connected") {
				return fmt.Errorf("unexpected DRBD peer %d role", peer)
			}
		case "path":
			established := "yes"
			if peer == absent {
				established = "no"
			}
			if strict && fields["established"] != established || fields["local"] != strings.Replace(d.endpoint(d.node), " ", ":", 1) || fields["peer"] != strings.Replace(d.endpoint(peer), " ", ":", 1) {
				return errors.New("unexpected DRBD path")
			}
		case "resource":
			if strict && fields["force-io-failures"] != "no" {
				return errors.New("DRBD I/O unavailable")
			}
		case "device":
			if fields["client"] != drbdClient(d.node) {
				return errors.New("unexpected DRBD client")
			}
		case "peer-device":
			// DRBD marks the diskless witness dependent while this volume
			// receives data from its only diskful peer.
			volume, err := strconv.Atoi(fields["volume"])
			dependent := syncing && peer == 2 && fields["resync-suspended"] == "dependency" &&
				err == nil && volume >= 0 && volume < len(r.Volumes) && targetReplication(r.Volumes[volume].Peers[d.set.Source].Replication)
			if strict && (fields["peer-client"] != drbdClient(peer) || fields["resync-suspended"] != "no" && !dependent) {
				return fmt.Errorf("unexpected DRBD peer %d volume %d client or resync suspension: %s", peer, volume, fields["resync-suspended"])
			}
		}
	}
	if syncing {
		return errRejoinSyncing
	}
	if phase == "recover-owner" && r.Role == "Primary" {
		return errAlreadyPrimary
	}
	if absent >= 0 && phase == "takeover-check" {
		return errOwnerAbsent
	}
	return nil
}

func drbdClient(id int) string {
	if id == 2 {
		return "yes"
	}
	return "no"
}

func (d haDRBD) checkConfig() error {
	want, err := d.config()
	if err != nil {
		return err
	}
	if err := checkBlockOwner(d.dir, unix.S_IFDIR); err != nil {
		return err
	}
	if err := checkBlockOwner(d.path(), unix.S_IFREG); err != nil {
		return err
	}
	b, err := os.ReadFile(d.path())
	if err != nil {
		return err
	}
	if string(b) != want {
		return errors.New("DRBD config differs from allocation")
	}
	return nil
}

func (d haDRBD) inspect(ctx context.Context, phase string) error {
	if err := d.checkConfig(); err != nil {
		return err
	}
	out, err := blockCommand(ctx, "drbdsetup", "show", d.name(), "--show-defaults", "--json")
	if err != nil {
		return err
	}
	if err := d.checkShow(out); err != nil {
		return err
	}
	devices := make(map[uint64]bool)
	for i, minor := range d.set.Nodes[d.node].Minors {
		dev := unix.Mkdev(147, uint32(minor))
		devices[dev] = true
		var st unix.Stat_t
		if err := unix.Lstat(fmt.Sprintf("/dev/drbd%d", minor), &st); err != nil {
			return err
		}
		if st.Mode&unix.S_IFMT != unix.S_IFBLK || st.Rdev != dev {
			return errors.New("unexpected DRBD device node")
		}
		if (d.live || d.stopped) && d.node == d.set.Source {
			if err := probeLiveClaim(minor, d.set.Sizes[i]); err != nil {
				return fmt.Errorf("live DRBD claim on minor %d: %w", minor, err)
			}
		}
		root := fmt.Sprintf("/sys/dev/block/147:%d/", minor)
		// A disconnected diskless witness may not know the size yet.
		if phase != "down" && !(d.node == 2 && (phase == "attached" || phase == "recover-up")) {
			size, err := os.ReadFile(root + "size")
			if err != nil || strings.TrimSpace(string(size)) != strconv.FormatInt(d.set.Sizes[i]/512, 10) {
				return fmt.Errorf("unexpected DRBD volume %d usable size", i)
			}
		}
		slaves, err := os.ReadDir(root + "slaves")
		if err != nil {
			return err
		}
		if d.node == 2 {
			if len(slaves) != 0 {
				return errors.New("unexpected DRBD witness backing")
			}
		} else {
			// show may retain the original path even after an LV swap.
			// Match the actual kernel slave to the UUID-verified LV.
			if err := unix.Stat(d.lvs[i].Path, &st); err != nil {
				return err
			}
			if st.Mode&unix.S_IFMT != unix.S_IFBLK || len(slaves) != 1 {
				return errors.New("missing DRBD backing device")
			}
			slave := root + "slaves/" + slaves[0].Name()
			actual, err := os.ReadFile(slave + "/dev")
			if err != nil || strings.TrimSpace(string(actual)) != fmt.Sprintf("%d:%d", unix.Major(st.Rdev), unix.Minor(st.Rdev)) {
				return errors.New("DRBD backing device changed")
			}
			vg, err := d.lvs[i].backingVG(slave)
			if err != nil {
				return err
			}
			if d.backup != nil {
				d.backup.addOrigin(i, vg, d.lvs[i].UUID)
			}
			if d.live || d.stopped {
				// A userspace writer below DRBD would bypass its bitmap.
				devices[st.Rdev] = true
			}
		}
		if phase != "synced" {
			holders, err := os.ReadDir(root + "holders")
			if err != nil || len(holders) != 0 {
				return errors.New("DRBD device has holders")
			}
		}
	}
	if d.live && d.node == d.set.Source {
		if d.guest == nil {
			return errors.New("missing live HA start receipt")
		}
		if err := checkLiveHADevices(devices, *d.guest, d.drives); err != nil {
			return err
		}
	} else if phase != "synced" && phase != "takeover-pinned" {
		if err := checkBlockOpeners(devices, -1, 0); err != nil {
			return err
		}
	}
	args := []string{"events2", "--now"}
	if phase == "backup-live" {
		args = append(args, "--statistics")
	}
	out, err = blockCommand(ctx, "drbdsetup", append(args, d.name())...)
	if err != nil {
		return err
	}
	return d.checkEvents(out, phase)
}

func (lv haLV) checkUUID(root string) error {
	_, err := lv.backingVG(root)
	return err
}

func (lv haLV) backingVG(root string) (string, error) {
	// DM reports LVM-<32-byte VG ID><32-byte LV ID> without dashes.
	uuid, err := os.ReadFile(root + "/dm/uuid")
	id := strings.TrimSpace(string(uuid))
	if err != nil || len(id) != 68 || !strings.HasPrefix(id, "LVM-") || id[36:] != strings.ReplaceAll(lv.UUID, "-", "") {
		return "", errors.New("DRBD backing LV UUID changed")
	}
	return id[4:36], nil
}
