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

// A rewrite replaces the inventory projection for this exact LV. A COW
// lease, an old size-only lease or an unbound claim never gets that credit.
func (c blockClaim) rewriteKey() string {
	if c.Block.Token == "" || c.Block.SizeBytes <= 0 || !strings.HasPrefix(c.Identity, "dm/uuid:LVM-") {
		return ""
	}
	return receiptKey(c.Block.Token + ":" + c.Identity)
}

func (w *thinWrite) close() {
	if w.lock != nil {
		w.lock.Close()
	}
}

// A thin cut can force every subsequent origin write to allocate a chunk.
// HA already holds this space durably; classic snapshots pay at lvcreate.
func (w *thinWrite) beginSnapshot(ctx context.Context, dir string, c blockClaim) error {
	owner, _ := ctx.Value(haSnapshotOwner{}).(string)
	if strings.Contains(c.Target, "/") && owner == "" {
		c.Identity = "" // COW is additional to the origin's possible writes.
		return w.begin(ctx, dir, c)
	}
	if err := checkHAPoolFence(dir, c.Target); err != nil {
		return err
	}
	return admitPoolSpace(ctx, dir, c.Target, c.snapshotBytes())
}

func (w *thinWrite) begin(ctx context.Context, dir string, c blockClaim) error {
	if c.Block.Device != "" || !strings.Contains(c.Target, "/") {
		return nil
	}
	if err := checkHAPoolFence(dir, c.Target); err != nil {
		return err
	}
	if err := admitAllocation(ctx, dir, c.Target, false, &c, c.Block.SizeBytes); err != nil {
		return err
	}
	// Include the proposed rewrite in the conflict check before publication.
	key := c.rewriteKey()
	if _, err := thinWrites(dir, c.Target, true, map[string]int64{key: c.Block.SizeBytes}); err != nil {
		return err
	}
	// Readers don't take the registry lock. Keep the name out of their
	// scan until LOCK_EX prevents them from acquiring LOCK_SH.
	f, err := os.CreateTemp(dir, fmt.Sprintf(".thin-write-%s-%d-%s-", receiptKey(c.Target), c.Block.SizeBytes, key))
	if err != nil {
		return err
	}
	if err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err == nil {
		path := filepath.Join(dir, strings.TrimPrefix(filepath.Base(f.Name()), "."))
		err = unix.Renameat2(unix.AT_FDCWD, f.Name(), unix.AT_FDCWD, path, unix.RENAME_NOREPLACE)
	}
	if err != nil {
		os.Remove(f.Name())
		f.Close()
		return err
	}
	w.lock = f
	return nil
}

// Only a new writer, under LOCK_EX, reaps stale names. Advisory inventory
// and stream monitors can also read this list without taking that lock.
func thinWrites(dir, target string, reap bool, rewrites map[string]int64) ([]int64, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) && !reap {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	prefix := "thin-write-" + receiptKey(target) + "-"
	if rewrites == nil {
		rewrites = make(map[string]int64)
	}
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
		raw, rest, ok := strings.Cut(suffix, "-")
		n, err := strconv.ParseInt(raw, 10, 64)
		if !ok || err != nil || n <= 0 {
			return nil, fmt.Errorf("%w: invalid thin write reservation on %s", errPoolReview, target)
		}
		if key, _, ok := strings.Cut(rest, "-"); ok && len(key) == 64 {
			if old, found := rewrites[key]; found && old != n {
				return nil, fmt.Errorf("%w: conflicting thin write reservations on %s (%d and %d bytes)", errPoolReview, target, old, n)
			}
			rewrites[key] = n
		}
		sizes = append(sizes, n)
	}
	return sizes, nil
}

func poolCapacity(ctx context.Context, dir, target string) (int64, int64, error) {
	holds, err := readPoolHolds(dir)
	if err != nil {
		s, err := samplePool(ctx, target, nil)
		return 0, s.Unit, err
	}
	c, err := checkPoolSpace(ctx, dir, target, nil)
	if err == nil && ctx.Value(poolServerKey{}) != nil {
		if err := c.prepare(ctx, true); err != nil {
			return 0, c.Unit, nil
		}
	}
	if errors.Is(err, errPoolReview) {
		// HA status still needs geometry, but cannot advertise free bytes.
		s, err := samplePool(ctx, target, nil)
		return 0, s.Unit, err
	}
	if err != nil {
		return 0, 0, err
	}
	inv := HAInventory{FreeBytes: c.Free, AllocationUnit: c.Unit}
	inv.subtractHolds(c.outstanding(holds), target, true)
	return inv.FreeBytes, inv.AllocationUnit, nil
}
