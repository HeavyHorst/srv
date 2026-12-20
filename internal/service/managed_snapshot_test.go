package service

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"srv/internal/hostbackup"
	"srv/internal/model"
	"srv/internal/provision"
	"srv/internal/store"
	"srv/internal/vmrunner"
)

func TestSnapshotManagedRootInventory(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "instances", "vm")
	inst := model.Instance{Name: "vm", RootFSPath: filepath.Join(dir, "disk", "rootfs.img"),
		RootFSBinding: model.RootFSBinding{Pool: "thin", Token: uuid.NewString()}}
	probe := func(string) (bool, error) { return false, nil }
	if _, err := inventorySnapshotDisks(root, probe, inst); err == nil {
		t.Fatal("accepted missing VM directory")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if disks, err := inventorySnapshotDisks(root, probe, inst); err != nil || len(disks) != 0 {
		t.Fatal(disks, err)
	}
	backup := filepath.Join(root, "backups", "vm", "first")
	writeSparseServiceTestFile(t, filepath.Join(backup, "disk", "rootfs.img"), 512)
	writeSparseServiceTestFile(t, filepath.Join(backup, "volumes", "db", "data.img"), 512)
	probe = func(path string) (bool, error) { return filepath.Dir(path) == backup, nil }
	if disks, err := inventorySnapshotDisks(root, probe, inst); err != nil || strings.Join(disks, ",") != "backups/vm/first/disk,backups/vm/first/volumes" {
		t.Fatal(disks, err)
	}
	for _, name := range []string{"disk", "rootfs.img", "cold-disk.json", "disk-migration.json"} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := inventorySnapshotDisks(root, probe, inst); err == nil {
			t.Fatalf("accepted %s alongside managed root", name)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSnapshotManagedRootRecovery(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	dir := filepath.Join(root, "instances", "vm")
	db, err := store.Open(filepath.Join(root, "state", "app.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	inst := serviceTestInstance("vm", model.StateStopped, time.Now().UTC())
	inst.ID, inst.RootFSSizeBytes = uuid.NewString(), 512
	inst.RootFSPath = "/srv/instances/vm/disk/rootfs.img"
	if err := db.CreateInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	binding := model.RootFSBinding{Pool: "thin", Token: uuid.NewString()}
	if err := db.UpdateRootFS(ctx, &inst, binding, "", 512); err != nil {
		t.Fatal(err)
	}
	inst.State, inst.FirecrackerPID = model.StateReady, 123
	if err := db.UpdateInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	write := func(name, data string) {
		t.Helper()
		path := filepath.Join(dir, "volumes", name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("rootfs/device.json", `{"storage":"fast","fs":"xfs","size_bytes":512,"token":"data"}`)
	write("rootfs/backup.img", strings.Repeat("b", 512))
	write("rootfs/.backup-mirror", "old")
	write("raw/device.json", `{"device":"archive","size_bytes":512,"token":"raw"}`)
	cfg := loadServiceTestConfig(t, nil)
	cfg.VMRunnerSocketPath = serviceTestColdRunner(t, func(w http.ResponseWriter, r *http.Request) {
		var group struct{ Requests []vmrunner.BlockRequest }
		if err := json.NewDecoder(r.Body).Decode(&group); err != nil || len(group.Requests) != 2 ||
			group.Requests[0].ID != vmrunner.RootClaimID(inst.ID) || group.Requests[0].Block.Token != binding.Token ||
			group.Requests[1].ID != "rootfs" || group.Requests[1].Block.Token != "data" {
			t.Errorf("wrong group: %+v, %v", group, err)
		}
		_, _ = w.Write([]byte(strings.Repeat("r", 512) + strings.Repeat("d", 512)))
	})
	p, err := provision.New(cfg, nil, newServiceTestStore(t))
	if err != nil {
		t.Fatal(err)
	}
	if err := p.MaterializeSnapshotInstance(ctx, root, inst); err == nil || !strings.Contains(err.Error(), "offline") {
		t.Fatalf("running RAW accepted: %v", err)
	}
	write("raw/backup-policy", "exclude")
	if err := p.MaterializeSnapshotInstance(ctx, root, inst); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(dir, "volumes/raw")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("excluded volume remains: %v", err)
	}
	for file, value := range map[string]string{"rootfs.img": "r", "volumes/rootfs/data.img": "d", "volumes/rootfs/backup.img": "b"} {
		if data, err := os.ReadFile(filepath.Join(dir, file)); err != nil || string(data) != strings.Repeat(value, 512) {
			t.Fatalf("wrong %s: %v", file, err)
		}
	}
	stale := inst
	stale.RootFSBinding.Token = uuid.NewString()
	if err := hostbackup.BindSnapshotImages(ctx, root, []model.Instance{stale}); err == nil {
		t.Fatal("accepted stale root binding")
	}
	if err := hostbackup.BindSnapshotImages(ctx, root, []model.Instance{inst}); err != nil {
		t.Fatal(err)
	}
	got, err := db.GetInstance(ctx, inst.Name)
	if err != nil || got.RootFSBinding != (model.RootFSBinding{}) || got.RootFSPath != "/srv/instances/vm/rootfs.img" {
		t.Fatal(got, err)
	}
	var archive bytes.Buffer
	if err := hostbackup.ExportSnapshotVM(ctx, &archive, got, dir, time.Now()); err != nil {
		t.Fatalf("external export: %v", err)
	}
	opts := provision.ImportOptions{RestoreVM: got.Name}
	_, info, err := p.ImportInstanceWithOptions(ctx, model.Actor{}, &archive, opts)
	if !info.ManagedRoot || err == nil || !strings.Contains(err.Error(), "explicit --storage") {
		t.Fatalf("restore without storage: %+v, %v", info, err)
	}
}
