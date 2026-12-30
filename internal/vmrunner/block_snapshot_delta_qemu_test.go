//go:build linux

package vmrunner

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"unsafe"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"
)

func TestQEMUMigrationSnapshots(t *testing.T) {
	cmdline, err := os.ReadFile("/proc/cmdline")
	if err != nil || !strings.Contains(string(cmdline), "srv.mode=life-volumes") {
		t.Skip("requires disposable volume host")
	}
	if serial, err := os.ReadFile("/sys/block/vdc/serial"); err != nil || strings.TrimSpace(string(serial)) != "srv-test-pv" {
		t.Fatal("missing disposable PV")
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.WriteFile(blockConfig, []byte(`{"pools":{"thin":"vg/pool","fast":"vg"}}`), 0600))
	defer os.Remove(blockConfig)
	must(os.Mkdir(blockDir, 0700))
	defer os.RemoveAll(blockDir)
	ctx := t.Context()
	for _, pool := range []string{"thin", "fast"} {
		create := BlockRequest{Action: "create", Name: "migration", ID: "db", Storage: pool, OperationID: uuid.NewString(), Image: true, FS: "unknown", SizeBytes: 32 << 20}
		b, _, err := blockLocked(ctx, create)
		must(err)
		q := BlockRequest{Action: "snapshot", Name: create.Name, ID: create.ID, Block: b}
		_, claims, err := readBlockState()
		must(err)
		origin := claims[b.Token]
		write := func(n int) {
			f, err := origin.open(ctx, true)
			must(err)
			_, err = f.Write(bytes.Repeat([]byte{42}, n))
			must(err)
			must(f.Sync())
			must(f.Close())
		}
		gen := uuid.NewString()
		if pool == "thin" {
			write(2 << 20)
			pack, err := os.CreateTemp("/disk", "migration-")
			must(err)
			must(pack.Truncate(b.SizeBytes))
			var buf migrationBuffers
			var stat MigrationDiskStat
			apply := func(src io.ReaderAt, off, n int64) error {
				return buf.updateMigrationRange(ctx, pack, 0, MigrationPart{Block: b, Size: b.SizeBytes}, &stat, src, off, n)
			}
			_, err = copyMigrationLV(ctx, q, gen, "", true, apply)
			must(err)
			// The stopped HA round must reject both a substituted live
			// parent and an origin that no longer matches its pinned ID.
			_, current, err := readBlockState()
			must(err)
			origin = current[b.Token]
			var parent backupRef
			for _, ref := range origin.MigrationRefs {
				if ref.Generation == gen {
					parent = ref
				}
			}
			if parent.ThinID == 0 {
				t.Fatal("missing thin parent")
			}
			d := &backupDisk{request: q, parent: gen}
			wrong := parent
			wrong.ThinID++
			if err := d.pinFinalLV(ctx, origin, wrong); err == nil || !strings.Contains(err.Error(), "HA final thin parent changed") {
				t.Fatal("accepted changed parent", err)
			}
			must(d.file.Close())
			must(d.pinFinalLV(ctx, origin, parent))
			r := haRoundSources{stopped: true, lvs: []*backupDisk{d}, files: []haCopyFile{{file: d.file}}}
			d.ref.ThinID++
			if err := r.finish(ctx, nil, haRoundProof{}); err == nil || !strings.Contains(err.Error(), "HA final origin changed") {
				t.Fatal("accepted changed origin", err)
			}
			must(closeHACopyFiles(r.files))
			f, err := origin.open(ctx, true)
			must(err)
			discard := [2]uint64{1 << 20, 1 << 20}
			if _, _, errno := unix.Syscall(unix.SYS_IOCTL, f.Fd(), unix.BLKDISCARD, uintptr(unsafe.Pointer(&discard))); errno != 0 {
				t.Fatal(errno)
			}
			must(f.Close())
			next := uuid.NewString()
			method, err := copyMigrationLV(ctx, q, next, gen, false, apply)
			must(err)
			got := make([]byte, 2<<20)
			_, err = pack.ReadAt(got, 0)
			must(err)
			if method != "thin-delta" || !bytes.Equal(got[:1<<20], bytes.Repeat([]byte{42}, 1<<20)) || !bytes.Equal(got[1<<20:], make([]byte, 1<<20)) {
				t.Fatal("discard did not clear the previous generation", method)
			}
			must(pack.Close())
			must(os.Remove(pack.Name()))
			must(releaseMigrationLVs(ctx, q.Name, next))
		} else {
			// Invalidate the 8 MiB COW after the reader has finished. The
			// final health check must still prevent acknowledgement.
			_, err = copyMigrationLV(ctx, q, gen, "", true, func(src io.ReaderAt, off, n int64) error {
				_, err := io.CopyN(io.Discard, io.NewSectionReader(src, off, n), n)
				must(err)
				write(16 << 20)
				return nil
			})
			if err == nil || !strings.Contains(err.Error(), "LVM snapshot") {
				t.Fatal("expected invalidated thick snapshot", err)
			}
			// A final read requires the exclusive, verified origin. An open
			// device must fail rather than falling back to a new snapshot.
			busy, err := origin.open(ctx, false)
			must(err)
			next := uuid.NewString()
			read := func(src io.ReaderAt, off, n int64) error {
				if src.(*os.File).Name() != "/dev/"+origin.lv() || off != 0 || n != b.SizeBytes {
					t.Fatal("expected entire idle origin")
				}
				var first [1]byte
				_, err := src.ReadAt(first[:], 0)
				if err != nil || first[0] != 42 {
					t.Fatal("missing final write", err)
				}
				return nil
			}
			if _, err := copyMigrationLV(ctx, q, next, gen, false, read); err == nil {
				t.Fatal("accepted busy thick origin")
			}
			must(busy.Close())
			method, err := copyMigrationLV(ctx, q, next, gen, false, read)
			must(err)
			if method != "thick-origin" {
				t.Fatal(method)
			}
		}
		for range 2 {
			must(releaseMigrationLVs(ctx, q.Name, gen))
		}
		q.Action = "release"
		_, _, err = blockLocked(ctx, q)
		must(err)
	}
}

// Run before the first reference exists, so the pool watcher cannot recover
// the journal before we inspect it. Only the crash point replaces thin_delta;
// the kernel reservation, registry lock and durable marker are real.
func TestQEMUReservationCrash(t *testing.T) {
	cmdline, err := os.ReadFile("/proc/cmdline")
	if err != nil || !strings.Contains(string(cmdline), "srv.mode=life-volumes") {
		t.Skip("requires disposable volume host")
	}
	serial, err := os.ReadFile("/sys/block/vdc/serial")
	if err != nil || strings.TrimSpace(string(serial)) != "srv-test-pv" {
		t.Fatal("missing disposable PV")
	}
	child := os.Getenv("SRV_RESERVATION_CUT") == "1"
	if child {
		dir := os.Getenv("SRV_CUT_DIR")
		cut := fmt.Sprintf("#!/bin/sh\nkill -KILL %d\n", os.Getpid())
		if err := os.WriteFile(dir+"/thin_delta", []byte(cut), 0700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	} else {
		cmd := exec.CommandContext(t.Context(), "/proc/self/exe", "-test.run=^TestQEMUReservationCrash$")
		cmd.Env = append(os.Environ(), "SRV_RESERVATION_CUT=1", "SRV_CUT_DIR="+t.TempDir())
		out, err := cmd.CombinedOutput()
		if cmd.ProcessState == nil || cmd.ProcessState.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
			t.Fatalf("missing crash at thin_delta: %v %s", err, out)
		}
	}
	err = withBlockRegistry(t.Context(), unix.LOCK_EX, true, func(ctx context.Context, policy blockPolicy, _ blockClaims) error {
		if policy.Pools["thin"] != "vg/pool" {
			return fmt.Errorf("unexpected test pool")
		}
		c := blockClaim{Target: "vg/pool"}
		if child {
			pool, err := c.backupPool(ctx)
			if err != nil {
				return err
			}
			_, _, err = pool.delta(ctx, blockDir, backupRef{}, backupRef{}, &backupProbe{})
			return fmt.Errorf("survived reservation: %v", err)
		}
		// Inspect the actual held root before the usual backupPool recovery.
		before, err := blockCommand(ctx, "dmsetup", "status", "--noflush", "vg-pool-tpool")
		fields := strings.Fields(before)
		if err != nil || len(fields) < 8 || fields[6] == "-" {
			return fmt.Errorf("missing held root: %s %v", before, err)
		}
		for range 2 {
			pool, err := c.backupPool(ctx)
			if err != nil {
				return err
			}
			if current, err := pool.reservation(ctx); err != nil || current.Root != "-" {
				return fmt.Errorf("reservation survived recovery: %+v %v", current, err)
			}
			if _, err := os.Stat(pool.reservationPath(blockDir)); !os.IsNotExist(err) {
				return fmt.Errorf("reservation marker survived recovery: %v", err)
			}
		}
		fmt.Printf("LV-RESERVATION recovered root=%s\n", fields[6])
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
