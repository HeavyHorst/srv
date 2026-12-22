package provision

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
	"srv/internal/storage"
	"srv/internal/store"
	"srv/internal/vmrunner"
)

const haTakeoverAttribute = "user.srv.ha-takeover-v1"

// Bind the complete, still empty return layout to the immutable promotion
// intent. The directory inode survives publication; a copied marker does not
// authorize another tree. A Btrfs subvolume needs its UUID, not just inode 256.
func haTakeoverSeal(ctx context.Context, dir string, op store.HAOperation) ([]byte, error) {
	root, err := storage.ValidateDiskSubvolume(ctx, filepath.Join(dir, "disk"))
	if err != nil {
		return nil, err
	}
	h := sha256.New()
	fmt.Fprintf(h, "%s %s %s %d %s %x\n", op.ID, op.InstanceID, op.ResourceID, op.Generation, root.UUID, sha256.Sum256([]byte(op.Payload)))
	err = filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		st := info.Sys().(*syscall.Stat_t)
		if !info.IsDir() && (!info.Mode().IsRegular() || st.Nlink != 1 || st.Blocks != 0) {
			return errors.New("unexpected HA takeover return file")
		}
		fmt.Fprintf(h, "%q %d %d %d\n", path[len(dir):], st.Ino, info.Mode(), info.Size())
		return ctx.Err()
	})
	return h.Sum(nil), err
}

func publishedHATakeover(ctx context.Context, dir string, op store.HAOperation) (bool, error) {
	f, err := storage.OpenNoSymlinks(dir, unix.O_DIRECTORY|unix.O_RDONLY)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer f.Close()
	var seal [sha256.Size]byte
	n, err := unix.Fgetxattr(int(f.Fd()), haTakeoverAttribute, seal[:])
	if err != nil || n != len(seal) {
		return false, errors.New("missing HA takeover publication receipt")
	}
	want, err := haTakeoverSeal(ctx, dir, op)
	if err != nil {
		return false, err
	}
	if !bytes.Equal(seal[:], want) {
		return false, errors.New("HA takeover publication changed")
	}
	return true, nil
}

// A crash before rename leaves only a private scratch tree. Never reuse or
// remove a previous attempt by name. After rename the sealed tree is the only
// valid input to a retry of the SQLite commit.
func publishHATakeover(ctx context.Context, dir string, op store.HAOperation, disks []vmrunner.HADisk) error {
	parent := filepath.Dir(dir)
	published, err := publishedHATakeover(ctx, dir, op)
	if err != nil {
		return err
	}
	if published {
		return storage.SyncPath(parent)
	}
	stage, err := os.MkdirTemp(parent, ".ha-takeover-"+op.ID+"-")
	if err != nil {
		return err
	}
	if err := createHAReturnImages(ctx, stage, disks); err != nil {
		return err
	}
	seal, err := haTakeoverSeal(ctx, stage, op)
	if err != nil {
		return err
	}
	if err := unix.Lsetxattr(stage, haTakeoverAttribute, seal, unix.XATTR_CREATE); err != nil {
		return err
	}
	if err := storage.SyncPath(stage); err != nil {
		return err
	}
	if err := unix.Renameat2(unix.AT_FDCWD, stage, unix.AT_FDCWD, dir, unix.RENAME_NOREPLACE); err != nil {
		return err
	}
	return storage.SyncPath(parent)
}
