package coldstore

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"srv/internal/diskhash"
)

var (
	deltaParent = uuid.UUID{1}
	deltaChild  = uuid.UUID{2}
	deltaImage  = deltaTLV(15, []byte("rootfs.img"))
)

func deltaTLV(id uint16, value []byte) []byte {
	b := binary.LittleEndian.AppendUint16(nil, id)
	b = binary.LittleEndian.AppendUint16(b, uint16(len(value)))
	return append(b, value...)
}

func deltaU64(id uint16, n uint64) []byte {
	return deltaTLV(id, binary.LittleEndian.AppendUint64(nil, n))
}

func deltaCommand(id uint16, attrs ...[]byte) []byte {
	b := make([]byte, 10)
	for _, a := range attrs {
		b = append(b, a...)
	}
	binary.LittleEndian.PutUint32(b, uint32(len(b)-10))
	binary.LittleEndian.PutUint16(b[4:], id)
	// Independent, uncomplemented CRC-32C as in the kernel.
	var crc uint32
	for _, v := range b {
		crc ^= uint32(v)
		for range 8 {
			crc = crc>>1 ^ (0x82f63b78 * (crc & 1))
		}
	}
	binary.LittleEndian.PutUint32(b[6:], crc)
	return b
}

func deltaStream(commands ...[]byte) []byte {
	return deltaStreamWithSnapshot(deltaParent, deltaChild, "disk", commands...)
}

func deltaV2(commands ...[]byte) []byte {
	b := deltaStream(commands...)
	b[13] = 2
	return b
}

func deltaPunch(mode uint32, offset, size uint64) []byte {
	return deltaCommand(23, deltaImage, deltaTLV(25, binary.LittleEndian.AppendUint32(nil, mode)), deltaU64(18, offset), deltaU64(4, size))
}

func decodeDelta(src io.Reader, parent, child uuid.UUID, size int64) ([]diskhash.Range, int64, error) {
	d := deltaState{parent: parent, child: child, size: uint64(size), current: uint64(size)}
	return d.decodeDelta(src)
}

func deltaStreamWithSnapshot(parent, child uuid.UUID, name string, commands ...[]byte) []byte {
	b := []byte("btrfs-stream\x00\x01\x00\x00\x00")
	b = append(b, deltaCommand(2, deltaTLV(15, []byte(name)), deltaTLV(1, child[:]), deltaU64(2, 20), deltaTLV(20, parent[:]), deltaU64(21, 10))...)
	for _, c := range commands {
		b = append(b, c...)
	}
	return append(b, deltaCommand(21)...)
}

func deltaCloneCmd(src uuid.UUID, trans, from, to, length uint64) []byte {
	return deltaCommand(16, deltaU64(18, to), deltaU64(24, length), deltaImage, deltaTLV(20, src[:]), deltaU64(21, trans), deltaTLV(22, []byte("rootfs.img")), deltaU64(23, from))
}

func TestDecodeDelta(t *testing.T) {
	timeval := make([]byte, 12)
	stream := deltaStream(
		deltaCommand(20, deltaTLV(15, nil), deltaTLV(11, timeval), deltaTLV(10, timeval), deltaTLV(9, timeval)),
		deltaCommand(18, deltaImage, deltaU64(5, 0600)),
		deltaCommand(19, deltaImage, deltaU64(6, 0), deltaU64(7, 0)),
		deltaCommand(15, deltaImage, deltaU64(18, 1), deltaTLV(19, []byte("abc"))),
		deltaCommand(15, deltaImage, deltaU64(18, 4), deltaTLV(19, make([]byte, 4096))),
		deltaCloneCmd(deltaParent, 10, 0, 8192, 4096),
		deltaCloneCmd(deltaChild, 20, 8192, 16384, 4096),
		deltaCommand(17, deltaImage, deltaU64(4, 32768)),
		deltaCommand(15, deltaImage, deltaU64(18, 65535), deltaTLV(19, []byte{1})),
		deltaCommand(17, deltaImage, deltaU64(4, 65536)),
	)
	got, n, err := decodeDelta(bytes.NewReader(stream), deltaParent, deltaChild, 65536)
	want := []diskhash.Range{{Offset: 1, Length: 4099}, {Offset: 8192, Length: 4096}, {Offset: 16384, Length: 4096}, {Offset: 32768, Length: 32768}}
	if err != nil || n != int64(len(stream)) || !slices.Equal(got, want) {
		t.Fatalf("got %v, %d bytes, %v", got, n, err)
	}
}

func TestDecodeDeltaRejects(t *testing.T) {
	write := deltaCommand(15, deltaImage, deltaU64(18, 0), deltaTLV(19, []byte{1}))
	stream := deltaStream(write)
	badCRC := bytes.Clone(stream)
	badCRC[len(badCRC)-11] ^= 1
	v3 := bytes.Clone(stream)
	v3[13] = 3
	badMagic := bytes.Clone(stream)
	badMagic[0] = 'B'
	snapshot := stream[17 : len(stream)-len(write)-10]
	for name, b := range map[string][]byte{
		"magic":            badMagic,
		"version":          v3,
		"crc":              badCRC,
		"wrong parent":     deltaStreamWithSnapshot(deltaChild, deltaChild, "disk"),
		"wrong child":      deltaStreamWithSnapshot(deltaParent, deltaParent, "disk"),
		"wrong name":       deltaStreamWithSnapshot(deltaParent, deltaChild, "other"),
		"second snapshot":  deltaStream(snapshot),
		"missing snapshot": append(bytes.Clone(stream[:17]), stream[17+len(snapshot):]...),
		"missing end":      stream[:len(stream)-10],
		"short header":     stream[:20],
		"short body":       stream[:len(stream)-11],
		"trailing":         append(bytes.Clone(stream), 0),
		"oversized":        deltaStream([]byte{255, 255, 0, 0, 15, 0, 0, 0, 0, 0}),
		"replacement":      deltaStream(deltaCommand(11, deltaImage)),
		"unknown":          deltaStream(deltaCommand(100)),
		"no data":          deltaStream(deltaCommand(22, deltaImage, deltaU64(18, 0), deltaU64(4, 1))),
		"root write":       deltaStream(deltaCommand(15, deltaTLV(15, nil), deltaU64(18, 0), deltaTLV(19, []byte{1}))),
		"other path":       deltaStream(deltaCommand(17, deltaTLV(15, []byte("../rootfs.img")), deltaU64(4, 65536))),
		"short tlv":        deltaStream(deltaCommand(17, deltaImage, []byte{4, 0, 8, 0, 0})),
		"wrong width":      deltaStream(deltaCommand(17, deltaImage, deltaTLV(4, []byte{1}))),
		"duplicate":        deltaStream(deltaCommand(17, deltaImage, deltaImage, deltaU64(4, 65536))),
		"extra":            deltaStream(deltaCommand(17, deltaImage, deltaU64(4, 65536), deltaU64(3, 1))),
		"final size":       deltaStream(deltaCommand(17, deltaImage, deltaU64(4, 1))),
		"overflow":         deltaStream(deltaCommand(15, deltaImage, deltaU64(18, math.MaxUint64), deltaTLV(19, []byte{1}))),
		"foreign clone":    deltaStream(deltaCloneCmd(uuid.UUID{3}, 10, 0, 1, 1)),
		"wrong trans":      deltaStream(deltaCloneCmd(deltaParent, 20, 0, 1, 1)),
		"clone source":     deltaStream(deltaCloneCmd(deltaParent, 10, 65536, 0, 1)),
		"clone length":     deltaStream(deltaCloneCmd(deltaParent, 10, 0, 1, math.MaxUint64)),
	} {
		if got, _, err := decodeDelta(bytes.NewReader(b), deltaParent, deltaChild, 65536); err == nil || got != nil {
			t.Errorf("%s: accepted %v", name, got)
		}
	}
	d := deltaState{ranges: make([]diskhash.Range, deltaMaxRanges)}
	if d.mark(2, 3) {
		t.Error("range cap not enforced")
	}
}

func TestDecodeDeltaV2(t *testing.T) {
	stream := deltaV2(
		deltaCommand(22, deltaImage, deltaU64(18, 1), deltaU64(4, 3)),
		deltaCloneCmd(deltaParent, 10, 0, 0, 4096),
		deltaPunch(3, 8192, 4096),
		deltaCloneCmd(deltaChild, 20, 0, 16384, 4096),
		deltaCloneCmd(deltaParent, 10, 0, 32768, 4096),
	)
	got, n, err := decodeDelta(bytes.NewReader(stream), deltaParent, deltaChild, 65536)
	want := []diskhash.Range{{Offset: 1, Length: 3}, {Offset: 8192, Length: 4096}, {Offset: 16384, Length: 4096}, {Offset: 32768, Length: 4096}}
	if err != nil || n != int64(len(stream)) || !slices.Equal(got, want) {
		t.Fatalf("got %v, %d bytes, %v", got, n, err)
	}
}

func TestLocalDelta(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	const block = diskhash.BlockSize
	const size = 50 << 30
	parent, child := filepath.Join(dir, "p/disk"), filepath.Join(dir, "c/disk")
	for i, path := range []string{parent, child} {
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
		f, err := os.Create(filepath.Join(path, "rootfs.img"))
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if err := f.Truncate(size); err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteAt([]byte{1}, []int64{size - block, block}[i]); err != nil {
			t.Fatal(err)
		}
	}
	stream := deltaV2(deltaCommand(22, deltaImage, deltaU64(18, block), deltaU64(4, 4096)), deltaPunch(3, 2*block, size-2*block))
	if err := os.WriteFile(filepath.Join(dir, "stream"), stream, 0600); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
[ "$*" = "send --proto 2 --no-data -p $PATH/p/disk -- $PATH/c/disk" ] || exit 2
if [ "$MODE" = block ]; then exec /bin/sleep 10; fi
/bin/cat "$PATH/stream" || exit 3
if [ "$MODE" = shrink ]; then : > "$PATH/p/disk/rootfs.img"; exit 0; fi
exit "$MODE"
`
	if err := os.WriteFile(filepath.Join(dir, "btrfs"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"0", "1", "block"} {
		t.Setenv("MODE", mode)
		timeout := 5 * time.Second
		if mode == "block" {
			timeout = 100 * time.Millisecond
		}
		ctx, cancel := context.WithTimeout(t.Context(), timeout)
		got, n, err := LocalDelta(ctx, parent, child, deltaParent.String(), deltaChild.String(), size)
		cancel()
		if mode == "block" {
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatal(err)
			}
		} else if mode == "0" {
			want := []diskhash.Range{{Offset: block, Length: 4096}, {Offset: size - block, Length: block}}
			if err != nil || n != int64(len(stream)) || !slices.Equal(got, want) {
				t.Fatalf("got %v, %d bytes, %v", got, n, err)
			}
		} else if err == nil || n != int64(len(stream)) || got != nil {
			t.Fatalf("mode %s: %v, %d, %v", mode, got, n, err)
		}
	}
	t.Setenv("MODE", "0")
	// An explicit >4 GiB hole may arrive with its length narrowed to u32.
	stream = deltaV2(deltaCommand(22, deltaImage, deltaU64(18, 2*block), deltaU64(4, 4096)))
	if err := os.WriteFile(filepath.Join(dir, "stream"), stream, 0600); err != nil {
		t.Fatal(err)
	}
	got, _, err := LocalDelta(t.Context(), parent, child, deltaParent.String(), deltaChild.String(), size)
	if err != nil || !slices.Equal(got, []diskhash.Range{{Offset: size - block, Length: block}}) {
		t.Fatalf("wrapped explicit hole: %v %v", got, err)
	}
	// At offset zero the child's first data block ends the hole well before
	// 4 GiB. The trailing holes cover the parent's last allocated block.
	for _, offset := range []uint64{0, size - (4 << 30), size - (8 << 30)} {
		stream = deltaV2(deltaCommand(22, deltaImage, deltaU64(18, offset), deltaU64(4, 0)))
		if err := os.WriteFile(filepath.Join(dir, "stream"), stream, 0600); err != nil {
			t.Fatal(err)
		}
		got, _, err := LocalDelta(t.Context(), parent, child, deltaParent.String(), deltaChild.String(), size)
		if offset == 0 {
			if err == nil || got != nil {
				t.Fatalf("accepted zero length for short hole: %v %v", got, err)
			}
		} else if err != nil || !slices.Equal(got, []diskhash.Range{{Offset: size - block, Length: block}}) {
			t.Fatalf("zero length at %d: %v %v", offset, got, err)
		}
	}
	t.Setenv("MODE", "shrink")
	if got, _, err := LocalDelta(t.Context(), parent, child, deltaParent.String(), deltaChild.String(), size); err == nil || got != nil {
		t.Fatalf("accepted truncated parent: %v %v", got, err)
	}
}

func FuzzDecodeDelta(f *testing.F) {
	f.Add(uint16(15), bytes.Join([][]byte{deltaImage, deltaU64(18, 0), deltaTLV(19, []byte{1})}, nil))
	f.Add(uint16(16), deltaCloneCmd(deltaParent, 10, 0, 4096, 4096)[10:])
	f.Add(uint16(17), deltaCommand(17, deltaImage, deltaU64(4, 65536))[10:])
	f.Fuzz(func(t *testing.T, cmd uint16, payload []byte) {
		if len(payload) > 65536 {
			return
		}
		// Recompute the CRC so mutations exercise the TLV and range checks.
		stream := deltaStream(deltaCommand(cmd, payload))
		ranges, n, err := decodeDelta(bytes.NewReader(stream), deltaParent, deltaChild, 65536)
		if err != nil {
			if ranges != nil {
				t.Fatal("partial ranges returned")
			}
			return
		}
		if n != int64(len(stream)) {
			t.Fatal(n)
		}
		for _, r := range ranges {
			if r.Offset < 0 || r.Length <= 0 || r.Offset > 65536-r.Length {
				t.Fatal(r)
			}
		}
	})
}
