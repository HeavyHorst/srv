package coldstore

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"os"
	"strings"
	"testing"

	"srv/internal/diskhash"
	"srv/internal/storage"
)

func packDecoder(full bool, free int64) *deltaState {
	b := &receiveBudget{overhead: receiveMetadata + 123, block: 4096, check: func(_ string, payload int64) error {
		return storage.CheckAvailableSpace(free, payload)
	}}
	d := &deltaState{receive: b, child: deltaChild, size: 65536}
	if !full {
		d.parent, d.current = deltaParent, d.size
	}
	return d
}

func TestReceiveBudgetDelayedWrites(t *testing.T) {
	zero := deltaCommand(15, deltaImage, deltaU64(18, 4095), deltaTLV(19, []byte{0, 0}))
	clone := deltaCloneCmd(deltaParent, 10, 0, 8192, 4096)
	stream := deltaStream(zero, zero, clone)
	const base = storage.DiskRuntimeFloorBytes + receiveMetadata + 123
	const total = base + 5*commandMetadata + 2*8192 + 4096
	for _, diff := range []int64{-1, 0, 1} {
		var out bytes.Buffer
		err := packDecoder(false, total+diff).forward(t.Context(), bytes.NewReader(stream), &out)
		if diff < 0 {
			if err == nil || !bytes.Equal(out.Bytes(), stream[:len(stream)-10]) {
				t.Fatalf("END not withheld: %v", err)
			}
		} else if err != nil || !bytes.Equal(out.Bytes(), stream) {
			t.Fatalf("at limit %+d: %v", diff, err)
		}
	}
	for _, tc := range []struct {
		free     int64
		withheld int
	}{
		{base + 3*commandMetadata + 2*8192 - 1, len(zero) + len(clone) + 10},
		{base + 4*commandMetadata + 2*8192 + 4096 - 1, len(clone) + 10},
	} {
		var out bytes.Buffer
		err := packDecoder(false, tc.free).forward(t.Context(), bytes.NewReader(stream), &out)
		if err == nil || !bytes.Equal(out.Bytes(), stream[:len(stream)-tc.withheld]) {
			t.Fatalf("over-budget command forwarded: %v", err)
		}
	}
	d := packDecoder(false, math.MaxInt64)
	d.size, d.current = math.MaxInt64, math.MaxInt64
	huge := deltaStream(deltaCloneCmd(deltaParent, 10, 0, 0, math.MaxInt64))
	if err := d.forward(t.Context(), bytes.NewReader(huge), io.Discard); err == nil || !strings.Contains(err.Error(), "overflow") {
		t.Fatalf("rounded clone: %v", err)
	}
}

func TestReceiveBudgetV2(t *testing.T) {
	stamp := make([]byte, 12)
	stream := deltaV2(
		deltaCommand(20, deltaTLV(15, nil), deltaTLV(9, stamp), deltaTLV(10, stamp), deltaTLV(11, stamp), deltaTLV(12, stamp)),
		deltaCommand(24, deltaImage, deltaU64(26, 0)),
		deltaCommand(15, deltaImage, deltaU64(18, 0), []byte{19, 0}, make([]byte, 128<<10)),
		deltaCloneCmd(deltaParent, 10, 0, 0, 4096),
		deltaPunch(3, 0, 128<<10),
		deltaPunch(3, 1, 4096),
		deltaPunch(3, 1, 1),
	)
	const charge = 128<<10 + 4*4096 // write, clone, two partial edges, one partial block
	const free = storage.DiskRuntimeFloorBytes + receiveMetadata + 123 + 9*commandMetadata + charge
	for _, diff := range []int64{0, -1} {
		d := packDecoder(false, free+diff)
		d.size, d.current = 128<<10, 128<<10
		d.receive.stats = &ReceiveStats{}
		var out bytes.Buffer
		err := d.forward(t.Context(), bytes.NewReader(stream), &out)
		if diff == 0 {
			if err != nil || !bytes.Equal(out.Bytes(), stream) || d.receive.stats.Charged != charge {
				t.Fatalf("charged %d: %v", d.receive.stats.Charged, err)
			}
		} else if err == nil || !bytes.Equal(out.Bytes(), stream[:len(stream)-10]) {
			t.Fatalf("END not withheld: %v", err)
		}
	}
}

func TestReceiveBudgetV2Rejects(t *testing.T) {
	stamp := make([]byte, 12)
	prefix := deltaV2()
	prefix = prefix[:len(prefix)-10]
	for name, cmd := range map[string][]byte{
		"no data":     deltaCommand(22, deltaImage, deltaU64(18, 0), deltaU64(4, 1)),
		"encoded":     deltaCommand(25),
		"file flags":  deltaCommand(24, deltaImage, deltaU64(26, 1)),
		"no otime":    deltaCommand(20, deltaImage, deltaTLV(9, stamp), deltaTLV(10, stamp), deltaTLV(11, stamp)),
		"allocation":  deltaPunch(0, 0, 4096),
		"extra flags": deltaPunch(7, 0, 4096),
		"wide flags":  deltaCommand(23, deltaImage, deltaU64(25, 3), deltaU64(18, 0), deltaU64(4, 1)),
		"overflow":    deltaPunch(3, math.MaxUint64, 4096),
		"empty write": deltaCommand(15, deltaImage, deltaU64(18, 0), []byte{19, 0}),
		"early data":  deltaCommand(15, deltaImage, []byte{19, 0}, deltaU64(18, 0)),
		"oversized":   deltaCommand(15, make([]byte, 192<<10)),
	} {
		var out bytes.Buffer
		err := packDecoder(false, math.MaxInt64).forward(t.Context(), bytes.NewReader(deltaV2(cmd)), &out)
		if err == nil || !bytes.Equal(out.Bytes(), prefix) {
			t.Fatalf("%s: forwarded bad command: %v", name, err)
		}
	}
	shrink := deltaCommand(17, deltaImage, deltaU64(4, 0))
	for _, stream := range [][]byte{deltaV2(shrink, deltaPunch(3, 0, 65536)), deltaStream(deltaPunch(3, 0, 4096))} {
		if err := packDecoder(false, math.MaxInt64).forward(t.Context(), bytes.NewReader(stream), io.Discard); err == nil {
			t.Fatal("accepted invalid hole stream")
		}
	}
}

func TestReceiveBudgetFull(t *testing.T) {
	begin := deltaCommand(1, deltaTLV(15, []byte("disk")), deltaTLV(1, deltaChild[:]), deltaU64(2, 20))
	orphan := deltaTLV(15, []byte("o257-11-0"))
	create := deltaCommand(3, orphan, deltaU64(3, 257))
	rename := deltaCommand(9, orphan, deltaTLV(16, []byte("rootfs.img")))
	truncate := deltaCommand(17, deltaImage, deltaU64(4, 65536))
	end := deltaCommand(21)
	prefix := bytes.Join([][]byte{[]byte(deltaHeader), begin, create, rename}, nil)
	stream := bytes.Join([][]byte{prefix, truncate, end}, nil)
	var out bytes.Buffer
	free := int64(storage.DiskRuntimeFloorBytes + receiveMetadata + 123 + 5*commandMetadata)
	if err := packDecoder(true, free).forward(t.Context(), bytes.NewReader(stream), &out); err != nil || !bytes.Equal(out.Bytes(), stream) {
		t.Fatalf("sparse truncate: %v", err)
	}
	badCRC := bytes.Clone(truncate)
	badCRC[6] ^= 1
	for _, bad := range [][]byte{badCRC, truncate[:11], create, rename, deltaCommand(22), end,
		deltaCommand(15, deltaImage, deltaU64(18, 65536), deltaTLV(19, []byte{1})),
		deltaCloneCmd(deltaParent, 10, 0, 0, 1)} {
		out.Reset()
		src := bytes.Join([][]byte{prefix, bad, truncate, end}, nil)
		if err := packDecoder(true, math.MaxInt64).forward(t.Context(), bytes.NewReader(src), &out); err == nil || !bytes.Equal(out.Bytes(), prefix) {
			t.Fatalf("forwarded invalid command %x: %v", bad, err)
		}
	}
	for _, src := range [][]byte{deltaStream(), append(bytes.Clone(stream), 0),
		bytes.Join([][]byte{[]byte(deltaHeader), begin, create, deltaCommand(9, orphan, deltaTLV(16, []byte("../rootfs.img"))), truncate, end}, nil)} {
		if err := packDecoder(true, math.MaxInt64).forward(t.Context(), bytes.NewReader(src), io.Discard); err == nil {
			t.Fatal("accepted invalid full stream")
		}
	}
}

func TestReceiveBudgetPipeline(t *testing.T) {
	// Even a blocking file input must go through the relay, never direct stdin.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := w.Write(deltaStream(deltaCommand(22))); err != nil {
		t.Fatal(err)
	}
	w.Close()
	err = runStreamPipeline(t.Context(), "", r, io.Discard, packDecoder(false, math.MaxInt64), []string{"cat"})
	if err == nil || !strings.Contains(err.Error(), "unsupported delta command") {
		t.Fatalf("pipeline bypass: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := packDecoder(false, math.MaxInt64).forward(ctx, bytes.NewReader(deltaStream()), io.Discard); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel: %v", err)
	}
}

func TestReceiveBudgetBinding(t *testing.T) {
	root := t.TempDir()
	for _, extra := range []int64{-1, math.MaxInt64} {
		if _, err := WithReceiveBudget(t.Context(), root, 65536, extra); err == nil {
			t.Fatal("invalid reservation")
		}
	}
	s := server{root: root}
	o := testObject()
	o.Size = 65536
	spec := &IndexSpec{Disks: []diskhash.Disk{{Role: "root", Size: o.Size, Span: o.Size}}}
	n, err := diskhash.Size(spec.Disks)
	if err != nil {
		t.Fatal(err)
	}
	b := receiveBudget{root: root, size: o.Size, overhead: receiveMetadata + 2*n - 1, check: func(string, int64) error { return nil }}
	ctx := context.WithValue(t.Context(), receiveBudgetKey{}, b)
	if _, err := s.receiveDecoder(ctx, o, spec, ""); err == nil {
		t.Fatal("short index reservation")
	}
	b.overhead++
	ctx = context.WithValue(t.Context(), receiveBudgetKey{}, b)
	if d, err := s.receiveDecoder(ctx, o, spec, ""); err != nil || d == nil {
		t.Fatalf("indexed decoder: %v", err)
	}
	if _, err := s.receiveDecoder(WithReceiveParent(ctx, "bad"), o, nil, ""); err == nil {
		t.Fatal("invalid previous")
	}
	o.Size++
	if _, err := s.receiveDecoder(ctx, o, nil, ""); err == nil {
		t.Fatal("different logical size")
	}
}
