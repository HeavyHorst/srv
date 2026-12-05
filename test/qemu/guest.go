//go:build srv_qemu_guest && linux

package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"strings"
	"time"

	"golang.org/x/sys/unix"
	"srv/internal/nethelper"
	"srv/internal/store"
	"srv/internal/vmrunner"
)

var ctx = context.Background()

func must(err error) {
	if err != nil {
		log.Fatal(err)
	}
}

func require(ok bool, format string, args ...any) {
	if !ok {
		log.Fatalf(format, args...)
	}
}

func command(args ...string) (string, error) {
	output, err := exec.Command(args[0], args[1:]...).CombinedOutput()
	if err != nil {
		err = fmt.Errorf("%v: %w: %s", args, err, output)
	}
	return string(output), err
}

func run(args ...string) string {
	out, err := command(args...)
	must(err)
	return out
}

func serve(path string, start func(context.Context, string, string) error) func() {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- start(ctx, path, "") }()
	ready(path, done)
	return func() {
		cancel()
		must(<-done)
	}
}

func ready(path string, done <-chan error) {
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		select {
		case err := <-done:
			log.Fatalf("%s server exited: %v", path, err)
		default:
		}
		if _, err := os.Stat(path); err == nil {
			return
		}
	}
	log.Fatalf("not ready: %s", path)
}

func bootID() string {
	b, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	must(err)
	return strings.TrimSpace(string(b))
}

var request = store.LifecycleRequest{ID: "stop", Actor: "owner", Command: "stop", Name: "probe", Arguments: "[\"probe\"]"}

const (
	dbPath  = "/disk/state.db"
	vmSock  = "/run/runner.sock"
	vmBase  = "/disk/jailer"
	startID = "original-start"
)

func startRequest(boot string) vmrunner.StartResultRequest {
	return vmrunner.StartResultRequest{Name: request.Name, InstanceID: "incarnation", RequestID: startID, HostBootID: boot}
}

func runner(launch vmrunner.StartFunc) (*vmrunner.Client, func()) {
	s := vmrunner.NewServerWithHandlers(nil, vmrunner.ServerConfig{
		JailerBaseDir: vmBase, InstancesDir: "/disk/instances", CgroupRoot: "/empty-cgroups",
		FirecrackerBinary: "/unused/firecracker",
	}, launch, nil)
	return vmrunner.NewClient(vmSock), serve(vmSock, s.ServeUnix)
}

func launchRequest(q vmrunner.StartResultRequest) vmrunner.StartRequest {
	return vmrunner.StartRequest{Name: q.Name, InstanceID: q.InstanceID, RequestID: q.RequestID, HostBootID: q.HostBootID,
		Kind: "orb", TapDevice: "tap-probe", GuestMAC: "02:fc:aa:bb:cc:dd", GuestAddr: "198.18.1.2/30", GatewayAddr: "198.18.1.1",
		VCPUCount: 1, MemoryMiB: 128}
}

func record() {
	s, err := store.Open(dbPath)
	must(err)
	must(s.Close())
	// Flush only the empty schema baseline; the application checkpoints below
	// must reach the block device through the production code's own syncs.
	unix.Sync()
	input := bufio.NewScanner(os.Stdin)
	boot := bootID()
	checkpoint := func(name string) {
		fmt.Printf("SRV-CUT %s %s\n", name, boot)
		require(input.Scan() && input.Text() == "continue", "missing host acknowledgement at %s", name)
	}
	checkpoint("baseline")
	s, err = store.Open(dbPath)
	must(err)
	ok, err := s.AdmitLifecycleRequest(ctx, request)
	must(err)
	require(ok, "stop was not admitted")
	checkpoint("admitted")
	must(s.BeginOrbCacheStop(ctx, request.ID, request.Actor, startID, boot))
	checkpoint("executing")
	ok, err = s.FinishLifecycleRequest(ctx, request.ID, request.Actor, 0)
	must(err)
	require(ok, "stop did not finish")
	checkpoint("done")
	must(os.Mkdir(vmBase, 0700))
	c, stop := runner(func(context.Context, vmrunner.StartRequest) (vmrunner.StartResponse, error) {
		// Replace only the VMM launch, which can fail after receipt acceptance.
		return vmrunner.StartResponse{}, errors.New("fixture launch failure")
	})
	defer stop()
	q := startRequest(boot)
	result, err := c.StartInstanceVM(ctx, launchRequest(q))
	must(err)
	require(result.Outcome == vmrunner.StartUnknown && result.Reason == "launch failed after acceptance; quarantined", "accepted result: %+v", result)
	checkpoint("accepted")
	q.Name = "vacant"
	result, err = c.ResolveInstanceStart(ctx, q)
	must(err)
	require(result.Outcome == vmrunner.StartAbsent && result.Reason == "attempt fenced", "receipt result: %+v", result)
	checkpoint("receipt")
	// The filesystem is 64 MiB. Write a nonzero marker outside it via O_DIRECT
	// with no fsync; the host must see this write but must not replay it.
	fd, err := unix.Open("/dev/vda", unix.O_WRONLY|unix.O_DIRECT, 0)
	must(err)
	marker, err := unix.Mmap(-1, 0, 4096, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_ANON|unix.MAP_PRIVATE)
	must(err)
	copy(marker, strings.Repeat("srv-volatile-marker", 256))
	n, err := unix.Pwrite(fd, marker, 64<<20)
	must(err)
	require(n == len(marker), "short raw disk write: %d", n)
	must(unix.Close(fd))
	must(unix.Munmap(marker))
	checkpoint("volatile")
	log.Fatal("host let the recording guest pass the final cut")
}

func recoverDisk(cut, originalBoot string) {
	require(bootID() != originalBoot, "recovery must be a different kernel boot")
	s, err := store.Open(dbPath)
	must(err)
	defer func() { must(s.Close()) }()
	r, err := s.GetLifecycleRequest(ctx, request.ID, request.Actor)
	if cut == "baseline" {
		require(errors.Is(err, sql.ErrNoRows), "baseline request: %+v, %v", r, err)
	} else {
		must(err)
		phase := cut
		if cut == "accepted" || cut == "receipt" {
			phase = "done"
		}
		want := request
		want.Phase = phase
		require(r == want, "request mismatch: got %+v, want %+v", r, want)
	}
	start, boot, err := s.OrbCacheStopAttempt(ctx, request.ID)
	if cut == "baseline" || cut == "admitted" {
		require(errors.Is(err, sql.ErrNoRows), "premature stop binding: %q %q %v", start, boot, err)
	} else {
		must(err)
		require(start == startID && boot == originalBoot, "incorrect stop binding: %q %q", start, boot)
	}
	must(s.InterruptLifecycleRequests(ctx))
	if cut != "baseline" {
		r, err := s.GetLifecycleRequest(ctx, request.ID, request.Actor)
		must(err)
		want := map[string]string{"admitted": "cancelled", "executing": "executing", "done": "done", "accepted": "done", "receipt": "done"}[cut]
		require(r.Phase == want, "after startup sweep: got %s, want %s", r.Phase, want)
	}
	q := startRequest(originalBoot)
	vacant := q
	vacant.Name = "vacant"
	if cut != "accepted" && cut != "receipt" {
		checkRunnerReceipt(q, "")
		checkRunnerReceipt(vacant, "")
		return
	}
	checkRunnerReceipt(q, "accepted")
	if cut == "accepted" {
		checkRunnerReceipt(vacant, "")
	} else {
		checkRunnerReceipt(vacant, "closed")
	}
	c, stop := runner(nil)
	defer stop()
	changed := launchRequest(q)
	changed.MemoryMiB++
	_, err = c.StartInstanceVM(ctx, changed)
	require(err != nil && strings.Contains(err.Error(), "start request payload mismatch"), "receipt accepted changed start payload: %v", err)
	result, err := c.ResolveInstanceStart(ctx, q)
	must(err)
	require(result.Outcome == vmrunner.StartAbsent && result.Reason == "dead owned runtime cleaned", "accepted receipt did not reconcile: %+v", result)
	checkRunnerReceipt(q, "closed")
	if cut == "receipt" {
		result, err := c.ResolveInstanceStart(ctx, vacant)
		must(err)
		require(result.Outcome == vmrunner.StartAbsent && result.Reason == "attempt fenced", "recovered closed receipt result: %+v", result)
		vacant.InstanceID = "other-incarnation"
		_, err = c.ResolveInstanceStart(ctx, vacant)
		require(err != nil && strings.Contains(err.Error(), "receipt identity mismatch"), "receipt did not reject wrong incarnation: %v", err)
	}
}

func checkRunnerReceipt(q vmrunner.StartResultRequest, state string) {
	path := fmt.Sprintf("%s/.start-receipts/%x/%x.json", vmBase, sha256.Sum256([]byte(q.Name)), sha256.Sum256([]byte(q.RequestID)))
	data, err := os.ReadFile(path)
	if state == "" {
		require(errors.Is(err, os.ErrNotExist), "premature runner receipt: %s, %v", data, err)
		return
	}
	// Inspect before making an RPC: resolving a missing receipt creates one,
	// so StartAbsent alone would be a false positive for durability.
	must(err)
	var disk struct {
		vmrunner.StartResultRequest
		State string
	}
	must(json.Unmarshal(data, &disk))
	require(disk.StartResultRequest == q && disk.State == state, "wrong on-disk runner receipt: %s, expected %s", data, state)
}

func main() {
	args := os.Args[1:]
	switch args[0] {
	case "net":
		network()
	case "relay":
		relay(args[1])
		return
	case "echo":
		echo(args[1], args[2])
		return
	case "probe":
		probeUDP(args[1], args[2])
		return
	case "record":
		record()
	case "recover":
		recoverDisk(args[1], args[2])
	default:
		log.Fatalf("unknown guest mode: %s", args[0])
	}
	fmt.Println("SRV-PASS", strings.Join(args, " "))
}

func network() {
	must(os.MkdirAll("/var/lib/srv-net-helper", 0700))
	const socket = "/run/net.sock"
	s := nethelper.NewServer(nil, "root")
	defer serve(socket, s.ServeUnix)()
	c := nethelper.NewClient(socket)
	run("sysctl", "-w", "net.ipv4.ip_forward=1")
	run("iptables", "-P", "FORWARD", "DROP")
	// No QEMU NIC or external network. Public-looking addresses are assigned
	// only to these disposable namespace endpoints to exercise allow/deny rules.
	run("ip", "netns", "add", "uplink")
	run("ip", "link", "add", "uplink0", "type", "veth", "peer", "name", "eth0", "netns", "uplink")
	run("ip", "addr", "add", "11.0.0.1/24", "dev", "uplink0")
	run("ip", "link", "set", "uplink0", "up")
	inNS("uplink", "ip", "link", "set", "eth0", "up")
	inNS("uplink", "ip", "addr", "add", "11.0.0.2/24", "dev", "eth0")
	inNS("uplink", "ip", "addr", "add", "11.0.0.3/24", "dev", "eth0")
	defer startEcho("uplink", "11.0.0.2:8050")()
	defer startEcho("uplink", "11.0.0.3:8050")()
	a, aUp := setupPeer(c, 1, "tap-a", "00000000-0000-4000-8000-000000000001")
	b, bUp := setupPeer(c, 2, "tap-b", "00000000-0000-4000-8000-000000000002")
	defer aUp()
	defer bUp()
	probe("tap-a", "11.0.0.2:8050", "11.0.0.1")
	probe("tap-b", "11.0.0.2:8050", "11.0.0.1")
	// The same destination is reachable for b, but denied by a's policy.
	probe("tap-b", "11.0.0.3:8050", "11.0.0.1")
	probe("tap-a", "11.0.0.3:8050", "")
	probe("tap-a", "198.18.2.2:8050", "")
	for _, cidr := range []string{"11.0.0.3/32", "198.18.0.0/15"} {
		listing := run("iptables", "-nvx", "-L", "SRVX-tap-a")
		matched := false
		for _, line := range strings.Split(listing, "\n") {
			f := strings.Fields(line)
			if len(f) > 2 && f[2] == "DROP" && strings.TrimSuffix(f[len(f)-1], "/32") == strings.TrimSuffix(cidr, "/32") && f[0] != "0" {
				matched = true
			}
		}
		require(matched, "no packet reached the expected DROP rule for %s:\n%s", cidr, listing)
	}
	fmt.Println("net: both TAPs forwarded/NATed UDP; operator deny and neighbor DROP counted")
	cleanup := func(req nethelper.SetupRequest) nethelper.CleanupRequest {
		return nethelper.CleanupRequest{InstanceID: req.InstanceID, TapDevice: req.TapDevice, NetworkCIDR: req.NetworkCIDR, OutboundInterface: req.OutboundInterface}
	}
	qa, qb := cleanup(a), cleanup(b)
	require(c.VerifyInstanceNetworkAbsent(ctx, qa) != nil, "absence proof accepted a live TAP")
	aUp() // Model a stopped guest: release the open TAP before finalization.
	final := nethelper.FinalizeRequest{CleanupRequest: qa, RequestID: "00000000-0000-4000-8000-000000000010"}
	must(c.FinalizeInstanceNetwork(ctx, final))
	must(c.VerifyInstanceNetworkAbsent(ctx, qa))
	_, err := command("ip", "link", "show", "dev", a.TapDevice)
	require(err != nil, "finalization left %s present", a.TapDevice)
	// The TAP is gone; a lone A-specific rule must still invalidate proof.
	run("iptables", "-A", "FORWARD", "-i", a.TapDevice, "-j", "ACCEPT")
	err = c.VerifyInstanceNetworkAbsent(ctx, qa)
	require(err != nil && err.Error() == "network residual for "+a.TapDevice, "wrong firewall-only residual result: %v", err)
	run("iptables", "-D", "FORWARD", "-i", a.TapDevice, "-j", "ACCEPT")
	must(c.VerifyInstanceNetworkAbsent(ctx, qa))
	fmt.Println("net: absence proof rejected firewall-only residual for tap-a and passed after removal")
	must(c.VerifyExternalNetwork(ctx, b))
	require(c.VerifyInstanceNetworkAbsent(ctx, qb) != nil, "a cleanup removed b's resources")
	probe("tap-b", "11.0.0.2:8050", "11.0.0.1")
	// Same TAP/address, new incarnation. Retry a's finalization without touching it.
	require(c.SetupInstanceNetwork(ctx, a) != nil, "finalized incarnation was re-admitted")
	run("ip", "netns", "del", "tap-a")
	successor, successorDown := setupPeer(c, 1, "tap-a", "00000000-0000-4000-8000-000000000003")
	defer successorDown()
	must(c.FinalizeInstanceNetwork(ctx, final))
	must(c.VerifyExternalNetwork(ctx, successor))
	probe("tap-a", "11.0.0.2:8050", "11.0.0.1")
	probe("tap-b", "11.0.0.2:8050", "11.0.0.1")
	fmt.Println("net: old receipt retry preserved successor's full policy and both TAPs' packet flow")
}

func inNS(ns string, args ...string) string {
	return run(append([]string{"ip", "netns", "exec", ns}, args...)...)
}

func fixture(ns, marker string, file *os.File, args ...string) func() {
	cmd := exec.Command("ip", append([]string{"netns", "exec", ns, "/guest"}, append(args, marker)...)...)
	if file != nil {
		cmd.ExtraFiles = []*os.File{file}
	}
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	must(cmd.Start())
	if file != nil {
		must(file.Close())
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	ready(marker, done)
	return func() {
		if cmd != nil {
			_ = cmd.Process.Kill()
			<-done
			cmd = nil
			must(os.Remove(marker))
		}
	}
}

func setupPeer(c *nethelper.Client, n int, tap, id string) (nethelper.SetupRequest, func()) {
	prefix := fmt.Sprintf("198.18.%d.", n)
	req := nethelper.SetupRequest{InstanceID: id, TapDevice: tap, HostAddr: prefix + "1/30", NetworkCIDR: prefix + "0/30",
		GuestAddr: prefix + "2", OutboundInterface: "uplink0", ExternalUplinks: []string{"uplink0"}}
	if n == 1 {
		req.DenyCIDRs = []string{"11.0.0.3/32"}
	}
	must(c.SetupInstanceNetwork(ctx, req))
	must(c.VerifyExternalNetwork(ctx, req))
	run("ip", "netns", "add", tap)
	// The relay connects the production TAP to a fixture TAP in the peer
	// namespace. With no vnet headers the two drivers emit complete frames.
	inNS(tap, "ip", "tuntap", "add", "dev", "eth0", "mode", "tap")
	inNS(tap, "ip", "link", "set", "eth0", "up")
	inNS(tap, "ip", "addr", "add", prefix+"2/30", "dev", "eth0")
	inNS(tap, "ip", "route", "add", "default", "via", prefix+"1")
	marker := "/run/relay-" + id
	down := fixture(tap, marker, os.NewFile(uintptr(openTap(tap)), tap), "relay")
	echoDown := startEcho(tap, prefix+"2:8050")
	return req, func() { echoDown(); down() }
}

func openTap(tap string) int {
	fd, err := unix.Open("/dev/net/tun", unix.O_RDWR|unix.O_CLOEXEC, 0)
	must(err)
	ifr, err := unix.NewIfreq(tap)
	must(err)
	ifr.SetUint16(unix.IFF_TAP | unix.IFF_NO_PI)
	must(unix.IoctlIfreq(fd, unix.TUNSETIFF, ifr))
	return fd
}

func relay(marker string) {
	const helperFD = 3 // Opened by the parent in the helper's namespace.
	peerFD := openTap("eth0")
	forward := func(from, to int) {
		frame := make([]byte, 65536)
		for {
			n, err := unix.Read(from, frame)
			must(err)
			written, err := unix.Write(to, frame[:n])
			must(err)
			require(written == n, "short TAP write: %d/%d", written, n)
		}
	}
	go forward(helperFD, peerFD)
	must(os.WriteFile(marker, nil, 0600))
	forward(peerFD, helperFD)
}

func echo(addr, marker string) {
	conn, err := net.ListenPacket("udp4", addr)
	must(err)
	must(os.WriteFile(marker, nil, 0600))
	b := make([]byte, 128)
	for {
		n, peer, err := conn.ReadFrom(b)
		must(err)
		fmt.Printf("echo %s got %s\n", addr, peer)
		_, err = conn.WriteTo([]byte(peer.(*net.UDPAddr).IP.String()+" "+string(b[:n])), peer)
		must(err)
	}
}

func startEcho(ns, addr string) func() {
	return fixture(ns, "/run/echo-"+ns+"-"+addr, nil, "echo", addr)
}

func probe(ns, target, expectedSource string) {
	if _, err := command("ip", "netns", "exec", ns, "/guest", "probe", target, expectedSource); err != nil {
		fmt.Print(run("ip", "-s", "link", "show", "dev", ns))
		fmt.Print(inNS(ns, "ip", "-s", "link", "show"))
		fmt.Print(inNS(ns, "ip", "neigh", "show"))
		fmt.Print(run("ip", "neigh", "show"))
		fmt.Print(inNS("uplink", "ip", "neigh", "show"))
		fmt.Print(run("iptables", "-t", "nat", "-nvxL"))
		fmt.Print(run("iptables", "-nvxL"))
		must(err)
	}
}

func probeUDP(target, expectedSource string) {
	conn, err := net.Dial("udp4", target)
	must(err)
	defer conn.Close()
	must(conn.SetDeadline(time.Now().Add(2 * time.Second)))
	const payload = "srv-qemu-packet"
	_, err = conn.Write([]byte(payload))
	must(err)
	b := make([]byte, 128)
	n, err := conn.Read(b)
	if expectedSource == "" {
		var ne net.Error
		require(errors.As(err, &ne) && ne.Timeout(), "expected a silent drop from %s, got %q, %v", target, b[:n], err)
		return
	}
	must(err)
	require(string(b[:n]) == expectedSource+" "+payload, "wrong echo from %s: %q", target, b[:n])
}
