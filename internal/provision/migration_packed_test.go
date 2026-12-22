package provision

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"srv/internal/coldstore"
	"srv/internal/model"
	"srv/internal/vmrunner"
)

type packedPublishRunner struct {
	portableRootRunner
	dst     *Provisioner
	packed  []byte
	actions []string
}

func (r *packedPublishRunner) MigrationDisk(ctx context.Context, q vmrunner.MigrationDiskRequest, _ io.Reader, _ io.Writer) (vmrunner.MigrationDiskResult, error) {
	var result vmrunner.MigrationDiskResult
	r.actions = append(r.actions, q.Action)
	receipt, err := r.dst.store.GetImportReceipt(ctx, q.InstanceID)
	if err != nil || q.ReceiverPeer != "peer" || q.Transfer.Layout == "" || receipt.SourceInstanceID != q.SourceID || receipt.Token != q.Token {
		return result, errors.New("incorrect migration identity")
	}
	if q.Action == "discard" && receipt.Phase == "imported" {
		return result, nil
	}
	if q.Action != "publish" || receipt.Phase != "importing" {
		return result, errors.New("unexpected migration action or receipt phase")
	}
	dir := filepath.Join(r.dst.cfg.InstancesDir(), q.Name, "disk")
	if err := os.Mkdir(dir, 0770); err != nil {
		return result, err
	}
	return result, os.WriteFile(filepath.Join(dir, backupRootFSName), r.packed, 0660)
}

func TestPackedMigrationMetadata(t *testing.T) {
	ctx := t.Context()
	src, dir := volumeFixture(t)
	vm, err := src.store.GetInstance(ctx, "demo")
	if err != nil {
		t.Fatal(err)
	}
	root := make([]byte, 4096)
	root[1024+0x38], root[1024+0x39], root[1024+0x60], root[len(root)-1] = 0x53, 0xef, 0x40, 99
	vm.RootFSSizeBytes = int64(len(root))
	if err := src.store.UpdateInstance(ctx, vm); err != nil {
		t.Fatal(err)
	}
	binding := model.RootFSBinding{Pool: "source-pool", Token: uuid.NewString()}
	if err := src.store.UpdateRootFS(ctx, &vm, binding, "", int64(len(root))); err != nil {
		t.Fatal(err)
	}
	writeVolumeFixture(t, dir, "volumes/db/backup.img", "b")
	writeVolumeFixture(t, dir, "volumes/files/data.img", "c")
	block := vmrunner.BlockVolume{Storage: "source-data", Token: uuid.NewString(), SizeBytes: 512}
	device, err := json.Marshal(block)
	if err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{"volumes/db/device.json": device, "volumes/db/attached": nil, backupSerialLogName: []byte("serial")} {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := src.store.PutMigration(ctx, model.Migration{InstanceID: vm.ID, Token: "transfer", Phase: "prepared", Target: "dest"}); err != nil {
		t.Fatal(err)
	}
	vols, err := src.ListVolumes(vm.Name)
	if err != nil {
		t.Fatal(err)
	}
	var d vmrunner.MigrationDisk
	d.Disk.ID = "transfer"
	d.SetID, d.Previous, d.Storage = strings.Repeat("a", 64), uuid.NewString(), "btrfs"
	d.Layout, d.Disk.Size, err = migrationLayout(vm.RootFSSizeBytes, vols)
	if err != nil {
		t.Fatal(err)
	}
	var stream bytes.Buffer
	if _, err := src.ExportNativeMetadata(ctx, vm.Name, &stream, d); err != nil {
		t.Fatal(err)
	}
	reader := func() io.Reader { return bytes.NewReader(stream.Bytes()) }
	_, zr, err := newPortableArtifactTarReader(reader())
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	var decoded bytes.Buffer
	tr := tar.NewReader(io.TeeReader(zr, &decoded))
	m, err := readPortableManifest(tr)
	if err != nil || m.Version != 9 || !m.ManagedRoot || m.NativeBlocks != nil || m.Instance.ID != vm.ID {
		t.Fatal(m, err)
	}
	if hdr, err := tr.Next(); err != nil || hdr.Name != backupSerialLogName {
		t.Fatal(hdr, err)
	}
	if hdr, err := tr.Next(); err != io.EOF {
		t.Fatal("unexpected disk in metadata", hdr, err)
	}
	if n, err := io.Copy(io.Discard, zr); err != nil || n != 0 {
		t.Fatal("unexpected trailing disk stream", n, err)
	}
	data := decoded.Bytes()
	if bytes.Contains(data, []byte(binding.Token)) || bytes.Contains(data, []byte(block.Token)) || bytes.Contains(data, []byte("source-")) {
		t.Fatal("metadata contains local binding")
	}
	if _, _, err := volumeDestination(t).ImportInstanceWithOptions(ctx, model.Actor{}, reader(), ImportOptions{Storage: "btrfs"}); err == nil || !strings.Contains(err.Error(), "trusted-frontend") {
		t.Fatal("ordinary import accepted packed migration", err)
	}
	packed := make([]byte, 4*65536)
	copy(packed, root)
	for i, b := range []byte("abc") {
		copy(packed[(i+1)*65536:], bytes.Repeat([]byte{b}, 512))
	}
	for _, target := range []string{"btrfs", "thin", "short", "changed"} {
		t.Run(target, func(t *testing.T) {
			dst, runner := rootCreateFixture(t)
			r := &packedPublishRunner{portableRootRunner: portableRootRunner{rootRunner: runner.rootRunner}, dst: dst, packed: packed}
			dst.vmRunner = r
			opts := ImportOptions{Storage: target, MigrationPeer: "peer"}
			if target == "changed" {
				if _, _, err := dst.ImportInstanceWithOptions(ctx, model.Actor{}, reader(), opts); err == nil || !strings.Contains(err.Error(), "storage changed") || len(r.actions) != 0 {
					t.Fatal("accepted different destination pool", err, r.actions)
				}
				return
			}
			if target == "short" {
				opts.Storage = "btrfs"
				r.packed = packed[:len(packed)-1]
			}
			d.Storage = opts.Storage
			stream.Reset()
			if _, err := src.ExportNativeMetadata(ctx, vm.Name, &stream, d); err != nil {
				t.Fatal(err)
			}
			got, _, err := dst.ImportInstanceWithOptions(ctx, model.Actor{}, reader(), opts)
			if target == "short" {
				if err == nil || !slices.Equal(r.actions, []string{"publish"}) {
					t.Fatal("short publication committed or discarded", r.actions, err)
				}
				if _, found, err := dst.store.FindInstance(ctx, vm.Name); err != nil || found {
					t.Fatal("reservation survived failed unpack", err)
				}
				return
			}
			if err != nil || got.RootFSBinding.Storage() != target || !slices.Equal(r.actions, []string{"publish", "discard"}) {
				t.Fatal(got, r.actions, err)
			}
			if target == "btrfs" {
				r.image, err = os.ReadFile(got.RootFSPath)
			}
			if err != nil || !bytes.Equal(r.image, root) {
				t.Fatal("incorrect root after unpack", err)
			}
			dir := filepath.Join(dst.cfg.InstancesDir(), vm.Name)
			checkVolumeFixture(t, dir, "volumes/db/data.img", "a")
			checkVolumeFixture(t, dir, "volumes/db/backup.img", "b")
			checkVolumeFixture(t, dir, "volumes/files/data.img", "c")
			if got, err := ReadVolumes(filepath.Join(dir, "volumes")); err != nil || !slices.Equal(got, m.Volumes) {
				t.Fatal(got, err)
			}
			if log, err := os.ReadFile(got.SerialLogPath); err != nil || string(log) != "serial" {
				t.Fatal(string(log), err)
			}
		})
	}
}

func TestIndexedMigrationManifest(t *testing.T) {
	m := validPortableManifest()
	m.Version, m.MigrationToken = indexedNativeVersion, uuid.NewString()
	m.Volumes = []VolumeInfo{{ID: "db", SizeBytes: 512, Backup: true}}
	d := vmrunner.MigrationDisk{SetID: strings.Repeat("a", 64), Previous: uuid.NewString()}
	d.Disk = coldstore.Object{ID: m.MigrationToken, UUID: uuid.NewString(), BlockHash: strings.Repeat("b", 64)}
	var err error
	d.Layout, d.Disk.Size, err = migrationLayout(m.Instance.RootFSSizeBytes, m.Volumes)
	if err != nil {
		t.Fatal(err)
	}
	plan := vmrunner.MigrationPlan{Parts: []vmrunner.MigrationPart{{Size: m.Instance.RootFSSizeBytes}, {ID: "db", Size: 512}, {ID: "db", Size: 512, Backup: true}}}
	d.Index = &coldstore.IndexSpec{Mode: "incremental", Binding: d.SetID, Previous: d.Previous, ParentHash: strings.Repeat("c", 64), Disks: plan.Geometry()}
	m.NativeDisk = &d
	if err := m.validate(); err != nil {
		t.Fatal(err)
	}
	m.Version = packedNativeVersion
	if m.validate() == nil {
		t.Fatal("accepted index on legacy migration")
	}
	m.Version = indexedNativeVersion
	slices.Reverse(d.Index.Disks[1:])
	if m.validate() == nil {
		t.Fatal("accepted swapped backup slot")
	}
	d.Index = nil
	if m.validate() == nil {
		t.Fatal("accepted missing index")
	}
}

func TestPackedMigrationRejectsMismatches(t *testing.T) {
	m := validPortableManifest()
	m.Version, m.MigrationToken = packedNativeVersion, "transfer"
	m.Volumes = []VolumeInfo{{ID: "db", SizeBytes: 512}, {ID: "files", SizeBytes: 512}}
	var d vmrunner.MigrationDisk
	d.Disk.ID = m.MigrationToken
	d.SetID, d.Previous = strings.Repeat("a", 64), uuid.NewString()
	var err error
	d.Layout, d.Disk.Size, err = migrationLayout(m.Instance.RootFSSizeBytes, m.Volumes)
	if err != nil {
		t.Fatal(err)
	}
	m.NativeDisk = &d
	if err := m.validate(); err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*portableManifest){
		"legacy":      func(m *portableManifest) { m.Version = 6 },
		"no disk":     func(m *portableManifest) { m.NativeDisk = nil },
		"no layout":   func(m *portableManifest) { m.NativeDisk.Layout = "" },
		"no set":      func(m *portableManifest) { m.NativeDisk.SetID = "" },
		"self parent": func(m *portableManifest) { m.NativeDisk.Previous = m.MigrationToken },
		"no identity": func(m *portableManifest) { m.Instance.ID = "" },
		"token":       func(m *portableManifest) { m.MigrationToken = "other" },
		"size":        func(m *portableManifest) { m.NativeDisk.Disk.Size++ },
		"order":       func(m *portableManifest) { slices.Reverse(m.Volumes) },
		"attachment":  func(m *portableManifest) { m.Volumes[0].Attached = true },
		"chunks":      func(m *portableManifest) { m.NativeBlocks = map[string]bool{"db": true} },
	} {
		bad, disk := m, d
		bad.NativeDisk, bad.Volumes = &disk, slices.Clone(m.Volumes)
		mutate(&bad)
		if err := bad.validate(); err == nil {
			t.Errorf("accepted %s mismatch", name)
		}
	}
	stream := portableArtifactTestStream(t, m, map[string][]byte{"volumes/db/data.img": make([]byte, 512)})
	if _, _, err := volumeDestination(t).ImportNativeMetadata(t.Context(), model.Actor{}, bytes.NewReader(stream), ImportOptions{}); err == nil || !strings.Contains(err.Error(), "unexpected entry") {
		t.Fatal("accepted extra disk in tar", err)
	}
}
