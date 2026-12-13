package provision

import (
	"bytes"
	"context"
	"crypto/sha256"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"srv/internal/host"
	"srv/internal/model"
	"srv/internal/storage"
)

// Exercise real subvolumes, reflinks and rename exchange. Only the idle VM
// proof is supplied by the fixture. Import requires a root-owned lock tree.
func TestVolumeBtrfsIntegration(t *testing.T) {
	source, remote := os.Getenv("COLDSTORE_TEST_SOURCE"), os.Getenv("COLDSTORE_TEST_REMOTE")
	if source == "" || remote == "" || os.Geteuid() != 0 {
		t.Skip("requires two disposable Btrfs filesystems as root")
	}
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	backend := func(base string) *Provisioner {
		t.Helper()
		must(storage.RequireBtrfs(base))
		dir, err := os.MkdirTemp(base, "volume-integration-")
		must(err)
		cfg := loadProvisionConfig(t, map[string]string{"SRV_DATA_DIR": filepath.Join(dir, "data")})
		t.Cleanup(func() {
			// Btrfs requires deleting nested disk snapshots before the data subvolume.
			for _, path := range []string{cfg.BackupsDir(), cfg.InstancesDir(), dir} {
				if err := storage.RemoveTree(context.Background(), path); err != nil {
					t.Error(err)
				}
			}
		})
		must(storage.CreateSubvolume(ctx, cfg.DataDir))
		must(os.Chmod(cfg.DataDir, 0755))
		must(os.MkdirAll(cfg.InstancesDir(), 0770))
		must(os.MkdirAll(cfg.StateDir(), 0700))
		lock := filepath.Join(cfg.DataDir, ".host-locks", "payload.lock")
		must(os.Mkdir(filepath.Dir(lock), 0700))
		must(os.WriteFile(lock, nil, 0660))
		must(os.Chmod(lock, 0660))
		return &Provisioner{
			cfg: cfg, store: newProvisionTestStore(t, cfg),
			log:                 slog.New(slog.NewTextHandler(io.Discard, nil)),
			readFilesystemUsage: host.DefaultReadFilesystemUsage,
			vmRunner:            cleanupRunner{verify: func() error { return nil }},
		}
	}
	src, dst := backend(source), backend(remote)
	vm := provisionTestInstance(src.cfg, "demo", model.StateStopped, time.Now().UTC())
	vm.RootFSSizeBytes = 512
	dir := filepath.Join(src.cfg.InstancesDir(), vm.Name)
	must(os.Mkdir(dir, 0770))
	must(storage.CreateSubvolume(ctx, filepath.Dir(vm.RootFSPath)))
	writeVolumeFixture(t, dir, "disk/rootfs.img", "R")
	must(src.store.CreateInstance(ctx, vm))
	change := func(action, id string) { t.Helper(); must(src.ChangeVolume(ctx, vm.Name, action, id, 16<<20)) }
	change("create", "db")
	change("create", "archive")
	change("detach", "archive")
	change("backup", "db")
	digest := func(root, file string) [32]byte {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(root, "volumes", file))
		must(err)
		return sha256.Sum256(data)
	}
	old := digest(dir, "db/backup.img")
	write := func(text string) {
		t.Helper()
		f, err := os.OpenFile(filepath.Join(dir, "volumes/db/data.img"), os.O_WRONLY, 0)
		must(err)
		_, err = f.WriteAt([]byte(text), 0)
		must(f.Close())
		must(err)
	}
	write("before backup")
	db, archive := digest(dir, "db/data.img"), digest(dir, "archive/data.img")
	backup, err := src.CreateBackup(ctx, vm.Name)
	must(err)
	write("after backup")
	change("attach", "archive")
	writeVolumeFixture(t, dir, "disk/rootfs.img", "X")
	_, _, err = src.RestoreBackup(ctx, vm.Name, backup.ID)
	must(err)
	check := func(p *Provisioner) {
		t.Helper()
		root := filepath.Join(p.cfg.InstancesDir(), vm.Name)
		checkVolumeFixture(t, root, "disk/rootfs.img", "R")
		ids, err := p.AttachedVolumes(vm.Name)
		must(err)
		if !slices.Equal(ids, []string{"db"}) || digest(root, "db/data.img") != db || digest(root, "db/backup.img") != old || digest(root, "archive/data.img") != archive {
			t.Fatalf("volume contents or attachments changed at %s: %v", root, ids)
		}
	}
	check(src)
	_, err = src.PrepareMigration(ctx, vm.Name, "remote", "volume-transfer")
	must(err)
	var stream bytes.Buffer
	_, err = src.ExportInstance(ctx, vm.Name, &stream)
	must(err)
	_, _, err = dst.ImportInstance(ctx, model.Actor{}, &stream)
	must(err)
	check(dst)
	must(dst.ChangeVolume(ctx, vm.Name, "restore", "db", 0))
	if digest(filepath.Join(dst.cfg.InstancesDir(), vm.Name), "db/data.img") != old {
		t.Fatal("independent restore failed")
	}
	check(src)
}
