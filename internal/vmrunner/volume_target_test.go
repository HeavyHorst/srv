package vmrunner

import (
	"bytes"
	"os"
	"testing"

	"github.com/google/uuid"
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

func TestVolumeTargetVerifiedImage(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "target")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	data := bytes.Repeat([]byte{42}, 512)
	if err := writeVerifiedImage(f, bytes.NewReader(data), 512); err != nil {
		t.Fatal(err)
	}
	if err := writeVerifiedImage(f, bytes.NewReader(data[:511]), 512); err == nil {
		t.Fatal("accepted short source")
	}
	// A misplaced write leaves different bytes at offset zero.
	if err := writeVerifiedImage(f, bytes.NewReader(make([]byte, 512)), 512); err == nil {
		t.Fatal("accepted read-back mismatch")
	}
}
