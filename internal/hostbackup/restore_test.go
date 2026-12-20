package hostbackup

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"srv/internal/model"
	"srv/internal/provision"
	"srv/internal/storage"
)

func TestRestoreFailedDrillLeavesScratchIntact(t *testing.T) {
	old := storage.RequireBtrfs
	storage.RequireBtrfs = func(string) error { return nil }
	t.Cleanup(func() { storage.RequireBtrfs = old })
	scratch := t.TempDir()
	if err := os.Mkdir(filepath.Join(scratch, ".srv-restore-other"), 0700); err != nil {
		t.Fatal(err)
	}
	g := generation{}
	g.ID = "20260101T000000.000000000Z"
	g.Components = []Component{{Source: ".", Path: "root"}}
	if err := restore(t.Context(), t.TempDir(), []generation{g}, restoreTarget{path: scratch, drill: true}); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected missing stream error, got %v", err)
	}
	if err := restore(t.Context(), t.TempDir(), []generation{g}, restoreTarget{path: scratch}); !errors.Is(err, os.ErrExist) {
		t.Fatalf("expected existing target error, got %v", err)
	}
	entries, err := os.ReadDir(scratch)
	if err != nil || len(entries) != 1 || entries[0].Name() != ".srv-restore-other" {
		t.Fatalf("scratch changed: %v, %v", entries, err)
	}
}

func TestRestoreStubDoesNotFollowParentSymlink(t *testing.T) {
	outside := t.TempDir()
	if err := os.Mkdir(filepath.Join(outside, "disk"), 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "vm")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	if err := clearStub(filepath.Join(link, "disk")); err == nil {
		t.Fatal("accepted symlinked parent")
	}
	if _, err := os.Stat(filepath.Join(outside, "disk")); err != nil {
		t.Fatal(err)
	}
}

func TestSnapshotOwnerRejectsSymlinks(t *testing.T) {
	for _, link := range []string{"state", ".snapshots"} {
		t.Run(link, func(t *testing.T) {
			root := t.TempDir()
			for _, name := range []string{"state", ".snapshots"} {
				path := filepath.Join(root, name)
				if name == link {
					if err := os.Symlink(t.TempDir(), path); err != nil {
						t.Fatal(err)
					}
				} else if err := os.Mkdir(path, 0755); err != nil {
					t.Fatal(err)
				}
			}
			if err := setSnapshotOwner(root, filepath.Join(root, ".snapshots")); err == nil {
				t.Fatal("accepted symlink")
			}
		})
	}
}

func TestCheckLocalStorageLayout(t *testing.T) {
	root := t.TempDir()
	m := fixture(t).Manifest
	dir := filepath.Join(root, m.ID)
	ids := make(map[string]storage.SubvolumeIdentity)
	for _, c := range m.Components {
		path := filepath.Join(dir, c.Path)
		ids[path] = storage.SubvolumeIdentity{UUID: c.SnapshotUUID, ParentUUID: c.SourceUUID}
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
		if c.Source != "." {
			if err := os.MkdirAll(filepath.Join(dir, "root", c.Source), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(path, "rootfs.img"), []byte("disk"), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := writeJSON(filepath.Join(dir, "manifest.json"), m); err != nil {
		t.Fatal(err)
	}
	inspect, readonly := storage.InspectSubvolume, storage.RequireReadonly
	t.Cleanup(func() { storage.InspectSubvolume, storage.RequireReadonly = inspect, readonly })
	storage.InspectSubvolume = func(_ context.Context, path string) (storage.SubvolumeIdentity, error) {
		return ids[path], nil
	}
	storage.RequireReadonly = func(context.Context, string) error { return nil }
	if err := checkLocal(t.Context(), root, m); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{
		"disk-000001/extra":                         "only rootfs.img",
		"root/instances/db/volumes/.create-pending": "unexpected volume entry",
	} {
		if err := os.MkdirAll(filepath.Join(dir, path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := checkLocal(t.Context(), root, m); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: expected %q, got %v", path, want, err)
		}
		if err := os.Remove(filepath.Join(dir, path)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSnapshotBackupVolumeComponent(t *testing.T) {
	m := fixture(t).Manifest
	c := &m.Components[1]
	c.Source = "instances/db/volumes"
	if err := m.validate(); err == nil {
		t.Fatal("live volumes must remain in the root component")
	}
	c.Source = "backups/db/first/volumes"
	if err := m.validate(); err != nil {
		t.Fatal(err)
	}
	path := t.TempDir()
	if err := c.validateStorage(t.Context(), path); err == nil {
		t.Fatal("accepted empty backup volume tree")
	}
	if err := os.Mkdir(filepath.Join(path, "data"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, "data/data.img"), make([]byte, 512), 0600); err != nil {
		t.Fatal(err)
	}
	if err := c.validateStorage(t.Context(), path); err != nil {
		t.Fatal(err)
	}
}

func TestSnapshotLegacyRootProvenance(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "rootfs.img")
	if err := os.WriteFile(path, make([]byte, 512), 0600); err != nil {
		t.Fatal(err)
	}
	vm := model.Instance{Name: "vm", CreatedAt: time.Now(), RootFSSizeBytes: 512}
	var archive bytes.Buffer
	if err := ExportSnapshotVM(t.Context(), &archive, vm, dir, time.Now()); err != nil {
		t.Fatal(err)
	}
	if info, _, err := provision.PeekPortableArtifactInfo(&archive); err != nil || info.ManagedRoot {
		t.Fatalf("unmarked legacy root: %+v, %v", info, err)
	}
	if err := unix.Lsetxattr(path, managedRootAttribute, []byte("0"), 0); err != nil {
		t.Fatal(err)
	}
	if err := ExportSnapshotVM(t.Context(), &archive, vm, dir, time.Now()); err == nil {
		t.Fatal("accepted malformed root marker")
	}
}

func TestRestoredLegacyAndVolumes(t *testing.T) {
	for _, rel := range []string{"instances/vm", "backups/vm/first", "templates/base/v1"} {
		t.Run(rel, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, rel)
			volume := filepath.Join(dir, "volumes", "db")
			if err := os.MkdirAll(volume, 0700); err != nil {
				t.Fatal(err)
			}
			write := func(path string, n int) {
				t.Helper()
				if err := os.WriteFile(path, make([]byte, n), 0600); err != nil {
					t.Fatal(err)
				}
			}
			image := filepath.Join(dir, "rootfs.img")
			write(image, 512)
			write(filepath.Join(volume, "attached"), 0)
			if err := checkStorageLayout(root, nil); err == nil {
				t.Fatal("accepted missing data.img")
			}
			write(filepath.Join(volume, "data.img"), 512)
			write(filepath.Join(volume, "backup.img"), 1024)
			if err := checkStorageLayout(root, nil); err == nil {
				t.Fatal("accepted mismatched rollback slot")
			}
			write(filepath.Join(volume, "backup.img"), 512)
			if err := checkStorageLayout(root, nil); err != nil {
				t.Fatal(err)
			}
			write(image, 0)
			if err := checkStorageLayout(root, nil); err == nil {
				t.Fatal("accepted empty legacy disk")
			}
		})
	}
}

func TestRestoredSQLite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE fixture (id INTEGER)"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := checkRestoredDB(t.Context(), path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path, path+"-wal"); err != nil {
		t.Fatal(err)
	}
	if err := checkRestoredDB(t.Context(), path); err == nil {
		t.Fatal("accepted symlinked SQLite sidecar")
	}
	if err := os.Remove(path + "-wal"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("corrupt"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := checkRestoredDB(t.Context(), path); err == nil {
		t.Fatal("accepted corrupt SQLite database")
	}
}
