//go:build srv_qemu_lifecycle && linux

package provision

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"srv/internal/model"
	"srv/internal/offsite"
)

// The recovery host has its own Btrfs filesystem, empty VG and runner registry.
// Only the backup disk crosses the reboot, never the original physical volume.
func testManagedRecovery(t *testing.T, p *Provisioner, pool string) {
	t.Run("stopped", func(t *testing.T) { testManagedCapture(t, p, pool, false) })
	t.Run("live", func(t *testing.T) { testManagedCapture(t, p, pool, true) })
}

func testManagedCapture(t *testing.T, p *Provisioner, pool string, live bool) {
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	name := "managed-" + pool
	if live {
		name = "live-" + pool
	}
	actor := model.Actor{UserLogin: "admin", NodeName: "source"}
	addTap := func(name string) {
		t.Helper()
		tap := tapName(name)
		must(exec.Command("ip", "tuntap", "add", "dev", tap, "mode", "tap", "user", "101").Run())
		must(exec.Command("ip", "link", "set", tap, "up").Run())
	}
	// Compare every byte, including filesystem metadata, before the first
	// guest mount on either restore path. The guest also checks file contents.
	digest := func(vm model.Instance, target string) []byte {
		t.Helper()
		vols, err := p.ListVolumes(vm.Name)
		must(err)
		if vm.State != model.StateStopped || !vm.RootFSBinding.Managed() || vm.RootFSBinding.Pool != target ||
			len(vols) != 2 || vols[0].ID != "db" || vols[1].ID != "log" || !vols[0].Attached || !vols[1].Attached ||
			vols[0].Block.Storage != "thin" || vols[1].Block.Storage != "fast" {
			t.Fatalf("unexpected %s placement: %s %s %+v", vm.Name, vm.State, vm.RootFSBinding.Pool, vols)
		}
		h := sha256.New()
		must(p.streamBlock(ctx, vm.Name, rootVolume(vm, vm.RootFSBinding), h))
		for _, v := range vols {
			must(p.streamBlock(ctx, vm.Name, v, h))
		}
		return h.Sum(nil)
	}
	if *phase == "managed" && !live {
		addTap(name)
		p.cfg.ExtraKernelArgs = "quiet rootdisk seed"
		_, err := p.Create(ctx, name, actor, CreateOptions{Storage: pool, GuestNetwork: model.GuestNetworkHost, VCPUCount: 1, MemoryMiB: 128})
		must(err)
		_, err = p.Stop(ctx, name)
		must(err)
		must(p.ChangeVolume(ctx, name, "create", "db", 32<<20, VolumeOptions{Storage: "thin"}))
		must(p.ChangeVolume(ctx, name, "create", "log", 32<<20, VolumeOptions{Storage: "fast"}))
		p.cfg.ExtraKernelArgs = "quiet seed"
		_, err = p.Start(ctx, name)
		must(err)
		_, err = p.Stop(ctx, name)
		must(err)
		p.cfg.ExtraKernelArgs = "quiet update"
		vm, err := p.Start(ctx, name)
		must(err)
		// Host-only readiness needs a fresh nonce and cannot resume. Exercise
		// the runner directly, then return the resumed PID to normal Stop.
		must(p.stopFirecrackerWithState(ctx, vm, StopOptions{SaveState: true}))
		vols, err := p.ListVolumes(name)
		must(err)
		paths := []string{"vg/srv-" + vm.RootFSBinding.Token, "vg/srv-" + vols[0].Block.Token, "vg/srv-" + vols[1].Block.Token}
		checkMode := func(perm byte) {
			t.Helper()
			for _, path := range paths {
				out, err := exec.Command("lvs", "--noheadings", "-o", "lv_attr", path).Output()
				must(err)
				if attr := bytes.TrimSpace(out); len(attr) < 2 || attr[1] != perm {
					t.Fatalf("%s: expected %c, got %s", path, perm, out)
				}
			}
		}
		checkMode('r')
		bootstrap := guestBootstrap{Version: 1, Hostname: name, GuestNetwork: vm.GuestNetwork}
		// Deliberately break one permission without writing to the disk.
		must(exec.Command("lvchange", "-p", "rw", paths[2]).Run())
		if _, err := p.startFirecracker(ctx, &vm, model.MemoryPool{}, bootstrap, false); err == nil || !strings.Contains(err.Error(), "lost write protection") {
			t.Fatalf("expected resume refusal for unprotected data LV, got %v", err)
		}
		must(exec.Command("lvchange", "-p", "r", paths[2]).Run())
		checkMode('r')
		pid, err := p.startFirecracker(ctx, &vm, model.MemoryPool{}, bootstrap, false)
		must(err)
		checkMode('w')
		maps, err := os.ReadFile(fmt.Sprintf("/proc/%d/maps", pid))
		must(err)
		if !bytes.Contains(maps, []byte("/ram-resume/memory")) {
			t.Fatal("managed drives cold booted instead of resuming RAM")
		}
		vm.FirecrackerPID = pid
		// Reproduce a runner crash after unlocking just one disk. A second
		// resume must fail, but discard must finish unlocking all three.
		must(p.stopFirecrackerWithState(ctx, vm, StopOptions{SaveState: true}))
		checkMode('r')
		manifest := filepath.Join(p.cfg.InstancesDir(), name, "ram-state", "state.json")
		data, err := os.ReadFile(manifest)
		must(err)
		must(os.WriteFile(manifest, bytes.Replace(data, []byte(`"LVPhase":"sealed"`), []byte(`"LVPhase":"opening"`), 1), 0600))
		must(exec.Command("lvchange", "-p", "rw", paths[0]).Run())
		if _, err := p.startFirecracker(ctx, &vm, model.MemoryPool{}, bootstrap, false); err == nil || !strings.Contains(err.Error(), "incomplete RAM protection") {
			t.Fatalf("expected interrupted resume refusal, got %v", err)
		}
		p.cfg.ExtraKernelArgs = "quiet verify"
		pid, err = p.startFirecracker(ctx, &vm, model.MemoryPool{}, bootstrap, true)
		must(err)
		checkMode('w')
		vm.FirecrackerPID = pid
		must(p.store.UpdateInstance(ctx, vm))
		vm, err = p.Stop(ctx, name)
		must(err)
		must(os.WriteFile("/disk/"+name+".sha256", digest(vm, pool), 0600))
	}
	if *phase == "managed" {
		var running model.Instance
		if live {
			addTap("source-" + pool)
			addTap(name)
			running = bootManagedClone(t, p, actor, pool, name)
			must(os.WriteFile("/disk/"+name+".nonce", []byte(running.StartRequestID), 0600))
		}
		vault, err := offsite.Open(offsite.Config{Directory: "/disk/chunk-store"})
		must(err)
		generation, err := vault.Create(ctx, name, func(save offsite.SaveDisk) (json.RawMessage, error) {
			return p.CaptureOffsite(ctx, name, nil, save)
		})
		must(err)
		must(vault.Verify(ctx, generation.ID, ValidateOffsite))
		if live {
			checkLiveSource(t, p, running)
		}
		return // Keep the stopped and running sources for the first host snapshot.
	}
	suffix, copyName := ".sha256", "copy-"+pool
	if live {
		suffix, copyName = ".nonce", "copy-live-"+pool
	}
	want, err := os.ReadFile("/backup/" + name + suffix)
	must(err)
	verify := func(vm model.Instance, target string) {
		t.Helper()
		must(p.ApplyVolumeTargets(ctx, vm.Name, map[string]string{"db": "thin", "log": "fast"}))
		if got := digest(vm, target); !live && !bytes.Equal(got, want) {
			t.Fatal("restored disks differ from stopped source", vm.Name)
		}
		addTap(vm.Name)
		p.cfg.ExtraKernelArgs = "quiet verify"
		if live {
			p.cfg.ExtraKernelArgs += " livecheck"
		}
		running, err := p.Start(ctx, vm.Name)
		must(err)
		if running.State != model.StateReady || running.FirecrackerPID <= 1 {
			t.Fatal("restored guest not ready", vm.Name)
		}
		if live {
			text, err := serialTail(running.SerialLogPath)
			must(err)
			for _, dir := range []string{"/", "/db", "/log"} {
				if len(want) == 0 || !strings.Contains(text, "capture "+running.StartRequestID+" "+dir+" "+string(want)) {
					t.Fatalf("%s: missing live generation on %s: %s", vm.Name, dir, text)
				}
			}
		}
		_, err = p.Stop(ctx, vm.Name)
		must(err)
	}
	vault, err := offsite.Open(offsite.Config{Directory: "/backup/chunk-store"})
	must(err)
	backups, err := vault.List(ctx, name)
	must(err)
	if len(backups) != 1 {
		t.Fatal("unexpected offsite generations", backups)
	}
	var vm model.Instance
	must(vault.Restore(ctx, backups[0].ID, func(meta json.RawMessage, load func(string, int64, io.Writer) error) error {
		if _, err := p.RestoreOffsite(ctx, actor, copyName, "", meta, load); err == nil || !strings.Contains(err.Error(), "explicit --storage") {
			return fmt.Errorf("offsite lost managed root requirement: %v", err)
		}
		vm, err = p.RestoreOffsite(ctx, actor, copyName, pool, meta, load)
		return err
	}))
	verify(vm, pool)
	archive, err := os.Open("/disk/" + name + ".zst")
	must(err)
	defer archive.Close()
	other := "thin"
	if pool == "thin" {
		other = "fast"
	}
	vm, info, err := p.ImportInstanceWithOptions(ctx, actor, archive, ImportOptions{RestoreVM: name, Storage: other})
	must(err)
	if !info.ManagedRoot {
		t.Fatal("external restore lost managed root marker")
	}
	verify(vm, other)
}
