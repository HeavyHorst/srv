package storage

import (
	"errors"
	"math"
	"os"
	"testing"

	"golang.org/x/sys/unix"
)

func TestWriteWindow(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "pack")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	const indexes, block = 192, 128 << 10
	for _, diff := range []int64{-1, 0, 1} {
		free := DiskRuntimeFloorBytes + indexes + block + diff
		w := WriteWindow{Overhead: indexes, measure: func(string) (int64, error) { return free, nil }}
		if err := w.Reserve(f, block); (err != nil) != (diff < 0) || w.MinFree != free {
			t.Fatal(diff, err, w.MinFree)
		}
	}
	w := WriteWindow{Overhead: math.MaxInt64}
	if w.Reserve(f, 1) == nil {
		t.Fatal("accepted overflowing overhead")
	}
	w = WriteWindow{measure: func(string) (int64, error) { return math.MaxInt64, unix.EIO }}
	if !errors.Is(w.Reserve(f, 1), unix.EIO) {
		t.Fatal("accepted failed measurement")
	}
}

func TestWriteWindowDelayedAllocation(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "pack")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	const window = 8 << 20
	calls := 0
	w := WriteWindow{measure: func(string) (int64, error) {
		calls++
		if calls < 3 {
			return DiskRuntimeFloorBytes + window, nil
		}
		return DiskRuntimeFloorBytes, nil // Only visible after sync.
	}}
	for range 64 {
		if err := w.Reserve(f, window/64); err != nil || calls != 1 {
			t.Fatal(err, calls)
		}
	}
	if err := w.Reserve(f, 1); err == nil || calls != 3 {
		t.Fatal("reused unsynced budget", err, calls)
	}
	calls = 0
	if err := w.Reserve(f, window); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := w.Reserve(f, 1); !errors.Is(err, os.ErrClosed) {
		t.Fatal("ignored sync failure", err)
	}
}
