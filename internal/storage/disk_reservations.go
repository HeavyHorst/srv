package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sync/atomic"

	"golang.org/x/sys/unix"
)

// The runner publishes these promises atomically under the payload flock.
// Both the service and runner read them under that same lock. Neither st_dev
// nor statfs.f_fsid is shared across Btrfs subvolumes; use FS_INFO there.
type DiskReservations map[string]map[string]int64

func DiskReservationPath(dataDir string) string {
	return filepath.Join(dataDir, ".host-locks", "ha-space-v1.json")
}

func DiskSpaceID(path string) (string, error) {
	var fs unix.Statfs_t
	if err := unix.Statfs(path, &fs); err != nil {
		return "", err
	}
	return diskSpaceID(path, fs)
}

func diskSpaceID(path string, fs unix.Statfs_t) (string, error) {
	if fs.Type == unix.BTRFS_SUPER_MAGIC {
		return FilesystemUUID(path)
	}
	return fmt.Sprint(fs.Fsid), nil
}

func ReadDiskReservations(dataDir string) (DiskReservations, error) {
	jobs := make(DiskReservations)
	b, err := os.ReadFile(DiskReservationPath(dataDir))
	if errors.Is(err, os.ErrNotExist) {
		return jobs, nil
	}
	if err != nil {
		return nil, err
	}
	if json.Unmarshal(b, &jobs) != nil || jobs == nil {
		return nil, errors.New("invalid HA disk reservations")
	}
	for id, job := range jobs {
		if id == "" || len(job) == 0 {
			return nil, errors.New("invalid HA disk reservation")
		}
		for fs, n := range job {
			if fs == "" || n <= 0 {
				return nil, errors.New("invalid HA disk charge")
			}
		}
	}
	return jobs, nil
}

type diskReservationKey struct{}

func WithDiskReservation(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, diskReservationKey{}, id)
}

// Space checks (including streaming write windows) do not take a context.
// Keep the immutable snapshot for the lifetime of the exclusive host lock.
var payloadHolds atomic.Pointer[map[string]int64]

func loadPayloadHolds(ctx context.Context, dataDir string) (func(), error) {
	jobs, err := ReadDiskReservations(dataDir)
	if err != nil {
		return nil, err
	}
	owner, _ := ctx.Value(diskReservationKey{}).(string)
	holds := make(map[string]int64)
	for id, job := range jobs {
		if id == owner {
			continue
		}
		for fs, n := range job {
			if n > math.MaxInt64-holds[fs] {
				return nil, errors.New("HA disk reservations overflow")
			}
			holds[fs] += n
		}
	}
	if len(holds) == 0 {
		return func() {}, nil
	}
	if !payloadHolds.CompareAndSwap(nil, &holds) {
		return nil, errors.New("conflicting host payload locks")
	}
	return func() { payloadHolds.CompareAndSwap(&holds, nil) }, nil
}
