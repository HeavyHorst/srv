package provision

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"srv/internal/vmrunner"
)

func TestLVBackupRangeEquivalence(t *testing.T) {
	const chunk = 128 << 10
	before := bytes.Repeat([]byte{0x5a}, 3*chunk+512)
	want := bytes.Clone(before)
	clear(want[chunk : 2*chunk])
	want[len(want)-1] = 0xfe
	for _, mode := range []string{"new", "compare", "delta"} {
		t.Run(mode, func(t *testing.T) {
			f, err := os.CreateTemp(t.TempDir(), "backup")
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			if mode == "new" {
				err = f.Truncate(int64(len(want)))
			} else {
				_, err = f.Write(before)
			}
			if err != nil {
				t.Fatal(err)
			}
			var delta *backupDelta
			if mode != "new" {
				delta = &backupDelta{}
			}
			apply := func(offset, n int64, data io.Reader) error {
				return applyLVRange(t.Context(), f, delta, offset, n, data, make([]byte, chunk), make([]byte, chunk))
			}
			if mode == "delta" {
				if err := apply(chunk, chunk, nil); err != nil {
					t.Fatal(err)
				}
				err = apply(3*chunk, 512, bytes.NewReader(want[3*chunk:]))
			} else {
				err = apply(0, int64(len(want)), bytes.NewReader(want))
			}
			if err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(f.Name())
			if err != nil || !bytes.Equal(want, got) {
				t.Fatal("backup differs from full image", err)
			}
			if err := apply(0, 512, bytes.NewReader(want[:511])); err != io.ErrUnexpectedEOF {
				t.Fatal("accepted truncated range", err)
			}
		})
	}
}

func TestBlockCaptureRetryAndZeroReplacement(t *testing.T) {
	p, dir := volumeBackupFixture(t)
	ctx := t.Context()
	const size = 2<<16 + 512
	r := &volumeTestRunner{cleanupRunner: p.vmRunner.(cleanupRunner), data: strings.Repeat("a", size)}
	p.vmRunner = r
	vol := filepath.Join(dir, "volumes", "db")
	if err := os.MkdirAll(vol, 0770); err != nil {
		t.Fatal(err)
	}
	if err := writeBinding(vol, vmrunner.BlockVolume{Token: "claim-db", Device: "db", SizeBytes: size}); err != nil {
		t.Fatal(err)
	}
	backup := func() error { return p.ChangeVolume(ctx, "demo", "backup", "db", 0) }
	if err := backup(); err != nil {
		t.Fatal(err)
	}
	first := r.data
	for _, n := range []int{size - 1, size + 1} {
		r.data = strings.Repeat("b", n)
		if err := backup(); err == nil {
			t.Fatal("accepted invalid stream size", n)
		}
		if got, err := os.ReadFile(filepath.Join(vol, "backup.img")); err != nil || string(got) != first {
			t.Fatal("failed capture damaged previous slot", err)
		}
	}
	want := []byte(first)
	clear(want[65535:131073])
	want[size-1] = 'z'
	r.data = string(want)
	if err := backup(); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(vol, "backup.img")); err != nil || !bytes.Equal(got, want) {
		t.Fatal("retry lost zeroes or final partial block", err)
	}
	if _, err := os.Stat(filepath.Join(vol, ".backup-mirror")); !os.IsNotExist(err) {
		t.Fatal("unexpected persistent block copy", err)
	}
}

func TestVolumeBackupExclusionAndTargetValidation(t *testing.T) {
	p, dir := volumeBackupFixture(t)
	ctx := t.Context()
	writeVolumeFixture(t, dir, "volumes/db/data.img", "D")
	writeVolumeFixture(t, dir, "volumes/skip/data.img", "S")
	if err := p.ChangeVolume(ctx, "demo", "policy", "skip", 0, VolumeOptions{BackupPolicy: "exclude"}); err != nil {
		t.Fatal(err)
	}
	b, err := p.CreateBackup(ctx, "demo")
	if err != nil || len(b.Volumes) != 1 || b.Volumes[0].ID != "db" {
		t.Fatal(b.Volumes, err)
	}
	writeVolumeFixture(t, dir, "volumes/db/data.img", "N")
	writeVolumeFixture(t, dir, "volumes/skip/data.img", "X")
	if _, _, err := p.RestoreBackupWithTargets(ctx, "demo", b.ID, map[string]string{"skip": "fast"}); err == nil {
		t.Fatal("accepted excluded target")
	}
	checkVolumeFixture(t, dir, "volumes/db/data.img", "N")
	if _, _, err := p.RestoreBackup(ctx, "demo", b.ID); err != nil {
		t.Fatal(err)
	}
	checkVolumeFixture(t, dir, "volumes/db/data.img", "D")
	checkVolumeFixture(t, dir, "volumes/skip/data.img", "X")
	if vs, err := p.ListVolumes("demo"); err != nil || len(vs) != 2 || vs[1].BackupPolicy != "exclude" {
		t.Fatal(vs, err)
	}
}
