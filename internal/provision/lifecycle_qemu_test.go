//go:build srv_qemu_lifecycle && linux

package provision

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"srv/internal/model"
	"srv/internal/offsite"
	"srv/internal/storage"
	"srv/internal/store"
	"srv/internal/vmrunner"
)

var phase = flag.String("phase", "", "disposable QEMU host test phase")

func TestQEMULifecycle(t *testing.T) {
	cmdline, err := os.ReadFile("/proc/cmdline")
	if *phase == "" || err != nil || !strings.Contains(string(cmdline), "srv.mode=life-") {
		t.Skip("run via test/qemu/run.py lifecycle")
	}
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(syscall.Setgid(101))
	cfg := loadProvisionConfig(t, map[string]string{"SRV_DATA_DIR": "/disk/data"})
	cfg.GuestReadyTimeout = 10 * time.Second
	cfg.OutboundInterface = "eth0"
	st := newProvisionTestStore(t, cfg)
	p, err := New(cfg, slog.Default(), st)
	must(err)
	p.networkHelper = noopNetworkHelper{}
	const name = "demo"
	const id = "01d5dbaf-90a3-43c5-a3c3-431590e772fd"
	createVM := func(name, id string) model.Instance {
		t.Helper()
		vm := provisionTestInstance(cfg, name, model.StateStopped, time.Now())
		vm.ID = id
		vm.GuestNetwork = model.GuestNetworkHost
		vm.MemoryMiB, vm.VCPUCount, vm.RootFSSizeBytes = 128, 1, 32<<20
		if *phase == "volumes" {
			vm.MemoryMiB = 256
		}
		vm.KernelPath, vm.InitrdPath = filepath.Join(cfg.ImagesDir(), "old"), ""
		must(os.MkdirAll(filepath.Dir(vm.SerialLogPath), 0770))
		must(storage.CreateSubvolume(ctx, filepath.Dir(vm.RootFSPath)))
		must(exec.Command("cp", "/old.img", vm.RootFSPath).Run())
		must(os.Chmod(vm.RootFSPath, 0660))
		must(st.CreateInstance(ctx, vm))
		return vm
	}
	start := func(mode string) model.Instance {
		t.Helper()
		p.cfg.ExtraKernelArgs = "quiet " + mode
		vm, err := p.Start(ctx, name)
		must(err)
		if vm.State != model.StateReady || vm.FirecrackerPID <= 1 {
			t.Fatal("not ready", vm.State)
		}
		return vm
	}
	stop := func() {
		t.Helper()
		_, err := p.Stop(ctx, name)
		must(err)
	}
	policy := func(restart string, seconds int) {
		t.Helper()
		must(st.SetVMPolicy(ctx, id, store.VMPolicy{Restart: restart, ShutdownSeconds: seconds}))
	}
	reconcile := func() model.Instance {
		t.Helper()
		vm, err := p.ReconcileInstance(ctx, name)
		must(err)
		return vm
	}
	volumeDigest := func() []byte {
		t.Helper()
		digest := sha256.New()
		for _, vol := range []string{"db", "log", "raw"} {
			path := filepath.Join(cfg.InstancesDir(), name, "volumes", vol, "data.img")
			if vol == "raw" && *phase == "a" {
				path = "/dev/vdb"
			}
			f, err := os.Open(path)
			must(err)
			_, err = io.Copy(digest, f)
			must(err)
			must(f.Close())
		}
		return digest.Sum(nil)
	}
	checkFlush := func(vm model.Instance, want bool) {
		t.Helper()
		data, err := exec.Command("debugfs", "-R", "cat /flush", vm.RootFSPath).Output()
		must(err)
		if (strings.TrimSpace(string(data)) == vm.StartRequestID) != want {
			t.Fatalf("unexpected persistent flush marker %q, want flush=%t", data, want)
		}
	}
	exit := func(vm model.Instance, crash bool) {
		t.Helper()
		if crash {
			must(syscall.Kill(vm.FirecrackerPID, syscall.SIGKILL))
		}
		deadline := time.Now().Add(10 * time.Second)
		for processExists(vm.FirecrackerPID) {
			if time.Now().After(deadline) {
				t.Fatal("VMM did not exit")
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	switch *phase {
	case "offsite", "offsite-large", "cow":
		if !strings.Contains(string(cmdline), "srv.mode=life-"+*phase) {
			t.Fatal("requires disposable offsite host")
		}
		// This standalone host runs no gateway service.
		p.SetCleanup("offsite", func(context.Context, model.Instance) error { return nil })
		image := createVM("images", "74d90f96-e503-4495-b9d6-023659fa289e")
		if *phase == "cow" {
			testImageCoW(t, p, image)
			return
		}
		testImageOffsite(t, p, image)
		size := int64(64 << 20)
		if *phase == "offsite-large" {
			size = 100 << 30
		}
		createVM("offsite", id)
		vm, err := p.MoveRootFS(ctx, "offsite", "thin")
		must(err)
		testThinOffsite(t, p, vm, size)
	case "shared":
		// Keep all clones on disk, but boot in sequence so a small nested
		// KVM host can run the same test as a production-sized machine.
		p.cfg.VMNetworkCIDR = "10.0.0.0/26"
		p.cfg.ExtraKernelArgs = "quiet shared"
		var fs syscall.Statfs_t
		used := func() int64 {
			must(exec.Command("btrfs", "filesystem", "sync", "/disk").Run())
			must(syscall.Statfs("/disk", &fs))
			return int64(fs.Blocks-fs.Bfree) * fs.Bsize
		}
		before := used()
		const count = 12
		var elapsed time.Duration
		var parent string
		for n := range count {
			name := fmt.Sprintf("shared-%d", n)
			tap := tapName(name)
			must(exec.Command("ip", "tuntap", "add", "dev", tap, "mode", "tap", "user", "101").Run())
			must(exec.Command("ip", "link", "set", tap, "up").Run())
			started := time.Now()
			vm, err := p.Create(ctx, name, model.Actor{UserLogin: "admin"}, CreateOptions{Kind: model.KindOrb, MemoryMiB: 256, VCPUCount: 1})
			must(err)
			elapsed += time.Since(started)
			if vm.State != model.StateReady {
				t.Fatal(name, vm.State)
			}
			id, err := storage.ValidateDiskSubvolume(ctx, filepath.Dir(vm.RootFSPath))
			must(err)
			if id.ParentUUID == "" || n > 0 && id.ParentUUID != parent {
				t.Fatal("different image ancestry", id)
			}
			parent = id.ParentUUID
			_, err = p.Stop(ctx, name)
			must(err)
		}
		delta := used() - before
		fmt.Printf("ORB-SHARED count=%d bytes=%d mean_create_ms=%d\n", count, delta, (elapsed / count).Milliseconds())
		if delta >= count*(128<<20)/2 {
			t.Fatal("unexpected physical usage", delta)
		}
	case "managed", "recovery":
		if *phase == "managed" && !strings.Contains(string(cmdline), "srv.mode=life-volumes") ||
			*phase == "recovery" && !strings.Contains(string(cmdline), "srv.mode=life-recovery") {
			t.Fatal("requires disposable LVM host")
		}
		p.cfg.VMNetworkCIDR = "10.0.0.0/26"
		for _, pool := range []string{"thin", "fast"} {
			t.Run(*phase+"-"+pool, func(t *testing.T) { testManagedRecovery(t, p, pool) })
		}
	case "rootfs":
		if !strings.Contains(string(cmdline), "srv.mode=life-volumes") {
			t.Fatal("rootfs tests require the disposable volumes host")
		}
		p.SetCleanup("source", func(context.Context, model.Instance) error { return nil })
		for _, pool := range []string{"thin", "fast"} {
			t.Run("rootfs-"+pool, func(t *testing.T) { testRootFSLifecycle(t, p, pool) })
		}
	case "orb", "wake":
		vm := provisionTestInstance(cfg, name, model.StateStopped, time.Now())
		if *phase == "orb" {
			vm.ID, vm.Kind = id, model.KindOrb
			vm.MemoryMiB, vm.VCPUCount, vm.RootFSSizeBytes = 256, 1, 128<<20
			vm.KernelPath, vm.InitrdPath = filepath.Join(cfg.ImagesDir(), "new"), ""
			must(os.MkdirAll(filepath.Dir(vm.SerialLogPath), 0770))
			must(storage.CreateSubvolume(ctx, filepath.Dir(vm.RootFSPath)))
			must(exec.Command("cp", "/new.img", vm.RootFSPath).Run())
			must(os.Chmod(vm.RootFSPath, 0660))
			must(st.CreateInstance(ctx, vm))
			vm = start("seed")
		} else {
			if _, err := p.Start(ctx, name); err == nil {
				t.Fatal("start succeeded despite interrupted hydration")
			}
			if _, err := os.Stat(vm.RootFSPath); !os.IsNotExist(err) {
				t.Fatal("partial disk published", err)
			}
			current, err := st.GetInstance(ctx, name)
			must(err)
			if current.State != model.StateStopped || current.FirecrackerPID != 0 {
				t.Fatal("failed hydration did not preserve stopped state")
			}
			fmt.Println("HYDRATE-INTERRUPTED")
			vm = start("verify")
		}
		text, err := serialTail(vm.SerialLogPath)
		must(err)
		proof := regexp.MustCompile(`orb-proof ([a-f0-9]{64}) ([a-f0-9-]{36})`).FindAllStringSubmatch(text, -1)
		if len(proof) == 0 {
			t.Fatal("missing guest proof", text)
		}
		last := proof[len(proof)-1]
		if *phase == "wake" {
			fmt.Println("ORB-READ", last[1], last[2])
			stop()
			return
		}
		fmt.Println("ORB-WROTE", last[1], last[2])
		// Compress the production OOM case into this 256 MiB guest. The guest
		// fits, but charging a second copy as dirty Btrfs pages hits memory.max.
		const group = "/sys/fs/cgroup/runner/firecracker-vms"
		limit := filepath.Join(group, name, "memory.max")
		must(os.WriteFile(limit, []byte("293601280"), 0600)) // 280 MiB
		_, err = p.StopWithOptions(ctx, name, StopOptions{SaveState: true})
		must(err)
		vm = start("seed")
		maps, err := os.ReadFile(fmt.Sprintf("/proc/%d/maps", vm.FirecrackerPID))
		must(err)
		if !strings.Contains(string(maps), "/ram-resume/memory") {
			t.Fatal("strict save cold-booted instead of resuming RAM")
		}
		maxBytes, err := os.ReadFile(limit)
		must(err)
		if strings.TrimSpace(string(maxBytes)) != "536870912" {
			t.Fatal("unexpected resumed memory limit", string(maxBytes))
		}
		must(os.WriteFile(limit, []byte("293601280"), 0600))
		_, err = p.StopWithOptions(ctx, name, StopOptions{CacheState: true})
		must(err)
		_, err = os.Stat(filepath.Join(cfg.InstancesDir(), name, "ram-state", "state.json"))
		must(err)
		events, err := os.ReadFile(filepath.Join(group, "memory.events"))
		must(err)
		if !strings.Contains(string(events), "\nmax 0\n") || !strings.Contains(string(events), "\noom_kill 0\n") {
			t.Fatal("RAM capture hit the cgroup limit", string(events))
		}
		fmt.Println("RAM-CACHED")
	case "interrupt-db", "interrupt-thin":
		interruptSnapshot(t, p, name, strings.TrimPrefix(*phase, "interrupt-"))
	case "import":
		archive, err := os.Open("/disk/mixed.zst")
		must(err)
		defer archive.Close()
		vm, _, err := p.ImportInstance(ctx, model.Actor{}, archive)
		must(err)
		volumes, err := p.ListVolumes(name)
		must(err)
		if len(volumes) != 4 {
			t.Fatal("missing imported volumes", volumes)
		}
		for _, v := range volumes {
			if v.Block != (vmrunner.BlockVolume{}) || !v.Attached {
				t.Fatal("expected attached portable image", v.ID)
			}
		}
		must(exec.Command("ip", "tuntap", "add", "dev", vm.TapDevice, "mode", "tap", "user", "101").Run())
		must(exec.Command("ip", "link", "set", vm.TapDevice, "up").Run())
		start("mixed verify")
		stop()
		// The frozen generation survived a host reboot. Check the restored
		// files against verified store bytes, including sparse regions.
		vault, err := offsite.Open(offsite.Config{Directory: "/disk/chunk-store"})
		must(err)
		backups, err := vault.List(ctx, name)
		must(err)
		if len(backups) != 2 || backups[0].SourceBytes >= backups[1].SourceBytes {
			t.Fatal("unexpected frozen generations", backups)
		}
		nonce, err := os.ReadFile("/disk/frozen.nonce")
		must(err)
		want := map[string]string{}
		must(vault.Restore(ctx, backups[0].ID, func(meta json.RawMessage, load func(string, int64, io.Writer) error) error {
			_, err := p.RestoreOffsite(ctx, model.Actor{}, "copy", "", meta, func(id string, size int64, dst io.Writer) error {
				h := sha256.New()
				err := load(id, size, io.MultiWriter(dst, h))
				want[id] = fmt.Sprintf("%x", h.Sum(nil))
				return err
			})
			return err
		}))
		for id, path := range map[string]string{"rootfs": "disk/rootfs.img", "volume-db": "volumes/db/data.img", "volume-thin": "volumes/thin/data.img", "volume-log": "volumes/log/data.img"} {
			got, err := diskDigest(ctx, filepath.Join(cfg.InstancesDir(), "copy", path))
			must(err)
			if got != want[id] {
				t.Fatal("offsite restore mismatch", id)
			}
			if id != "volume-db" { // The guest wrote its nonce to the three ext4 disks before the second freeze.
				marker, err := exec.Command("debugfs", "-R", "cat /offsite-delta", filepath.Join(cfg.InstancesDir(), "copy", path)).Output()
				must(err)
				if strings.TrimSpace(string(marker)) != string(nonce) {
					t.Fatal("missing live delta marker", id)
				}
			}
		}
		t.Log("verified direct restore of frozen generation", backups[0].ID)
	case "first", "volumes":
		createVM(name, id)
		if *phase == "volumes" {
			testMixedVolumes(t, p, name, func(mode string) {
				vm := start("mixed " + mode)
				if mode == "update" {
					if _, err := p.StopWithOptions(ctx, name, StopOptions{SaveState: true}); err == nil || !strings.Contains(err.Error(), "attached block volume") {
						t.Fatal("expected strict RAM save rejection", err)
					}
					if after := reconcile(); after.State != model.StateReady || after.FirecrackerPID != vm.FirecrackerPID {
						t.Fatal("rejected RAM save interrupted the guest")
					}
					store, cfg := initializedOffsite(t, "/disk/chunk-store")
					// Lose only the thaw reply and retry on the same running VM.
					opts := cfg.CaptureOptions()
					lost := []string{"/bin/sh", "-c", `nc 10.0.0.2 7000 | { read -r frozen; echo "$frozen"; cat >/tmp/thaw; }`}
					_, err := p.CreateOffsite(ctx, vm, lost, store, cfg.StoreID, opts)
					if !errors.Is(err, ErrThawUnconfirmed) {
						t.Fatal("expected unconfirmed thaw", err)
					}
					reply, err := os.ReadFile("/tmp/thaw")
					must(err)
					published, err := store.List(ctx, name)
					must(err)
					if string(reply) != "THAWED\n" || len(published) != 0 {
						t.Fatalf("lost thaw: reply=%q published=%v", reply, published)
					}
					generation, err := p.CreateOffsite(ctx, vm, []string{"/bin/nc", "10.0.0.2", "7001"}, store, cfg.StoreID, opts)
					must(err)
					if generation.SizeBytes != (32+384+16+32)<<20 || generation.SourceBytes != generation.SizeBytes {
						t.Fatal("incorrect frozen inventory", generation)
					}
					must(store.Verify(ctx, generation.ID, ValidateOffsite))
					// Port 7002 writes a marker on the image root, image log and
					// Thin LV. Only the thick XFS disk needs another full scan.
					next, err := p.CreateOffsite(ctx, vm, []string{"/bin/nc", "10.0.0.2", "7002"}, store, cfg.StoreID, opts)
					must(err)
					if next.ID == generation.ID || next.SizeBytes != generation.SizeBytes || next.SourceBytes >= next.SizeBytes ||
						next.SourceBytes <= 384<<20 || next.Fallback != "volume-db: local delta unavailable" {
						t.Fatal("expected mixed live delta with full XFS read", next)
					}
					must(store.Verify(ctx, next.ID, ValidateOffsite))
					must(os.WriteFile("/disk/frozen.nonce", []byte(vm.StartRequestID), 0600))
					t.Log("verified frozen XFS, thin LV and image disks", generation.ID, next.ID)
					must(p.ChangeVolume(ctx, name, "backup", "thin", 0))
					live, err := p.CreateBackup(ctx, name)
					must(err)
					if len(live.Volumes) != 3 || live.Volumes[0].ID != "db" || live.Volumes[1].ID != "log" || live.Volumes[2].ID != "thin" {
						t.Fatal("wrong online backup inventory", live.Volumes)
					}
					if after := reconcile(); after.State != model.StateReady || after.FirecrackerPID != vm.FirecrackerPID {
						t.Fatal("backup interrupted the guest")
					}
				}
				stop()
			})
			return
		}
		for _, id := range []string{"log", "db"} {
			must(p.ChangeVolume(ctx, name, "create", id, 16<<20))
		}
		boot := func(mode, gen string) string {
			t.Helper()
			vm := start(mode)
			text, err := serialTail(vm.SerialLogPath)
			must(err)
			matches := regexp.MustCompile(`kernel=(\S+) generation=(\S+)`).FindAllStringSubmatch(text, -1)
			if len(matches) == 0 || matches[len(matches)-1][2] != gen {
				t.Fatal("wrong module generation", matches)
			}
			release := matches[len(matches)-1][1]
			t.Log(mode, release, gen)
			stop()
			return release
		}
		old := boot("seed", "old")
		_, err = p.UpgradeKernel(ctx, name, false)
		must(err)
		if boot("update", "new") == old {
			t.Fatal("kernel did not change")
		}
		p.cfg.ExtraKernelArgs = "quiet failboot"
		if _, err = p.Start(ctx, name); !errors.Is(err, errBootFailed) || !strings.Contains(err.Error(), "fixture failure") {
			t.Fatal("expected failed bootstrap", err)
		}
		stop()
		_, err = p.UpgradeKernel(ctx, name, true)
		must(err)
		if boot("verify", "old") != old {
			t.Fatal("wrong rollback kernel")
		}
		policy("no", 0)
		exit(start("verify"), true)
		if reconcile().State != model.StateStopped {
			t.Fatal("restart=no restarted after a crash")
		}
		policy("on-failure", 0)
		exit(start("orderly"), false)
		if reconcile().State != model.StateStopped {
			t.Fatal("orderly shutdown restarted")
		}
		exit(start("verify"), true)
		restarted := reconcile()
		if restarted.State != model.StateReady {
			t.Fatal("crash did not restart")
		}
		exit(restarted, true)
		if reconcile().State != model.StateStopped {
			t.Fatal("backoff skipped")
		}
		state, err := st.VMPolicy(ctx, id)
		must(err)
		if d := state.RestartDue - time.Now().Unix(); d < 15 || d > 30 {
			t.Fatal("unexpected backoff", d)
		}
		t.Log("backoff until", state.RestartDue)
	case "resume":
		vm, err := st.GetInstance(ctx, name)
		must(err)
		if vm.State != model.StateReady {
			t.Fatal("retry did not run")
		}
		exit(vm, true)
		if reconcile().State != model.StateStopped {
			t.Fatal("second backoff skipped")
		}
		state, err := st.VMPolicy(ctx, id)
		must(err)
		if d := state.RestartDue - time.Now().Unix(); d < 45 || d > 60 {
			t.Fatal("second backoff", d)
		}
		stop()
		policy("always", 0)
		exit(start("verify"), true)
		if reconcile().State != model.StateReady {
			t.Fatal("always did not restart after a crash")
		}
		stop()
		if reconcile().State != model.StateStopped {
			t.Fatal("manual stop restarted a running VM")
		}
		exit(start("orderly"), false)
		p.cfg.ExtraKernelArgs = "quiet"
		if reconcile().State != model.StateStopped {
			t.Fatal("always skipped backoff")
		}
		state, err = st.VMPolicy(ctx, id)
		must(err)
		if d := state.RestartDue - time.Now().Unix(); d <= 0 || d > 30 {
			t.Fatal("always did not schedule a restart", d)
		}
		stop()
		if reconcile().State != model.StateStopped {
			t.Fatal("manual stop failed to cancel pending retry")
		}
		for _, seconds := range []int{10, 30} {
			policy("always", seconds)
			vm := start("slow")
			before := time.Now()
			stop()
			elapsed := time.Since(before)
			checkFlush(vm, seconds == 30)
			log, err := serialTail(vm.SerialLogPath)
			must(err)
			_, last, ok := strings.Cut(log, vm.StartRequestID)
			if !ok || !strings.Contains(last, "stopping") || strings.Contains(last, "flushed") != (seconds == 30) ||
				elapsed < time.Duration(min(seconds, 20)-1)*time.Second || elapsed > time.Duration(seconds+5)*time.Second {
				t.Fatal("unexpected shutdown", seconds, elapsed, last)
			}
			t.Log("shutdown", seconds, elapsed)
		}
		// Host-network VMs normally skip RAM caching at the provisioner.
		// Exercise the runner's cache RPC against this real VM directly.
		policy("no", 2)
		vm = start("shortfallback")
		before := time.Now()
		err = p.stopFirecrackerWithState(ctx, vm, StopOptions{CacheState: true})
		elapsed := time.Since(before)
		if err == nil || !strings.Contains(err.Error(), "process did not exit before timeout") || elapsed < 2*time.Second || elapsed >= 6*time.Second || !processExists(vm.FirecrackerPID) {
			t.Fatal("expected short cache timeout with a live guest", elapsed, err)
		}
		exit(vm, false)
		checkFlush(vm, true)
		if reconcile().State != model.StateStopped {
			t.Fatal("VM still running after delayed shutdown")
		}
		fmt.Println("VM-CACHE-SHORT-TIMEOUT", elapsed)
		policy("no", 120)
		vm = start("fallback")
		before = time.Now()
		must(p.stopFirecrackerWithState(ctx, vm, StopOptions{CacheState: true}))
		elapsed = time.Since(before)
		if elapsed < 49*time.Second || reconcile().State != model.StateStopped {
			t.Fatal("cache fallback did not wait for guest shutdown", elapsed)
		}
		checkFlush(vm, true)
		fmt.Println("VM-CACHE-FALLBACK", elapsed)
		policy("always", 120)
		start("slow")
	case "drain":
		before := time.Now()
		must(vmrunner.NewClient(cfg.VMRunnerSocketPath).Drain(ctx))
		vm, err := st.GetInstance(ctx, name)
		must(err)
		log, err := serialTail(vm.SerialLogPath)
		must(err)
		_, last, ok := strings.Cut(log, vm.StartRequestID)
		if !ok || !strings.Contains(last, "flushed") || time.Since(before) < 19*time.Second {
			t.Fatal("runner lost shutdown timeout", last)
		}
		checkFlush(vm, true)
		t.Log("drain", time.Since(before))
	case "a":
		previous, err := st.GetInstance(ctx, name)
		must(err)
		must(p.RestoreInstance(ctx, name))
		running, err := st.GetInstance(ctx, name)
		must(err)
		if running.State != model.StateReady || previous.StartBootID == running.StartBootID {
			t.Fatal("failed host reboot")
		}
		t.Log("VM ready after host reboot")
		backup, err := p.CreateBackup(ctx, name)
		must(err)
		stop()
		start("mutate")
		stop()
		_, _, err = p.RestoreBackup(ctx, name, backup.ID)
		must(err)
		start("verify")
		stop()
		t.Log("guest verified both volumes after live backup and restore")
		// Include a detached device from the mixed guest. Only the source
		// has the physical disk; the destination must receive its bytes.
		original := rawDigest(t)
		must(p.ChangeVolume(ctx, name, "attach", "raw", 0, VolumeOptions{Device: "db"}))
		must(p.ChangeVolume(ctx, name, "detach", "raw", 0))
		for _, token := range []string{"interrupted", "retry"} {
			_, err = p.PrepareMigration(ctx, name, "target", token)
			must(err)
			if _, err = p.Start(ctx, name); err == nil || !strings.Contains(err.Error(), "fenced by migration") {
				t.Fatal("source not fenced", err)
			}
			conn, err := net.DialTimeout("tcp", "192.0.2.2:8888", 5*time.Second)
			must(err)
			defer conn.Close()
			must(conn.SetDeadline(time.Now().Add(time.Minute)))
			if token == "interrupted" {
				r, w := io.Pipe()
				done := make(chan error, 1)
				go func() {
					_, err := p.ExportInstance(ctx, name, w)
					w.CloseWithError(err)
					done <- err
				}()
				_, err = io.CopyN(conn, r, 256<<10)
				must(err)
				r.Close()
				if <-done == nil {
					t.Fatal("truncated export succeeded")
				}
			} else {
				_, err = conn.Write(volumeDigest())
				must(err)
				_, err = p.ExportInstance(ctx, name, conn)
				must(err)
			}
			must(conn.(*net.TCPConn).CloseWrite())
			reply, err := io.ReadAll(conn)
			must(err)
			if string(reply) != token {
				t.Fatal("missing destination confirmation", token)
			}
			_, err = p.FinishMigration(ctx, name, token, token == "interrupted")
			must(err)
			if token == "interrupted" {
				start("verify")
				stop()
				t.Log("source booted after aborted migration")
			}
		}
		if _, err = p.Start(ctx, name); err == nil || !strings.Contains(err.Error(), "fenced by migration") {
			t.Fatal("completed source not fenced", err)
		}
		p.SetCleanup("source", func(context.Context, model.Instance) error { return nil })
		deleted, err := p.Delete(ctx, name)
		must(err)
		if deleted.State != model.StateDeleted {
			t.Fatal("completed source not deleted", deleted.State)
		}
		// A different VM must be able to claim the same physical device.
		next := createVM("reclaim", "dc96af4f-bf3d-4d1f-8baf-656adf60bbcd")
		must(p.ChangeVolume(ctx, next.Name, "attach", "raw", 0, VolumeOptions{Device: "db"}))
		if rawDigest(t) != original {
			t.Fatal("migration, source deletion or reclaim modified RAW")
		}
	case "b":
		listener, err := net.Listen("tcp", "192.0.2.2:8888")
		must(err)
		defer listener.Close()
		fmt.Println("LISTENING")
		conn, err := listener.Accept()
		must(err)
		defer conn.Close()
		if _, _, err = p.ImportInstance(ctx, model.Actor{}, conn); err == nil {
			t.Fatal("accepted incomplete migration")
		}
		if _, err = st.GetInstance(ctx, name); !errors.Is(err, sql.ErrNoRows) {
			t.Fatal("partial target", err)
		}
		_, err = io.WriteString(conn, "interrupted")
		must(err)
		conn.Close()
		conn, err = listener.Accept()
		must(err)
		defer conn.Close()
		want := make([]byte, sha256.Size)
		_, err = io.ReadFull(conn, want)
		must(err)
		imported, info, err := p.ImportInstance(ctx, model.Actor{}, conn)
		must(err)
		receipt, err := st.GetImportReceipt(ctx, imported.ID)
		must(err)
		if imported.ID == id || imported.Name != name || receipt.SourceInstanceID != id || receipt.Phase != "imported" || receipt.Token != "retry" || info.MigrationToken != "retry" {
			t.Fatal("invalid migration identity", receipt)
		}
		if string(volumeDigest()) != string(want) {
			t.Fatal("volume checksum mismatch")
		}
		vols, err := p.ListVolumes(name)
		must(err)
		if len(vols) != 3 || vols[2].ID != "raw" || vols[2].Attached || vols[2].Block.Token != "" {
			t.Fatal("lost detached raw image", vols)
		}
		must(exec.Command("ip", "tuntap", "add", "dev", imported.TapDevice, "mode", "tap", "user", "101").Run())
		must(exec.Command("ip", "link", "set", imported.TapDevice, "up").Run())
		start("verify")
		stop()
		t.Logf("destination booted, verified db and log, SHA-256 %x", want)
		_, err = io.WriteString(conn, "retry")
		must(err)
	default:
		t.Fatal("unknown test phase", *phase)
	}
}
