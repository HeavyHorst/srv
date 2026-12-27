package provision

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func volumeBackupFixture(t *testing.T) (*Provisioner, string) {
	t.Helper()
	p, dir := volumeFixture(t)
	useBackupTestClone(t)
	writeVolumeFixture(t, dir, "disk/rootfs.img", "R")
	return p, dir
}

func useBackupTestClone(t *testing.T) {
	t.Helper()
	old := reflinkCloneFile
	t.Cleanup(func() { reflinkCloneFile = old })
	reflinkCloneFile = func(_ context.Context, src, dst string) error {
		data, err := os.ReadFile(src)
		if err != nil {
			return err
		}
		return os.WriteFile(dst, data, 0600)
	}
}

func writeVolumeFixture(t *testing.T, dir, path, value string) {
	t.Helper()
	path = filepath.Join(dir, path)
	if err := os.MkdirAll(filepath.Dir(path), 0770); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Repeat(value, 512)), 0660); err != nil {
		t.Fatal(err)
	}
}

func checkVolumeFixture(t *testing.T, dir, path, value string) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(dir, path))
	if err != nil || string(got) != strings.Repeat(value, 512) {
		t.Fatalf("%s: expected %q repeated 512 times, got %.12q (%d bytes), %v", path, value, got, len(got), err)
	}
}

func TestVolumeBackupRejectsPartialClone(t *testing.T) {
	p, dir := volumeBackupFixture(t)
	writeVolumeFixture(t, dir, "volumes/a/data.img", "AA")
	clone := reflinkCloneFile
	reflinkCloneFile = func(ctx context.Context, src, dst string) error {
		if filepath.Base(src) == "data.img" {
			return os.WriteFile(dst, make([]byte, 512), 0600)
		}
		return clone(ctx, src, dst)
	}
	if _, err := p.CreateBackup(t.Context(), "demo"); err == nil || !strings.Contains(err.Error(), "incomplete clone") {
		t.Fatalf("expected incomplete clone error, got %v", err)
	}
	checkVolumeFixture(t, dir, "volumes/a/data.img", "AA")
	if entries, err := os.ReadDir(filepath.Join(p.cfg.BackupsDir(), "demo")); err != nil || len(entries) != 0 {
		t.Fatalf("partial backup: %v, %v", entries, err)
	}
}

func TestVolumeBackupRestoreByID(t *testing.T) {
	p, dir := volumeBackupFixture(t)
	legacy, err := p.CreateBackup(t.Context(), "demo")
	if err != nil {
		t.Fatal(err)
	}
	writeVolumeFixture(t, dir, "volumes/a/data.img", "A")
	writeVolumeFixture(t, dir, "volumes/a/attached", "")
	writeVolumeFixture(t, dir, "volumes/a/backup.img", "B")
	writeVolumeFixture(t, dir, "volumes/b/data.img", "bb")
	backup, err := p.CreateBackup(t.Context(), "demo")
	if err != nil {
		t.Fatal(err)
	}
	manifest, _, err := p.readBackupManifest("demo", backup.ID)
	want := []VolumeInfo{{ID: "a", SizeBytes: 512, Attached: true}, {ID: "b", SizeBytes: 1024}}
	if err != nil || manifest.Version != indexedBackupVersion || !slices.Equal(manifest.Volumes, want) {
		t.Fatalf("manifest: %v, %v", manifest, err)
	}
	if err := os.Remove(filepath.Join(dir, "volumes/a/attached")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(dir, "volumes/b")); err != nil {
		t.Fatal(err)
	}
	writeVolumeFixture(t, dir, "volumes/a/data.img", "X")
	writeVolumeFixture(t, dir, "volumes/a/backup.img", "Y")
	writeVolumeFixture(t, dir, "volumes/c/data.img", "C")
	writeVolumeFixture(t, dir, "volumes/c/attached", "")
	if _, _, err := p.RestoreBackup(t.Context(), "demo", legacy.ID); err != nil {
		t.Fatal(err)
	}
	checkVolumeFixture(t, dir, "volumes/a/data.img", "X")
	if _, _, err := p.RestoreBackup(t.Context(), "demo", backup.ID); err != nil {
		t.Fatal(err)
	}
	want[0].Backup = true
	want = append(want, VolumeInfo{ID: "c", SizeBytes: 512, Attached: true})
	if got, err := p.ListVolumes("demo"); err != nil || !slices.Equal(got, want) {
		t.Fatalf("restored volumes: %v, %v", got, err)
	}
	checkVolumeFixture(t, dir, "volumes/a/data.img", "A")
	checkVolumeFixture(t, dir, "volumes/a/backup.img", "Y")
	checkVolumeFixture(t, dir, "volumes/b/data.img", "bb")
	checkVolumeFixture(t, dir, "volumes/c/data.img", "C")
}

func TestVolumeBackupRestoreFailures(t *testing.T) {
	for _, failure := range []string{"truncated", "slot-size", "clone", "database", "database-no-tree"} {
		t.Run(failure, func(t *testing.T) {
			p, dir := volumeBackupFixture(t)
			writeVolumeFixture(t, dir, "volumes/a/data.img", "A")
			writeVolumeFixture(t, dir, "volumes/a/attached", "")
			backup, err := p.CreateBackup(t.Context(), "demo")
			if err != nil {
				t.Fatal(err)
			}
			writeVolumeFixture(t, dir, "disk/rootfs.img", "L")
			live := "X"
			if failure == "slot-size" {
				live = "XX"
			}
			writeVolumeFixture(t, dir, "volumes/a/data.img", live)
			writeVolumeFixture(t, dir, "volumes/a/backup.img", live)
			if err := os.Remove(filepath.Join(dir, "volumes/a/attached")); err != nil {
				t.Fatal(err)
			}
			var reason string
			switch failure {
			case "truncated":
				writeVolumeFixture(t, backup.Path, "volumes/a/data.img", "")
				reason = "inconsistent volume image"
			case "slot-size":
				reason = "invalidate its local backup"
			case "clone":
				clone := reflinkCloneFile
				reflinkCloneFile = func(ctx context.Context, src, dst string) error {
					if filepath.Base(src) == "data.img" {
						return os.WriteFile(dst, []byte(strings.Repeat("x", 1024)), 0600)
					}
					return clone(ctx, src, dst)
				}
				reason = "inconsistent volume image"
			case "database", "database-no-tree":
				if failure == "database-no-tree" {
					if err := os.RemoveAll(filepath.Join(dir, "volumes")); err != nil {
						t.Fatal(err)
					}
				}
				db, err := sql.Open("sqlite", p.cfg.DatabasePath())
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				if _, err := db.Exec(`CREATE TRIGGER fail_restore BEFORE UPDATE ON instances BEGIN SELECT RAISE(ABORT, 'restore failed'); END`); err != nil {
					t.Fatal(err)
				}
				reason = "restore failed"
			}
			if _, _, err := p.RestoreBackup(t.Context(), "demo", backup.ID); err == nil || !strings.Contains(err.Error(), reason) {
				t.Fatalf("expected %q, got %v", reason, err)
			}
			checkVolumeFixture(t, dir, "disk/rootfs.img", "L")
			if stages, err := filepath.Glob(filepath.Join(dir, ".srv-volumes-*")); err != nil || len(stages) != 0 {
				t.Fatalf("leftover restore stages: %v, %v", stages, err)
			}
			if failure == "database-no-tree" {
				if _, err := os.Stat(filepath.Join(dir, "volumes")); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("expected absent volume root, got %v", err)
				}
				return
			}
			checkVolumeFixture(t, dir, "volumes/a/data.img", live)
			checkVolumeFixture(t, dir, "volumes/a/backup.img", live)
			if ids, err := p.AttachedVolumes("demo"); err != nil || len(ids) != 0 {
				t.Fatalf("expected detached volume, got %v, %v", ids, err)
			}
		})
	}
}
