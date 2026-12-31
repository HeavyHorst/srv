package vmrunner

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"
	"srv/internal/coldstore"
	"srv/internal/diskhash"
	"srv/internal/storage"
	"srv/internal/transfer"
)

func checkHARoundAdmission(t *testing.T, s *Server, run func() error) {
	t.Helper()
	acquire := storage.AcquirePayload
	defer func() { storage.AcquirePayload = acquire }()
	failed := errors.New("payload lock failed")
	storage.AcquirePayload = func(ctx context.Context, _ string) (context.Context, func(), error) {
		if leave, err := s.receives.Reserve(storage.Cutover{}); err == nil {
			leave()
			t.Fatal("cutover admitted while HA queued for payload")
		}
		return ctx, nil, failed
	}
	if err := run(); !errors.Is(err, failed) {
		t.Fatal(err)
	}
	leave, err := s.receives.Reserve(storage.Cutover{})
	if err != nil {
		t.Fatal(err)
	}
	defer leave()
	if err := run(); err == nil || !strings.Contains(err.Error(), "cutover in progress") {
		t.Fatal("HA did not yield before payload lock", err)
	}
}

func checkHARoundBusyPayload(t *testing.T, run func(context.Context) error) {
	t.Helper()
	acquire := storage.AcquirePayload
	defer func() { storage.AcquirePayload = acquire }()
	storage.AcquirePayload = func(ctx context.Context, _ string) (context.Context, func(), error) {
		<-ctx.Done()
		return ctx, nil, ctx.Err()
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if err := run(ctx); !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
		t.Fatalf("expected bounded admission refusal, got %v (caller: %v)", err, ctx.Err())
	}
}

func TestHARoundCopyImages(t *testing.T) {
	f := newColdFixture(t)
	invalidate := invalidateHARoundTarget
	t.Cleanup(func() { invalidateHARoundTarget = invalidate })
	invalidateHARoundTarget = func(*os.File) error { return nil }
	create, command := storage.CreateSubvolume, storage.Command
	clone, inode, delta := offsiteReflink, offsiteInode, offsiteImageDelta
	t.Cleanup(func() {
		storage.CreateSubvolume, storage.Command = create, command
		offsiteReflink, offsiteInode, offsiteImageDelta = clone, inode, delta
	})
	storage.CreateSubvolume = func(_ context.Context, path string) error {
		f.volume(path, nil, "", "")
		return os.Remove(filepath.Join(path, "rootfs.img"))
	}
	storage.Command = func(context.Context, ...string) ([]byte, error) { return nil, nil }
	offsiteInode = func(string, int64) (coldstore.ImageInode, error) {
		return coldstore.ImageInode{Inode: 257, Generation: 1, Sequence: 1}, nil
	}
	offsiteReflink = func(dst, src int) error {
		data, err := os.ReadFile("/proc/self/fd/" + strconv.Itoa(src))
		if err != nil {
			return err
		}
		_, err = unix.Write(dst, data)
		return err
	}
	offsiteImageDelta = func(ctx context.Context, parent, child, left, right string, size int64) ([]diskhash.Range, int64, error) {
		id, err := storage.InspectSubvolume(ctx, child)
		if err != nil || id.ParentUUID != left || id.UUID != right {
			t.Fatal("wrong snapshot parent")
		}
		if size == 1024 {
			return nil, 0, errors.New("delta unavailable")
		}
		return []diskhash.Range{{Offset: size - 1, Length: 1}}, 0, nil
	}
	q := haCopyFixture()
	q.Disks[1].Block = BlockVolume{SizeBytes: 1024}
	q.Action, q.Generation, q.OperationID = "precopy-reserve", 1, uuid.NewString()
	q.Set.RequestID = q.OperationID
	q.PreCopy = &HAPreCopy{Version: 1, Direction: "enable", Series: uuid.NewString(), Binding: receiptKey("binding"), Actor: "test", Owner: HALiveOwner{RequestID: uuid.NewString(), BootID: uuid.NewString(), PID: 123, Ticks: 12}}
	layout, err := haCopyLayout(q)
	if err != nil {
		t.Fatal(err)
	}
	primary := haCopyFiles(t, layout, "primary")
	root := filepath.Join(f.disk, "rootfs.img")
	volume := filepath.Join(filepath.Dir(f.disk), "volumes", q.Disks[1].ID, "data.img")
	if err := os.MkdirAll(filepath.Dir(volume), 0700); err != nil {
		t.Fatal(err)
	}
	for i, path := range []string{root, volume} {
		primary[i].seq = uint64(i + 1)
		data := make([]byte, layout[i].Size)
		data[len(data)-1] = 42
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := primary[i].file.WriteAt(bytes.Repeat([]byte{1}, len(data)), 0); err != nil {
			t.Fatal(err)
		}
	}
	mockHARoundDrives(t, f.s, q.Name, root)
	dir := t.TempDir()
	first, second, third := uuid.NewString(), uuid.NewString(), uuid.NewString()
	check := func(context.Context) error { return nil }
	ctx := t.Context()
	checkHARoundAdmission(t, f.s, func() error {
		_, err := f.s.copyHARound(ctx, q, dir, haRoundJournal{Candidate: first}, primary, check)
		return err
	})
	initial, err := f.s.copyHARound(ctx, q, dir, haRoundJournal{Candidate: first}, primary, check)
	if err != nil {
		t.Fatal(err)
	}
	for i, d := range layout {
		if initial.Disks[i] != (HADataDisk{d.ID, d.Size, d.Size, d.Size}) {
			t.Fatal(initial)
		}
	}
	if err := os.WriteFile(root, make([]byte, layout[0].Size), 0600); err != nil {
		t.Fatal(err)
	}
	state := haRoundJournal{Parent: first, Candidate: second, Digest: initial.Digest}
	next, err := f.s.copyHARound(ctx, q, dir, state, primary, check)
	if err != nil {
		t.Fatal(err)
	}
	if next.Digest == initial.Digest || next.Disks[0] != (HADataDisk{layout[0].ID, 512, 512, 512}) || next.Disks[1] != (HADataDisk{layout[1].ID, 1024, 0, 0}) {
		t.Fatal(next)
	}
	if digest, err := haCopyVerified(ctx, layout, primary, nil); err != nil || digest != next.Digest {
		t.Fatalf("full verification: %s %v", digest, err)
	}
	if err := f.s.releaseHARound(ctx, q, dir, first); err != nil {
		t.Fatal(err)
	}
	other := q
	other.InstanceID = uuid.NewString()
	if err := f.s.releaseHARound(ctx, other, dir, second); err == nil {
		t.Fatal("released foreign round")
	}
	state.Parent, state.Candidate = second, third
	if _, err := f.s.copyHARound(ctx, q, dir, state, primary, check); err == nil {
		t.Fatal("accepted different confirmed digest")
	}
	state.Digest = next.Digest
	primary[1].seq++
	if _, err := f.s.copyHARound(ctx, q, dir, state, primary, check); err == nil {
		t.Fatal("accepted changed target")
	}
	primary[1].seq--
	req := HARoundRequest{Action: "final", Job: q, Round: 2, Parent: second, Digest: next.Digest, ID: third}
	state.Job, state.Round, state.Sequences, state.Candidate = q.OperationID, req.Round, []uint64{1, 2}, ""
	if err := atomicColdJSON(filepath.Join(dir, "copy-v1.json"), state, 0600); err != nil {
		t.Fatal(err)
	}
	state.Candidate, state.Final = req.ID, &haFinalReceipt{Binding: req.handoffBinding()}
	checkHARoundBusyPayload(t, func(ctx context.Context) error {
		_, err := f.s.copyHARound(ctx, q, dir, state, primary, check)
		return err
	})
	if got, err := readHARoundJournal(dir, req); err != nil || got.Candidate != "" || got.Parent != second || got.Digest != next.Digest {
		t.Fatal("busy final dirtied confirmed parent", got, err)
	}
	// Interrupt after a real incremental write, not an unchanged round.
	if err := os.WriteFile(volume, bytes.Repeat([]byte{7}, 1024), 0600); err != nil {
		t.Fatal(err)
	}
	checks := 0
	stop := errors.New("lost quorum")
	_, err = f.s.copyHARound(ctx, q, dir, state, primary, func(context.Context) error {
		checks++
		if checks == 3 {
			return stop
		}
		return nil
	})
	if !errors.Is(err, stop) {
		t.Fatal(err)
	}
	if got, err := readHARoundJournal(dir, req); err != nil || got.Candidate != third || got.Final != nil {
		t.Fatal("interrupted final missing dirty marker", got, err)
	}
	var tail [1]byte
	if _, err := primary[1].file.ReadAt(tail[:], 1023); err != nil || tail[0] != 7 {
		t.Fatalf("interruption before target write: %v %v", tail, err)
	}
	if _, err := os.Lstat(haRoundPath(dir, third) + ".verified"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("published interrupted round")
	}
	state.Parent, state.Candidate = third, uuid.NewString()
	if _, err := f.s.copyHARound(ctx, q, dir, state, primary, check); err == nil {
		t.Fatal("accepted incomplete round")
	}
	index := haRoundPath(dir, second) + ".index"
	b, err := os.ReadFile(index)
	if err != nil {
		t.Fatal(err)
	}
	b[0] ^= 1
	if err := os.WriteFile(index, b, 0600); err != nil {
		t.Fatal(err)
	}
	state.Parent = second
	if _, err := f.s.copyHARound(ctx, q, dir, state, primary, check); err == nil || !strings.Contains(err.Error(), "index digest") {
		t.Fatalf("bad index: %v", err)
	}
	for _, id := range []string{third, second, third, second} {
		if err := f.s.releaseHARound(ctx, q, dir, id); err != nil {
			t.Fatal(err)
		}
		key, _ := haRoundBinding(q, id)
		if _, err := os.Lstat(f.s.haRoundImages(key)); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("image leak")
		}
	}
	if intent, err := readBackupFile(filepath.Join(dir, "copy-intent.json")); err != nil || string(intent) != `"`+third+`"` {
		t.Fatalf("lost evidence of the interrupted write: %s %v", intent, err)
	}
}

func TestHARoundCopyBlocks(t *testing.T) {
	layout, err := haCopyLayout(haCopyFixture())
	if err != nil {
		t.Fatal(err)
	}
	src, dst := haCopyFiles(t, layout, "source"), haCopyFiles(t, layout, "primary")
	// A real ioctl on a regular file must fail, not fall back to cached I/O.
	if _, err := copyHARoundBlocks(t.Context(), layout, src, dst, nil, nil, io.Discard); !errors.Is(err, unix.ENOTTY) {
		t.Fatalf("expected BLKFLSBUF failure: %v", err)
	}
	invalidate := invalidateHARoundTarget
	t.Cleanup(func() { invalidateHARoundTarget = invalidate })
	flushed := 0
	invalidateHARoundTarget = func(f *os.File) error {
		if f != dst[flushed%len(dst)].file {
			t.Fatal("invalidated a different pin")
		}
		flushed++
		return nil
	}
	var index bytes.Buffer
	if _, err := copyHARoundBlocks(t.Context(), layout, src, dst, nil, nil, &index); err != nil {
		t.Fatal(err)
	}
	for i, d := range layout {
		if _, err := src[i].file.WriteAt([]byte{1}, d.Size-1); err != nil {
			t.Fatal(err)
		}
	}
	changes := []diskhash.Range{{Offset: layout[0].Size + 1023, Length: 1}, {Offset: diskhash.BlockSize - 1, Length: 513}}
	var next bytes.Buffer
	result, err := copyHARoundBlocks(t.Context(), layout, src, dst, index.Bytes(), changes, &next)
	if err != nil || flushed != 2*len(dst) || result.Disks[0].ReadBytes != layout[0].Size || result.Disks[0].VerifiedBytes != 512 || result.Disks[1].WrittenBytes != 1024 {
		t.Fatal(result, err)
	}
	if digest, err := haCopyVerified(t.Context(), layout, dst, nil); err != nil || digest != result.Digest {
		t.Fatal(digest, err)
	}
	for i, d := range layout {
		if _, err := src[i].file.WriteAt([]byte{0}, d.Size-1); err != nil {
			t.Fatal(err)
		}
	}
	// The meter runs after the read. Corrupt disk 1 while verifying disk 0.
	ctx := transfer.WithGrant(t.Context(), func(_ context.Context, r transfer.Request) error {
		if r.Direction == transfer.Read && r.Pool == "primary" {
			_, err := dst[1].file.WriteAt([]byte{1}, 1023)
			return err
		}
		return nil
	}, "ha")
	if _, err := copyHARoundBlocks(ctx, layout, src, dst, next.Bytes(), changes, io.Discard); err == nil || !strings.Contains(err.Error(), "readback mismatch") {
		t.Fatalf("corrupt readback: %v", err)
	}
	invalidateHARoundTarget = func(f *os.File) error {
		if f == dst[0].file {
			_, err := f.WriteAt([]byte{9}, layout[0].Size-1)
			return err
		}
		return nil
	}
	if _, err := copyHARoundBlocks(t.Context(), layout, src, dst, next.Bytes(), changes, io.Discard); err == nil || !strings.Contains(err.Error(), "readback mismatch") {
		t.Fatalf("missed corruption in final 512 bytes at invalidation: %v", err)
	}
}

func TestHARoundDeltaAcrossDiskBoundaries(t *testing.T) {
	q := haCopyFixture()
	attached := HADisk{ID: "data", Attached: true, Block: BlockVolume{SizeBytes: 1536}}
	q.Disks = []HADisk{q.Disks[0], attached, q.Disks[1]}
	q.Set.Sizes = []int64{q.Set.Sizes[0], attached.Block.SizeBytes, q.Set.Sizes[1]}
	layout, err := haCopyLayout(q)
	if err != nil {
		t.Fatal(err)
	}
	invalidate := invalidateHARoundTarget
	t.Cleanup(func() { invalidateHARoundTarget = invalidate })
	invalidateHARoundTarget = func(*os.File) error { return nil }
	src, dst := haCopyFiles(t, layout, "source"), haCopyFiles(t, layout, "primary")
	for i, d := range layout {
		if _, err := src[i].file.WriteAt(bytes.Repeat([]byte{byte(i + 1)}, int(d.Size)), 0); err != nil {
			t.Fatal(err)
		}
	}
	var parent bytes.Buffer
	if _, err := copyHARoundBlocks(t.Context(), layout, src, dst, nil, nil, &parent); err != nil {
		t.Fatal(err)
	}
	// One packed change spans the root tail, a newly sparse attached
	// disk and the first byte of the detached disk. Leave both guards intact.
	if err := src[1].file.Truncate(0); err != nil {
		t.Fatal(err)
	}
	if err := src[1].file.Truncate(layout[1].Size); err != nil {
		t.Fatal(err)
	}
	if _, err := src[0].file.WriteAt([]byte{0}, layout[0].Size-1); err != nil {
		t.Fatal(err)
	}
	if _, err := src[2].file.WriteAt([]byte{9}, 0); err != nil {
		t.Fatal(err)
	}
	changes := []diskhash.Range{{Offset: layout[0].Size - 1, Length: layout[1].Size + 2}}
	result, err := copyHARoundBlocks(t.Context(), layout, src, dst, parent.Bytes(), changes, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	for i, size := range []int64{512, layout[1].Size, layout[2].Size} {
		if result.Disks[i] != (HADataDisk{layout[i].ID, size, size, size}) {
			t.Fatal(result.Disks)
		}
		want, err := os.ReadFile(src[i].file.Name())
		if err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadFile(dst[i].file.Name()); err != nil || !bytes.Equal(got, want) {
			t.Fatalf("disk %d differs after cross-disk delta: %v", i, err)
		}
	}
}

func TestHARoundThinFollowupCapacity(t *testing.T) {
	const pool = "vg/thin"
	set := HASet{Sizes: []int64{1 << 30, 64 << 20}}
	key, other := haSpaceKey(set), receiptKey("other")
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	registry := blockRegistry{dir, func(bool) (blockPolicy, blockClaims, error) { return blockPolicy{}, nil, nil }}
	lvs := []haLV{{Path: "root", Size: 1044 << 20}, {Path: "data", Size: 84 << 20}}
	holds := haPoolHolds{
		key:   {Pool: pool, Replica: (1044 + 84) << 20, Sources: map[string]int64{pool: 3 * 1044 << 20}},
		other: {Pool: pool, Replica: 128 << 20, Sources: map[string]int64{pool: 64 << 20}},
	}
	if err := atomicColdJSON(poolHoldsPath(dir), holds, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "dmsetup"), []byte(`#!/bin/sh
case "$3" in
root) echo 0 2138112 thin 2097152 2097151;;
data) echo 0 172032 thin "$MAPPED" 131071;;
esac
`), 0700); err != nil {
		t.Fatal(err)
	}
	// After the first flush the pool already reflects both payloads. Leave
	// the same 3 x 1044 MiB for the source, including at the exact boundary.
	const before = (3*1044 + 1044 + 84 + 128 + 64) << 20
	const after = before - (1024+64)<<20
	for _, mapped := range []string{"bad", "130944", "131072", "131072"} {
		t.Setenv("MAPPED", mapped)
		if err := registry.settleReplica(t.Context(), set, lvs); err != nil {
			t.Fatal(err)
		}
		got, err := readPoolHolds(dir)
		free := int64(before)
		if mapped == "131072" {
			free = after
		}
		if err != nil || got.sourceAvailable(free, pool, key) != 3*1044<<20 || got.sourceAvailable(free, pool, other) != 64<<20 || got.available(free, pool, "", true) != 0 {
			t.Fatalf("mapped=%s: %+v %v", mapped, got, err)
		}
	}
	// A 63 MiB image leaves a 21 MiB hold on an 84 MiB LV. Of the
	// remaining 7 MiB only one full 4 MiB extent can be advertised.
	set.Sizes[1] = 63 << 20
	if err := atomicColdJSON(poolHoldsPath(dir), holds, 0600); err != nil {
		t.Fatal(err)
	}
	if err := registry.settleReplica(t.Context(), set, lvs); err != nil {
		t.Fatal(err)
	}
	got, err := readPoolHolds(dir)
	if err != nil {
		t.Fatal(err)
	}
	inv := HAInventory{FreeBytes: after + 8<<20, AllocationUnit: 4 << 20}
	inv.subtractHolds(got, pool, true)
	if inv.FreeBytes != 4<<20 {
		t.Fatal("unaligned replica hold", inv.FreeBytes)
	}
}

func TestHAFinalThinMapping(t *testing.T) {
	const table = "0 8192 thin 253:7 42"
	if dev, id := thinOriginMapping(table, 4<<20); dev != "253:7" || id != 42 {
		t.Fatal(dev, id)
	}
	for _, bad := range []string{table + " 253:9", table + "\n" + table, "0 8191 thin 253:7 42", "0 8192 thin 253:7 0", "0 8192 thin 253:7 16777216"} {
		if _, id := thinOriginMapping(bad, 4<<20); id != 0 {
			t.Fatalf("accepted unsupported origin: %q", bad)
		}
	}
}

func TestHARoundCopyLVCapacity(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	for name, report := range map[string]string{
		"lvm": "1048576:30:2048:a",
		"lvs": "a:p:m:pool:twi-aotz--:0:0:65536:1073741824:98304",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\necho "+report+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	// Each disk fits alone. Together they exceed the VG's COW extents or
	// the thin metadata budget, despite ample free thin data space.
	for target, want := range map[string]string{"vg": "thick COW", "vg/pool": "thin data or metadata"} {
		policy := blockPolicy{Pools: map[string]string{"local": target}}
		claims := blockClaims{}
		var sources haRoundSources
		for _, id := range []string{"logs", "data"} {
			b := BlockVolume{Token: uuid.NewString(), Storage: "local", SizeBytes: 4 << 20}
			claims[b.Token] = blockClaim{Name: "vm", ID: id, Block: b, Target: target, Identity: "dm/uuid:LVM-" + b.Token}
			sources.lvs = append(sources.lvs, &backupDisk{request: BlockRequest{Name: "vm", Action: "snapshot", ID: id, Block: b}})
		}
		err := sources.pinLVs(t.Context(), policy, claims, HARequest{}, &haRoundProof{}, haRoundProof{})
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: %v", target, err)
		}
	}
}
