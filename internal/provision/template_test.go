package provision

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"srv/internal/host"
	"srv/internal/model"
	"srv/internal/storage"
	"srv/internal/vmrunner"
	"tailscale.com/client/tailscale/v2"
)

type templateTestBootResolver struct{}

func (templateTestBootResolver) ResolveBootArtifacts(_ context.Context, req vmrunner.StartRequest) (vmrunner.BootFiles, error) {
	return vmrunner.BootFiles{KernelPath: req.KernelPath, InitrdPath: req.InitrdPath}, nil
}

type templateTestRunner struct {
	noopVMRunner
	templateTestBootResolver
}

func templateTestBootFiles(t *testing.T, inst model.Instance) {
	t.Helper()
	for path, data := range map[string]string{inst.KernelPath: "source-kernel", inst.InitrdPath: "source-initrd"} {
		if path == "" {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
}

func templateTestTools(t *testing.T) {
	t.Helper()
	t.Setenv("PATH", os.Getenv("PATH")+":/usr/sbin:/sbin")
	for _, tool := range []string{"mkfs.ext4", "debugfs", "e2fsck"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " unavailable")
		}
	}
	old := reflinkCloneFile
	t.Cleanup(func() { reflinkCloneFile = old })
	reflinkCloneFile = func(ctx context.Context, src, dest string) error {
		return exec.CommandContext(ctx, "cp", "--sparse=always", src, dest).Run()
	}
}

func templateTestImage(t *testing.T, image string, files map[string]string) {
	t.Helper()
	root := t.TempDir()
	for path, value := range files {
		path = filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(value), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Dir(image), 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(image)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(32 << 20); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("mkfs.ext4", "-q", "-F", "-d", root, image).CombinedOutput(); err != nil {
		t.Fatalf("mkfs: %v %s", err, out)
	}
}

func TestProjectTemplateLifecycleAndIdentityCleanup(t *testing.T) {
	for _, state := range []string{"populated", "absent", "empty"} {
		t.Run(state, func(t *testing.T) {
			templateTestTools(t)
			ctx := context.Background()
			cfg := loadProvisionTestConfig(t, nil)
			st := newProvisionTestStore(t, cfg)
			p := &Provisioner{cfg: cfg, store: st, log: slog.New(slog.NewTextHandler(io.Discard, nil)), vmRunner: templateTestRunner{}}
			inst := provisionTestInstance(cfg, "source", model.StateStopped, time.Now())
			templateTestBootFiles(t, inst)
			actor := model.Actor{UserLogin: inst.CreatedByUser}
			removed := []string{"var/lib/dbus/machine-id", "var/lib/tailscale/tailscaled.state", "var/lib/tailscale/ssh/ssh_host_ed25519_key", "var/lib/tailscale/My Notes Grüße", "var/lib/srv/bootstrap.done", "var/lib/systemd/random-seed", "root/.config/amp/secrets.json", "root/.local/share/amp/session.json", "home/user/.local/share/amp/device-id.json", "home/user/.local/share/amp/secrets.json"}
			kept := []string{"home/user/.amp/bin/amp", "root/.amp/bin/amp", "home/user/.config/amp/settings.json", "home/user/.config/amp/skills/custom/SKILL.md", "home/user/.local/share/amp/prepared-state", "home/user/My Notes Grüße", "home/user/project/.agents/setup", "home/user/project/code.go", "etc/hostname"}
			files := map[string]string{}
			switch state {
			case "populated":
				files["etc/machine-id"] = "payload-etc/machine-id"
			case "empty":
				files["etc/machine-id"] = ""
			}
			for _, path := range append(removed, kept...) {
				files[path] = "payload-" + path
			}
			templateTestImage(t, inst.RootFSPath, files)
			source, err := os.ReadFile(inst.RootFSPath)
			if err != nil {
				t.Fatal(err)
			}
			before := sha256.Sum256(source)
			if err := st.CreateInstance(ctx, inst); err != nil {
				t.Fatal(err)
			}
			if state == "populated" {
				offloadTestDisk(t, p, inst)
			}
			if err := p.CreateTemplate(ctx, inst.Name, "prepared", actor); err != nil {
				t.Fatal(err)
			}
			dir, _, err := p.readTemplate("prepared", actor)
			if err != nil {
				t.Fatal(err)
			}
			disk := filepath.Join(dir, "disk", "rootfs.img")
			for _, path := range removed {
				out, _ := exec.Command("debugfs", "-R", "stat \"/"+path+"\"", disk).CombinedOutput()
				if !strings.Contains(string(out), "File not found") {
					t.Errorf("identity retained at %s: %s", path, out)
				}
			}
			assertEmptyMachineID(t, disk)
			for _, path := range kept {
				out, err := exec.Command("debugfs", "-R", "cat \"/"+path+"\"", disk).Output()
				if err != nil || string(out) != files[path] {
					t.Errorf("prepared file lost %s: %s (%v)", path, out, err)
				}
			}
			source, err = os.ReadFile(inst.RootFSPath)
			if err != nil || sha256.Sum256(source) != before {
				t.Fatal("source modified", err)
			}
			snapshot, err := os.ReadFile(disk)
			if err != nil {
				t.Fatal(err)
			}
			if err := p.CreateTemplate(ctx, inst.Name, "prepared", actor); err != nil {
				t.Fatal("retry", err)
			}
			again, err := os.ReadFile(disk)
			if err != nil || sha256.Sum256(again) != sha256.Sum256(snapshot) {
				t.Fatal("retry changed snapshot")
			}
			if state == "populated" {
				for _, filename := range []string{"vmlinux", "old-initrd"} {
					path := filepath.Join(dir, filename)
					original, err := os.ReadFile(path)
					if err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(path, []byte("wrong boot artifact"), 0600); err != nil {
						t.Fatal(err)
					}
					if err := p.VerifyTemplate(ctx, inst.Name, "prepared", actor); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
						t.Fatal("verification did not reject changed", filename, err)
					}
					if _, err := p.Create(ctx, "corrupt", actor, CreateOptions{Template: "prepared"}); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
						t.Fatal("clone did not reject changed", filename, err)
					}
					if err := os.WriteFile(path, original, 0600); err != nil {
						t.Fatal(err)
					}
				}
			}
			if err := os.Rename(disk, disk+".missing"); err != nil {
				t.Fatal(err)
			}
			if err := p.CreateTemplate(ctx, inst.Name, "prepared", actor); err == nil {
				t.Fatal("retry reported success for a missing published disk")
			}
			if err := os.Rename(disk+".missing", disk); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(dir, dir+".missing"); err != nil {
				t.Fatal(err)
			}
			if err := p.VerifyTemplate(ctx, inst.Name, "prepared", actor); err == nil {
				t.Fatal("verify recreated a missing published template directory")
			}
			if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("verify created a directory")
			}
			if err := os.Rename(dir+".missing", dir); err != nil {
				t.Fatal(err)
			}
			bob := model.Actor{UserLogin: "bob@example.com"}
			if err := p.CreateTemplate(ctx, inst.Name, "other", bob); err == nil {
				t.Fatal("foreign source accepted")
			}
			if _, _, err := p.readTemplate("prepared", bob); err == nil {
				t.Fatal("foreign template visible")
			}
			if err := p.DeleteTemplate(ctx, "prepared", bob); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(disk); err != nil {
				t.Fatal("foreign delete removed template")
			}
			other := provisionTestInstance(cfg, "other", model.StateStopped, time.Now())
			if err := os.MkdirAll(filepath.Dir(other.RootFSPath), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(other.RootFSPath, []byte("other disk"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := st.CreateInstance(ctx, other); err != nil {
				t.Fatal(err)
			}
			if err := p.CreateTemplate(ctx, other.Name, "prepared", actor); err == nil {
				t.Fatal("source collision accepted")
			}
			if _, err := p.PrepareMigration(ctx, other.Name, "destination", "transfer"); err != nil {
				t.Fatal(err)
			}
			if err := p.CreateTemplate(ctx, other.Name, "fenced", actor); err == nil || !strings.Contains(err.Error(), "fenced") {
				t.Fatalf("migration fence: %v", err)
			}
			inst.State = model.StateReady
			if err := st.UpdateInstance(ctx, inst); err != nil {
				t.Fatal(err)
			}
			if err := p.CreateTemplate(ctx, inst.Name, "running", actor); err == nil {
				t.Fatal("running source accepted")
			}
			inst.State = model.StateDeleted
			if err := st.UpdateInstance(ctx, inst); err != nil {
				t.Fatal(err)
			}
			if err := os.RemoveAll(filepath.Dir(inst.RootFSPath)); err != nil {
				t.Fatal(err)
			}
			if _, _, err := p.readTemplate("prepared", actor); err != nil {
				t.Fatal("source deletion lost template", err)
			}
			if err := p.CheckTemplateSource("prepared", inst.ID, actor); err != nil {
				t.Fatal("could not identify template without source VM", err)
			}
			if err := p.DeleteTemplateFromSource(ctx, "prepared", "wrong-source", actor); err == nil {
				t.Fatal("conditional delete accepted the wrong source")
			}
			if _, err := os.Stat(disk); err != nil {
				t.Fatal("conditional delete removed the wrong source's disk", err)
			}
			if err := p.DeleteTemplateFromSource(ctx, "prepared", inst.ID, actor); err != nil {
				t.Fatal(err)
			}
			if err := p.DeleteTemplate(ctx, "prepared", actor); err != nil {
				t.Fatal("repeat delete", err)
			}
			if _, _, err := p.readTemplate("../prepared", actor); err == nil {
				t.Fatal("invalid ID accepted")
			}
		})
	}
}

func TestTemplateSanitizerStripsSSHHostKeysOnlyWhenAsked(t *testing.T) {
	templateTestTools(t)
	for _, strip := range []bool{false, true} {
		image := filepath.Join(t.TempDir(), "rootfs.img")
		templateTestImage(t, image, map[string]string{"etc/machine-id": "identity", "etc/ssh/ssh_host_ed25519_key": "key", "etc/ssh/sshd_config": "keep"})
		if err := sanitizeTemplateDisk(context.Background(), image, strip); err != nil {
			t.Fatal(err)
		}
		key, err := exec.Command("debugfs", "-R", "cat /etc/ssh/ssh_host_ed25519_key", image).Output()
		if err != nil {
			t.Fatal(err)
		}
		config, _ := exec.Command("debugfs", "-R", "cat /etc/ssh/sshd_config", image).Output()
		if (string(key) == "key") == strip || string(config) != "keep" {
			t.Fatalf("strip=%v: host key %q, config %q", strip, key, config)
		}
	}
}

func TestTemplateSanitizerStripsWazuhAgentIdentity(t *testing.T) {
	templateTestTools(t)
	image := filepath.Join(t.TempDir(), "rootfs.img")
	templateTestImage(t, image, map[string]string{
		"etc/machine-id":                                "identity",
		"var/ossec/etc/client.keys":                     "012 vm-a any 0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef\n",
		"var/ossec/etc/shared/merged.mg":                "manager group config",
		"var/ossec/queue/rids/012":                      "counter",
		"var/ossec/queue/diff/local/etc/x/diff":         "diff",
		"var/ossec/queue/fim/db/fim.db":                 "fim",
		"var/ossec/queue/syscollector/db/local.db":      "inventory",
		"var/ossec/queue/sockets/queue":                 "socket",
		"var/ossec/queue/alerts/ar":                     "alerts",
		"var/ossec/queue/logcollector/file_status.json": "offsets",
		"var/ossec/var/run/wazuh-agentd-1.pid":          "1",
		"var/ossec/logs/ossec.log":                      "agent 012 vm-a connected",
		"var/ossec/logs/ossec.json":                     "{}",
		"var/ossec/logs/wazuh/2026/Nov/ossec-19.log.gz": "rotated",
		"var/lib/srv/wazuh-enrolled":                    "hash",
		// Image content the agent needs on every clone.
		"var/ossec/etc/ossec.conf":                                "config",
		"var/ossec/etc/client.keys.example":                       "keep",
		"var/ossec/etc/shared/rootkit_files.txt":                  "keep",
		"var/ossec/bin/wazuh-agentd":                              "binary",
		"var/ossec/queue/fim/keep":                                "keep",
		"var/ossec/logs/active-responses.log":                     "keep",
		"var/lib/srv/other":                                       "keep",
		"etc/systemd/system/multi-user.target.wants/sshd.service": "keep",
	})
	if out, err := exec.Command("debugfs", "-w", "-R", "symlink /etc/systemd/system/multi-user.target.wants/wazuh-agent.service /usr/lib/systemd/system/wazuh-agent.service", image).CombinedOutput(); err != nil {
		t.Fatalf("symlink: %s %v", out, err)
	}
	if err := sanitizeTemplateDisk(context.Background(), image, false); err != nil {
		t.Fatal(err)
	}
	exists := func(path string) bool {
		out, _ := exec.Command("debugfs", "-R", "stat \""+path+"\"", image).CombinedOutput()
		return !strings.Contains(string(out), "File not found")
	}
	for _, path := range []string{
		"/var/ossec/etc/client.keys", "/var/ossec/etc/shared/merged.mg", "/var/ossec/queue/rids",
		"/var/ossec/queue/diff", "/var/ossec/queue/fim/db", "/var/ossec/queue/syscollector/db",
		"/var/ossec/queue/sockets", "/var/ossec/queue/alerts", "/var/ossec/queue/logcollector",
		"/var/ossec/var/run", "/var/ossec/logs/ossec.log", "/var/ossec/logs/ossec.json",
		"/var/ossec/logs/wazuh", "/var/lib/srv/wazuh-enrolled",
		"/etc/systemd/system/multi-user.target.wants/wazuh-agent.service",
	} {
		if exists(path) {
			t.Errorf("template still contains %s", path)
		}
	}
	for _, path := range []string{
		"/var/ossec/etc/ossec.conf", "/var/ossec/etc/client.keys.example", "/var/ossec/etc/shared/rootkit_files.txt",
		"/var/ossec/bin/wazuh-agentd", "/var/ossec/queue/fim/keep", "/var/ossec/queue/syscollector",
		"/var/ossec/logs/active-responses.log", "/var/ossec/var", "/var/lib/srv/other",
		"/etc/systemd/system/multi-user.target.wants/sshd.service",
	} {
		if !exists(path) {
			t.Errorf("template lost %s", path)
		}
	}
	// Images without the agent are unaffected.
	image = filepath.Join(t.TempDir(), "rootfs.img")
	templateTestImage(t, image, map[string]string{"etc/machine-id": "identity", "var/lib/srv/other": "keep"})
	if err := sanitizeTemplateDisk(context.Background(), image, false); err != nil {
		t.Fatal(err)
	}
}

func TestTemplateSanitizerFailsClosed(t *testing.T) {
	templateTestTools(t)
	image := filepath.Join(t.TempDir(), "rootfs.img")
	templateTestImage(t, image, map[string]string{"etc/machine-id": "identity", "var/lib/tailscale/bad\"name": "secret"})
	if err := sanitizeTemplateDisk(context.Background(), image, false); err == nil {
		t.Fatal("unsafe directory entry accepted")
	}
	image = filepath.Join(t.TempDir(), "rootfs.img")
	templateTestImage(t, image, map[string]string{"etc/machine-id": "identity", "root/placeholder": "x"})
	if out, err := exec.Command("debugfs", "-w", "-R", "symlink /root/.config /etc", image).CombinedOutput(); err != nil {
		t.Fatalf("symlink: %s %v", out, err)
	}
	if err := sanitizeTemplateDisk(context.Background(), image, false); err == nil {
		t.Fatal("symlink ancestor accepted")
	}
	bad := filepath.Join(t.TempDir(), "bad.img")
	if err := os.WriteFile(bad, []byte("not ext4"), 0o600); err != nil {
		t.Fatal(err)
	}
	d := templateDisk{ctx: context.Background(), path: bad}
	if _, err := d.command("ls -p", "/"); err == nil {
		t.Fatal("debugfs error with zero exit code accepted")
	}
}

func TestCreateUsesOwnerTemplateWithFreshInstanceIdentity(t *testing.T) {
	templateTestTools(t)
	ctx := context.Background()
	kernel := filepath.Join(t.TempDir(), "vmlinux")
	if err := os.WriteFile(kernel, []byte("kernel"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := loadProvisionTestConfig(t, map[string]string{
		"SRV_BASE_KERNEL": kernel, "SRV_GUEST_AUTH_TAGS": "tag:microvm",
		"TS_TAILNET": "example.com", "TS_CLIENT_SECRET": "test-secret",
	})
	st := newProvisionTestStore(t, cfg)
	p := &Provisioner{cfg: cfg, store: st, tsClient: &tailscale.Client{}, networkHelper: noopNetworkHelper{}, log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		vmRunner:            templateTestRunner{},
		readHostMemoryBytes: func() (int64, error) { return 64 << 30, nil },
		readFilesystemUsage: func(string) (host.FilesystemUsage, error) {
			return host.FilesystemUsage{Total: 128 << 30, Used: 1 << 30, Available: 127 << 30}, nil
		},
	}
	inst := provisionTestInstance(cfg, "source", model.StateStopped, time.Now())
	actor := model.Actor{UserLogin: inst.CreatedByUser}
	templateTestBootFiles(t, inst)
	templateTestImage(t, inst.RootFSPath, map[string]string{"etc/machine-id": "old", "home/user/project/prepared": "prepared"})
	base := storage.ImageBase{Digest: strings.Repeat("a", 64), UUID: "01234567-89ab-cdef-0123-456789abcdef"}
	if err := storage.WriteImageBase(filepath.Dir(inst.RootFSPath), base); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	if err := p.CreateTemplate(ctx, inst.Name, "prepared", actor); err != nil {
		t.Fatal(err)
	}
	// Neither replacing the catalog kernel nor deleting the source's boot files
	// may change the boot pair saved with the template's module tree.
	if err := os.WriteFile(kernel, []byte("new-catalog-kernel"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{inst.KernelPath, inst.InitrdPath} {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.VerifyTemplate(ctx, inst.Name, "prepared", actor); err != nil {
		t.Fatal("source boot files still required", err)
	}
	if _, err := p.Create(ctx, "foreign", model.Actor{UserLogin: "bob"}, CreateOptions{Template: "prepared"}); err == nil {
		t.Fatal("foreign create accepted")
	}
	oldLoop := loopDevicesForPath
	t.Cleanup(func() { loopDevicesForPath = oldLoop })
	loopDevicesForPath = func(string) (string, error) { return "", nil }
	dir, _, err := p.readTemplate("prepared", actor)
	if err != nil {
		t.Fatal(err)
	}
	disk := filepath.Join(dir, "disk", "rootfs.img")
	if got, err := storage.ReadImageBase(filepath.Dir(disk)); err != nil || got != base {
		t.Fatalf("published template lost base provenance: %+v %v", got, err)
	}
	snapshotDisk := storage.SnapshotSubvolume
	t.Cleanup(func() { storage.SnapshotSubvolume = snapshotDisk })
	stop := errors.New("stop test after observing clone, before network and boot")
	observed := false
	storage.SnapshotSubvolume = func(ctx context.Context, src, dest string, readonly bool) error {
		if src != filepath.Dir(disk) {
			t.Fatalf("cloned %q, want template %q", src, disk)
		}
		if readonly {
			t.Fatal("new instance snapshot must be writable")
		}
		if err := snapshotDisk(ctx, src, dest, readonly); err != nil {
			return err
		}
		if dest == filepath.Join(cfg.InstancesDir(), "fresh", "disk") {
			if got, err := storage.ReadImageBase(dest); err != nil || got != base {
				t.Fatalf("template clone lost base provenance: %+v %v", got, err)
			}
			fresh, err := st.GetInstance(ctx, "fresh")
			if err != nil {
				t.Fatal(err)
			}
			for path, want := range map[string]string{fresh.KernelPath: "source-kernel", fresh.InitrdPath: "source-initrd"} {
				data, err := os.ReadFile(path)
				if err != nil || string(data) != want || !strings.HasPrefix(path, filepath.Join(cfg.InstancesDir(), "fresh")+"/") {
					t.Fatalf("clone lost its independent boot pair: %s: %q %v", path, data, err)
				}
			}
			if _, err := (vmrunner.ServerConfig{InstancesDir: cfg.InstancesDir(), ImagesDir: cfg.ImagesDir()}).ResolveBootConfig(vmrunner.StartRequest{Name: "fresh", KernelPath: fresh.KernelPath, InitrdPath: fresh.InitrdPath}); err != nil {
				t.Fatal("runner rejected template clone boot pair", err)
			}
			dest = filepath.Join(dest, "rootfs.img")
			observed = true
			out, err := exec.Command("debugfs", "-R", "cat /home/user/project/prepared", dest).Output()
			if err != nil || string(out) != "prepared" {
				t.Fatalf("prepared project missing: %q %v", out, err)
			}
			assertEmptyMachineID(t, dest)
			return stop
		}
		return nil
	}
	fresh, err := p.Create(ctx, "fresh", actor, CreateOptions{Template: "prepared", RootFSSizeBytes: 32 << 20})
	if !errors.Is(err, stop) || !observed {
		t.Fatalf("clone not reached: %v", err)
	}
	if fresh.ID == "" || fresh.ID == inst.ID || fresh.GuestMAC == inst.GuestMAC || fresh.NetworkCIDR == inst.NetworkCIDR || fresh.TailnetNodeID != "" {
		t.Fatalf("identity reused: %+v", fresh)
	}
	if fresh.KernelPath == kernel || fresh.Image != "arch" {
		t.Fatalf("image contract changed: %+v", fresh)
	}
	// A different catalog identity cannot consume this template, even if its
	// rootfs is otherwise bootable. No external services are reached.
	mismatch := inst
	mismatch.Image = "debian"
	templateTestBootFiles(t, inst)
	if err := st.UpdateInstance(ctx, mismatch); err != nil {
		t.Fatal(err)
	}
	storage.SnapshotSubvolume = snapshotDisk
	if err := p.CreateTemplate(ctx, inst.Name, "debian", actor); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Create(ctx, "wrong-image", actor, CreateOptions{Template: "debian"}); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("image mismatch accepted: %v", err)
	}
}

func TestTemplateCancellationCleansStaging(t *testing.T) {
	templateTestTools(t)
	cfg := loadProvisionTestConfig(t, nil)
	st := newProvisionTestStore(t, cfg)
	p := &Provisioner{cfg: cfg, store: st, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	inst := provisionTestInstance(cfg, "source", model.StateStopped, time.Now())
	actor := model.Actor{UserLogin: inst.CreatedByUser}
	templateTestImage(t, inst.RootFSPath, map[string]string{"etc/machine-id": "original"})
	if err := st.CreateInstance(context.Background(), inst); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "e2fsck"), []byte("#!/bin/sh\nexec sleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := p.CreateTemplate(ctx, inst.Name, "cancelled", actor)
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 3*time.Second {
		t.Fatalf("filesystem check did not respect cancellation: %v (%s)", err, time.Since(start))
	}
	dir, err := p.templatePath("cancelled", actor)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(filepath.Dir(dir))
	if err != nil || len(entries) != 0 {
		t.Fatalf("cancelled snapshot retained staging/publication: %v %v", entries, err)
	}
}

// assertEmptyMachineID checks that a template-derived disk has an empty,
// root-owned, read-only /etc/machine-id: no cloned identity, and no systemd
// first-boot preset run (which a missing file triggers) on the clone.
func assertEmptyMachineID(t *testing.T, disk string) {
	t.Helper()
	out, err := exec.Command("debugfs", "-R", "cat /etc/machine-id", disk).Output()
	if err != nil || len(out) != 0 {
		t.Fatalf("machine-id not empty: %q %v", out, err)
	}
	stat, _ := exec.Command("debugfs", "-R", "stat /etc/machine-id", disk).CombinedOutput()
	if !emptyMachineIDStat.Match(stat) {
		t.Fatalf("machine-id not an empty root-owned 0444 file: %s", stat)
	}
}

func TestDeleteTemplateResumesUnpublishedCleanup(t *testing.T) {
	for _, manifestRemoved := range []bool{false, true} {
		name := "manifest-retained"
		if manifestRemoved {
			name = "manifest-removed"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			cfg := loadProvisionTestConfig(t, nil)
			p := &Provisioner{cfg: cfg}
			actor := model.Actor{UserLogin: "alice@example.com"}
			dir, err := p.templatePath("prepared", actor)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			manifest := []byte(`{"Version":2,"ID":"prepared","Owner":"alice@example.com","SourceID":"source-id","Image":"debian-13"}`)
			if err := os.WriteFile(filepath.Join(dir, "manifest.json"), manifest, 0400); err != nil {
				t.Fatal(err)
			}
			// A published sibling must not be reclaimed with unpublished trash.
			retained := filepath.Join(filepath.Dir(dir), "retained")
			if err := os.Mkdir(retained, 0700); err != nil {
				t.Fatal(err)
			}
			oldRemove := removePathAll
			t.Cleanup(func() { removePathAll = oldRemove })
			removePathAll = func(path string) error {
				if manifestRemoved {
					if err := os.Remove(filepath.Join(path, "manifest.json")); err != nil && !errors.Is(err, os.ErrNotExist) {
						return err
					}
				}
				return os.ErrPermission
			}
			if err := p.DeleteTemplate(ctx, "prepared", actor); !errors.Is(err, os.ErrPermission) {
				t.Fatalf("initial deletion: %v", err)
			}
			if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("failed deletion left template published", err)
			}
			if err := p.DeleteTemplate(ctx, "prepared", actor); !errors.Is(err, os.ErrPermission) {
				t.Fatalf("retry hid outstanding cleanup failure: %v", err)
			}
			removePathAll = oldRemove
			if err := p.DeleteTemplate(ctx, "prepared", model.Actor{UserLogin: "bob@example.com"}); err != nil {
				t.Fatal(err)
			}
			trash, err := filepath.Glob(filepath.Join(filepath.Dir(dir), ".deleted-*"))
			if err != nil || len(trash) != 1 {
				t.Fatal("foreign deletion affected owner's trash", trash, err)
			}
			if err := p.DeleteTemplate(ctx, "prepared", actor); err != nil {
				t.Fatal("resume deletion", err)
			}
			if _, err := os.Stat(trash[0]); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("retry left unpublished trash", err)
			}
			if _, err := os.Stat(retained); err != nil {
				t.Fatal("retry removed published sibling", err)
			}
		})
	}
}
