//go:build srv_qemu_lifecycle && linux

package provision

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"
	"srv/internal/model"
	"srv/internal/vmrunner"
)

func checkLVSnapshot(t *testing.T, generation, id, image string, size int64) vmrunner.QEMUBackupSample {
	t.Helper()
	path := vmrunner.QEMUBackupSamplePath(generation, id)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(id, err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	var sample vmrunner.QEMUBackupSample
	if err := json.Unmarshal(data, &sample); err != nil {
		t.Fatal(err)
	}
	if err := checkImageSize(image, size); err != nil {
		t.Fatal(err)
	}
	if got, err := diskDigest(t.Context(), image); err != nil || got != fmt.Sprintf("%x", sample.SHA256) {
		t.Fatalf("%s/%s: published digest %s, snapshot %x: %v", generation, id, got, sample.SHA256, err)
	}
	return sample
}

func testRootFSLifecycle(t *testing.T, p *Provisioner, pool string) {
	ctx := t.Context()
	name := "root-" + pool
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	// Like the import fixture, supply the TAP normally created by the network helper.
	tap := tapName(name)
	must(exec.Command("ip", "tuntap", "add", "dev", tap, "mode", "tap", "user", "101").Run())
	must(exec.Command("ip", "link", "set", tap, "up").Run())
	p.cfg.ExtraKernelArgs = "quiet rootdisk seed"
	vm, err := p.Create(ctx, name, model.Actor{UserLogin: "admin", NodeName: "source"}, CreateOptions{
		Storage: pool, GuestNetwork: model.GuestNetworkHost, VCPUCount: 1, MemoryMiB: 128,
	})
	must(err)
	var proof string
	checkBoot := func(vm model.Instance, target string, size int64) {
		t.Helper()
		if vm.State != model.StateReady || vm.FirecrackerPID <= 1 || vm.RootFSSizeBytes != size {
			t.Fatalf("%s: state=%s pid=%d size=%d", target, vm.State, vm.FirecrackerPID, vm.RootFSSizeBytes)
		}
		binding := vm.RootFSBinding
		_, err := os.Stat(vm.RootFSPath)
		if target == "btrfs" {
			must(err)
			if binding != (model.RootFSBinding{}) {
				t.Fatal("image still bound to an LV")
			}
		} else if !os.IsNotExist(err) || !binding.Valid() || binding.Pool != target {
			t.Fatalf("expected only a valid %s LV, pool=%q image stat=%v", target, binding.Pool, err)
		}
		text, err := serialTail(vm.SerialLogPath)
		must(err)
		match := regexp.MustCompile(`root-proof ` + regexp.QuoteMeta(vm.StartRequestID) + ` ([a-f0-9]{32} [a-f0-9]{64})`).FindStringSubmatch(text)
		if len(match) == 0 || strings.HasPrefix(match[1], strings.Repeat("0", 32)) {
			t.Fatalf("%s: missing guest filesystem proof: %s", target, text)
		}
		if proof != "" && match[1] != proof {
			t.Fatalf("%s: ext4 UUID or data changed: got %s, want %s", target, match[1], proof)
		}
		proof = match[1]
		_, err = p.Stop(ctx, name)
		must(err)
	}
	if _, err := p.MoveRootFS(ctx, name, "btrfs"); err == nil {
		t.Fatal("moved running rootfs")
	}
	checkBoot(vm, pool, 32<<20)
	const grown = 64 << 20
	_, err = p.Resize(ctx, name, CreateOptions{RootFSSizeBytes: grown})
	must(err)
	_, err = p.CheckRootFS(ctx, name)
	must(err)
	if _, err := p.Resize(ctx, name, CreateOptions{RootFSSizeBytes: 32 << 20}); err == nil {
		t.Fatal("accepted rootfs shrink")
	}
	p.cfg.ExtraKernelArgs = "quiet rootdisk update"
	vm, err = p.Start(ctx, name)
	must(err)
	checkBoot(vm, pool, grown)
	p.cfg.ExtraKernelArgs = "quiet rootdisk verify"
	if pool == "thin" {
		out, err := exec.CommandContext(ctx, "/vmrunner.test", "-test.v", "-test.run=^TestQEMUReservationCrash$").CombinedOutput()
		if err != nil || !bytes.Contains(out, []byte("LV-RESERVATION recovered")) {
			t.Fatalf("reservation crash test: %v %s", err, out)
		}
		fmt.Print(string(out))
	}
	type generation struct {
		BackupInfo
		stage  string
		digest [sha256.Size]byte
	}
	var backups []generation
	capture := func(stage string) vmrunner.QEMUBackupSample {
		t.Helper()
		b, err := p.CreateBackup(ctx, name)
		must(err)
		m, _, err := p.readBackupManifest(name, b.ID)
		must(err)
		if m.Index == nil || m.lastFullVerification(b.Path).IsZero() {
			t.Fatalf("%s: missing indexed root backup receipt", stage)
		}
		if (m.Instance.FirecrackerPID > 0) != (stage == "live") {
			t.Fatalf("%s: wrong capture state", stage)
		}
		sample := checkLVSnapshot(t, m.Generation, vmrunner.RootClaimID(vm.ID), filepath.Join(b.Path, "disk", backupRootFSName), grown)
		backups = append(backups, generation{b, stage, sample.SHA256})
		fmt.Printf("LV-BACKUP pool=%s stage=%s read=%d discard=%d size=%d thin_delta_us=%d registry_locked_us=%d\n", pool, stage, sample.Read, sample.Discard, grown, sample.Delta.Microseconds(), sample.Registry.Microseconds())
		if pool == "thin" && stage != "first" && stage != "base-deleted" {
			if sample.Read >= grown || sample.Delta <= 0 || sample.Registry < sample.Delta {
				t.Fatalf("%s: expected incremental read and locked comparison", stage)
			}
		} else if sample.Read != grown || sample.Delta != 0 {
			t.Fatalf("%s: expected full read without thin_delta", stage)
		}
		return sample
	}
	capture("first")
	vm, err = p.Start(ctx, name)
	must(err)
	capture("live")
	checkBoot(vm, pool, grown)
	want := capture("stopped")
	checkOrigin := func(b generation) {
		t.Helper()
		got := sha256.New()
		must(p.streamBlock(ctx, name, rootVolume(vm, vm.RootFSBinding), got))
		if !bytes.Equal(b.digest[:], got.Sum(nil)) {
			t.Fatalf("origin LV differs from %s snapshot", b.stage)
		}
	}
	older := backups[len(backups)-1]
	checkOrigin(older)
	if pool == "thin" {
		// Locate aligned random guest data, not filesystem metadata. Work only
		// on the stopped disposable LV and close it before every snapshot.
		payload, err := exec.Command("debugfs", "-R", "cat /proof", filepath.Join(older.Path, "disk", backupRootFSName)).Output()
		must(err)
		if len(payload) != 4<<20 || !strings.HasSuffix(proof, fmt.Sprintf("%x", sha256.Sum256(payload))) {
			t.Fatal("wrong guest proof file")
		}
		const span = 256 << 10
		device := "/dev/vg/srv-" + vm.RootFSBinding.Token
		f, err := os.OpenFile(device, os.O_RDWR|unix.O_EXCL, 0)
		must(err)
		buf := make([]byte, 2*span)
		var off int64
		for ; ; off += span {
			_, err = f.ReadAt(buf, off)
			must(err)
			if bytes.Contains(payload, buf) {
				break
			}
		}
		zero := make([]byte, span)
		if bytes.Equal(buf[:span], zero) || bytes.Equal(buf[span:], zero) {
			t.Fatal("expected two nonzero extents")
		}
		_, err = f.WriteAt(zero, off)
		must(err)
		must(f.Sync())
		discard := [2]uint64{uint64(off + span), span}
		if _, _, errno := unix.Syscall(unix.SYS_IOCTL, f.Fd(), unix.BLKDISCARD, uintptr(unsafe.Pointer(&discard))); errno != 0 {
			t.Fatal(errno)
		}
		_, err = f.ReadAt(buf, off)
		must(err)
		must(f.Close())
		if !bytes.Equal(buf[:span], zero) || !bytes.Equal(buf[span:], zero) {
			t.Fatal("zero write or discard did not clear guest bytes")
		}
		if s := capture("zero-discard"); s.Read != span || s.Discard != span {
			t.Fatal("expected one changed and one unmapped extent")
		}
		writePattern := func(value byte, size int) {
			t.Helper()
			f, err := os.OpenFile(device, os.O_RDWR|unix.O_EXCL, 0)
			must(err)
			_, err = f.WriteAt(bytes.Repeat([]byte{value}, size), off)
			must(err)
			must(f.Sync())
			must(f.Close())
		}
		writePattern(0xa5, 2*span)
		rewrite := capture("rewrite")
		if rewrite.Read != 2*span || rewrite.Discard != 0 || rewrite.SHA256 == want.SHA256 {
			t.Fatal("expected both extents rewritten")
		}
		if s := capture("unchanged"); s.Read != 0 || s.Discard != 0 || s.SHA256 != rewrite.SHA256 {
			t.Fatal("unchanged snapshot required payload or changed digest")
		}
		// Give the newest base distinct bytes so a stale reflink cannot pass
		// as a full read. Retire it before any restore changes LV identity.
		writePattern(0x5a, span)
		base := capture("retire")
		if base.Read != span || base.SHA256 == rewrite.SHA256 {
			t.Fatal("missing final change before base deletion")
		}
		last := len(backups) - 1
		_, err = p.DeleteBackup(ctx, name, backups[last].ID)
		must(err)
		backups = backups[:last]
		if s := capture("base-deleted"); s.SHA256 != base.SHA256 {
			t.Fatal("full read after deleting the base changed the digest")
		}
	}
	for _, b := range backups[:2] {
		_, err = p.DeleteBackup(ctx, name, b.ID)
		must(err)
	}
	// End on the original /proof contents for the subsequent guest boots.
	for i := len(backups) - 1; i >= 2; i-- {
		b := backups[i]
		previous := vm.RootFSBinding
		must(p.VerifyBackup(ctx, name, b.ID))
		vm, _, err = p.RestoreBackup(ctx, name, b.ID)
		must(err)
		if vm.RootFSBinding == previous || vm.RootFSBinding.Pool != pool {
			t.Fatal("restore did not replace LV in original pool")
		}
		checkOrigin(b)
		fmt.Printf("LV-RESTORE pool=%s stage=%s digest=%x\n", pool, b.stage, b.digest)
		_, err = p.DeleteBackup(ctx, name, b.ID)
		must(err)
	}
	vm, err = p.Start(ctx, name)
	must(err)
	checkBoot(vm, pool, grown)
	other := "thin"
	if pool == "thin" {
		other = "fast"
		// Exhaust VG extents without filling the thin pool backing the source.
		must(exec.Command("lvcreate", "-y", "-l", "100%FREE", "-n", "filler", "vg").Run())
		_, moveErr := p.MoveRootFS(ctx, name, other)
		must(exec.Command("lvremove", "-f", "vg/filler").Run())
		if moveErr == nil {
			t.Fatal("created thick target without free extents")
		}
		t.Log("full VG:", moveErr)
		before := vm.RootFSBinding
		vm, err = p.Start(ctx, name)
		must(err)
		if vm.RootFSBinding != before {
			t.Fatal("full VG changed source binding")
		}
		checkBoot(vm, pool, grown)
	}
	targets := []string{"btrfs", pool, other}
	for i, target := range targets {
		size := int64(grown)
		if pool == "thin" && i > 0 {
			size += int64(i) * (12 << 20)
			_, err = p.Resize(ctx, name, CreateOptions{RootFSSizeBytes: size})
			must(err)
		}
		_, err = p.MoveRootFS(ctx, name, target)
		must(err)
		vm, err = p.Start(ctx, name)
		must(err)
		checkBoot(vm, target, size)
		if pool == "thin" {
			// Reuse each portable archive after deleting its source. End in
			// the original pool so the next offline move still changes type.
			var archive bytes.Buffer
			_, err = p.ExportInstance(ctx, name, &archive)
			must(err)
			for j := 1; j <= len(targets); j++ {
				dest := targets[(i+j)%len(targets)]
				_, err = p.Delete(ctx, name)
				must(err)
				_, _, err = p.ImportInstanceWithOptions(ctx, model.Actor{UserLogin: "admin"}, bytes.NewReader(archive.Bytes()), ImportOptions{Storage: dest})
				must(err)
				vm, err = p.Start(ctx, name)
				must(err)
				checkBoot(vm, dest, size)
				t.Logf("portable boot %s -> %s bytes=%d", target, dest, size)
			}
		}
	}
	deleted, err := p.Delete(ctx, name)
	must(err)
	if deleted.State != model.StateDeleted {
		t.Fatal("not deleted", deleted.State)
	}
	lvs, err := exec.Command("lvs", "--noheadings", "-o", "lv_name", "vg").Output()
	must(err)
	if strings.TrimSpace(string(lvs)) != "pool" {
		t.Fatalf("leaked rootfs LVs: %s", lvs)
	}
}
