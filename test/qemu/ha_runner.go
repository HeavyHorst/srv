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
	"regexp"
	"slices"
	"strings"
	"time"

	"srv/internal/config"
	"srv/internal/vmrunner"

	"golang.org/x/sys/unix"
)

const instances = "/disk/instances"

func must(err error) {
	if err != nil {
		log.Fatal(err)
	}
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
	handler.ServeHTTP(w, r)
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

func bootGuest(handler http.Handler, q vmrunner.HARequest, previous string) string {
	req := startRequest(q)
	req.HAResource, req.HAGeneration = q.Set.ResourceID, q.Generation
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
			q.Action, q.OperationID = "restore", disableID
			post(handler, applyPath, q, 409, "another attempt occupies name")
			post(handler, "/vm/stop", vmrunner.StopRequest{Name: q.Name, InstanceID: q.InstanceID,
				RequestID: req.RequestID, HostBootID: req.HostBootID, PID: result.PID}, 204, "")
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
	const cut = 4 << 20
	primary, err := os.ReadFile(fmt.Sprintf("/dev/drbd%d", q.Set.Nodes[q.Set.Source].Minors[0]))
	must(err)
	copy(want[:cut], primary[:cut])
	var limit unix.Rlimit
	must(unix.Getrlimit(unix.RLIMIT_FSIZE, &limit))
	signal.Ignore(unix.SIGXFSZ)
	must(unix.Setrlimit(unix.RLIMIT_FSIZE, &unix.Rlimit{Cur: cut, Max: limit.Max}))
	q.Action, q.OperationID = "restore", disableID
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

func main() {
	node := os.Args[1]
	cmdline, err := os.ReadFile("/proc/cmdline")
	must(err)
	index := slices.Index([]string{"a", "b", "witness"}, node)
	if index < 0 || !slices.Contains(strings.Fields(string(cmdline)), "srv.mode=runner-"+node) {
		log.Fatal("not a disposable runner guest")
	}
	h := &config.HA{
		Data: [2]config.HANode{
			{Name: "a", ReplicationIP: "192.0.2.1", Pool: "fast"},
			{Name: "b", ReplicationIP: "192.0.2.2", Pool: "thin"},
		},
		Witness: config.HANode{Name: "witness", ReplicationIP: "192.0.2.3"},
		PortMin: 7789, PortMax: 7799, MinorMin: 0, MinorMax: 15,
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
	handler := vmrunner.NewServer(nil, cfg).Handler()
	q := vmrunner.HARequest{Generation: 1, Set: vmrunner.HASet{
		ResourceID: "e5a7082a-b73a-45e8-9e92-77052a03aa25",
		RequestID:  "d835ae20-ed0f-43da-9cde-a9519b01c005",
		Source:     0, Topology: h.Digest(), ConfigHash: strings.Repeat("ab", 32),
		Sizes: []int64{16 << 20, 20 << 20, 12 << 20, 8 << 20},
	}}
	q.OperationID = q.Set.RequestID
	const checkpoint = "/disk/request.json"
	if slices.Contains(strings.Fields(string(cmdline)), "srv.boot=2") {
		// Reopen only this host's controller request, never edit runner journals.
		data, err := os.ReadFile(checkpoint)
		must(err)
		must(json.Unmarshal(data, &q))
		if node != "witness" {
			staleStart(handler, q)
			rejectHAStart(handler, q)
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
		if node == "a" {
			checkImages(q, "create", root, token)
		}
	}
	fmt.Println("SRV-LINK", node)
	input := bufio.NewScanner(os.Stdin)
	for input.Scan() {
		action, payload, _ := strings.Cut(input.Text(), " ")
		q.Action = action
		switch action {
		case "allocate":
			must(json.Unmarshal([]byte(payload), &q.Set.Nodes))
		case "checkpoint":
			data, err := json.Marshal(q)
			must(err)
			must(os.WriteFile(checkpoint, data, 0600))
			fmt.Println("SRV-HA", node, action, "saved")
			return
		case "switch-check", "release", "recover-up", "recover-check", "recover-owner", "recover-standby":
			q.OperationID = payload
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
				token = bootGuest(handler, q, previous)
			} else {
				token = startRequest(q).RequestID
				checkImages(q, "write", root, token)
			}
			if token == previous {
				log.Fatal("repeated write token")
			}
			checkImages(q, "stopped", root, token)
			fmt.Printf("SRV-HA %s %s %s %x\n", node, action, token, sha256.Sum256(root))
			continue
		case "restore", "demote", "down", "retire":
			q.OperationID = disableID
		case "purge":
			q.OperationID = "f071a89d-e3ba-458d-8488-fc06dc204e2a"
			if node == "a" {
				swappedLV(handler, q)
			}
		}
		var result vmrunner.HAResult
		must(json.Unmarshal(post(handler, applyPath, q, 200, ""), &result))
		if result.Set.ResourceID != q.Set.ResourceID || result.Step == "" {
			log.Fatalf("unexpected %s result: %+v", action, result)
		}
		message := result.Step
		switch action {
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
			staleStart(handler, q)
			checkImages(q, action, root, token)
		case "purge":
			inv, err := vmrunner.ReadHAInventory(context.Background())
			must(err)
			if len(inv.Resources)+len(inv.UsedMinors) != 0 {
				log.Fatalf("DRBD still active: %+v", inv)
			}
		}
		fmt.Println("SRV-HA", node, action, message)
		if action == "purge" {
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
		got, err := os.ReadFile(path)
		must(err)
		if (phase == "stopped" || phase == "received") && i == 0 && root != nil {
			// The ext4 mount changes metadata. Require the guest marker, then
			// keep the entire stopped root as the reference for restore.
			if len(got) != len(root) || !bytes.Contains(got, []byte("root:"+token)) {
				log.Fatal("missing guest root write on DRBD")
			}
			copy(root, got)
			continue
		}
		if !bytes.Equal(got, want) {
			log.Fatalf("%s: %s contents differ", phase, path)
		}
		if phase == "owned" && root == nil {
			f, err := os.OpenFile(path, os.O_WRONLY, 0)
			must(err)
			_, err = f.Write([]byte{0xff})
			must(err)
			must(f.Sync())
			must(f.Close())
		}
	}
}
