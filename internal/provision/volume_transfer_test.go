package provision

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"srv/internal/host"
	"srv/internal/model"
	"srv/internal/transfer"
)

func volumeDestination(t *testing.T) *Provisioner {
	t.Helper()
	cfg := loadProvisionTestConfig(t, nil)
	if err := os.MkdirAll(cfg.InstancesDir(), 0770); err != nil {
		t.Fatal(err)
	}
	return &Provisioner{cfg: cfg, store: newProvisionTestStore(t, cfg), log: slog.New(slog.NewTextHandler(io.Discard, nil)), readFilesystemUsage: host.DefaultReadFilesystemUsage}
}

func TestPortableVolumeRoundTrip(t *testing.T) {
	charged := map[transfer.Direction]int{}
	ctx := transfer.WithGrant(t.Context(), func(_ context.Context, req transfer.Request) error {
		if req.Priority != transfer.Manual || req.Pool != "" {
			t.Errorf("unexpected portable transfer: %+v", req)
		}
		charged[req.Direction] += req.Bytes
		return nil
	}, "portable")
	src, dir := volumeFixture(t)
	vm, err := src.store.GetInstance(ctx, "demo")
	if err != nil {
		t.Fatal(err)
	}
	vm.RootFSSizeBytes = 512
	if err := src.store.UpdateInstance(ctx, vm); err != nil {
		t.Fatal(err)
	}
	writeVolumeFixture(t, dir, "disk/rootfs.img", "r")
	writeVolumeFixture(t, dir, "volumes/db/attached", "")
	writeVolumeFixture(t, dir, "volumes/db/data.img", "a")
	writeVolumeFixture(t, dir, "volumes/db/backup.img", "b")
	writeVolumeFixture(t, dir, "volumes/archive/data.img", "c")
	data := make([]byte, 1<<20)
	copy(data[500001:], "sparse volume")
	if err := os.WriteFile(filepath.Join(dir, "volumes/archive/data.img"), data, 0660); err != nil {
		t.Fatal(err)
	}
	var stream bytes.Buffer
	if _, err := src.ExportInstance(ctx, vm.Name, &stream); err != nil {
		t.Fatal(err)
	}
	dst := volumeDestination(t)
	if _, _, err := dst.ImportInstance(ctx, model.Actor{}, &stream); err != nil {
		t.Fatal(err)
	}
	logical := len(data) + 3*512 // rootfs, data and backup slot, including holes
	if len(charged) != 2 || charged[transfer.Read] != logical || charged[transfer.Write] != logical {
		t.Fatalf("want one disk read and write per byte and no network charge, got %v", charged)
	}
	volumes, err := dst.ListVolumes(vm.Name)
	want := []VolumeInfo{{ID: "archive", SizeBytes: 1 << 20}, {ID: "db", SizeBytes: 512, Attached: true, Backup: true}}
	if err != nil || !slices.Equal(volumes, want) {
		t.Fatalf("imported volumes: %+v %v", volumes, err)
	}
	root := filepath.Join(dst.cfg.InstancesDir(), vm.Name)
	checkVolumeFixture(t, root, "volumes/db/data.img", "a")
	checkVolumeFixture(t, root, "volumes/db/backup.img", "b")
	if got, err := os.ReadFile(filepath.Join(root, "volumes/archive/data.img")); err != nil || !bytes.Equal(data, got) {
		t.Fatalf("sparse image mismatch: %v", err)
	}
}

func TestRecoveredVMImport(t *testing.T) {
	ctx := t.Context()
	src, dir := volumeFixture(t)
	vm, err := src.store.GetInstance(ctx, "demo")
	if err != nil {
		t.Fatal(err)
	}
	vm.State, vm.RootFSSizeBytes = model.StateReady, 512
	vm.RootFSPath = "/unavailable/source/disk/rootfs.img"
	writeVolumeFixture(t, dir, "disk/rootfs.img", "r")
	writeVolumeFixture(t, dir, "volumes/db/data.img", "d")
	writeVolumeFixture(t, dir, "volumes/db/backup.img", "b")
	var data bytes.Buffer
	if err := ExportRecoveredVM(ctx, &data, vm, dir, time.Now(), true); err != nil {
		t.Fatal(err)
	}
	opts := ImportOptions{RestoreVM: vm.Name, Storage: "btrfs"}
	restored, info, err := volumeDestination(t).ImportInstanceWithOptions(ctx, model.Actor{}, &data, opts)
	if err != nil || !info.ManagedRoot || restored.State != model.StateStopped || restored.RootFSBinding.Managed() {
		t.Fatalf("restore with explicit btrfs: %+v, %v", restored, err)
	}
	data.Reset()
	if err := ExportRecoveredVM(t.Context(), &data, vm, dir, time.Now(), false); err != nil {
		t.Fatal(err)
	}
	dst := volumeDestination(t)
	failed := errors.New("remote exited without success")
	for _, tc := range []struct {
		name string
		tail io.Reader
		want string
	}{
		{"other", nil, "requested VM"},
		{"demo", iotest.ErrReader(failed), failed.Error()},
		{"demo", nil, ""},
		{"demo", nil, "refuses to replace"},
	} {
		var r io.Reader = bytes.NewReader(data.Bytes())
		if tc.tail != nil {
			r = io.MultiReader(r, tc.tail)
		}
		inst, _, err := dst.ImportInstanceWithOptions(ctx, model.Actor{}, r, ImportOptions{RestoreVM: tc.name})
		if tc.want != "" {
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want %q, got %v", tc.want, err)
			}
		} else if err != nil || inst.State != model.StateStopped {
			t.Fatalf("restore: %s, %v", inst.State, err)
		}
	}
	root := filepath.Join(dst.cfg.InstancesDir(), vm.Name)
	checkVolumeFixture(t, root, "disk/rootfs.img", "r")
	checkVolumeFixture(t, root, "volumes/db/data.img", "d")
	checkVolumeFixture(t, root, "volumes/db/backup.img", "b")
}

func TestPortableVolumeRejectsInvalidTransfer(t *testing.T) {
	for _, tc := range []struct{ name, want string }{
		{"legacy", "version 6"}, {"orb", "require a VM"}, {"traversal", "invalid or duplicate"}, {"duplicate", "invalid or duplicate"}, {"alignment", "invalid or duplicate"}, {"overflow", "overflows"}, {"short", "does not match"}, {"backup", "missing"}, {"extra", "unexpected"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dst := volumeDestination(t)
			m := validPortableManifest()
			m.Version = 6
			m.Instance.RootFSSizeBytes = 1
			m.Volumes = []VolumeInfo{{ID: "db", SizeBytes: 512}}
			files := map[string][]byte{"rootfs.img": {1}, "volumes/db/data.img": make([]byte, 512)}
			switch tc.name {
			case "legacy":
				m.Version = 5
			case "orb":
				m.Instance.Kind = model.KindOrb
			case "traversal":
				m.Volumes[0].ID = "../disk"
			case "duplicate":
				m.Volumes = append(m.Volumes, m.Volumes[0])
			case "alignment":
				m.Volumes[0].SizeBytes = 513
			case "overflow":
				m.Volumes[0].SizeBytes = math.MaxInt64 - 511
				m.Volumes[0].Backup = true
			case "short":
				files["volumes/db/data.img"] = []byte{1}
			case "backup":
				m.Volumes[0].Backup = true
			case "extra":
				files["volumes/db/attached"] = nil
			}
			_, _, err := dst.ImportInstance(t.Context(), model.Actor{}, bytes.NewReader(portableArtifactTestStream(t, m, files)))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want %q, got %v", tc.want, err)
			}
			if _, err := os.Stat(filepath.Join(dst.cfg.InstancesDir(), m.Instance.Name)); !os.IsNotExist(err) {
				t.Fatalf("failed import retained files: %v", err)
			}
		})
	}
}
