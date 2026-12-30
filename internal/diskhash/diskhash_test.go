package diskhash

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"slices"
	"testing"
	"testing/iotest"
)

func TestVector(t *testing.T) {
	disks := []Disk{{"root", "", 3, 4}, {"volume", "data", 2, 2}}
	const want = "4eef6533a3656988028f8d4736165af824f7ad73399feb0eb427ab4c655665e9"
	var index bytes.Buffer
	got, n, err := Build(t.Context(), bytes.NewReader([]byte("abc\x00de")), disks, nil, nil, &index)
	if err != nil || got != want || n != 6 {
		t.Fatal(got, n, err)
	}
	if size, err := Size(disks); err != nil || size != 64 {
		t.Fatal(size, err)
	}
	if got, err := Digest(disks, iotest.OneByteReader(bytes.NewReader(index.Bytes()))); err != nil || got != want {
		t.Fatal(got, err)
	}
	for _, bad := range [][]byte{index.Bytes()[:63], append(bytes.Clone(index.Bytes()), 0)} {
		if _, err := Digest(disks, bytes.NewReader(bad)); err == nil {
			t.Fatal("accepted wrong length")
		}
		if _, _, err := Build(t.Context(), bytes.NewReader([]byte("abc\x00de")), disks, bytes.NewReader(bad), []Range{{0, 6}}, io.Discard); err == nil {
			t.Fatal("accepted wrong parent length")
		}
	}
	for _, other := range [][]Disk{
		{disks[1], disks[0]},
		{disks[0], {"vol", "umedata", 2, 2}},
		{disks[0], {"volume", "data", 1, 2}},
	} {
		if got, err := Digest(other, bytes.NewReader(index.Bytes())); err != nil || got == want {
			t.Fatal(other, got, err)
		}
	}
}

type recordedImage struct {
	*bytes.Reader
	reads []Range
}

func (r *recordedImage) ReadAt(p []byte, off int64) (int, error) {
	r.reads = append(r.reads, Range{off, int64(len(p))})
	return r.Reader.ReadAt(p, off)
}

type holeImage struct {
	recordedImage
	data []int64
}

func (r *holeImage) Hole(off, length int64) bool {
	return !slices.ContainsFunc(r.data, func(pos int64) bool { return off <= pos && pos < off+length })
}

func TestBuildHoles(t *testing.T) {
	const b = BlockSize
	for _, tc := range []struct {
		name      string
		size      int64
		data      []int64
		reads     []Range
		readBytes int64
	}{
		{"short", b - 1, nil, []Range{{0, b - 1}}, b - 1},
		{"whole", b, nil, nil, 0},
		{"tail", b + 1, nil, []Range{{b, 1}}, 1},
		{"last byte", 2 * b, []int64{b - 1}, []Range{{0, b}}, b},
		{"first byte", 2 * b, []int64{b}, []Range{{b, b}}, b},
		{"interior byte", b, []int64{b/2 + 17}, []Range{{0, b}}, b},
		{"both edges", 4*b + 512, []int64{2*b - 1, 2 * b}, []Range{{b, b}, {2 * b, b}, {4 * b, 512}}, 2*b + 512},
	} {
		t.Run(tc.name, func(t *testing.T) {
			image := make([]byte, tc.size)
			for _, pos := range tc.data {
				image[pos] = 1
			}
			disks := []Disk{{"root", "", tc.size, tc.size}}
			want := check(t, image, disks, nil, nil)
			r := &holeImage{recordedImage{Reader: bytes.NewReader(image)}, tc.data}
			var index bytes.Buffer
			got, n, err := Build(t.Context(), r, disks, nil, nil, &index)
			if err != nil {
				t.Fatal(err)
			}
			if digest, err := Digest(disks, bytes.NewReader(want)); err != nil || got != digest || !bytes.Equal(index.Bytes(), want) {
				t.Fatalf("sparse index differs from full scan: got %s want %s: %v", got, digest, err)
			}
			if n != tc.readBytes || !slices.Equal(r.reads, tc.reads) {
				t.Fatalf("reads %v (%d bytes), want %v (%d bytes)", r.reads, n, tc.reads, tc.readBytes)
			}
		})
	}
}

// Independently encode a full scan and check both the output and the exact
// physical reads. The oracle checks every range against every logical block.
func check(t *testing.T, image []byte, disks []Disk, parent []byte, changes []Range) []byte {
	t.Helper()
	var src io.Reader
	if parent != nil {
		src = bytes.NewReader(parent)
	}
	r := &recordedImage{Reader: bytes.NewReader(image)}
	var out bytes.Buffer
	got, n, err := Build(t.Context(), r, disks, src, changes, &out)
	if err != nil {
		t.Fatal(err)
	}
	canonical := []byte("srv/diskhash/v1\x00")
	add := func(v int64) { canonical = binary.BigEndian.AppendUint64(canonical, uint64(v)) }
	add(4194304)
	add(int64(len(disks)))
	var expected []byte
	var reads []Range
	var base int64
	for _, d := range disks {
		for _, s := range []string{d.Role, d.ID} {
			add(int64(len(s)))
			canonical = append(canonical, s...)
		}
		add(d.Size)
		var i int64
		for block := range slices.Chunk(image[base:base+d.Size], 4194304) {
			start := base + i*4194304
			length := int64(len(block))
			if parent == nil || slices.ContainsFunc(changes, func(c Range) bool { return c.Offset < start+length && start < c.Offset+c.Length }) {
				reads = append(reads, Range{start, length})
			}
			h := sha256.Sum256(block)
			expected = append(expected, h[:]...)
			add(i)
			add(length)
			canonical = append(canonical, h[:]...)
			i++
		}
		if d.Span > d.Size {
			reads = append(reads, Range{base + d.Size, d.Span - d.Size})
		}
		base += d.Span
	}
	if want := fmt.Sprintf("%x", sha256.Sum256(canonical)); got != want || !bytes.Equal(expected, out.Bytes()) {
		t.Fatalf("got %s want %s", got, want)
	}
	if !slices.Equal(reads, r.reads) {
		t.Fatalf("reads %v want %v", r.reads, reads)
	}
	for _, read := range reads {
		n -= read.Length
	}
	if n != 0 {
		t.Fatalf("miscounted reads by %d", n)
	}
	return out.Bytes()
}

func TestHundredGenerations(t *testing.T) {
	const span = 2*BlockSize + 65536
	disks := []Disk{{"root", "", 2*BlockSize + 512, span}, {"volume", "a", 512, 65536}}
	image := make([]byte, span+65536)
	parent := check(t, image, disks, nil, nil)
	rng := rand.New(rand.NewPCG(1, 2))
	for gen := range 100 {
		start := rng.Int64N(2 * BlockSize)
		end := start + 1 + rng.Int64N(512)
		switch gen % 4 {
		case 0:
			for i := start; i < end; i++ {
				image[i] = byte(rng.Uint32())
			}
		case 1: // Clone from a different disk offset.
			copy(image[start:end], image[2*BlockSize:])
		case 2: // Discard or punch a hole.
			clear(image[start:end])
		case 3: // Truncate then grow back with a zero tail.
			end = disks[0].Size
			clear(image[start:end])
		}
		image[span+gen]++
		image[2*BlockSize+gen]++
		changes := []Range{{span + int64(gen), 1}, {2 * BlockSize, 65536 + 512}, {start, end - start}, {start, 1}}
		if gen%10 == 0 {
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if _, _, err := Build(ctx, bytes.NewReader(image), disks, bytes.NewReader(parent), changes, io.Discard); !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
		}
		parent = check(t, image, disks, parent, changes)
	}
	check(t, image, disks, parent, nil)
}

type shortWriter struct{}

func (shortWriter) Write(p []byte) (int, error) { return len(p) - 1, nil }

func TestFailures(t *testing.T) {
	for _, disks := range [][]Disk{nil, {{"root", "", 0, 1}}, {{"root", "", 2, 1}}, {{"root", "", 1, math.MaxInt64}, {"volume", "a", 1, 1}}} {
		if _, err := Size(disks); err == nil {
			t.Fatal(disks)
		}
	}
	disks := []Disk{{"root", "", 1, 2}}
	for _, image := range [][]byte{nil, {1}, {1, 1}} {
		if _, _, err := Build(t.Context(), bytes.NewReader(image), disks, nil, nil, io.Discard); err == nil {
			t.Fatal(image)
		}
	}
	if _, _, err := Build(t.Context(), bytes.NewReader([]byte{1, 1}), disks, bytes.NewReader(make([]byte, 32)), nil, io.Discard); err == nil {
		t.Fatal("skipped padding")
	}
	if _, _, err := Build(t.Context(), bytes.NewReader([]byte{1, 0}), disks, nil, nil, shortWriter{}); !errors.Is(err, io.ErrShortWrite) {
		t.Fatal("missed short write", err)
	}
}

func FuzzChanges(f *testing.F) {
	for _, size := range []int64{BlockSize - 1, BlockSize, BlockSize + 1, BlockSize + 512} {
		f.Add(size, size-1, int64(2))
		if size != BlockSize {
			f.Add(size, int64(BlockSize-1), int64(2))
		}
	}
	f.Add(int64(512), int64(1), int64(math.MaxInt64))
	f.Fuzz(func(t *testing.T, size, offset, length int64) {
		if size < 1 || size > BlockSize+512 {
			return
		}
		disks := []Disk{{"root", "", size, size}, {"volume", "a", 512, 512}}
		changes := []Range{{offset, length}}
		if offset < 0 || offset >= size+512 || length <= 0 || length > size+512-offset {
			if _, read, err := Build(t.Context(), bytes.NewReader(make([]byte, size+512)), disks, nil, changes, io.Discard); err == nil || read != 0 {
				t.Fatal(changes)
			}
			return
		}
		image := make([]byte, size+512)
		parent := check(t, image, disks, nil, nil)
		image[offset] = 1
		image[offset+length-1] = 2
		check(t, image, disks, parent, changes)
	})
}

func FuzzIndexAndPadding(f *testing.F) {
	f.Add(byte(0), byte(1), byte(0))
	f.Add(byte(32), byte(0), byte(1))
	f.Add(byte(63), byte(255), byte(0))
	f.Fuzz(func(t *testing.T, pos, mask, padding byte) {
		disks := []Disk{{"root", "", BlockSize + 512, BlockSize + 65536}}
		index := make([]byte, 64)
		index[0] = 1
		want, err := Digest(disks, bytes.NewReader(index))
		if err != nil {
			t.Fatal(err)
		}
		if mask == 0 {
			index[0], index[32] = index[32], index[0]
		} else {
			index[pos%64] ^= mask
		}
		got, err := Digest(disks, bytes.NewReader(index))
		if err != nil || got == want {
			t.Fatal("missed modified index", err)
		}
		image := make([]byte, disks[0].Span)
		image[BlockSize+512+int(pos)] = padding
		digest, n, err := Build(t.Context(), bytes.NewReader(image), disks, bytes.NewReader(index), nil, io.Discard)
		if padding != 0 {
			if err == nil {
				t.Fatal("accepted nonzero padding")
			}
		} else if err != nil || digest != got || n != 65536-512 {
			t.Fatal(digest, n, err)
		}
	})
}

func BenchmarkFullScan(b *testing.B) {
	for _, name := range []string{"zero", "dense", "last-byte"} {
		b.Run(name, func(b *testing.B) {
			block := make([]byte, BlockSize)
			switch name {
			case "dense":
				for i := range block {
					block[i] = byte(i)
				}
			case "last-byte":
				block[len(block)-1] = 1
			}
			image := bytes.NewReader(block)
			disks := []Disk{{"root", "", BlockSize, BlockSize}}
			b.SetBytes(BlockSize)
			for b.Loop() {
				if _, n, err := Build(b.Context(), image, disks, nil, nil, io.Discard); err != nil || n != BlockSize {
					b.Fatal(n, err)
				}
			}
		})
	}
}

func BenchmarkIndex1TiB(b *testing.B) {
	disks := []Disk{{"root", "", 1 << 40, 1 << 40}}
	n, err := Size(disks)
	if err != nil || n != 8<<20 {
		b.Fatal(n, err)
	}
	index := make([]byte, n)
	b.ReportAllocs()
	b.SetBytes(n)
	for b.Loop() {
		if _, read, err := Build(b.Context(), bytes.NewReader(nil), disks, bytes.NewReader(index), nil, io.Discard); err != nil || read != 0 {
			b.Fatal(read, err)
		}
	}
}
