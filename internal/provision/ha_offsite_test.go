package provision

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"srv/internal/config"
	"srv/internal/model"
	"srv/internal/offsite"
	"srv/internal/store"
	"srv/internal/vmrunner"
)

type haStreamRunner struct {
	cleanupRunner
	captures           int
	truncate           bool
	probeErr, finalErr error
}

func (r *haStreamRunner) BackupHA(_ context.Context, q vmrunner.HARequest, consume func(io.Reader) error) error {
	if consume == nil {
		return r.probeErr
	}
	if len(q.Disks) != 3 || q.Disks[1].Attached || !q.Disks[2].Attached {
		return errors.New("unexpected HA layout")
	}
	r.captures++
	var src io.Reader = strings.NewReader(strings.Repeat("R", 512) + strings.Repeat("C", 512) + strings.Repeat("D", 512))
	if r.truncate {
		src = io.LimitReader(src, 2*512+256)
	}
	return errors.Join(consume(src), r.finalErr)
}

func TestHAOffsiteRoundTrip(t *testing.T) {
	ctx := t.Context()
	p := volumeDestination(t)
	p.cfg.Hostname, p.cfg.HA = "a", &config.HA{}
	r := &haStreamRunner{}
	p.vmRunner = r
	vm := provisionTestInstance(p.cfg, "guest", model.StateStopped, time.Now())
	vm.ID, vm.BackupSeriesID, vm.RootFSSizeBytes = uuid.NewString(), uuid.NewString(), 512
	vm.TailscaleName, vm.TailscaleIP = "original", "100.64.0.1"
	if err := p.store.CreateInstance(ctx, vm); err != nil {
		t.Fatal(err)
	}
	op, _, err := p.store.BeginHAEnable(ctx, store.HAEnableRequest{ID: uuid.NewString(), Actor: "admin", Name: vm.Name, InstanceID: vm.ID, Source: "a", Target: "b", Topology: p.cfg.HA.Digest()})
	if err != nil {
		t.Fatal(err)
	}
	c, err := json.Marshal(haConfig{Name: vm.Name, ID: vm.ID, RootBytes: 512, BackupSeries: vm.BackupSeries(), Boot: haBoot{BackupPolicy: "daily"}})
	if err != nil {
		t.Fatal(err)
	}
	q := vmrunner.HARequest{Name: vm.Name, InstanceID: vm.ID, Generation: op.Generation, Set: vmrunner.HASet{ResourceID: op.ResourceID, Topology: op.Topology, ConfigHash: fmt.Sprintf("%x", sha256.Sum256(c))}}
	for _, id := range []string{vmrunner.RootClaimID(vm.ID), "cold", "data"} {
		q.Disks = append(q.Disks, vmrunner.HADisk{ID: id, Attached: id != "cold", Block: vmrunner.BlockVolume{SizeBytes: 512}})
		q.Set.Sizes = append(q.Set.Sizes, 512)
	}
	payload, err := json.Marshal(haEnvelope{Config: c, Request: q})
	if err != nil {
		t.Fatal(err)
	}
	cfg := offsite.Config{Directory: t.TempDir()}
	s, err := offsite.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	create := func(slot int64) (offsite.Info, error) {
		return p.CreateOffsite(ctx, vm, nil, s, "", offsite.CreateOptions{Slot: slot, PolicyHash: "daily", Incremental: true, ImageMode: "delta"})
	}
	if _, err := create(1); err == nil {
		t.Fatal("pending owner authorized")
	}
	for _, step := range []string{"reserved", "allocated", "configured", "ready", "bootstrap", "synced", "copied", "owned"} {
		phase := "running"
		if step == "owned" {
			phase = "completed"
		}
		op, err = p.store.AdvanceHA(ctx, op, step, phase, string(payload))
		if err != nil {
			t.Fatal(err)
		}
	}
	if p.CheckHAOffsitePolicy(ctx, vm, "changed") == nil {
		t.Fatal("changed policy accepted")
	}
	first, err := create(1)
	if err != nil || first.SourceBytes != 1536 || first.Series() != vm.BackupSeriesID {
		t.Fatal(first, err)
	}
	r.probeErr = errors.New("ownership lost")
	if _, err := create(1); err == nil {
		t.Fatal("slot replay without ownership")
	}
	r.probeErr = nil
	if replay, err := create(1); err != nil || replay.ID != first.ID || r.captures != 1 {
		t.Fatal(replay, err)
	}
	r.finalErr = errors.New("lost final proof")
	if failed, err := create(2); !errors.Is(err, r.finalErr) || failed.ID != "" {
		t.Fatal(failed, err)
	}
	r.finalErr = nil
	r.truncate = true
	if failed, err := create(2); err == nil || failed.ID != "" {
		t.Fatal(failed, err)
	}
	r.truncate = false
	s, err = offsite.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if rows, err := s.List(ctx, vm.Name); err != nil || len(rows) != 1 || rows[0].ID != first.ID {
		t.Fatal(rows, err)
	}
	second, err := create(2)
	if err != nil || second.SourceBytes != 1536 || second.UploadedBytes != 0 || r.captures != 4 {
		t.Fatal(second, err)
	}
	dst := volumeDestination(t)
	err = s.Restore(ctx, second.ID, func(metadata json.RawMessage, load func(string, int64, io.Writer) error) error {
		if _, err := dst.RestoreOffsite(ctx, model.Actor{}, vm.Name, "", metadata, load); err == nil {
			return errors.New("accepted original name")
		}
		got, err := dst.RestoreOffsite(ctx, model.Actor{}, "copy", "", metadata, load)
		if err != nil {
			return err
		}
		if got.State != model.StateStopped || got.ID == vm.ID || got.BackupSeries() == vm.BackupSeries() || got.GuestNetwork != model.GuestNetworkExternalOnly || got.GuestMAC == vm.GuestMAC || got.TailscaleName != "" || got.TailscaleIP != "" || got.TailnetNodeID != "" {
			return errors.New("not an isolated restored guest")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(dst.cfg.InstancesDir(), "copy")
	checkVolumeFixture(t, root, "disk/rootfs.img", "R")
	checkVolumeFixture(t, root, "volumes/cold/data.img", "C")
	checkVolumeFixture(t, root, "volumes/data/data.img", "D")
	if vs, err := dst.ListVolumes("copy"); err != nil || !slices.Equal(vs, []VolumeInfo{{ID: "cold", SizeBytes: 512}, {ID: "data", SizeBytes: 512, Attached: true}}) {
		t.Fatal(vs, err)
	}
	p.cfg.Hostname = "b"
	if _, err := create(3); err == nil {
		t.Fatal("standby authorized")
	}
	p.cfg.Hostname = "a"
	vm.State = model.StateReady
	if err := p.store.UpdateInstance(ctx, vm); err != nil {
		t.Fatal(err)
	}
	if _, err := create(3); err == nil {
		t.Fatal("running owner authorized")
	}
}
