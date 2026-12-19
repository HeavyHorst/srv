package provision

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"srv/internal/host"
	"srv/internal/model"
	"srv/internal/storage"
)

func volumeFixture(t *testing.T) (*Provisioner, string) {
	t.Helper()
	cfg := loadProvisionTestConfig(t, nil)
	st := newProvisionTestStore(t, cfg)
	inst := provisionTestInstance(cfg, "demo", model.StateStopped, time.Now())
	if err := st.CreateInstance(t.Context(), inst); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(cfg.InstancesDir(), inst.Name)
	if err := os.MkdirAll(dir, 0770); err != nil {
		t.Fatal(err)
	}
	return &Provisioner{cfg: cfg, store: st, vmRunner: cleanupRunner{verify: func() error { return nil }}}, dir
}

func TestVolumeCreateRespectsRuntimeFloor(t *testing.T) {
	p, dir := volumeFixture(t)
	p.readFilesystemUsage = func(string) (host.FilesystemUsage, error) {
		if release, err := p.payloadAdmission.Reserve(storage.Cutover{}); err == nil {
			release()
			t.Fatal("cutover admitted while volume creation owns payload")
		}
		return host.FilesystemUsage{Available: storage.DiskRuntimeFloorBytes - 1}, nil
	}
	create := func() error { return p.ChangeVolume(t.Context(), "demo", "create", "data", 16<<20) }
	release, err := p.payloadAdmission.Reserve(storage.Cutover{})
	if err != nil {
		t.Fatal(err)
	}
	err = create()
	release()
	if err == nil || !strings.Contains(err.Error(), "cutover in progress") {
		t.Fatalf("volume creation during reservation: %v", err)
	}
	if err := create(); err == nil || !strings.Contains(err.Error(), "runtime floor") {
		t.Fatal(err)
	}
	release, err = p.payloadAdmission.Reserve(storage.Cutover{})
	if err != nil {
		t.Fatal("failed volume creation leaked admission", err)
	}
	release()
	if _, err := os.Stat(filepath.Join(dir, "volumes")); !os.IsNotExist(err) {
		t.Fatal("unexpected allocation", err)
	}
}

func TestVolumeLifecycle(t *testing.T) {
	if _, err := exec.LookPath("mkfs.ext4"); err != nil {
		t.Skip(err)
	}
	p, dir := volumeFixture(t)
	change := func(action string) error { return p.ChangeVolume(t.Context(), "demo", action, "data-1", 16<<20) }
	if err := change("create"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "volumes", "data-1", "data.img")
	read := func(path string) string {
		t.Helper()
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		var magic [2]byte
		if _, err := f.ReadAt(magic[:], 1024+56); err != nil {
			t.Fatal(err)
		}
		return string(magic[:])
	}
	if read(path) != "\x53\xef" {
		t.Fatal("missing ext superblock")
	}
	if ids, err := p.AttachedVolumes("demo"); err != nil || !slices.Equal(ids, []string{"data-1"}) {
		t.Fatalf("attached: %v %v", ids, err)
	}
	for _, action := range []string{"create", "restore", "delete"} {
		if err := change(action); err == nil {
			t.Fatalf("unexpected success: %s", action)
		}
	}
	// The test filesystem need not support Btrfs reflinks.
	original := reflinkCloneFile
	t.Cleanup(func() { reflinkCloneFile = original })
	clone := func(ctx context.Context, src, dst string) error {
		return exec.CommandContext(ctx, "cp", src, dst).Run()
	}
	reflinkCloneFile = clone
	if err := change("backup"); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteAt([]byte("xx"), 1024+56)
	if err := errors.Join(err, f.Close()); err != nil {
		t.Fatal(err)
	}
	reflinkCloneFile = func(_ context.Context, _, dst string) error {
		return errors.Join(os.WriteFile(dst, []byte("partial"), 0600), errors.New("clone failed"))
	}
	for _, action := range []string{"backup", "restore"} {
		if err := change(action); err == nil || !strings.Contains(err.Error(), "clone failed") {
			t.Fatalf("%s: %v", action, err)
		}
		if read(path) != "xx" || read(filepath.Join(filepath.Dir(path), "backup.img")) != "\x53\xef" {
			t.Fatalf("%s lost data", action)
		}
	}
	reflinkCloneFile = clone
	if err := change("restore"); err != nil || read(path) != "\x53\xef" {
		t.Fatalf("restore: %v", err)
	}
	for _, action := range []string{"detach", "attach", "detach"} {
		if err := change(action); err != nil {
			t.Fatal(err)
		}
		if ids, err := p.AttachedVolumes("demo"); err != nil || (len(ids) == 1) != (action == "attach") {
			t.Fatalf("%s: %v %v", action, ids, err)
		}
	}
	if p.CheckNoVolumes("demo") == nil {
		t.Fatal("detached volume not protected")
	}
	if err := change("delete"); err != nil {
		t.Fatal(err)
	}
	if err := p.CheckNoVolumes("demo"); err != nil {
		t.Fatal(err)
	}
}

func TestVolumeLimitsAndPaths(t *testing.T) {
	p, dir := volumeFixture(t)
	for _, id := range []string{"", "../data", "A", "1data", "a_b", strings.Repeat("a", 32)} {
		if err := p.ChangeVolume(t.Context(), "demo", "create", id, 16<<20); err == nil || !strings.Contains(err.Error(), "invalid volume ID") {
			t.Fatalf("ID %q: %v", id, err)
		}
	}
	root := filepath.Join(dir, "volumes")
	for _, id := range []string{"i", "h", "g", "f", "e", "d", "c", "b", "a"} {
		path := filepath.Join(root, id)
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(path, "data.img"), make([]byte, 512), 0600); err != nil {
			t.Fatal(err)
		}
		if id != "i" {
			if err := os.WriteFile(filepath.Join(path, "attached"), nil, 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	if ids, err := p.AttachedVolumes("demo"); err != nil || strings.Join(ids, "") != "abcdefgh" {
		t.Fatalf("%v %v", ids, err)
	}
	for action, id := range map[string]string{"attach": "i", "create": "j"} {
		if err := p.ChangeVolume(t.Context(), "demo", action, id, 16<<20); err == nil || !strings.Contains(err.Error(), "eight") {
			t.Fatalf("%s: %v", action, err)
		}
	}
	if err := os.Symlink(filepath.Join(root, "a", "data.img"), filepath.Join(root, "i", "backup.img")); err != nil {
		t.Fatal(err)
	}
	if _, err := p.AttachedVolumes("demo"); err == nil {
		t.Fatal("accepted symlink")
	}
	if err := p.ChangeVolume(t.Context(), "demo", "delete", "i", 0); err == nil {
		t.Fatal("deleted invalid volume")
	}
}

func TestVolumeMigrationStartGrant(t *testing.T) {
	p, dir := volumeFixture(t)
	ctx := t.Context()
	inst, err := p.store.GetInstance(ctx, "demo")
	if err != nil {
		t.Fatal(err)
	}
	receipt := model.ImportReceipt{InstanceID: inst.ID, Token: "transfer", Phase: "imported"}
	if err := p.store.PutImportReceipt(ctx, receipt); err != nil {
		t.Fatal(err)
	}
	vol := filepath.Join(dir, "volumes", "data")
	if err := os.MkdirAll(vol, 0700); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{"data.img", "attached"} {
		if err := os.WriteFile(filepath.Join(vol, file), make([]byte, 512), 0600); err != nil {
			t.Fatal(err)
		}
	}
	grant := func() {
		t.Helper()
		if err := p.store.GrantMigrationStart(ctx, inst, receipt.Token, "source", inst.CreatedByUser); err != nil {
			t.Fatal(err)
		}
	}
	consume := func() error {
		return p.store.ConsumeMigrationStart(ctx, inst, receipt.Token, "source", inst.CreatedByUser)
	}
	grant()
	if _, err := p.ListVolumes(inst.Name); err != nil {
		t.Fatal(err)
	}
	if err := consume(); err != nil {
		t.Fatalf("read-only inventory revoked grant: %v", err)
	}
	original := reflinkCloneFile
	t.Cleanup(func() { reflinkCloneFile = original })
	reflinkCloneFile = func(_ context.Context, src, dst string) error {
		if consume() == nil {
			t.Fatal("peer grant still valid during disk copy")
		}
		data, err := os.ReadFile(src)
		if err != nil {
			return err
		}
		return os.WriteFile(dst, data, 0600)
	}
	for _, action := range []string{"detach", "attach", "backup", "restore", "detach", "delete"} {
		grant()
		if err := p.ChangeVolume(ctx, inst.Name, action, "data", 0); err != nil {
			t.Fatalf("%s: %v", action, err)
		}
		if consume() == nil {
			t.Fatalf("peer grant survived %s", action)
		}
		if got, err := p.store.GetImportReceipt(ctx, inst.ID); err != nil || got != receipt {
			t.Fatalf("%s changed permanent receipt: %+v, %v", action, got, err)
		}
	}
}

func TestVolumeFences(t *testing.T) {
	for _, scenario := range []string{"running", "pid", "orb", "idle", "ram-state", "disk-migration.json", "migration", "format"} {
		t.Run(scenario, func(t *testing.T) {
			p, dir := volumeFixture(t)
			ctx := t.Context()
			inst, err := p.store.GetInstance(ctx, "demo")
			if err != nil {
				t.Fatal(err)
			}
			switch scenario {
			case "running":
				inst.State = model.StateReady
			case "pid":
				inst.FirecrackerPID = 123
			case "orb":
				inst.Kind = model.KindOrb
			case "idle":
				p.vmRunner = cleanupRunner{verify: func() error { return errors.New("runtime busy") }}
			case "migration":
				if err := p.store.PutMigration(ctx, model.Migration{InstanceID: inst.ID, Phase: "preparing"}); err != nil {
					t.Fatal(err)
				}
			case "format":
				t.Setenv("PATH", t.TempDir())
			default:
				if err := os.WriteFile(filepath.Join(dir, scenario), nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err := p.store.UpdateInstance(ctx, inst); err != nil {
				t.Fatal(err)
			}
			if err := p.ChangeVolume(ctx, "demo", "create", "data", 16<<20); err == nil {
				t.Fatal("unexpected create success")
			}
			if err := p.CheckNoVolumes("demo"); err != nil {
				t.Fatal(err)
			}
		})
	}
}
