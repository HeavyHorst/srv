package provision

import (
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
	"time"

	"github.com/google/uuid"
	"srv/internal/model"
	"srv/internal/offsite"
	"srv/internal/vmrunner"
)

type imageCaptureRunner struct {
	cleanupRunner
	request     vmrunner.OffsiteImageRequest
	finished    []bool
	blocks      []bool
	blockErr    error
	fail        error
	interrupted bool
}

func (r *imageCaptureRunner) OffsiteBlocks(_ context.Context, _, _, _ string, qs []vmrunner.BlockRequest, _ map[string]string, ready func() error, begin func(string, int64, bool) error, write func(string, int64, int64, io.Reader) error) error {
	if err := ready(); err != nil {
		return err
	}
	if err := begin(qs[0].ID, 512, false); err != nil {
		return err
	}
	return write(qs[0].ID, 0, 512, strings.NewReader(strings.Repeat("L", 512)))
}

func (r *imageCaptureRunner) FinishOffsiteBlocks(_ context.Context, _, _, _ string, _ []vmrunner.BlockRequest, publish bool) error {
	r.blocks = append(r.blocks, publish)
	return r.blockErr
}

func (r *imageCaptureRunner) OffsiteImage(_ context.Context, q vmrunner.OffsiteImageRequest, begin func(string, int64, bool) error, write func(string, int64, int64, io.Reader) error) error {
	r.request = q
	if r.interrupted {
		return io.ErrUnexpectedEOF
	}
	if err := begin(q.ID, q.Size, q.Parent != ""); err != nil || q.Parent != "" {
		return err
	}
	return write(q.ID, 0, q.Size, strings.NewReader(strings.Repeat("R", 512)))
}

func (r *imageCaptureRunner) FinishOffsiteImages(_ context.Context, name, instance, scope, generation string, publish bool) error {
	q := r.request
	if name != q.Name || instance != q.InstanceID || scope != q.Scope || generation != q.Generation {
		return errors.New("wrong capture identity")
	}
	r.finished = append(r.finished, publish)
	return r.fail
}

func TestOffsiteImagePublication(t *testing.T) {
	ctx := t.Context()
	p, _ := volumeBackupFixture(t)
	vm := provisionTestInstance(p.cfg, "image", model.StateStopped, time.Now())
	vm.ID, vm.RootFSSizeBytes = uuid.NewString(), 512
	if err := p.store.CreateInstance(ctx, vm); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(p.cfg.InstancesDir(), vm.Name)
	writeVolumeFixture(t, dir, "disk/rootfs.img", "R")
	r := &imageCaptureRunner{cleanupRunner: p.vmRunner.(cleanupRunner)}
	p.vmRunner = r
	cfg := offsite.Config{Directory: t.TempDir()}
	s, err := offsite.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	cfg.StoreID, err = s.Initialize(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ImageMode = "delta"
	s, err = offsite.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	create := func(slot int64) (offsite.Info, error) {
		return p.CreateOffsite(ctx, vm, nil, s, cfg.StoreID, offsite.CreateOptions{Incremental: true, ImageMode: cfg.ImageMode, Slot: slot, PolicyHash: "daily"})
	}
	// A local VM can retain its series after HA is disabled. Only a receipt
	// for this store and series should block its next regular backup.
	for _, scope := range []string{offsiteScope(uuid.NewString(), vm.BackupSeries()), offsiteScope(cfg.StoreID, uuid.NewString()), offsiteScope(cfg.StoreID, vm.BackupSeries())} {
		if err := os.WriteFile(filepath.Join(p.cfg.StateDir(), "ha-publish-"+scope+".json"), []byte("{"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := create(1); !errors.As(err, new(OffsiteBlocked)) || len(r.finished) != 0 {
		t.Fatal("regular backup bypassed unresolved HA publication", err)
	}
	if err := os.Remove(filepath.Join(p.cfg.StateDir(), "ha-publish-"+offsiteScope(cfg.StoreID, vm.BackupSeries())+".json")); err != nil {
		t.Fatal(err)
	}
	first, err := create(1)
	if err != nil || first.SourceBytes != 512 || r.request.Parent != "" {
		t.Fatal(first, err)
	}
	if replay, err := create(1); err != nil || replay.ID != first.ID || len(r.finished) != 1 {
		t.Fatal(replay, err, r.finished)
	}
	r.fail = errors.New("lost confirmation")
	second, err := create(2)
	if !errors.Is(err, r.fail) || second.SourceBytes != 0 || r.request.Parent != first.ID {
		t.Fatal(second, err, r.request)
	}
	r.fail = nil
	if replay, err := create(2); err != nil || replay.ID != second.ID || !slices.Equal(r.finished, []bool{true, true}) {
		t.Fatal("unexpected promotion", replay, err, r.finished)
	}
	r.interrupted = true
	if _, err := create(3); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatal("expected interrupted image capture", err)
	}
	if !slices.Equal(r.finished, []bool{true, true, false}) {
		t.Fatal("failed generation promoted")
	}
	vol := filepath.Join(dir, "volumes", "live")
	if err := os.MkdirAll(vol, 0770); err != nil {
		t.Fatal(err)
	}
	if err := writeBinding(vol, vmrunner.BlockVolume{Token: "claim-live", Storage: "fast", SizeBytes: 512}); err != nil {
		t.Fatal(err)
	}
	r.interrupted, r.blockErr = false, errors.New("lost thin confirmation")
	mixed, err := create(4)
	if !errors.Is(err, r.blockErr) || mixed.ID == "" || mixed.ID != r.request.Generation {
		t.Fatal(mixed, err)
	}
	r.interrupted, r.blockErr = true, nil
	if _, err := create(5); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatal(err)
	}
	if !slices.Equal(r.blocks, []bool{true, false}) || !slices.Equal(r.finished[3:], r.blocks) {
		t.Fatal("inconsistent publication decisions", r.blocks, r.finished)
	}
}

type offsiteRunner struct{ *volumeTestRunner }

func (r offsiteRunner) SnapshotBlocks(_ context.Context, _ string, qs []vmrunner.BlockRequest, ready func() error, consume func(string, int64, io.Reader) error) error {
	if len(qs) != 1 {
		return errors.New("wrong snapshot group")
	}
	q := qs[0]
	if q.Name != "demo" || q.ID != "live" || q.Block.Token != "claim-live" {
		return errors.New("wrong snapshot claim")
	}
	if err := ready(); err != nil {
		return err
	}
	return consume(q.ID, 512, strings.NewReader(strings.Repeat("L", 512)))
}

func (r offsiteRunner) BackupBlocks(ctx context.Context, name, generation string, qs []vmrunner.BlockRequest, parents map[string]string, consume func(string, int64, int64, io.Reader) error) error {
	return r.SnapshotBlocks(ctx, name, qs, func() error { return nil }, func(id string, size int64, data io.Reader) error { return consume(id, 0, size, data) })
}

func (r offsiteRunner) ConfirmBackup(context.Context, string, string, []vmrunner.BlockRequest) error {
	return nil
}

func (r offsiteRunner) ReleaseBackup(context.Context, string, string, bool) error {
	return nil
}

type rootSnapshotRunner struct{ *rootRunner }

func (r rootSnapshotRunner) SnapshotBlocks(_ context.Context, _ string, qs []vmrunner.BlockRequest, ready func() error, consume func(string, int64, io.Reader) error) error {
	if len(qs) != 2 || !strings.HasPrefix(qs[0].ID, "@rootfs:") || qs[1].ID != "rootfs" {
		return errors.New("missing root or data LV")
	}
	if err := ready(); err != nil {
		return err
	}
	for n, q := range qs {
		if err := consume(q.ID, q.Block.SizeBytes, strings.NewReader(strings.Repeat([]string{"R", "D"}[n], 512))); err != nil {
			return err
		}
	}
	return nil
}

func TestOffsiteManagedRoot(t *testing.T) {
	ctx := t.Context()
	p, _ := volumeFixture(t)
	p.vmRunner = rootSnapshotRunner{&rootRunner{cleanupRunner: p.vmRunner.(cleanupRunner)}}
	vm, err := p.store.GetInstance(ctx, "demo")
	if err != nil {
		t.Fatal(err)
	}
	vm.RootFSSizeBytes = 512
	if err := p.store.UpdateInstance(ctx, vm); err != nil {
		t.Fatal(err)
	}
	binding := model.RootFSBinding{Pool: "thin", Token: uuid.NewString()}
	if err := p.store.UpdateRootFS(ctx, &vm, binding, "", 512); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(p.cfg.InstancesDir(), vm.Name, "volumes", "rootfs")
	if err := os.MkdirAll(dir, 0770); err != nil {
		t.Fatal(err)
	}
	if err := writeBinding(dir, vmrunner.BlockVolume{Storage: "fast", Token: "data-claim", SizeBytes: 512}); err != nil {
		t.Fatal(err)
	}
	disks := map[string][]byte{}
	metadata, err := p.CaptureOffsite(ctx, vm.Name, nil, func(id string, size int64, stream func(context.Context, io.Writer) error) error {
		if size != 512 {
			t.Fatal("wrong source", id)
		}
		var out bytes.Buffer
		if err := stream(ctx, &out); err != nil {
			return err
		}
		disks[id] = out.Bytes()
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	m, err := parseOffsiteManifest(metadata)
	if err != nil || !m.ManagedRoot || m.Instance.ID != vm.ID || bytes.Contains(metadata, []byte(binding.Token)) || bytes.Contains(metadata, []byte("data-claim")) {
		t.Fatal("lost incarnation or exposed claims", err)
	}
	dst := volumeDestination(t)
	load := func(id string, _ int64, w io.Writer) error { _, err := w.Write(disks[id]); return err }
	if _, err := dst.RestoreOffsite(ctx, model.Actor{}, "copy", "", metadata, load); err == nil {
		t.Fatal("implicit downgrade")
	}
	copyVM, err := dst.RestoreOffsite(ctx, model.Actor{}, "copy", "btrfs", metadata, load)
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(dst.cfg.InstancesDir(), copyVM.Name)
	checkVolumeFixture(t, root, "disk/rootfs.img", "R")
	checkVolumeFixture(t, root, "volumes/rootfs/data.img", "D")
}

func TestOffsiteRoundTrip(t *testing.T) {
	ctx := t.Context()
	p, dir := volumeBackupFixture(t)
	vm, err := p.store.GetInstance(ctx, "demo")
	if err != nil {
		t.Fatal(err)
	}
	vm.RootFSSizeBytes, vm.TailscaleName, vm.TailscaleIP = 512, "demo", "100.64.0.1"
	if err := p.store.UpdateInstance(ctx, vm); err != nil {
		t.Fatal(err)
	}
	p.vmRunner = offsiteRunner{&volumeTestRunner{cleanupRunner: p.vmRunner.(cleanupRunner), data: strings.Repeat("C", 512)}}
	for _, id := range []string{"live", "offline", "raw", "excluded"} {
		vol := filepath.Join(dir, "volumes", id)
		if err := os.MkdirAll(vol, 0770); err != nil {
			t.Fatal(err)
		}
		b := vmrunner.BlockVolume{Token: "claim-" + id, Storage: "fast", SizeBytes: 512}
		if id == "raw" {
			b.Storage, b.Device = "", "raw"
		}
		if err := writeBinding(vol, b); err != nil {
			t.Fatal(err)
		}
		if err := writeVolumePolicy(vol, map[string]string{"offline": "offline", "excluded": "exclude"}[id]); err != nil {
			t.Fatal(err)
		}
	}
	writeVolumeFixture(t, dir, "volumes/db/data.img", "D")
	writeVolumeFixture(t, dir, "volumes/db/backup.img", "B")
	writeVolumeFixture(t, dir, "volumes/db/attached", "")
	// Local and offsite backups must both copy offline LVM disks without a snapshot.
	local := t.TempDir()
	manifest := backupManifest{Instance: vm}
	_, err = p.backupVolumes(ctx, &manifest, local)
	if err != nil {
		t.Fatal(err)
	}
	checkVolumeFixture(t, local, "volumes/offline/data.img", "C")
	for _, v := range manifest.Volumes {
		if v.BackupPolicy != "" || v.Block.Token != "" || v.Backup || v.ID == "excluded" {
			t.Fatalf("host-local state in backup: %+v", v)
		}
	}

	disks := map[string][]byte{}
	metadata, err := p.CaptureOffsite(ctx, vm.Name, nil, func(id string, size int64, stream func(context.Context, io.Writer) error) error {
		if id == "rootfs" {
			writeVolumeFixture(t, dir, "disk/rootfs.img", "X")
			writeVolumeFixture(t, dir, "volumes/db/data.img", "X")
		}
		var buf bytes.Buffer
		if err := stream(ctx, &buf); err != nil {
			return err
		}
		if int64(buf.Len()) != size || disks[id] != nil {
			t.Fatalf("invalid disk %q (%d bytes)", id, buf.Len())
		}
		disks[id] = buf.Bytes()
		return nil
	})
	if err != nil || len(disks) != 5 || bytes.Contains(metadata, []byte("claim-")) {
		t.Fatal(string(metadata), err)
	}
	for _, pattern := range []string{"volumes/*/.backup-mirror", ".offsite-*"} {
		if matches, err := filepath.Glob(filepath.Join(dir, pattern)); err != nil || len(matches) != 0 {
			t.Fatal(matches, err)
		}
	}
	dst := volumeDestination(t)
	got, err := dst.RestoreOffsite(ctx, model.Actor{}, "copy", "", metadata, func(id string, size int64, w io.Writer) error {
		if size != int64(len(disks[id])) {
			return errors.New("wrong disk size")
		}
		_, err := w.Write(disks[id])
		return err
	})
	if err != nil || got.Name != "copy" || got.ID == vm.ID || got.State != model.StateStopped || got.GuestNetwork != model.GuestNetworkHost || got.TailscaleName != "" || got.TailscaleIP != "" {
		t.Fatal(got, err)
	}
	want := []VolumeInfo{{ID: "db", Attached: true, SizeBytes: 512}, {ID: "live", SizeBytes: 512}, {ID: "offline", SizeBytes: 512}, {ID: "raw", SizeBytes: 512}}
	if vs, err := dst.ListVolumes(got.Name); err != nil || !slices.Equal(vs, want) {
		t.Fatal(vs, err)
	}
	root := filepath.Join(dst.cfg.InstancesDir(), got.Name)
	checkVolumeFixture(t, root, "disk/rootfs.img", "R")
	for id, value := range map[string]string{"db": "D", "live": "L", "offline": "C", "raw": "C"} {
		checkVolumeFixture(t, root, "volumes/"+id+"/data.img", value)
	}
}

func TestOffsiteRestoreRefusesOverwriteAndRollsBack(t *testing.T) {
	ctx := t.Context()
	p := volumeDestination(t)
	vm := provisionTestInstance(p.cfg, "demo", model.StateFailed, time.Now())
	vm.RootFSSizeBytes = 512
	if err := p.store.CreateInstance(ctx, vm); err != nil {
		t.Fatal(err)
	}
	metadata, err := json.Marshal(portableManifestFromInstance(time.Now(), vm))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"demo", "", "../other"} {
		if _, err := p.RestoreOffsite(ctx, model.Actor{}, name, "", metadata, func(string, int64, io.Writer) error {
			t.Fatal("loaded before admission")
			return nil
		}); err == nil {
			t.Fatal("accepted destination", name)
		}
	}
	for _, n := range []int{511, 512, 513} {
		_, err := p.RestoreOffsite(ctx, model.Actor{}, "copy", "", metadata, func(_ string, _ int64, w io.Writer) error {
			_, err := w.Write(make([]byte, n))
			if n == 512 {
				return io.EOF // Verification failed after delivering the entire payload.
			}
			return err
		})
		if err == nil || n == 512 && !errors.Is(err, io.EOF) {
			t.Fatal(n, err)
		}
		if _, found, err := p.store.FindInstance(ctx, "copy"); found || err != nil {
			t.Fatal("unexpected reservation", err)
		}
		if err := absentPath(filepath.Join(p.cfg.InstancesDir(), "copy")); err != nil {
			t.Fatal(err)
		}
	}
}

type preflightRunner struct {
	offsiteRunner
	err error
}

func (r preflightRunner) CheckSnapshotBlocks(_ context.Context, name string, qs []vmrunner.BlockRequest) error {
	if name != "demo" || len(qs) != 1 || qs[0].ID != "live" || qs[0].Block.Token != "claim-live" {
		return errors.New("wrong preflight group")
	}
	return r.err
}

func TestOffsiteSnapshotPreflightBeforeFreeze(t *testing.T) {
	p, dir := volumeBackupFixture(t)
	ctx := t.Context()
	vm, err := p.store.GetInstance(ctx, "demo")
	if err != nil {
		t.Fatal(err)
	}
	vm.State, vm.FirecrackerPID, vm.RootFSSizeBytes = model.StateReady, os.Getpid(), 512
	if err := p.store.UpdateInstance(ctx, vm); err != nil {
		t.Fatal(err)
	}
	vol := filepath.Join(dir, "volumes", "live")
	if err := os.MkdirAll(vol, 0770); err != nil {
		t.Fatal(err)
	}
	if err := writeBinding(vol, vmrunner.BlockVolume{Token: "claim-live", Storage: "fast", SizeBytes: 512}); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "frozen")
	hook := []string{"/bin/sh", "-c", `echo frozen > "$1"; echo FROZEN; read -r request && echo THAWED`, "hook", marker}
	runner := offsiteRunner{&volumeTestRunner{cleanupRunner: p.vmRunner.(cleanupRunner)}}
	denied := errors.New("snapshot group too large")
	p.vmRunner = preflightRunner{runner, denied}
	if _, err := p.CaptureOffsite(ctx, vm.Name, hook, nil); !errors.Is(err, denied) {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("freeze hook ran before admission", err)
	}
	p.vmRunner = preflightRunner{runner, nil}
	_, err = p.CaptureOffsite(ctx, vm.Name, hook, func(_ string, _ int64, stream func(context.Context, io.Writer) error) error {
		return stream(ctx, io.Discard)
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatal("missing freeze after successful admission", err)
	}
}

func TestOffsiteFreezeWrapperTimeout(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := freezeGuest(ctx, "demo", []string{"/bin/sh", "-c", "sleep 5 & wait"})
	if !errors.Is(err, ErrThawUnconfirmed) || !errors.Is(ctx.Err(), context.DeadlineExceeded) || time.Since(start) > 3*time.Second {
		t.Fatal("wrapper descendant held the freeze pipe open", err, ctx.Err(), time.Since(start))
	}
}

func TestOffsiteThawAfterCloneFailure(t *testing.T) {
	p, _ := volumeBackupFixture(t)
	ctx := t.Context()
	vm, err := p.store.GetInstance(ctx, "demo")
	if err != nil {
		t.Fatal(err)
	}
	vm.State, vm.FirecrackerPID, vm.RootFSSizeBytes = model.StateReady, os.Getpid(), 512
	if err := p.store.UpdateInstance(ctx, vm); err != nil {
		t.Fatal(err)
	}
	cloneErr := errors.New("clone failed")
	reflinkCloneFile = func(context.Context, string, string) error { return cloneErr }
	for _, ack := range []string{"THAWED", "FAILED"} {
		hook := []string{"/bin/sh", "-c", `echo FROZEN; read -r request && test "$request" = THAW && echo "$1"`, "hook", ack}
		_, err := p.CaptureOffsite(ctx, vm.Name, hook, nil)
		if !errors.Is(err, cloneErr) || errors.Is(err, ErrThawUnconfirmed) != (ack != "THAWED") {
			t.Fatalf("ack %q: %v", ack, err)
		}
	}
}

func TestOffsiteCaptureRestrictions(t *testing.T) {
	p, dir := volumeBackupFixture(t)
	if _, err := p.CaptureOffsite(t.Context(), "demo", []string{"/freeze"}, nil); err == nil || !strings.Contains(err.Error(), "--freeze") {
		t.Fatal(err)
	}
	vm, err := p.store.GetInstance(t.Context(), "demo")
	if err != nil {
		t.Fatal(err)
	}
	vm.State, vm.FirecrackerPID, vm.RootFSSizeBytes = model.StateReady, os.Getpid(), 512
	if err := p.store.UpdateInstance(t.Context(), vm); err != nil {
		t.Fatal(err)
	}
	writeVolumeFixture(t, dir, "volumes/db/data.img", "D")
	if err := writeVolumePolicy(filepath.Join(dir, "volumes/db"), "offline"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.CaptureOffsite(t.Context(), "demo", nil, nil); err == nil || !strings.Contains(err.Error(), "must be stopped") {
		t.Fatal(err)
	}
	vm.Kind = model.KindOrb
	if err := p.store.UpdateInstance(t.Context(), vm); err != nil {
		t.Fatal(err)
	}
	if _, err := p.CaptureOffsite(t.Context(), "demo", nil, nil); err == nil || !strings.Contains(err.Error(), "Orbs") {
		t.Fatal(err)
	}
}
