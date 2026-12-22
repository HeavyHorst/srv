//go:build srv_qemu_lifecycle && linux

package provision

import (
	"context"
	"crypto/sha256"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"

	"srv/internal/model"
)

// Boot from the published template after deleting its origin, then remove the
// template too. All subsequent boots must use the clone's own disk and kernel.
func bootManagedClone(t *testing.T, p *Provisioner, actor model.Actor, pool, name string) model.Instance {
	t.Helper()
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	p.SetCleanup("source", func(context.Context, model.Instance) error { return nil })
	source := "source-" + pool
	opts := CreateOptions{Storage: pool, GuestNetwork: model.GuestNetworkHost, VCPUCount: 1, MemoryMiB: 128}
	kernel, image := p.cfg.BaseKernelPath, p.cfg.BaseRootFSPath
	p.cfg.BaseKernelPath = filepath.Join(p.cfg.ImagesDir(), "old")
	p.cfg.BaseRootFSPath = filepath.Join(p.cfg.ImagesDir(), "old.img")
	p.cfg.ExtraKernelArgs = "quiet rootdisk seed templatesource"
	origin, err := p.Create(ctx, source, actor, opts)
	p.cfg.BaseKernelPath, p.cfg.BaseRootFSPath = kernel, image
	must(err)
	_, err = p.Stop(ctx, source)
	must(err)
	opts.Template = "template-" + pool
	must(p.CreateTemplate(ctx, source, opts.Template, actor))
	deleted, err := p.Delete(ctx, source)
	must(err)
	if deleted.State != model.StateDeleted {
		t.Fatal("template source still present")
	}
	p.cfg.ExtraKernelArgs = "quiet templateclone update"
	clone, err := p.Create(ctx, name, actor, opts)
	must(err)
	text, err := serialTail(clone.SerialLogPath)
	must(err)
	if clone.RootFSBinding == origin.RootFSBinding || clone.RootFSBinding.Pool != pool ||
		!strings.Contains(text, "template-source "+clone.StartRequestID+" "+origin.StartRequestID) {
		t.Fatalf("clone did not inherit source shutdown marker on a private LV: %s", text)
	}
	_, err = p.Stop(ctx, name)
	must(err)
	must(p.DeleteTemplate(ctx, opts.Template, actor))
	must(p.ChangeVolume(ctx, name, "create", "db", 32<<20, VolumeOptions{Storage: "thin"}))
	must(p.ChangeVolume(ctx, name, "create", "log", 32<<20, VolumeOptions{Storage: "fast"}))
	vols, err := p.ListVolumes(name)
	must(err)
	if len(vols) != 2 {
		t.Fatal("missing data LVs")
	}
	boot := func(mode, generation string, binding model.RootFSBinding) (model.Instance, string) {
		t.Helper()
		p.cfg.ExtraKernelArgs = "quiet " + mode
		vm, err := p.Start(ctx, name)
		must(err)
		text, err := serialTail(vm.SerialLogPath)
		must(err)
		matches := regexp.MustCompile(`kernel=(\S+) generation=(\S+)`).FindAllStringSubmatch(text, -1)
		if vm.State != model.StateReady || vm.RootFSBinding != binding || len(matches) == 0 || matches[len(matches)-1][2] != generation {
			t.Fatalf("%s: unexpected kernel or root: %s", mode, text)
		}
		return vm, matches[len(matches)-1][1]
	}
	switchKernel := func(before model.Instance, rollback bool) model.RootFSBinding {
		t.Helper()
		_, err := p.Stop(ctx, name)
		must(err)
		data := func() string {
			t.Helper()
			current, err := p.ListVolumes(name)
			must(err)
			if len(current) != len(vols) {
				t.Fatal("data LV inventory changed")
			}
			h := sha256.New()
			for i, v := range current {
				if v.Block != vols[i].Block || !v.Attached {
					t.Fatal("data LV replaced", v.ID)
				}
				must(p.streamBlock(ctx, name, v, h))
			}
			return string(h.Sum(nil))
		}
		want := data()
		after, err := p.UpgradeKernel(ctx, name, rollback)
		must(err)
		if after.RootFSBinding.Pool != pool || after.RootFSBinding == before.RootFSBinding || data() != want {
			t.Fatalf("rollback=%t: expected only the root LV to change", rollback)
		}
		return after.RootFSBinding
	}
	old, release := boot("seed", "old", clone.RootFSBinding)
	// update changes /value, /added and /deleted on the root and both LVs.
	upgraded, next := boot("update", "new", switchKernel(old, false))
	if next == release {
		t.Fatal("kernel release did not change")
	}
	running, restored := boot("verify livecapture", "old", switchKernel(upgraded, true))
	if restored != release {
		t.Fatal("wrong rollback kernel", restored, release)
	}
	t.Logf("independent clone %s: %s -> %s -> %s, both data LVs preserved", name, release, next, restored)
	return running
}

func checkLiveSource(t *testing.T, p *Provisioner, before model.Instance) {
	t.Helper()
	after, err := p.ReconcileInstanceRuntime(t.Context(), before.Name)
	if err != nil || after.State != model.StateReady || after.FirecrackerPID <= 1 || after.FirecrackerPID != before.FirecrackerPID || after.StartRequestID != before.StartRequestID {
		t.Fatalf("capture interrupted %s: %s pid=%d err=%v", before.Name, after.State, after.FirecrackerPID, err)
	}
}

// Confirm both live sources survived offsite capture before stopping them.
func TestStopLiveSources(t *testing.T) {
	cmdline, err := os.ReadFile("/proc/cmdline")
	if err != nil || !strings.Contains(string(cmdline), "srv.mode=life-volumes") {
		t.Skip("requires the disposable source host")
	}
	if err := syscall.Setgid(101); err != nil {
		t.Fatal(err)
	}
	cfg := loadProvisionConfig(t, map[string]string{"SRV_DATA_DIR": "/disk/data", "SRV_VM_NETWORK_CIDR": "10.0.0.0/26"})
	p, err := New(cfg, slog.Default(), newProvisionTestStore(t, cfg))
	if err != nil {
		t.Fatal(err)
	}
	p.networkHelper = noopNetworkHelper{}
	for _, name := range []string{"live-thin", "live-fast"} {
		vm, err := p.store.GetInstance(t.Context(), name)
		if err != nil {
			t.Fatal(err)
		}
		checkLiveSource(t, p, vm)
		if _, err := p.Stop(t.Context(), name); err != nil {
			t.Fatal(err)
		}
	}
}
