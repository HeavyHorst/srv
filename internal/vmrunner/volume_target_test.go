package vmrunner

import (
	"bytes"
	"context"
	"os"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"srv/internal/transfer"
)

func TestVolumeTargetRequiresExactClaim(t *testing.T) {
	p := blockPolicy{Devices: map[string]string{"disk": "/dev/test"}}
	b := BlockVolume{Token: uuid.NewString(), Device: "disk", SizeBytes: 512}
	q := BlockRequest{Name: "demo", ID: "db", OperationID: uuid.NewString(), Action: "target", Block: b, Device: b.Device, SizeBytes: b.SizeBytes}
	c := blockClaim{Name: q.Name, ID: q.ID, Target: "/dev/test", Identity: "disk", Block: b, OperationID: q.OperationID}
	claims := blockClaims{b.Token: c}
	if got, err := claims.volumeTarget(p, q); err != nil || got != c {
		t.Fatal(got, err)
	}
	for _, change := range []func(*BlockRequest){
		func(r *BlockRequest) { r.Device = "" }, func(r *BlockRequest) { r.OperationID = uuid.NewString() },
		func(r *BlockRequest) { r.Name = "other" }, func(r *BlockRequest) { r.ID = "other" },
		func(r *BlockRequest) { r.SizeBytes += 512 }, func(r *BlockRequest) { r.Block.Token = uuid.NewString() },
		func(r *BlockRequest) { r.Action = "release" }, func(r *BlockRequest) { r.Block.FS = "ext4" },
	} {
		bad := q
		change(&bad)
		if _, err := claims.volumeTarget(p, bad); err == nil {
			t.Fatalf("accepted %+v", bad)
		}
	}
	p.Devices["disk"] = "/dev/other"
	if _, err := claims.volumeTarget(p, q); err == nil {
		t.Fatal("accepted reassigned alias")
	}
}

func TestTransferVerifiedImagesAcrossPools(t *testing.T) {
	p := blockPolicy{Pools: map[string]string{"fast": "vg0", "thin": "vg0/pool", "other": "vg1"},
		Groups:  map[string]transfer.Group{"shared": {Write: "10KiB/s", Read: "5KiB/s"}, "default": {Write: "10KiB/s", Read: "5KiB/s"}},
		Options: map[string]poolOptions{"fast": {Group: "shared"}, "thin": {Group: "shared"}}}
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		s, err := p.scheduler(transfer.Limits{Rates: [4]int64{transfer.Write: 20480, transfer.Read: 10240}})
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		done := make(chan string, 3)
		for pool := range p.Pools {
			f, err := os.CreateTemp(dir, pool)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			go func() {
				ctx := s.Budget.Context(t.Context(), pool)
				if err := writeVerifiedImage(ctx, f, bytes.NewReader(make([]byte, 1024)), BlockVolume{Storage: pool, SizeBytes: 1024}); err != nil {
					t.Error(err)
				}
				done <- pool
			}()
		}
		// A group can write 1 KiB immediately, but has only 512 B of
		// read-back credit. The two shared images need 1536 B more.
		for i, want := range []time.Duration{100 * time.Millisecond, 100 * time.Millisecond, 300 * time.Millisecond} {
			pool := <-done
			if got := time.Since(start); got != want || i == 2 && pool == "other" {
				t.Errorf("pool %s finished at %v, want %v (independent pool must finish early)", pool, got, want)
			}
		}
	})
}

func TestVolumeTargetVerifiedImage(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "target")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	data := bytes.Repeat([]byte{42}, 512)
	b := BlockVolume{SizeBytes: 512, Storage: "thin"}
	var charges [4]int
	ctx := transfer.WithGrant(t.Context(), func(_ context.Context, r transfer.Request) error {
		if r.Pool != b.Storage {
			t.Fatalf("wrong pool: %q", r.Pool)
		}
		charges[r.Direction] += r.Bytes
		return nil
	}, "test")
	if err := writeVerifiedImage(ctx, f, bytes.NewReader(data), b); err != nil {
		t.Fatal(err)
	}
	if charges != [4]int{transfer.Write: 512, transfer.Read: 512} {
		t.Fatalf("wrong image write/read-back charges: %v", charges)
	}
	if err := writeVerifiedImage(t.Context(), f, bytes.NewReader(data[:511]), b); err == nil {
		t.Fatal("accepted short source")
	}
	// A misplaced write leaves different bytes at offset zero.
	if err := writeVerifiedImage(t.Context(), f, bytes.NewReader(make([]byte, 512)), b); err == nil {
		t.Fatal("accepted read-back mismatch")
	}
}
