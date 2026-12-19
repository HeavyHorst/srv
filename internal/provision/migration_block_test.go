package provision

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"srv/internal/model"
	"srv/internal/transfer"
	"srv/internal/vmrunner"
)

func TestTransferDuplicateBlockQuota(t *testing.T) {
	const chunks = 17
	v := VolumeInfo{ID: "db", SizeBytes: chunks * blockChunkSize}
	var wire bytes.Buffer
	if err := sendMigrationBlock(&wire, v, func(_ VolumeInfo, w io.Writer) error {
		_, err := w.Write(make([]byte, v.SizeBytes))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	f, err := os.CreateTemp(t.TempDir(), "image")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	synctest.Test(t, func(t *testing.T) {
		s, err := transfer.New(transfer.Limits{Rates: [4]int64{transfer.Read: 128 << 20}}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		if err := receiveMigrationBlock(s.Budget.Context(t.Context(), "restore"), &wire, f, v.SizeBytes, v.ID, nil); err != nil {
			t.Fatal(err)
		}
		// 16 MiB of duplicates at 128 MiB/s, with at most one short final lease.
		if d := time.Since(start); d < 100*time.Millisecond || d > 150*time.Millisecond {
			t.Fatalf("duplicate reads took %v", d)
		}
	})
}

func TestMigrationBlockStream(t *testing.T) {
	data := make([]byte, 4*blockChunkSize+512)
	copy(data[2*blockChunkSize:], "repeated")
	copy(data[3*blockChunkSize:], "repeated")
	copy(data[4*blockChunkSize:], "tail")
	v := VolumeInfo{ID: "db", SizeBytes: int64(len(data))}
	var stream bytes.Buffer
	err := sendMigrationBlock(&stream, v, func(_ VolumeInfo, w io.Writer) error {
		if _, err := w.Write(data[:37]); err != nil {
			return err
		}
		_, err := w.Write(data[37:])
		return err
	})
	if err != nil || stream.Len() >= 3*blockChunkSize {
		t.Fatalf("expected deduplicated stream, got %d bytes: %v", stream.Len(), err)
	}
	for _, tc := range []string{"valid", "corrupt", "index", "short"} {
		t.Run(tc, func(t *testing.T) {
			payload := bytes.Clone(stream.Bytes())
			switch tc {
			case "corrupt":
				payload[100] ^= 1
			case "index":
				payload[len(payload)-1] ^= 1
			case "short":
				payload = payload[:len(payload)-1]
			}
			f, err := os.CreateTemp(t.TempDir(), "block")
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			err = receiveMigrationBlock(t.Context(), bytes.NewReader(payload), f, v.SizeBytes, v.ID, nil)
			if (err == nil) != (tc == "valid") {
				t.Fatalf("receive: %v", err)
			}
			if err == nil {
				if got, err := os.ReadFile(f.Name()); err != nil || !bytes.Equal(got, data) {
					t.Fatalf("incorrect reconstruction: %v", err)
				}
			}
		})
	}
}

type migrationPublishRunner struct {
	noopVMRunner
	root, sourceID string
}

func (r migrationPublishRunner) MigrationDisk(_ context.Context, q vmrunner.MigrationDiskRequest, _ io.Reader, _ io.Writer) (vmrunner.MigrationDiskResult, error) {
	var result vmrunner.MigrationDiskResult
	if q.SourceID != r.sourceID || q.Token != "transfer" {
		return result, errors.New("incorrect publication identity")
	}
	if q.Action == "publish" {
		return result, os.Mkdir(filepath.Join(r.root, q.Name, "disk"), 0770)
	}
	return result, nil
}

func TestMigrationBlockAndImageVolumes(t *testing.T) {
	ctx := t.Context()
	src, dir := volumeBackupFixture(t)
	vm, err := src.store.GetInstance(ctx, "demo")
	if err != nil {
		t.Fatal(err)
	}
	vm.RootFSSizeBytes = 512
	if err := src.store.UpdateInstance(ctx, vm); err != nil {
		t.Fatal(err)
	}
	src.vmRunner = &volumeTestRunner{cleanupRunner: src.vmRunner.(cleanupRunner), data: strings.Repeat("a", 512)}
	if err := src.ChangeVolume(ctx, vm.Name, "attach", "db", 0, VolumeOptions{Device: "db"}); err != nil {
		t.Fatal(err)
	}
	writeVolumeFixture(t, dir, "volumes/db/backup.img", "b")
	writeVolumeFixture(t, dir, "volumes/files/data.img", "c")
	if err := src.store.PutMigration(ctx, model.Migration{InstanceID: vm.ID, Token: "transfer", Phase: "prepared", Target: "dest"}); err != nil {
		t.Fatal(err)
	}
	var transfer vmrunner.MigrationDisk
	transfer.Disk.ID, transfer.Disk.Size = "transfer", vm.RootFSSizeBytes
	for _, native := range []bool{false, true} {
		var stream bytes.Buffer
		if native {
			_, err = src.ExportNativeMetadata(ctx, vm.Name, &stream, transfer)
		} else {
			_, err = src.ExportInstance(ctx, vm.Name, &stream)
		}
		if err != nil {
			t.Fatal(err)
		}
		tr, zr, err := newPortableArtifactTarReader(bytes.NewReader(stream.Bytes()))
		if err != nil {
			t.Fatal(err)
		}
		m, err := readPortableManifest(tr)
		zr.Close()
		if err != nil || m.NativeBlocks["db"] != native || m.NativeBlocks["files"] || native && m.Version != 7 || !native && m.Version != 6 {
			t.Fatalf("native=%t: manifest=%+v err=%v", native, m, err)
		}
		dst := volumeDestination(t)
		if native {
			if _, _, err := dst.ImportInstance(ctx, model.Actor{}, bytes.NewReader(stream.Bytes())); err == nil {
				t.Fatal("public import accepted native metadata")
			}
			dst.vmRunner = migrationPublishRunner{root: dst.cfg.InstancesDir(), sourceID: vm.ID}
			_, _, err = dst.ImportNativeMetadata(ctx, model.Actor{}, &stream, ImportOptions{})
		} else {
			_, _, err = dst.ImportInstance(ctx, model.Actor{}, &stream)
		}
		if err != nil {
			t.Fatal(err)
		}
		root := filepath.Join(dst.cfg.InstancesDir(), vm.Name)
		checkVolumeFixture(t, root, "volumes/db/data.img", "a")
		checkVolumeFixture(t, root, "volumes/db/backup.img", "b")
		checkVolumeFixture(t, root, "volumes/files/data.img", "c")
	}
}
