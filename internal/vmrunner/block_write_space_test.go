package vmrunner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"
	"srv/internal/storage"
)

func TestGrowAdmissionBeforeLVOpen(t *testing.T) {
	dir := t.TempDir()
	installAdmissionLVM(t, dir, 1<<20, 110, 256, "a:p:m:pool:twi-aotz--:0:0:65536:104857600:67108864")
	// Both pools have room for the 32 MiB extension, but not a 64 MiB rewrite.
	holds := haPoolHolds{receiptKey("job"): {Pool: "vg", Replica: 50 << 20, Sources: map[string]int64{"vg/pool": 50 << 20}}}
	if err := atomicColdJSON(poolHoldsPath(dir), holds, 0600); err != nil {
		t.Fatal(err)
	}
	old := openGrowLV
	defer func() { openGrowLV = old }()
	opened := errors.New("reached LV open")
	openGrowLV = func(*blockClaim, context.Context, bool) (*os.File, error) { return nil, opened }
	b := BlockVolume{Storage: "fast", Token: uuid.NewString(), FS: "ext4", SizeBytes: 32 << 20}
	for _, tc := range []struct {
		id, target    string
		retry, reject bool
	}{
		{RootClaimID("one"), "vg/pool", false, true},
		{RootClaimID("one"), "vg/pool", true, true},
		{RootClaimID("one"), "vg", false, false},
		{"data", "vg/pool", false, false},
	} {
		q := BlockRequest{Name: "demo", ID: tc.id, Action: "grow", Block: b, SizeBytes: 64 << 20}
		c := blockClaim{Name: q.Name, ID: q.ID, Block: b, Target: tc.target, Identity: "lv"}
		if tc.retry {
			c.GrowFrom, c.Block.SizeBytes = b.SizeBytes, q.SizeBytes
			// Admission must also precede snapshot cleanup on a retry.
			c.SnapshotToken = uuid.NewString()
		}
		p := blockPolicy{Pools: map[string]string{b.Storage: tc.target}}
		_, _, err := (blockClaims{b.Token: c}).apply(withPoolPolicy(t.Context(), p), p, q, filepath.Join(dir, "claims.json"))
		if tc.reject {
			if err == nil || !strings.Contains(err.Error(), "after HA reservations") {
				t.Errorf("%+v: expected rejection before open, got %v", tc, err)
			}
		} else if !errors.Is(err, opened) {
			t.Errorf("%+v: expected delta admission, got %v", tc, err)
		}
	}
}

func thinWriteTestDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	installAdmissionLVM(t, dir, 1<<20, 0, 512, "a:p:m:pool:twi-aotz--:0:0:65536:104857600:67108864")
	return dir
}

func TestThinWriteHAWithoutStagingHold(t *testing.T) {
	dir := thinWriteTestDir(t)
	s := newColdFixture(t).s
	s.config.HA = testDRBD(t, 0).h
	s.config.HAHost, s.config.HA.Data[0].Name = "a", "a"
	s.config.JailerBaseDir = dir
	s.config.HA.Data[0].Pool = "replica"
	const target = "vg/pool"
	p := blockPolicy{Pools: map[string]string{"data": target, "replica": target}}
	ctx := withPoolPolicy(t.Context(), p)
	if err := admitVirtualSpace(ctx, dir, target, 128<<20); err != nil {
		t.Fatal("local overcommit", err)
	}
	ctx = context.WithValue(ctx, poolServerKey{}, s)
	if err := admitVirtualSpace(ctx, dir, target, 128<<20); err == nil || !strings.Contains(err.Error(), "data needs") {
		t.Fatal("HA alias overcommit", err)
	}
	if err := admitVirtualSpace(ctx, dir, target, 80<<20); err != nil {
		t.Fatal(err)
	}
}

func TestSharedThinRewriteAdmission(t *testing.T) {
	dir := thinWriteTestDir(t)
	const target = "vg/pool"
	const id = "Other1-0000-1111-2222-3333-4444-555555"
	c := blockClaim{ID: RootClaimID("vm"), Target: target, Block: BlockVolume{Storage: "data", Token: uuid.NewString(), SizeBytes: 48 << 20},
		Identity: "dm/uuid:LVM-" + strings.ReplaceAll(captureVG+id, "-", "")}
	s := newColdFixture(t).s
	s.config.HA = testDRBD(t, 0).h
	s.config.HAHost, s.config.HA.Data[0].Name, s.config.HA.Data[0].Pool = "a", "a", "replica"
	s.config.JailerBaseDir = dir
	ctx := context.WithValue(t.Context(), poolServerKey{}, s)
	r := blockRegistry{dir, func(bool) (blockPolicy, blockClaims, error) {
		return blockPolicy{Pools: map[string]string{"data": target, "replica": target}}, blockClaims{}, nil
	}}
	check := func(fn func(context.Context) error) error {
		return r.withLock(ctx, unix.LOCK_EX, true, func(ctx context.Context, _ blockPolicy, _ blockClaims) error { return fn(ctx) })
	}
	if err := check(func(ctx context.Context) error { return c.rootCapacity(ctx, dir, c.Block.SizeBytes) }); err != nil {
		t.Fatal("pre-create", err)
	}
	// lvcreate and lvextend change the inventory before the hydration or
	// filesystem lease is acquired. Include a foreign LV in both reports.
	inventory := func(size int64) {
		script := fmt.Sprintf(`#!/bin/sh
case "$*" in
*lv_descendants*) echo '%[1]s:3:pool:%[2]s::104857600:twi-aotz--:::'
echo '%[1]s:3:srv-%[3]s:%[4]s:pool:%[5]d:Vwi-aotz--::srv.%[3]s:'
echo '%[1]s:3:foreign:%[1]s:pool:8388608:Vwi-aotz--:::';;
*) echo '%[1]s:%[2]s:Meta01-0000-1111-2222-3333-4444-555555:pool:twi-aotz--:0:0:65536:104857600:67108864';; esac
`, captureVG, captureID, c.Block.Token, id, size)
		if err := os.WriteFile(filepath.Join(dir, "lvs"), []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
	}
	inventory(c.Block.SizeBytes)
	var writer thinWrite
	defer writer.close()
	begin := func(claim blockClaim) error {
		return check(func(ctx context.Context) error { return writer.begin(ctx, dir, claim) })
	}
	for _, change := range []func(*blockClaim){
		func(b *blockClaim) { b.Identity += "x" }, func(b *blockClaim) { b.Block.Token = uuid.NewString() },
		func(b *blockClaim) { b.Block.SizeBytes -= 1 << 20 },
	} {
		bad := c
		change(&bad)
		if err := begin(bad); err == nil {
			t.Fatal("credited an unverified rewrite", bad)
		}
	}
	if err := check(func(ctx context.Context) error { return writer.beginSnapshot(ctx, dir, c) }); err == nil {
		t.Fatal("credited an additional snapshot as an origin rewrite")
	}
	if err := begin(c); err != nil {
		t.Fatal("post-create hydration", err)
	}
	for _, size := range []int64{33 << 20, 34 << 20} {
		var other thinWrite
		err := check(func(ctx context.Context) error {
			return other.begin(ctx, dir, blockClaim{Target: target, Block: BlockVolume{SizeBytes: size}})
		})
		other.close()
		if (err == nil) != (size == 33<<20) {
			t.Fatal("concurrent allocation must count the writer and foreign LV once each", size, err)
		}
	}
	inventory(c.Block.SizeBytes + 1<<20)
	if err := check(func(ctx context.Context) error { return admitPoolSpace(ctx, dir, target, 512) }); err == nil {
		t.Fatal("credited an active lease against a changed LV")
	}
	writer.close()
	inventory(c.Block.SizeBytes)
	if err := check(func(ctx context.Context) error { return c.rootCapacity(ctx, dir, 64<<20) }); err != nil {
		t.Fatal("pre-grow", err)
	}
	c.Block.SizeBytes = 64 << 20
	inventory(c.Block.SizeBytes)
	if err := begin(c); err != nil {
		t.Fatal("post-grow rewrite", err)
	}
}

func TestLocalThinChunkAdmission(t *testing.T) {
	dir := t.TempDir()
	// Six 3 MiB chunks, five free after the LVM rounding guard. Two 4 MiB
	// roots cost four chunks, not two 12 MiB HA units or three packed chunks.
	installAdmissionLVM(t, dir, 4<<20, 0, 64, "a:p:m:pool:twi-aotz--:0:0:3145728:18874368:1048576")
	c := blockClaim{Target: "vg/pool", Block: BlockVolume{SizeBytes: 4 << 20}}
	ctx := withPoolPolicy(t.Context(), blockPolicy{Pools: map[string]string{"data": c.Target}})
	var w thinWrite
	defer w.close()
	if err := w.begin(ctx, dir, c); err != nil {
		t.Fatal(err)
	}
	if err := c.rootCapacity(ctx, dir, 4<<20); err != nil {
		t.Fatal("writer and root fit", err)
	}
	if c.rootCapacity(ctx, dir, 3<<20) == nil || admitPoolSpace(ctx, dir, c.Target, 4<<20, 512) == nil {
		t.Fatal("lost extent alignment or per-write chunk rounding")
	}
}

func TestSnapshotAndWriterShareAdmission(t *testing.T) {
	dir := thinWriteTestDir(t)
	c := blockClaim{Target: "vg/pool", Block: BlockVolume{SizeBytes: 48 << 20}}
	p := blockPolicy{Pools: map[string]string{"data": c.Target, "root": c.Target}}
	r := blockRegistry{dir, func(bool) (blockPolicy, blockClaims, error) { return p, blockClaims{}, nil }}
	begin := func(fn func(context.Context, string, blockClaim) error) error {
		return r.withLock(t.Context(), unix.LOCK_EX, true, func(ctx context.Context, _ blockPolicy, _ blockClaims) error {
			return fn(ctx, dir, c)
		})
	}
	var cut, writer, next thinWrite
	defer writer.close()
	defer next.close()
	if err := begin(cut.beginSnapshot); err != nil {
		t.Fatal(err)
	}
	if err := begin(next.beginSnapshot); err == nil {
		t.Error("snapshot reused another cut's space")
	}
	if err := begin(writer.begin); err == nil {
		t.Error("writer reused snapshot space")
	}
	q := BlockRequest{Action: "root-capacity", Name: "vm", Storage: "root", SizeBytes: c.Block.SizeBytes}
	if _, _, err := r.apply(t.Context(), q); err == nil {
		t.Error("root preflight ignored snapshot")
	}
	cut.close()
	if _, _, err := r.apply(t.Context(), q); err != nil {
		t.Fatal(err)
	}
	if err := begin(writer.begin); err != nil {
		t.Fatal(err)
	}
	if err := begin(next.beginSnapshot); err == nil {
		t.Error("snapshot reused writer space")
	}
}

func TestThinWritePublication(t *testing.T) {
	dir := thinWriteTestDir(t)
	// Observe publication even if the writer wins the scheduling race. A
	// direct create would let an inventory reader take LOCK_SH first.
	fd, err := unix.InotifyInit1(unix.IN_NONBLOCK | unix.IN_CLOEXEC)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)
	if _, err := unix.InotifyAddWatch(fd, dir, unix.IN_MOVED_TO); err != nil {
		t.Fatal(err)
	}
	c := blockClaim{Target: "vg/pool", Block: BlockVolume{SizeBytes: 1 << 20}}
	var w thinWrite
	defer w.close()
	done := make(chan error, 1)
	ctx := withPoolPolicy(t.Context(), blockPolicy{Pools: map[string]string{"data": c.Target}})
	go func() { done <- w.begin(ctx, dir, c) }()
	for len(done) == 0 {
		sizes, err := thinWrites(dir, c.Target, false, nil)
		if err != nil || len(sizes) > 1 || len(sizes) == 1 && sizes[0] != c.Block.SizeBytes {
			t.Error("invalid concurrent observation", sizes, err)
			break
		}
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var event [unix.SizeofInotifyEvent + unix.NAME_MAX + 1]byte
	n, err := unix.Read(fd, event[:])
	if err != nil || !strings.HasPrefix(unix.ByteSliceToString(event[unix.SizeofInotifyEvent:n]), "thin-write-"+receiptKey(c.Target)+"-") {
		t.Fatal("reservation was not atomically renamed into place", err)
	}
	if sizes, err := thinWrites(dir, c.Target, false, nil); err != nil || len(sizes) != 1 || sizes[0] != c.Block.SizeBytes {
		t.Fatal("observer missed active write", sizes, err)
	}
}

func TestThinWriteConflictingLeases(t *testing.T) {
	dir := thinWriteTestDir(t)
	const target = "vg/pool"
	ctx := withPoolPolicy(t.Context(), blockPolicy{Pools: map[string]string{"data": target, "other": "other/pool"}})
	c := blockClaim{Target: target, Identity: "dm/uuid:LVM-test", Block: BlockVolume{Token: uuid.NewString(), SizeBytes: 1 << 20}}
	var first, next thinWrite
	defer first.close()
	defer next.close()
	if err := first.begin(ctx, dir, c); err != nil {
		t.Fatal(err)
	}
	c.Block.SizeBytes *= 2
	if err := next.begin(ctx, dir, c); !errors.Is(err, errPoolReview) {
		t.Fatal("published conflicting rewrite", err)
	}
	// Simulate a conflict already published before restart.
	f, err := os.CreateTemp(dir, fmt.Sprintf("thin-write-%s-%d-%s-", receiptKey(target), c.Block.SizeBytes, c.rewriteKey()))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	if err := admitPoolSpace(ctx, dir, target, 512); !errors.Is(err, errPoolReview) || !strings.Contains(err.Error(), target) {
		t.Fatal("conflicting active sizes", err)
	}
	if free, unit, err := poolCapacity(ctx, dir, target); err != nil || unit <= 0 || free != 0 {
		t.Fatal("HA status during conflict", free, unit, err)
	}
	if err := admitPoolSpace(ctx, dir, "other/pool", 512); err != nil {
		t.Fatal("unrelated pool blocked", err)
	}
	f.Close()
	if err := admitPoolSpace(ctx, dir, target, 512); err != nil {
		t.Fatal("stale conflicting name still blocked admission", err)
	}
}

func TestThinWriteRoundAdmission(t *testing.T) {
	s := newColdFixture(t).s
	s.config.HA = testDRBD(t, 0).h
	s.config.HA.Data[1].Pool = "peer"
	if err := os.MkdirAll(s.haRoot(), 0700); err != nil {
		t.Fatal(err)
	}
	// The peer needs 38 MiB in whole HA units. A local write one sector
	// into the last 64 KiB chunk of 52 MiB takes the pair to the stop level.
	dir := thinWriteTestDir(t)
	const target = "vg/pool"
	b := BlockVolume{Storage: "data", Token: uuid.NewString(), SizeBytes: 52<<20 - 65536 + 512}
	q := BlockRequest{Action: "target", Name: "other", ID: "db", OperationID: uuid.NewString(), Block: b, Storage: b.Storage, SizeBytes: b.SizeBytes}
	c := blockClaim{Name: q.Name, ID: q.ID, Target: target, Identity: "lv", Block: b, OperationID: q.OperationID}
	r := blockRegistry{dir, func(bool) (blockPolicy, blockClaims, error) {
		return blockPolicy{Pools: map[string]string{"data": target, "peer": target}}, blockClaims{b.Token: c}, nil
	}}
	job := haCopyFixture()
	job.Set.ResourceID, job.Set.RequestID = uuid.NewString(), uuid.NewString()
	reserve := func() error { return s.updateRoundSpace(t.Context(), r, 1, job, false) }
	begin := func(w *thinWrite, claim blockClaim) error {
		return r.withLock(t.Context(), unix.LOCK_EX, true, func(ctx context.Context, _ blockPolicy, _ blockClaims) error {
			return w.begin(ctx, dir, claim)
		})
	}

	// Writer first: the registry is free during I/O, but even another
	// process holding the writer's last inherited FD still counts.
	var write thinWrite
	if err := begin(&write, c); err != nil {
		t.Fatal(err)
	}
	defer write.close()
	child := exec.CommandContext(t.Context(), "/bin/sh", "-c", "read line")
	storage.InheritLocks(storage.WithInheritedLock(t.Context(), write.lock), child)
	in, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer child.Wait()
	defer in.Close()
	write.close()
	r = blockRegistry{dir, r.load}
	if err := reserve(); err == nil || !strings.Contains(err.Error(), "insufficient combined") {
		t.Fatal("HA ignored an in-flight writer", err)
	}
	if err := child.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := child.Wait(); err == nil || child.ProcessState.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Fatal("expected killed writer", err)
	}
	// No cleanup callback or journal removal on crash. The leftover name
	// alone must not prevent admission after the last descriptor closes.
	if err := reserve(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, strings.TrimPrefix(filepath.Base(write.lock.Name()), "."))
	if _, err := os.Stat(path); err != nil {
		t.Fatal("admission reaped stale lease", err)
	}
	for range 2 {
		err := r.withLock(t.Context(), unix.LOCK_EX, true, func(context.Context, blockPolicy, blockClaims) error {
			_, err := thinWrites(dir, target, true, nil)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("stale lease not removed", err)
		}
	}

	// HA first: a retry on the pre-existing alias must fail before open.
	var retry thinWrite
	defer retry.close()
	if f, err := r.openVolumeTarget(t.Context(), q, &retry); f != nil || err == nil || !strings.Contains(err.Error(), "after HA reservations") {
		t.Fatal("retry bypassed HA hold", f, err)
	}
	// A smaller write may use the unpromised remainder, but a second
	// writer must not be admitted against the same headroom.
	c.Block.SizeBytes = 51<<20 + 512
	var smaller thinWrite
	defer smaller.close()
	if err := begin(&smaller, c); err != nil {
		t.Fatal(err)
	}
	ctx := withPoolPolicy(t.Context(), blockPolicy{Pools: map[string]string{"data": target}})
	if err := admitPoolSpace(ctx, dir, target, 1<<20); err == nil || !strings.Contains(err.Error(), "after HA reservations") {
		t.Fatal("reused headroom", err)
	}
}
