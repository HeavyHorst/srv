package provision

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"srv/internal/config"
	"srv/internal/format"
	"srv/internal/host"
	"srv/internal/model"
	"srv/internal/store"
	"srv/internal/vmrunner"
)

func TestHASwitchMaterializeAndReturn(t *testing.T) {
	ctx := t.Context()
	cfg := loadProvisionTestConfig(t, nil)
	cfg.Hostname, cfg.HA, cfg.OutboundInterface = "b", &config.HA{}, "fixture0"
	if err := os.MkdirAll(cfg.InstancesDir(), 0700); err != nil {
		t.Fatal(err)
	}
	guest := provisionTestInstance(cfg, "demo", model.StateStopped, time.Now())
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
		{ID: "archive", Block: vmrunner.BlockVolume{SizeBytes: 1 << 30}},
		{ID: "db", Attached: true, Block: vmrunner.BlockVolume{SizeBytes: 2 << 30}},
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
	begin()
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
	prepare()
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
