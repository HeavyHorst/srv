//go:build srv_qemu_lifecycle && linux

package provision

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
	"srv/internal/diskhash"
	"srv/internal/model"
	"srv/internal/offsite"
	"srv/internal/storage"
	"srv/internal/vmrunner"
)

func initializedOffsite(t *testing.T, dir string) (*offsite.Store, offsite.Config) {
	t.Helper()
	cfg := offsite.Config{Directory: dir}
	s, err := offsite.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	cfg.StoreID, err = s.Initialize(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	s, err = offsite.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return s, cfg
}

// SRV_QEMU_IMAGE_COW=1 runs only this case. Keep the stores in the initramfs
// so their retained generations don't contribute to Btrfs data usage.
func testImageCoW(t *testing.T, p *Provisioner, vm model.Instance) {
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	size := vm.RootFSSizeBytes
	f, err := os.OpenFile(vm.RootFSPath, os.O_WRONLY|os.O_TRUNC, 0)
	must(err)
	paths, err := filepath.Glob("/sys/fs/btrfs/*/allocation/data/bytes_used")
	must(err)
	if len(paths) != 1 {
		t.Fatalf("expected one Btrfs data counter, got %v", paths)
	}
	measure := func(stage string, generation, refs int) int64 {
		t.Helper()
		// Commit deletions to wake the cleaner, wait for dropped trees, then
		// commit delayed refs before reading the single-profile data counter.
		must(exec.Command("btrfs", "filesystem", "sync", "/disk").Run())
		must(exec.Command("btrfs", "subvolume", "sync", "/disk").Run())
		must(exec.Command("btrfs", "filesystem", "sync", "/disk").Run())
		out, err := exec.Command("btrfs", "subvolume", "list", "-r", "/disk").Output()
		must(err)
		if got := bytes.Count(out, []byte("\n")); got != refs {
			t.Fatalf("%s: got %d read-only references, want %d", stage, got, refs)
		}
		b, err := os.ReadFile(paths[0])
		must(err)
		var used int64
		_, err = fmt.Sscan(string(b), &used)
		must(err)
		fmt.Printf("OFFSITE-COW stage=%s generation=%d refs=%d data_bytes=%d\n", stage, generation, refs, used)
		return used
	}
	before := measure("empty", 0, 0)
	a, ca := initializedOffsite(t, "/store-a")
	b, cb := initializedOffsite(t, "/store-b")
	// Six captures of A alone, then alternate B and A for six more. Every
	// overwrite changes the entire origin; neither store can reuse old bytes.
	const schedule = "AAAAAABABABA"
	seen := map[rune]bool{}
	for gen, target := range schedule {
		data := bytes.Repeat([]byte{byte(gen + 1)}, int(size))
		_, err := f.WriteAt(data, 0)
		must(err)
		must(f.Sync())
		measure("written", gen+1, len(seen))
		s, c := a, ca
		if target == 'B' {
			s, c = b, cb
		}
		info, err := p.CreateOffsite(ctx, vm, nil, s, c.StoreID, c.CaptureOptions())
		must(err)
		if info.SizeBytes != size || info.SourceBytes != size || (info.Fallback == "") != seen[target] {
			t.Fatalf("generation %d: unexpected capture %+v", gen+1, info)
		}
		seen[target] = true
		measure(string(target), gen+1, len(seen))
		must(s.Restore(ctx, info.ID, func(meta json.RawMessage, load func(string, int64, io.Writer) error) error {
			if err := ValidateOffsite(meta); err != nil {
				return err
			}
			h := sha256.New()
			if err := load("rootfs", size, h); err != nil {
				return err
			}
			want := sha256.Sum256(data)
			if !bytes.Equal(h.Sum(nil), want[:]) {
				return fmt.Errorf("generation %d: restored bytes differ", gen+1)
			}
			return nil
		}))
	}
	must(f.Close())
	_, err = p.Delete(ctx, vm.Name)
	must(err)
	if growth := measure("deleted", len(schedule), 0) - before; growth >= size {
		t.Fatalf("image-sized allocation after deletion: %d bytes", growth)
	}
}

func testImageOffsite(t *testing.T, p *Provisioner, vm model.Instance) {
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	s, cfg := initializedOffsite(t, "/disk/image-store")
	readonly := func() int {
		out, err := exec.Command("btrfs", "subvolume", "list", "-r", "/disk").Output()
		must(err)
		return bytes.Count(out, []byte("\n"))
	}
	before := readonly()
	size := vm.RootFSSizeBytes
	// This stopped root is disposable. Use sparse regions separated by whole
	// check blocks, so a 4 KiB change cannot hide a full-image reread.
	f, err := os.OpenFile(vm.RootFSPath, os.O_RDWR, 0)
	must(err)
	must(f.Truncate(0))
	must(f.Truncate(size))
	write := func(at int64, b byte) {
		_, err := f.WriteAt(bytes.Repeat([]byte{b}, 4096), at)
		must(err)
	}
	const block = diskhash.BlockSize
	write(block, 1)
	verify := func(id, digest string) {
		t.Helper()
		must(s.Restore(ctx, id, func(meta json.RawMessage, load func(string, int64, io.Writer) error) error {
			if err := ValidateOffsite(meta); err != nil {
				return err
			}
			h := sha256.New()
			if err := load("rootfs", size, h); err != nil {
				return err
			}
			if fmt.Sprintf("%x", h.Sum(nil)) != digest {
				return fmt.Errorf("%s: restored root differs from full origin read", id)
			}
			return nil
		}))
	}
	var last offsite.Info
	var digest string
	capture := func(stage string, want int64) {
		t.Helper()
		must(f.Sync())
		digest, err = diskDigest(ctx, vm.RootFSPath)
		must(err)
		opts := cfg.CaptureOptions()
		last, err = p.CreateOffsite(ctx, vm, nil, s, cfg.StoreID, opts)
		must(err)
		// On regrowth Btrfs can report the entire trailing hole from the
		// preceding extent. Its partially occupied check block is not sparse.
		readOK := last.SourceBytes == want || stage == "regrow" && last.SourceBytes == 2*block
		if last.SeriesID != vm.ID || last.SizeBytes != size || !readOK ||
			(opts.ImageMode == "delta" && want == size) != (last.Fallback != "") || want == 0 && last.UploadedBytes != 0 {
			t.Fatalf("%s: expected %d source bytes: %+v", stage, want, last)
		}
		indexed, err := s.Has(ctx, "indexes/"+last.ID+"/rootfs.caibx")
		must(err)
		if !indexed {
			t.Fatalf("%s: unexpected index presence %t", stage, indexed)
		}
		verify(last.ID, digest)
		fmt.Printf("OFFSITE-IMAGE stage=%s mode=%s source_bytes=%d uploaded_bytes=%d\n", stage, opts.ImageMode, last.SourceBytes, last.UploadedBytes)
	}
	capture("baseline", size)
	cycles := 1
	if os.Getenv("SRV_QEMU_IMAGE_100") == "1" {
		cycles = 17 // 102 mutations plus 17 no-ops.
	}
	for i := range cycles {
		capture("unchanged", 0)
		off := int64(i * 4096)
		write(block+off, byte(i+2))
		capture("write", block)
		must(unix.IoctlFileCloneRange(int(f.Fd()), &unix.FileCloneRange{
			Src_fd: int64(f.Fd()), Src_offset: uint64(block + off), Src_length: 4096, Dest_offset: uint64(3*block + off),
		}))
		capture("clone", block)
		must(unix.Fallocate(int(f.Fd()), unix.FALLOC_FL_PUNCH_HOLE|unix.FALLOC_FL_KEEP_SIZE, block+off, 4096))
		capture("hole", block)
		write(3*block+off, 0)
		capture("zero", block)
		write(5*block+off, byte(i+3))
		write(size-4096, byte(i+4))
		capture("scatter", 2*block)
		must(f.Truncate(size - 4096))
		must(f.Truncate(size))
		capture("regrow", block)
	}
	if got := readonly() - before; got != 1 {
		t.Fatalf("expected one confirmed image reference, got %d", got)
	}
	cfg.ImageMode = "full"
	capture("rollback", size)
	cfg.ImageMode = ""
	capture("restart", size)
	capture("resumed", 0)
	must(f.Close())
	_, err = p.Delete(ctx, vm.Name)
	must(err)
	if readonly() != before {
		t.Fatal("deleting VM leaked an image reference")
	}
	verify(last.ID, digest)
	fmt.Printf("OFFSITE-IMAGE verified=%d cleaned\n", 7*cycles)
}

func testThinOffsite(t *testing.T, p *Provisioner, vm model.Instance, size int64) {
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	// Request a blank image through the real runner. Formatting a 100 GiB
	// filesystem could exhaust the 448 MiB pool before the first capture.
	root, err := p.volumesDir(vm.Name)
	must(err)
	must(p.createVolume(ctx, filepath.Join(root, "data"), vmrunner.BlockRequest{
		Name: vm.Name, ID: "data", Action: "create", Storage: "thin", SizeBytes: size, Image: true, FS: "unknown",
	}, ""))
	volumes, err := p.ListVolumes(vm.Name)
	must(err)
	if len(volumes) != 1 || volumes[0].SizeBytes != size || vm.State != model.StateStopped {
		t.Fatal("expected a stopped VM and one thin volume", vm.State, volumes)
	}
	device := "/dev/vg/srv-" + volumes[0].Block.Token
	s, cfg := initializedOffsite(t, "/disk/offsite")
	total := vm.RootFSSizeBytes + size
	capture := func(stage string, want int64) {
		t.Helper()
		stop := sampleOffsiteSpace(t)
		started := time.Now()
		info, err := p.CreateOffsite(ctx, vm, nil, s, cfg.StoreID, cfg.CaptureOptions())
		elapsed := time.Since(started)
		temp := stop()
		must(err)
		if info.SeriesID != vm.ID || info.SizeBytes != total || info.SourceBytes != want || (stage == "full") != (info.Fallback != "") {
			t.Fatalf("%s: want %d source bytes, got %+v", stage, want, info)
		}
		if (stage == "unchanged" || stage == "discard") && info.UploadedBytes != 0 {
			t.Fatalf("%s: uploaded %d bytes of already stored content", stage, info.UploadedBytes)
		}

		// The guest remains stopped. Hash each origin directly, bypassing the
		// runner, its range plan and the store's check indexes. Never stage a
		// restore image, even on the small host.
		started = time.Now()
		rootHash, err := diskDigest(ctx, "/dev/vg/srv-"+vm.RootFSBinding.Token)
		must(err)
		dataHash, err := diskDigest(ctx, device)
		must(err)
		compare := time.Since(started)
		started = time.Now()
		must(s.Restore(ctx, info.ID, func(meta json.RawMessage, load func(string, int64, io.Writer) error) error {
			if err := ValidateOffsite(meta); err != nil {
				return err
			}
			check := func(key string, n int64, expected string) error {
				h := sha256.New()
				if err := load(key, n, h); err != nil {
					return err
				}
				if fmt.Sprintf("%x", h.Sum(nil)) != expected {
					return fmt.Errorf("%s: restored %s differs from full LV read", stage, key)
				}
				return nil
			}
			if err := check("rootfs", vm.RootFSSizeBytes, rootHash); err != nil {
				return err
			}
			return check("volume-data", size, dataHash)
		}))
		fmt.Printf("OFFSITE-THIN stage=%s thin_bytes=%d source_bytes=%d uploaded_bytes=%d sampled_temp_bytes=%d capture_ms=%d full_read_bytes=%d full_read_ms=%d restore_verify_bytes=%d restore_verify_ms=%d fallback=%q\n",
			stage, size, info.SourceBytes, info.UploadedBytes, temp, elapsed.Milliseconds(), total, compare.Milliseconds(), total, time.Since(started).Milliseconds(), info.Fallback)
	}

	// Keep an unchanged marker, overwrite one, and hit the same check block
	// twice as well as the last sector of the LV.
	const block = diskhash.BlockSize
	write := func(offsets ...int64) {
		t.Helper()
		f, err := os.OpenFile(device, os.O_RDWR|unix.O_EXCL, 0)
		must(err)
		for i, off := range offsets {
			_, err := f.WriteAt(bytes.Repeat([]byte{byte(1 + i + len(offsets))}, 4096), off)
			must(err)
		}
		must(f.Sync())
		must(f.Close())
	}
	write(block, size/4)
	capture("full", total)
	capture("unchanged", 0)
	write(block, block+1<<20, size/2, size-4096)
	capture("scatter", 3*block)
	f, err := os.OpenFile(device, os.O_RDWR|unix.O_EXCL, 0)
	must(err)
	for _, off := range []int64{block, size - block} {
		discard := [2]uint64{uint64(off), block}
		if _, _, errno := unix.Syscall(unix.SYS_IOCTL, f.Fd(), unix.BLKDISCARD, uintptr(unsafe.Pointer(&discard))); errno != 0 {
			t.Fatal(errno)
		}
		buf := make([]byte, block)
		_, err := f.ReadAt(buf, off)
		must(err)
		if !bytes.Equal(buf, make([]byte, block)) {
			t.Fatal("discard left nonzero bytes at", off)
		}
	}
	must(f.Close())
	capture("discard", 2*block)
}

// Measure transient Btrfs growth above both endpoints so retained store
// objects aren't counted as scratch. Shorter spikes can escape sampling.
func sampleOffsiteSpace(t *testing.T) func() int64 {
	free := func() int64 {
		n, err := storage.AvailableDiskSpace("/disk")
		if err != nil {
			t.Error(err)
		}
		return n
	}
	before := free()
	done := make(chan struct{})
	result := make(chan int64)
	go func() {
		tick := time.NewTicker(20 * time.Millisecond)
		defer tick.Stop()
		low := before
		for {
			select {
			case <-tick.C:
				low = min(low, free())
			case <-done:
				result <- max(0, min(before, free())-low)
				return
			}
		}
	}()
	return func() int64 {
		close(done)
		return <-result
	}
}
