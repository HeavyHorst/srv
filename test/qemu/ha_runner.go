//go:build srv_qemu_ha_runner && linux

package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"srv/internal/config"
	"srv/internal/storage"
	"srv/internal/vmrunner"

	"golang.org/x/sys/unix"
)

const instances = "/disk/instances"

func must(err error) {
	if err != nil {
		log.Fatal(err)
	}
}

func beginStep(label string) func() {
	fmt.Println("HA-TIME begin", label)
	started := time.Now()
	return func() { fmt.Println("HA-TIME end", label, time.Since(started)) }
}

// The source guest has one private NIC, an LVM PV and a Btrfs disk.
// These are guest device counters, not logical bytes scanned by srv.
type offlineSample struct {
	at                time.Time
	tx, read, written uint64
}

func sampleOffline() offlineSample {
	data, err := os.ReadFile("/sys/class/net/eth0/statistics/tx_bytes")
	must(err)
	tx, err := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 64)
	must(err)
	s := offlineSample{tx: tx}
	for _, dev := range []string{"vda", "vdb"} {
		data, err := os.ReadFile("/sys/block/" + dev + "/stat")
		must(err)
		fields := strings.Fields(string(data))
		read, err := strconv.ParseUint(fields[2], 10, 64)
		must(err)
		written, err := strconv.ParseUint(fields[6], 10, 64)
		must(err)
		s.read += read * 512
		s.written += written * 512
	}
	s.at = time.Now()
	return s
}

func post(handler http.Handler, path string, req any, status int, reason string) []byte {
	body, err := json.Marshal(req)
	must(err)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	q, _ := req.(vmrunner.HARequest)
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, path, bytes.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	end := beginStep(strings.TrimSpace(path + " " + q.Action))
	handler.ServeHTTP(w, r)
	end()
	if w.Code != status || !strings.Contains(w.Body.String(), reason) {
		log.Fatalf("%s %s: expected HTTP %d %q, got %d: %s", path, q.Action, status, reason, w.Code, w.Body.String())
	}
	return w.Body.Bytes()
}

const applyPath = "/vm/ha-apply-v1"
const disableID = "efb6b6d8-3dca-4a1c-8fc4-ea61c4e80c29"

func startRequest(q vmrunner.HARequest) vmrunner.StartRequest {
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	must(err)
	id, err := os.ReadFile("/proc/sys/kernel/random/uuid")
	must(err)
	return vmrunner.StartRequest{
		Kind: "vm", Name: q.Name, InstanceID: q.InstanceID, HostBootID: strings.TrimSpace(string(boot)),
		RequestID: strings.TrimSpace(string(id)), Volumes: []string{"data", "thin"},
		TapDevice: "tap-demo", GuestMAC: "02:00:00:00:01:02", GuestAddr: "10.0.0.2/30", GatewayAddr: "10.0.0.1",
		VCPUCount: 1, MemoryMiB: 128, Bootstrap: vmrunner.Bootstrap{Hostname: q.Name}, ShutdownTimeoutSeconds: 1,
		KernelArgs: "console=ttyS0 reboot=k panic=1 quiet root=/dev/vda rw init=/init drbd.layout=runner",
	}
}

func staleStart(handler http.Handler, q vmrunner.HARequest) {
	// A restored database may describe another incarnation under the same name.
	req := startRequest(q)
	req.InstanceID = "935cdc15-3557-42b9-a02b-7ae97108500f"
	post(handler, "/vm/start-managed-v1", req, 500, "HA start fence blocks local VM start")
}

func rejectHAStart(handler http.Handler, q vmrunner.HARequest) {
	req := startRequest(q)
	req.HAResource, req.HAGeneration = q.Set.ResourceID, q.Generation
	var response vmrunner.StartResponse
	must(json.Unmarshal(post(handler, "/vm/start-ha-v1", req, 200, ""), &response))
	if response.Outcome != vmrunner.StartAbsent || !strings.Contains(response.Reason, "HA ownership not confirmed") {
		log.Fatalf("expected HA start fence at generation %d: %+v", q.Generation, response)
	}
}

func livePreflight(handler http.Handler, q vmrunner.HARequest, req vmrunner.StartRequest, pid int) vmrunner.HARequest {
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	must(err)
	// Field 22, after the parenthesized command (which can contain spaces).
	fields := strings.Fields(string(stat[bytes.LastIndexByte(stat, ')')+1:]))
	if len(fields) < 20 {
		log.Fatalf("short process stat for PID %d", pid)
	}
	ticks, err := strconv.ParseUint(fields[19], 10, 64)
	must(err)
	live := vmrunner.HALiveOwner{RequestID: req.RequestID, BootID: req.HostBootID, PID: pid, Ticks: ticks}
	previous := q.OperationID
	q.Rejoin = &vmrunner.HARejoin{Version: 1, Previous: previous, Resources: []string{q.Set.ResourceID}, Live: &live}
	disconnected := q.TakeoverBoot != ""
	q.Action, q.OperationID, q.TakeoverBoot = "rejoin-preflight", startRequest(q).RequestID, ""
	if !disconnected {
		post(handler, applyPath, q, 409, "DRBD takeover requires a disconnected former owner")
		return q
	}

	// Change one fact at a time on a request that must otherwise succeed.
	var result vmrunner.HAResult
	must(json.Unmarshal(post(handler, applyPath, q, 200, ""), &result))
	if result.Step != "eligible" || result.BootID != live.BootID || len(result.Lineage) != len(q.Disks) || result.Grant != nil {
		log.Fatalf("unexpected live preflight: %+v", result)
	}
	for i, g := range result.Lineage {
		if g.ResourceID != q.Set.ResourceID || g.Node != q.Set.Source || g.Role != "Primary" || g.Volume != i || g.OutOfSync == 0 || g.Digest != "" {
			log.Fatalf("unexpected live owner lineage for volume %d: %+v", i, g)
		}
	}
	q.Rejoin.Version = 0
	post(handler, applyPath, q, 409, "unexpected rejoin protocol or boot")
	q.Rejoin.Live = nil
	post(handler, applyPath, q, 409, "another attempt occupies name")
	q.Rejoin.Version, q.Rejoin.ExpectedBoot = 1, result.BootID
	for _, change := range []func(*vmrunner.HALiveOwner){
		func(l *vmrunner.HALiveOwner) { l.RequestID = q.OperationID },
		func(l *vmrunner.HALiveOwner) { l.BootID = q.OperationID },
		func(l *vmrunner.HALiveOwner) { l.PID = os.Getpid() },
		func(l *vmrunner.HALiveOwner) { l.Ticks++ },
	} {
		wrong := live
		change(&wrong)
		q.Rejoin.Live = &wrong
		post(handler, applyPath, q, 409, "live HA start receipt mismatch")
	}
	q.Rejoin.Live = &live
	q.Rejoin.Previous = q.Set.RequestID
	post(handler, applyPath, q, 409, "wrong rejoin predecessor or boot")
	q.Rejoin.Previous = previous
	minors := q.Set.Nodes[q.Set.Source].Minors
	minors[0], minors[1] = minors[1], minors[0]
	post(handler, applyPath, q, 409, "")
	minors[0], minors[1] = minors[1], minors[0]
	paths := []string{"/dev/vg/srv-ha-" + q.Set.ResourceID + "-0"}
	for _, minor := range minors { // includes the detached disk
		paths = append(paths, fmt.Sprintf("/dev/drbd%d", minor))
	}
	for _, path := range paths {
		foreign, err := os.Open(path)
		must(err)
		post(handler, applyPath, q, 409, fmt.Sprintf("block device is in use by pid %d", os.Getpid()))
		must(foreign.Close())
	}
	// A mount holds a block claim even after the mounting process exits.
	// Restore the full detached payload afterwards to make a sizable delta.
	detached := fmt.Sprintf("/dev/drbd%d", minors[3])
	saved, err := os.ReadFile(detached)
	must(err)
	must(exec.Command("/sbin/modprobe", "ext4").Run())
	must(exec.Command("/sbin/mkfs.ext4", "-q", "-F", detached).Run())
	must(os.Mkdir("/claim", 0700))
	must(unix.Mount(detached, "/claim", "ext4", 0, ""))
	post(handler, applyPath, q, 409, "live DRBD claim")
	must(unix.Unmount("/claim", 0))
	f, err := os.OpenFile(detached, os.O_WRONLY, 0)
	must(err)
	_, err = f.Write(saved)
	must(err)
	must(f.Sync())
	must(f.Close())
	post(handler, applyPath, q, 200, `"step":"eligible"`)
	fmt.Println("SRV-LIVE owner proof accepted; rejected wrong identity, receipt, minors, foreign openers and mount")
	return q
}

func drbd(q vmrunner.HARequest, action string, args ...string) {
	args = append([]string{action, "srv-" + q.Set.ResourceID}, args...)
	if out, err := exec.Command("/sbin/drbdsetup", args...).CombinedOutput(); err != nil {
		log.Fatalf("drbdsetup %v: %v: %s", args, err, out)
	}
}

func resumeDuringSync(handler http.Handler, q vmrunner.HARequest) string {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	syncing := func() bool {
		inv, err := vmrunner.ReadHAInventory(ctx)
		must(err)
		return inv.Resources[0].Volumes[3].Peers[0].Replication == "SyncSource"
	}
	for !syncing() {
		time.Sleep(50 * time.Millisecond)
	}
	path := filepath.Join(instances, q.Name, "serial.log")
	before, err := os.Stat(path)
	must(err)
	q.Action = "rejoin-resume"
	post(handler, applyPath, q, 200, `"step":"isolated"`)
	ack := regexp.MustCompile(`(?m)^VM-ACK ([a-f0-9-]{36}:[1-9][0-9]*)\r?\n`)
	for {
		serial, err := os.ReadFile(path)
		must(err)
		if !syncing() {
			log.Fatal("guest ACK or resume missed SyncSource")
		}
		if match := ack.FindSubmatch(serial[before.Size():]); match != nil {
			return string(match[1])
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// The driver supplies the ACK only after B stopped Firecracker and demoted.
func verifyLive(q vmrunner.HARequest, ack string) {
	token, raw, _ := strings.Cut(ack, ":")
	last, err := strconv.Atoi(raw)
	must(err)
	drbd(q, "primary")
	minors := q.Set.Nodes[0].Minors
	must(exec.Command("/sbin/modprobe", "ext4").Run())
	must(os.Mkdir("/verify", 0700))
	must(unix.Mount(fmt.Sprintf("/dev/drbd%d", minors[0]), "/verify", "ext4", unix.MS_RDONLY, ""))
	root, err := os.ReadFile("/verify/live-sequence")
	must(err)
	must(unix.Unmount("/verify", 0))
	data, err := os.ReadFile(fmt.Sprintf("/dev/drbd%d", minors[1]))
	must(err)
	for i := 1; i <= last; i++ {
		marker := []byte(fmt.Sprintf("%s:%d\n", token, i))
		if !bytes.HasPrefix(root, marker) || !bytes.HasPrefix(data[i*4096:], marker) {
			log.Fatalf("missing acknowledged marker on A: %s", marker)
		}
		root = root[len(marker):]
	}
	drbd(q, "secondary")
	fmt.Println("SRV-VERIFIED", ack)
}

// The host driver relays the live attempt, observations, grant and guest ACK.
// Each runner keeps its own placement, predecessor and local disk claims.
func liveSteps(input *bufio.Scanner, node string, handler http.Handler, cfg vmrunner.ServerConfig, q vmrunner.HARequest) {
	if node == "b" {
		live, err := json.Marshal(q.Rejoin.Live)
		must(err)
		fmt.Println("SRV-ATTEMPT", q.OperationID, string(live))
	} else {
		if !input.Scan() {
			log.Fatal("missing live attempt")
		}
		id, raw, _ := strings.Cut(input.Text(), " ")
		q.Rejoin = &vmrunner.HARejoin{Version: 1, Previous: q.OperationID, Resources: []string{q.Set.ResourceID}}
		must(json.Unmarshal([]byte(raw), &q.Rejoin.Live))
		q.OperationID, q.Set.Source = id, 1
		q.Generation++
	}
	for input.Scan() {
		action, raw, _ := strings.Cut(input.Text(), " ")
		if action == "sync" {
			fmt.Println("SRV-STEP b isolated", resumeDuringSync(handler, q))
			continue
		}
		q.Action = "rejoin-" + action
		q.Rejoin.Owner, q.Rejoin.Returning, q.Rejoin.Grant = nil, nil, nil
		if raw != "" {
			switch action {
			case "sample":
				q.Action = "rejoin-link"
				must(json.Unmarshal([]byte(raw), &q.Rejoin.Owner))
			case "connect":
				q.Action = "rejoin-link"
				must(json.Unmarshal([]byte(raw), &q.Rejoin.Grant))
			default:
				must(json.Unmarshal([]byte(raw), &q.Rejoin.Returning))
			}
		}
		var result vmrunner.HAResult
		if node == "a" {
			client := vmrunner.NewClient("/run/return.sock")
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			reject := func(bad vmrunner.HARejoin, reason string) {
				wrong := q
				wrong.Rejoin = &bad
				if _, err := client.ApplyHA(ctx, wrong); err == nil || !strings.Contains(err.Error(), reason) {
					log.Fatalf("expected %q, got %v", reason, err)
				}
			}
			if action == "sample" {
				reject(*q.Rejoin, "invalid live rejoin grant")
				cancel()
				fmt.Println("SRV-STEP a rejected sample")
				continue
			}
			if action == "connect" {
				bad := *q.Rejoin
				bad.ExpectedBoot = ""
				reject(bad, "unexpected rejoin protocol or boot")
				bad.ExpectedBoot = q.Rejoin.Live.BootID
				reject(bad, "unexpected rejoin protocol or boot")
				bad = *q.Rejoin
				grant := *bad.Grant
				bad.Grant = &grant
				grant.OperationID = disableID
				reject(bad, "invalid live rejoin grant")
				grant.OperationID = q.OperationID
				grant.Lineage = slices.Clone(grant.Lineage)
				grant.Lineage[3].OutOfSync = 0
				reject(bad, "needs_stopped_rejoin")
				bad = *q.Rejoin
				bad.Live = nil
				reject(bad, "unexpected rejoin protocol or boot")
				inv, err := vmrunner.ReadHAInventory(ctx)
				must(err)
				if len(inv.Resources) != 1 || inv.Resources[0].Connections[1] != "StandAlone" || inv.Resources[0].Connections[2] != "StandAlone" {
					log.Fatal("rejected connect opened a DRBD path")
				}
				drbd(q, "peer-device-options", "1", "3", "--c-plan-ahead=0", "--resync-rate=1M")
				_, err = client.ApplyHA(ctx, q) // lose the reply and replay below
				must(err)
			}
			for {
				var err error
				result, err = client.ApplyHA(ctx, q)
				must(err)
				if action != "finish" || result.Step != "connecting" {
					break
				}
				time.Sleep(250 * time.Millisecond)
			}
			if action == "finish" {
				var err error
				result, err = client.ApplyHA(ctx, q)
				must(err)
			}
			cancel()
		} else {
			must(json.Unmarshal(post(handler, applyPath, q, 200, ""), &result))
			if node == "b" && action == "isolate" {
				dir := filepath.Join(cfg.JailerBaseDir, ".ha-v1", q.Set.ResourceID)
				must(os.Link(filepath.Join(dir, "record.json"), filepath.Join(dir, "isolated.json")))
				handler = vmrunner.NewServer(nil, cfg).Handler()
				wrong := q
				wrong.Action, wrong.OperationID, wrong.Rejoin = "release", disableID, nil
				post(handler, applyPath, wrong, 409, "live rejoin in progress")
				wrong = q
				wrong.Action, wrong.OperationID = "rejoin-resume", disableID
				post(handler, applyPath, wrong, 409, "wrong rejoin predecessor or boot")
				wrong.OperationID = q.OperationID
				wrong.Rejoin = &vmrunner.HARejoin{Previous: q.Rejoin.Previous, Resources: q.Rejoin.Resources}
				post(handler, applyPath, wrong, 409, "another attempt occupies name")
			}
			if action == "finish" {
				post(handler, applyPath, q, 200, `"step":"`+result.Step+`"`)
			}
		}
		if action == "preflight" && q.Rejoin.ExpectedBoot == "" {
			if result.BootID == "" {
				log.Fatal("missing local rejoin boot")
			}
			q.Rejoin.ExpectedBoot = result.BootID
		}
		var proof any = result.Lineage
		if node == "b" && action == "isolate" {
			if result.Grant == nil || len(result.Grant.Lineage) != len(q.Disks) || result.Lineage != nil {
				log.Fatalf("unexpected isolation grant: %+v", result)
			}
			proof = result.Grant
		} else if node == "b" && action == "preflight" && (len(result.Lineage) != len(q.Disks) || result.Grant != nil) {
			log.Fatalf("unexpected preflight observation: %+v", result)
		}
		data, err := json.Marshal(proof)
		must(err)
		fmt.Println("SRV-STEP", node, result.Step, string(data))
		if action == "finish" {
			if node != "b" && !input.Scan() {
				log.Fatal("peer left before owner confirmation")
			}
			if node == "a" {
				verifyLive(q, input.Text())
			}
			return
		}
	}
	log.Fatal("live test interrupted")
}

func bootGuest(handler http.Handler, cfg vmrunner.ServerConfig, q vmrunner.HARequest, previous string, input *bufio.Scanner) string {
	req := startRequest(q)
	req.HAResource, req.HAGeneration = q.Set.ResourceID, q.Generation
	if q.TakeoverBoot != "" {
		req.KernelArgs += " drbd.live=1"
	}
	if previous != "" {
		req.KernelArgs += " drbd.previous=" + previous
	}
	// Serial logs are append-only, including across host reboots.
	path := filepath.Join(instances, q.Name, "serial.log")
	var offset int64
	if info, err := os.Stat(path); err == nil {
		offset = info.Size()
	} else if !os.IsNotExist(err) {
		must(err)
	}
	var result vmrunner.StartResponse
	must(json.Unmarshal(post(handler, "/vm/start-ha-v1", req, 200, ""), &result))
	if result.Outcome != vmrunner.StartRunning || result.PID <= 0 {
		log.Fatalf("HA start failed: %+v", result)
	}
	marker := regexp.MustCompile(`(?m)^VM-WRITE ([a-f0-9-]{36})\r?$`)
	deadline := time.Now().Add(30 * time.Second)
	for {
		serial, err := os.ReadFile(path)
		must(err)
		if match := marker.FindSubmatch(serial[offset:]); match != nil {
			proof := livePreflight(handler, q, req, result.PID)
			if q.TakeoverBoot == "" {
				q.Action, q.OperationID = "restore", disableID
				post(handler, applyPath, q, 409, "another attempt occupies name")
			} else {
				liveSteps(input, "b", handler, cfg, proof)
			}
			post(handler, "/vm/stop", vmrunner.StopRequest{Name: q.Name, InstanceID: q.InstanceID,
				RequestID: req.RequestID, HostBootID: req.HostBootID, PID: result.PID}, 204, "")
			if q.TakeoverBoot != "" {
				post(handler, applyPath, proof, 409, "live HA start receipt mismatch")
				// Replay the reservation after guest exit. With no active PID
				// left, only the durable runner fence can reject the old owner.
				dir := filepath.Join(cfg.JailerBaseDir, ".ha-v1", q.Set.ResourceID)
				record := filepath.Join(dir, "record.json")
				completed := filepath.Join(dir, "completed.json")
				must(os.Rename(record, completed))
				must(os.Rename(filepath.Join(dir, "isolated.json"), record))
				rejectHAStart(vmrunner.NewServer(nil, cfg).Handler(), q)
				must(os.Rename(completed, record))
			}
			return string(match[1])
		}
		if time.Now().After(deadline) {
			log.Fatal("no guest write acknowledgement")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// Give purge an impostor with the right path, size and ownership tags. Even
// the other replicas must survive: the complete set is verified up front.
func swappedLV(handler http.Handler, q vmrunner.HARequest) {
	lvm := func(args ...string) string {
		out, err := exec.Command("/sbin/lvm", args...).CombinedOutput()
		if err != nil {
			log.Fatalf("lvm %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	name := "srv-ha-" + q.Set.ResourceID + "-3"
	size := lvm("lvs", "--noheadings", "--units", "b", "--nosuffix", "-o", "lv_size", "vg/"+name)
	lvm("lvrename", "vg", name, "original")
	lvm("lvcreate", "-y", "-L", size+"B", "-n", name, "--addtag", "srv.ha-"+q.Set.ResourceID+"-3", "--addtag", "srv.request."+q.Set.RequestID, "vg")
	list := func() string { return lvm("lvs", "--noheadings", "-o", "lv_name,lv_uuid,lv_tags", "vg") }
	before := list()
	post(handler, applyPath, q, 409, "HA LV UUID changed")
	if list() != before {
		log.Fatal("LV set changed during rejected purge")
	}
	lvm("lvrename", "vg", name, "foreign")
	lvm("lvrename", "vg", "original", name)
	fmt.Println("SRV-REJECT swapped LV preserved")
}

// Interrupt restore after one diskhash block, without editing the journal.
// A newly constructed runner must not continue or release either start path.
func partialRestore(cfg vmrunner.ServerConfig, q vmrunner.HARequest) {
	path := filepath.Join(instances, q.Name, "disk/rootfs.img")
	want := bytes.Repeat([]byte{0xa5}, int(q.Set.Sizes[0]))
	must(os.WriteFile(path, want, 0600))
	q.Action, q.OperationID = "restore", disableID
	record := filepath.Join(cfg.JailerBaseDir, ".ha-v1", q.Set.ResourceID, "record.json")
	owner, err := os.ReadFile(record)
	must(err)
	id, err := storage.DiskSpaceID(path)
	must(err)
	free, err := storage.AvailableDiskSpace(path)
	must(err)
	holds := storage.DiskReservationPath(filepath.Dir(instances))
	data, err := json.Marshal(storage.DiskReservations{"other": {id: free}})
	must(err)
	f, err := os.OpenFile(holds, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	must(err)
	_, err = f.Write(data)
	must(err)
	must(f.Close())
	var rejected vmrunner.HAResult
	must(json.Unmarshal(post(vmrunner.NewServer(nil, cfg).Handler(), applyPath, q, 200, ""), &rejected))
	after, err := os.ReadFile(record)
	must(err)
	if rejected.Step != "restore-rejected" || rejected.Previous != q.Set.RequestID || rejected.RestoreID != disableID ||
		!reflect.DeepEqual(rejected.Set, q.Set) || !strings.Contains(rejected.Rejection, "insufficient available disk space") || !bytes.Equal(owner, after) {
		log.Fatalf("unsafe restore rejection: %+v", rejected)
	}
	must(os.Remove(holds))
	const cut = 4 << 20
	primary, err := os.ReadFile(fmt.Sprintf("/dev/drbd%d", q.Set.Nodes[q.Set.Source].Minors[0]))
	must(err)
	copy(want[:cut], primary[:cut])
	var limit unix.Rlimit
	must(unix.Getrlimit(unix.RLIMIT_FSIZE, &limit))
	signal.Ignore(unix.SIGXFSZ)
	must(unix.Setrlimit(unix.RLIMIT_FSIZE, &unix.Rlimit{Cur: cut, Max: limit.Max}))
	post(vmrunner.NewServer(nil, cfg).Handler(), applyPath, q, 409, "file too large")
	must(unix.Setrlimit(unix.RLIMIT_FSIZE, &limit))
	signal.Reset(unix.SIGXFSZ)
	for range 2 {
		handler := vmrunner.NewServer(nil, cfg).Handler()
		for _, action := range []string{"restore", "demote", "down", "retire", "purge"} {
			q.Action = action
			post(handler, applyPath, q, 409, "unfinished HA action requires recovery")
		}
		staleStart(handler, q)
		rejectHAStart(handler, q)
		got, err := os.ReadFile(path)
		must(err)
		if !bytes.Equal(got, want) {
			log.Fatal("expected exactly one restored block")
		}
	}
	inv, err := vmrunner.ReadHAInventory(context.Background())
	must(err)
	if len(inv.Resources) != 1 || inv.Resources[0].Role != "Primary" {
		log.Fatal("lost primary after partial restore")
	}
}

var capacityChange = regexp.MustCompile(`drbd([0-9]+): detected capacity change from ([0-9]+) to ([0-9]+)\b`)
var resizeEvent = regexp.MustCompile(`(?i)drbd.*(online grow|resize|new u_size 0 sectors\b|peer sets u_size to 0 sectors \(old: [1-9])`)

func unexpectedResize(line string, minors []int, sizes []int64) bool {
	if !strings.Contains(line, "capacity change") {
		return resizeEvent.MatchString(line)
	}
	m := capacityChange.FindStringSubmatch(line)
	if m == nil {
		return strings.Contains(line, "drbd")
	}
	for i, minor := range minors {
		if m[1] == strconv.Itoa(minor) {
			return m[2] != "0" || m[3] != strconv.FormatInt(sizes[i]/512, 10)
		}
	}
	return true
}

// A final sysfs read alone misses a grow to the backing LV followed by a
// shrink to the configured size. Drain each guest's kernel log from reserve
// through sync, failing even on a ring buffer overrun (EPIPE).
func checkInitLog(fd int, set vmrunner.HASet, index int) {
	var buf [16384]byte
	for {
		n, err := unix.Read(fd, buf[:])
		if err == unix.EAGAIN {
			return
		}
		must(err)
		if bytes.Contains(buf[:n], []byte("error receiving P_RS_")) {
			log.Fatalf("DRBD resync error: %s", buf[:n])
		}
		if unexpectedResize(string(buf[:n]), set.Nodes[index].Minors, set.Sizes) {
			log.Fatalf("transient DRBD resize: %s", buf[:n])
		}
	}
}

func checkFresh(q vmrunner.HARequest, index int) []string {
	var generations []string
	for i, minor := range q.Set.Nodes[index].Minors {
		size, err := os.ReadFile(fmt.Sprintf("/sys/dev/block/147:%d/size", minor))
		must(err)
		if strings.TrimSpace(string(size)) != strconv.FormatInt(q.Set.Sizes[i]/512, 10) {
			log.Fatalf("drbd%d: got %s sectors, want %d", minor, bytes.TrimSpace(size), q.Set.Sizes[i]/512)
		}
		if index == 2 { // The diskless witness has no generation metadata.
			continue
		}
		gi, err := exec.Command("/sbin/drbdsetup", "get-gi", "srv-"+q.Set.ResourceID, strconv.Itoa(1-index), strconv.Itoa(i)).Output()
		must(err)
		if !strings.HasPrefix(string(gi), "0000000000000004:0000000000000000:0000000000000000:0000000000000000:") {
			log.Fatalf("drbd%d: not a fresh generation: %s", minor, gi)
		}
		generations = append(generations, string(gi))
	}
	return generations
}

func witnessLoss(handler http.Handler, q vmrunner.HARequest, index int) {
	before := checkFresh(q, index)
	drbd(q, "disconnect", "2")
	checkIsolated := func() {
		inv, err := vmrunner.ReadHAInventory(context.Background())
		must(err)
		if len(inv.Resources) != 1 || inv.Resources[0].Name != "srv-"+q.Set.ResourceID || inv.Resources[0].Role != "Secondary" ||
			inv.Resources[0].Connections[2] != "StandAlone" || inv.Resources[0].Connections[1-index] != "StandAlone" {
			log.Fatalf("expected isolated Secondary: %+v", inv)
		}
		if after := checkFresh(q, index); !slices.Equal(before, after) {
			log.Fatalf("generation changed after witness loss: %q -> %q", before, after)
		}
	}
	checkIsolated()
	q.Action = "link"
	post(handler, applyPath, q, 409, "HA link: unexpected DRBD peer 2 state")
	checkIsolated()
	if index == q.Set.Source {
		q.Action = "bootstrap"
		post(handler, applyPath, q, 409, "unfinished HA action requires recovery")
		checkIsolated()
	}
}

func main() {
	node := os.Args[1]
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	must(err)
	steps := map[string]string{
		"reserve": "reserved", "allocate": "allocated", "configure": "configured", "link": "linked",
		"ready": "ready", "bootstrap": "initialized", "synced": "synced", "copy": "copied", "standby": "standby", "owned": "owned",
		"restore": "restored", "demote": "demoted", "down": "down", "retire": "retired", "purge": "purged",
		"switch-check": "standby", "release": "released", "switch-standby": "standby", "acquire": "owned", "takeover": "owned",
		"recover-up": "recover-up", "recover-check": "recover-check", "recover-owner": "owned", "recover-standby": "standby",
	}
	cmdline, err := os.ReadFile("/proc/cmdline")
	must(err)
	index := slices.Index([]string{"a", "b", "witness"}, node)
	if index < 0 || !slices.Contains(strings.Fields(string(cmdline)), "srv.mode=runner-"+node) {
		log.Fatal("not a disposable runner guest")
	}
	if len(os.Args) > 2 && os.Args[2] == "precopy" && node == "a" && strings.Contains(string(cmdline), "srv.cut=pilot-thin-dense-precopy") {
		copyWorker()
		return
	}
	h := &config.HA{
		ManagementNodeID: "id-manager",
		Data: [2]config.HANode{
			{Name: "a", ReplicationIP: "192.0.2.1", Pool: "fast", Asset: "host-a"},
			{Name: "b", ReplicationIP: "192.0.2.2", Pool: "thin", Asset: "host-b"},
		},
		Witness: config.HANode{Name: "witness", ReplicationIP: "192.0.2.3"},
		PortMin: 7789, PortMax: 7799, MinorMin: 0, MinorMax: 15,
	}
	var pilot *vmrunner.InitPilot
	var trial string
	for _, field := range strings.Fields(string(cmdline)) {
		if strings.HasPrefix(field, "srv.cut=pilot-") {
			trial = strings.TrimPrefix(field, "srv.cut=pilot-")
			if strings.HasPrefix(trial, "thin-") {
				h.Data[0].Pool = "thin"
			}
			if strings.HasPrefix(trial, "thick-") {
				h.Data[1].Pool = "fast"
			}
		}
	}
	cfg := vmrunner.ServerConfig{
		HA: h, HAHost: node, JailerBaseDir: "/jailer", InstancesDir: instances,
		FirecrackerBinary: "/bin/firecracker", JailerBinary: "/bin/jailer", JailerUID: 101, JailerGID: 101, KernelPath: "/vmlinux",
	}
	var root []byte
	var token string
	if _, err := os.Stat("/runner.img"); err == nil && node != "witness" {
		cfg.CgroupRoot = "/runner"
		root, err = os.ReadFile("/runner.img")
		must(err)
	}
	server := vmrunner.NewServer(nil, cfg)
	handler := server.Handler()
	q := vmrunner.HARequest{Generation: 1, Set: vmrunner.HASet{
		ResourceID: "e5a7082a-b73a-45e8-9e92-77052a03aa25",
		RequestID:  "d835ae20-ed0f-43da-9cde-a9519b01c005",
		Source:     0, Topology: h.Digest(), ConfigHash: strings.Repeat("ab", 32),
		Sizes: []int64{16 << 20, 20 << 20, 12 << 20, 8 << 20},
	}}
	q.OperationID = q.Set.RequestID
	const checkpoint = "/disk/request.json"
	input := bufio.NewScanner(os.Stdin)
	live := slices.Contains(strings.Fields(string(cmdline)), "srv.cut=live-owner")
	stress := slices.Contains(strings.Fields(string(cmdline)), "srv.cut=stress")
	var kmsg int
	if stress {
		kmsg, err = unix.Open("/dev/kmsg", unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
		must(err)
		defer unix.Close(kmsg)
	}
	if slices.Contains(strings.Fields(string(cmdline)), "srv.boot=2") || trial != "" && len(os.Args) == 3 && os.Args[2] == "reopen" {
		// Reopen only this host's controller request, never edit runner journals.
		data, err := os.ReadFile(checkpoint)
		must(err)
		must(json.Unmarshal(data, &q))
		if live {
			must(os.WriteFile("/etc/srv/ha-maintenance", nil, 0600))
			go func() { must(vmrunner.NewServer(nil, cfg).ServeUnix(context.Background(), "/run/return.sock", "")) }()
			for {
				if _, err := os.Stat("/run/return.sock"); err == nil {
					break
				}
				time.Sleep(50 * time.Millisecond)
			}
			fmt.Println("SRV-LINK", node)
			liveSteps(input, node, nil, cfg, q)
			return
		}
		if node != "witness" {
			staleStart(handler, q)
			rejectHAStart(handler, q)
			if node == "a" && strings.HasPrefix(trial, "thin-dense-precopy") {
				if trial != "thin-dense-precopycomplete" {
					rejectWrongCut(q)
				}
				must(cleanCut(q))
			}
		}
	} else if node != "witness" {
		q.Name, q.InstanceID = "demo", "edb080b8-c5a0-4716-95e8-f8e9442a32c9"
		for i, id := range []string{vmrunner.RootClaimID(q.InstanceID), "data", "thin", "fast"} {
			block := vmrunner.BlockVolume{SizeBytes: q.Set.Sizes[i]}
			if node == "a" && i >= 2 {
				req := vmrunner.BlockRequest{Action: "create", OperationID: fmt.Sprintf("adbac4ab-741f-4aff-84c8-88f0c203001%d", i), Name: q.Name, ID: id, Storage: id, Image: true, FS: "unknown", SizeBytes: block.SizeBytes}
				must(json.Unmarshal(post(handler, "/vm/block-volume-v1", req, 200, ""), &block))
			}
			q.Disks = append(q.Disks, vmrunner.HADisk{ID: id, Attached: i != 3, Block: block})
		}
		if node == "a" && strings.Contains(trial, "-sparse-") {
			createSparse(q)
		} else if node == "a" && !stress {
			checkImages(q, "create", root, token)
		}
	}
	initial := q
	var writer *copyGuest
	var before, peerStart offlineSample
	fmt.Println("SRV-LINK", node)
	for input.Scan() {
		action, payload, _ := strings.Cut(input.Text(), " ")
		if trial != "" && strings.HasPrefix(action, "pilot-") {
			message := "ok"
			switch action {
			case "pilot-writer":
				writer = startCopyGuest(q)
			case "pilot-precopy":
				message = writer.round(pilot, q, payload)
			case "pilot-reopen":
				cmd := exec.Command("/ha-runner", node, "reopen")
				cmd.Stdin = strings.NewReader("pilot-blocked\npilot-end\n")
				cmd.Stderr = os.Stderr
				must(cmd.Run())
				if writer != nil && writer.vm.ProcessState == nil {
					writer.write()
					writer.stop()
				}
			case "pilot-begin":
				before = sampleOffline()
				if peerStart.at.IsZero() {
					peerStart = before
				}
			case "pilot-peer-total":
				reportPilot(action, peerStart)
			case "pilot-peer-init", "pilot-peer-copy":
				reportPilot(action, before)
				before = offlineSample{}
			default:
				start := sampleOffline()
				message = pilotStep(pilot, handler, q, action, payload, writer)
				reportPilot(action, start)
			}
			fmt.Println("SRV-HA", node, action, message)
			if action == "pilot-end" {
				return
			}
			continue
		}
		if stress && action == "reserve" {
			q = initial
			q.Set.ResourceID, q.Set.RequestID, _ = strings.Cut(payload, " ")
			q.OperationID = q.Set.RequestID
			fmt.Println("SRV-INIT", node, q.Set.ResourceID)
			if node == "a" {
				// The previous round restored a modified primary.
				checkImages(q, "create", root, token)
			}
			_, err := unix.Seek(kmsg, 0, 2)
			must(err)
		}
		if stress && action == "done" && q.Action == "purge" {
			fmt.Println("SRV-HA", node, action, "purged")
			return
		}
		q.Action = action
		switch action {
		case "allocate":
			must(json.Unmarshal([]byte(payload), &q.Set.Nodes))
		case "live-witness":
			liveSteps(input, node, handler, cfg, q)
			return
		case "checkpoint", "save":
			data, err := json.Marshal(q)
			must(err)
			must(os.WriteFile(checkpoint, data, 0600))
			unix.Sync()
			fmt.Println("SRV-HA", node, action, "saved")
			if action == "save" {
				continue
			}
			return
		case "switch-check", "release", "recover-up", "recover-check", "recover-owner", "recover-standby":
			q.OperationID = payload
		case "takeover":
			// The driver has killed and reaped A. Wait for DRBD to notice
			// before submitting the same standby check used by the service.
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			for {
				inv, err := vmrunner.ReadHAInventory(ctx)
				must(err)
				if len(inv.Resources) == 1 && inv.Resources[0].Connections[0] == "Connecting" {
					break
				}
				time.Sleep(200 * time.Millisecond)
			}
			cancel()
			check := q
			check.Action = "takeover-check"
			var standby vmrunner.HAResult
			must(json.Unmarshal(post(handler, applyPath, check, 200, ""), &standby))
			if !standby.OwnerAbsent || standby.BootID == "" {
				log.Fatalf("owner loss not confirmed: %+v", standby)
			}
			q.TakeoverBoot = standby.BootID
			fallthrough
		case "switch-standby", "acquire":
			q.OperationID = payload
			q.Set.Source = 1 - q.Set.Source
			q.Generation++
		}
		switch action {
		case "release", "acquire", "recover-up":
			wrong := q
			wrong.Generation++
			post(handler, applyPath, wrong, 409, "")
		case "witness-loss":
			if node != "witness" {
				witnessLoss(handler, q, index)
			}
			fmt.Println("SRV-HA", node, action, "recovery required")
			return
		case "partial":
			if node == "a" {
				partialRestore(cfg, q)
			}
			fmt.Println("SRV-HA", node, action, "recovery required")
			return
		case "boot", "write":
			if index != q.Set.Source || (action == "boot") != (root != nil) {
				log.Fatalf("unexpected %s on %s", action, node)
			}
			previous, digest, _ := strings.Cut(payload, " ")
			if previous != "" {
				checkImages(q, "received", root, previous)
				if fmt.Sprintf("%x", sha256.Sum256(root)) != digest {
					log.Fatal("replicated root differs from stopped guest")
				}
			}
			if root != nil {
				token = bootGuest(handler, cfg, q, previous, input)
			} else {
				token = startRequest(q).RequestID
				checkImages(q, "write", root, token)
			}
			if token == previous {
				log.Fatal("repeated write token")
			}
			checkImages(q, "stopped", root, token)
			if q.TakeoverBoot != "" {
				drbd(q, "secondary")
			}
			fmt.Printf("SRV-HA %s %s %s %x\n", node, action, token, sha256.Sum256(root))
			continue
		case "restore", "demote", "down", "retire":
			q.OperationID = disableID
		case "purge":
			q.OperationID = "f071a89d-e3ba-458d-8488-fc06dc204e2a"
			if node == "a" && !stress {
				swappedLV(handler, q)
			}
		}
		measure := stress && node == "a"
		if measure && (action == "bootstrap" || action == "copy" || action == "restore" || action == "retire") {
			before = sampleOffline()
		}
		var zero func() time.Duration
		if trial != "" && index != 2 && action == "allocate" {
			before = sampleOffline()
			zero = vmrunner.MeasurePilotZero()
		}
		var result vmrunner.HAResult
		must(json.Unmarshal(post(handler, applyPath, q, 200, ""), &result))
		if zero != nil {
			fmt.Printf("HA-PILOT zero ns=%d\n", zero())
			reportPilot(action, before)
			pilot, err = server.NewInitPilot(context.Background(), q)
			must(err)
		}
		if measure && !before.at.IsZero() && action != "bootstrap" {
			after := sampleOffline()
			var size int64
			for _, n := range q.Set.Sizes {
				size += n
			}
			fmt.Printf("HA-OFFLINE %s %s size=%d ns=%d tx=%d read=%d written=%d\n", q.Set.ResourceID, action, size,
				after.at.Sub(before.at), after.tx-before.tx, after.read-before.read, after.written-before.written)
			before = offlineSample{}
		}
		if action == "reserve" {
			if index != 2 && !result.WitnessFirst {
				log.Fatal("missing witness-first reservation receipt")
			}
			q.Set.Nodes[index] = result.Set.Nodes[index]
		}
		if result.Step == "" || result.Step != steps[action] || result.BootID == "" || result.BootID != strings.TrimSpace(string(boot)) ||
			!reflect.DeepEqual(result.Set, q.Set) || (action == "copy" || action == "restore") && result.Digest == "" {
			log.Fatalf("unexpected %s result: %+v", action, result)
		}
		if stress && (action == "ready" || action == "synced") {
			if action == "ready" {
				checkFresh(q, index)
			}
			checkInitLog(kmsg, q.Set, index)
		}
		message := result.Step
		switch action {
		case "configure":
			if index != 2 {
				inv, err := vmrunner.ReadHAInventory(context.Background())
				must(err)
				if len(inv.Resources) != 1 || inv.Resources[0].Connections[1-index] != "StandAlone" ||
					inv.Resources[0].Connections[2] != "Connected" || len(inv.Resources[0].Volumes) != len(q.Set.Sizes) {
					log.Fatalf("expected witness-only connection before link: %+v", inv)
				}
				for _, v := range inv.Resources[0].Volumes {
					if v.Peers[2].Replication != "Established" {
						log.Fatalf("witness not established before link: %+v", v)
					}
				}
			}
		case "takeover":
			// The guest dirties only the three attached disks. Give the
			// detached replica a real delta too, before starting Firecracker.
			f, err := os.OpenFile(fmt.Sprintf("/dev/drbd%d", q.Set.Nodes[index].Minors[3]), os.O_WRONLY, 0)
			must(err)
			_, err = f.WriteString("detached")
			must(err)
			must(f.Sync())
			must(f.Close())
		case "reserve":
			placement, err := json.Marshal(result.Set.Nodes[index])
			must(err)
			message = string(placement)
		case "bootstrap":
			// A lost reply and stale controller must never force a second bootstrap.
			handler = vmrunner.NewServer(nil, cfg).Handler()
			post(handler, applyPath, q, 409, "invalid HA transition initialized/bootstrap")
		case "standby":
			if node == "b" {
				staleStart(handler, q)
			}
		case "release":
			handler = vmrunner.NewServer(nil, cfg).Handler()
			// A lost reply can be replayed, but never authorize a second operation.
			post(handler, applyPath, q, 200, `"step":"released"`)
			duplicate := q
			duplicate.OperationID = startRequest(q).RequestID
			post(handler, applyPath, duplicate, 409, "invalid HA transition released/release")
			rejectHAStart(handler, q)
		case "switch-standby", "recover-check", "recover-standby":
			if node != "witness" {
				staleStart(handler, q)
				rejectHAStart(handler, q)
			}
		case "acquire", "recover-owner":
			staleStart(handler, q)
			old := q
			old.Generation--
			rejectHAStart(handler, old)
			if node == "a" {
				old.Generation = 1 // A's original start right must stay invalid on return.
				rejectHAStart(handler, old)
			}
		case "owned", "restore":
			end := beginStep(action + " stale-start")
			staleStart(handler, q)
			end()
			checkImages(q, action, root, token)
		case "purge":
			inv, err := vmrunner.ReadHAInventory(context.Background())
			must(err)
			if len(inv.Resources)+len(inv.UsedMinors) != 0 {
				log.Fatalf("DRBD still active: %+v", inv)
			}
		}
		fmt.Println("SRV-HA", node, action, message)
		if action == "purge" && !stress {
			return
		}
	}
	must(input.Err())
	log.Fatal("console closed before purge")
}

// Change the primary after checking the forward copy. An untouched source
// image must not be mistaken for a successful restore.
func checkImages(q vmrunner.HARequest, phase string, root []byte, token string) {
	for i, disk := range q.Disks {
		path := filepath.Join(instances, q.Name, "disk/rootfs.img")
		if i == 1 {
			path = filepath.Join(instances, q.Name, "volumes/data/data.img")
		}
		if disk.Block.Token != "" {
			path = "/dev/vg/srv-" + disk.Block.Token
		}
		want := bytes.Repeat([]byte{byte(1 + i)}, int(q.Set.Sizes[i]))
		if i == 0 && root != nil {
			want = root
		}
		if phase == "create" {
			must(os.MkdirAll(filepath.Dir(path), 0700))
			must(os.WriteFile(path, want, 0600))
			continue
		}
		if phase != "restore" {
			path = fmt.Sprintf("/dev/drbd%d", q.Set.Nodes[q.Set.Source].Minors[i])
		}
		if token != "" && (i != 0 || root == nil) && disk.Attached {
			copy(want, disk.ID+":"+token)
		} else if q.TakeoverBoot != "" && !disk.Attached {
			copy(want, "detached")
		} else if phase != "owned" && root == nil {
			want[0] = 0xff
		}
		if phase == "write" {
			if disk.Attached {
				f, err := os.OpenFile(path, os.O_WRONLY, 0)
				must(err)
				_, err = f.WriteString(disk.ID + ":" + token)
				must(err)
				must(f.Sync())
				must(f.Close())
			}
			continue
		}
		label := fmt.Sprintf("%s %d ", phase, i)
		end := beginStep(label + "read")
		got, err := os.ReadFile(path)
		must(err)
		end()
		if q.TakeoverBoot != "" && i == 1 {
			// Extra commits after the observed ACK are allowed, but the rest
			// of the raw data image must remain unchanged.
			for n := 1; n*4096 < len(got) && got[n*4096] != 2; n++ {
				copy(want[n*4096:], fmt.Sprintf("%s:%d\n", token, n))
			}
		}
		if (phase == "stopped" || phase == "received") && i == 0 && root != nil {
			// The ext4 mount changes metadata. Require the guest marker, then
			// keep the entire stopped root as the reference for restore.
			if len(got) != len(root) || !bytes.Contains(got, []byte("root:"+token)) {
				log.Fatal("missing guest root write on DRBD")
			}
			copy(root, got)
			continue
		}
		end = beginStep(label + "compare")
		if !bytes.Equal(got, want) {
			log.Fatalf("%s: %s contents differ", phase, path)
		}
		end()
		if phase == "owned" && root == nil {
			end = beginStep(label + "write")
			f, err := os.OpenFile(path, os.O_WRONLY, 0)
			must(err)
			_, err = f.Write([]byte{0xff})
			must(err)
			end()
			end = beginStep(label + "fsync")
			must(f.Sync())
			must(f.Close())
			end()
		}
	}
}
