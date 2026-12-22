package offsite

import (
	"bytes"
	"encoding/binary"
	"testing"
	"time"

	"github.com/folbricht/desync"
	"golang.org/x/sys/unix"
)

func TestIndexMatchesDesync(t *testing.T) {
	s, err := Open(Config{Directory: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer s.objects.(*directoryObjects).root.Close()
	idx := newIndex()
	idx.Chunks = []desync.IndexChunk{
		{ID: desync.ChunkID{1}, Size: chunkSize},
		{ID: desync.ChunkID{31: 2}, Start: chunkSize, Size: 512},
	}
	var table bytes.Buffer
	if _, err := idx.WriteTo(&table); err != nil {
		t.Fatal(err)
	}
	for _, blocks := range [][]byte{nil, bytes.Repeat([]byte{3}, 32)} {
		key := indexKey("test", "rootfs")
		if _, err := s.putIndex(t.Context(), key, idx, blocks); err != nil {
			t.Fatal(err)
		}
		got, err := s.Get(t.Context(), key, maxIndex)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, append(table.Bytes(), blocks...)) {
			t.Fatalf("index differs from desync with %d trailer bytes", len(blocks))
		}
	}
}

// Run one case per Linux process: Maxrss is a process lifetime high-water mark.
// for size in 1TiB limit; do for op in encode parent; do
//
//	GOMAXPROCS=2 GOMEMLIMIT=1400MiB go test ./internal/offsite -run '^$' \
//	  -bench "^BenchmarkIndexRAM$/$size$/$op$" -benchtime=1x -benchmem
//
// done; done
// Parent stops at capture.finish, before presence checks and manifest publication.
// The initial fixture write counts towards peak RSS but not time or allocations.
func BenchmarkIndexRAM(b *testing.B) {
	const limit = int64((maxIndex - indexOverhead) / 48 * chunkSize)
	if !FitsIndex(limit, true) || FitsIndex(limit+1, true) {
		b.Fatal("update benchmark geometry for the delta index limit")
	}
	for _, tc := range []struct {
		name string
		size int64
	}{{"1TiB", 1 << 40}, {"limit", limit}} {
		for _, op := range []string{"encode", "parent"} {
			b.Run(tc.name+"/"+op, func(b *testing.B) {
				s, err := Open(Config{Directory: b.TempDir()})
				if err != nil {
					b.Fatal(err)
				}
				defer s.objects.(*directoryObjects).root.Close()
				ctx := b.Context()
				parent := manifest{Info: Info{ID: "parent", CreatedAt: time.Unix(1, 0)}, Disks: make(map[string]disk)}
				w := s.newDeltaWriter(ctx, &parent, nil)
				if err := w.Begin("rootfs", tc.size, false); err != nil {
					b.Fatal(err)
				}
				// Populate metadata only, touching every page without any disk payload.
				for i := range w.idx.Chunks {
					c := desync.IndexChunk{Start: uint64(i) * chunkSize, Size: chunkSize}
					binary.LittleEndian.PutUint64(c.ID[:], uint64(i+1))
					w.idx.Chunks[i] = c
				}
				for i := range w.idx.blocks {
					w.idx.blocks[i] = byte(i)
				}
				w.next = tc.size
				if op == "parent" {
					if err := w.finish(); err != nil {
						b.Fatal(err)
					}
				}
				b.ReportAllocs()
				for b.Loop() {
					if op == "encode" {
						if _, err := s.putIndex(ctx, indexKey(parent.ID, "rootfs"), w.idx.Index, w.idx.blocks); err != nil {
							b.Fatal(err)
						}
						continue
					}
					child := manifest{Info: Info{ID: "child", CreatedAt: time.Unix(2, 0)}, Disks: make(map[string]disk)}
					capture := s.newDeltaWriter(ctx, &child, &parent)
					if err := capture.Begin("rootfs", tc.size, true); err != nil {
						b.Fatal(err)
					}
					if err := capture.finish(); err != nil {
						b.Fatal(err)
					}
					if child.Disks["rootfs"].IndexHash != parent.Disks["rootfs"].IndexHash {
						b.Fatal("unchanged index differs from parent")
					}
				}
				var usage unix.Rusage
				if err := unix.Getrusage(unix.RUSAGE_SELF, &usage); err != nil {
					b.Fatal(err)
				}
				b.ReportMetric(float64(usage.Maxrss), "peak-RSS-KiB")
			})
		}
	}
}
