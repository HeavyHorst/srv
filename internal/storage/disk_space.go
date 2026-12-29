package storage

import (
	"errors"
	"fmt"
	"math"
	"os"

	"golang.org/x/sys/unix"
)

// DiskRuntimeFloorBytes is an initial host policy, not a guarantee against
// ENOSPC. Guests, COW metadata and unrelated host writers can consume space.
const DiskRuntimeFloorBytes int64 = 1 << 30

// PackMetadataBytes leaves headroom for COW, holes and publication on each host.
const PackMetadataBytes = 64 << 20

// CheckAvailableSpace compares measured user-available bytes with the floor
// and this operation's estimated payload. Reflink clones are not full copies.
func CheckAvailableSpace(available, payload int64) error {
	if payload < 0 || available < DiskRuntimeFloorBytes || payload > available-DiskRuntimeFloorBytes {
		return fmt.Errorf("insufficient available disk space: %d bytes available, %d runtime floor, %d estimated payload", available, DiskRuntimeFloorBytes, payload)
	}
	return nil
}

// CheckDiskSpace must be called after acquiring the payload lock for a bulk
// writer. Logical payload length is an estimate, not a Btrfs allocation bound.
func CheckDiskSpace(path string, payload int64) error {
	available, err := AvailableDiskSpace(path)
	if err != nil {
		return err
	}
	return CheckAvailableSpace(available, payload)
}

func AvailableDiskSpace(path string) (int64, error) {
	var fs unix.Statfs_t
	if err := unix.Statfs(path, &fs); err != nil {
		return 0, fmt.Errorf("measure available disk space at %s: %w", path, err)
	}
	if fs.Bsize <= 0 || fs.Bavail > uint64(math.MaxInt64)/uint64(fs.Bsize) {
		return 0, fmt.Errorf("invalid available disk measurement at %s", path)
	}
	free := int64(fs.Bavail) * fs.Bsize
	if holds := payloadHolds.Load(); holds != nil {
		id, err := diskSpaceID(path, fs)
		if err != nil {
			return 0, err
		}
		free = max(0, free-(*holds)[id])
	}
	return free, nil
}

// WriteWindow is held across ranges under the payload lock. Statfs may not
// reflect delayed allocation: keep counting writes until a successful sync.
type WriteWindow struct {
	Overhead, MinFree  int64
	file               *os.File
	remaining, pending int64
	measure            func(string) (int64, error)
}

func (w *WriteWindow) Reserve(f *os.File, n int64) error {
	const window = 8 << 20
	if n <= 0 || n > window || w.Overhead < 0 || w.Overhead > math.MaxInt64-n {
		return errors.New("invalid disk write budget")
	}
	if w.file != f {
		if w.pending != 0 {
			if err := w.file.Sync(); err != nil {
				return err
			}
		}
		w.file, w.pending, w.remaining = f, 0, 0
	}
	for w.remaining < n {
		free, err := w.available(f.Name())
		if err != nil {
			return err
		}
		room := free - DiskRuntimeFloorBytes - w.Overhead
		if room-w.pending >= n {
			w.remaining = min(window, room-w.pending)
			break
		}
		if w.pending == 0 {
			return CheckAvailableSpace(free, w.Overhead+n)
		}
		if err := f.Sync(); err != nil {
			return err
		}
		w.pending = 0
	}
	w.remaining -= n
	w.pending += n
	return nil
}

func (w *WriteWindow) Check(path string) error {
	w.remaining = 0
	_, err := w.available(path)
	return err
}

func (w *WriteWindow) available(path string) (int64, error) {
	measure := w.measure
	if measure == nil {
		measure = AvailableDiskSpace
	}
	free, err := measure(path)
	if err != nil {
		return 0, err
	}
	if w.MinFree == 0 || free < w.MinFree {
		w.MinFree = free
	}
	return free, CheckAvailableSpace(free, w.Overhead)
}
