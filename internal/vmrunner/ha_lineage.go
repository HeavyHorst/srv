package vmrunner

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
	"srv/internal/diskhash"
)

// Source is the new owner. The caller keeps replication blocked until
// the complete set passes the lineage check for this rejoin mode.
func (d haDRBD) attachIsolated(ctx context.Context) error {
	if d.node < 0 || d.node > 1 || d.set.Source != 1-d.node {
		return errors.New("only the returning data node may attach isolated")
	}
	if err := d.checkConfig(); err != nil {
		return err
	}
	inv, err := ReadHAInventory(ctx)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(inv.Resources, func(r HAResource) bool { return r.Name == d.name() }) {
		if err := d.attach(ctx, false, d.upIsolated); err != nil {
			return err
		}
	}
	// Never adjust or tear down a partial or unexpectedly connected resource.
	_, err = d.lineageStatus(ctx)
	return err
}

func (d haDRBD) upIsolated(ctx context.Context) error {
	// drbdadm up without its final connect stage. In particular, the
	// diskless witness needs peer-device-options --bitmap=no before attach.
	for _, action := range []string{"new-resource", "new-minor", "new-peer", "new-path", "peer-device-options", "attach"} {
		if err := d.adm(ctx, action); err != nil {
			return fmt.Errorf("isolated DRBD %s: %w", action, err)
		}
	}
	return nil
}

// Called only after durable authorization for this rejoin. A retry may
// find one or both connections already negotiating or resynchronizing.
func (d haDRBD) connectRejoin(ctx context.Context) (bool, error) {
	if d.node < 0 || d.node > 1 || d.set.Source != 1-d.node {
		return false, errors.New("only the returning data node may reconnect")
	}
	peers, err := d.missingRejoinPeers(ctx)
	if err != nil {
		return false, err
	}
	for i, peer := range peers {
		if i > 0 {
			// Only the coordinator can revalidate the two remote boots.
			if d.live || d.stopped {
				return true, nil
			}
			// The data link may have negotiated while connect returned.
			current, err := d.missingRejoinPeers(ctx)
			if err != nil {
				return false, err
			}
			if !slices.Contains(current, peer) {
				continue
			}
		}
		// Only a new data link can start a resync. The existing backing
		// is in the inventory; no staging reservation survives handoff.
		if peer == d.set.Source {
			if err := (blockRegistry{blockDir, loadBlockState}).checkReplicaCapacity(ctx, d, false); err != nil {
				return false, err
			}
		}
		if _, err := blockCommand(ctx, "drbdsetup", "connect", d.name(), strconv.Itoa(peer)); err != nil {
			return false, err
		}
	}
	return false, nil
}

func (d haDRBD) missingRejoinPeers(ctx context.Context) ([]int, error) {
	if err := d.inspect(ctx, "attached"); err != nil {
		return nil, err
	}
	out, err := blockCommand(ctx, "drbdsetup", "events2", "--now", d.name())
	if err != nil {
		return nil, err
	}
	return d.rejoinPeers(out)
}

func targetReplication(state string) bool {
	switch state {
	case "StartingSyncT", "WFBitMapT", "WFSyncUUID", "SyncTarget":
		return true
	}
	return false
}

func (d haDRBD) rejoinPeers(out string) ([]int, error) {
	if err := d.checkEvents(out, "rejoin-link"); err != nil {
		return nil, err
	}
	inv, err := parseDRBDEvents(out)
	if err != nil {
		return nil, err
	}
	r := inv.Resources[0]
	for _, v := range r.Volumes {
		for peer, p := range v.Peers {
			if r.Connections[peer] != "Connected" {
				if p.Replication != "Off" || p.Disk != "DUnknown" {
					return nil, fmt.Errorf("unexpected disconnected DRBD peer %d volume %d", peer, v.Number)
				}
			} else if peer == 2 {
				if p.Replication != "Established" || p.Disk != "Diskless" {
					return nil, fmt.Errorf("unexpected DRBD witness volume %d", v.Number)
				}
			} else if p.Disk != "UpToDate" || p.Replication != "Established" && !targetReplication(p.Replication) {
				return nil, fmt.Errorf("unexpected DRBD rejoin direction for volume %d", v.Number)
			}
		}
	}
	var peers []int
	for _, peer := range []int{d.set.Source, 2} {
		switch state := r.Connections[peer]; state {
		case "StandAlone":
			peers = append(peers, peer)
		case "Connecting", "Unconnected", "Connected":
		default:
			return nil, fmt.Errorf("unexpected DRBD rejoin state %s", state)
		}
	}
	return peers, nil
}

// HAGeneration keeps get-gi verbatim: no loss of 64-bit UUIDs through JSON,
// and a missing bitmap or flag cannot silently turn into a zero.
type HAGeneration struct {
	ResourceID string `json:"resource_id"`
	RequestID  string `json:"request_id"`
	Node       int    `json:"node"`
	Role       string `json:"role"`
	Volume     int    `json:"volume"`
	Count      int    `json:"count"`
	Size       int64  `json:"size"`
	GI         string `json:"gi"`
	OutOfSync  uint64 `json:"out_of_sync_kib"`
	Digest     string `json:"digest,omitempty"`
}

// drbd-utils 9.22 dt_print_v9_uuids, after blockCommand trims the newline.
var haGIFormat = regexp.MustCompile(`^[0-9A-F]{16}(:[0-9A-F]{16}){3}(:[01]){12}$`)
var haLineageDigest = regexp.MustCompile(`^[0-9a-f]{64}$`)

func (g HAGeneration) uuids() (current, bitmap uint64, err error) {
	if !haGIFormat.MatchString(g.GI) {
		return 0, 0, errors.New("invalid DRBD get-gi output")
	}
	f := strings.Split(g.GI, ":")
	// Consistent, owner was UpToDate, no primary quorum loss or pending
	// full sync, and this peer had a disk. CRASHED_PRIMARY is also set on
	// a live Primary; AL_CLEAN is cleared while attached.
	if f[4] != "1" || g.Role == "Primary" && f[5] != "1" || f[10] != "0" || f[14] != "0" || f[15] != "1" {
		return 0, 0, errors.New("unsafe DRBD generation flags")
	}
	current, _ = strconv.ParseUint(f[0], 16, 64)
	bitmap, _ = strconv.ParseUint(f[1], 16, 64)
	current &^= 1 // UUID_PRIMARY
	if current == 0 || current == 4 || bitmap != 0 && (bitmap&^1 == 0 || bitmap&^1 == 4) {
		return 0, 0, errors.New("uninitialized DRBD generation")
	}
	return current, bitmap &^ 1, nil
}

// Different generations require a direct data-peer bitmap match. Without
// a delta to replay, the two payloads must also match in full.
func CheckHALineage(owner, returning []HAGeneration) error {
	return checkHALineage(owner, returning, false)
}

// CheckHALiveLineage requires a direct, positive owner delta on every volume.
// A running guest precludes a stable payload comparison.
func CheckHALiveLineage(owner, returning []HAGeneration) error {
	return checkHALineage(owner, returning, true)
}

func checkHALineage(owner, returning []HAGeneration, live bool) error {
	if len(owner) == 0 || len(owner) != len(returning) {
		return errors.New("incomplete DRBD generation set")
	}
	first := owner[0]
	if !canonicalColdUUID(first.ResourceID) || !canonicalColdUUID(first.RequestID) || first.Node < 0 || first.Node > 1 {
		return errors.New("invalid DRBD generation binding")
	}
	var needsStopped error
	for i, b := range owner {
		a := returning[i]
		if live && (b.Digest != "" || a.Digest != "") {
			return fmt.Errorf("unexpected digest for live DRBD volume %d", i)
		}
		if b.Role != "Primary" || a.Role != "Secondary" || b.Node != first.Node || a.Node != 1-b.Node ||
			b.ResourceID != first.ResourceID || a.ResourceID != b.ResourceID || b.RequestID != first.RequestID || a.RequestID != b.RequestID ||
			b.Count != len(owner) || a.Count != b.Count || a.Volume != i || b.Volume != i || b.Size <= 0 || b.Size%512 != 0 || a.Size != b.Size {
			return fmt.Errorf("DRBD volume %d generation binding mismatch", i)
		}
		bc, ba, err := b.uuids()
		if err != nil {
			return fmt.Errorf("owner volume %d: %w", i, err)
		}
		ac, ab, err := a.uuids()
		if err != nil {
			return fmt.Errorf("returning volume %d: %w", i, err)
		}
		switch {
		case ab != 0:
			return fmt.Errorf("returning volume %d has divergent bitmap history", i)
		case bc == ac && ba != 0:
			return fmt.Errorf("DRBD volume %d has conflicting bitmap for equal generations", i)
		case bc != ac && ba != ac:
			return fmt.Errorf("DRBD volume %d has no direct owner-to-returning lineage (owner %016X, bitmap %016X, returning %016X, out-of-sync %d KiB)", i, bc, ba, ac, b.OutOfSync)
		case bc == ac || b.OutOfSync == 0:
			if live {
				// A later conflict must not be reported as a safe fallback.
				needsStopped = fmt.Errorf("needs_stopped_rejoin: DRBD volume %d requires content comparison", i)
			} else if !haLineageDigest.MatchString(b.Digest) || b.Digest != a.Digest {
				return fmt.Errorf("DRBD volume %d equality not proven", i)
			}
		}
	}
	return needsStopped
}

type haLineageStat struct {
	written, dirty uint64
	disk           string
}

func (d haDRBD) lineageStatus(ctx context.Context) ([]haLineageStat, error) {
	phase := "attached"
	if d.node == d.set.Source {
		// Includes quorum, established diskless witness and absent data peer.
		phase = "takeover-primary"
	}
	if err := d.inspect(ctx, phase); err != nil {
		return nil, err
	}
	out, err := blockCommand(ctx, "drbdsetup", "status", d.name(), "--json", "--verbose", "--statistics")
	if err != nil {
		return nil, err
	}
	return d.parseLineageStatus(out)
}

func (d haDRBD) parseLineageStatus(out string) ([]haLineageStat, error) {
	var resources []struct {
		Name    string `json:"name"`
		Node    *int   `json:"node-id"`
		Role    string `json:"role"`
		Devices []struct {
			Volume  *int    `json:"volume"`
			Minor   *int    `json:"minor"`
			Disk    string  `json:"disk-state"`
			Written *uint64 `json:"written"`
			Upper   *uint64 `json:"upper-pending"`
			Lower   *uint64 `json:"lower-pending"`
		} `json:"devices"`
		Connections []struct {
			Peer    *int   `json:"peer-node-id"`
			State   string `json:"connection-state"`
			Role    string `json:"peer-role"`
			Volumes []struct {
				Volume      *int    `json:"volume"`
				Replication string  `json:"replication-state"`
				Disk        string  `json:"peer-disk-state"`
				Dirty       *uint64 `json:"out-of-sync"`
				Pending     *uint64 `json:"pending"`
				Unacked     *uint64 `json:"unacked"`
			} `json:"peer_devices"`
		} `json:"connections"`
	}
	if err := json.Unmarshal([]byte(out), &resources); err != nil {
		return nil, fmt.Errorf("DRBD lineage status: %w", err)
	}
	if len(resources) != 1 || resources[0].Name != d.name() {
		return nil, errors.New("unexpected DRBD lineage resource")
	}
	r := resources[0]
	owner := d.node == d.set.Source
	allowIO := d.live && owner
	if r.Node == nil || *r.Node != d.node || len(r.Devices) != len(d.set.Sizes) || len(r.Connections) != 2 ||
		owner && r.Role != "Primary" || !owner && r.Role != "Secondary" {
		return nil, errors.New("unexpected DRBD lineage topology or role")
	}
	stats := make([]haLineageStat, len(r.Devices))
	for _, v := range r.Devices {
		if v.Volume == nil || *v.Volume < 0 || *v.Volume >= len(stats) || stats[*v.Volume].disk != "" ||
			v.Minor == nil || *v.Minor != d.set.Nodes[d.node].Minors[*v.Volume] || v.Written == nil ||
			v.Upper == nil || v.Lower == nil || !allowIO && (*v.Upper != 0 || *v.Lower != 0) ||
			v.Disk != "UpToDate" && (owner || v.Disk != "Consistent" && v.Disk != "Outdated") {
			return nil, errors.New("unexpected or busy DRBD lineage device")
		}
		stats[*v.Volume] = haLineageStat{written: *v.Written, disk: v.Disk}
	}
	seen := [3]bool{}
	for _, c := range r.Connections {
		if c.Peer == nil || *c.Peer < 0 || *c.Peer > 2 || *c.Peer == d.node || seen[*c.Peer] || len(c.Volumes) != len(stats) {
			return nil, errors.New("unexpected DRBD lineage peer")
		}
		peer := *c.Peer
		seen[peer] = true
		state, role, replication, disk := "StandAlone", "Unknown", "Off", "DUnknown"
		if owner && peer == 2 {
			state, role, replication, disk = "Connected", "Secondary", "Established", "Diskless"
		} else if owner {
			state = "Connecting"
		}
		if c.State != state || c.Role != role {
			return nil, fmt.Errorf("unexpected DRBD lineage peer %d state", peer)
		}
		volumes := make([]bool, len(stats))
		for _, v := range c.Volumes {
			if v.Volume == nil || *v.Volume < 0 || *v.Volume >= len(stats) || volumes[*v.Volume] ||
				v.Replication != replication || v.Disk != disk || v.Pending == nil || v.Unacked == nil ||
				!allowIO && (*v.Pending != 0 || *v.Unacked != 0) || v.Dirty == nil {
				return nil, fmt.Errorf("unexpected DRBD lineage peer %d volume", peer)
			}
			volumes[*v.Volume] = true
			if peer != 2 {
				stats[*v.Volume].dirty = *v.Dirty
			}
		}
	}
	return stats, nil
}

func (d haDRBD) lineage(ctx context.Context) ([]HAGeneration, error) {
	if d.node < 0 || d.node > 1 || d.set.Source < 0 || d.set.Source > 1 {
		return nil, errors.New("DRBD lineage requires data nodes")
	}
	before, err := d.lineageStatus(ctx)
	if err != nil {
		return nil, err
	}
	gens, err := d.readGenerations(ctx, before)
	if err != nil {
		return nil, err
	}
	after, err := d.lineageStatus(ctx)
	if err != nil {
		return nil, err
	}
	if !slices.EqualFunc(before, after, d.stableLineageStat) {
		return nil, errors.New("DRBD state changed during lineage check")
	}
	return gens, nil
}

func (d haDRBD) stableLineageStat(before, after haLineageStat) bool {
	if d.live && d.node == d.set.Source {
		return before.disk == after.disk && before.written <= after.written && before.dirty <= after.dirty
	}
	return before == after
}

func (d haDRBD) readGenerations(ctx context.Context, before []haLineageStat) ([]HAGeneration, error) {
	role := "Secondary"
	if d.node == d.set.Source {
		role = "Primary"
	}
	readGI := func(i int) (string, error) {
		return blockCommand(ctx, "drbdsetup", "get-gi", d.name(), strconv.Itoa(1-d.node), strconv.Itoa(i))
	}
	gens := make([]HAGeneration, len(before))
	for i, s := range before {
		gi, err := readGI(i)
		if err != nil {
			return nil, err
		}
		g := HAGeneration{ResourceID: d.set.ResourceID, RequestID: d.set.RequestID, Node: d.node, Role: role,
			Volume: i, Count: len(before), Size: d.set.Sizes[i], GI: gi, OutOfSync: s.dirty}
		_, bitmap, err := g.uuids()
		if err != nil {
			return nil, fmt.Errorf("DRBD volume %d: %w", i, err)
		}
		if !d.live && (bitmap == 0 || s.dirty == 0) {
			g.Digest, err = d.lineageDigest(ctx, i)
			if err != nil {
				return nil, fmt.Errorf("DRBD volume %d digest: %w", i, err)
			}
		}
		gens[i] = g
	}
	for i, g := range gens {
		gi, err := readGI(i)
		if err != nil {
			return nil, err
		}
		if gi != g.GI {
			return nil, fmt.Errorf("DRBD volume %d generation changed", i)
		}
	}
	return gens, nil
}

// An isolated Secondary cannot be read through /dev/drbdN. Read the pinned
// LV directly on both stopped hosts, excluding internal DRBD metadata and
// bypassing stale page-cache entries from earlier uses of the backing LV.
func (d haDRBD) lineageDigest(ctx context.Context, i int) (string, error) {
	lv := d.lvs[i]
	f, err := os.OpenFile(lv.Path, os.O_RDONLY|unix.O_DIRECT, 0)
	if err != nil {
		return "", err
	}
	defer f.Close()
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return "", err
	}
	size := d.set.Sizes[i]
	actual, err := unix.IoctlGetUint64(int(f.Fd()), unix.BLKGETSIZE64)
	if err != nil || st.Mode&unix.S_IFMT != unix.S_IFBLK || actual != uint64(lv.Size) || size <= 0 || size >= lv.Size {
		return "", errors.New("invalid DRBD lineage backing size")
	}
	if err := lv.checkUUID(fmt.Sprintf("/sys/dev/block/%d:%d", unix.Major(st.Rdev), unix.Minor(st.Rdev))); err != nil {
		return "", err
	}
	layout := []diskhash.Disk{{Role: "drbd", ID: strconv.Itoa(i), Size: size, Span: size}}
	digest, _, err := diskhash.Build(ctx, f, layout, nil, nil, io.Discard)
	return digest, err
}
