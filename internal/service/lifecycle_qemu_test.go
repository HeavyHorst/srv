//go:build srv_qemu_lifecycle && linux

package service

import (
	"crypto/sha256"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"srv/internal/provision"
	"srv/internal/store"
)

func TestOrbColdRetention(t *testing.T) {
	cmdline, err := os.ReadFile("/proc/cmdline")
	if err != nil || !strings.Contains(string(cmdline), "srv.mode=life-orb") {
		t.Skip("requires the disposable QEMU Orb host")
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx := t.Context()
	cfg := loadServiceTestConfig(t, map[string]string{"SRV_DATA_DIR": "/disk/data", "SRV_COLD_STORAGE_RETENTION": "1h"})
	db, err := store.Open(cfg.DatabasePath())
	must(err)
	defer db.Close()
	app := App{cfg: cfg, store: db, log: slog.Default()}
	app.provisioner, err = provision.New(cfg, app.log, db)
	must(err)
	vm, err := db.GetInstance(ctx, "demo")
	must(err)
	digest := func() string {
		f, err := os.Open(vm.RootFSPath)
		must(err)
		defer f.Close()
		h := sha256.New()
		_, err = io.Copy(h, f)
		must(err)
		return string(h.Sum(nil))
	}
	original := digest()
	since, err := db.StoppedSince(ctx, vm.ID)
	must(err)
	if since.IsZero() {
		t.Fatal("missing stop time")
	}
	due := since.Add(cfg.ColdStorageRetention)
	app.offloadExpiredDisks(ctx, due.Add(-time.Second))
	_, err = os.Stat(filepath.Join(cfg.InstancesDir(), vm.Name, "ram-state", "state.json"))
	must(err)
	for _, failure := range []string{"disconnect", "full"} {
		app.offloadExpiredDisks(ctx, due)
		status, err := app.provisioner.ColdDisk(ctx, vm.Name, "status")
		must(err)
		// An unacknowledged upload remains tracked until the next purge.
		if status.Phase != "hot" || !status.Remote || digest() != original {
			t.Fatal("local disk not preserved", status)
		}
		fmt.Println("HOT", failure)
		var next string
		_, err = fmt.Scanln(&next)
		must(err)
		if next != "continue" {
			t.Fatal(next)
		}
	}
	app.offloadExpiredDisks(ctx, due)
	status, err := app.provisioner.ColdDisk(ctx, vm.Name, "status")
	must(err)
	if status.Phase != "cold" || !status.Remote {
		t.Fatal(status)
	}
	for _, path := range []string{filepath.Dir(vm.RootFSPath), filepath.Join(cfg.InstancesDir(), vm.Name, "ram-state")} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatal("not evicted", path, err)
		}
	}
	fmt.Println("COLD-EVICTED")
}

// The next host boots exclusively from writable snapshots of this bundle.
func TestLifecycleSnapshot(t *testing.T) {
	cmdline, err := os.ReadFile("/proc/cmdline")
	if err != nil || !strings.Contains(string(cmdline), "srv.mode=life-a") {
		t.Skip("requires the disposable QEMU source host")
	}
	cfg := loadServiceTestConfig(t, map[string]string{"SRV_DATA_DIR": "/disk/data"})
	db, err := store.Open(cfg.DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	app := App{cfg: cfg, store: db}
	if _, err := app.createDataSnapshot(t.Context()); err != nil {
		t.Fatal(err)
	}
}
