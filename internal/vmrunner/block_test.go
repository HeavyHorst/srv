package vmrunner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"
)

func TestBlockPolicyVerifyAgeJSON(t *testing.T) {
	for _, input := range []string{
		`{"max_full_verify_age":null}`,
		`{"max_full_verify_age":""}`,
		`{"max_full_verify_age":"0"}`,
		`{"max_full_verify_age":"-1h"}`,
		`{"max_full_verify_age":"1year"}`,
		`{"max_full_verify_age":"24h","pool_options":{"fast":{"max_full_verify_age":null}}}`,
	} {
		var p blockPolicy
		if err := json.Unmarshal([]byte(input), &p); err == nil {
			t.Errorf("accepted %s", input)
		}
	}
	for input, want := range map[string]time.Duration{
		`{"pool_options":{"fast":{}}}`:                                                       168 * time.Hour,
		`{"max_full_verify_age":"24h","pool_options":{"fast":{}}}`:                           24 * time.Hour,
		`{"max_full_verify_age":"24h","pool_options":{"fast":{"max_full_verify_age":"4h"}}}`: 4 * time.Hour,
	} {
		var p blockPolicy
		if err := json.Unmarshal([]byte(input), &p); err != nil {
			t.Fatal(err)
		}
		if got := p.verifyAge("fast"); got != want {
			t.Errorf("%s: got %v; want %v", input, got, want)
		}
	}
}

func TestBlockRejected(t *testing.T) {
	for _, status := range []int{400, 409, 500, 503, 200} {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(status) // 200 without a descriptor is an ambiguous failure
		}))
		c := Client{baseURL: s.URL, httpClient: s.Client()}
		_, err := c.BlockVolume(t.Context(), BlockRequest{Action: "create"})
		s.Close()
		if err == nil || errors.Is(err, ErrBlockRejected) != (status == 400 || status == 409) {
			t.Fatalf("status %d: %v", status, err)
		}
		if _, err := c.BlockVolume(t.Context(), BlockRequest{}); err == nil || errors.Is(err, ErrBlockRejected) {
			t.Fatalf("transport error: %v", err)
		}
	}
}

func TestBlockReplayAndOfflineRelease(t *testing.T) {
	registry := filepath.Join(t.TempDir(), "claims.json")
	p := blockPolicy{Devices: map[string]string{"raw": "/dev/missing"}, Pools: map[string]string{"fast": "fakevg"}}
	for _, q := range []BlockRequest{
		{Name: "vm", ID: "db", OperationID: uuid.NewString(), Action: "claim", Device: "raw"},
		{Name: "vm", ID: "db", OperationID: uuid.NewString(), Action: "create", Storage: "fast", FS: "ext4", SizeBytes: 512},
		{Name: "vm", ID: "db", OperationID: uuid.NewString(), Action: "create", Storage: "fast", Image: true, FS: "xfs", SizeBytes: 4096},
		{Name: "vm", ID: "db", OperationID: uuid.NewString(), Action: "create", Storage: "fast", Image: true, FS: "unknown", SizeBytes: 4096},
	} {
		b := BlockVolume{Device: q.Device, Storage: q.Storage, FS: q.FS, SizeBytes: 4096, Token: uuid.NewString()}
		target, _ := p.target(b)
		c := blockClaim{Name: q.Name, ID: q.ID, OperationID: q.OperationID, RequestedBytes: q.SizeBytes, Image: q.Image, Block: b, Target: target, Identity: "disk"}
		claims := blockClaims{b.Token: c}
		if got, _, err := claims.apply(t.Context(), p, q, registry); err != nil || got != b {
			t.Fatalf("lost reply: %+v %v", got, err)
		}
		for _, change := range []func(*BlockRequest){
			func(r *BlockRequest) { r.OperationID = "" }, func(r *BlockRequest) { r.OperationID = uuid.NewString() },
			func(r *BlockRequest) { r.Name = "other" }, func(r *BlockRequest) { r.ID = "other" },
			func(r *BlockRequest) { r.SizeBytes += 512 }, func(r *BlockRequest) { r.Block = b },
			func(r *BlockRequest) { r.Image = !r.Image },
		} {
			bad := q
			change(&bad)
			if _, _, err := claims.apply(t.Context(), p, bad, registry); err == nil {
				t.Fatalf("accepted mismatched replay: %+v", bad)
			}
			bad.Action = "cancel"
			claims.apply(t.Context(), blockPolicy{}, bad, registry)
			if claims[b.Token] != c {
				t.Fatal("cancel changed unrelated claim")
			}
		}
		if b.Device == "" {
			continue
		}
		for _, device := range []string{"raw", "unknown"} {
			other := BlockRequest{Name: q.Name, ID: q.ID, Action: "cancel", Device: device, OperationID: uuid.NewString()}
			if _, _, err := claims.apply(t.Context(), blockPolicy{}, other, registry); err != nil || claims[b.Token] != c {
				t.Fatalf("unmatched cancellation: %v", err)
			}
		}
		r := BlockRequest{Name: q.Name, ID: q.ID, Action: "release", Block: b}
		r.Block.SizeBytes++
		if _, _, err := claims.apply(t.Context(), blockPolicy{}, r, registry); err == nil || claims[b.Token] != c {
			t.Fatal("accepted altered RAW descriptor")
		}
		r.Block = b
		q.Action = "cancel"
		for _, req := range []BlockRequest{r, q} {
			claims[b.Token] = c
			if _, _, err := claims.apply(t.Context(), blockPolicy{}, req, registry); err != nil || len(claims) != 0 {
				t.Fatalf("offline %s: %v", req.Action, err)
			}
		}
	}
}

func TestBlockRecovery(t *testing.T) {
	dir := t.TempDir()
	registry := filepath.Join(dir, "claims.json")
	log := filepath.Join(dir, "log")
	t.Setenv("PATH", dir)
	t.Setenv("REG", registry)
	t.Setenv("LOG", log)
	t.Setenv("GROUP", captureVG)
	t.Setenv("POOL", captureID)
	for name, body := range map[string]string{
		"lvm":      `test "$1" = vgs || exit 1; case "$*" in *vg_extent_size*) echo "1048576:0:512:$GROUP";; *) echo "$VG";; esac`,
		"lvs":      `case "$*" in *metadata_lv_uuid*) echo "$GROUP:$POOL:Meta01-0000-1111-2222-3333-4444-555555:pool:twi-a-tz--:0:0:65536:104857600:67108864";; *lv_tags*) echo "253:1:srv.$TOKEN";; *) echo "$ROWS";; esac`,
		"lvcreate": `read -r state < "$REG"; echo "create $* $state" >> "$LOG"; exit 1`,
		"lvremove": `read -r state < "$REG"; echo "remove $* $state" >> "$LOG"; exit "${FAIL:-0}"`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	read := func(path string) string {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	load := func() blockClaims {
		t.Helper()
		var claims blockClaims
		if err := json.Unmarshal([]byte(read(registry)), &claims); err != nil {
			t.Fatal(err)
		}
		return claims
	}
	p := blockPolicy{Pools: map[string]string{"fast": "fakevg/pool"}}
	ctx := withPoolPolicy(t.Context(), p)
	q := BlockRequest{Name: "vm", ID: "db", Action: "create", Storage: "fast", SizeBytes: 512, FS: "ext4", OperationID: uuid.NewString()}
	t.Setenv("VG", "fakevg:0")
	if _, _, err := (blockClaims{}).apply(ctx, p, q, registry); err == nil {
		t.Fatal("lvcreate failure ignored")
	}
	var intent blockClaim
	for _, intent = range load() {
	}
	token := intent.Block.Token
	if token == "" || token == q.OperationID || intent.State != "creating" || !strings.Contains(read(log), `"State":"creating"`) || !strings.Contains(read(log), "srv."+token) {
		t.Fatalf("missing pre-create intent: %+v", intent)
	}
	t.Setenv("TOKEN", token)
	live := intent
	live.State, live.Identity, live.Block.SizeBytes = "", "dm/uuid:LVM-abc", 4096
	if err := live.rollbackUnpublished(t.Context(), registry); err != nil || !strings.Contains(read(log), "remove -y fakevg/srv-"+token) {
		t.Fatalf("pre-rename rollback: %v", err)
	}
	before := read(log)
	if err := atomicColdJSON(registry, blockClaims{token: live}, 0600); err != nil {
		t.Fatal(err)
	}
	if err := live.rollbackUnpublished(t.Context(), registry); !errors.Is(err, errBlockCommit) || read(log) != before {
		t.Fatalf("post-rename rollback: %v", err)
	}
	for _, state := range []string{"creating", "releasing"} {
		live.State = state
		for _, action := range []string{"", "copy", "grow"} {
			if _, err := (blockClaims{token: live}).lookup(p, BlockRequest{Name: q.Name, ID: q.ID, Action: action, Block: live.Block}); err == nil {
				t.Fatalf("accepted %s during %s", action, state)
			}
		}
	}
	r := BlockRequest{Name: q.Name, ID: q.ID, Action: "release", Block: live.Block}
	for _, vg := range []string{"", "wrong:0", "fakevg:1", "fakevg:bad"} {
		t.Setenv("VG", vg)
		if _, _, err := (blockClaims{token: live}).apply(t.Context(), p, r, registry); err == nil {
			t.Fatalf("accepted incomplete inventory: %q", vg)
		}
	}
	t.Setenv("VG", "fakevg:1")
	t.Setenv("ROWS", "fakevg:pool:a:b")
	if _, _, err := (blockClaims{token: live}).apply(t.Context(), p, r, registry); err != nil || len(load()) != 0 || read(log) != before {
		t.Fatalf("resume removed LV: %v", err)
	}
	t.Setenv("ROWS", "fakevg:srv-"+token+":a:b")
	t.Setenv("FAIL", "1")
	q.Action = "cancel"
	if _, _, err := (blockClaims{token: intent}).apply(t.Context(), blockPolicy{}, q, registry); err == nil || load()[token].State != "releasing" || !strings.Contains(read(log), `"State":"releasing"`) {
		t.Fatal("failed remove did not retain releasing state")
	}
	t.Setenv("VG", "fakevg:0")
	if _, _, err := load().apply(t.Context(), blockPolicy{}, q, registry); err != nil || len(load()) != 0 {
		t.Fatalf("resume cancel: %v", err)
	}
	t.Setenv("VG", "fakevg:1")
	t.Setenv("FAIL", "0")
	q.Action = "create"
	before = read(log)
	if _, _, err := (blockClaims{token: intent}).apply(ctx, p, q, registry); err == nil {
		t.Fatal("expected stub creation failure")
	}
	commands := strings.TrimPrefix(read(log), before)
	if !strings.HasPrefix(commands, "remove -y fakevg/srv-"+token) || !strings.Contains(commands, "\ncreate ") || load()[token] != (blockClaim{}) {
		t.Fatalf("orphan not retired before fresh allocation: %s", commands)
	}
}

func TestBlockPartitionIdentity(t *testing.T) {
	base := t.TempDir()
	disk := filepath.Join(base, "vdb")
	part := filepath.Join(disk, "vdb1")
	if err := os.MkdirAll(part, 0700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(base, "252:1")
	if err := os.Symlink(part, alias); err != nil {
		t.Fatal(err)
	}
	write := func(path, value string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(disk, path), []byte(value+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("vdb1/partition", "1")
	write("vdb1/start", "2048")
	write("vdb1/size", "8")
	write("diskseq", "3")
	c := blockClaim{Name: "vm", ID: "db", Block: BlockVolume{Device: "db"}}
	if err := c.matchDevice(alias, "boot1", 1, 4096, nil); err != nil {
		t.Fatal(err)
	}
	if err := c.matchDevice(alias, "boot2", 1, 4096, nil); err == nil {
		t.Fatal("trusted anonymous partition across reboot")
	}
	write("diskseq", "4")
	if err := c.matchDevice(alias, "boot1", 1, 4096, nil); err == nil {
		t.Fatal("trusted anonymous replacement disk")
	}
	write("wwid", "stable-disk")
	c.Identity = ""
	if err := c.matchDevice(alias, "boot1", 1, 4096, nil); err != nil {
		t.Fatal(err)
	}
	if err := c.matchDevice(part, "boot2", 2, 4096, nil); err != nil || c.Rdev != 2 || c.StartSector != 2048 {
		t.Fatalf("stable ID renumber: %+v %v", c, err)
	}
	if err := c.matchDevice(alias, "boot2", 2, 8192, nil); err == nil {
		t.Fatal("accepted changed size")
	}
	write("vdb1/start", "2049")
	if err := c.matchDevice(alias, "boot2", 2, 4096, nil); err == nil {
		t.Fatal("accepted different sector range")
	}
	write("vdb1/start", "2048")
	write("wwid", "new-disk")
	if err := c.matchDevice(alias, "boot2", 2, 4096, nil); err == nil {
		t.Fatal("accepted replacement disk")
	}
	write("vdb1/dev", "252:1")
	devices := map[uint64]bool{}
	whole := blockClaim{Name: "other", Block: BlockVolume{Device: "whole", SizeBytes: 2 << 20}}
	if err := whole.matchDevice(disk, "boot2", 5, 2<<20, devices); err == nil {
		t.Fatal("accepted whole disk with partitions")
	}
	whole.Identity = c.Identity
	if err := whole.matchDevice(disk, "boot2", 5, 2<<20, devices); err == nil {
		t.Fatal("accepted replacement whole disk")
	}
	write("wwid", "stable-disk")
	if err := whole.matchDevice(disk, "boot2", 5, 2<<20, devices); err != nil || !devices[unix.Mkdev(252, 1)] {
		t.Fatalf("reopen after partition scan: %v, %v", devices, err)
	}
	if (blockClaims{"whole": whole}).available(c) == nil {
		t.Fatal("accepted partition of claimed whole disk")
	}
	claims := blockClaims{"token": c}
	if claims.available(whole) == nil {
		t.Fatal("accepted whole disk containing claimed partition")
	}
	write("dev", "252:0")
	if err := os.Mkdir(filepath.Join(disk, "vdb2"), 0700); err != nil {
		t.Fatal(err)
	}
	write("vdb2/partition", "2")
	write("vdb2/dev", "252:2")
	write("vdb2/size", "8")
	for _, start := range []string{"2040", "2056"} {
		write("vdb2/start", start)
		devices := map[uint64]bool{unix.Mkdev(252, 1): true}
		if err := c.matchDevice(alias, "boot2", unix.Mkdev(252, 1), 4096, devices); err != nil {
			t.Fatalf("adjacent sibling at %s: %v", start, err)
		}
		if !devices[unix.Mkdev(252, 0)] || devices[unix.Mkdev(252, 2)] {
			t.Fatalf("partition must check parent but not disjoint sibling: %v", devices)
		}
	}
	for _, start := range []string{"2041", "2048", "2055", "18446744073709551615"} {
		write("vdb2/start", start)
		if err := c.matchDevice(alias, "boot2", unix.Mkdev(252, 1), 4096, devices); err == nil {
			t.Fatalf("accepted overlapping or overflowing sibling at %s", start)
		}
	}
	other := c
	other.Name, other.Block.Device, other.Rdev = "other", "alt", 3
	for _, start := range []uint64{2048, 2049, 2047, 2055} {
		other.StartSector = start
		if claims.available(other) == nil {
			t.Fatalf("accepted overlapping alias at %d", start)
		}
	}
	other.StartSector = 2056
	if err := claims.available(other); err != nil {
		t.Fatalf("adjacent partition: %v", err)
	}
}

func TestRootLVStart(t *testing.T) {
	r := receiptRequest(t)
	r.Kind = "vm"
	r.Volumes = []string{"rootfs"}
	b := BlockVolume{Storage: "thin", Token: uuid.NewString(), SizeBytes: 4 << 30, FS: "ext4"}
	r.RootFS = &b
	if err := r.Validate(); err != nil {
		t.Fatal(err)
	}
	p := blockPolicy{Pools: map[string]string{"thin": "vg/pool"}}
	c := blockClaim{Name: r.Name, ID: RootClaimID(r.InstanceID), Block: b, Target: "vg/pool", Identity: "dm/uuid:LVM-test"}
	claims := blockClaims{b.Token: c}
	if dataVolumeID.MatchString(c.ID) {
		t.Fatal("root claim reachable as a data volume")
	}
	for _, id := range []string{"rootfs", RootClaimID("other")} {
		if _, err := claims.lookup(p, BlockRequest{Name: r.Name, ID: id, Block: b}); err == nil {
			t.Fatalf("accepted claim as %q", id)
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/vm/start-root-lv-v1" {
			t.Errorf("unsafe fallback: %s", req.URL.Path)
		}
		http.NotFound(w, req)
	}))
	defer srv.Close()
	client := Client{baseURL: srv.URL, httpClient: srv.Client()}
	if _, err := client.StartInstanceVM(t.Context(), r); err == nil {
		t.Fatal("legacy runner accepted LV start")
	}
	r.Volumes = nil
	r.Kind = "orb"
	if r.Validate() == nil {
		t.Fatal("orb accepted LV rootfs")
	}
	r.Kind = "vm"
	b.Device = "raw"
	if r.Validate() == nil {
		t.Fatal("accepted raw device for drive 0")
	}
}

func TestBlockClaims(t *testing.T) {
	p := blockPolicy{Pools: map[string]string{"fast": "vg", "thin": "vg/pool", "invalid": "-x", "btrfs": "vg"}, Devices: map[string]string{"db": "/dev/vdb"}}
	b := BlockVolume{Storage: "fast", Token: "token", SizeBytes: 4096, FS: "ext4"}
	c := blockClaim{Name: "vm", ID: "db", Target: "vg", Block: b, Identity: "dm/uuid:LVM-test", Rdev: 1}
	claims := blockClaims{b.Token: c}
	q := BlockRequest{Name: c.Name, ID: c.ID, Block: b, Action: "copy"}
	if got, err := claims.lookup(p, q); err != nil || got != c {
		t.Fatal(got, err)
	}
	for _, bad := range []BlockRequest{
		{Name: "other", ID: q.ID, Block: b}, {Name: q.Name, ID: "other", Block: b},
		{Name: q.Name, ID: q.ID, Block: BlockVolume{Storage: "fast", Token: "other", SizeBytes: 4096, FS: "ext4"}},
		{Name: q.Name, ID: q.ID, Block: BlockVolume{Device: "db", Token: b.Token, SizeBytes: 4096}},
	} {
		if _, err := claims.lookup(p, bad); err == nil {
			t.Fatalf("accepted %+v", bad)
		}
	}
	for _, bad := range []BlockVolume{{Device: "/dev/vdb"}, {Storage: "vg"}, {Storage: "invalid"}, {Storage: "btrfs"}, {Storage: "fast", Device: "db"}} {
		if _, err := p.target(bad); err == nil {
			t.Fatalf("accepted %+v", bad)
		}
	}
	q.Block.SizeBytes = 2048
	if _, err := claims.lookup(p, q); err == nil {
		t.Fatal("accepted stale backup descriptor")
	}
	q.Action = "grow"
	if got, err := claims.lookup(p, q); err != nil || got.Block != b {
		t.Fatalf("grow retry: %+v %v", got, err)
	}
	p.Pools["fast"] = "other"
	if _, err := claims.lookup(p, q); err == nil {
		t.Fatal("accepted remapped pool")
	}
	q.Action = "release"
	q.Block.Token = "missing"
	if _, _, err := claims.apply(t.Context(), p, q, ""); err == nil {
		t.Fatal("ignored another claim on same name/volume")
	}
	if _, _, err := (blockClaims{}).apply(t.Context(), p, q, ""); err != nil {
		t.Fatalf("release retry: %v", err)
	}
}

func TestBlockGrowFlushRetry(t *testing.T) {
	dir := t.TempDir()
	installAdmissionLVM(t, dir, 4096, 10, 20, "")
	registry := filepath.Join(dir, "claims.json")
	b := BlockVolume{Token: "test", Storage: "fast", SizeBytes: 4096}
	c := blockClaim{Name: "vm", ID: "db", Target: "vg", Block: b, Identity: "dm/uuid:LVM-test"}
	claims := blockClaims{b.Token: c}
	p := blockPolicy{Pools: map[string]string{"fast": "vg"}}
	q := BlockRequest{Name: c.Name, ID: c.ID, Action: "grow", Block: b, SizeBytes: 8192}
	if err := atomicColdJSON(registry, claims, 0600); err != nil {
		t.Fatal(err)
	}
	oldOpen, oldZero := openGrowLV, blockZeroout
	defer func() { openGrowLV, blockZeroout = oldOpen, oldZero }()
	var ranges [][2]uint64
	blockZeroout = func(_ *os.File, r [2]uint64) error {
		ranges = append(ranges, r)
		return nil
	}
	openGrowLV = func(c *blockClaim, _ context.Context, _ bool) (*os.File, error) {
		c.Block.SizeBytes = q.SizeBytes // lvextend has already completed.
		if len(ranges) == 0 {
			return os.OpenFile(os.DevNull, os.O_RDWR, 0) // fsync returns EINVAL.
		}
		return os.CreateTemp(dir, "lv")
	}
	for i, want := range []int64{b.SizeBytes, q.SizeBytes} {
		_, _, err := claims.apply(withPoolPolicy(t.Context(), p), p, q, registry)
		if i == 0 && !errors.Is(err, unix.EINVAL) || i == 1 && err != nil {
			t.Fatalf("attempt %d: %v", i, err)
		}
		data, err := os.ReadFile(registry)
		if err != nil {
			t.Fatal(err)
		}
		var disk blockClaims
		if err := json.Unmarshal(data, &disk); err != nil || disk[b.Token].Block.SizeBytes != want || claims[b.Token] != disk[b.Token] {
			t.Fatalf("attempt %d: wrong high-water mark: %s, %v", i, data, err)
		}
		if len(ranges) != i+1 || ranges[i] != [2]uint64{4096, 4096} {
			t.Fatalf("attempt %d: unexpected zero ranges: %v", i, ranges)
		}
		q.Action = "inspect-grow"
	}
}

func TestBlockInitializeLV(t *testing.T) {
	// With an empty PATH, only a normal create should attempt mkfs.
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	for _, tc := range []struct {
		pool, fs string
		image    bool
		wantErr  string
	}{
		{"vg/thin", "xfs", false, "mkfs.xfs"},
		{"vg/thin", "ext4", false, "mkfs.ext4"},
		{"vg/thin", "xfs", true, ""},
		{"vg/thin", "ext4", true, ""},
		{"vg/thin", "unknown", true, ""},
		// A regular file rejects BLKZEROOUT, proving image mode still tries it.
		{"vg", "unknown", true, "zero LV"},
	} {
		f, err := os.CreateTemp(dir, "lv")
		if err != nil {
			t.Fatal(err)
		}
		c := blockClaim{Target: tc.pool, Image: tc.image, Block: BlockVolume{FS: tc.fs, SizeBytes: 512}}
		err = c.initializeLV(t.Context(), f)
		f.Close()
		if (err == nil) != (tc.wantErr == "") || err != nil && !strings.Contains(err.Error(), tc.wantErr) {
			t.Fatalf("%+v: %v", tc, err)
		}
	}
}

func TestBlockCreateRollback(t *testing.T) {
	// All LVM commands are stubs. Deliberately leave the device node absent.
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("LOG", filepath.Join(dir, "log"))
	for name, body := range map[string]string{"lvcreate": `echo "$*" > "$LOG"`, "lvs": `echo "253:1:other,$TAG"`, "lvremove": `echo "removed $*" >> "$LOG"`} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		pool, flag, tag string
		removed         bool
	}{{"fakevg", "-L 4096B fakevg", "srv.test", true}, {"fakevg/pool", "-V 4096B -T fakevg/pool", "srv.test", true}, {"fakevg", "-L 4096B fakevg", "srv.test-other", false}} {
		t.Setenv("TAG", tc.tag)
		c := blockClaim{Target: tc.pool, Block: BlockVolume{Storage: "fast", Token: "test", FS: "ext4"}}
		if err := c.createLV(t.Context(), 4096, nil); err == nil {
			t.Fatal("accepted absent LV")
		}
		log, err := os.ReadFile(os.Getenv("LOG"))
		if err != nil || !strings.Contains(string(log), tc.flag) || strings.Contains(string(log), "removed -y fakevg/srv-test") != tc.removed {
			t.Fatalf("%+v: %q %v", tc, log, err)
		}
	}
}

func TestBlockRAMAndBinding(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "vm", "volumes", "db")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	b := BlockVolume{Device: "raw", Token: "abc", SizeBytes: 4096}
	path := filepath.Join(dir, "device.json")
	if err := atomicColdJSON(path, b, 0600); err != nil {
		t.Fatal(err)
	}
	if got, err := readBlockBinding(dir); err != nil || got == nil || *got != b {
		t.Fatal(got, err)
	}
	if err := os.Mkdir(filepath.Join(root, "vm", "disk"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "vm", "disk", "rootfs.img"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	s := NewServer(nil, ServerConfig{InstancesDir: root})
	r := &startReceipt{StartResultRequest: StartResultRequest{Name: "vm"}, Volumes: []string{"db"}}
	if _, _, err := s.stampDisks(t.Context(), r, "", false, make(ramDrives)); err == nil || !strings.Contains(err.Error(), "unsupported") {
		t.Fatalf("RAM stamp: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "data.img"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := readBlockBinding(dir); err == nil {
		t.Fatal("ambiguous binding accepted")
	}
}

func TestBlockStreamExactLength(t *testing.T) {
	for _, tc := range []struct {
		action, data string
		size         int
		ok           bool
	}{{"copy", "a\x00cd", 4, true}, {"snapshot", "a\x00cd", 4, true}, {"copy", "abc", 4, false}, {"snapshot", "abcde", 5, false}} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var q BlockRequest
			if err := json.NewDecoder(r.Body).Decode(&q); err != nil || q.Action != tc.action || r.URL.Path != blockEndpoint {
				t.Errorf("request: %+v %v", q, err)
			}
			w.Header().Set("Content-Length", fmt.Sprint(tc.size))
			_, _ = w.Write([]byte(tc.data))
		}))
		client := Client{baseURL: srv.URL, httpClient: srv.Client()}
		var dst bytes.Buffer
		stream := client.CopyBlock
		if tc.action == "snapshot" {
			stream = client.SnapshotBlock
		}
		err := stream(t.Context(), BlockRequest{Block: BlockVolume{SizeBytes: 4}}, &dst)
		srv.Close()
		if (err == nil) != tc.ok || tc.ok && dst.String() != tc.data || !tc.ok && dst.Len() >= 4 {
			t.Fatalf("%+v: %q %v", tc, dst.String(), err)
		}
	}
}
