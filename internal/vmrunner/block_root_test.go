package vmrunner

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"
	"srv/internal/storage"
)

func TestRootLVMove(t *testing.T) {
	p := blockPolicy{Pools: map[string]string{"thick": "vg", "thin": "vg/pool"}}
	b := BlockVolume{Storage: "thick", Token: uuid.NewString(), FS: "ext4", SizeBytes: 4 << 20}
	src := blockClaim{Name: "demo", ID: RootClaimID("legacy_VM-1"), Block: b, Identity: "lv1", Target: "vg", Image: true, RequestedBytes: b.SizeBytes, OperationID: uuid.NewString()}
	dst := src
	dst.Block.Storage, dst.Block.Token, dst.Identity, dst.Target, dst.OperationID = "thin", uuid.NewString(), "lv2", "vg/pool", uuid.NewString()
	claims := blockClaims{b.Token: src}
	if err := claims.available(dst); err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*blockClaim){
		func(c *blockClaim) { c.Target = src.Target }, func(c *blockClaim) { c.Identity = src.Identity },
		func(c *blockClaim) { c.Block.Storage = b.Storage }, func(c *blockClaim) { c.RequestedBytes += 512 },
	} {
		bad := dst
		change(&bad)
		if claims.available(bad) == nil {
			t.Fatalf("accepted overlapping root %+v", bad)
		}
	}
	claims[dst.Block.Token] = dst
	third := dst
	third.Block.Storage, third.Target, third.Identity = "third", "vg2", "lv3"
	if claims.available(third) == nil {
		t.Fatal("accepted third root")
	}
	q := BlockRequest{Name: src.Name, ID: src.ID, Action: "create", OperationID: dst.OperationID, Storage: "thin", SizeBytes: b.SizeBytes, Image: true}
	if got, _, err := claims.apply(t.Context(), p, q, ""); err != nil || got != dst.Block {
		t.Fatal(got, err)
	}
	for _, change := range []func(*BlockRequest){
		func(q *BlockRequest) { q.Image = false }, func(q *BlockRequest) { q.FS = "xfs" }, func(q *BlockRequest) { q.Device = "db" },
		func(q *BlockRequest) { q.ID = RootClaimID("") }, func(q *BlockRequest) { q.ID = RootClaimID("../dev/sda") },
		func(q *BlockRequest) { q.Storage = "/dev/sda" }, func(q *BlockRequest) { q.Action = "claim" },
	} {
		bad := q
		change(&bad)
		if bad.validBlockRequest() {
			t.Fatalf("accepted %+v", bad)
		}
	}
	q.Action, q.Block, q.Source = "copy-root", dst.Block, &b
	if gotSrc, gotDst, err := claims.rootMove(p, q); err != nil || gotSrc != src || gotDst != dst {
		t.Fatal(gotSrc, gotDst, err)
	}
	for _, change := range []func(*BlockRequest){
		func(q *BlockRequest) { q.Source = nil }, func(q *BlockRequest) { q.Source = &dst.Block }, func(q *BlockRequest) { q.Source.SizeBytes -= 512 },
		func(q *BlockRequest) { q.Source.Device = "raw" }, func(q *BlockRequest) { q.Source.Token = uuid.NewString() },
		func(q *BlockRequest) { q.ID = "rootfs" }, func(q *BlockRequest) { q.ID = RootClaimID("other") }, func(q *BlockRequest) { q.Name = "other" },
		func(q *BlockRequest) { q.OperationID = src.OperationID }, func(q *BlockRequest) { q.Block.FS = "xfs" },
	} {
		bad, source := q, b
		bad.Source = &source
		change(&bad)
		if _, _, err := claims.rootMove(p, bad); err == nil {
			t.Fatalf("accepted %+v", bad)
		}
	}
	delete(claims, b.Token)
	release := BlockRequest{Name: src.Name, ID: src.ID, Action: "release", Block: b}
	if _, _, err := claims.apply(t.Context(), p, release, ""); err != nil || claims[dst.Block.Token] != dst {
		t.Fatal("release retry", err)
	}
	s := &Server{draining: true}
	body, _ := json.Marshal(q)
	w := httptest.NewRecorder()
	s.handleBlockVolume(w, httptest.NewRequest(http.MethodPost, blockEndpoint, bytes.NewReader(body)))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatal(w.Code)
	}
}

func TestRootLVCapacity(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	for tool, report := range map[string]string{"lvm": "GROUP", "lvs": "POOL"} {
		if err := os.WriteFile(filepath.Join(dir, tool), []byte("#!/bin/sh\necho \"$"+report+"\"\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("GROUP", "4194304:1")
	c := blockClaim{Target: "vg"}
	if c.rootCapacity(t.Context(), 4<<20) != nil || c.rootCapacity(t.Context(), 8<<20) == nil || c.rootCapacity(t.Context(), 512) == nil {
		t.Fatal("incorrect extent accounting")
	}
	c.Target = "vg/pool"
	t.Setenv("GROUP", "4194304:0")
	for report, ok := range map[string]bool{
		"16777216:50.00:1048576:25.00:65536": true, "16777216:90.00:1048576:25.00:65536": false,
		"16777216:50.00:1048576:99.90:65536": false, "16777216:50.00:1048576::65536": false,
	} {
		t.Setenv("POOL", report+":pool:twi-a-tz--")
		if err := c.rootCapacity(t.Context(), 4<<20); (err == nil) != ok {
			t.Fatalf("%s: %v", report, err)
		}
	}
	for _, suffix := range []string{"", ":other:twi-a-tz--", ":pool:twi-a-t---"} {
		t.Setenv("POOL", "16777216:50.00:1048576:25.00:65536"+suffix)
		if c.rootCapacity(t.Context(), 4<<20) == nil {
			t.Fatalf("accepted invalid thin pool report %q", suffix)
		}
	}
}

func testRootRegistry(t *testing.T, dir string, claims blockClaims) blockRegistry {
	path := filepath.Join(dir, "claims.json")
	if err := atomicColdJSON(path, claims, 0600); err != nil {
		t.Fatal(err)
	}
	return blockRegistry{dir, func(bool) (blockPolicy, blockClaims, error) {
		data, err := os.ReadFile(path)
		if err != nil {
			return blockPolicy{}, nil, err
		}
		var disk blockClaims
		err = json.Unmarshal(data, &disk)
		return blockPolicy{Pools: map[string]string{"fast": "vg"}}, disk, err
	}}
}

func TestRootLVCheckAllowsIndependentClaim(t *testing.T) {
	dir := t.TempDir()
	image := filepath.Join(dir, "image")
	sb := make([]byte, 4096)
	binary.LittleEndian.PutUint16(sb[1024+56:], 0xef53)
	if err := os.WriteFile(image, sb, 0600); err != nil {
		t.Fatal(err)
	}
	old := openGrowLV
	defer func() { openGrowLV = old }()
	openGrowLV = func(*blockClaim, context.Context, bool) (*os.File, error) {
		return os.OpenFile(image, os.O_RDWR, 0)
	}
	b := BlockVolume{Storage: "fast", Token: uuid.NewString(), FS: "ext4", SizeBytes: 4096}
	q := BlockRequest{Name: "demo", ID: RootClaimID("one"), Action: "check", Block: b}
	raw := BlockVolume{Device: "ssd", Token: uuid.NewString(), SizeBytes: 4096}
	other := BlockRequest{Name: "other", ID: "data", Action: "release", Block: raw}
	r := testRootRegistry(t, dir, blockClaims{
		b.Token:   {Name: q.Name, ID: q.ID, Block: b, Target: "vg", Identity: "lv"},
		raw.Token: {Name: other.Name, ID: other.ID, Block: raw, Identity: "disk"},
	})
	lock, err := os.Create(filepath.Join(dir, "vm"))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := flockContext(t.Context(), lock, unix.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("DIR", dir)
	script := `#!/bin/sh
[ /proc/self/fd/3 -ef "$DIR/image" ] && [ /proc/self/fd/4 -ef "$DIR/vm" ] || exit 4
: > "$DIR/ready"
while [ ! -f "$DIR/done" ]; do sleep 0.01; done
`
	if err := os.WriteFile(filepath.Join(dir, "e2fsck"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, _, err := r.apply(storage.WithInheritedLock(t.Context(), lock), q)
		done <- err
	}()
	defer func() {
		if err := os.WriteFile(filepath.Join(dir, "done"), nil, 0600); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	for {
		if _, err := os.Stat(filepath.Join(dir, "ready")); err == nil {
			break
		}
		if ctx.Err() != nil {
			t.Fatal("e2fsck did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, _, err := r.apply(ctx, other); err != nil {
		t.Fatal("independent release blocked during e2fsck:", err)
	}
}

func TestRootLVGrowRetry(t *testing.T) {
	for _, tool := range []string{"mkfs.ext4", "e2fsck", "resize2fs"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(err)
		}
	}
	dir := t.TempDir()
	path, registry := filepath.Join(dir, "image"), filepath.Join(dir, "claims.json")
	if out, err := exec.Command("mkfs.ext4", "-F", "-b", "4096", path, "32M").CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	b := BlockVolume{Storage: "fast", Token: uuid.NewString(), FS: "ext4", SizeBytes: 32 << 20}
	q := BlockRequest{Name: "demo", ID: RootClaimID("legacy-1"), Action: "grow", Block: b, SizeBytes: 64 << 20}
	claims := blockClaims{b.Token: {Name: q.Name, ID: q.ID, Block: b, Target: "vg", Identity: "lv"}}
	r := testRootRegistry(t, dir, claims)
	if err := os.Truncate(path, q.SizeBytes); err != nil { // lvextend completed before interruption
		t.Fatal(err)
	}
	oldOpen, oldZero := openGrowLV, blockZeroout
	defer func() { openGrowLV, blockZeroout = oldOpen, oldZero }()
	zeros := 0
	blockZeroout = func(_ *os.File, r [2]uint64) error {
		if r != [2]uint64{32 << 20, 32 << 20} {
			t.Fatal(r)
		}
		zeros++
		return nil
	}
	openGrowLV = func(c *blockClaim, _ context.Context, writable bool) (*os.File, error) {
		if !writable || c.Identity != "lv" {
			t.Fatal(c)
		}
		c.Block.SizeBytes = q.SizeBytes
		return os.OpenFile(path, os.O_RDWR, 0)
	}
	lock, err := os.Create(filepath.Join(dir, "vm"))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	ctx := storage.WithInheritedLock(t.Context(), lock)
	// Fail after committing the zeroed high-water mark, before resize.
	script := `#!/bin/sh
[ "$*" = '-f -p /proc/self/fd/3' ] && [ -f /proc/self/fd/4 ] && [ ! -d /proc/self/fd/5 ] || exit 8
exit 4
`
	if err := os.WriteFile(filepath.Join(dir, "e2fsck"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	oldPath := os.Getenv("PATH")
	t.Setenv("PATH", dir+":"+oldPath)
	var exit *exec.ExitError
	if _, _, err := r.apply(ctx, q); !errors.As(err, &exit) || exit.ExitCode() != 4 {
		t.Fatal("expected fatal fsck result 4, got", err)
	}
	t.Setenv("PATH", oldPath)
	data, err := os.ReadFile(registry)
	claims = nil
	if err != nil || json.Unmarshal(data, &claims) != nil || claims[b.Token].Block.SizeBytes != q.SizeBytes {
		t.Fatal(err, string(data))
	}
	wrong := q
	wrong.SizeBytes += 4 << 20
	if _, _, err := r.apply(ctx, wrong); err == nil {
		t.Fatal("accepted a different grow target with stale descriptor")
	}
	for range 2 {
		got, _, err := r.apply(ctx, q)
		if err != nil || got.SizeBytes != q.SizeBytes || zeros != 1 {
			t.Fatal(got, err, zeros)
		}
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var count [4]byte
	if _, err := f.ReadAt(count[:], 1024+4); err != nil || int64(binary.LittleEndian.Uint32(count[:]))*4096 != q.SizeBytes {
		t.Fatal("filesystem not grown", err)
	}
	q.Action, q.Block = "check", claims[b.Token].Block
	if _, _, err := r.apply(ctx, q); err != nil {
		t.Fatal(err)
	}
}
