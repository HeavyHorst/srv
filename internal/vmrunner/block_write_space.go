package vmrunner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
	"srv/internal/storage"
)

// Unlike a thick allocation, lvcreate does not pay for a thin image. Publish
// the full possible write under the exclusive registry lock, including on
// retries. The flock (not the filename) is the promise: closing the last FD
// releases it even on process death. Never hold the registry across a copy.
type thinWrite struct{ lock *os.File }

func (w *thinWrite) close() {
	if w.lock != nil {
		w.lock.Close()
	}
}

func (w *thinWrite) begin(ctx context.Context, dir string, c blockClaim) error {
	if c.Block.Device != "" || !strings.Contains(c.Target, "/") {
		return nil
	}
	if err := checkHAPoolFence(dir, c.Target); err != nil {
		return err
	}
	if err := admitPoolSpace(ctx, dir, c.Target, c.Block.SizeBytes); err != nil {
		return err
	}
	if _, err := thinWrites(dir, c.Target, true); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, fmt.Sprintf("thin-write-%s-%d-", receiptKey(c.Target), c.Block.SizeBytes))
	if err != nil {
		return err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		f.Close()
		return err
	}
	w.lock = f
	return nil
}

// Only a new writer, under LOCK_EX, reaps stale names. Advisory inventory
// and stream monitors can also read this list without taking that lock.
func thinWrites(dir, target string, reap bool) ([]int64, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) && !reap {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	prefix := "thin-write-" + receiptKey(target) + "-"
	var sizes []int64
	for _, e := range entries {
		suffix, ok := strings.CutPrefix(e.Name(), prefix)
		if !ok {
			continue
		}
		path := filepath.Join(dir, e.Name())
		f, err := storage.OpenNoSymlinks(path, unix.O_RDONLY|unix.O_NONBLOCK)
		if errors.Is(err, os.ErrNotExist) && !reap {
			continue
		}
		if err != nil {
			return nil, err
		}
		err = unix.Flock(int(f.Fd()), unix.LOCK_SH|unix.LOCK_NB)
		f.Close()
		if err == nil {
			if reap {
				if err := os.Remove(path); err != nil {
					return nil, err
				}
			}
			continue
		}
		if !errors.Is(err, unix.EWOULDBLOCK) {
			return nil, err
		}
		raw, _, ok := strings.Cut(suffix, "-")
		n, err := strconv.ParseInt(raw, 10, 64)
		if !ok || err != nil || n <= 0 {
			return nil, errors.New("invalid thin write reservation")
		}
		sizes = append(sizes, n)
	}
	return sizes, nil
}

// Snapshot writers BEFORE sampling free space. A writer that closes between
// the two is conservatively charged twice, never missed by both checks.
func poolCapacity(ctx context.Context, dir, target string) (int64, int64, error) {
	if !strings.Contains(target, "/") {
		return haCapacity(ctx, target)
	}
	sizes, err := thinWrites(dir, target, false)
	if err != nil {
		return 0, 0, err
	}
	free, unit, err := haCapacity(ctx, target)
	if err != nil {
		return 0, 0, err
	}
	for _, size := range sizes {
		units := (size-1)/unit + 1
		free -= min(units, free/unit) * unit
	}
	return free, unit, nil
}
