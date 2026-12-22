package vmrunner

import (
	"bytes"
	"errors"
	"math"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"
	"srv/internal/diskhash"
	"srv/internal/storage"
)

func TestMigrationReleaseBinding(t *testing.T) {
	key := uuid.NewString()
	d := MigrationDisk{Layout: strings.Repeat("a", 64), ReleaseHash: releaseHash(key)}
	if !d.AllowsRelease(key) || d.AllowsRelease("") || d.AllowsRelease(uuid.NewString()) {
		t.Fatal("wrong sealed pack grant")
	}
	d.Layout = ""
	if d.AllowsRelease(key) {
		t.Fatal("accepted grant without pack")
	}
	d.ReleaseHash = ""
	if !d.AllowsRelease("") || d.AllowsRelease(key) {
		t.Fatal("legacy import accepted a sealed grant")
	}
}

func TestMigrationSparseCutover(t *testing.T) {
	p := MigrationPlan{BlockVerify: "incremental", Job: uuid.NewString(), Layout: strings.Repeat("a", 64), Start: "start", Size: migrationChunk, Parts: []MigrationPart{{Size: migrationChunk}}}
	id := p.Identity()
	p.Sparse = true
	if p.Identity() != id {
		t.Fatal("local policy changed parent identity")
	}
	old := checkPreCopySpace
	defer func() { checkPreCopySpace = old }()
	var got int64
	checkPreCopySpace = func(_ string, n int64) error { got = n; return nil }
	q := MigrationDiskRequest{EstimatedBytes: 512}
	if err := p.checkCutover(t.Context(), q, ""); err != nil || got != p.Size+64 {
		t.Fatal("A relaxed admission", got, err)
	}
	q.SparseCutover = true
	if err := p.checkCutover(t.Context(), q, ""); err != nil || got != 512+64+storage.PackMetadataBytes {
		t.Fatal("C missing estimate or index", got, err)
	}
	for _, q.EstimatedBytes = range []int64{-1, 0, math.MaxInt64} {
		if err := p.checkCutover(t.Context(), q, ""); err == nil {
			t.Fatal("accepted invalid estimate", q.EstimatedBytes)
		}
	}
}

func TestMigrationSparseEstimates(t *testing.T) {
	const size = 3*migrationChunk + 512
	for _, tc := range []struct {
		extents []int64
		want    int64
	}{
		{nil, 0},
		{[]int64{1, 512, 4096, 8192, size - 1, size}, migrationChunk + 512},
		{[]int64{migrationChunk - 1, migrationChunk + 1}, 2 * migrationChunk},
		{[]int64{4, 4}, -1},
		{[]int64{4, size + 1}, -1},
	} {
		i := 0
		got, source, err := estimateMigrationImage(t.Context(), size, func(pos int64, which int) (int64, error) {
			if which != []int{unix.SEEK_DATA, unix.SEEK_HOLE}[i%2] || i > 0 && pos != tc.extents[i-1] {
				t.Fatal("invalid extent cursor", pos, which)
			}
			if i == len(tc.extents) {
				return 0, unix.ENXIO
			}
			i++
			return tc.extents[i-1], nil
		})
		if (err != nil) != (tc.want < 0) || err == nil && (got != tc.want || source != "seek-data") {
			t.Fatal(tc, got, source, err)
		}
	}
	got, source, err := estimateMigrationImage(t.Context(), size, func(int64, int) (int64, error) { return 0, unix.EINVAL })
	if err != nil || got != size || source != "logical" {
		t.Fatal(got, source, err)
	}
	e := migrationEstimate{size: math.MaxInt64}
	if e.add(0, math.MaxInt64-2) != nil || e.add(100, 256) != nil || e.total != math.MaxInt64 || e.add(math.MaxInt64, 1) == nil {
		t.Fatal("overflow or duplicate candidate", e)
	}
	for status, want := range map[string]int64{"0 1024 thin 0 -": 0, "0 1024 thin 256 255": migrationChunk, "0 1024 thin 256 1023": 2 * migrationChunk, "0 1024 thin 128 1024": -1, "0 2048 thin 128 127": -1} {
		s := MigrationDiskStat{Logical: 1024 * 512}
		if err := s.estimateThin(status, 65536); (err != nil) != (want < 0) || err == nil && (s.EstimateSource != "thin-mapped" || s.EstimatedBytes != want) {
			t.Fatal(status, s, err)
		}
	}
}

func TestMigrationSparseDiscard(t *testing.T) {
	const base, size = 512, migrationChunk + 512
	for _, failure := range []error{nil, unix.EOPNOTSUPP, unix.EIO, unix.ENOSPC} {
		f, err := os.CreateTemp(t.TempDir(), "pack")
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		want := bytes.Repeat([]byte{42}, base+size+512)
		if _, err := f.Write(want); err != nil {
			t.Fatal(err)
		}
		clear(want[base : base+size])
		buf := migrationBuffers{window: &storage.WriteWindow{}, changes: []diskhash.Range{}}
		buf.punch = func(fd int, flags uint32, off, n int64) error {
			if flags != unix.FALLOC_FL_KEEP_SIZE|unix.FALLOC_FL_PUNCH_HOLE || off != 65536 || n != 65536 {
				t.Fatal(flags, off, n)
			}
			if failure != nil {
				return failure
			}
			return unix.Fallocate(fd, flags, off, n)
		}
		stat := MigrationDiskStat{EstimateSource: "compare"}
		apply := func() error {
			return buf.updateMigrationRange(t.Context(), f, base, MigrationPart{Size: size}, &stat, bytes.NewReader(make([]byte, size)), 0, size)
		}
		err = apply()
		if failure == unix.EIO || failure == unix.ENOSPC {
			if !errors.Is(err, failure) || len(buf.changes) != 0 {
				t.Fatal(failure, err)
			}
			continue
		}
		if err != nil || apply() != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(f.Name())
		if err != nil || !bytes.Equal(got, want) || stat.EstimatedBytes != size || stat.Written+stat.Punched != size || (stat.Punched == 65536) != (failure == nil) || !slices.Equal(buf.changes, []diskhash.Range{{Offset: base, Length: size}}) {
			t.Fatal(failure, stat, err, buf.changes)
		}
	}
}
