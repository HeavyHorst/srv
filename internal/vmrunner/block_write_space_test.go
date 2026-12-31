package vmrunner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"
)

func TestGrowAdmissionBeforeLVOpen(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	for name, report := range map[string]string{"lvm": "1048576:99:512:a", "lvs": "a:p:m:pool:twi-aotz--:0:0:65536:104857600:67108864"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\necho "+report+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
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
		_, _, err := (blockClaims{b.Token: c}).apply(t.Context(), p, q, filepath.Join(dir, "claims.json"))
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
	t.Setenv("PATH", dir)
	for name, report := range map[string]string{"lvm": "1048576:0:512:a", "lvs": "a:p:m:pool:twi-aotz--:0:0:65536:104857600:67108864"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\necho "+report+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	return dir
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
	go func() { done <- w.begin(t.Context(), dir, c) }()
	for len(done) == 0 {
		sizes, err := thinWrites(dir, c.Target, false)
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
	if sizes, err := thinWrites(dir, c.Target, false); err != nil || len(sizes) != 1 || sizes[0] != c.Block.SizeBytes {
		t.Fatal("observer missed active write", sizes, err)
	}
}

func TestThinWriteRoundAdmission(t *testing.T) {
	s := newColdFixture(t).s
	s.config.HA = testDRBD(t, 0).h
	s.config.HA.Data[1].Pool = "peer"
	if err := os.MkdirAll(s.haRoot(), 0700); err != nil {
		t.Fatal(err)
	}
	// 99 whole units free. The peer requires 38 MiB and the already
	// allocated data target needs 62 after rounding, not 61.
	dir := thinWriteTestDir(t)
	const target = "vg/pool"
	b := BlockVolume{Storage: "data", Token: uuid.NewString(), SizeBytes: 61<<20 + 512}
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
	dup, err := unix.Dup(int(write.lock.Fd()))
	write.close()
	if err != nil {
		t.Fatal(err)
	}
	err = reserve()
	unix.Close(dup)
	if err == nil || !strings.Contains(err.Error(), "insufficient combined") {
		t.Fatal("HA ignored an in-flight writer", err)
	}
	// No cleanup callback or journal removal on crash. The leftover name
	// alone must not prevent admission after the last descriptor closes.
	if err := reserve(); err != nil {
		t.Fatal(err)
	}

	// HA first: a retry on the pre-existing alias must fail before open.
	var retry thinWrite
	defer retry.close()
	if f, err := r.openVolumeTarget(t.Context(), q, &retry); f != nil || err == nil || !strings.Contains(err.Error(), "after HA reservations") {
		t.Fatal("retry bypassed HA hold", f, err)
	}
	// A smaller write may use the unpromised remainder, but a second
	// writer must not be admitted against the same headroom.
	c.Block.SizeBytes = 61 << 20
	var smaller thinWrite
	defer smaller.close()
	if err := begin(&smaller, c); err != nil {
		t.Fatal(err)
	}
	if err := admitPoolSpace(t.Context(), dir, target, 512); err == nil || !strings.Contains(err.Error(), "after HA reservations") {
		t.Fatal("reused headroom", err)
	}
}
