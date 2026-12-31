package vmrunner

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

const haInventoryEndpoint = "/vm/ha-inventory-v1"

type HAInventory struct {
	Version        string               `json:"version"`
	WitnessFirst   bool                 `json:"witness_first,omitempty"`
	UsedMinors     []int                `json:"used_minors"`
	UsedPorts      []int                `json:"used_ports"`
	FreeBytes      int64                `json:"free_bytes"`
	AllocationUnit int64                `json:"allocation_unit"`
	Resources      []HAResource         `json:"resources"`
	Receipts       map[string]HAReceipt `json:"receipts,omitempty"`
}

// HAReceipt is a local monitoring observation, not authorization to start a VM.
type HAReceipt struct {
	OperationHash      [32]byte  `json:"operation_hash"`
	Step               string    `json:"step"`
	Pending            bool      `json:"pending"`
	CurrentBoot        bool      `json:"current_boot"`
	Generation         int64     `json:"generation"`
	InstanceID         string    `json:"instance_id"`
	Source             int       `json:"source"`
	FenceOK            bool      `json:"fence_ok"`
	BackupBlocked      bool      `json:"backup_blocked,omitempty"`
	ReferenceUnknown   bool      `json:"reference_unknown,omitempty"`
	BackupPhase        string    `json:"backup_phase,omitempty"`
	BackupStarted      time.Time `json:"backup_started,omitzero"`
	BackupReserveBytes int64     `json:"backup_reserve_bytes,omitempty"`
	BackupCleanup      bool      `json:"backup_cleanup,omitempty"`
	Topology           string    `json:"topology"`
}

type HAResource struct {
	Name        string           `json:"name"`
	Role        string           `json:"role"`
	Suspended   string           `json:"suspended"`
	Volumes     []HAVolume       `json:"volumes"`
	Connections map[int]string   `json:"connections"`
	PeerRoles   map[int]string   `json:"peer_roles,omitempty"`
	Paths       map[int][]HAPath `json:"paths"`
}

type HAPath struct {
	Local string `json:"local"`
	Peer  string `json:"peer"`
}

// ManagedID identifies a candidate even when the local journal is missing.
// The reserved name alone never establishes ownership.
func (r HAResource) ManagedID() string {
	id, ok := strings.CutPrefix(r.Name, "srv-")
	if !ok || !canonicalColdUUID(id) {
		return ""
	}
	return id
}

type HAVolume struct {
	Number int                  `json:"number"`
	Minor  int                  `json:"minor"`
	Disk   string               `json:"disk"`
	Quorum string               `json:"quorum"`
	Peers  map[int]HAPeerVolume `json:"peers"`
	// Optional statistics by peer. A missing measurement is not zero.
	OutOfSyncKiB map[int]uint64 `json:"out_of_sync_kib,omitempty"`
}

type HAPeerVolume struct {
	Disk        string `json:"disk"`
	Replication string `json:"replication"`
}

type haInventoryRequest struct {
	Pool string `json:"pool"`
}

func (q haInventoryRequest) valid() bool {
	return validName.MatchString(q.Pool) && q.Pool != "btrfs"
}

// ValidHAVersion accepts numeric DRBD 9 releases starting at 9.2.21.
func ValidHAVersion(version string) bool {
	major, rest, _ := strings.Cut(version, ".")
	m, p, _ := strings.Cut(rest, ".")
	minor, errMinor := strconv.ParseUint(m, 10, 32)
	patch, errPatch := strconv.ParseUint(p, 10, 32)
	return major == "9" && errMinor == nil && errPatch == nil && (minor > 2 || minor == 2 && patch >= 21)
}

func (c *Client) HAInventory(ctx context.Context, pool string) (HAInventory, error) {
	q := haInventoryRequest{Pool: pool}
	if !q.valid() {
		return HAInventory{}, errors.New("invalid HA pool alias")
	}
	var inv HAInventory
	if err := c.post(ctx, haInventoryEndpoint, q, &inv); err != nil {
		return HAInventory{}, err
	}
	if !ValidHAVersion(inv.Version) || inv.AllocationUnit <= 0 || inv.FreeBytes < 0 || inv.FreeBytes%inv.AllocationUnit != 0 || inv.Resources == nil || inv.UsedPorts == nil || inv.UsedMinors == nil {
		return HAInventory{}, errors.New("invalid HA inventory response")
	}
	return inv, nil
}

func (inv *HAInventory) subtractHolds(holds haPoolHolds, target string, includeReplicas bool) {
	inv.FreeBytes = holds.available(inv.FreeBytes, target, "", includeReplicas)
	// A settled thin replica can retain a fraction of an extent.
	inv.FreeBytes -= inv.FreeBytes % inv.AllocationUnit
}

func (s *Server) handleHAInventory(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		respondError(w, http.StatusMethodNotAllowed, errors.New("HA inventory requires POST"))
		return
	}
	var q haInventoryRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
	dec.DisallowUnknownFields()
	if dec.Decode(&q) != nil || dec.Decode(new(any)) != io.EOF || !q.valid() {
		respondError(w, http.StatusBadRequest, errors.New("invalid HA pool request"))
		return
	}
	p, err := readBlockPolicy()
	if err != nil {
		respondError(w, http.StatusInternalServerError, err)
		return
	}
	target, err := p.target(BlockVolume{Storage: q.Pool})
	if err != nil {
		respondError(w, http.StatusBadRequest, err)
		return
	}
	inv, err := ReadHAInventory(r.Context())
	if err == nil {
		inv.FreeBytes, inv.AllocationUnit, err = poolCapacity(r.Context(), blockDir, target)
	}
	if err == nil {
		var holds haPoolHolds
		holds, err = readPoolHolds(blockDir)
		inv.subtractHolds(holds, target, true)
	}
	if err != nil {
		respondError(w, http.StatusInternalServerError, err)
		return
	}
	inv.WitnessFirst = true
	inv.Receipts = s.observeHAReceipts(r.Context(), inv.Resources)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(inv)
}

// Journals are replaced atomically. Never wait for an apply lock: DRBD,
// journal and fence observations may legitimately describe different moments.
func (s *Server) observeHAReceipts(ctx context.Context, resources []HAResource) map[string]HAReceipt {
	node, err := s.haNode()
	if err != nil || node == 2 {
		return nil
	}
	boot, bootErr := hostBootID()
	receipts := make(map[string]HAReceipt)
	var refs []string
	for _, resource := range resources {
		id := resource.ManagedID()
		if id == "" {
			continue
		}
		dir := filepath.Join(s.haRoot(), id)
		r, err := readHARecord(dir)
		if err != nil {
			continue
		}
		q := r.Request
		obs := HAReceipt{
			OperationHash: sha256.Sum256([]byte(q.OperationID)),
			Step:          r.Step, Pending: r.Pending != "", CurrentBoot: bootErr == nil && boot == r.BootID,
			Generation: q.Generation, InstanceID: q.InstanceID, Source: q.Set.Source,
			FenceOK: s.matchHAFence(q) == nil, Topology: q.Set.Topology,
		}
		obs.BackupBlocked = s.backupBlocked(dir, &obs)
		if !obs.BackupBlocked && obs.BackupPhase == "" {
			if _, err := os.Lstat(filepath.Join(dir, haReferenceFile)); !errors.Is(err, os.ErrNotExist) {
				refs = append(refs, id)
				obs.ReferenceUnknown = true
			}
		}
		obs.BackupCleanup = obs.BackupBlocked || obs.BackupPhase == "cleanup_pending"
		receipts[id] = obs
	}
	if len(refs) != 0 {
		s.observeHAReferences(ctx, s.config.HA.Data[node].Pool, refs, receipts)
	}
	return receipts
}

// All local HA resources share a pool. Take one read-only observation under
// a single budget. Contention or a failed report is not proof of corruption.
func (s *Server) observeHAReferences(ctx context.Context, pool string, ids []string, receipts map[string]HAReceipt) {
	ctx, cancel := context.WithTimeout(haProbeContext(ctx), 2*time.Second)
	defer cancel()
	_ = s.haRecoveryRegistry.withLock(ctx, unix.LOCK_SH|unix.LOCK_NB, true, func(ctx context.Context, p blockPolicy, claims blockClaims) error {
		target, err := p.target(BlockVolume{Storage: pool})
		if err != nil {
			return err
		}
		vg, _, _ := strings.Cut(target, "/")
		volumes, err := haVGInventory(ctx, vg, "")
		if err != nil {
			return err
		}
		maps, err := haMapperReport(ctx)
		if err != nil {
			return err
		}
		for _, id := range ids {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			dir := filepath.Join(s.haRoot(), id)
			r, err := readHARecord(dir)
			if err != nil {
				continue
			}
			ref, err := s.readHAReference(dir, r)
			if err == nil && ref != nil && !ref.Removing {
				var disks []haCaptureDisk
				disks, err = ref.Backup.bindReplicas(s.haRecoveryRegistry.dir, p, claims, pool, r.LVs)
				if err == nil {
					err = ref.Backup.inspectSnapshotReport(ctx, disks, claims, ref, "", volumes, maps)
				}
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			obs := receipts[id]
			obs.ReferenceUnknown = false
			obs.BackupBlocked = err != nil || ref != nil && ref.Removing
			obs.BackupCleanup = obs.BackupBlocked
			receipts[id] = obs
		}
		return nil
	})
}

func haCapacity(ctx context.Context, target string) (int64, int64, error) {
	vg, _, thin := strings.Cut(target, "/")
	extent, free, err := vgCapacity(ctx, vg)
	if err != nil {
		return 0, 0, err
	}
	if thin {
		available, chunk, err := (blockClaim{Target: target}).thinCapacity(ctx)
		if err != nil {
			return 0, 0, err
		}
		// Each allocation must cover whole extents and whole thin chunks.
		gcd, rem := extent, chunk
		for rem != 0 {
			gcd, rem = rem, gcd%rem
		}
		if extent/gcd > math.MaxInt64/chunk {
			return 0, 0, errors.New("invalid thin allocation unit")
		}
		unit := extent / gcd * chunk
		return available / unit * unit, unit, nil
	}
	if free > math.MaxInt64/extent {
		return 0, 0, errors.New("invalid VG capacity")
	}
	return free * extent, extent, nil
}

func loadedHAVersion() (string, error) {
	version, err := os.ReadFile("/sys/module/drbd/version")
	if err != nil {
		return "", err
	}
	v := strings.TrimSpace(string(version))
	if !ValidHAVersion(v) {
		return "", errors.New("HA requires DRBD 9 starting at 9.2.21")
	}
	return v, nil
}

// ReadHAInventory observes an already loaded DRBD module and local sockets.
// A diskless witness needs neither a runner nor a pool; FreeBytes stays zero.
func ReadHAInventory(ctx context.Context) (HAInventory, error) {
	v, err := loadedHAVersion()
	if err != nil {
		return HAInventory{}, err
	}
	out, err := exec.CommandContext(ctx, "drbdsetup", "events2", "--now", "--statistics").Output()
	if err != nil {
		return HAInventory{}, fmt.Errorf("drbdsetup events2: %w", err)
	}
	inv, err := parseDRBDEvents(string(out))
	if err != nil {
		return HAInventory{}, err
	}
	inv.Version = v
	for _, path := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		f, err := os.Open(path)
		if err != nil {
			if canSkipTCP6(path, err, unix.Socket) {
				continue
			}
			return HAInventory{}, err
		}
		err = inv.addTCPPorts(f)
		f.Close()
		if err != nil {
			return HAInventory{}, fmt.Errorf("%s: %w", path, err)
		}
	}
	slices.Sort(inv.UsedPorts)
	inv.UsedPorts = slices.Compact(inv.UsedPorts)
	return inv, nil
}

// A missing proc entry alone does not prove IPv6 is unavailable.
func canSkipTCP6(path string, openErr error, socket func(int, int, int) (int, error)) bool {
	if path != "/proc/net/tcp6" || !errors.Is(openErr, os.ErrNotExist) {
		return false
	}
	fd, err := socket(unix.AF_INET6, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, unix.IPPROTO_TCP)
	if err == nil {
		unix.Close(fd)
	}
	return errors.Is(err, unix.EAFNOSUPPORT)
}

func (inv *HAInventory) addTCPPorts(r io.Reader) error {
	s := bufio.NewScanner(r)
	if !s.Scan() {
		return errors.New("missing TCP header")
	}
	header := strings.Fields(s.Text())
	if len(header) < 12 || header[0] != "sl" || header[1] != "local_address" || header[11] != "inode" {
		return errors.New("invalid TCP header")
	}
	for s.Scan() {
		fields := strings.Fields(s.Text())
		if len(fields) < 10 {
			return errors.New("incomplete TCP row")
		}
		addr, raw, _ := strings.Cut(fields[1], ":")
		port, err := strconv.ParseUint(raw, 16, 16)
		if err != nil || len(raw) != 4 || port == 0 || len(addr) != 8 && len(addr) != 32 {
			return errors.New("invalid TCP port")
		}
		inv.UsedPorts = append(inv.UsedPorts, int(port))
	}
	return s.Err()
}

func drbdEndpoint(raw string) (netip.AddrPort, error) {
	family, address, _ := strings.Cut(raw, ":")
	ap, err := netip.ParseAddrPort(address)
	if err != nil || ap.Port() == 0 || ap.Addr().Zone() != "" || !(family == "ipv4" && ap.Addr().Is4() || family == "ipv6" && ap.Addr().Is6()) {
		return netip.AddrPort{}, errors.New("invalid DRBD address")
	}
	return ap, nil
}

// events2 emits a resource before its children and a final 'exists -' even
// when no resources exist. Never turn a partial dump into free identifiers.
func parseDRBDEvents(out string) (HAInventory, error) {
	inv := HAInventory{UsedMinors: []int{}, UsedPorts: []int{}, Resources: []HAResource{}}
	resources := make(map[string]int)
	volumes := make(map[string]map[int]int)
	minors := make(map[int]bool)
	complete := false
	for line := range strings.Lines(out) {
		line = strings.TrimSuffix(line, "\n")
		if complete {
			return HAInventory{}, errors.New("unexpected data after DRBD snapshot")
		}
		if line == "exists -" {
			complete = true
			continue
		}
		tokens := strings.Fields(line)
		if len(tokens) < 3 || tokens[0] != "exists" {
			return HAInventory{}, errors.New("invalid DRBD event")
		}
		fields := make(map[string]string)
		for _, token := range tokens[2:] {
			key, value, ok := strings.Cut(token, ":")
			if _, duplicate := fields[key]; !ok || key == "" || duplicate {
				return HAInventory{}, errors.New("invalid DRBD field")
			}
			fields[key] = value
		}
		name, kind := fields["name"], tokens[1]
		i, exists := resources[name]
		if kind == "resource" {
			if name == "" || exists || fields["role"] != "Primary" && fields["role"] != "Secondary" || fields["suspended"] == "" {
				return HAInventory{}, errors.New("invalid or duplicate DRBD resource")
			}
			resources[name] = len(inv.Resources)
			volumes[name] = make(map[int]int)
			inv.Resources = append(inv.Resources, HAResource{
				Name: name, Role: fields["role"], Suspended: fields["suspended"],
				Connections: map[int]string{}, PeerRoles: map[int]string{}, Paths: map[int][]HAPath{}, Volumes: []HAVolume{},
			})
			continue
		}
		if !exists {
			return HAInventory{}, errors.New("missing DRBD resource")
		}
		r := &inv.Resources[i]
		var peer, number int
		if kind != "device" {
			id, err := strconv.ParseUint(fields["peer-node-id"], 10, 5)
			peer = int(id)
			if err != nil || (r.Connections[peer] == "") != (kind == "connection") {
				return HAInventory{}, errors.New("invalid or duplicate DRBD peer")
			}
		}
		if kind == "device" || kind == "peer-device" {
			n, err := strconv.ParseUint(fields["volume"], 10, 16)
			number = int(n)
			if _, ok := volumes[name][number]; err != nil || ok == (kind == "device") {
				return HAInventory{}, errors.New("invalid or duplicate DRBD volume")
			}
		}
		switch kind {
		case "connection":
			if fields["connection"] == "" {
				return HAInventory{}, errors.New("missing DRBD connection state")
			}
			r.Connections[peer] = fields["connection"]
			if role := fields["role"]; role != "" {
				r.PeerRoles[peer] = role
			}
		case "device":
			minor, err := strconv.ParseUint(fields["minor"], 10, 20)
			if err != nil || minors[int(minor)] || fields["disk"] == "" || fields["quorum"] != "yes" && fields["quorum"] != "no" {
				return HAInventory{}, errors.New("invalid DRBD device")
			}
			minors[int(minor)] = true
			inv.UsedMinors = append(inv.UsedMinors, int(minor))
			volumes[name][number] = len(r.Volumes)
			r.Volumes = append(r.Volumes, HAVolume{Number: number, Minor: int(minor), Disk: fields["disk"], Quorum: fields["quorum"], Peers: map[int]HAPeerVolume{}})
		case "peer-device":
			v := &r.Volumes[volumes[name][number]]
			if _, ok := v.Peers[peer]; ok || fields["peer-disk"] == "" || fields["replication"] == "" {
				return HAInventory{}, errors.New("invalid DRBD peer device")
			}
			v.Peers[peer] = HAPeerVolume{Disk: fields["peer-disk"], Replication: fields["replication"]}
			if kib, err := strconv.ParseUint(fields["out-of-sync"], 10, 64); err == nil {
				if v.OutOfSyncKiB == nil {
					v.OutOfSyncKiB = make(map[int]uint64)
				}
				v.OutOfSyncKiB[peer] = kib
			}
		case "path":
			local, err := drbdEndpoint(fields["local"])
			if err != nil {
				return HAInventory{}, err
			}
			remote, err := drbdEndpoint(fields["peer"])
			if err != nil {
				return HAInventory{}, err
			}
			r.Paths[peer] = append(r.Paths[peer], HAPath{Local: local.Addr().Unmap().String(), Peer: remote.Addr().Unmap().String()})
			inv.UsedPorts = append(inv.UsedPorts, int(local.Port()))
		default:
			return HAInventory{}, errors.New("unknown DRBD event type")
		}
	}
	if !complete {
		return HAInventory{}, errors.New("incomplete DRBD snapshot")
	}
	for _, r := range inv.Resources {
		if len(r.Paths) != len(r.Connections) {
			return HAInventory{}, errors.New("incomplete DRBD connection paths")
		}
		for _, v := range r.Volumes {
			if len(v.Peers) != len(r.Connections) {
				return HAInventory{}, errors.New("incomplete DRBD peer devices")
			}
		}
		slices.SortFunc(r.Volumes, func(a, b HAVolume) int { return a.Number - b.Number })
	}
	slices.Sort(inv.UsedMinors)
	return inv, nil
}
