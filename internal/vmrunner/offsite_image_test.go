package vmrunner

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/google/uuid"
	"srv/internal/coldstore"
	"srv/internal/diskhash"
	"srv/internal/storage"
)

func TestOffsiteImagePinnedFile(t *testing.T) {
	dir := t.TempDir()
	q := OffsiteImageRequest{"demo", uuid.NewString(), uuid.NewString(), uuid.NewString(), "", ".offsite-321", "volume-data", 4}
	if !q.valid(false) {
		t.Fatal("rejected valid pin")
	}
	for _, invalid := range []string{"disk", "../demo", ".offsite-123/..", ".offsite-"} {
		bad := q
		bad.Stage = invalid
		if bad.valid(false) {
			t.Fatal("accepted", invalid)
		}
	}
	for _, invalid := range []string{"disk/rootfs.img", "volume-../../other", "volume-", "rootfs.img"} {
		bad := q
		bad.ID = invalid
		if bad.valid(false) {
			t.Fatal("accepted", invalid)
		}
	}
	stage := filepath.Join(dir, q.Name, q.Stage)
	if err := os.MkdirAll(stage, 0700); err != nil {
		t.Fatal(err)
	}
	live := filepath.Join(dir, "live")
	if err := os.WriteFile(live, []byte("live"), 0600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(stage, q.ID)
	for _, link := range []func(string, string) error{os.Symlink, os.Link} {
		if err := link(live, path); err != nil {
			t.Fatal(err)
		}
		if f, err := q.openPinned(dir); err == nil {
			f.Close()
			t.Fatal("read linked image")
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(path, []byte("wrong size"), 0600); err != nil {
		t.Fatal(err)
	}
	if f, err := q.openPinned(dir); err == nil {
		f.Close()
		t.Fatal("read wrong size")
	}
}

func TestOffsiteImageReferences(t *testing.T) {
	f := newColdFixture(t)
	ctx := t.Context()
	stage, err := os.MkdirTemp(filepath.Dir(f.disk), ".offsite-")
	if err != nil {
		t.Fatal(err)
	}
	q := OffsiteImageRequest{f.q.Name, f.q.InstanceID, uuid.NewString(), uuid.NewString(), "", filepath.Base(stage), "rootfs", 4}
	oldClone, oldDelta := offsiteReflink, offsiteImageDelta
	oldInode, oldAvailable, oldPayload := offsiteInode, offsiteAvailable, storage.AcquirePayload
	oldCreate, oldCommand := storage.CreateSubvolume, storage.Command
	t.Cleanup(func() {
		offsiteReflink, offsiteImageDelta = oldClone, oldDelta
		offsiteInode, offsiteAvailable, storage.AcquirePayload = oldInode, oldAvailable, oldPayload
		storage.CreateSubvolume, storage.Command = oldCreate, oldCommand
	})
	var payload atomic.Bool
	storage.AcquirePayload = func(ctx context.Context, dir string) (context.Context, func(), error) {
		ctx, release, err := oldPayload(ctx, dir)
		if err != nil {
			return ctx, nil, err
		}
		payload.Store(true)
		return ctx, func() { payload.Store(false); release() }, nil
	}
	offsiteAvailable = func(string) (int64, error) {
		if !payload.Load() {
			t.Error("space check without payload lock")
		}
		return 4 << 30, nil
	}
	// Model an RW write and reseal: the subvolume UUID, file inode,
	// generation, size and final read-only flag all stay the same.
	offsiteInode = func(path string, size int64) (coldstore.ImageInode, error) {
		data, err := os.ReadFile(path)
		if err != nil {
			return coldstore.ImageInode{}, err
		}
		id := coldstore.ImageInode{Inode: 257, Generation: 1, Sequence: 1}
		if string(data) == "edit" {
			id.Sequence++
		}
		return id, nil
	}
	storage.CreateSubvolume = func(_ context.Context, disk string) error {
		f.volume(disk, nil, "", "")
		return os.Remove(filepath.Join(disk, "rootfs.img"))
	}
	storage.Command = func(_ context.Context, args ...string) ([]byte, error) {
		if len(args) != 6 || !slices.Equal(args, []string{"property", "set", "-ts", args[3], "ro", "true"}) {
			return nil, errors.New("expected read-only seal")
		}
		return nil, nil
	}
	offsiteReflink = func(dst, src int) error {
		if !payload.Load() {
			t.Error("clone without payload lock")
		}
		var data [4]byte
		if _, err := syscall.Read(src, data[:]); err != nil {
			return err
		}
		_, err := syscall.Write(dst, data[:])
		return err
	}
	offsiteImageDelta = func(ctx context.Context, parent, child, left, right string, size int64) ([]diskhash.Range, int64, error) {
		if payload.Load() {
			t.Error("payload lock held during delta")
		}
		id, err := storage.InspectSubvolume(ctx, child)
		if err != nil || id.UUID != right || id.ParentUUID != left || left == "" {
			t.Error("bad local lineage")
		}
		return nil, 0, nil // unchanged
	}
	capture := func(incremental bool) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(stage, q.ID), []byte("snap"), 0600); err != nil {
			t.Fatal(err)
		}
		var begun, read bool
		err := f.c.OffsiteImage(ctx, q, func(id string, size int64, delta bool) error {
			if payload.Load() {
				t.Error("payload lock held during upload")
			}
			if id != q.ID || size != q.Size || delta != incremental {
				t.Errorf("begin %s %d delta=%v, expected %v", id, size, delta, incremental)
			}
			begun = true
			return nil
		}, func(id string, off, n int64, r io.Reader) error {
			data, err := io.ReadAll(r)
			if !begun || off != 0 || n != 4 || string(data) != "snap" {
				t.Error("unexpected pin", string(data))
			}
			read = true
			return err
		})
		if err != nil || !begun || read == incremental {
			t.Fatalf("capture: begun=%v read=%v err=%v", begun, read, err)
		}
	}
	finish := func(generation string, confirm bool) error {
		return f.c.FinishOffsiteImages(ctx, q.Name, q.InstanceID, q.Scope, generation, confirm)
	}
	refs, err := f.s.imageRefs(q)
	if err != nil {
		t.Fatal(err)
	}
	capture(false)
	q.ID = "volume-data"
	capture(false)
	first := q.Generation
	for range 2 {
		if err := finish(first, true); err != nil {
			t.Fatal(err)
		}
	}
	q.Parent, q.Generation = first, uuid.NewString()
	capture(true)
	stale := q.Generation
	q.ID, q.Generation = "rootfs", uuid.NewString()
	capture(true)
	if _, err := os.Stat(filepath.Join(refs.dir, stale)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("stale generation retained", err)
	}
	if err := finish(stale, true); err == nil {
		t.Fatal("confirmed stale group")
	}
	if err := finish(first, false); err != nil {
		t.Fatal(err)
	}
	// A replaced second disk must not allow partial promotion of the first.
	q.ID = "volume-data"
	capture(true)
	f.volume(filepath.Join(refs.dir, q.Generation, q.ID, "disk"), []byte("fake"), "", "")
	if err := finish(q.Generation, true); err == nil {
		t.Fatal("promoted replaced disk")
	}
	for range 2 {
		if err := finish(q.Generation, false); err != nil {
			t.Fatal(err)
		}
	}
	q.Generation = uuid.NewString()
	capture(true)
	readonly := storage.RequireReadonly
	storage.RequireReadonly = func(ctx context.Context, path string) error {
		if path == filepath.Join(refs.dir, first, q.ID, "disk") {
			return errors.New("mutable")
		}
		return readonly(ctx, path)
	}
	q.Generation = uuid.NewString()
	capture(false)
	storage.RequireReadonly = readonly
	delta := offsiteImageDelta
	for _, changeParent := range []bool{false, true} {
		q.Generation = uuid.NewString()
		capture(true)
		changed := q.Generation
		if changeParent {
			changed = first
		}
		if err := os.WriteFile(filepath.Join(refs.dir, changed, q.ID, "disk", "rootfs.img"), []byte("edit"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := finish(q.Generation, true); err == nil {
			t.Fatal("confirmed after inode sequence changed", changed)
		}
	}
	q.Generation = uuid.NewString()
	capture(false) // The modified parent is no longer eligible for comparison.
	q.ID = "rootfs"
	for _, changeParent := range []bool{false, true} {
		q.Generation = uuid.NewString()
		offsiteImageDelta = func(ctx context.Context, parent, child, left, right string, size int64) ([]diskhash.Range, int64, error) {
			path := child
			if changeParent {
				path = parent
			}
			if err := os.WriteFile(filepath.Join(path, "rootfs.img"), []byte("edit"), 0600); err != nil {
				t.Error(err)
			}
			return nil, 0, nil
		}
		err := f.c.OffsiteImage(ctx, q, func(string, int64, bool) error { return nil }, func(_ string, _, _ int64, r io.Reader) error { _, err := io.Copy(io.Discard, r); return err })
		if err == nil {
			t.Fatal("committed stream after inode sequence changed", changeParent)
		}
	}
	offsiteImageDelta = delta
	q.Generation = uuid.NewString()
	capture(false)
	if err := finish(q.Generation, true); err != nil {
		t.Fatal(err)
	}
	q.Parent = q.Generation
	offsiteImageDelta = func(context.Context, string, string, string, string, int64) ([]diskhash.Range, int64, error) {
		return nil, 0, errors.New("unsupported send")
	}
	q.Generation = uuid.NewString()
	capture(false)
	offsiteAvailable = func(string) (int64, error) { return storage.DiskRuntimeFloorBytes, nil }
	q.Generation = uuid.NewString()
	capture(false)
	for range 2 {
		if err := finish(q.Generation, true); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(filepath.Join(refs.dir, q.Generation)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("retained a low-space reference", err)
	}
	if _, err := os.Stat(filepath.Join(refs.dir, q.Parent)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("retained old reference under pressure", err)
	}
	offsiteAvailable = func(string) (int64, error) { return 4 << 30, nil }
	offsiteImageDelta = oldDelta
	q.Scope, q.Generation = uuid.NewString(), uuid.NewString()
	capture(false)
	other, err := f.s.imageRefs(q)
	if err != nil || other.dir == refs.dir {
		t.Fatal("scope isolation", err)
	}
	for range 2 {
		if err := f.c.PruneOffsiteRefs(ctx, q.Name, q.InstanceID, []string{q.Scope}, nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(refs.dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("removed store retained reference", err)
	}
	if _, err := os.Stat(other.dir); err != nil {
		t.Fatal("active store lost reference", err)
	}
	q.InstanceID = uuid.NewString()
	successor, err := f.s.imageRefs(q)
	if err != nil {
		t.Fatal(err)
	}
	f.must("delete", "hot")
	for _, dir := range []string{refs.dir, other.dir} {
		if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("refs survived deletion", err)
		}
	}
	if _, err := os.Stat(successor.dir); err != nil {
		t.Fatal(err)
	}
}

func TestOffsiteImageOverlappingChanges(t *testing.T) {
	const b = diskhash.BlockSize
	got := offsiteRanges([]backupRange{{5 * b, 1}, {1, 3 * b}, {b, 1}}, 5*b+7)
	if !slices.Equal(got, []backupRange{{0, 4 * b}, {5 * b, 7}}) {
		t.Fatal(got)
	}
}

func TestOffsiteImageCOWAdmission(t *testing.T) {
	var g imageGroup
	const free = storage.DiskRuntimeFloorBytes + storage.PackMetadataBytes + 4096
	if g.admit(free, 0) != nil || g.admit(free, 8) != nil || g.COWBytes != 4096 {
		t.Fatal("charged sparse holes or wrong block size", g)
	}
	if g.admit(free, 1) == nil || g.COWBytes != 4096 {
		t.Fatal("ignored earlier retained pins", g)
	}
	if g.admit(free, 1<<60) == nil {
		t.Fatal("overflow accepted")
	}
}

func TestOffsiteImageGC(t *testing.T) {
	f := newColdFixture(t)
	ctx := t.Context()
	q := OffsiteImageRequest{Name: f.q.Name, InstanceID: f.q.InstanceID, Scope: uuid.NewString()}
	refs, err := f.s.imageRefs(q)
	if err != nil {
		t.Fatal(err)
	}
	confirmed, pending, orphan := uuid.NewString(), uuid.NewString(), uuid.NewString()
	refs.Confirmed = imageGroup{Generation: confirmed, Disks: map[string]imageRef{"rootfs": {UUID: uuid.NewString()}}}
	refs.Pending = imageGroup{Generation: pending, Disks: map[string]imageRef{"rootfs": {}}}
	if err := refs.save(ctx); err != nil {
		t.Fatal(err)
	}
	for _, gen := range []string{confirmed, pending, orphan} {
		f.volume(filepath.Join(refs.dir, gen, "rootfs", "disk"), []byte("data"), "", "")
	}
	other := q
	other.Scope = uuid.NewString()
	second, err := f.s.imageRefs(other)
	if err != nil {
		t.Fatal(err)
	}
	// Persist the rename, but fail its directory barrier. Neither a retry
	// nor a fresh GC scan may remove the old generation until sync succeeds.
	oldSync := syncColdStateDir
	t.Cleanup(func() { syncColdStateDir = oldSync })
	syncColdStateDir = func(path string) error {
		if path == refs.dir {
			return syscall.EIO
		}
		return oldSync(path)
	}
	if err := refs.finish(ctx, pending, false); !errors.Is(err, syscall.EIO) {
		t.Fatal("expected failed post-rename sync", err)
	}
	reloaded, err := f.s.imageRefs(q)
	if err != nil || reloaded.Pending.Generation != "" {
		t.Fatal("expected visible rename", err)
	}
	if err := reloaded.finish(ctx, confirmed, true); !errors.Is(err, syscall.EIO) {
		t.Fatal("acknowledged a generation without a durable directory", err)
	}
	if err := f.c.PruneOffsiteRefs(ctx, q.Name, q.InstanceID, []string{q.Scope, other.Scope}, nil); err == nil {
		t.Fatal("prune ignored failed sync")
	}
	if _, err := os.Stat(filepath.Join(refs.dir, pending)); err != nil {
		t.Fatal("removed reference before state was durable", err)
	}
	syncColdStateDir = oldSync
	if err := f.c.PruneOffsiteRefs(ctx, q.Name, q.InstanceID, []string{q.Scope, other.Scope}, nil); err != nil {
		t.Fatal(err)
	}
	// A clean scope still needs an orphan scan after a crash, but no new
	// state file or fsync. Simulate failure after the atomic state swap.
	state := filepath.Join(refs.dir, "state")
	before, err := os.Stat(state)
	if err != nil {
		t.Fatal(err)
	}
	f.volume(filepath.Join(refs.dir, orphan, "rootfs", "disk"), []byte("data"), "", "")
	for range 2 {
		if err := f.c.PruneOffsiteRefs(ctx, q.Name, q.InstanceID, []string{q.Scope, other.Scope}, nil); err != nil {
			t.Fatal(err)
		}
		if after, err := os.Stat(state); err != nil || !os.SameFile(before, after) {
			t.Fatal("idle cleanup replaced confirmed state", err)
		}
	}
	got, err := f.s.imageRefs(q)
	if err != nil || got.Pending.Generation != "" || got.Confirmed.Generation != confirmed || got.Confirmed.Disks["rootfs"] != refs.Confirmed.Disks["rootfs"] {
		t.Fatal("invalid GC state", got, err)
	}
	for _, gen := range []string{pending, orphan} {
		if _, err := os.Stat(filepath.Join(refs.dir, gen)); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("unreferenced generation survived", gen, err)
		}
	}
	if _, err := os.Stat(filepath.Join(refs.dir, confirmed, "rootfs", "disk", "rootfs.img")); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := f.c.ClearOffsiteImages(ctx, q.Name, q.InstanceID, q.Scope); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(refs.dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("scope not cleared", err)
	}
	if _, err := os.Stat(second.dir); err != nil {
		t.Fatal("cleared unrelated scope", err)
	}
}
