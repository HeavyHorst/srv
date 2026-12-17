//go:build srv_qemu_btrfs && linux

package store

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"srv/internal/model"
)

func TestSQLiteFullBtrfs(t *testing.T) {
	cmdline, err := os.ReadFile("/proc/cmdline")
	if err != nil || !bytes.Contains(cmdline, []byte("srv.mode=btrfs")) {
		t.Skip("requires disposable QEMU Btrfs disk")
	}
	dir, err := os.MkdirTemp("/remote", "sqlite-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	legacy := filepath.Join(dir, "legacy.db")
	runCrashChild(t, "legacy-wal", 1, legacy)
	path := filepath.Join(dir, "app.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if err := s.RecordCommand(ctx, model.CommandAudit{Command: "before"}); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(filepath.Join(dir, "filler"))
	if err != nil {
		t.Fatal(err)
	}
	// Start a new Btrfs transaction so even a previously dirty mmap page
	// needs a fresh CoW allocation on the next audit write.
	fd := int(f.Fd())
	if err := unix.Syncfs(fd); err != nil {
		t.Fatal(err)
	}
	var offset int64
	for _, size := range []int64{1 << 20, 4096} {
		for {
			err := unix.Fallocate(fd, 0, offset, size)
			if errors.Is(err, unix.ENOSPC) {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			offset += size
		}
	}
	err = s.RecordCommand(ctx, model.CommandAudit{Command: "full"})
	var dbErr *sqlite.Error
	if !errors.As(err, &dbErr) || dbErr.Code() != sqlite3.SQLITE_FULL {
		t.Fatalf("expected SQLITE_FULL after reserving %d bytes, got %v", offset, err)
	}
	// Upgrading a crashed WAL database also needs space to checkpoint.
	old, err := Open(legacy)
	if old != nil {
		old.Close()
	}
	if !errors.As(err, &dbErr) || dbErr.Code() != sqlite3.SQLITE_FULL {
		t.Fatalf("expected SQLITE_FULL during WAL migration, got %v", err)
	}
	if err := f.Truncate(0); err != nil {
		t.Fatal(err)
	}
	if err := unix.Syncfs(fd); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	checkLegacyWAL(t, legacy)
	if err := s.RecordCommand(ctx, model.CommandAudit{Command: "after"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var result string
	if err := s.db.QueryRow(`PRAGMA integrity_check`).Scan(&result); err != nil || result != "ok" {
		t.Fatalf("integrity_check: %s (%v)", result, err)
	}
	if err := s.db.QueryRow(`SELECT group_concat(command) FROM (SELECT command FROM commands ORDER BY rowid)`).Scan(&result); err != nil || result != "before,after" {
		t.Fatalf("commands: %s (%v)", result, err)
	}
}
