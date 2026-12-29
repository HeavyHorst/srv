package storage

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestDiskReservationAdmission(t *testing.T) {
	dir := t.TempDir()
	path := DiskReservationPath(dir)
	if err := os.Mkdir(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	id, err := DiskSpaceID(dir)
	if err != nil {
		t.Fatal(err)
	}
	free, err := AvailableDiskSpace(dir)
	if err != nil {
		t.Fatal(err)
	}
	if free < DiskRuntimeFloorBytes+128<<20 {
		t.Skip("insufficient temporary space")
	}
	b, err := json.Marshal(DiskReservations{"a": {id: free - DiskRuntimeFloorBytes - 64<<20}, "b": {id: 128 << 20}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0644); err != nil {
		t.Fatal(err)
	}
	for _, owner := range []string{"", "a", "b"} {
		release, err := loadPayloadHolds(WithDiskReservation(t.Context(), owner), dir)
		if err != nil {
			t.Fatal(err)
		}
		err = CheckDiskSpace(dir, 16<<20)
		release()
		if (err != nil) != (owner == "") {
			t.Fatal(owner, err)
		}
	}
}

func TestDiskReservationBtrfsSubvolumes(t *testing.T) {
	old := FilesystemUUID
	t.Cleanup(func() { FilesystemUUID = old })
	FilesystemUUID = func(string) (string, error) { return "shared", nil }
	fs := unix.Statfs_t{Type: unix.BTRFS_SUPER_MAGIC}
	for i, path := range []string{"/instances", "/journal"} {
		fs.Fsid.Val[0] = int32(i)
		if id, err := diskSpaceID(path, fs); id != "shared" || err != nil {
			t.Fatal(id, err)
		}
	}
}
