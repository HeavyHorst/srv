//go:build srv_qemu_front && linux

package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"
	"golang.org/x/sys/unix"
	"srv/internal/fence"
	"srv/internal/store"
	"srv/internal/vmrunner"
	"tailscale.com/tsnet"
)

func TestHALiveBackupReservation(t *testing.T) {
	storeID := os.Getenv("HA_BACKUP_STORE")
	if storeID == "" {
		t.Skip("HA host only")
	}
	ctx := t.Context()
	db, err := store.Open("/disk/data/state/app.db")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	vm, err := db.GetInstance(ctx, "alpha")
	if err != nil {
		t.Fatal(err)
	}
	op, err := db.HAForName(ctx, vm.Name)
	if err != nil {
		t.Fatal(err)
	}
	var payload struct{ Request vmrunner.HARequest }
	if err := json.Unmarshal([]byte(op.Payload), &payload); err != nil {
		t.Fatal(err)
	}
	owner, err := vmrunner.ObserveHALiveOwner(vm.StartRequestID, vm.StartBootID, vm.FirecrackerPID)
	if err != nil {
		t.Fatal(err)
	}
	b := vmrunner.HALiveBackup{Binding: payload.Request, Owner: owner, JobID: uuid.NewString(), StoreID: storeID, SeriesID: vm.BackupSeries()}
	c := vmrunner.NewClient("/run/runner.sock")
	dir := "/disk/data/jailer/.ha-v1/" + op.ResourceID
	path := dir + "/backup-v1.json"
	read := func() []byte {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	const saved = "/run/ha-orphan.json"
	mode := os.Getenv("HA_BACKUP_MODE")
	var orphan []byte
	if mode == "recover" {
		orphan, err = os.ReadFile(saved)
		if err != nil || !bytes.Equal(orphan, read()) {
			t.Fatal("runner restart changed orphan", err)
		}
	}
	if err := c.LiveBackup(ctx, b, nil); err != nil {
		t.Fatal(err)
	}
	if mode == "recover" {
		if !bytes.Equal(orphan, read()) {
			t.Fatal("probe changed orphan")
		}
	} else if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("probe wrote a reservation", err)
	}
	minors := b.Binding.Set.Nodes[b.Binding.Set.Source].Minors
	disks := b.Binding.Disks
	if mode == "directory" {
		if len(disks) != 3 || disks[1].ID != "archive" || disks[1].Attached || disks[2].ID != "db" || !disks[2].Attached {
			t.Fatal("expected detached archive and attached db")
		}
		// This process is neither the runner nor the verified Firecracker.
		fd, err := os.OpenFile(fmt.Sprintf("/dev/drbd%d", minors[1]), os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		err = c.LiveBackup(ctx, b, nil)
		if closeErr := fd.Close(); closeErr != nil {
			t.Fatal(closeErr)
		}
		if !errors.Is(err, vmrunner.ErrBlockRejected) || !strings.Contains(err.Error(), fmt.Sprintf("block device is in use by pid %d", os.Getpid())) {
			t.Fatal("detached opener not identified", err)
		}
	} else if len(disks) != 2 {
		t.Fatal("expected root and db")
	}
	const ram = "/disk/data/instances/alpha/ram-state"
	if err := os.Mkdir(ram, 0700); err != nil {
		t.Fatal(err)
	}
	err = c.LiveBackup(ctx, b, nil)
	if removeErr := os.Remove(ram); removeErr != nil {
		t.Fatal(removeErr)
	}
	if !errors.Is(err, vmrunner.ErrBlockRejected) || !strings.Contains(err.Error(), "requires absent RAM state") {
		t.Fatal("missing RAM state fence", err)
	}
	for _, stale := range []func(*vmrunner.HALiveBackup){
		func(q *vmrunner.HALiveBackup) { q.Binding.Generation++ },
		func(q *vmrunner.HALiveBackup) { q.Owner.BootID = uuid.NewString() },
		func(q *vmrunner.HALiveBackup) { q.Owner.Ticks++ },
		func(q *vmrunner.HALiveBackup) { q.Binding.Set.ConfigHash = strings.Repeat("a", 64) },
	} {
		bad := b
		stale(&bad)
		if c.LiveBackup(ctx, bad, nil) == nil {
			t.Fatal("stale owner accepted")
		}
	}
	// Resolve each DRBD slave independently of the runner's LV journal.
	rows, err := exec.CommandContext(ctx, "lvs", "--noheadings", "-o", "lv_kernel_major,lv_kernel_minor,vg_uuid,lv_uuid", "vg").Output()
	if err != nil {
		t.Fatal(err)
	}
	lvs := make(map[string]string)
	for line := range strings.Lines(string(rows)) {
		f := strings.Fields(line)
		if len(f) != 4 {
			t.Fatal("bad lvs row", line)
		}
		lvs[f[0]+":"+f[1]] = strings.ReplaceAll(f[2], "-", "") + ":" + f[3]
	}
	check := func() []byte {
		t.Helper()
		data := read()
		var proof struct {
			vmrunner.HALiveBackup
			Phase   string
			Origins []struct{ VG, UUID, Snapshot, Tag string }
		}
		if err := json.Unmarshal(data, &proof); err != nil || proof.Phase != "reserved" || proof.Owner != owner ||
			proof.JobID != b.JobID || proof.ManifestID != b.ManifestID || proof.StoreID != storeID || proof.SeriesID != b.SeriesID ||
			proof.Binding.Generation != b.Binding.Generation || len(proof.Origins) != len(disks) || len(proof.Binding.Disks) != len(disks) {
			t.Fatal("incomplete reservation", err)
		}
		for i, origin := range proof.Origins {
			disk := proof.Binding.Disks[i]
			root := fmt.Sprintf("/sys/block/drbd%d/slaves/", minors[i])
			slaves, err := os.ReadDir(root)
			if err != nil || len(slaves) != 1 {
				t.Fatal(root, slaves, err)
			}
			dev, err := os.ReadFile(root + slaves[0].Name() + "/dev")
			if err != nil || lvs[strings.TrimSpace(string(dev))] != origin.VG+":"+origin.UUID ||
				disk.ID != disks[i].ID || disk.Attached != disks[i].Attached || disk.Block.SizeBytes != b.Binding.Set.Sizes[i] ||
				origin.Snapshot != fmt.Sprintf("srv-backup-%s-%d", b.JobID, i) || origin.Tag != "srv.backup."+b.JobID {
				t.Fatal("wrong origin", i, origin, string(dev), err)
			}
		}
		return data
	}
	waitReleased := func() {
		t.Helper()
		// Unlink precedes directory fsync and release of the resource lock.
		resource, err := os.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer resource.Close()
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			if _, err := os.Stat(path); os.IsNotExist(err) && unix.Flock(int(resource.Fd()), unix.LOCK_EX|unix.LOCK_NB) == nil {
				return
			}
			if time.Now().After(deadline) {
				t.Fatal("reservation leaked after disconnect")
			}
		}
	}
	if mode == "recover" && !bytes.Equal(orphan, read()) {
		t.Fatal("rejected probes changed orphan before replacement")
	}
	b.ManifestID = uuid.NewString()
	client, cancel := context.WithCancel(ctx)
	defer cancel()
	err = c.LiveBackup(client, b, func(lease context.Context) error {
		check()
		// Resource contention alone does not prove lifecycle exclusion.
		lock, err := os.Open(fmt.Sprintf("/disk/data/jailer/.start-receipts/%x/lock", sha256.Sum256([]byte(vm.Name))))
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Close()
		if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != unix.EWOULDBLOCK {
			t.Fatal("missing name lock", err)
		}
		other := b
		other.JobID, other.ManifestID = uuid.NewString(), uuid.NewString()
		if err := c.LiveBackup(lease, other, func(context.Context) error { t.Fatal("concurrent reservation"); return nil }); err == nil || !strings.Contains(err.Error(), "resource busy") {
			t.Fatal("missing exclusion", err)
		}
		cancel()
		waitReleased() // While the callback is still running, before Body.Close.
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatal("client cancellation", err)
	}
	b.JobID, b.ManifestID = uuid.NewString(), uuid.NewString()
	err = c.LiveBackup(ctx, b, func(lease context.Context) error {
		data := check()
		if mode != "crash" {
			return nil
		}
		if err := os.WriteFile(saved, data, 0600); err != nil {
			t.Fatal(err)
		}
		pid, err := strconv.Atoi(os.Getenv("HA_RUNNER_PID"))
		if err != nil || pid <= 1 {
			t.Fatal("invalid runner PID", pid, err)
		}
		if err := unix.Kill(pid, unix.SIGKILL); err != nil {
			t.Fatal(err)
		}
		select {
		case <-lease.Done():
		case <-time.After(5 * time.Second):
			t.Fatal("runner death did not cancel lease")
		}
		return nil
	})
	if mode == "crash" {
		if err == nil || !strings.Contains(err.Error(), "lost HA backup reservation") {
			t.Fatal("missing lease loss", err)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	waitReleased()
}

// Enroll before generating the topology. srv reopens this exact tsnet state
// and independently verifies its own stable ID and host key at startup.
func TestHAEnroll(t *testing.T) {
	if _, err := os.Stat("/ha.template"); err != nil {
		t.Skip("HA host only")
	}
	node := &tsnet.Server{Hostname: os.Getenv("SRV_HOSTNAME"), Dir: "/disk/data/state/tsnet", ControlURL: os.Getenv("TS_CONTROL_URL"), AuthKey: os.Getenv("TS_AUTHKEY")}
	defer node.Close()
	status, err := node.Up(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	fmt.Println("ENROLLED", status.Self.ID)
}

// Independent admin sessions let a second start race a switch. There is no
// forwarded actor, migration grant or trusted frontend in this cluster.
func TestHAClient(t *testing.T) {
	if _, err := os.Stat("/sbin/versitygw"); err == nil {
		listener, err := net.Listen("tcp4", "192.0.2.2:7071")
		if err != nil {
			t.Fatal(err)
		}
		defer listener.Close()
		go http.Serve(listener, s3FaultHandler())
	}

	control, client, login := testTailnet(t, "cluster-store")
	status, err := client.Up(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	manager := &tsnet.Server{Hostname: "manager", Dir: t.TempDir(), ControlURL: control.HTTPTestServer.URL, AuthKey: "test-key"}
	defer manager.Close()
	mgmt, err := manager.Up(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	fmt.Println("CONTROL", control.HTTPTestServer.URL, login, status.Self.ID, mgmt.Self.ID)
	resumeProof := make(chan struct{})
	savedProof := make(chan []byte, 1)
	run := func(host, command string) ([]byte, error) {
		if host == "store" {
			return storeCommand(command)
		}
		pub, err := os.ReadFile("/" + host + ".pub")
		if err != nil {
			return nil, err
		}
		key, _, _, _, err := ssh.ParseAuthorizedKey(pub)
		if err != nil {
			return nil, err
		}
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
		defer cancel()
		addr := host + ".srv.test:22"
		node, user := client, "admin"
		args := strings.Fields(command)
		switch args[0] {
		case "check-power-off":
			if len(args) != 2 || (args[1] != "rack-a" && args[1] != "rack-b") {
				return nil, fmt.Errorf("expected check-power-off rack-a|rack-b")
			}
			return nil, checkPowerOff(ctx, args[1])
		case "fence":
			if args[1] == "-blocked" {
				// Read-only admin check on the management machine, no SSH relay.
				return invokeFence(ctx, args[1:], map[string]string{"asset": args[3], "fence_probe": "/run/probe"},
					"PROBE_POWER="+strings.TrimPrefix(args[2], "check-"), "PROBE_BLOCKED=true")
			}
			return runFence(ctx, manager, addr, string(pub), args[1:])
		case "ready-off", "replay-off", "hold-takeover", "check-takeover", "wrong-asset", "restart-allowed", "old-observation", "save-proof", "submit-proof":
			node, user = manager, "srv-fence"
		case "ha":
			// Test the node ID, not a different SSH username. Never print
			// an accidentally accepted admin challenge on the console.
			if len(args) == 5 && args[1] == "takeover" && (args[3] == "--challenge" || args[3] == "--takeover-challenge") {
				user = "srv-fence"
			}
		}
		raw, err := node.Dial(ctx, "tcp", addr)
		if err != nil {
			return nil, err
		}
		defer raw.Close()
		deadline, _ := ctx.Deadline()
		raw.SetDeadline(deadline)
		conn, channels, requests, err := ssh.NewClientConn(raw, addr, &ssh.ClientConfig{User: user, HostKeyCallback: ssh.FixedHostKey(key)})
		if err != nil {
			return nil, err
		}
		c := ssh.NewClient(conn, channels, requests)
		defer c.Close()
		s, err := c.NewSession()
		if err != nil {
			return nil, err
		}
		defer s.Close()
		// The driver sends this only after it has reaped the owner. Keep
		// the management exchange off the serial console, including failures.
		if node == manager {
			asset, name, id, generation := args[1], args[2], args[3], args[4]
			prefix := "ha takeover " + name + " --"
			promote := args[0] != "ready-off" && args[0] != "replay-off"
			if promote {
				prefix += "takeover-"
			}
			if args[0] == "submit-proof" {
				s.Stdin = strings.NewReader(string(<-savedProof))
				return s.Output(prefix + "confirm " + id)
			}
			data, err := s.Output(prefix + "challenge " + id)
			if err != nil {
				return nil, fmt.Errorf("challenge: %w", err)
			}
			if args[0] == "check-takeover" {
				return nil, nil
			}
			received := time.Now()
			var ch fence.Challenge
			if json.Unmarshal(data, &ch) != nil || ch.Promote != promote || ch.Asset != asset || ch.Name != name || ch.OperationID != id || ch.Target != host ||
				"rack-"+ch.Source != asset || fmt.Sprint(ch.Generation) != generation || ch.NextGeneration != ch.Generation+1 {
				return nil, fmt.Errorf("unexpected challenge binding")
			}
			if args[0] == "ready-off" {
				// No NTP: keep the client 1–2 seconds ahead for the next
				// challenge. The probe waits before returning its timestamp.
				return nil, unix.Settimeofday(&unix.Timeval{Sec: int64(ch.IssuedUnix) + 2})
			}
			// A fresh successful exchange lets us replay identical bytes
			// without intercepting the real client's pinned SSH session.
			obs := fence.Observation{Asset: asset, Power: "off", Inhibited: true, Observed: ch.IssuedUnix + time.Since(received).Seconds()}
			switch args[0] {
			case "wrong-asset":
				obs.Asset = "rack-" + host
			case "restart-allowed":
				obs.Inhibited = false
			case "old-observation":
				obs.Observed = ch.IssuedUnix - 1
			}
			proof, err := json.Marshal(fence.Proof{Challenge: ch, Observation: obs})
			if err != nil {
				return nil, err
			}
			if args[0] == "save-proof" {
				savedProof <- proof
				return nil, nil
			}
			confirm := func() ([]byte, error) {
				session, err := c.NewSession()
				if err != nil {
					return nil, err
				}
				defer session.Close()
				session.Stdin = strings.NewReader(string(proof))
				return session.Output(prefix + "confirm " + id)
			}
			if args[0] == "hold-takeover" {
				fmt.Println("PROOF-READY", id)
				select {
				case <-resumeProof:
					if time.Since(received) > 15*time.Second {
						return nil, fmt.Errorf("delayed takeover confirmation")
					}
					return confirm()
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			out, err := confirm()
			if !promote && err == nil {
				if _, replay := confirm(); replay == nil || replay.Error() != "Process exited with status 1" {
					return nil, fmt.Errorf("unexpected replay result: %v", replay)
				}
			}
			return out, err
		}
		if user == "srv-fence" {
			return nil, s.Run(command)
		}
		if cmd, lose := strings.CutPrefix(command, "lose "); lose {
			// A JSON reply begins only after commit. Cut the connection at
			// the first byte, before the admin gets a usable receipt.
			out, err := s.StdoutPipe()
			if err != nil {
				return nil, err
			}
			if err := s.Start(cmd); err != nil {
				return nil, err
			}
			var first [1]byte
			if _, err := io.ReadFull(out, first[:]); err != nil || first[0] != '{' {
				return nil, fmt.Errorf("no HA reply: %v (%v)", err, s.Wait())
			}
			return []byte("reply lost"), raw.Close()
		}
		return s.CombinedOutput(command)
	}
	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		if scanner.Text() == "resume-proof" {
			resumeProof <- struct{}{}
			continue
		}
		tag, line, _ := strings.Cut(scanner.Text(), " ")
		host, cmd, _ := strings.Cut(line, " ")
		if host != "a" && host != "b" && host != "witness" && host != "store" && host != "restore" {
			t.Fatal("invalid HA host")
		}
		go func() {
			started := time.Now()
			fmt.Println("HA-TIME begin", tag, host, cmd)
			data, err := run(host, cmd)
			fmt.Println("HA-TIME end", tag, host, cmd, time.Since(started))
			result, _ := json.Marshal([]string{fmt.Sprint(err), string(data)})
			if tag == "abandon" {
				// This coordinator is killed with its RPC still outstanding.
				// Keep diagnostics, but don't wait for the dead TCP session.
				fmt.Printf("ABANDONED %s\n", result)
				return
			}
			fmt.Printf("RESULT %s %s\n", tag, result)
		}()
	}
	t.Fatal(scanner.Err())
}

// The driver arms one fault at a time. Require a receipt from the actual
// transfer so that an unrelated nonzero admin exit cannot pass the test.
const storeFault = "/run/ha-store-fault"

func storeCommand(command string) ([]byte, error) {
	op, arg, _ := strings.Cut(command, " ")
	switch op {
	case "backup-clock":
		return exec.Command("date", "-u", "-s", "@"+arg).CombinedOutput()
	case "arm":
		return nil, os.WriteFile(storeFault, []byte(arg), 0600)
	case "recover-s3-lock":
		// Only the isolated VersityGW fixture, after all writers are off.
		return nil, os.Remove("/disk/s3/backups/qemu/.lock")
	case "disarm":
		if err := os.Remove(storeFault); err != nil {
			return nil, err
		}
		hit, err := os.ReadFile(storeFault + ".hit")
		if err != nil {
			return nil, err
		}
		return hit, os.Remove(storeFault + ".hit")
	case "hide-index", "return-index":
		if len(arg) != 36 || strings.ContainsAny(arg, "./") {
			return nil, fmt.Errorf("invalid backup ID")
		}
		index := "/disk/s3/backups/qemu/indexes/" + arg + "/rootfs.caibx"
		hidden := "/disk/hidden.caibx"
		if op == "hide-index" {
			return nil, os.Rename(index, hidden)
		}
		return nil, os.Rename(hidden, index)
	}
	return nil, fmt.Errorf("unknown store command %q", command)
}

// ha-store.sh invokes this relay only while armed, with the SSH channel on
// fd 3 so the test runner's own status lines cannot enter the protocol.
func TestHAStoreRelay(t *testing.T) {
	fault, err := os.ReadFile(storeFault)
	if os.IsNotExist(err) {
		t.Skip("armed HA store only")
	}
	if err != nil {
		t.Fatal(err)
	}
	channel := os.NewFile(3, "ssh")
	defer channel.Close()
	cmd := exec.CommandContext(t.Context(), "/srv-store", "shared", "/disk/shared", "full")
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Wait()
	defer in.Close()
	defer out.Close() // Unblock a partially forwarded chunk before waiting for srv-store.
	client, server := bufio.NewReader(os.Stdin), bufio.NewReader(out)
	line := func(r *bufio.Reader) string {
		s, err := r.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	forward := func(w io.Writer, s string) {
		if _, err := io.WriteString(w, s); err != nil {
			t.Fatal(err)
		}
	}
	body := func(w io.Writer, r io.Reader, size string, cut bool) {
		n, err := strconv.ParseInt(size, 10, 64)
		if err != nil || n < 2 {
			t.Fatal("invalid frame length")
		}
		if cut {
			n /= 2
		}
		if _, err := io.CopyN(w, r, n); err != nil {
			t.Fatal(err)
		}
	}
	forward(channel, line(server))
	for {
		request := line(client)
		forward(in, request)
		if request == "end\n" {
			return
		}
		if strings.HasPrefix(request, "put ") {
			// Cut a fresh chunk, or the index if all chunks deduplicate.
			cut := string(fault) == "upload" && (strings.HasPrefix(request, "put chunks/") || strings.HasPrefix(request, "put indexes/"))
			body(in, client, strings.Fields(request)[2], cut)
			if cut {
				break
			}
		}
		reply := line(server)
		if string(fault) == "publish" && strings.HasPrefix(request, "put manifests/") && reply == "ok\n" {
			break // srv-store committed; do not forward its acknowledgement.
		}
		forward(channel, reply)
		if strings.HasPrefix(request, "list ") {
			for reply != "ok\n" {
				reply = line(server)
				forward(channel, reply)
			}
		} else if strings.HasPrefix(reply, "data ") {
			cut := string(fault) == "restore" && strings.HasPrefix(request, "get chunks/")
			body(channel, server, strings.Fields(reply)[1], cut)
			if cut {
				break
			}
		}
	}
	if err := os.WriteFile(storeFault+".hit", fault, 0600); err != nil {
		t.Fatal(err)
	}
}

// Preserve the signed Host header. For the credentials case, have the real
// gateway reject the request rather than synthesizing a 403 in the proxy.
func s3FaultHandler() http.Handler {
	proxy := httputil.NewSingleHostReverseProxy(&url.URL{Scheme: "http", Host: "127.0.0.1:7070"})
	proxy.ModifyResponse = func(resp *http.Response) error {
		r := resp.Request
		if r.Method != "GET" || !strings.HasSuffix(r.URL.Path, "/rootfs.caibx") {
			return nil
		}
		fault, _ := os.ReadFile(storeFault)
		switch string(fault) {
		case "missing":
			if resp.StatusCode != http.StatusNotFound {
				return nil
			}
		case "denied":
			if resp.StatusCode != http.StatusForbidden {
				return nil
			}
		case "read":
			if resp.StatusCode != http.StatusOK || resp.ContentLength < 2 {
				return nil
			}
			// Keep Content-Length intact: the client must see a short body.
			resp.Body = struct {
				io.Reader
				io.Closer
			}{io.LimitReader(resp.Body, resp.ContentLength/2), resp.Body}
		default:
			return nil
		}
		return os.WriteFile(storeFault+".hit", fault, 0600)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "PUT" && strings.Contains(r.URL.Path, "/manifests/") {
			if fault, _ := os.ReadFile(storeFault); string(fault) == "crash" {
				// Drain the request so net/http notices the writer's disconnect.
				// The gateway has the chunks and indexes, but no manifest.
				if _, err := io.Copy(io.Discard, r.Body); err != nil {
					panic(http.ErrAbortHandler)
				}
				fmt.Println("S3-MANIFEST-BLOCKED")
				<-r.Context().Done()
				fmt.Println("S3-WRITER-DISCONNECTED")
				return
			}
		}
		if r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/rootfs.caibx") {
			if fault, _ := os.ReadFile(storeFault); string(fault) == "denied" {
				r.Header.Set("Authorization", strings.Replace(r.Header.Get("Authorization"), "Credential=", "Credential=invalid-", 1))
			}
		}
		proxy.ServeHTTP(w, r)
	})
}

// Race two management processes while the actual owner is still running.
// The simulated switch records the effect but loses its reply. Only the
// driver can kill the owner; this check never supplies evidence for takeover.
func checkPowerOff(ctx context.Context, asset string) error {
	dir, err := os.MkdirTemp("/run", "power-off-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	const probe = `#!/bin/sh
set -eu
: >"ready-$OPERATOR"
until [ -f ready-0 ] && [ -f ready-1 ]; do sleep 1; done
printf '{"asset":"%s","power":"on","observed_unix":%s}' "$1" "$(date +%s)"
`
	const hook = `#!/bin/sh
set -eu
echo "$1" >>calls
[ -f "$1.power-off" ] && echo consumed >>calls
exit 1
`
	if err := os.WriteFile(dir+"/probe", []byte(probe), 0700); err != nil {
		return err
	}
	if err := os.WriteFile(dir+"/hook", []byte(hook), 0700); err != nil {
		return err
	}
	config, err := json.Marshal(map[string]string{"asset": asset, "state_dir": dir, "fence_probe": dir + "/probe", "fence_command": dir + "/hook"})
	if err != nil {
		return err
	}
	run := func(operator int) string {
		cmd := exec.CommandContext(ctx, "/srv-fence", "power-off", asset)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), fmt.Sprintf("OPERATOR=%d", operator))
		cmd.Stdin = strings.NewReader(string(config))
		out, err := cmd.CombinedOutput()
		if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 1 {
			return fmt.Sprintf("unexpected power-off result: %v: %s", err, out)
		}
		return string(out)
	}
	results := make(chan string, 2)
	for i := range 2 {
		go func() { results <- run(i) }()
	}
	first, second := <-results, <-results
	const unknown = "STOP: power-off outcome unknown;"
	const refused = "STOP: cannot reserve host for power-off;"
	if strings.HasPrefix(second, unknown) {
		first, second = second, first
	}
	if !strings.HasPrefix(first, unknown) || !strings.HasPrefix(second, refused) {
		return fmt.Errorf("unexpected power-off race: %q, %q", first, second)
	}
	if retry := run(2); !strings.HasPrefix(retry, refused) {
		return fmt.Errorf("unexpected power-off retry: %q", retry)
	}
	if got, err := os.ReadFile(dir + "/calls"); err != nil || string(got) != asset+"\nconsumed\n" {
		return fmt.Errorf("expected one pre-authorized hook for %s, got %q: %v", asset, got, err)
	}
	return nil
}

// Forward one opaque TCP stream. Only srv-fence handles SSH and the probe.
func runFence(ctx context.Context, manager *tsnet.Server, addr, pin string, args []string) ([]byte, error) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	defer listener.Close()
	go func() {
		local, err := listener.Accept()
		if err != nil {
			return
		}
		defer local.Close()
		remote, err := manager.Dial(ctx, "tcp", addr)
		if err != nil {
			return
		}
		defer remote.Close()
		go func() {
			io.Copy(remote, local)
			remote.Close()
		}()
		io.Copy(local, remote)
	}()
	return invokeFence(ctx, args, map[string]string{"asset": args[1], "fence_probe": "/run/probe", "host_key": pin, "address": listener.Addr().String()})
}

func invokeFence(ctx context.Context, args []string, settings map[string]string, env ...string) ([]byte, error) {
	asset := settings["asset"]
	config, err := json.Marshal(settings)
	if err != nil {
		return nil, err
	}
	// Each invocation must obtain its own observation, including a retry
	// of the same operation after an interrupted promotion.
	dir, err := os.MkdirTemp("", "fence-probe-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	cmd := exec.CommandContext(ctx, "/srv-fence", args...)
	cmd.Env = append(os.Environ(), "PROBE_ASSET="+asset, "PROBE_LOG="+dir+"/observed")
	cmd.Env = append(cmd.Env, env...)
	cmd.Stdin = strings.NewReader(string(config))
	out, err := cmd.CombinedOutput()
	observed, readErr := os.ReadFile(dir + "/observed")
	if readErr != nil || string(observed) != asset+"\n" {
		return out, fmt.Errorf("expected one fresh probe for %s", asset)
	}
	return out, err
}
