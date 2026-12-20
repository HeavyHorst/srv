package hostbackup

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
	_ "modernc.org/sqlite"

	"srv/internal/provision"
	"srv/internal/storage"
	state "srv/internal/store"
	"srv/internal/transfer"
)

type restoreTarget struct {
	path  string
	drill bool
	vm    string
	out   io.Writer
}

// The verified streams must remain immutable and trusted. Receive resolves
// incremental parents filesystem-wide, so use an isolated Btrfs filesystem
// mounted at its top level, without competing writers.
func restore(ctx context.Context, archive string, chain []generation, dst restoreTarget) (retErr error) {
	target := dst.path
	if len(chain) == 0 {
		return errors.New("empty restore chain")
	}
	if err := storage.ValidatePath(target); err != nil {
		return err
	}
	parent := target
	if !dst.drill && dst.vm == "" {
		if _, err := os.Lstat(target); err == nil {
			return fmt.Errorf("restore target %s: %w", target, os.ErrExist)
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		parent = filepath.Dir(target)
	}
	if err := storage.RequireBtrfs(parent); err != nil {
		return err
	}
	dir, err := storage.OpenNoSymlinks(parent, unix.O_DIRECTORY|unix.O_RDONLY)
	if err != nil {
		return err
	}
	defer dir.Close()
	stage, err := os.MkdirTemp(parent, ".srv-restore-")
	if err != nil {
		return err
	}
	// RemoveTree deletes a subvolume as a unit, not its nested subvolumes.
	// Record each cleared destination before creation, even if the command
	// later fails or is canceled after the kernel created the subvolume.
	var nested []string
	defer func() {
		if stage == "" {
			return
		}
		cleanup := context.WithoutCancel(ctx)
		for _, path := range nested {
			retErr = errors.Join(retErr, storage.RemoveTree(cleanup, path))
		}
		retErr = errors.Join(retErr, storage.RemoveTree(cleanup, stage))
	}()

	last := chain[len(chain)-1]
	// Send chooses each incremental parent by source UUID, not by the
	// disk's path or its position in that generation's inventory.
	var diskUUID string
	if dst.vm != "" {
		for _, c := range last.Components {
			if c.Source == "instances/"+dst.vm+"/disk" {
				diskUUID = c.SourceUUID
			}
		}
	}
	var received string
	for _, g := range chain {
		received = filepath.Join(stage, g.ID)
		if err := os.Mkdir(received, 0700); err != nil {
			return err
		}
		for _, c := range g.Components {
			if dst.vm != "" && c.Source != "." && c.SourceUUID != diskUUID {
				continue
			}
			stream := filepath.Join(archive, g.ID, c.Path+".send")
			if err := receiveComponent(ctx, stream, received, c); err != nil {
				return fmt.Errorf("receive %s: %w", stream, err)
			}
		}
	}
	root := filepath.Join(stage, "data")
	if err := storage.SnapshotSubvolume(ctx, filepath.Join(received, "root"), root, false); err != nil {
		return err
	}
	disks := make(map[string]bool)
	for _, c := range last.Components {
		if c.Source == "." || (dst.vm != "" && c.SourceUUID != diskUUID) {
			continue
		}
		dest := filepath.Join(root, c.Source)
		if err := clearStub(dest); err != nil {
			return err
		}
		nested = append(nested, dest)
		readonly := !strings.HasPrefix(c.Source, "instances/")
		if err := storage.SnapshotSubvolume(ctx, filepath.Join(received, c.Path), dest, readonly); err != nil {
			return err
		}
		disks[dest] = true
	}
	dbPath := filepath.Join(root, "state", "app.db")
	if err := checkRestoredDB(ctx, dbPath); err != nil {
		return fmt.Errorf("restored SQLite database: %w", err)
	}
	if dst.vm != "" {
		db, err := state.Open(dbPath)
		if err != nil {
			return err
		}
		defer db.Close()
		inst, err := db.GetInstance(ctx, dst.vm)
		if err != nil {
			return fmt.Errorf("VM %q in backup: %w", dst.vm, err)
		}
		return ExportSnapshotVM(ctx, dst.out, inst, filepath.Join(root, "instances", dst.vm), last.CreatedAt)
	}
	snapshots := filepath.Join(root, ".snapshots")
	if err := clearStub(snapshots); err != nil {
		return err
	}
	nested = append(nested, snapshots)
	if err := storage.CreateSubvolume(ctx, snapshots); err != nil {
		return err
	}
	if err := setSnapshotOwner(root, snapshots); err != nil {
		return fmt.Errorf("restore snapshot archive permissions: %w", err)
	}
	if err := checkStorageLayout(root, disks); err != nil {
		return err
	}
	if last.Dump {
		in, err := storage.OpenNoSymlinks(filepath.Join(archive, last.ID, "database.dump"), unix.O_RDONLY|unix.O_NONBLOCK)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := os.OpenFile(filepath.Join(stage, "database.dump"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		_, err = io.Copy(transfer.Writer(ctx, out, transfer.Write, ""), transfer.Reader(ctx, in, transfer.Read, ""))
		if err = errors.Join(err, out.Close()); err != nil {
			return err
		}
	}
	if err := unix.Syncfs(int(dir.Fd())); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil || dst.drill {
		return err
	}
	fd := int(dir.Fd())
	if err := unix.Renameat2(fd, filepath.Base(stage), fd, filepath.Base(target), unix.RENAME_NOREPLACE); err != nil {
		return fmt.Errorf("publish restore %s: %w", target, err)
	}
	stage = "" // Never clean up published data, even on a sync error.
	return unix.Syncfs(fd)
}

// The installer assigns state and .snapshots to the same service account.
// The nested subvolume stub does not preserve the original owner.
func setSnapshotOwner(root, snapshots string) error {
	dir, err := storage.OpenNoSymlinks(filepath.Join(root, "state"), unix.O_RDONLY|unix.O_DIRECTORY)
	if err != nil {
		return err
	}
	defer dir.Close()
	var st unix.Stat_t
	if err := unix.Fstat(int(dir.Fd()), &st); err != nil {
		return err
	}
	archive, err := storage.OpenNoSymlinks(snapshots, unix.O_RDONLY|unix.O_DIRECTORY)
	if err != nil {
		return err
	}
	defer archive.Close()
	if err := archive.Chown(int(st.Uid), int(st.Gid)); err != nil {
		return err
	}
	return archive.Chmod(0700)
}

func receiveComponent(ctx context.Context, stream, dir string, c Component) error {
	f, err := storage.OpenNoSymlinks(stream, unix.O_RDONLY|unix.O_NONBLOCK)
	if err != nil {
		return err
	}
	defer f.Close()
	cmd := exec.CommandContext(ctx, "btrfs", "receive", dir)
	// Account for the logical receive stream, not physical Btrfs writes.
	cmd.Stdin = transfer.Reader(ctx, transfer.Reader(ctx, f, transfer.Read, ""), transfer.Write, "")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("btrfs receive: %w: %s", err, strings.TrimSpace(string(out)))
	}
	path := filepath.Join(dir, c.Path)
	id, err := storage.InspectSubvolume(ctx, path)
	if err != nil {
		return err
	}
	if id.ReceivedUUID != c.SnapshotUUID {
		return fmt.Errorf("received UUID %q, want %q", id.ReceivedUUID, c.SnapshotUUID)
	}
	if err := storage.RequireReadonly(ctx, path); err != nil {
		return err
	}
	if c.Source != "." {
		return c.validateStorage(ctx, path)
	}
	return nil
}

func (c Component) validateStorage(ctx context.Context, path string) error {
	if filepath.Base(c.Source) == "volumes" {
		volumes, err := provision.ReadVolumes(path)
		if err != nil {
			return err
		}
		if len(volumes) == 0 {
			return errors.New("empty backup volumes component")
		}
		return nil
	}
	_, err := storage.ValidateDiskSubvolume(ctx, path)
	return err
}

// Some send versions omit nested subvolume stubs. Never unlink a file or
// recursively remove anything found in place of an empty stub.
func clearStub(path string) error {
	if err := storage.ValidatePath(path); err != nil {
		return err
	}
	if err := unix.Rmdir(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("clear snapshot stub %s: %w", path, err)
	}
	return nil
}

func checkStorageLayout(root string, disks map[string]bool) error {
	for _, kind := range []string{"instances", "templates", "backups", "image-bases"} {
		base := filepath.Join(root, kind)
		err := filepath.WalkDir(base, func(path string, entry os.DirEntry, err error) error {
			if path == base && errors.Is(err, os.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			if entry.Type()&os.ModeSymlink != 0 {
				return fmt.Errorf("symlink in storage: %s", path)
			}
			if path == base || !entry.IsDir() {
				return nil
			}
			if (kind == "templates" || kind == "backups") && filepath.Dir(path) == base {
				return nil // one more level: template version or backup ID
			}
			disk := filepath.Join(path, "disk")
			legacy := filepath.Join(path, "rootfs.img")
			if disks[disk] {
				if _, err := os.Lstat(legacy); !errors.Is(err, os.ErrNotExist) {
					return fmt.Errorf("cannot rule out duplicate legacy disk at %s", legacy)
				}
			} else {
				if _, err := os.Lstat(disk); kind == "image-bases" || !errors.Is(err, os.ErrNotExist) {
					return fmt.Errorf("missing disk component at %s", disk)
				}
				if err := checkRestoreFile(legacy); err != nil {
					return err
				}
			}
			if _, err := provision.ReadVolumes(filepath.Join(path, "volumes")); err != nil {
				return err
			}
			return filepath.SkipDir
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func checkRestoreFile(path string) error {
	st, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() || st.Size() == 0 {
		return fmt.Errorf("expected nonempty regular file: %s", path)
	}
	return nil
}

func checkRestoredDB(ctx context.Context, path string) error {
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		if err := storage.ValidatePath(path + suffix); err != nil {
			return err
		}
	}
	if err := checkRestoreFile(path); err != nil {
		return err
	}
	u := url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro"}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return err
	}
	defer db.Close()
	var result string
	if err := db.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&result); err != nil {
		return err
	}
	if result != "ok" {
		return fmt.Errorf("integrity_check: %s", result)
	}
	return nil
}
