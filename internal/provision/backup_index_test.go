package provision

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"
	"srv/internal/diskhash"
	"srv/internal/transfer"
)

func TestBackupIndexSparseReadback(t *testing.T) {
	const block = diskhash.BlockSize
	const size = 6*block + 512
	dir := t.TempDir()
	d := backupDisk{Disk: diskhash.Disk{Role: "root", Size: size, Span: size}, image: "root.img"}
	f, err := os.Create(filepath.Join(dir, d.image))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := f.Truncate(size); err != nil {
		t.Fatal(err)
	}
	// The two middle blocks have only one nonzero byte each. Neither
	// may be mistaken for a hole. The short tail must use its own hash.
	if _, err := f.WriteAt([]byte{7, 9}, 3*block-1); err != nil {
		t.Fatal(err)
	}
	if err := f.Sync(); err != nil {
		t.Fatal(err)
	}
	var fs unix.Statfs_t
	if err := unix.Fstatfs(int(f.Fd()), &fs); err != nil {
		t.Fatal(err)
	}
	data, seekErr := f.Seek(0, unix.SEEK_DATA)
	if fs.Type == unix.BTRFS_SUPER_MAGIC {
		if seekErr != nil || data < 2*block || data >= 3*block {
			t.Fatalf("Btrfs SEEK_DATA(0) = %d, %v; want first data in block 2", data, seekErr)
		}
		if next, err := f.Seek(4*block, unix.SEEK_DATA); !errors.Is(err, unix.ENXIO) {
			t.Fatalf("Btrfs SEEK_DATA after middle blocks = %d, %v; want ENXIO", next, err)
		}
	}
	read := 0
	ctx := transfer.WithGrant(t.Context(), func(_ context.Context, r transfer.Request) error {
		read += r.Bytes
		return nil
	}, "")
	var index bytes.Buffer
	got, err := d.hash(ctx, dir, nil, &index)
	if err != nil {
		t.Fatal(err)
	}
	if fs.Type == unix.BTRFS_SUPER_MAGIC && read != 2*block+512 {
		t.Fatalf("Btrfs index read %d bytes, want %d", read, 2*block+512)
	}
	if seekErr == nil && data >= 2*block && read > size-2*block {
		t.Fatalf("read leading holes: %d bytes", read)
	}
	t.Logf("index read %d of %d bytes", read, size)
	read = 0
	want, err := d.hash(ctx, dir, nil, nil)
	if err != nil || got != want || read != size {
		t.Fatalf("index %s, full verification %s (%d bytes): %v", got, want, read, err)
	}
}

func TestBackupIndexIndependentDelta(t *testing.T) {
	p, dir := volumeBackupFixture(t)
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	const block = diskhash.BlockSize
	const rel = "volumes/db/data.img"
	original := bytes.Repeat([]byte{'a'}, 2*block+512)
	must(os.MkdirAll(filepath.Dir(filepath.Join(dir, rel)), 0770))
	must(os.WriteFile(filepath.Join(dir, rel), original, 0600))
	first, err := p.CreateBackup(ctx, "demo")
	must(err)
	parent, base, err := p.readBackupManifest("demo", first.ID)
	must(err)
	at := time.Now().UTC().Add(-time.Hour)
	must(parent.recordVerification(base, at, ""))
	epoch := uuid.NewString()
	must(publishBackupEpoch(base, epoch))
	d := parent.backupDisks()[1]
	must(d.checkIndex(base))
	delta := &backupDelta{disk: d, base: base, epoch: epoch, verified: parent.lastFullVerification(base), maxAge: 168 * time.Hour}

	// Substitute a byte-identical copy for the Btrfs reflink. Exercise both
	// explicit discards and compare-mode writes, including the short tail.
	child := parent
	child.ID, child.Generation = "next", uuid.NewString()
	child.Trees, child.Index = make(map[string]string), nil
	child.deltas = map[string]*backupDelta{d.ID: delta}
	next, err := p.backupDir("demo", child.ID)
	must(err)
	writeVolumeFixture(t, next, child.Files.RootFS, "R")
	must(os.MkdirAll(filepath.Dir(filepath.Join(next, rel)), 0770))
	f, err := os.Create(filepath.Join(next, rel))
	must(err)
	_, err = f.Write(original)
	must(err)
	buf, old := make([]byte, 512), make([]byte, 512)
	must(applyLVRange(ctx, f, delta, 0, 512, nil, buf, old))
	must(applyLVRange(ctx, f, delta, block, 512, bytes.NewReader(original[:512]), buf, old))
	must(applyLVRange(ctx, f, delta, 2*block, 512, bytes.NewReader(bytes.Repeat([]byte{'x'}, 512)), buf, old))
	must(f.Close())
	var read int
	meter := transfer.WithGrant(ctx, func(_ context.Context, r transfer.Request) error {
		if r.Direction != transfer.Read || r.Pool != "" {
			t.Fatalf("unexpected index I/O: %+v", r)
		}
		read += r.Bytes
		return nil
	}, "")
	must(child.buildBackupIndex(meter, next))
	if read != 512+block+512 || !child.lastFullVerification(next).Equal(at) {
		t.Fatalf("incremental read=%d, inherited time=%s", read, child.lastFullVerification(next))
	}
	if child.checkParentAge(at.Add(168*time.Hour)) == nil || child.checkParentAge(at.Add(-time.Second)) == nil || child.checkParentAge(time.Now()) != nil {
		t.Fatal("invalid verification deadline")
	}
	payload, err := json.Marshal(child)
	must(err)
	must(os.WriteFile(filepath.Join(next, backupManifestName), payload, 0600))
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if p.VerifyBackup(cancelled, "demo", child.ID) == nil || !child.lastFullVerification(next).Equal(at) {
		t.Fatal("cancelled scan changed the receipt")
	}
	read = 0
	must(p.VerifyBackup(transfer.WithGrant(ctx, func(_ context.Context, r transfer.Request) error {
		if r.Priority != transfer.Backup || r.Direction != transfer.Read {
			t.Fatalf("unexpected manual verification I/O: %+v", r)
		}
		read += r.Bytes
		return nil
	}, ""), "demo", child.ID))
	if read != len(original)+512 {
		t.Fatalf("manual verification read %d bytes", read)
	}
	if !child.lastFullVerification(next).After(at) || !parent.lastFullVerification(base).Equal(at) {
		t.Fatal("verification did not update exactly the scanned backup")
	}
	// A failed parent scan expires dependent, not independently verified,
	// receipts. No repair or rewrite of the expected hashes takes place.
	writeVolumeFixture(t, base, parent.Files.RootFS, "X")
	if p.VerifyBackup(ctx, "demo", first.ID) == nil || child.lastFullVerification(next).IsZero() {
		t.Fatal("failed parent scan revoked a fully verified child")
	}
	if child.checkParentAge(time.Now()) == nil {
		t.Fatal("in-flight capture still trusted a revoked epoch")
	}
	_, err = p.DeleteBackup(ctx, "demo", first.ID)
	must(err)
	_, _, err = p.RestoreBackup(ctx, "demo", child.ID)
	must(err)
	got, err := os.ReadFile(filepath.Join(dir, rel))
	must(err)
	clear(original[:512])
	copy(original[2*block:], bytes.Repeat([]byte{'x'}, 512))
	if !bytes.Equal(got, original) {
		t.Fatal("independent restore differs from expected image")
	}

	// Even an immediately preceding successful scan must not let restore
	// skip a corrupt block that was inherited without a payload read.
	f, err = os.OpenFile(filepath.Join(next, rel), os.O_WRONLY, 0)
	must(err)
	_, err = f.WriteAt([]byte("!"), block)
	must(err)
	must(f.Close())
	writeVolumeFixture(t, dir, "disk/rootfs.img", "L")
	if _, _, err := p.RestoreBackup(ctx, "demo", child.ID); err == nil || !strings.Contains(err.Error(), "hash mismatch") {
		t.Fatalf("restore accepted corrupt inherited block: %v", err)
	}
	checkVolumeFixture(t, dir, "disk/rootfs.img", "L")
	if p.VerifyBackup(ctx, "demo", child.ID) == nil || !child.lastFullVerification(next).IsZero() {
		t.Fatal("corrupt backup retained a usable receipt")
	}
}

func TestBackupIndexEpochRevocation(t *testing.T) {
	for _, failure := range []string{"mismatch", "clock-rollback", "interrupted"} {
		t.Run(failure, func(t *testing.T) {
			p, dir := volumeBackupFixture(t)
			ctx := t.Context()
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			first, err := p.CreateBackup(ctx, "demo")
			must(err)
			parent, base, err := p.readBackupManifest("demo", first.ID)
			must(err)
			must(p.VerifyBackup(ctx, "demo", first.ID))
			t1 := parent.lastFullVerification(base)
			if !t1.After(parent.Index.Initial) {
				t.Fatal("expected a new full verification before inheritance")
			}

			// B inherits T1, not A's original creation proof. Model rollback
			// by giving B an ID and creation time earlier than A's.
			epoch := uuid.NewString()
			must(publishBackupEpoch(base, epoch))
			child := parent
			child.CreatedAt = time.Now().UTC()
			if failure == "clock-rollback" {
				child.CreatedAt = parent.CreatedAt.Add(-time.Hour)
			}
			child.ID = child.CreatedAt.Format("20060102T150405.000000000Z")
			child.Generation, child.Trees, child.Index = uuid.NewString(), make(map[string]string), nil
			d := parent.backupDisks()[0]
			child.deltas = map[string]*backupDelta{d.ID: {base: base, disk: d, verified: t1, epoch: epoch, maxAge: time.Hour}}
			next, err := p.backupDir("demo", child.ID)
			must(err)
			writeVolumeFixture(t, next, child.Files.RootFS, "R")
			must(child.buildBackupIndex(ctx, next))
			payload, err := json.Marshal(child)
			must(err)
			must(os.WriteFile(filepath.Join(next, backupManifestName), payload, 0600))

			must(p.VerifyBackup(ctx, "demo", first.ID))
			if !parent.lastFullVerification(base).After(t1) || !child.lastFullVerification(next).Equal(t1) {
				t.Fatal("T2 verification of A changed B's T1 receipt")
			}
			if failure == "interrupted" {
				// Crash after starting a scan. Discard its in-memory epoch;
				// no failure handler or cleanup can run on the old process.
				_, err = beginBackupVerification(base)
				must(err)
			} else {
				writeVolumeFixture(t, base, parent.Files.RootFS, "X")
				if err := p.VerifyBackup(ctx, "demo", first.ID); err == nil || !strings.Contains(err.Error(), "hash mismatch") {
					t.Fatalf("expected mismatch in A: %v", err)
				}
			}
			if !parent.lastFullVerification(base).IsZero() || !child.lastFullVerification(next).IsZero() {
				t.Fatal("failed or interrupted scan left usable receipts")
			}
			_, err = p.DeleteBackup(ctx, "demo", first.ID)
			must(err)
			must(publishBackupEpoch(next, uuid.NewString()))
			reloaded, _, err := p.readBackupManifest("demo", child.ID)
			must(err)
			if !reloaded.lastFullVerification(next).IsZero() {
				t.Fatal("retention or a new epoch revived the revoked receipt")
			}
			if failure == "interrupted" {
				must(p.VerifyBackup(ctx, "demo", child.ID))
			} else {
				writeVolumeFixture(t, dir, child.Files.RootFS, "L")
				_, _, err = p.RestoreBackup(ctx, "demo", child.ID)
				must(err)
				checkVolumeFixture(t, dir, child.Files.RootFS, "R")
			}
			if reloaded.lastFullVerification(next).IsZero() {
				t.Fatal("full verification did not reestablish independent trust")
			}
		})
	}
}

func TestBackupIndexCorruptionAndLegacy(t *testing.T) {
	for _, tc := range []string{"missing", "truncated", "extra", "changed", "downgrade", "generation", "tree", "legacy1", "legacy2"} {
		t.Run(tc, func(t *testing.T) {
			p, dir := volumeBackupFixture(t)
			ctx := t.Context()
			if tc != "legacy1" {
				writeVolumeFixture(t, dir, "volumes/a/data.img", "A")
			}
			b, err := p.CreateBackup(ctx, "demo")
			if err != nil {
				t.Fatal(err)
			}
			m, base, err := p.readBackupManifest("demo", b.ID)
			if err != nil {
				t.Fatal(err)
			}
			index := filepath.Join(base, backupIndexDir, "root")
			switch tc {
			case "missing":
				err = os.Remove(index)
			case "truncated":
				err = os.Truncate(index, 31)
			case "extra":
				err = os.Truncate(index, 33)
			case "changed":
				err = os.WriteFile(index, make([]byte, 32), 0600)
			case "generation":
				m.Generation = uuid.NewString()
			case "tree":
				if err = os.Rename(filepath.Join(base, "disk"), filepath.Join(base, "old")); err == nil {
					writeVolumeFixture(t, base, m.Files.RootFS, "R")
				}
			case "legacy1", "legacy2":
				if err := os.RemoveAll(filepath.Join(base, backupIndexDir)); err != nil {
					t.Fatal(err)
				}
				err = os.Remove(filepath.Join(base, "verified.json"))
				fallthrough
			case "downgrade":
				m.Version, m.Generation, m.Trees, m.Index = volumeBackupVersion, "", nil, nil
				if tc == "legacy1" {
					m.Version = backupManifestVersion
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			payload, err := json.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(base, backupManifestName), payload, 0600); err != nil {
				t.Fatal(err)
			}
			if p.VerifyBackup(ctx, "demo", b.ID) == nil {
				t.Fatal("verified without a valid index")
			}
			writeVolumeFixture(t, dir, "disk/rootfs.img", "L")
			_, _, err = p.RestoreBackup(ctx, "demo", b.ID)
			if strings.HasPrefix(tc, "legacy") {
				if err != nil {
					t.Fatal(err)
				}
				checkVolumeFixture(t, dir, "disk/rootfs.img", "R")
			} else {
				if err == nil {
					t.Fatal("restored corrupt backup")
				}
				checkVolumeFixture(t, dir, "disk/rootfs.img", "L")
			}
		})
	}
}
