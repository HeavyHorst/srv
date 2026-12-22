package coldstore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"
	"srv/internal/diskhash"
	"srv/internal/storage"
	"srv/internal/transfer"
)

func TestIndexedObjectBoundary(t *testing.T) {
	o := testObject()
	o.Size = 64 << 10
	o.BlockHash = o.SHA256
	spec := IndexSpec{Binding: o.BlockHash, Mode: "incremental", Disks: []diskhash.Disk{{Role: "root", Size: 512, Span: o.Size}}}
	if spec.Validate(o) == nil || o.validate() == nil {
		t.Fatal("accepted two digests")
	}
	o.SHA256 = ""
	if err := spec.Validate(o); err != nil {
		t.Fatal(err)
	}
	if _, err := encodeRequest(request{Operation: "put", Object: o}); err == nil {
		t.Fatal("indexed object on ordinary protocol")
	}
	if err := Clone(t.Context(), "", o, ""); err == nil || !strings.Contains(err.Error(), "indexed migration") {
		t.Fatalf("ordinary clone: %v", err)
	}
	spec.Previous = uuid.NewString()
	if spec.Validate(o) == nil {
		t.Fatal("missing parent hash")
	}
	spec.ParentHash = o.BlockHash
	if err := spec.Validate(o); err != nil {
		t.Fatal(err)
	}
	p := indexProof{Spec: spec, Object: o, Verified: time.Now().Add(-time.Hour)}
	if p.fresh(time.Hour) == nil || p.fresh(2*time.Hour) != nil {
		t.Fatal("wrong expiration boundary")
	}
	p.Verified = time.Now().Add(time.Hour)
	if p.fresh(2*time.Hour) == nil {
		t.Fatal("future proof accepted")
	}
	spec.Binding = strings.Repeat("b", 64)
	if p.matches(o, spec) {
		t.Fatal("foreign binding accepted")
	}
	spec.Disks[0].Span++
	if spec.Validate(o) == nil {
		t.Fatal("invalid packing accepted")
	}
}

func TestIndexedMeterAndPin(t *testing.T) {
	var charged int
	ctx := transfer.WithGrant(t.Context(), func(_ context.Context, r transfer.Request) error {
		if r.Direction != transfer.Read || r.Priority != transfer.Backup {
			t.Fatalf("wrong charge: %+v", r)
		}
		charged += r.Bytes
		return nil
	}, "scan")
	m := meteredImage{transfer.WithPriority(ctx, transfer.Backup), bytes.NewReader([]byte("abcdef"))}
	var data [4]byte
	if _, err := m.ReadAt(data[:], 1); err != nil || string(data[:]) != "bcde" || charged != 4 {
		t.Fatalf("read %q charge %d: %v", data, charged, err)
	}
	if _, err := m.ReadAt(data[:], 5); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("short read: %v", err)
	}
	dir := t.TempDir()
	f, err := LockGeneration(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	wait, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
	defer cancel()
	if _, err := LockGeneration(wait, dir); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("generation not pinned: %v", err)
	}
}

func TestVerificationEpochRevocation(t *testing.T) {
	root, child, grandchild := t.TempDir(), t.TempDir(), t.TempDir()
	var base indexProof
	if err := base.startEpoch(root); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{child, grandchild} {
		if err := os.Link(base.epoch(root), base.epoch(dir)); err != nil {
			t.Fatal(err)
		}
	}
	p, q := base, base
	p.Depth, q.Depth = 1, 2
	if _, err := p.beginVerification(child); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(p.epoch(child)); err != nil {
		t.Fatal(err)
	}
	if q.checkEpoch(grandchild) == nil {
		t.Fatal("retired parent's poison lost")
	}
	if err := base.checkEpoch(root); err != nil {
		t.Fatalf("poison spread to ancestor: %v", err)
	}
	if err := base.startEpoch(root); err != nil {
		t.Fatal(err)
	}
	if q.checkEpoch(grandchild) == nil {
		t.Fatal("refresh of ancestor cleared poison")
	}
}

// Same opt-in two-filesystem setup as TestBtrfsTwoFilesystems.
func TestBtrfsIndexedMigration(t *testing.T) {
	source, remote := os.Getenv("COLDSTORE_TEST_SOURCE"), os.Getenv("COLDSTORE_TEST_REMOTE")
	if source == "" || remote == "" {
		t.Skip("requires two disposable btrfs filesystems")
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	local, err := os.MkdirTemp(source, "indexed-")
	must(err)
	defer cleanup(local)
	root, err := os.MkdirTemp(remote, "indexed-")
	must(err)
	defer cleanup(root)
	ctx := t.Context()
	const size = 2 * diskhash.BlockSize
	spec := IndexSpec{Binding: strings.Repeat("a", 64), Mode: "shadow", Disks: []diskhash.Disk{{Role: "root", Size: size, Span: size}}}
	var parent, parentDisk string
	var sourceTime, targetTime time.Time
	rng := rand.New(rand.NewPCG(56, 100))
	const rounds = 100
	for i := range rounds + 1 {
		dir := filepath.Join(local, uuid.NewString())
		must(os.Mkdir(dir, 0700))
		disk := filepath.Join(dir, "disk")
		if i == 0 {
			must(storage.CreateSubvolume(ctx, disk))
		} else {
			must(storage.SnapshotSubvolume(ctx, parentDisk, disk, false))
		}
		f, err := os.OpenFile(filepath.Join(disk, "rootfs.img"), os.O_CREATE|os.O_RDWR, 0600)
		must(err)
		must(f.Truncate(size))
		// Protocol v1 can emit an entire surrounding hole as zero writes.
		// Bound each random region with data so a discard stays in its block.
		if i == 0 {
			for _, base := range []int64{0, diskhash.BlockSize} {
				for _, guard := range []int64{0, 17 * 4096} {
					_, err = f.WriteAt([]byte{42}, base+guard)
					must(err)
				}
			}
		}
		off := int64((1+rng.IntN(16))*4096 + i%2*diskhash.BlockSize)
		if i > 1 && i%4 == 0 {
			must(unix.Fallocate(int(f.Fd()), unix.FALLOC_FL_KEEP_SIZE|unix.FALLOC_FL_PUNCH_HOLE, off, 4096))
		} else {
			_, err = f.WriteAt([]byte{byte(i + 1)}, off)
			must(err)
		}
		must(f.Sync())
		must(f.Close())
		_, err = storage.Command(ctx, "property", "set", "-ts", disk, "ro", "true")
		must(err)
		id, err := storage.InspectSubvolume(ctx, disk)
		must(err)
		o := Object{ID: filepath.Base(dir), UUID: id.UUID, Size: size}
		if i == 1 {
			if _, err := BuildIndex(ctx, dir, o, spec, parent, nil, time.Hour); err == nil {
				t.Fatal("shadow missed omitted change")
			}
		}
		o, err = BuildIndex(ctx, dir, o, spec, parent, []diskhash.Range{{Offset: off, Length: 4096}}, time.Hour)
		must(err)
		var stream bytes.Buffer
		send := o
		send.Parent = spec.Previous
		must(Send(ctx, send, disk, parentDisk, &stream))
		receiveCtx := ctx
		if i <= 1 { // exercise real v1 full and incremental command sequences
			n, err := diskhash.Size(spec.Disks)
			must(err)
			receiveCtx, err = WithReceiveBudget(ctx, root, o.Size, 2*n)
			must(err)
		}
		must(ReceiveIndexed(receiveCtx, root, o, &stream, spec, time.Hour))
		target := filepath.Join(root, "objects", o.ID)
		st, err := IndexTime(dir)
		must(err)
		tt, err := IndexTime(target)
		must(err)
		if i == 0 {
			parent, parentDisk, sourceTime, targetTime = dir, disk, st, tt
			spec.Previous, spec.ParentHash = o.ID, o.BlockHash
			continue
		}
		if !st.Equal(sourceTime) || !tt.Equal(targetTime) {
			t.Fatal("incremental round reset age")
		}
		if i == rounds {
			testDiscardIndexedParent(t, root, spec.Previous)
		}
		must(Remove(ctx, root, spec.Previous))
		must(ReceiveIndexed(ctx, root, o, strings.NewReader("retry"), spec, time.Hour))
		for _, path := range []string{dir, target} {
			proof, err := readProof(path)
			must(err)
			if proof.ReadBytes > diskhash.BlockSize || proof.ShadowBytes != size {
				t.Fatalf("generation %d: %+v", i, IndexMetrics(path))
			}
		}
		if i%20 == 0 {
			// The QEMU console matches progress markers at the start of a line.
			fmt.Printf("indexed generation %d: %+v\n", i, IndexMetrics(target))
		}
		if i < rounds {
			cleanup(parent)
			parent, parentDisk = dir, disk
			spec.Previous, spec.ParentHash = o.ID, o.BlockHash
			continue
		}
		testParentRefresh(t, parent, dir)
		must(CloneIndexed(ctx, root, o, filepath.Join(root, "import"), spec, time.Hour))
		testFutureProof(t, target, o, spec)
		must(RefreshIndex(ctx, target, o, spec))
		updated, err := IndexTime(target)
		must(err)
		if !updated.After(tt) {
			t.Fatal("refresh did not advance proof")
		}
		must(os.Truncate(filepath.Join(target, "index", "hashes"), 1))
		if RefreshIndex(ctx, target, o, spec) == nil {
			t.Fatal("damaged index accepted")
		}
		if _, err := IndexTime(target); err == nil {
			t.Fatal("failed verification did not poison proof")
		}
		must(Remove(ctx, root, o.ID))
	}
}
