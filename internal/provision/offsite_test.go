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

	"srv/internal/model"
	"srv/internal/vmrunner"
)

type offsiteRunner struct{ *volumeTestRunner }

func (r offsiteRunner) SnapshotBlock(_ context.Context, q vmrunner.BlockRequest, w io.Writer) error {
	if q.Name != "demo" || q.ID != "live" || q.Block.Token != "claim-live" {
		return errors.New("wrong snapshot claim")
	}
	_, err := io.WriteString(w, strings.Repeat("L", 512))
	return err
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
	volumes, err := p.backupVolumes(ctx, vm.Name, local)
	if err != nil {
		t.Fatal(err)
	}
	checkVolumeFixture(t, local, "volumes/offline/data.img", "C")
	for _, v := range volumes {
		if v.BackupPolicy != "" || v.Block.Token != "" || v.Backup || v.ID == "excluded" {
			t.Fatalf("host-local state in backup: %+v", v)
		}
	}

	disks := map[string][]byte{}
	metadata, err := p.CaptureOffsite(ctx, vm.Name, nil, func(id string, size int64, native bool, stream func(context.Context, io.Writer) error) error {
		if native != (id == "volume-raw" || id == "volume-live" || id == "volume-offline") {
			t.Fatalf("%s: native=%t", id, native)
		}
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
	got, err := dst.RestoreOffsite(ctx, model.Actor{}, "copy", metadata, func(id string, size int64, w io.Writer) error {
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
		if _, err := p.RestoreOffsite(ctx, model.Actor{}, name, metadata, func(string, int64, io.Writer) error {
			t.Fatal("loaded before admission")
			return nil
		}); err == nil {
			t.Fatal("accepted destination", name)
		}
	}
	for _, n := range []int{511, 512, 513} {
		_, err := p.RestoreOffsite(ctx, model.Actor{}, "copy", metadata, func(_ string, _ int64, w io.Writer) error {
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
