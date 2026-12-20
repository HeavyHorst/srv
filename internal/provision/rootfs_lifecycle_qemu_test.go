//go:build srv_qemu_lifecycle && linux

package provision

import (
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"

	"srv/internal/model"
)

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
	for _, target := range []string{"btrfs", pool, other} {
		_, err = p.MoveRootFS(ctx, name, target)
		must(err)
		vm, err = p.Start(ctx, name)
		must(err)
		checkBoot(vm, target, grown)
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
