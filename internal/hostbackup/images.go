package hostbackup

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"

	"srv/internal/model"
	"srv/internal/provision"
	"srv/internal/storage"
)

// Btrfs send/receive preserves this bit on the materialized image without
// retaining a usable pool binding or claim token.
const managedRootAttribute = "user.srv.managed-root"

// BindSnapshotImages updates only the writable snapshot. The
// legacy image paths refer to the original data directory, not the stage.
func BindSnapshotImages(ctx context.Context, root string, roots []model.Instance) error {
	if len(roots) == 0 {
		return nil
	}
	path := filepath.Join(root, "state", "app.db")
	for _, suffix := range []string{"", "-journal", "-wal", "-shm"} {
		if err := storage.ValidatePath(path + suffix); err != nil {
			return err
		}
	}
	u := url.URL{Scheme: "file", Path: path, RawQuery: "mode=rw&_pragma=secure_delete(ON)"}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return err
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, inst := range roots {
		image := inst.RootFSPath
		path := filepath.Join(root, "instances", inst.Name, "rootfs.img")
		if inst.State != model.StateDeleted {
			st, err := os.Lstat(path)
			if err != nil || !st.Mode().IsRegular() || st.Size() != inst.RootFSSizeBytes || st.Size() <= 0 {
				return fmt.Errorf("snapshot %q: invalid root image", inst.Name)
			}
			image = filepath.Join(filepath.Dir(filepath.Dir(inst.RootFSPath)), "rootfs.img")
		}
		result, err := tx.ExecContext(ctx, `UPDATE instances SET rootfs_path=?, rootfs_pool='', rootfs_token=''
			WHERE id=? AND name=? AND state=? AND rootfs_path=? AND rootfs_size_bytes=?
			AND rootfs_pool=? AND rootfs_token=? AND rootfs_move=''`, image, inst.ID, inst.Name, inst.State,
			inst.RootFSPath, inst.RootFSSizeBytes, inst.RootFSBinding.Pool, inst.RootFSBinding.Token)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			return fmt.Errorf("snapshot %q: root binding changed", inst.Name)
		}
		if inst.State != model.StateDeleted {
			if err := unix.Lsetxattr(path, managedRootAttribute, []byte("1"), 0); err != nil {
				return fmt.Errorf("snapshot %q: mark managed root: %w", inst.Name, err)
			}
		}
	}
	return tx.Commit()
}

// ExportSnapshotVM distinguishes materialized roots from ordinary legacy
// images, which share the same layout but need no storage override.
func ExportSnapshotVM(ctx context.Context, w io.Writer, inst model.Instance, dir string, at time.Time) error {
	path := filepath.Join(dir, "rootfs.img")
	if err := storage.ValidatePath(dir); err != nil {
		return err
	}
	var marker [1]byte
	n, err := unix.Lgetxattr(path, managedRootAttribute, marker[:])
	managed := err == nil
	if managed && (n != 1 || marker[0] != '1') {
		return errors.New("invalid managed root marker")
	}
	if err != nil && !errors.Is(err, unix.ENODATA) && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return provision.ExportRecoveredVM(ctx, w, inst, dir, at, managed)
}
