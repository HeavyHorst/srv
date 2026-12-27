package provision

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"srv/internal/config"
	"srv/internal/model"
	"srv/internal/vmrunner"
)

type upgradeRootRunner struct {
	rootRunner
	templateTestBootResolver
	dir    string
	onCopy func()
}

func (r *upgradeRootRunner) CopyBlock(_ context.Context, q vmrunner.BlockRequest, w io.Writer) error {
	if r.onCopy != nil {
		r.onCopy()
	}
	r.requests = append(r.requests, q)
	f, err := os.Open(filepath.Join(r.dir, q.Block.Token))
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.Copy(w, f)
	return err
}

func (r *upgradeRootRunner) WriteVolumeTarget(_ context.Context, q vmrunner.BlockRequest, src io.Reader) error {
	r.requests = append(r.requests, q)
	f, err := os.OpenFile(filepath.Join(r.dir, q.Block.Token), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, src)
	return errors.Join(err, f.Close())
}

func TestManagedUpgradeRejectsOpaqueRootBeforeAllocation(t *testing.T) {
	dir := t.TempDir()
	prepared, journal := filepath.Join(dir, "prepared"), filepath.Join(dir, "journal")
	if err := os.WriteFile(prepared, make([]byte, 4096), 0600); err != nil {
		t.Fatal(err)
	}
	r := &upgradeRootRunner{}
	p := &Provisioner{cfg: loadProvisionTestConfig(t, nil), vmRunner: r}
	i := model.Instance{RootFSBinding: model.RootFSBinding{Pool: "thin", Token: uuid.NewString()}, RootFSSizeBytes: 4096}
	if err := p.switchUpgradeDisk(t.Context(), &i, journal, &upgradeJournal{}, prepared, false); err == nil || !strings.Contains(err.Error(), "ext4") {
		t.Fatalf("expected non-ext4 rejection, got %v", err)
	}
	if len(r.requests) != 0 || absentPath(journal) != nil {
		t.Fatal("invalid root reached allocation or journaling")
	}
}

func prepareManagedUpgrade(t *testing.T, p *Provisioner, i model.Instance) {
	t.Helper()
	base := filepath.Join(p.cfg.ImagesDir(), "new", "base.img")
	kernel := filepath.Join(filepath.Dir(base), "vmlinux")
	templateTestImage(t, base, map[string]string{"usr/lib/modules/new/new.ko": "new"})
	if err := os.WriteFile(kernel, []byte("new kernel"), 0600); err != nil {
		t.Fatal(err)
	}
	p.cfg.Images = map[string]config.Image{i.ImageName(): {Kernel: kernel, RootFS: base}}
	manifest := ""
	for _, path := range []string{base, kernel} {
		digest, err := diskDigest(t.Context(), path)
		if err != nil {
			t.Fatal(err)
		}
		manifest += fmt.Sprintf("%s  %s\n", digest, filepath.Base(path))
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(base), "manifest.txt"), []byte(manifest), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestManagedTemplateAndKernelRollback(t *testing.T) {
	for _, pool := range []string{"thin", "fast"} {
		t.Run(pool, func(t *testing.T) {
			templateTestTools(t)
			ctx := t.Context()
			cfg := loadProvisionTestConfig(t, nil)
			r := &upgradeRootRunner{dir: t.TempDir()}
			r.verify = func() error { return nil }
			p := &Provisioner{cfg: cfg, store: newProvisionTestStore(t, cfg), vmRunner: r}
			i := provisionTestInstance(cfg, "source", model.StateStopped, time.Now())
			i.InitrdPath, i.RootFSSizeBytes = "", 32<<20
			templateTestBootFiles(t, i)
			if err := os.MkdirAll(filepath.Dir(filepath.Dir(i.RootFSPath)), 0700); err != nil {
				t.Fatal(err)
			}
			if err := p.store.CreateInstance(ctx, i); err != nil {
				t.Fatal(err)
			}
			old := model.RootFSBinding{Pool: pool, Token: uuid.NewString()}
			if err := p.store.UpdateRootFS(ctx, &i, old, "", i.RootFSSizeBytes); err != nil {
				t.Fatal(err)
			}
			source := filepath.Join(r.dir, old.Token)
			templateTestImage(t, source, map[string]string{"etc/machine-id": "original", "usr/lib/modules/old/old.ko": "old", "home/user/data": "guest"})
			actor := model.Actor{UserLogin: i.CreatedByUser}
			r.onCopy = func() {
				if !p.admissionMu.TryLock() {
					t.Fatal("template transfer held global admission lock")
				}
				p.admissionMu.Unlock()
			}
			if err := p.CreateTemplate(ctx, i.Name, "prepared", actor); err != nil {
				t.Fatal(err)
			}
			r.onCopy = nil
			dir, m, err := p.readTemplate("prepared", actor)
			if err != nil {
				t.Fatal(err)
			}
			clone := filepath.Join(t.TempDir(), "disk", "rootfs.img")
			if err := p.cloneInstanceDisk(ctx, templateDiskPath(dir, m), clone, true); err != nil {
				t.Fatal(err)
			}
			if err := p.DeleteTemplate(ctx, "prepared", actor); err != nil {
				t.Fatal(err)
			}
			assertEmptyMachineID(t, clone)
			check := func(path, file, want string) {
				t.Helper()
				d := templateDisk{ctx: ctx, path: path}
				if got, err := d.command("cat", file); err != nil || got != want {
					t.Fatalf("%s: got %q, %v", file, got, err)
				}
			}
			check(source, "/etc/machine-id", "original")
			check(clone, "/home/user/data", "guest")
			prepareManagedUpgrade(t, p, i)
			p.networkHelper = cleanupNetwork{verify: func() error { return nil }}
			p.SetCleanup("test", func(context.Context, model.Instance) error { return nil })
			checkDeleteFenced := func(token string) {
				t.Helper()
				n := len(r.requests)
				got, err := p.Delete(ctx, i.Name)
				if err == nil || !strings.Contains(err.Error(), "incomplete kernel upgrade") || got.State != model.StateStopped || got.RootFSBinding.Token != token || len(r.requests) != n {
					t.Fatal("delete did not preserve pending upgrade", got, err)
				}
			}
			r.lose = "create"
			if _, err := p.UpgradeKernel(ctx, i.Name, false); !errors.Is(err, io.ErrUnexpectedEOF) || p.upgradeFence(i.Name) == nil {
				t.Fatal("lost allocation did not fence start", err)
			}
			checkDeleteFenced(old.Token)
			alloc := r.requests[len(r.requests)-1]
			r.lose = ""
			unchanged, err := p.UpgradeKernel(ctx, i.Name, true)
			cancel := r.requests[len(r.requests)-1]
			if err != nil || unchanged.RootFSBinding != old || alloc.Replaces == nil || alloc.Replaces.Token != old.Token || cancel.Action != "cancel" || cancel.OperationID != alloc.OperationID {
				t.Fatal("wrong pre-switch recovery", alloc, cancel, err)
			}
			r.token = uuid.NewString()
			upgraded, err := p.UpgradeKernel(ctx, i.Name, false)
			if err != nil || upgraded.RootFSBinding.Pool != pool || upgraded.RootFSBinding.Token != r.token {
				t.Fatal(upgraded, err)
			}
			live := templateDisk{ctx: ctx, path: filepath.Join(r.dir, r.token)}
			check(live.path, "/usr/lib/modules/new/new.ko", "new")
			if _, err := live.command("rm", "/home/user/data"); err != nil {
				t.Fatal(err)
			}
			r.token, r.lose = uuid.NewString(), "release"
			if _, err := p.UpgradeKernel(ctx, i.Name, true); !errors.Is(err, io.ErrUnexpectedEOF) || p.upgradeFence(i.Name) == nil {
				t.Fatal("lost release did not fence start", err)
			}
			checkDeleteFenced(r.token)
			n := len(r.requests)
			r.lose = ""
			rolled, err := p.UpgradeKernel(ctx, i.Name, true)
			if err != nil || rolled.RootFSBinding.Token != r.token || rolled.RootFSBinding.Pool != pool || len(r.requests) != n+1 || r.requests[n] != r.requests[n-1] || r.requests[n].OperationID == "" || r.requests[n].Block.Token != upgraded.RootFSBinding.Token {
				t.Fatal("wrong post-switch recovery", rolled, err, r.requests)
			}
			live.path = filepath.Join(r.dir, rolled.RootFSBinding.Token)
			check(live.path, "/usr/lib/modules/old/old.ko", "old")
			if _, err := live.command("stat", "/home/user/data"); err == nil {
				t.Fatal("rollback resurrected guest data")
			}
			for _, q := range r.requests {
				if q.Action != "root-capacity" && q.ID != vmrunner.RootClaimID(i.ID) {
					t.Fatal("unexpected data-volume request", q)
				}
			}
		})
	}
}
