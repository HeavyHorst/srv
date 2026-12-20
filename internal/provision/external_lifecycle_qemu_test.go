//go:build srv_qemu_lifecycle && linux

package provision_test

import (
	"os"
	"strings"
	"testing"
	"time"

	"srv/internal/hostbackup"
	"srv/internal/model"
	"srv/internal/store"
)

// hostbackup imports provision, so exercise the production external export
// from a separate test package. Use only the reassembled snapshot's database.
func TestExternalLifecycleExport(t *testing.T) {
	cmdline, err := os.ReadFile("/proc/cmdline")
	if err != nil || !strings.Contains(string(cmdline), "srv.mode=life-recovery") {
		t.Skip("requires the disposable recovery host")
	}
	db, err := store.Open("/backup/external/state/app.db")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, name := range []string{"managed-thin", "managed-fast", "live-thin", "live-fast"} {
		vm, err := db.GetInstance(t.Context(), name)
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(name, "live-") {
			nonce, err := os.ReadFile("/backup/" + name + ".nonce")
			if err != nil || vm.State != model.StateReady || vm.FirecrackerPID <= 1 || vm.StartRequestID != string(nonce) {
				t.Fatalf("wrong live snapshot %s: %s pid=%d err=%v", name, vm.State, vm.FirecrackerPID, err)
			}
		} else if vm.State != model.StateStopped || vm.FirecrackerPID != 0 {
			t.Fatal("expected stopped snapshot", name, vm.State)
		}
		if vm.RootFSBinding != (model.RootFSBinding{}) || vm.RootFSPath != "/disk/data/instances/"+name+"/rootfs.img" {
			t.Fatal("snapshot did not replace managed binding with image", name)
		}
		f, err := os.Create("/disk/" + name + ".zst")
		if err != nil {
			t.Fatal(err)
		}
		err = hostbackup.ExportSnapshotVM(t.Context(), f, vm, "/backup/external/instances/"+name, time.Now().UTC())
		if closeErr := f.Close(); err != nil || closeErr != nil {
			t.Fatal(name, err, closeErr)
		}
	}
}
