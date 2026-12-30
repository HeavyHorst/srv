package provision

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"
	"srv/internal/config"
	"srv/internal/format"
	"srv/internal/host"
	"srv/internal/model"
	"srv/internal/storage"
	"srv/internal/store"
	"srv/internal/vmrunner"
)

func TestHASwitchMaterializeAndReturn(t *testing.T) {
	testHAMaterialize(t, "")
}

func TestHATakeoverMaterialize(t *testing.T) {
	for _, stage := range []string{"normal", "before-root", "after-images", "before-commit", "after-commit"} {
		t.Run(stage, func(t *testing.T) { testHAMaterialize(t, stage) })
	}
}

func testHAMaterialize(t *testing.T, stage string) {
	takeover := stage != ""
	ctx := t.Context()
	cfg := loadProvisionTestConfig(t, nil)
	cfg.Hostname, cfg.HA, cfg.OutboundInterface = "b", &config.HA{}, "fixture0"
	if err := os.MkdirAll(cfg.InstancesDir(), 0700); err != nil {
		t.Fatal(err)
	}
	guest := provisionTestInstance(cfg, "demo", model.StateStopped, time.Now())
	// The normal takeover streams the complete fixture into a live backup.
	unit := int64(1 << 30)
	if stage == "normal" {
		unit = 4 << 20
		guest.RootFSSizeBytes = 4 * unit
	}
	cfg.BaseKernelPath, cfg.BaseInitrdPath = guest.KernelPath, guest.InitrdPath
	templateTestBootFiles(t, guest)
	runner := &bootReportRunner{serial: guest.SerialLogPath, report: true}
	memory := int64(16 << 30)
	p := &Provisioner{cfg: cfg, store: newProvisionTestStore(t, cfg), vmRunner: runner, networkHelper: noopNetworkHelper{},
		readHostMemoryBytes: func() (int64, error) { return memory, nil },
		readFilesystemUsage: func(string) (host.FilesystemUsage, error) { return host.FilesystemUsage{Available: 2 << 30}, nil }}
	c := haConfig{Version: 1, ID: uuid.NewString(), Name: guest.Name, Owner: guest.CreatedByUser, Image: guest.ImageName(),
		VCPUs: guest.VCPUCount, MemoryMiB: guest.MemoryMiB, RootBytes: guest.RootFSSizeBytes,
		GuestNetwork: model.GuestNetworkHost, MAC: guest.GuestMAC, CIDR: guest.NetworkCIDR, Host: guest.HostAddr, Guest: guest.GuestAddr, Gateway: guest.GatewayAddr,
		BackupSeries: uuid.NewString(), Policy: store.VMPolicy{Restart: "always", ShutdownSeconds: 45}}
	guest.GuestNetwork = c.GuestNetwork
	var err error
	if c.Boot, err = p.haBoot(ctx, guest); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	disks := []vmrunner.HADisk{
		{ID: vmrunner.RootClaimID(c.ID), Attached: true, Block: vmrunner.BlockVolume{SizeBytes: c.RootBytes}},
		{ID: "archive", Block: vmrunner.BlockVolume{SizeBytes: unit}},
		{ID: "db", Attached: true, Block: vmrunner.BlockVolume{SizeBytes: 2 * unit}},
	}
	payload, err := json.Marshal(haEnvelope{Config: data, Request: vmrunner.HARequest{Disks: disks}})
	if err != nil {
		t.Fatal(err)
	}
	op := store.HAOperation{HAEnableRequest: store.HAEnableRequest{ID: uuid.NewString(), Actor: "node:a", InstanceID: c.ID, Name: c.Name, Source: "a", Target: "b", Topology: cfg.HA.Digest()}, ResourceID: uuid.NewString(), Action: "enable", Generation: 1}
	if err := p.store.BeginHAStandby(ctx, op, store.HAStandbyIdentity{CIDR: c.CIDR, MAC: c.MAC, BackupSeries: c.BackupSeries}); err != nil {
		t.Fatal(err)
	}
	op, err = p.store.HAForName(ctx, c.Name)
	if err != nil {
		t.Fatal(err)
	}
	advance := func(step, phase string) {
		t.Helper()
		op, err = p.store.AdvanceHA(ctx, op, step, phase, string(payload))
		if err != nil {
			t.Fatal(err)
		}
	}
	begin := func() {
		t.Helper()
		op, _, err = p.store.BeginHATransition(ctx, op, uuid.NewString(), "ops", "switch")
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, step := range []string{"reserved", "allocated", "configured", "ready"} {
		advance(step, "running")
	}
	advance("standby", "completed")
	if err := p.CheckHASwitch(ctx, data, disks); err != nil {
		t.Fatal(err)
	}
	disks[1].Block.Token = uuid.NewString()
	if p.CheckHASwitch(ctx, data, disks) == nil {
		t.Fatal("accepted a peer claim")
	}
	disks[1].Block.Token = ""
	if !takeover {
		begin()
	} else {
		original := verifyHASwitchStore
		t.Cleanup(func() { verifyHASwitchStore = original })
		unavailable := errors.New("archive unavailable")
		calls := 0
		verifyHASwitchStore = func(_ context.Context, name, policy string) error {
			calls++
			if name != c.Name || policy != c.Boot.BackupPolicy {
				t.Fatal("wrong archive binding", name, policy)
			}
			return unavailable
		}
		if err := p.CheckHASwitch(ctx, data, disks); !errors.Is(err, unavailable) {
			t.Fatal("planned switch must verify archive identity", err)
		}
		t.Cleanup(func() {
			if calls != 1 {
				t.Errorf("archive checks: got %d, want only the planned switch", calls)
			}
		})
		if err := p.CheckHATakeover(ctx, op, data, disks); err != nil {
			t.Fatal("takeover preparation with unavailable archive", err)
		}
		changed := c
		changed.Boot.BackupPolicy = strings.Repeat("a", 64)
		bad, err := json.Marshal(changed)
		if err != nil {
			t.Fatal(err)
		}
		if err := p.CheckHATakeover(ctx, op, bad, disks); err == nil || !strings.Contains(err.Error(), "backup policy differ") {
			t.Fatal("expected local policy mismatch", err)
		}
	}
	dir := filepath.Dir(guest.SerialLogPath)
	if p.MaterializeHA(ctx, op, data, disks) == nil || absentPath(dir) != nil {
		t.Fatal("created images before preparation")
	}
	limit := vmrunner.FixedMemoryLimitBytes(c.MemoryMiB)
	memory = hostMemoryReserveMiB*format.MiB + limit
	checkReserved := func(want int64) {
		t.Helper()
		if got, err := p.totalReservedHostMemoryBytes(ctx, ""); err != nil || got != want {
			t.Fatalf("%s: reserved %d, want %d: %v", op.Step, got, want, err)
		}
	}
	prepare := func() {
		t.Helper()
		checkReserved(0)
		pool := make(chan error, 1)
		err := p.PrepareHASwitch(ctx, data, disks, func() error {
			if p.admissionMu.TryLock() {
				p.admissionMu.Unlock()
				return errors.New("admission unlocked before prepared commit")
			}
			go func() {
				_, err := p.CreateMemoryPool(ctx, "competing", model.Actor{UserLogin: "alice"}, format.MiB)
				pool <- err
			}()
			advance("prepared", "running")
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := <-pool; err == nil || !strings.Contains(err.Error(), "insufficient host memory") {
			t.Fatal("competing pool admission:", err)
		}
		checkReserved(limit)
	}
	if takeover {
		op, err = p.store.BeginHATakeover(ctx, op, uuid.NewString(), "ops")
		if err != nil || p.MaterializeHA(ctx, op, data, disks) == nil {
			t.Fatal("expected fenced standby", err)
		}
		if err := p.CheckHATakeover(ctx, op, data, disks); err != nil {
			t.Fatal("fencing preflight with unavailable archive", err)
		}
		checkReserved(limit)
		q := vmrunner.HARequest{Name: c.Name, InstanceID: c.ID, Generation: op.Generation + 1, OperationID: op.ID, Disks: disks, TakeoverBoot: uuid.NewString(),
			Set: vmrunner.HASet{ResourceID: op.ResourceID, Topology: op.Topology, Source: 1, ConfigHash: fmt.Sprintf("%x", sha256.Sum256(data))}}
		for _, disk := range disks {
			q.Set.Sizes = append(q.Set.Sizes, disk.Block.SizeBytes)
		}
		payload, err = json.Marshal(haEnvelope{Config: data, Request: q})
		if err != nil {
			t.Fatal(err)
		}
		op, err = p.store.PromoteHATakeover(ctx, op, string(payload))
		if err != nil {
			t.Fatal(err)
		}
		checkReserved(limit)
	} else {
		prepare()
	}
	if err := os.WriteFile(dir, []byte("foreign"), 0600); err != nil {
		t.Fatal(err)
	}
	if p.MaterializeHA(ctx, op, data, disks) == nil {
		t.Fatal("adopted a foreign path")
	}
	if got, err := os.ReadFile(dir); err != nil || string(got) != "foreign" {
		t.Fatal("changed a foreign path", err)
	}
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	if takeover && stage != "normal" {
		testHAInterruptedMaterialization(t, stage, p, op, dir, data, disks)
	}
	if err := p.MaterializeHA(ctx, op, data, disks); err != nil {
		t.Fatal(err)
	}
	inst, err := p.store.GetInstance(ctx, c.Name)
	if err != nil || inst.State != model.StateStopped || inst.TapDevice != tapName(c.Name) || inst.RootFSPath != guest.RootFSPath || inst.SocketPath != guest.SocketPath {
		t.Fatal(inst, err)
	}
	if got, err := p.HAConfig(ctx, inst, true); err != nil || !bytes.Equal(got, data) {
		t.Fatal("guest identity, policy or artifacts changed", string(got), err)
	}
	volumes, err := p.ListVolumes(c.Name)
	if err != nil || len(volumes) != 2 || volumes[0].Attached || !volumes[1].Attached {
		t.Fatal(volumes, err)
	}
	for i, path := range []string{inst.RootFSPath, filepath.Join(dir, "volumes/archive/data.img"), filepath.Join(dir, "volumes/db/data.img")} {
		st, err := os.Lstat(path)
		if err != nil || !st.Mode().IsRegular() || st.Size() != disks[i].Block.SizeBytes || st.Sys().(*syscall.Stat_t).Nlink != 1 || st.Sys().(*syscall.Stat_t).Blocks != 0 {
			t.Fatal("not a private sparse image", st, err)
		}
	}
	if _, err := p.Start(ctx, c.Name); !errors.Is(err, ErrStartRejected) {
		t.Fatal("started before ownership", err)
	}
	if takeover {
		if p.StartHASwitch(ctx, op) == nil {
			t.Fatal("takeover used switch start")
		}
		p.vmRunner = &haStreamRunner{}
		if _, err := p.haOffsite(ctx, inst, nil); err == nil {
			t.Fatal("backup before ownership")
		}
		advance("owned", "completed")
		checkReserved(0)
		h, err := p.haOffsite(ctx, inst, nil)
		if err != nil || h == nil || h.inst.BackupSeries() != c.BackupSeries || h.q.Generation != op.Generation || h.q.TakeoverBoot == "" {
			t.Fatal("lost takeover backup binding", err)
		}
		p.vmRunner = runner
		if err := p.RestoreInstance(ctx, c.Name); err != nil || len(runner.starts) != 0 {
			t.Fatal("automatic start after takeover", err)
		}
		if _, err := p.Start(ctx, c.Name); err != nil || len(runner.starts) != 1 || runner.starts[0].HAGeneration != op.Generation {
			t.Fatal("explicit takeover start", err)
		}
		if stage == "normal" {
			testLiveBackupAfterTakeover(t, p, runner, c.Name)
		}
		return
	}
	advance("acquiring", "running")
	checkReserved(limit)
	advance("owned", "completed")
	checkReserved(0)
	if _, err := p.Start(ctx, c.Name); err != nil {
		t.Fatal(err)
	}
	begin()
	stale := op
	advance("releasing", "running")
	if _, err := p.Stop(ctx, c.Name); err == nil {
		t.Fatal("ordinary stop during release")
	}
	if _, err := p.StopHASwitch(ctx, stale); err == nil || len(runner.stops) != 0 {
		t.Fatal("stale stop during release")
	}
	if stopped, err := p.StopHASwitch(ctx, op); err != nil || stopped.State != model.StateStopped || len(runner.stops) != 1 {
		t.Fatal(stopped, err)
	}
	advance("released", "running")
	advance("standby", "completed")
	begin()
	memory--
	if p.PrepareHASwitch(ctx, data, disks, func() error {
		t.Fatal("committed with insufficient memory")
		return nil
	}) == nil {
		t.Fatal("ignored return capacity")
	}
	memory++
	prepare()
	if err := p.MaterializeHA(ctx, op, data, disks); err != nil {
		t.Fatal(err)
	}
	if err := p.store.SetVMPolicy(ctx, c.ID, store.VMPolicy{Restart: "no"}); err != nil {
		t.Fatal(err)
	}
	if p.MaterializeHA(ctx, op, data, disks) == nil {
		t.Fatal("accepted standby configuration drift")
	}
	if err := p.store.SetVMPolicy(ctx, c.ID, c.Policy); err != nil {
		t.Fatal(err)
	}
	advance("acquiring", "running")
	advance("starting", "running")
	checkReserved(limit)
	if err := p.StartHASwitch(ctx, op); err != nil {
		t.Fatal(err)
	}
	checkReserved(limit)
	advance("owned", "completed")
	checkReserved(limit)
}

func testHAInterruptedMaterialization(t *testing.T, stage string, p *Provisioner, op store.HAOperation, dir string, data []byte, disks []vmrunner.HADisk) {
	ctx := t.Context()
	if p.CheckHATakeover(ctx, op, data, disks) == nil {
		t.Fatal("recovery preflight accepted running operation")
	}
	switch stage {
	case "before-root", "after-images":
		create, inspect := storage.CreateSubvolume, storage.InspectSubvolume
		var scratch string
		storage.CreateSubvolume = func(ctx context.Context, path string) error {
			scratch = filepath.Dir(path)
			if stage == "before-root" {
				return context.Canceled
			}
			return create(ctx, path)
		}
		storage.InspectSubvolume = func(context.Context, string) (storage.SubvolumeIdentity, error) {
			return storage.SubvolumeIdentity{}, context.Canceled
		}
		err := p.MaterializeHA(ctx, op, data, disks)
		storage.CreateSubvolume, storage.InspectSubvolume = create, inspect
		if !errors.Is(err, context.Canceled) || scratch == "" || absentPath(dir) != nil {
			t.Fatal("partial tree published", scratch, err)
		}
		if stage == "after-images" {
			if _, err := os.Stat(filepath.Join(scratch, "volumes/db/data.img")); err != nil {
				t.Fatal(err)
			}
		}
		// Even a directory left behind by this operation is not a receipt.
		foreign := filepath.Join(scratch, "foreign")
		if err := os.WriteFile(foreign, []byte("keep"), 0600); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if got, err := os.ReadFile(foreign); err != nil || string(got) != "keep" {
				t.Error("retry changed abandoned staging tree", err)
			}
		})
	case "before-commit":
		if err := publishHATakeover(ctx, dir, op, disks); err != nil {
			t.Fatal(err)
		}
	case "after-commit":
		if err := p.MaterializeHA(ctx, op, data, disks); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.store.InterruptHA(ctx); err != nil {
		t.Fatal(err)
	}
	interrupted, err := p.store.HAForName(ctx, op.Name)
	if err != nil || interrupted.Phase != "recovery_required" || interrupted.Step != "promoting" {
		t.Fatal(interrupted, err)
	}
	if stage == "before-commit" {
		if p.CheckHASwitch(ctx, data, disks) == nil {
			t.Fatal("ordinary preflight adopted a published takeover")
		}
		other := op
		other.ID = uuid.NewString()
		if _, err := publishedHATakeover(ctx, dir, other); err == nil {
			t.Fatal("another operation adopted a published takeover")
		}
		if err := os.Rename(dir, dir+".owned"); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := createHAReturnImages(ctx, dir, disks); err != nil {
			t.Fatal(err)
		}
		if p.CheckHATakeover(ctx, interrupted, data, disks) == nil {
			t.Fatal("accepted identical layout without publication receipt")
		}
		var seal [sha256.Size]byte
		if _, err := unix.Lgetxattr(dir+".owned", haTakeoverAttribute, seal[:]); err != nil {
			t.Fatal(err)
		}
		if err := unix.Lsetxattr(dir, haTakeoverAttribute, seal[:], unix.XATTR_CREATE); err != nil {
			t.Fatal(err)
		}
		if p.CheckHATakeover(ctx, interrupted, data, disks) == nil {
			t.Fatal("accepted copied receipt on foreign tree")
		}
		if err := os.Rename(dir, dir+".foreign"); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(dir+".owned", dir); err != nil {
			t.Fatal(err)
		}
		image := filepath.Join(dir, "volumes/db/data.img")
		if err := os.Rename(image, image+".saved"); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(image+".saved", image); err != nil {
			t.Fatal(err)
		}
		if p.CheckHATakeover(ctx, interrupted, data, disks) == nil {
			t.Fatal("accepted substituted image")
		}
		if err := os.Rename(image+".saved", image); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.CheckHATakeover(ctx, interrupted, data, disks); err != nil {
		t.Fatal(err)
	}
	if p.MaterializeHA(ctx, interrupted, data, disks) == nil {
		t.Fatal("materialized without resumed operation")
	}
	if resumed, err := p.store.ResumeHATakeover(ctx, interrupted); err != nil || resumed != op {
		t.Fatal("resume changed operation", resumed, err)
	}
}
