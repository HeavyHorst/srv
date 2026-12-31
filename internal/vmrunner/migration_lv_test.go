package vmrunner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"srv/internal/diskhash"
)

func TestMigrationLVReserves(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	const meta = "Meta01-0000-1111-2222-3333-4444-555555"
	vg := "LVM-" + strings.ReplaceAll(captureVG, "-", "")
	pool := vg + strings.ReplaceAll(captureID, "-", "")
	t.Setenv("GROUP", captureVG)
	t.Setenv("POOL", captureID)
	t.Setenv("META", meta)
	t.Setenv("DMPOOL", pool)
	t.Setenv("DMMETA", vg+strings.ReplaceAll(meta, "-", ""))
	for name, script := range map[string]string{
		"lvm": `test "$1" = vgs && echo "$VG_REPORT:262144:$GROUP"`,
		"dmsetup": `case "$*" in
info*tmeta) echo "$DMMETA";;
info*tpool) echo "$DMPOOL-tpool";;
status*) echo "0 512 thin-pool 1 1/10 1/10 $HELD rw";;
esac`,
		"lvs": `case "$*" in
*origin_uuid*pool_lv_uuid,thin_id,lv_size*) echo "$GROUP:c:b:srv-$ORIGIN:srv.$SNAP:pool:Vri---tz-k::$REPORT";;
*lv_descendants,data_percent*) echo "$GROUP:1:pool:$POOL::536870912:twi-aotz--::::0";;
*) echo "$GROUP:$POOL:$META:pool:twi-aotz--:$USAGE:65536:536870912:4194304";;
esac`,
	} {
		if err := os.WriteFile(dir+"/"+name, []byte("#!/bin/sh\n"+script+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	policy := blockPolicy{Pools: map[string]string{"fast": "vg", "thin": "vg/pool"}}
	claims := blockClaims{}
	var plan MigrationPlan
	add := func(id, storage string, size int64) blockClaim {
		b := BlockVolume{Storage: storage, Token: uuid.NewString(), FS: "ext4", SizeBytes: size}
		plan.Parts = append(plan.Parts, MigrationPart{ID: id, Block: b, Size: size})
		if id == "" {
			id = RootClaimID("instance")
		}
		c := blockClaim{Name: "vm", ID: id, Target: policy.Pools[storage], Identity: "dm/uuid:LVM-" + b.Token, Block: b}
		claims[b.Token] = c
		return c
	}
	parent := uuid.NewString()
	check := func(want string) {
		t.Helper()
		before := maps.Clone(claims)
		err := plan.checkLVClaims(withPoolPolicy(t.Context(), policy), dir, "vm", "instance", parent, policy, claims)
		if !maps.Equal(before, claims) || (err == nil) != (want == "") || err != nil && !strings.Contains(err.Error(), want) {
			t.Fatalf("preflight: got %v, want %q and unchanged claims", err, want)
		}
	}
	// The second disk needs one extra sector, hence a second extent.
	add("", "fast", 4*4096)
	add("data", "fast", 4*4096+512)
	// Leave 26,215 whole extents for the strict 90% ceiling.
	t.Setenv("VG_REPORT", "4096:26217")
	check("")
	t.Setenv("VG_REPORT", "4096:26216")
	check("vg needs")
	t.Setenv("VG_REPORT", "0:2")
	check("invalid VG capacity")
	t.Setenv("VG_REPORT", "4096:26217")
	c := add("logs", "thin", 4096)
	for _, usage := range []string{"90:10", "10:90"} {
		t.Setenv("USAGE", usage)
		check("thin pool pressure")
	}
	t.Setenv("USAGE", "10:20")
	check("missing thin migration parent")
	c.Identity = "dm/uuid:" + vg + "b"
	c.MigrationRefs[1] = backupRef{Generation: parent, Token: uuid.NewString(), Identity: "dm/uuid:" + vg + "c", PoolUUID: pool, ThinID: 7, Size: 4096}
	claims[c.Block.Token] = c
	t.Setenv("ORIGIN", c.Block.Token)
	t.Setenv("SNAP", c.MigrationRefs[1].Token)
	for _, bad := range []string{"other:7:4096", captureID + ":8:4096", captureID + ":7:8192", captureID + ":7", captureID + ":7:4096\nother"} {
		t.Setenv("REPORT", bad)
		check("parent unavailable or changed")
	}
	t.Setenv("REPORT", captureID+":7:4096")
	check("thin_delta")
	if err := os.WriteFile(dir+"/thin_delta", []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HELD", "12")
	check("reservation already held")
	t.Setenv("HELD", "-")
	check("")
	policy.Options = map[string]poolOptions{"thin": {MinData: 480 << 20}}
	check("data needs")
	policy.Options = nil
	c.MigrationRefs[0] = backupRef{Generation: uuid.NewString(), Token: uuid.NewString(), Identity: uuid.NewString()}
	claims[c.Block.Token] = c
	check("release previous migration generation")
	c.Name = "other"
	claims[c.Block.Token] = c
	check("block claim does not match")
}

func TestMigrationLVPackedRange(t *testing.T) {
	const base, offset, size = 512, 1024, 1024 + 128<<10 + 512
	dst, err := os.CreateTemp(t.TempDir(), "pack")
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	want := bytes.Repeat([]byte{77}, base+size+512)
	if _, err := dst.Write(want); err != nil {
		t.Fatal(err)
	}
	data := make([]byte, size)
	data[size-1] = 42
	buf := migrationBuffers{changes: []diskhash.Range{}}
	var stat MigrationDiskStat
	apply := func(ctx context.Context, off, length int64) error {
		return buf.updateMigrationRange(ctx, dst, base, MigrationPart{Size: size}, &stat, bytes.NewReader(data), off, length)
	}
	for range 2 {
		if err := apply(t.Context(), offset, size-offset); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if !errors.Is(apply(ctx, 0, 512), context.Canceled) || apply(t.Context(), -1, 1) == nil || apply(t.Context(), size-1, 2) == nil {
		t.Fatal("accepted canceled or out-of-bounds range")
	}
	copy(want[base+offset:], data[offset:])
	if !slices.Equal(buf.changes, []diskhash.Range{{Offset: base + offset, Length: size - offset}}) {
		t.Fatal("incorrect dirty ranges", buf.changes)
	}
	got, err := os.ReadFile(dst.Name())
	if err != nil || !bytes.Equal(got, want) || stat.Written != size-offset || stat.Read != 4*(size-offset) {
		t.Fatalf("discard, tail, neighboring disk or repeated write: %+v %v", stat, err)
	}
}

func TestMigrationLVRanges(t *testing.T) {
	const chunk = 65536
	ranges, ok := parseThinDelta(strings.NewReader(deltaExample), chunk, 4*chunk+512, 1, 2)
	if !ok {
		t.Fatal("delta rejected")
	}
	f, err := os.CreateTemp(t.TempDir(), "snapshot")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteAt([]byte{42}, 4*chunk); err != nil {
		t.Fatal(err)
	}
	d := backupDisk{file: f, ranges: ranges}
	var got []backupRange
	apply := func(r io.ReaderAt, offset, length int64) error {
		got = append(got, backupRange{offset, length})
		var b [1]byte
		if _, err := r.ReadAt(b[:], offset); err != nil || (b[0] == 42) != (offset == 4*chunk) {
			t.Fatalf("wrong absolute reader at %d: %v %v", offset, b, err)
		}
		return nil
	}
	if err := d.applyMigration(t.Context(), apply); err != nil || !slices.Equal(got, []backupRange{{0, chunk}, {2 * chunk, chunk}, {4 * chunk, 512}}) {
		t.Fatalf("delta including discarded range: %v, %v", got, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := d.applyMigration(ctx, apply); !errors.Is(err, context.Canceled) || len(got) != 3 {
		t.Fatal("continued after cancellation")
	}
	if err := d.applyMigration(t.Context(), func(io.ReaderAt, int64, int64) error { return io.ErrShortWrite }); !errors.Is(err, io.ErrShortWrite) {
		t.Fatal("ignored write failure")
	}
}

func TestMigrationLVRetainWithoutBackupTracking(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("INACTIVE", dir+"/inactive")
	for name, script := range map[string]string{
		"lvs": `case "$*" in
*metadata_percent*) echo a:p:m:pool:twi-aotz--:10:20:65536:536870912:4194304;;
*origin_uuid*) attr=Vri-a-tz-k; test ! -e "$INACTIVE" || attr=Vri---tz-k
echo "a:c:b:srv-source:srv.$TOKEN:pool:$attr::p:7:4096";;
*) exit 1;;
esac`,
		"lvchange": `test "$*" = "-K -a n vg/srv-$TOKEN" && : > "$INACTIVE"`,
	} {
		if err := os.WriteFile(dir+"/"+name, []byte("#!/bin/sh\n"+script+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	disabled := false
	p := blockPolicy{Pools: map[string]string{"thin": "vg/pool"}, Options: map[string]poolOptions{"thin": {Incremental: &disabled}}}
	ref := backupRef{Generation: uuid.NewString(), Token: uuid.NewString(), Identity: "dm/uuid:LVM-ac", PoolUUID: "LVM-ap", ThinID: 7, Size: 4096}
	t.Setenv("TOKEN", ref.Token)
	c := blockClaim{Name: "vm", ID: "data", Target: "vg/pool", Identity: "dm/uuid:LVM-ab", Block: BlockVolume{Token: "source", Storage: "thin", SizeBytes: 4096},
		SnapshotMigration: ref.Generation, SnapshotToken: ref.Token, ConfirmedBackup: backupRef{Generation: uuid.NewString(), Token: uuid.NewString(), Identity: "old"}}
	c.MigrationRefs[0] = backupRef{Generation: uuid.NewString(), Token: uuid.NewString(), Identity: "parent"}
	claims := blockClaims{"source": c}
	d := backupDisk{request: BlockRequest{Name: c.Name, ID: c.ID, Action: "snapshot", Block: c.Block}, generation: ref.Generation, ref: ref}
	if err := d.finishMigration(t.Context(), p, claims, dir+"/claims.json"); err != nil {
		t.Fatal(err)
	}
	c.SnapshotMigration, c.SnapshotToken, c.MigrationRefs[1] = "", "", ref
	if claims["source"] != c {
		t.Fatal("migration did not retain both generations independently of backups")
	}
}

func TestMigrationLVRelease(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	if err := os.WriteFile(dir+"/lvm", []byte("#!/bin/sh\necho vg:0\nexit \"$FAIL\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	registry := dir + "/claims.json"
	ref := func() backupRef {
		return backupRef{Token: uuid.NewString(), Generation: uuid.NewString(), Identity: uuid.NewString()}
	}
	parent, next := ref(), ref()
	a := blockClaim{Name: "vm", ID: "a", Target: "vg/pool", Identity: "origin", Block: BlockVolume{Token: "a", Storage: "thin"},
		ConfirmedBackup: ref(), PendingBackup: ref(), MigrationRefs: [2]backupRef{parent, next}}
	a.PendingBackup.Generation = next.Generation // same generation does not grant ownership
	b := blockClaim{Name: "vm", ID: "b", Target: "vg", Identity: "other", Block: BlockVolume{Token: "b", Storage: "fast"},
		SnapshotMigration: next.Generation, SnapshotToken: uuid.NewString()}
	c := b
	c.Name, c.Block.Token, c.SnapshotToken = "other", "c", uuid.NewString()
	claims := blockClaims{"a": a, "b": b, "c": c}
	if _, err := a.migrationSlot(uuid.NewString()); err == nil {
		t.Fatal("would overwrite an unacknowledged generation")
	}
	release := func() error { return claims.releaseMigration(t.Context(), "vm", next.Generation, registry) }
	t.Setenv("FAIL", "1")
	if err := release(); err == nil || claims["a"] != a || claims["b"] != b {
		t.Fatal("lost ownership after failed inventory")
	}
	t.Setenv("FAIL", "0")
	for range 2 {
		if err := release(); err != nil {
			t.Fatal(err)
		}
	}
	a.MigrationRefs[1] = backupRef{}
	b.SnapshotToken, b.SnapshotMigration = "", ""
	want := blockClaims{"a": a, "b": b, "c": c}
	data, err := os.ReadFile(registry)
	var saved blockClaims
	if err != nil || json.Unmarshal(data, &saved) != nil || !maps.Equal(saved, want) || !maps.Equal(claims, want) {
		t.Fatalf("incorrect release: %s %v", data, err)
	}
	if i, err := a.migrationSlot(next.Generation); err != nil || i != 1 {
		t.Fatalf("cannot retry round: %v", err)
	}
	if _, err := a.migrationSlot(parent.Generation); err == nil {
		t.Fatal("reused parent generation")
	}
	a.MigrationRefs[1] = a.PendingBackup
	claims["a"] = a
	if err := release(); err == nil || claims["a"] != a || a.backupRole("", a.PendingBackup) != backupAmbiguous {
		t.Fatal("accepted aliased migration and backup snapshots")
	}
}
