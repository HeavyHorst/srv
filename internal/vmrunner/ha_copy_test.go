package vmrunner

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"
	"srv/internal/diskhash"
	"srv/internal/storage"
	"srv/internal/transfer"
)

func haCopyFixture() HARequest {
	id := uuid.NewString()
	return HARequest{Name: "demo", InstanceID: id, Set: HASet{Sizes: []int64{diskhash.BlockSize + 512, 1024}}, Disks: []HADisk{
		{ID: RootClaimID(id), Attached: true, Block: BlockVolume{SizeBytes: diskhash.BlockSize + 512}},
		{ID: "rootfs", Block: BlockVolume{SizeBytes: 1024, Storage: "thin", Token: uuid.NewString()}},
	}}
}

func TestHACopyLayout(t *testing.T) {
	for name, change := range map[string]func(*HARequest){
		"root":          func(q *HARequest) { q.InstanceID = uuid.NewString() },
		"path":          func(q *HARequest) { q.Disks[1].ID = "../data" },
		"raw":           func(q *HARequest) { q.Disks[1].Block.Device = "raw" },
		"missing token": func(q *HARequest) { q.Disks[1].Block.Token = "" },
		"size":          func(q *HARequest) { q.Set.Sizes[0] += 512 },
		"count":         func(q *HARequest) { q.Disks = nil },
		"duplicate": func(q *HARequest) {
			q.Disks = append(q.Disks, q.Disks[1])
			q.Set.Sizes = append(q.Set.Sizes, 1024)
		},
	} {
		t.Run(name, func(t *testing.T) {
			q := haCopyFixture()
			change(&q)
			if _, err := haCopyLayout(q); err == nil {
				t.Fatal("accepted invalid HA layout")
			}
		})
	}
}

func haCopyFiles(t *testing.T, layout []diskhash.Disk, pool string) []haCopyFile {
	t.Helper()
	disks := make([]haCopyFile, len(layout))
	for i, d := range layout {
		f, err := os.CreateTemp(t.TempDir(), "disk")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { f.Close() })
		if err := f.Truncate(d.Size); err != nil {
			t.Fatal(err)
		}
		disks[i] = haCopyFile{file: f, pool: pool}
	}
	return disks
}

func TestHACopyPartialCleanup(t *testing.T) {
	files := haCopyFiles(t, []diskhash.Disk{{}, {}, {}}, "thin")
	lock := files[2].file
	files[2] = haCopyFile{write: thinWrite{lock: lock}, seq: 17}
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	probe, err := os.Open(lock.Name())
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close()
	if err := files[0].file.Close(); err != nil {
		t.Fatal(err)
	}
	second := files[1].file
	if err := closeHACopyFiles(files); !errors.Is(err, os.ErrClosed) {
		t.Fatal("lost first close error", err)
	}
	if _, err := second.Stat(); !errors.Is(err, os.ErrClosed) {
		t.Fatal("leaked second disk", err)
	}
	if err := unix.Flock(int(probe.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatal("leaked thin reservation", err)
	}
	if err := closeHACopyFiles(files); err != nil || files[2].seq != 17 {
		t.Fatal("repeated cleanup failed or lost identity", err)
	}
}

func TestHACopyRestorePayload(t *testing.T) {
	data := t.TempDir()
	s := &Server{config: ServerConfig{InstancesDir: filepath.Join(data, "instances")}}
	old := storage.AcquirePayload
	t.Cleanup(func() { storage.AcquirePayload = old })
	var acquired, released int
	storage.AcquirePayload = func(ctx context.Context, dir string) (context.Context, func(), error) {
		if dir != data {
			t.Fatal("wrong payload directory", dir)
		}
		if leave, err := s.receives.Reserve(storage.Cutover{}); err == nil {
			leave()
			t.Fatal("restore queued without admission")
		}
		acquired++
		return ctx, func() { released++ }, nil
	}
	for _, begin := range []func() error{nil, func() error { t.Fatal("intent before pin"); return nil }} {
		// The missing image fails the first pin, before opening any devices.
		if _, err := s.haTransfer(t.Context(), haCopyFixture(), nil, begin); !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		if begin == nil && acquired != 0 {
			t.Fatal("read-only pin took payload lock")
		}
	}
	if acquired != 1 || released != 1 {
		t.Fatalf("acquired=%d released=%d", acquired, released)
	}
	leave, err := s.receives.Reserve(storage.Cutover{})
	if err != nil {
		t.Fatal(err)
	}
	leave()
}

func TestHACopyRestoreReservation(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("real payload lock requires trusted root-owned ancestors")
	}
	data, err := os.MkdirTemp("/root", "srv-ha-restore-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(data) })
	path := storage.DiskReservationPath(data)
	if err := os.Mkdir(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	lock := filepath.Join(filepath.Dir(path), "payload.lock")
	if err := os.WriteFile(lock, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(lock, 0660); err != nil {
		t.Fatal(err)
	}
	const size = 128 << 20
	layout := []diskhash.Disk{{Role: "root", Size: size, Span: size}, {Role: "data", Size: size, Span: size}}
	local, primary := haCopyFiles(t, layout, ""), haCopyFiles(t, layout, "primary")
	id, err := storage.DiskSpaceID(local[0].file.Name())
	if err != nil {
		t.Fatal(err)
	}
	free, err := storage.AvailableDiskSpace(local[0].file.Name())
	if err != nil {
		t.Fatal(err)
	}
	if free < storage.DiskRuntimeFloorBytes+3*size {
		t.Skip("insufficient temporary space")
	}
	// Each image fits by itself, but the reservation leaves less than two.
	jobs := storage.DiskReservations{"other": {id: free - storage.DiskRuntimeFloorBytes - 3*size/2}}
	if err := atomicColdJSON(path, jobs, 0644); err != nil {
		t.Fatal(err)
	}
	firstIO := errors.New("first transfer grant")
	intents := 0
	restore := func() error {
		ctx, unlock, err := storage.AcquirePayload(t.Context(), data)
		if err != nil {
			t.Fatal(err)
		}
		defer unlock()
		ctx = transfer.WithGrant(ctx, func(context.Context, transfer.Request) error { return firstIO }, "ha")
		_, err = haCopyPinned(ctx, layout, local, primary, func(context.Context) error { return nil }, func() error { intents++; return nil })
		return err
	}
	if err := restore(); err == nil || !strings.Contains(err.Error(), "insufficient available disk space") || intents != 0 {
		t.Fatal("restore ignored competing HA reservation", err)
	}
	if err := atomicColdJSON(path, storage.DiskReservations{}, 0644); err != nil {
		t.Fatal(err)
	}
	if err := restore(); !errors.Is(err, firstIO) || intents != 1 {
		t.Fatal("restore blocked after reservation release", err)
	}
}

func TestHACopyRoundTrip(t *testing.T) {
	layout, err := haCopyLayout(haCopyFixture())
	if err != nil {
		t.Fatal(err)
	}
	local, primary := haCopyFiles(t, layout, "local"), haCopyFiles(t, layout, "primary")
	if primary[0].checkDRBD(0, layout[0].Size) == nil {
		t.Fatal("accepted regular file as DRBD device")
	}
	for i, d := range layout {
		if _, err := local[i].file.WriteAt([]byte{byte(i + 1)}, d.Size-1); err != nil {
			t.Fatal(err)
		}
		if _, err := primary[i].file.WriteAt(bytes.Repeat([]byte{0xff}, int(d.Size)), 0); err != nil {
			t.Fatal(err)
		}
	}
	var reads, writes int
	ctx := transfer.WithGrant(t.Context(), func(_ context.Context, r transfer.Request) error {
		if r.Direction == transfer.Read {
			reads += r.Bytes
		} else if r.Direction == transfer.Write && r.Pool == "primary" {
			writes += r.Bytes
		}
		return nil
	}, "ha")
	before, err := haCopyVerified(ctx, layout, local, primary)
	size := int(layout[0].Size + layout[1].Size)
	if err != nil || writes != size || reads != 2*size {
		t.Fatalf("read=%d write=%d: %v", reads, writes, err)
	}
	want := make([]byte, size)
	want[layout[0].Size-1], want[size-1] = 1, 2
	if hash, _, err := diskhash.Build(t.Context(), bytes.NewReader(want), layout, nil, nil, io.Discard); err != nil || before != hash {
		t.Fatalf("forward digest %q, want %q: %v", before, hash, err)
	}
	for i, d := range layout {
		if _, err := primary[i].file.WriteAt([]byte{0}, d.Size-1); err != nil {
			t.Fatal(err)
		}
	}
	after, err := haCopyVerified(t.Context(), layout, primary, local)
	if err != nil || before == after {
		t.Fatalf("reverse digest %q: %v", after, err)
	}
	if got, err := haCopyVerified(t.Context(), layout, local, nil); err != nil || got != after {
		t.Fatalf("local digest %q: %v", got, err)
	}
}

func TestHACopyRechecksBackingBeforeIO(t *testing.T) {
	d := testDRBD(t, 0)
	root := t.TempDir()
	if err := os.Mkdir(root+"/dm", 0700); err != nil {
		t.Fatal(err)
	}
	setBacking := func(lv haLV) {
		id := "LVM-" + strings.Repeat("a", 32) + strings.ReplaceAll(lv.UUID, "-", "")
		if err := os.WriteFile(root+"/dm/uuid", []byte(id+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	layout := []diskhash.Disk{{Role: "root", Size: 512, Span: 512}, {Role: "data", Size: 512, Span: 512}}
	for _, reverse := range []bool{false, true} {
		setBacking(d.lvs[1])
		synced := func(context.Context) error { return d.lvs[1].checkUUID(root) }
		if err := synced(t.Context()); err != nil {
			t.Fatal(err)
		}
		local, primary := haCopyFiles(t, layout, "local"), haCopyFiles(t, layout, "primary")
		setBacking(d.lvs[0]) // Same minor and size, different slave on the last volume.
		ctx := transfer.WithGrant(t.Context(), func(context.Context, transfer.Request) error {
			t.Fatal("transfer started before checking the entire pinned set")
			return nil
		}, "ha")
		var begin func() error
		if reverse {
			begin = func() error { t.Fatal("intent before backing check"); return nil }
		}
		digest, err := haCopyPinned(ctx, layout, local, primary, synced, begin)
		if digest != "" || err == nil || !strings.Contains(err.Error(), "UUID changed") {
			t.Fatalf("reverse=%v digest=%q err=%v", reverse, digest, err)
		}
	}
}

func TestHACopyRestoreIntent(t *testing.T) {
	layout := []diskhash.Disk{{Role: "root", Size: 512, Span: 512}}
	primary, local := haCopyFiles(t, layout, "primary"), haCopyFiles(t, layout, "local")
	journalErr := errors.New("journal sync failed")
	for _, failure := range []error{journalErr, nil} {
		started := false
		ctx := transfer.WithGrant(t.Context(), func(context.Context, transfer.Request) error {
			if !started || failure != nil {
				t.Fatal("I/O without durable restore intent")
			}
			return nil
		}, "ha")
		_, err := haCopyPinned(ctx, layout, local, primary, func(context.Context) error { return nil }, func() error {
			started = true
			return failure
		})
		if !started || !errors.Is(err, failure) {
			t.Fatal(started, err)
		}
	}
}

func TestHACopyPartialAndReadback(t *testing.T) {
	layout := []diskhash.Disk{{Role: "root", Size: 512, Span: 512}, {Role: "data", Size: 512, Span: 512}}
	primary, local := haCopyFiles(t, layout, "primary"), haCopyFiles(t, layout, "local")
	if _, err := primary[0].file.WriteAt([]byte{1}, 0); err != nil {
		t.Fatal(err)
	}
	for _, partial := range []bool{true, false} {
		writes := 0
		ctx := transfer.WithGrant(t.Context(), func(_ context.Context, r transfer.Request) error {
			if r.Direction == transfer.Write {
				writes++
				if writes == 2 {
					if partial {
						return context.Canceled
					}
					// Corrupt the already written root before the readback pass.
					_, err := local[0].file.WriteAt([]byte{0}, 0)
					return err
				}
			}
			return nil
		}, "ha")
		digest, err := haCopyVerified(ctx, layout, primary, local)
		if digest != "" || err == nil || partial != errors.Is(err, context.Canceled) || writes != 2 {
			t.Fatalf("partial=%v digest=%q writes=%d err=%v", partial, digest, writes, err)
		}
		var b [1]byte
		if _, err := primary[0].file.ReadAt(b[:], 0); err != nil || b[0] != 1 {
			t.Fatalf("primary changed: %v", err)
		}
	}
}
