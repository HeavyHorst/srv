//go:build srv_qemu_front && linux

package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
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
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"
	"golang.org/x/sys/unix"
	"srv/internal/fence"
	"srv/internal/provision"
	"srv/internal/store"
	"srv/internal/vmrunner"
	"srv/test/qemu/hacopy"
	"tailscale.com/tsnet"
)

func TestHAInventoryLostHold(t *testing.T) {
	resource := os.Getenv("HA_HOLD_RESOURCE")
	if resource == "" {
		t.Skip("HA host only")
	}
	c := vmrunner.NewClient("/run/runner.sock")
	check := func(blocked bool) {
		t.Helper()
		inv, err := c.HAInventory(t.Context(), "thin")
		if err != nil || inv.AllocationUnit <= 0 || (inv.FreeBytes == 0) != blocked || len(inv.Resources) != 1 || inv.Resources[0].ManagedID() != resource {
			t.Fatal("unexpected HA inventory", blocked, inv, err)
		}
	}
	check(false)
	const path = "/disk/srv-block/ha-space-v1.json"
	if err := os.Rename(path, path+".saved"); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := os.Rename(path+".saved", path); err != nil {
			t.Fatal(err)
		}
		check(false)
	}()
	check(true)
}

func TestHARoundInterval(t *testing.T) {
	job := os.Getenv("HA_INTERVAL_JOB")
	if job == "" {
		t.Skip("HA host only")
	}
	db, err := sql.Open("sqlite", "file:/disk/data/state/app.db?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// Use both durable receipts on the source clock. Two slow copies can
	// finish eight seconds apart even when the scheduler never waited.
	var confirmed, started time.Time
	for i, dst := range []*time.Time{&confirmed, &started} {
		var raw string
		err := db.QueryRow(`SELECT json_extract(round_data, ?) FROM ha_operations
			WHERE previous_id=? AND action='precopy-sync' AND phase='completed' AND round=?`,
			[]string{"$.Confirmed", "$.Started"}[i], job, i+1).Scan(&raw)
		if err != nil {
			t.Fatal(err)
		}
		*dst, err = time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			t.Fatal(err)
		}
	}
	if gap := started.Sub(confirmed); gap < 8*time.Second {
		t.Fatalf("second copy started %s after confirmation, want at least 8s", gap)
	}
}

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
	mode := os.Getenv("HA_BACKUP_MODE")
	b := vmrunner.HALiveBackup{Binding: payload.Request, JobID: uuid.NewString(), StoreID: storeID, SeriesID: vm.BackupSeries()}
	if mode != "precopy-final" {
		b.Owner, err = vmrunner.ObserveHALiveOwner(vm.StartRequestID, vm.StartBootID, vm.FirecrackerPID)
		if err != nil {
			t.Fatal(err)
		}
	}
	owner := b.Owner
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
	guest, _, _ := strings.Cut(vm.GuestAddr, "/")
	hook := []string{"/run/ha-hook", guest, "--ha-v1"}
	if strings.HasPrefix(mode, "precopy-") {
		reverseRound(t, c, b, vm.GuestMAC, hook, mode)
		return
	}
	if cut := os.Getenv("HA_CUT"); cut != "" {
		captureCrash(t, c, b, vm.GuestMAC, hook, path, cut, mode)
		return
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("reservation survived runner startup", err)
	}
	if err := c.LiveBackup(ctx, b, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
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
	rows, err := exec.CommandContext(ctx, "lvs", "--noheadings", "-o", "lv_kernel_major,lv_kernel_minor,vg_uuid,lv_uuid,segtype", "vg").Output()
	if err != nil {
		t.Fatal(err)
	}
	lvs := make(map[string]string)
	segments := make(map[string]string)
	for line := range strings.Lines(string(rows)) {
		f := strings.Fields(line)
		if len(f) != 5 {
			t.Fatal("bad lvs row", line)
		}
		lvs[f[0]+":"+f[1]] = strings.ReplaceAll(f[2], "-", "") + ":" + f[3]
		segments[f[3]] = f[4]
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
			want := "linear"
			if mode == "directory" {
				want = "thin"
			}
			if segments[origin.UUID] != want {
				t.Fatalf("origin %d: expected %s, got %s", i, want, segments[origin.UUID])
			}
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
		if !bytes.Equal(data, read()) {
			t.Fatal("reservation changed before restart")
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

	dial := func(t *testing.T, port string) net.Conn {
		t.Helper()
		conn, err := net.DialTimeout("tcp", net.JoinHostPort(guest, port), 3*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		if err := conn.SetDeadline(time.Now().Add(30 * time.Second)); err != nil {
			t.Fatal(err)
		}
		return conn
	}
	// Each probe fsyncs a fresh block on the selected filesystem.
	writeResult := func(t *testing.T, probe net.Conn) string {
		t.Helper()
		line, err := bufio.NewReader(probe).ReadString('\n')
		id, ok := strings.CutPrefix(strings.TrimSuffix(line, "\n"), "WRITTEN ")
		if err != nil || !ok || uuid.Validate(id) != nil {
			t.Fatal("guest write failed", line, err)
		}
		return id
	}
	boot := writeResult(t, dial(t, "7004"))
	inventory := func(cmd string, args ...string) string {
		t.Helper()
		out, err := exec.CommandContext(ctx, cmd, args...).Output()
		if err != nil || len(out) == 0 {
			t.Fatal(cmd, err)
		}
		lines := strings.Split(string(out), "\n")
		slices.Sort(lines)
		return strings.Join(lines, "\n")
	}
	devices := func() string {
		return inventory("lvs", "-a", "--noheadings", "-o", "lv_name,lv_uuid,lv_tags", "vg") +
			inventory("dmsetup", "info", "-c", "--noheadings", "-o", "name,uuid")
	}
	before := devices()
	// Exhaust the admission budget, not the guest's writable blocks. Thin
	// promises count even before allocation; thick COW needs free VG extents.
	args := []string{"-l", "100%FREE", "vg"}
	if mode == "directory" {
		args = []string{"-V", "768M", "-T", "vg/pool"}
	}
	if out, err := exec.CommandContext(ctx, "lvcreate", append([]string{"-y", "-n", "pressure"}, args...)...).CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	b.JobID, b.ManifestID = uuid.NewString(), uuid.NewString()
	at, err := c.CaptureHA(ctx, b, func(context.Context) (func() error, error) {
		return nil, errors.New("unexpected freeze under pressure")
	}, nil)
	if out, e := exec.CommandContext(ctx, "lvremove", "-fy", "vg/pressure").CombinedOutput(); e != nil {
		t.Fatal(e, string(out))
	}
	want := "lost HA operating reserve"
	if mode == "directory" {
		want = "insufficient HA snapshot reserve"
	}
	if !at.IsZero() || !errors.Is(err, vmrunner.ErrBlockRejected) || !strings.Contains(err.Error(), want) {
		t.Fatal("capture did not reject storage pressure before freeze", at, err)
	}
	waitReleased()
	if devices() != before || writeResult(t, dial(t, "7007")) != boot {
		t.Fatal("storage pressure left devices or blocked guest writes")
	}
	b.JobID, b.ManifestID = uuid.NewString(), uuid.NewString()
	started := time.Now()
	at, err = provision.CaptureHALive(ctx, c, b, vm.GuestMAC, hook, nil)
	if err != nil || at.Before(started.Add(-time.Second)) || at.After(time.Now()) {
		t.Fatal("native HA capture", at, err)
	}
	waitReleased()
	if after := devices(); after != before {
		t.Fatalf("native snapshot cleanup changed LV/mapper inventory:\n%s\nvs\n%s", before, after)
	}
	if writeResult(t, dial(t, "7004")) != boot {
		t.Fatal("guest rebooted during capture")
	}

	// Fail the second creation only after the first real snapshot exists.
	b.JobID, b.ManifestID = uuid.NewString(), uuid.NewString()
	wrapper := `#!/bin/sh
case " $* " in
    *" srv-backup-` + b.JobID + `-1 "*)
        test -b /dev/vg/srv-backup-` + b.JobID + `-0 && touch /run/partial
        exit 5 ;;
esac
exec /sbin/lvcreate "$@"
`
	if err := os.WriteFile("/run/lvcreate", []byte(wrapper), 0700); err != nil {
		t.Fatal(err)
	}
	at, err = provision.CaptureHALive(ctx, c, b, vm.GuestMAC, hook, nil)
	if e := os.Remove("/run/lvcreate"); e != nil || err == nil || !at.IsZero() {
		t.Fatal("partial capture", e, at, err)
	}
	waitReleased()
	if _, e := os.Stat("/run/partial"); e != nil || devices() != before || writeResult(t, dial(t, "7004")) != boot {
		t.Fatal("missing partial snapshot or failed rollback", e)
	}
	freeze := func(t *testing.T, conn net.Conn, want string) func() error {
		t.Helper()
		in := bufio.NewReader(conn)
		ids := b.JobID + " " + uuid.NewString()
		sizes := b.Binding.Set.Sizes
		hello := fmt.Sprintf("HA1 %s alpha %s @root:%d db:%d", ids, vm.GuestMAC, sizes[0], sizes[len(sizes)-1])
		exchange := func(send, want string) error {
			if _, err := fmt.Fprintln(conn, send); err != nil {
				return err
			}
			if line, err := in.ReadString('\n'); err != nil || line != want+"\n" {
				return fmt.Errorf("expected %s, got %q: %v", want, line, err)
			}
			return nil
		}
		if err := exchange(hello, "READY "+ids); err != nil {
			t.Fatal(err)
		}
		if want == "READY" {
			if err := conn.Close(); err != nil {
				t.Fatal(err)
			}
			return nil
		}
		freezeID, thawID := ids+" "+uuid.NewString(), ids+" "+uuid.NewString()
		if want == "FROZEN" {
			want += " " + freezeID
		}
		if err := exchange("FREEZE "+freezeID, want); err != nil {
			t.Fatal(err)
		}
		return func() error { return exchange("THAW "+thawID, "THAWED "+thawID) }
	}
	for _, test := range []struct{ port, want string }{{"7000", "READY"}, {"7005", "FLUSH-REJECTED"}, {"7006", "RAW-REJECTED"}} {
		t.Run(test.want, func(t *testing.T) {
			freeze(t, dial(t, test.port), test.want)
			if writeResult(t, dial(t, "7004")) != boot || writeResult(t, dial(t, "7007")) != boot {
				t.Fatal("failed guest release")
			}
		})
	}
	for _, fault := range []string{"reader", "lost-thaw"} {
		b.JobID, b.ManifestID = uuid.NewString(), uuid.NewString()
		root := "/dev/vg/srv-backup-" + b.JobID + "-0"
		var reader *os.File
		confirmed := false
		at, err = c.CaptureHA(ctx, b, func(context.Context) (func() error, error) {
			thaw := freeze(t, dial(t, "7000"), "FROZEN")
			return func() error {
				if err := thaw(); err != nil {
					return err
				}
				confirmed = true
				if fault == "lost-thaw" {
					return errors.New("discard thaw confirmation")
				}
				var e error
				reader, e = os.Open(root)
				return e
			}, nil
		}, nil)
		if err == nil || !at.IsZero() || !confirmed || writeResult(t, dial(t, "7004")) != boot {
			t.Fatal(fault, at, err, confirmed)
		}
		pool := "thick"
		if mode == "directory" {
			pool = "thin"
		}
		for until := time.Now().Add(8 * time.Second); ; time.Sleep(50 * time.Millisecond) {
			inv, e := c.HAInventory(ctx, pool)
			if e == nil && inv.Receipts[op.ResourceID].BackupBlocked {
				break
			}
			if time.Now().After(until) {
				t.Fatal("missing recovery alarm", fault, e)
			}
		}
		probe := b
		probe.ManifestID = ""
		if e := c.LiveBackup(ctx, probe, nil); !errors.Is(e, vmrunner.ErrBlockRejected) {
			t.Fatal("missing recovery fence", fault, e)
		}
		fmt.Println("HA-CAPTURE-BLOCKED", fault)
		var reply string
		if _, e := fmt.Scanln(&reply); e != nil || reply != "continue" || writeResult(t, dial(t, "7004")) != boot || writeResult(t, dial(t, "7007")) != boot {
			t.Fatal("guest stopped during rejected handoff", reply, e)
		}
		// Recovery must not bypass an open reader or a missing thaw receipt.
		data := read()
		if err := c.RecoverHABackups(ctx); err == nil || !bytes.Equal(data, read()) {
			t.Fatal("unsafe recovery", fault, err)
		}
		var proof captureReceipt
		if json.Unmarshal(data, &proof) != nil || proof.JobID != b.JobID {
			t.Fatal("wrong recovery receipt")
		}
		if fault == "reader" {
			if proof.Phase != "cleanup_pending" || reader == nil || reader.Close() != nil {
				t.Fatal("unprotected reader", proof)
			}
			for range 2 {
				if err := c.RecoverHABackups(ctx); err != nil {
					t.Fatal("reader closed but cleanup failed", err)
				}
			}
			waitReleased()
			if devices() != before {
				t.Fatal("incomplete test recovery", fault)
			}
		} else {
			if proof.Phase != "capturing" || len(proof.Origins) != len(disks) {
				t.Fatal("missing thaw fence", proof)
			}
			proof.checkSnapshots(t, len(disks), len(disks), false)
		}
	}
	// Exercise the guest independently, with no host THAW or retry possible.
	for _, test := range []struct{ name, port string }{{"disconnect", "7001"}, {"SIGKILL", "7002"}, {"foreign", "7000"}, {"expiry", "7000"}} {
		t.Run(test.name, func(t *testing.T) {
			conn := dial(t, test.port)
			thaw := freeze(t, conn, "FROZEN")
			start := time.Now()
			// The same pending write must block under FROZEN, then complete
			// without THAW after we cut the connection or kill the helper.
			probes := []net.Conn{dial(t, "7004"), dial(t, "7007")}
			for _, probe := range probes {
				if err := probe.SetReadDeadline(time.Now().Add(250 * time.Millisecond)); err != nil {
					t.Fatal(err)
				}
				if n, err := probe.Read(make([]byte, 1)); n != 0 || !errors.Is(err, os.ErrDeadlineExceeded) {
					t.Fatal("write did not block during freeze", probe.RemoteAddr(), n, err)
				}
				if err := probe.SetReadDeadline(time.Now().Add(30 * time.Second)); err != nil {
					t.Fatal(err)
				}
			}
			switch test.name {
			case "SIGKILL":
				// Keep the protocol socket open until the write succeeds.
				if line, err := bufio.NewReader(dial(t, "7003")).ReadString('\n'); err != nil || line != "KILLED\n" {
					t.Fatal("helper not killed", line, err)
				}
			case "foreign":
				if _, err := fmt.Fprintln(conn, "THAW", b.JobID, uuid.NewString()); err != nil {
					t.Fatal(err)
				}
			case "disconnect":
				if err := conn.Close(); err != nil {
					t.Fatal(err)
				}
			}
			for _, probe := range probes {
				if writeResult(t, probe) != boot {
					t.Fatal("guest rebooted instead of thawing")
				}
			}
			if test.name == "expiry" && (time.Since(start) < 13*time.Second || thaw() == nil) {
				t.Fatal("expired freeze acknowledged or released prematurely")
			}
			if test.name != "expiry" && time.Since(start) >= 10*time.Second {
				t.Fatal("release waited for watchdog deadline")
			}
		})
	}
	// Even after the watchdog deadline, the original guest still owns the
	// uncertain cut. Only normal guest lifecycle operations may clear it.
	var pending captureReceipt
	if json.Unmarshal(read(), &pending) != nil || pending.Phase != "capturing" || pending.JobID != b.JobID || len(pending.Origins) != len(disks) {
		t.Fatal("lost thaw fence disappeared before stop")
	}
	pending.checkSnapshots(t, len(disks), len(disks), false)
	fmt.Println("HA-CAPTURE-STOP", boot)
	var reply string
	if _, err := fmt.Scanln(&reply); err != nil || reply != "continue" {
		t.Fatal("missing guest restart", reply, err)
	}
	waitReleased()
	files, err := filepath.Glob("/var/lib/srv-block/ha-capture-*.json")
	if err != nil || len(files) != 0 || devices() != before {
		t.Fatal("guest restart left snapshots or pool fences", files, err)
	}
	if next := writeResult(t, dial(t, "7004")); next == boot || writeResult(t, dial(t, "7007")) != next {
		t.Fatal("guest did not restart with both writable disks", next)
	}
}

func reverseRound(t *testing.T, c *vmrunner.Client, b vmrunner.HALiveBackup, mac string, hook []string, mode string) {
	ctx := t.Context()
	sizes := b.Binding.Set.Sizes
	disks := b.Binding.Disks
	if len(sizes) != 4 || len(disks) != 4 || disks[1].ID != "archive" || disks[1].Attached ||
		disks[2].ID != "db" || !disks[2].Attached || disks[3].ID != "scratch" || disks[3].Attached {
		t.Fatal("expected root, attached db and detached archive and scratch")
	}
	var dst []*os.File
	var total int64
	for i, name := range []string{"root.raw", "archive.raw", "db.raw", "scratch.raw"} {
		total += sizes[i]
		f, err := os.OpenFile(filepath.Join(os.Getenv("HA_CANDIDATE"), name), os.O_RDWR|unix.O_NOFOLLOW, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() || st.Size() != sizes[i] {
			t.Fatal(name, st, err)
		}
		dst = append(dst, f)
	}
	var cut func()
	if mode == "precopy-kill" {
		cut = func() {
			fmt.Println("HA-PRECOPY first write")
			_ = unix.Kill(os.Getpid(), unix.SIGKILL)
			panic("survived SIGKILL")
		}
	}
	var written int64
	consume := func(src io.Reader) error {
		var err error
		written, err = hacopy.Round(src, dst, sizes, cut)
		return err
	}
	start := time.Now()
	if mode == "precopy-final" {
		// The stopped-owner API pins and rechecks all DRBD minors.
		if err := c.BackupHA(ctx, b.Binding, consume); err != nil {
			t.Fatal(err)
		}
	} else {
		b.ManifestID = uuid.NewString()
		for {
			at, err := provision.CaptureHALive(ctx, c, b, mac, hook, func(_, _ time.Time, stream io.Reader) error {
				// CaptureHA authorizes this callback only after the THAWED receipt.
				return consume(stream)
			})
			// A previous kill can leave the runner finishing cleanup. Retry
			// only an explicit refusal before it acquired the resource lock.
			if at.IsZero() && errors.Is(err, vmrunner.ErrBlockRejected) &&
				strings.Contains(err.Error(), "HA resource busy:") && time.Since(start) < 5*time.Second {
				time.Sleep(100 * time.Millisecond)
				continue
			}
			if err != nil || at.IsZero() {
				t.Fatal(at, err)
			}
			break
		}
	}
	fmt.Println("HA-PRECOPY", written, total, time.Since(start))
}

// Only the disposable cluster fixture may clear an orphan after accounting
// for all of its LVs and independently confirming guest writes.
func clearCaptureFixture(t *testing.T, path, job string) {
	t.Helper()
	files, err := filepath.Glob("/var/lib/srv-block/ha-capture-*.json")
	if err != nil || len(files) != 1 {
		t.Fatal("missing pool fence", files, err)
	}
	var fence struct{ Journal, JobID string }
	data, err := os.ReadFile(files[0])
	if err != nil || json.Unmarshal(data, &fence) != nil || fence.JobID != job || fence.Journal != path {
		t.Fatal("different pool fence", fence, err)
	}
	if err := errors.Join(os.Remove(path), os.Remove(files[0])); err != nil {
		t.Fatal(err)
	}
}

type captureReceipt struct {
	vmrunner.HALiveBackup
	Phase   string
	Origins []struct{ Snapshot, SnapshotUUID string }
}

func captureCrash(t *testing.T, c *vmrunner.Client, b vmrunner.HALiveBackup, mac string, hook []string, path, cut, mode string) {
	ctx := t.Context()
	const saved = "/run/cut-receipt"
	read := func(file string) []byte {
		t.Helper()
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	if mode == "kill" {
		pid, err := strconv.Atoi(os.Getenv("HA_RUNNER_PID"))
		if err != nil || pid <= 1 {
			t.Fatal("missing runner PID")
		}
		tool, index, run := "lvcreate", 0, `/sbin/lvcreate "$@"`
		switch cut {
		case "pending", "streaming":
			index = -1 // Guest adapter or stream consumer kills the runner.
		case "between":
			index, run = 1, ":"
		case "complete":
			index = len(b.Binding.Disks) - 1
		case "cleanup":
			tool, index, run = "lvremove", len(b.Binding.Disks)-1, `/sbin/lvremove "$@"`
		}
		wrapper := fmt.Sprintf(`#!/bin/sh
set -eu
case "$*" in
    *srv-backup-%s-%d*)
        %s
        cp %s %s
        kill -9 %d
        exit 1 ;;
esac
exec /sbin/%s "$@"
`, b.JobID, index, run, path, saved, pid, tool)
		if err := os.WriteFile("/run/"+tool, []byte(wrapper), 0700); err != nil {
			t.Fatal(err)
		}
		b.ManifestID = uuid.NewString()
		var consume func(time.Time, time.Time, io.Reader) error
		if cut == "streaming" {
			consume = func(_, _ time.Time, stream io.Reader) error {
				if _, err := io.CopyN(io.Discard, stream, 4096); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(saved, read(path), 0600); err != nil {
					t.Fatal(err)
				}
				if err := unix.Kill(pid, unix.SIGKILL); err != nil {
					t.Fatal(err)
				}
				_, err := io.Copy(io.Discard, stream)
				return err
			}
		}
		at, err := provision.CaptureHALive(ctx, c, b, mac, hook, consume)
		if err == nil || !at.IsZero() || os.Remove("/run/"+tool) != nil || !bytes.Equal(read(path), read(saved)) {
			t.Fatal("capture survived cut", cut, at, err)
		}
	}
	var proof captureReceipt
	data := read(saved)
	if json.Unmarshal(data, &proof) != nil || proof.Binding.Generation != b.Binding.Generation || proof.Owner != b.Owner || len(proof.Origins) != len(b.Binding.Disks) {
		t.Fatal("different capture after restart", cut)
	}
	phase := "capturing"
	if cut == "cleanup" {
		phase = "cleanup_pending"
	} else if cut == "streaming" {
		phase = "streaming"
	}
	if proof.Phase != phase {
		t.Fatal(cut, proof.Phase)
	}
	blocked := phase == "capturing"
	if mode != "kill" {
		pool := "thick"
		if len(b.Binding.Disks) == 3 {
			pool = "thin"
		}
		inv, err := c.HAInventory(ctx, pool)
		receipt, ok := inv.Receipts[b.Binding.Set.ResourceID]
		if err != nil || !ok || receipt.BackupBlocked != blocked {
			t.Fatal("wrong recovery alarm", cut, receipt, err)
		}
		// Repeating the startup pass must reach the same decision.
		if err := c.RecoverHABackups(ctx); (err != nil) != blocked {
			t.Fatal("inconsistent second recovery", cut, err)
		}
		if blocked {
			if err := c.LiveBackup(ctx, b, nil); !errors.Is(err, vmrunner.ErrBlockRejected) || !bytes.Equal(read(path), data) {
				t.Fatal("unprotected orphan", cut, err)
			}
		} else {
			files, err := filepath.Glob("/var/lib/srv-block/ha-capture-*.json")
			if _, stat := os.Stat(path); !os.IsNotExist(stat) || err != nil || len(files) != 0 {
				t.Fatal("recovery left a fence", cut, stat, files, err)
			}
		}
		for _, port := range []string{"7004", "7007"} {
			conn, err := net.DialTimeout("tcp", net.JoinHostPort(hook[1], port), 3*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			conn.SetReadDeadline(time.Now().Add(5 * time.Second))
			line, err := bufio.NewReader(conn).ReadString('\n')
			conn.Close()
			if err != nil || !strings.HasPrefix(line, "WRITTEN ") {
				t.Fatal("guest still frozen", port, err)
			}
		}
	}
	n := len(proof.Origins)
	recorded := map[string]int{"pending": 0, "created": 0, "between": 1, "complete": n - 1, "cleanup": n, "streaming": n}[cut]
	remaining := map[string]int{"pending": 0, "created": 1, "between": 1, "complete": n, "cleanup": n - 1, "streaming": n}[cut]
	if mode != "kill" && !blocked {
		remaining = 0
	}
	proof.checkSnapshots(t, recorded, remaining, mode == "verify" && blocked)
	if mode != "verify" {
		return
	}
	if blocked {
		clearCaptureFixture(t, path, proof.JobID)
	}
	if err := c.LiveBackup(ctx, b, nil); err != nil {
		t.Fatal("recovery failed", err)
	}
	fmt.Println("HA-CAPTURE-RECOVERED", cut)
}

func (proof captureReceipt) checkSnapshots(t *testing.T, recorded, remaining int, remove bool) {
	t.Helper()
	ctx := t.Context()
	for i, o := range proof.Origins {
		known := i < recorded
		if o.Snapshot != fmt.Sprintf("srv-backup-%s-%d", proof.JobID, i) || (o.SnapshotUUID != "") != known {
			t.Fatal("wrong creation boundary", proof.Phase, o)
		}
		lv := "vg/" + o.Snapshot
		if i >= remaining {
			if _, err := os.Stat("/dev/" + lv); !os.IsNotExist(err) {
				t.Fatal("unexpected remaining device", lv, err)
			}
			continue
		}
		out, err := exec.CommandContext(ctx, "lvs", "--noheadings", "-o", "lv_uuid", lv).Output()
		if err != nil || len(strings.TrimSpace(string(out))) != 38 || known && strings.TrimSpace(string(out)) != o.SnapshotUUID {
			t.Fatal("orphan changed", lv, string(out), err)
		}
		if remove {
			if err := exec.CommandContext(ctx, "lvremove", "-y", lv).Run(); err != nil {
				t.Fatal(err)
			}
		}
	}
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
		limit := 3 * time.Minute
		if _, err := os.Stat("/ha-bench.sh"); err == nil {
			limit = 35 * time.Minute // includes the 30-minute reverse live stream and cleanup
		} else if strings.HasPrefix(strings.TrimPrefix(command, "--json "), "ha sync ") {
			limit = 10 * time.Minute
		}
		ctx, cancel := context.WithTimeout(t.Context(), limit)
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
		if scanner.Text() == "resume-upload" {
			if err := os.Remove(storeFault + ".blocked"); err != nil {
				t.Fatal(err)
			}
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
	case "readback-hit":
		return os.ReadFile(storeFault + ".hit")
	case "wait-upload":
		for deadline := time.Now().Add(90 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
			if _, err := os.Stat(storeFault + ".blocked"); !os.IsNotExist(err) {
				return nil, err
			}
		}
		return nil, errors.New("no live chunk upload")
	case "recover-s3-lock":
		// Only the isolated VersityGW fixture, after all writers are off.
		return nil, os.Remove("/disk/s3/backups/qemu/.lock")
	case "disarm":
		// The monitor may abort before the relay observes resume-upload.
		if fault, err := os.ReadFile(storeFault); err == nil && string(fault) == "hold-monitor" {
			deadline := time.Now().Add(3 * time.Second)
			for {
				if hit, _ := os.ReadFile(storeFault + ".hit"); string(hit) == "hold-monitor" {
					break
				}
				if time.Now().After(deadline) {
					return nil, errors.New("relay did not acknowledge upload release")
				}
				time.Sleep(20 * time.Millisecond)
			}
		}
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
	hold := string(fault) == "hold-publish" || string(fault) == "hold-stop" || string(fault) == "hold-monitor"
	fresh := strings.HasPrefix(string(fault), "get manifests/")
	for {
		request := line(client)
		forward(in, request)
		if request == "end\n" {
			return
		}
		if hold && strings.HasPrefix(request, "put chunks/") {
			// Stop the first chunk body, not the final index or manifest.
			hold = false
			if string(fault) == "hold-stop" {
				// The uploader must disconnect without waiting for our reply.
				if err := os.WriteFile(storeFault+".hit", fault, 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(storeFault+".blocked", nil, 0600); err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(30 * time.Second)
			for {
				if _, err := os.Stat(storeFault + ".blocked"); os.IsNotExist(err) {
					break
				} else if err != nil || time.Now().After(deadline) {
					t.Fatalf("live upload not released: %v", err)
				}
				time.Sleep(50 * time.Millisecond)
			}
			if string(fault) == "hold-stop" {
				return
			}
			if string(fault) == "hold-monitor" {
				// A relay timeout must not masquerade as a monitor abort.
				if err := os.WriteFile(storeFault+".hit", fault, 0600); err != nil {
					t.Fatal(err)
				}
			}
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
		if string(fault) == "readback" && strings.HasPrefix(request, "put manifests/") && reply == "ok\n" {
			// Break only this manifest's readback, including on a new lock.
			// Persist the target before closing the first session; only the
			// fresh confirmation may mark the fault as exercised.
			fault = []byte("get " + strings.Fields(request)[1] + " ")
			if err := os.WriteFile(storeFault, fault, 0600); err != nil {
				t.Fatal(err)
			}
		}
		if (string(fault) == "publish" || string(fault) == "hold-publish") && strings.HasPrefix(request, "put manifests/") && reply == "ok\n" {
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
			if strings.HasPrefix(string(fault), "get manifests/") && strings.HasPrefix(request, string(fault)) {
				body(channel, server, strings.Fields(reply)[1], true)
				if !fresh {
					return
				}
				fault = []byte("readback")
				break
			}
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
