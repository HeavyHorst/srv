package provision

import (
	"archive/tar"
	"bytes"
	"context"
	cryptorand "crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"hegel.dev/go/hegel"
	"tailscale.com/client/tailscale/v2"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/tailcfg"
	"tailscale.com/types/key"

	"srv/internal/config"
	"srv/internal/format"
	"srv/internal/host"
	"srv/internal/model"
	"srv/internal/nethelper"
	"srv/internal/storage"
	"srv/internal/store"
	"srv/internal/vmrunner"
)

func TestPrepareInstanceDirAllowsReuseOfFailedAndDeletedInstances(t *testing.T) {
	tests := []struct {
		name  string
		state string
	}{
		{name: "failed", state: model.StateFailed},
		{name: "deleted", state: model.StateDeleted},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			cfg := loadProvisionTestConfig(t, map[string]string{
				"SRV_VM_NETWORK_CIDR": "10.0.0.0/29",
			})
			st := newProvisionTestStore(t, cfg)
			p := &Provisioner{cfg: cfg, log: slog.New(slog.NewTextHandler(io.Discard, nil)), store: st, vmRunner: noopVMRunner{}}

			inst := provisionTestInstance(cfg, "demo", tt.state, time.Date(2026, time.March, 29, 12, 0, 0, 0, time.UTC))
			if tt.state == model.StateDeleted {
				deletedAt := inst.CreatedAt.Add(10 * time.Minute)
				inst.DeletedAt = &deletedAt
			}
			if err := st.CreateInstance(ctx, inst); err != nil {
				t.Fatalf("CreateInstance: %v", err)
			}

			stalePath := filepath.Join(cfg.InstancesDir(), inst.Name, "stale.txt")
			if err := os.MkdirAll(filepath.Dir(stalePath), 0o755); err != nil {
				t.Fatalf("MkdirAll: %v", err)
			}
			if err := os.WriteFile(stalePath, []byte("old"), 0o644); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}

			instanceDir, err := p.prepareInstanceDir(ctx, inst.Name)
			if err != nil {
				t.Fatalf("prepareInstanceDir: %v", err)
			}
			if instanceDir != filepath.Join(cfg.InstancesDir(), inst.Name) {
				t.Fatalf("prepareInstanceDir returned %q, want %q", instanceDir, filepath.Join(cfg.InstancesDir(), inst.Name))
			}
			if _, err := os.Stat(instanceDir); err != nil {
				t.Fatalf("instance dir missing after prepare: %v", err)
			}
			if _, err := os.Stat(stalePath); !os.IsNotExist(err) {
				t.Fatalf("stale file should be removed, stat err = %v", err)
			}

			_, found, err := st.FindInstance(ctx, inst.Name)
			if err != nil {
				t.Fatalf("FindInstance: %v", err)
			}
			if found {
				t.Fatalf("old metadata row still present after prepare")
			}
		})
	}
}

func TestPrepareInstanceDirRejectsActiveOrOrphanedNames(t *testing.T) {
	ctx := context.Background()
	cfg := loadProvisionTestConfig(t, nil)
	st := newProvisionTestStore(t, cfg)
	p := &Provisioner{
		cfg:                 cfg,
		log:                 slog.New(slog.NewTextHandler(io.Discard, nil)),
		store:               st,
		readFilesystemUsage: host.DefaultReadFilesystemUsage,
	}

	active := provisionTestInstance(cfg, "busy", model.StateReady, time.Date(2026, time.March, 29, 12, 0, 0, 0, time.UTC))
	if err := st.CreateInstance(ctx, active); err != nil {
		t.Fatalf("CreateInstance(active): %v", err)
	}

	if _, err := p.prepareInstanceDir(ctx, active.Name); err == nil || !strings.Contains(err.Error(), `instance "busy" already exists with state ready`) {
		t.Fatalf("prepareInstanceDir(active) error = %v", err)
	}

	orphanDir := filepath.Join(cfg.InstancesDir(), "orphan")
	if err := os.MkdirAll(orphanDir, 0o755); err != nil {
		t.Fatalf("MkdirAll(orphan): %v", err)
	}
	if _, err := p.prepareInstanceDir(ctx, "orphan"); err == nil || !strings.Contains(err.Error(), `instance "orphan" already exists on disk`) {
		t.Fatalf("prepareInstanceDir(orphan) error = %v", err)
	}
}

func TestInstanceDirRejectsUnsafeNames(t *testing.T) {
	cfg := loadProvisionTestConfig(t, nil)
	p := &Provisioner{cfg: cfg}

	if got, err := p.instanceDir("demo"); err != nil || got != filepath.Join(cfg.InstancesDir(), "demo") {
		t.Fatalf("instanceDir(demo) = (%q, %v)", got, err)
	}

	for _, name := range []string{"", ".", "..", "nested/demo", "../escape"} {
		if _, err := p.instanceDir(name); err == nil {
			t.Fatalf("instanceDir(%q) unexpectedly succeeded", name)
		}
	}
}

func TestRemoveInstanceDirDeletesOnlyCanonicalPath(t *testing.T) {
	cfg := loadProvisionTestConfig(t, nil)
	p := &Provisioner{cfg: cfg}

	instanceDir := filepath.Join(cfg.InstancesDir(), "demo")
	outsideDir := filepath.Join(t.TempDir(), "outside")
	if err := os.MkdirAll(instanceDir, 0o755); err != nil {
		t.Fatalf("MkdirAll(instanceDir): %v", err)
	}
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatalf("MkdirAll(outsideDir): %v", err)
	}
	if err := os.WriteFile(filepath.Join(instanceDir, "rootfs.img"), []byte("vm"), 0o644); err != nil {
		t.Fatalf("WriteFile(instance rootfs): %v", err)
	}
	outsideFile := filepath.Join(outsideDir, "keep.txt")
	if err := os.WriteFile(outsideFile, []byte("keep"), 0o644); err != nil {
		t.Fatalf("WriteFile(outside): %v", err)
	}

	if err := p.removeInstanceDir("demo"); err != nil {
		t.Fatalf("removeInstanceDir(): %v", err)
	}
	if _, err := os.Stat(instanceDir); !os.IsNotExist(err) {
		t.Fatalf("instance dir should be removed, stat err = %v", err)
	}
	if _, err := os.Stat(outsideFile); err != nil {
		t.Fatalf("outside file should remain, stat err = %v", err)
	}
	if err := p.removeInstanceDir("../escape"); err == nil {
		t.Fatalf("removeInstanceDir() accepted traversal name")
	}
	if _, err := os.Stat(outsideFile); err != nil {
		t.Fatalf("outside file should still remain after rejected traversal, stat err = %v", err)
	}
}

func TestDeleteDoesNotMarkInstanceDeletedWhenDiskCleanupFails(t *testing.T) {
	ctx := context.Background()
	cfg := loadProvisionTestConfig(t, nil)
	st := newProvisionTestStore(t, cfg)
	p := &Provisioner{
		cfg:      cfg,
		log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
		store:    st,
		vmRunner: noopVMRunner{},
	}
	p.networkHelper = noopNetworkHelper{}
	p.SetCleanup("backend", func(context.Context, model.Instance) error { return nil })

	inst := provisionTestInstance(cfg, "demo", model.StateStopped, time.Date(2026, time.March, 29, 12, 0, 0, 0, time.UTC))
	if err := os.MkdirAll(filepath.Dir(inst.RootFSPath), 0o755); err != nil {
		t.Fatalf("MkdirAll(instance dir): %v", err)
	}
	if err := os.WriteFile(inst.RootFSPath, []byte("vm"), 0o644); err != nil {
		t.Fatalf("WriteFile(rootfs): %v", err)
	}
	backup := filepath.Join(cfg.BackupsDir(), inst.Name, "retained", "rootfs.img")
	if err := os.MkdirAll(filepath.Dir(backup), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(backup, []byte("ordinary VM backup"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateInstance(ctx, inst); err != nil {
		t.Fatalf("CreateInstance(): %v", err)
	}

	oldRemoveTree := removeTree
	removeTree = func(context.Context, string) error {
		return errors.New("disk busy")
	}
	t.Cleanup(func() {
		removeTree = oldRemoveTree
	})

	deletedInst, err := p.Delete(ctx, inst.Name)
	if err == nil || !strings.Contains(err.Error(), `remove instance directory for "demo"`) {
		t.Fatalf("Delete() error = %v", err)
	}
	if deletedInst.State != model.StateDeleting {
		t.Fatalf("Delete() state = %q, want %q", deletedInst.State, model.StateDeleting)
	}
	if deletedInst.DeletedAt != nil {
		t.Fatalf("Delete() DeletedAt = %v, want nil", deletedInst.DeletedAt)
	}
	if !strings.Contains(deletedInst.LastError, "delete failed:") {
		t.Fatalf("Delete() LastError = %q", deletedInst.LastError)
	}

	stored, getErr := st.GetInstance(ctx, inst.Name)
	if getErr != nil {
		t.Fatalf("GetInstance(): %v", getErr)
	}
	if stored.State != model.StateDeleting {
		t.Fatalf("stored state = %q, want %q", stored.State, model.StateDeleting)
	}
	if stored.DeletedAt != nil {
		t.Fatalf("stored DeletedAt = %v, want nil", stored.DeletedAt)
	}
	if !strings.Contains(stored.LastError, "delete failed:") {
		t.Fatalf("stored LastError = %q", stored.LastError)
	}
	if _, statErr := os.Stat(inst.RootFSPath); statErr != nil {
		t.Fatalf("rootfs should remain after failed delete, stat err = %v", statErr)
	}
	removeTree = oldRemoveTree
	deletedInst, err = p.Delete(ctx, inst.Name)
	if err != nil || deletedInst.State != model.StateDeleted {
		t.Fatalf("retry Delete(): %+v, %v", deletedInst, err)
	}
	if _, err := os.Stat(inst.RootFSPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("ordinary VM disk retained", err)
	}
	if data, err := os.ReadFile(backup); err != nil || string(data) != "ordinary VM backup" {
		t.Fatalf("ordinary VM backup changed: %q, %v", data, err)
	}
}

func TestAllocateNetworkSkipsDeletedSubnetsAndDetectsExhaustion(t *testing.T) {
	ctx := context.Background()
	cfg := loadProvisionTestConfig(t, map[string]string{
		"SRV_VM_NETWORK_CIDR": "10.0.0.0/29",
	})
	st := newProvisionTestStore(t, cfg)
	p := &Provisioner{
		cfg:                 cfg,
		log:                 slog.New(slog.NewTextHandler(io.Discard, nil)),
		store:               st,
		readFilesystemUsage: host.DefaultReadFilesystemUsage,
	}

	used := provisionTestInstance(cfg, "used", model.StateReady, time.Date(2026, time.March, 29, 12, 0, 0, 0, time.UTC))
	used.NetworkCIDR = "10.0.0.0/30"
	used.HostAddr = "10.0.0.1/30"
	used.GuestAddr = "10.0.0.2/30"
	used.GatewayAddr = "10.0.0.1"

	deleted := provisionTestInstance(cfg, "deleted", model.StateDeleted, used.CreatedAt.Add(time.Minute))
	deleted.NetworkCIDR = "10.0.0.4/30"
	deleted.HostAddr = "10.0.0.5/30"
	deleted.GuestAddr = "10.0.0.6/30"
	deleted.GatewayAddr = "10.0.0.5"
	deletedAt := deleted.CreatedAt.Add(time.Minute)
	deleted.DeletedAt = &deletedAt

	if err := st.CreateInstance(ctx, used); err != nil {
		t.Fatalf("CreateInstance(used): %v", err)
	}
	if err := st.CreateInstance(ctx, deleted); err != nil {
		t.Fatalf("CreateInstance(deleted): %v", err)
	}

	networkCIDR, hostAddr, guestAddr, gateway, err := p.allocateNetwork(ctx)
	if err != nil {
		t.Fatalf("allocateNetwork: %v", err)
	}
	if networkCIDR != "10.0.0.4/30" || hostAddr != "10.0.0.5/30" || guestAddr != "10.0.0.6/30" || gateway != "10.0.0.5" {
		t.Fatalf("allocateNetwork returned (%q, %q, %q, %q)", networkCIDR, hostAddr, guestAddr, gateway)
	}

	reusedDeleted := deleted
	reusedDeleted.State = model.StateReady
	reusedDeleted.UpdatedAt = reusedDeleted.UpdatedAt.Add(time.Minute)
	reusedDeleted.DeletedAt = nil
	if err := st.UpdateInstance(ctx, reusedDeleted); err != nil {
		t.Fatalf("UpdateInstance(reusedDeleted): %v", err)
	}

	if _, _, _, _, err := p.allocateNetwork(ctx); err == nil || !strings.Contains(err.Error(), "no free /30 network blocks remain") {
		t.Fatalf("allocateNetwork() exhaustion error = %v", err)
	}
}

func TestAllocateNetworkHegelFirstFreeSubnet(t *testing.T) {
	ctx := context.Background()
	cfg := loadProvisionTestConfig(t, map[string]string{
		"SRV_VM_NETWORK_CIDR": "10.42.0.0/27",
	})
	const slotCount = 8

	slotNetwork := func(slot int) string {
		return fmt.Sprintf("10.42.0.%d/30", slot*4)
	}
	slotHost := func(slot int) string {
		return fmt.Sprintf("10.42.0.%d", slot*4+1)
	}
	slotGuest := func(slot int) string {
		return fmt.Sprintf("10.42.0.%d", slot*4+2)
	}
	setNetworkSlot := func(inst *model.Instance, slot int) {
		inst.NetworkCIDR = slotNetwork(slot)
		inst.HostAddr = slotHost(slot) + "/30"
		inst.GuestAddr = slotGuest(slot) + "/30"
		inst.GatewayAddr = slotHost(slot)
	}

	t.Run("first free non-deleted slot", func(t *testing.T) {
		hegel.Test(t, func(ht *hegel.T) {
			activeMask := hegel.Draw(ht, hegel.Integers(0, (1<<slotCount)-1))
			deletedMask := hegel.Draw(ht, hegel.Integers(0, (1<<slotCount)-1))

			st, err := store.Open(filepath.Join(ht.TempDir(), "srv.db"))
			if err != nil {
				ht.Fatalf("store.Open: %v", err)
			}
			defer func() {
				if err := st.Close(); err != nil {
					ht.Fatalf("Store.Close: %v", err)
				}
			}()

			p := &Provisioner{cfg: cfg, log: slog.New(slog.NewTextHandler(io.Discard, nil)), store: st}
			createdAt := time.Date(2026, time.April, 26, 12, 0, 0, 0, time.UTC)
			for slot := 0; slot < slotCount; slot++ {
				if activeMask&(1<<slot) != 0 {
					inst := provisionTestInstance(cfg, fmt.Sprintf("active-%d", slot), model.StateReady, createdAt.Add(time.Duration(slot)*time.Second))
					setNetworkSlot(&inst, slot)
					if err := st.CreateInstance(ctx, inst); err != nil {
						ht.Fatalf("CreateInstance(active %d): %v", slot, err)
					}
				}
				if deletedMask&(1<<slot) != 0 {
					inst := provisionTestInstance(cfg, fmt.Sprintf("deleted-%d", slot), model.StateDeleted, createdAt.Add(time.Duration(slot+slotCount)*time.Second))
					setNetworkSlot(&inst, slot)
					deletedAt := inst.CreatedAt.Add(time.Minute)
					inst.DeletedAt = &deletedAt
					if err := st.CreateInstance(ctx, inst); err != nil {
						ht.Fatalf("CreateInstance(deleted %d): %v", slot, err)
					}
				}
			}

			firstFree := -1
			for slot := 0; slot < slotCount; slot++ {
				if activeMask&(1<<slot) == 0 {
					firstFree = slot
					break
				}
			}

			networkCIDR, hostAddr, guestAddr, gateway, err := p.allocateNetwork(ctx)
			if firstFree == -1 {
				if err == nil || !strings.Contains(err.Error(), "no free /30 network blocks remain") {
					ht.Fatalf("allocateNetwork(activeMask=%08b, deletedMask=%08b) error = %v", activeMask, deletedMask, err)
				}
				return
			}
			if err != nil {
				ht.Fatalf("allocateNetwork(activeMask=%08b, deletedMask=%08b): %v", activeMask, deletedMask, err)
			}
			wantNetwork := slotNetwork(firstFree)
			wantHost := slotHost(firstFree) + "/30"
			wantGuest := slotGuest(firstFree) + "/30"
			wantGateway := slotHost(firstFree)
			if networkCIDR != wantNetwork || hostAddr != wantHost || guestAddr != wantGuest || gateway != wantGateway {
				ht.Fatalf("allocateNetwork(activeMask=%08b, deletedMask=%08b) = (%q, %q, %q, %q), want (%q, %q, %q, %q)", activeMask, deletedMask, networkCIDR, hostAddr, guestAddr, gateway, wantNetwork, wantHost, wantGuest, wantGateway)
			}
		}, hegel.WithTestCases(100))
	})
}

func TestWriteMetadataFileRedactsAuthKey(t *testing.T) {
	cfg := loadProvisionTestConfig(t, nil)
	p := &Provisioner{cfg: cfg, log: slog.New(slog.NewTextHandler(io.Discard, nil)), store: newProvisionTestStore(t, cfg)}
	inst := provisionTestInstance(cfg, "demo", model.StateProvisioning, time.Date(2026, time.March, 29, 12, 0, 0, 0, time.UTC))

	if err := os.MkdirAll(filepath.Dir(inst.RootFSPath), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	bootstrap := guestBootstrap{
		Version:             1,
		Hostname:            "demo",
		TailscaleAuthKey:    "tskey-auth-secret",
		TailscaleControlURL: "https://control.example.com",
		TailscaleTags:       []string{"tag:microvm"},
		ZenGatewayPort:      11434,
	}

	if err := p.writeMetadataFile(inst, bootstrap); err != nil {
		t.Fatalf("writeMetadataFile: %v", err)
	}

	payload, err := os.ReadFile(filepath.Join(cfg.InstancesDir(), inst.Name, "meta.json"))
	if err != nil {
		t.Fatalf("ReadFile(meta.json): %v", err)
	}
	if strings.Contains(string(payload), bootstrap.TailscaleAuthKey) {
		t.Fatalf("metadata file leaked auth key: %s", payload)
	}

	var meta guestMetadata
	if err := json.Unmarshal(payload, &meta); err != nil {
		t.Fatalf("Unmarshal(meta.json): %v", err)
	}
	if meta.SRV.TailscaleAuthKey != "[redacted]" {
		t.Fatalf("TailscaleAuthKey = %q, want [redacted]", meta.SRV.TailscaleAuthKey)
	}
	if meta.SRV.ZenGatewayPort != 11434 {
		t.Fatalf("ZenGatewayPort = %d, want 11434", meta.SRV.ZenGatewayPort)
	}
	if meta.SRV.Hostname != "demo" || !reflect.DeepEqual(meta.SRV.TailscaleTags, []string{"tag:microvm"}) {
		t.Fatalf("unexpected metadata payload: %#v", meta)
	}
}

func TestCreateListAndRestoreBackup(t *testing.T) {
	ctx := context.Background()
	cfg := loadProvisionTestConfig(t, nil)
	st := newProvisionTestStore(t, cfg)
	p := &Provisioner{
		cfg:                 cfg,
		log:                 slog.New(slog.NewTextHandler(io.Discard, nil)),
		store:               st,
		readFilesystemUsage: host.DefaultReadFilesystemUsage,
	}

	oldReflinkCloneFile := reflinkCloneFile
	t.Cleanup(func() {
		reflinkCloneFile = oldReflinkCloneFile
	})
	reflinkCloneFile = func(_ context.Context, src, dest string) error {
		payload, err := os.ReadFile(src)
		if err != nil {
			return err
		}
		return os.WriteFile(dest, payload, 0o644)
	}

	inst := provisionTestInstance(cfg, "demo", model.StateStopped, time.Date(2026, time.March, 29, 12, 0, 0, 0, time.UTC))
	inst.Image = "debian-13"
	inst.TailscaleName = "demo.tailnet"
	inst.TailscaleIP = "100.64.0.10"
	inst.RootFSSizeBytes = 12 << 20
	if err := os.MkdirAll(filepath.Dir(inst.RootFSPath), 0o755); err != nil {
		t.Fatalf("MkdirAll(instance dir): %v", err)
	}
	if err := os.WriteFile(inst.RootFSPath, []byte("rootfs-v1"), 0o644); err != nil {
		t.Fatalf("WriteFile(rootfs): %v", err)
	}
	if err := os.WriteFile(inst.SerialLogPath, []byte("serial-v1\n"), 0o644); err != nil {
		t.Fatalf("WriteFile(serial): %v", err)
	}
	if err := os.WriteFile(inst.LogPath, []byte("firecracker-v1\n"), 0o644); err != nil {
		t.Fatalf("WriteFile(firecracker): %v", err)
	}
	if err := st.CreateInstance(ctx, inst); err != nil {
		t.Fatalf("CreateInstance(): %v", err)
	}

	offloadTestDisk(t, p, inst)
	backup, err := p.CreateBackup(ctx, inst.Name)
	if err != nil {
		t.Fatalf("CreateBackup(): %v", err)
	}
	if backup.Name != inst.Name {
		t.Fatalf("CreateBackup() name = %q, want %q", backup.Name, inst.Name)
	}
	if _, err := os.Stat(filepath.Join(backup.Path, backupManifestName)); err != nil {
		t.Fatalf("Stat(manifest): %v", err)
	}

	backups, err := p.ListBackups(ctx, inst.Name)
	if err != nil {
		t.Fatalf("ListBackups(): %v", err)
	}
	if len(backups) != 1 || backups[0].ID != backup.ID {
		t.Fatalf("ListBackups() = %#v", backups)
	}

	mutated := inst
	mutated.Image = "arch"
	mutated.KernelPath = "/another/kernel"
	mutated.VCPUCount = 4
	mutated.MemoryMiB = 4096
	mutated.RootFSSizeBytes = 20 << 20
	mutated.UpdatedAt = inst.UpdatedAt.Add(time.Minute)
	if err := st.UpdateInstance(ctx, mutated); err != nil {
		t.Fatalf("UpdateInstance(): %v", err)
	}
	if err := os.WriteFile(inst.RootFSPath, []byte("rootfs-v2"), 0o644); err != nil {
		t.Fatalf("WriteFile(rootfs v2): %v", err)
	}
	if err := os.WriteFile(inst.SerialLogPath, []byte("serial-v2\n"), 0o644); err != nil {
		t.Fatalf("WriteFile(serial v2): %v", err)
	}
	if err := os.WriteFile(inst.LogPath, []byte("firecracker-v2\n"), 0o644); err != nil {
		t.Fatalf("WriteFile(firecracker v2): %v", err)
	}

	offloadTestDisk(t, p, mutated)
	restored, restoredBackup, err := p.RestoreBackup(ctx, inst.Name, backup.ID)
	if err != nil {
		t.Fatalf("RestoreBackup(): %v", err)
	}
	if restoredBackup.ID != backup.ID {
		t.Fatalf("RestoreBackup() backup ID = %q, want %q", restoredBackup.ID, backup.ID)
	}
	if restored.State != model.StateStopped {
		t.Fatalf("RestoreBackup() state = %q, want %q", restored.State, model.StateStopped)
	}
	if restored.Image != "debian-13" || restored.KernelPath != inst.KernelPath || restored.InitrdPath != inst.InitrdPath {
		t.Fatalf("RestoreBackup() did not restore the image and boot paths: %#v", restored)
	}
	if restored.VCPUCount != inst.VCPUCount || restored.MemoryMiB != inst.MemoryMiB || restored.RootFSSizeBytes != inst.RootFSSizeBytes {
		t.Fatalf("RestoreBackup() restored instance = %#v, want original sizing %#v", restored, inst)
	}

	payload, err := os.ReadFile(inst.RootFSPath)
	if err != nil {
		t.Fatalf("ReadFile(rootfs): %v", err)
	}
	if string(payload) != "rootfs-v1" {
		t.Fatalf("rootfs contents = %q, want %q", string(payload), "rootfs-v1")
	}
	serialPayload, err := os.ReadFile(inst.SerialLogPath)
	if err != nil {
		t.Fatalf("ReadFile(serial): %v", err)
	}
	if string(serialPayload) != "serial-v1\n" {
		t.Fatalf("serial log contents = %q, want %q", string(serialPayload), "serial-v1\n")
	}
	fcPayload, err := os.ReadFile(inst.LogPath)
	if err != nil {
		t.Fatalf("ReadFile(firecracker): %v", err)
	}
	if string(fcPayload) != "firecracker-v1\n" {
		t.Fatalf("firecracker log contents = %q, want %q", string(fcPayload), "firecracker-v1\n")
	}

	stored, err := st.GetInstance(ctx, inst.Name)
	if err != nil {
		t.Fatalf("GetInstance(): %v", err)
	}
	if stored.VCPUCount != inst.VCPUCount || stored.MemoryMiB != inst.MemoryMiB || stored.RootFSSizeBytes != inst.RootFSSizeBytes {
		t.Fatalf("stored instance after restore = %#v", stored)
	}
	if stored.FirecrackerPID != 0 {
		t.Fatalf("stored firecracker pid = %d, want 0", stored.FirecrackerPID)
	}
	info, err := os.Stat(inst.RootFSPath)
	if err != nil {
		t.Fatalf("Stat(rootfs): %v", err)
	}
	if got := info.Mode().Perm(); got != 0o660 {
		t.Fatalf("rootfs mode after restore = %o, want 660", got)
	}
	for _, path := range []string{inst.SerialLogPath, inst.LogPath} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("Stat(%s): %v", path, err)
		}
		if got := info.Mode().Perm(); got != 0o660 {
			t.Fatalf("mode for %s after restore = %o, want 660", path, got)
		}
	}

	deletedBackup, err := p.DeleteBackup(ctx, inst.Name, backup.ID)
	if err != nil {
		t.Fatalf("DeleteBackup(): %v", err)
	}
	if deletedBackup.ID != backup.ID {
		t.Fatalf("DeleteBackup() backup ID = %q, want %q", deletedBackup.ID, backup.ID)
	}
	if _, err := os.Stat(backup.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Stat(deleted backup) error = %v, want os.ErrNotExist", err)
	}
	backups, err = p.ListBackups(ctx, inst.Name)
	if err != nil {
		t.Fatalf("ListBackups() after delete: %v", err)
	}
	if len(backups) != 0 {
		t.Fatalf("ListBackups() after delete = %#v, want none", backups)
	}
	if _, err := p.DeleteBackup(ctx, inst.Name, backup.ID); err == nil {
		t.Fatal("second DeleteBackup() returned nil error")
	}

	events, err := st.ListEvents(ctx, inst.ID, 10)
	if err != nil {
		t.Fatalf("ListEvents(): %v", err)
	}
	var sawBackupCreate bool
	var sawBackupRestore bool
	var sawBackupDelete bool
	for _, evt := range events {
		if evt.Type == "backup" && evt.Message == "instance backup created" {
			sawBackupCreate = true
		}
		if evt.Type == "backup" && evt.Message == "instance restored from backup" {
			sawBackupRestore = true
		}
		if evt.Type == "backup" && evt.Message == "instance backup deleted" {
			sawBackupDelete = true
		}
	}
	if !sawBackupCreate || !sawBackupRestore || !sawBackupDelete {
		t.Fatalf("expected backup create, restore, and delete events, got %#v", events)
	}
}

func TestExportAndImportPortableArtifact(t *testing.T) {
	ctx := context.Background()
	sourceKernel := filepath.Join(t.TempDir(), "source-vmlinux")
	sourceInitrd := filepath.Join(t.TempDir(), "source-initrd.img")
	destKernel := filepath.Join(t.TempDir(), "dest-vmlinux")
	destInitrd := filepath.Join(t.TempDir(), "dest-initrd.img")
	for _, path := range []string{sourceKernel, sourceInitrd, destKernel, destInitrd} {
		if err := os.WriteFile(path, []byte(filepath.Base(path)), 0o644); err != nil {
			t.Fatalf("WriteFile(%s): %v", path, err)
		}
	}

	sourceCfg := loadProvisionTestConfig(t, map[string]string{
		"SRV_BASE_KERNEL": sourceKernel,
		"SRV_BASE_INITRD": sourceInitrd,
	})
	destCfg := loadProvisionTestConfig(t, map[string]string{
		"SRV_BASE_KERNEL":     destKernel,
		"SRV_BASE_INITRD":     destInitrd,
		"SRV_VM_NETWORK_CIDR": "10.1.0.0/29",
	})
	// The destination has an unrelated Arch default and a local Debian kernel.
	destCfg.Images = map[string]config.Image{"debian-13": {Kernel: destKernel, Initrd: destInitrd}}
	destCfg.BaseKernelPath = "/unrelated/arch/vmlinux"
	destCfg.BaseInitrdPath = "/unrelated/arch/initrd"
	sourceStore := newProvisionTestStore(t, sourceCfg)
	destStore := newProvisionTestStore(t, destCfg)
	source := &Provisioner{
		cfg:                 sourceCfg,
		log:                 slog.New(slog.NewTextHandler(io.Discard, nil)),
		store:               sourceStore,
		readFilesystemUsage: host.DefaultReadFilesystemUsage,
	}
	dest := &Provisioner{
		cfg:                 destCfg,
		log:                 slog.New(slog.NewTextHandler(io.Discard, nil)),
		store:               destStore,
		readFilesystemUsage: host.DefaultReadFilesystemUsage,
	}
	for _, dir := range []string{sourceCfg.InstancesDir(), destCfg.InstancesDir()} {
		if err := os.MkdirAll(dir, 0o770); err != nil {
			t.Fatalf("MkdirAll(%s): %v", dir, err)
		}
	}

	rootfsPayload := bytes.Repeat([]byte("rootfs-data\n"), 32)
	serialPayload := []byte("serial-data\n")
	fcPayload := []byte("firecracker-data\n")
	sourceInst := provisionTestInstance(sourceCfg, "demo", model.StateStopped, time.Date(2026, time.March, 29, 12, 0, 0, 0, time.UTC))
	sourceInst.Image = "debian-13"
	sourceInst.VCPUCount = 4
	sourceInst.MemoryMiB = 4096
	sourceInst.RootFSSizeBytes = int64(len(rootfsPayload))
	sourceInst.TailscaleName = "demo.tailnet"
	sourceInst.TailscaleIP = "100.64.0.10"
	if err := os.MkdirAll(filepath.Dir(sourceInst.RootFSPath), 0o755); err != nil {
		t.Fatalf("MkdirAll(source instance dir): %v", err)
	}
	if err := os.WriteFile(sourceInst.RootFSPath, rootfsPayload, 0o644); err != nil {
		t.Fatalf("WriteFile(rootfs): %v", err)
	}
	if err := os.WriteFile(sourceInst.SerialLogPath, serialPayload, 0o644); err != nil {
		t.Fatalf("WriteFile(serial): %v", err)
	}
	if err := os.WriteFile(sourceInst.LogPath, fcPayload, 0o644); err != nil {
		t.Fatalf("WriteFile(firecracker): %v", err)
	}
	if err := sourceStore.CreateInstance(ctx, sourceInst); err != nil {
		t.Fatalf("CreateInstance(source): %v", err)
	}
	if _, err := source.PrepareMigration(ctx, sourceInst.Name, "destination", "portable-transfer"); err != nil {
		t.Fatalf("PrepareMigration(): %v", err)
	}

	offloadTestDisk(t, source, sourceInst)
	var stream bytes.Buffer
	exportedInfo, err := source.ExportInstance(ctx, sourceInst.Name, &stream)
	if err != nil {
		t.Fatalf("ExportInstance(): %v", err)
	}
	if exportedInfo.Name != sourceInst.Name {
		t.Fatalf("ExportInstance() name = %q, want %q", exportedInfo.Name, sourceInst.Name)
	}
	tr, zr, err := newPortableArtifactTarReader(bytes.NewReader(stream.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := readPortableManifest(tr)
	zr.Close()
	if err != nil || manifest.Version != 2 || manifest.Instance.Image != "debian-13" {
		t.Fatalf("Debian export must require an image-aware reader: %#v, %v", manifest, err)
	}

	// The public portable path must never turn an uploaded manifest into a
	// privileged native-disk publication request, even for a valid archive.
	nativeManifest := manifest
	nativeManifest.NativeDisk = &vmrunner.MigrationDisk{}
	nativeStream := portableArtifactTestStream(t, nativeManifest, nil)
	if _, _, err := dest.ImportInstance(ctx, model.Actor{}, bytes.NewReader(nativeStream)); err == nil || !strings.Contains(err.Error(), "trusted-frontend") {
		t.Fatalf("public import accepted native metadata: %v", err)
	}
	if _, _, err := dest.ImportNativeMetadata(ctx, model.Actor{}, bytes.NewReader(stream.Bytes()), ImportOptions{}); err == nil || !strings.Contains(err.Error(), "trusted-frontend") {
		t.Fatalf("native migration accepted portable payload: %v", err)
	}

	progressByFile := make(map[string]ImportProgress)
	imported, importedInfo, err := dest.ImportInstance(
		ctx,
		model.Actor{UserLogin: "alice@example.com", NodeName: "workstation"},
		bytes.NewReader(stream.Bytes()),
		func(progress ImportProgress) {
			progressByFile[progress.Name] = progress
		},
	)
	if err != nil {
		t.Fatalf("ImportInstance(): %v", err)
	}
	if importedInfo.Name != sourceInst.Name {
		t.Fatalf("ImportInstance() source name = %q, want %q", importedInfo.Name, sourceInst.Name)
	}
	if imported.Name != sourceInst.Name {
		t.Fatalf("ImportInstance() target name = %q, want %q", imported.Name, sourceInst.Name)
	}
	if imported.ID == "" || imported.ID == sourceInst.ID {
		t.Fatalf("ImportInstance() id = %q, want a fresh incarnation", imported.ID)
	}
	if manifest.BackupSeriesID != sourceInst.ID || imported.BackupSeries() != imported.ID {
		t.Fatalf("ordinary import of migration archive: source series %q, imported series %q", manifest.BackupSeriesID, imported.BackupSeries())
	}
	if imported.Image != "debian-13" {
		t.Fatalf("ImportInstance() image = %q, want debian-13", imported.Image)
	}
	if imported.State != model.StateStopped {
		t.Fatalf("ImportInstance() state = %q, want %q", imported.State, model.StateStopped)
	}
	if !imported.CreatedAt.Equal(sourceInst.CreatedAt) {
		t.Fatalf("ImportInstance() created_at = %s, want %s", imported.CreatedAt, sourceInst.CreatedAt)
	}
	if imported.CreatedByUser != sourceInst.CreatedByUser || imported.CreatedByNode != sourceInst.CreatedByNode {
		t.Fatalf("ImportInstance() creator = %q/%q, want %q/%q", imported.CreatedByUser, imported.CreatedByNode, sourceInst.CreatedByUser, sourceInst.CreatedByNode)
	}
	if imported.VCPUCount != sourceInst.VCPUCount || imported.MemoryMiB != sourceInst.MemoryMiB || imported.RootFSSizeBytes != sourceInst.RootFSSizeBytes {
		t.Fatalf("ImportInstance() sizing = %#v, want %#v", imported, sourceInst)
	}
	if imported.TailscaleName != sourceInst.TailscaleName || imported.TailscaleIP != sourceInst.TailscaleIP {
		t.Fatalf("ImportInstance() tailscale fields = %#v, want %#v", imported, sourceInst)
	}
	if imported.RootFSPath == sourceInst.RootFSPath || !strings.HasPrefix(imported.RootFSPath, destCfg.InstancesDir()+string(os.PathSeparator)) {
		t.Fatalf("ImportInstance() rootfs path = %q, want path under %q", imported.RootFSPath, destCfg.InstancesDir())
	}
	if imported.KernelPath != destKernel || imported.InitrdPath != destInitrd {
		t.Fatalf("ImportInstance() runtime paths = %q/%q, want %q/%q", imported.KernelPath, imported.InitrdPath, destKernel, destInitrd)
	}
	if imported.NetworkCIDR != "10.1.0.0/30" || imported.HostAddr != "10.1.0.1/30" || imported.GuestAddr != "10.1.0.2/30" || imported.GatewayAddr != "10.1.0.1" {
		t.Fatalf("ImportInstance() network = %q %q %q %q", imported.NetworkCIDR, imported.HostAddr, imported.GuestAddr, imported.GatewayAddr)
	}

	gotRootFS, err := os.ReadFile(imported.RootFSPath)
	if err != nil {
		t.Fatalf("ReadFile(imported rootfs): %v", err)
	}
	if !bytes.Equal(gotRootFS, rootfsPayload) {
		t.Fatalf("imported rootfs payload mismatch")
	}
	gotSerial, err := os.ReadFile(imported.SerialLogPath)
	if err != nil {
		t.Fatalf("ReadFile(imported serial): %v", err)
	}
	if !bytes.Equal(gotSerial, serialPayload) {
		t.Fatalf("imported serial payload mismatch")
	}
	gotFirecracker, err := os.ReadFile(imported.LogPath)
	if err != nil {
		t.Fatalf("ReadFile(imported firecracker): %v", err)
	}
	if !bytes.Equal(gotFirecracker, fcPayload) {
		t.Fatalf("imported firecracker payload mismatch")
	}
	if progressByFile[backupRootFSName].CompletedBytes != int64(len(rootfsPayload)) || progressByFile[backupRootFSName].TotalBytes != int64(len(rootfsPayload)) {
		t.Fatalf("rootfs progress = %#v, want %d/%d", progressByFile[backupRootFSName], len(rootfsPayload), len(rootfsPayload))
	}
	if progressByFile[backupSerialLogName].CompletedBytes != int64(len(serialPayload)) || progressByFile[backupSerialLogName].TotalBytes != int64(len(serialPayload)) {
		t.Fatalf("serial progress = %#v, want %d/%d", progressByFile[backupSerialLogName], len(serialPayload), len(serialPayload))
	}
	if progressByFile[backupFirecrackerName].CompletedBytes != int64(len(fcPayload)) || progressByFile[backupFirecrackerName].TotalBytes != int64(len(fcPayload)) {
		t.Fatalf("firecracker progress = %#v, want %d/%d", progressByFile[backupFirecrackerName], len(fcPayload), len(fcPayload))
	}

	stored, err := destStore.GetInstance(ctx, imported.Name)
	if err != nil {
		t.Fatalf("GetInstance(imported): %v", err)
	}
	if stored.ID != imported.ID || stored.RootFSPath != imported.RootFSPath || stored.NetworkCIDR != imported.NetworkCIDR {
		t.Fatalf("stored imported instance = %#v, want %#v", stored, imported)
	}
	receipt, err := destStore.GetImportReceipt(ctx, imported.ID)
	if err != nil || receipt.SourceInstanceID != sourceInst.ID || receipt.Token != "portable-transfer" || receipt.Phase != "imported" || exportedInfo.MigrationToken != receipt.Token {
		t.Fatalf("destination receipt = %+v, %v", receipt, err)
	}
	if err := dest.migrationFence(ctx, imported.Name); err != nil {
		t.Fatalf("destination inherited source fence: %v", err)
	}
	if _, err := source.FinishMigration(ctx, sourceInst.Name, "portable-transfer", false); err != nil {
		t.Fatal(err)
	}
	if _, err := source.ExportInstance(ctx, sourceInst.Name, io.Discard); err == nil {
		t.Fatal("completed source exported a second identity copy")
	}
	// A failed source must not be silently replaced by an import, which would
	// otherwise delete its disk and durable migration fence as "failed" reuse.
	// Simulate the persisted state of an interrupted stop.
	if err := sourceStore.PutMigration(ctx, model.Migration{InstanceID: sourceInst.ID, Token: "portable-transfer", Target: "destination", Phase: "preparing"}); err != nil {
		t.Fatal(err)
	}
	source.cfg.Images = map[string]config.Image{"debian-13": {Kernel: sourceKernel, Initrd: sourceInitrd}}
	sourceInst.State = model.StateFailed
	if err := sourceStore.UpdateInstance(ctx, sourceInst); err != nil {
		t.Fatal(err)
	}
	if _, _, err := source.ImportInstance(ctx, model.Actor{}, bytes.NewReader(stream.Bytes())); err == nil || !strings.Contains(err.Error(), "fenced") {
		t.Fatalf("import reused fenced failed source: %v", err)
	}
	if m, err := source.MigrationStatus(ctx, sourceInst.Name); err != nil || m.Phase != "preparing" {
		t.Fatalf("import removed source fence: %+v, %v", m, err)
	}

	sourceEvents, err := sourceStore.ListEvents(ctx, sourceInst.ID, 10)
	if err != nil {
		t.Fatalf("ListEvents(source): %v", err)
	}
	var sawExport bool
	for _, evt := range sourceEvents {
		if evt.Type == "export" && evt.Message == "instance exported as portable artifact" {
			sawExport = true
		}
	}
	if !sawExport {
		t.Fatalf("expected export event, got %#v", sourceEvents)
	}

	importedEvents, err := destStore.ListEvents(ctx, imported.ID, 10)
	if err != nil {
		t.Fatalf("ListEvents(imported): %v", err)
	}
	var sawImport bool
	for _, evt := range importedEvents {
		if evt.Type == "import" && evt.Message == "instance imported from portable artifact" {
			sawImport = true
		}
	}
	if !sawImport {
		t.Fatalf("expected import event, got %#v", importedEvents)
	}
}

func TestPeekPortableArtifactInfoReplaysStream(t *testing.T) {
	exportedAt := time.Date(2026, time.April, 5, 10, 30, 0, 0, time.UTC)
	manifest := portableManifest{
		Version:    1,
		ExportedAt: exportedAt,
		Instance: portableInstance{
			Name:      "demo",
			CreatedAt: exportedAt.Add(-time.Hour),
		},
		Files: backupFiles{RootFS: backupRootFSName},
	}
	stream := portableArtifactTestStream(t, manifest, map[string][]byte{
		backupRootFSName: []byte("rootfs"),
	})

	info, replay, err := PeekPortableArtifactInfo(bytes.NewReader(stream))
	if err != nil {
		t.Fatalf("PeekPortableArtifactInfo(): %v", err)
	}
	if info.Name != manifest.Instance.Name {
		t.Fatalf("PeekPortableArtifactInfo() name = %q, want %q", info.Name, manifest.Instance.Name)
	}
	replayed, err := io.ReadAll(replay)
	if err != nil {
		t.Fatalf("ReadAll(replay): %v", err)
	}
	if !bytes.Equal(replayed, stream) {
		t.Fatalf("PeekPortableArtifactInfo() replay did not preserve stream bytes")
	}
}

func TestPeekPortableArtifactInfoDoesNotDrainCompressedStream(t *testing.T) {
	exportedAt := time.Date(2026, time.April, 5, 10, 45, 0, 0, time.UTC)
	manifest := portableManifest{
		Version:    portableManifestVersion,
		ExportedAt: exportedAt,
		Instance: portableInstance{
			Name:            "demo",
			CreatedAt:       exportedAt.Add(-time.Hour),
			RootFSSizeBytes: 1 << 20,
		},
		Files: backupFiles{RootFS: backupRootFSName},
	}
	rootfsPayload := make([]byte, 1<<20)
	if _, err := cryptorand.Read(rootfsPayload); err != nil {
		t.Fatalf("crypto/rand.Read(rootfs): %v", err)
	}
	stream := portableArtifactFlushedManifestTestStream(t, manifest, map[string][]byte{
		backupRootFSName: rootfsPayload,
	})
	manifestOnlyStream := portableArtifactFlushedManifestTestStream(t, manifest, nil)
	release := make(chan struct{})
	reader := &gatedReadCloser{
		data:    stream,
		limit:   len(manifestOnlyStream),
		release: release,
	}

	type peekResult struct {
		info   PortableArtifactInfo
		replay io.Reader
		err    error
	}
	resultCh := make(chan peekResult, 1)
	go func() {
		info, replay, err := PeekPortableArtifactInfo(reader)
		resultCh <- peekResult{info: info, replay: replay, err: err}
	}()

	var result peekResult
	select {
	case result = <-resultCh:
	case <-time.After(2 * time.Second):
		t.Fatal("PeekPortableArtifactInfo() blocked waiting for data past the manifest")
	}
	if result.err != nil {
		t.Fatalf("PeekPortableArtifactInfo(): %v", result.err)
	}
	if result.info.Name != manifest.Instance.Name {
		t.Fatalf("PeekPortableArtifactInfo() name = %q, want %q", result.info.Name, manifest.Instance.Name)
	}

	close(release)
	replayed, err := io.ReadAll(result.replay)
	if err != nil {
		t.Fatalf("ReadAll(replay): %v", err)
	}
	if !bytes.Equal(replayed, stream) {
		t.Fatalf("PeekPortableArtifactInfo() replay did not preserve gated stream bytes")
	}
}

func TestImportInstanceRejectsAliasedPortableArtifactEntries(t *testing.T) {
	ctx := context.Background()
	cfg := loadProvisionTestConfig(t, nil)
	st := newProvisionTestStore(t, cfg)
	p := &Provisioner{
		cfg:                 cfg,
		log:                 slog.New(slog.NewTextHandler(io.Discard, nil)),
		store:               st,
		readFilesystemUsage: host.DefaultReadFilesystemUsage,
	}
	if err := os.MkdirAll(cfg.InstancesDir(), 0o770); err != nil {
		t.Fatalf("MkdirAll(instances dir): %v", err)
	}

	manifest := portableManifest{
		Version:    portableManifestVersion,
		ExportedAt: time.Date(2026, time.April, 5, 11, 0, 0, 0, time.UTC),
		Instance: portableInstance{
			Name:            "demo",
			CreatedAt:       time.Date(2026, time.April, 4, 11, 0, 0, 0, time.UTC),
			RootFSSizeBytes: int64(len("rootfs")),
		},
		Files: backupFiles{
			RootFS:    backupRootFSName,
			SerialLog: backupRootFSName,
		},
	}
	stream := portableArtifactTestStream(t, manifest, map[string][]byte{
		backupRootFSName: []byte("rootfs"),
	})

	_, _, err := p.ImportInstance(ctx, model.Actor{UserLogin: "alice@example.com", NodeName: "workstation"}, bytes.NewReader(stream))
	if err == nil || !strings.Contains(err.Error(), `serial log entry must be "serial.log"`) {
		t.Fatalf("ImportInstance() error = %v", err)
	}
}

func TestImportInstanceRejectsOversizedPortableLogs(t *testing.T) {
	ctx := context.Background()
	cfg := loadProvisionTestConfig(t, nil)
	st := newProvisionTestStore(t, cfg)
	p := &Provisioner{
		cfg:                 cfg,
		log:                 slog.New(slog.NewTextHandler(io.Discard, nil)),
		store:               st,
		readFilesystemUsage: host.DefaultReadFilesystemUsage,
	}
	if err := os.MkdirAll(cfg.InstancesDir(), 0o770); err != nil {
		t.Fatalf("MkdirAll(instances dir): %v", err)
	}

	manifest := portableManifest{
		Version:    portableManifestVersion,
		ExportedAt: time.Date(2026, time.April, 5, 12, 0, 0, 0, time.UTC),
		Instance: portableInstance{
			Name:            "demo",
			CreatedAt:       time.Date(2026, time.April, 4, 12, 0, 0, 0, time.UTC),
			RootFSSizeBytes: int64(len("rootfs")),
		},
		Files: backupFiles{
			RootFS:    backupRootFSName,
			SerialLog: backupSerialLogName,
		},
	}

	pr, pw := io.Pipe()
	go func() {
		payload, err := json.Marshal(manifest)
		if err != nil {
			_ = pw.CloseWithError(err)
			return
		}
		tw, zw, err := newPortableArtifactTarWriter(pw)
		if err != nil {
			_ = pw.CloseWithError(err)
			return
		}
		if err := writeTarBytes(tw, backupManifestName, payload, 0o640, manifest.ExportedAt); err != nil {
			_ = closePortableArtifactTarWriter(tw, zw)
			_ = pw.CloseWithError(err)
			return
		}
		if err := writeTarBytes(tw, backupRootFSName, []byte("rootfs"), 0o660, manifest.ExportedAt); err != nil {
			_ = closePortableArtifactTarWriter(tw, zw)
			_ = pw.CloseWithError(err)
			return
		}
		if err := tw.WriteHeader(&tar.Header{Name: backupSerialLogName, Mode: 0o660, Size: portableLogMaxSize + 1, ModTime: manifest.ExportedAt}); err != nil {
			_ = closePortableArtifactTarWriter(tw, zw)
			_ = pw.CloseWithError(err)
			return
		}
		if err := zw.Flush(); err != nil {
			_ = closePortableArtifactTarWriter(tw, zw)
			_ = pw.CloseWithError(err)
			return
		}
		_ = pw.Close()
	}()

	_, _, err := p.ImportInstance(ctx, model.Actor{UserLogin: "alice@example.com", NodeName: "workstation"}, pr)
	if err == nil || !strings.Contains(err.Error(), "portable artifact serial log is too large") {
		t.Fatalf("ImportInstance() error = %v", err)
	}
}

func TestWriteTarFileTailExportsNewestBytes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "serial.log")
	if err := os.WriteFile(path, []byte("0123456789"), 0o644); err != nil {
		t.Fatalf("WriteFile(serial): %v", err)
	}

	var stream bytes.Buffer
	tw := tar.NewWriter(&stream)
	truncated, err := writeTarFileTail(t.Context(), tw, backupSerialLogName, path, 0o660, 4)
	if err != nil {
		t.Fatalf("writeTarFileTail(): %v", err)
	}
	if !truncated {
		t.Fatal("writeTarFileTail() did not report truncation")
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("Close(tar writer): %v", err)
	}

	tr := tar.NewReader(bytes.NewReader(stream.Bytes()))
	hdr, err := tr.Next()
	if err != nil {
		t.Fatalf("Next(): %v", err)
	}
	if hdr.Name != backupSerialLogName {
		t.Fatalf("header name = %q, want %q", hdr.Name, backupSerialLogName)
	}
	if hdr.Size != 4 {
		t.Fatalf("header size = %d, want 4", hdr.Size)
	}
	payload, err := io.ReadAll(tr)
	if err != nil {
		t.Fatalf("ReadAll(tar entry): %v", err)
	}
	if string(payload) != "6789" {
		t.Fatalf("payload = %q, want %q", payload, "6789")
	}
}

func TestImportInstanceReleasesAdmissionLockDuringStreaming(t *testing.T) {
	ctx := t.Context()
	cfg := loadProvisionTestConfig(t, nil)
	st := newProvisionTestStore(t, cfg)
	p := &Provisioner{
		cfg:                 cfg,
		log:                 slog.New(slog.NewTextHandler(io.Discard, nil)),
		store:               st,
		readFilesystemUsage: host.DefaultReadFilesystemUsage,
	}
	if err := os.MkdirAll(cfg.InstancesDir(), 0o770); err != nil {
		t.Fatalf("MkdirAll(instances dir): %v", err)
	}

	manifest := portableManifest{
		Version:    portableManifestVersion,
		ExportedAt: time.Date(2026, time.April, 5, 13, 0, 0, 0, time.UTC),
		Instance: portableInstance{
			Name:            "demo",
			CreatedAt:       time.Date(2026, time.April, 4, 13, 0, 0, 0, time.UTC),
			RootFSSizeBytes: 1,
		},
		Files: backupFiles{RootFS: backupRootFSName},
	}

	pr, pw := io.Pipe()
	headerWritten := make(chan struct{})
	allowPayload := make(chan struct{})
	importDone := make(chan error, 1)
	var workers sync.WaitGroup
	t.Cleanup(func() {
		pr.Close()
		workers.Wait()
	})
	workers.Go(func() {
		_, _, err := p.ImportInstance(ctx, model.Actor{UserLogin: "alice@example.com", NodeName: "workstation"}, pr)
		importDone <- err
	})
	workers.Go(func() {
		payload, err := json.Marshal(manifest)
		if err != nil {
			_ = pw.CloseWithError(err)
			return
		}
		tw, zw, err := newPortableArtifactTarWriter(pw)
		if err != nil {
			_ = pw.CloseWithError(err)
			return
		}
		if err := writeTarBytes(tw, backupManifestName, payload, 0o640, manifest.ExportedAt); err != nil {
			_ = closePortableArtifactTarWriter(tw, zw)
			_ = pw.CloseWithError(err)
			return
		}
		if err := tw.WriteHeader(&tar.Header{Name: backupRootFSName, Mode: 0o660, Size: 1, ModTime: manifest.ExportedAt}); err != nil {
			_ = closePortableArtifactTarWriter(tw, zw)
			_ = pw.CloseWithError(err)
			return
		}
		if err := zw.Flush(); err != nil {
			_ = closePortableArtifactTarWriter(tw, zw)
			_ = pw.CloseWithError(err)
			return
		}
		close(headerWritten)
		select {
		case <-allowPayload:
		case <-ctx.Done():
			_ = pw.CloseWithError(ctx.Err())
			return
		}
		if _, err := tw.Write([]byte{'x'}); err != nil {
			_ = closePortableArtifactTarWriter(tw, zw)
			_ = pw.CloseWithError(err)
			return
		}
		if err := closePortableArtifactTarWriter(tw, zw); err != nil {
			_ = pw.CloseWithError(err)
			return
		}
		_ = pw.Close()
	})

	select {
	case <-headerWritten:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for import stream header")
	}

	deadline := time.Now().Add(2 * time.Second)
	for {
		inst, found, err := st.FindInstance(ctx, manifest.Instance.Name)
		if err != nil {
			t.Fatalf("FindInstance(): %v", err)
		}
		if found {
			if inst.State != model.StateProvisioning {
				t.Fatalf("provisional import state = %q, want %q", inst.State, model.StateProvisioning)
			}
			break
		}
		select {
		case err := <-importDone:
			t.Fatalf("ImportInstance() finished early: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for provisional imported instance")
		}
		time.Sleep(10 * time.Millisecond)
	}

	admissionAvailable := false
	admissionDeadline := time.Now().Add(500 * time.Millisecond)
	for !admissionAvailable {
		if p.admissionMu.TryLock() {
			admissionAvailable = true
			p.admissionMu.Unlock()
			break
		}
		select {
		case err := <-importDone:
			t.Fatalf("ImportInstance() finished before admission lock check: %v", err)
		default:
		}
		if time.Now().After(admissionDeadline) {
			t.Fatal("admissionMu remained locked during streaming import")
		}
		time.Sleep(10 * time.Millisecond)
	}

	close(allowPayload)
	select {
	case err := <-importDone:
		if err != nil {
			t.Fatalf("ImportInstance(): %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for import completion")
	}
}

func portableArtifactTestStream(t *testing.T, manifest portableManifest, files map[string][]byte) []byte {
	t.Helper()
	payload, err := json.Marshal(manifest)
	if err != nil {
		t.Fatalf("json.Marshal(manifest): %v", err)
	}
	var stream bytes.Buffer
	tw, zw, err := newPortableArtifactTarWriter(&stream)
	if err != nil {
		t.Fatalf("newPortableArtifactTarWriter(): %v", err)
	}
	if err := writeTarBytes(tw, backupManifestName, payload, 0o640, manifest.ExportedAt); err != nil {
		t.Fatalf("writeTarBytes(manifest): %v", err)
	}
	for name, payload := range files {
		if err := writeTarBytes(tw, name, payload, 0o660, manifest.ExportedAt); err != nil {
			t.Fatalf("writeTarBytes(%s): %v", name, err)
		}
	}
	if err := closePortableArtifactTarWriter(tw, zw); err != nil {
		t.Fatalf("closePortableArtifactTarWriter(): %v", err)
	}
	return stream.Bytes()
}

func portableArtifactFlushedManifestTestStream(t *testing.T, manifest portableManifest, files map[string][]byte) []byte {
	t.Helper()
	payload, err := json.Marshal(manifest)
	if err != nil {
		t.Fatalf("json.Marshal(manifest): %v", err)
	}
	var stream bytes.Buffer
	tw, zw, err := newPortableArtifactTarWriter(&stream)
	if err != nil {
		t.Fatalf("newPortableArtifactTarWriter(): %v", err)
	}
	if err := writeTarBytes(tw, backupManifestName, payload, 0o640, manifest.ExportedAt); err != nil {
		t.Fatalf("writeTarBytes(manifest): %v", err)
	}
	if err := zw.Flush(); err != nil {
		t.Fatalf("zw.Flush(): %v", err)
	}
	for _, name := range []string{backupRootFSName, backupSerialLogName, backupFirecrackerName} {
		payload, ok := files[name]
		if !ok {
			continue
		}
		if err := writeTarBytes(tw, name, payload, 0o660, manifest.ExportedAt); err != nil {
			t.Fatalf("writeTarBytes(%s): %v", name, err)
		}
	}
	if err := closePortableArtifactTarWriter(tw, zw); err != nil {
		t.Fatalf("closePortableArtifactTarWriter(): %v", err)
	}
	return stream.Bytes()
}

type gatedReadCloser struct {
	data    []byte
	limit   int
	pos     int
	release <-chan struct{}
}

func (r *gatedReadCloser) Read(p []byte) (int, error) {
	if r.pos >= len(r.data) {
		return 0, io.EOF
	}
	if r.pos >= r.limit {
		<-r.release
	}
	maxRead := len(p)
	if r.pos < r.limit {
		if remaining := r.limit - r.pos; remaining < maxRead {
			maxRead = remaining
		}
	}
	if remaining := len(r.data) - r.pos; remaining < maxRead {
		maxRead = remaining
	}
	n := copy(p, r.data[r.pos:r.pos+maxRead])
	r.pos += n
	return n, nil
}

func TestBackupAllowsNonStoppedInstanceWithWarning(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run(fmt.Sprint("legacy=", legacy), func(t *testing.T) {
			ctx := context.Background()
			cfg := loadProvisionTestConfig(t, nil)
			st := newProvisionTestStore(t, cfg)
			p := &Provisioner{
				cfg:                 cfg,
				log:                 slog.New(slog.NewTextHandler(io.Discard, nil)),
				store:               st,
				readFilesystemUsage: host.DefaultReadFilesystemUsage,
			}

			inst := provisionTestInstance(cfg, "demo", model.StateReady, time.Date(2026, time.March, 29, 12, 0, 0, 0, time.UTC))
			if legacy {
				inst.RootFSPath = filepath.Join(cfg.InstancesDir(), inst.Name, "rootfs.img")
			}
			if err := os.MkdirAll(filepath.Dir(inst.RootFSPath), 0o755); err != nil {
				t.Fatalf("MkdirAll(instance dir): %v", err)
			}
			if err := os.WriteFile(inst.RootFSPath, []byte("rootfs"), 0o644); err != nil {
				t.Fatalf("WriteFile(rootfs): %v", err)
			}
			if err := st.CreateInstance(ctx, inst); err != nil {
				t.Fatalf("CreateInstance(): %v", err)
			}

			oldReflinkCloneFile := reflinkCloneFile
			t.Cleanup(func() {
				reflinkCloneFile = oldReflinkCloneFile
			})
			reflinkCloneFile = func(_ context.Context, src, dest string) error {
				payload, err := os.ReadFile(src)
				if err != nil {
					return err
				}
				return os.WriteFile(dest, payload, 0o644)
			}

			info, err := p.CreateBackup(ctx, inst.Name)
			if err != nil {
				t.Fatalf("CreateBackup() error = %v", err)
			}
			if info.Name != inst.Name {
				t.Fatalf("CreateBackup() name = %q, want %q", info.Name, inst.Name)
			}
			stored, err := st.GetInstance(ctx, inst.Name)
			if err != nil || stored.RootFSPath != inst.RootFSPath {
				t.Fatalf("backup migrated active disk: %s %v", stored.RootFSPath, err)
			}
			if data, err := os.ReadFile(filepath.Join(info.Path, "disk", "rootfs.img")); err != nil || string(data) != "rootfs" {
				t.Fatalf("backup disk: %q %v", data, err)
			}
		})
	}
}

func TestRestoreBackupRejectsRecreatedInstanceWithSameName(t *testing.T) {
	ctx := context.Background()
	cfg := loadProvisionTestConfig(t, nil)
	st := newProvisionTestStore(t, cfg)
	p := &Provisioner{cfg: cfg, log: slog.New(slog.NewTextHandler(io.Discard, nil)), store: st}

	oldReflinkCloneFile := reflinkCloneFile
	t.Cleanup(func() {
		reflinkCloneFile = oldReflinkCloneFile
	})
	reflinkCloneFile = func(_ context.Context, src, dest string) error {
		payload, err := os.ReadFile(src)
		if err != nil {
			return err
		}
		return os.WriteFile(dest, payload, 0o644)
	}

	original := provisionTestInstance(cfg, "demo", model.StateStopped, time.Date(2026, time.March, 29, 12, 0, 0, 0, time.UTC))
	if err := os.MkdirAll(filepath.Dir(original.RootFSPath), 0o755); err != nil {
		t.Fatalf("MkdirAll(instance dir): %v", err)
	}
	if err := os.WriteFile(original.RootFSPath, []byte("old-rootfs"), 0o644); err != nil {
		t.Fatalf("WriteFile(old rootfs): %v", err)
	}
	if err := st.CreateInstance(ctx, original); err != nil {
		t.Fatalf("CreateInstance(original): %v", err)
	}

	backup, err := p.CreateBackup(ctx, original.Name)
	if err != nil {
		t.Fatalf("CreateBackup(): %v", err)
	}
	if err := st.DeleteInstance(ctx, original.Name); err != nil {
		t.Fatalf("DeleteInstance(): %v", err)
	}

	recreated := provisionTestInstance(cfg, "demo", model.StateStopped, original.CreatedAt.Add(time.Hour))
	recreated.ID = "demo-recreated-id"
	recreated.NetworkCIDR = "10.0.0.4/30"
	recreated.HostAddr = "10.0.0.5/30"
	recreated.GuestAddr = "10.0.0.6/30"
	recreated.GatewayAddr = "10.0.0.5"
	if err := os.WriteFile(recreated.RootFSPath, []byte("new-rootfs"), 0o644); err != nil {
		t.Fatalf("WriteFile(new rootfs): %v", err)
	}
	if err := st.CreateInstance(ctx, recreated); err != nil {
		t.Fatalf("CreateInstance(recreated): %v", err)
	}

	_, _, err = p.RestoreBackup(ctx, recreated.Name, backup.ID)
	if err == nil || !strings.Contains(err.Error(), "restoring onto a recreated VM is not supported") {
		t.Fatalf("RestoreBackup() error = %v", err)
	}

	stored, err := st.GetInstance(ctx, recreated.Name)
	if err != nil {
		t.Fatalf("GetInstance(): %v", err)
	}
	if stored.ID != recreated.ID || stored.NetworkCIDR != recreated.NetworkCIDR || stored.GuestAddr != recreated.GuestAddr {
		t.Fatalf("stored recreated instance changed after rejected restore: %#v", stored)
	}
	payload, err := os.ReadFile(recreated.RootFSPath)
	if err != nil {
		t.Fatalf("ReadFile(recreated rootfs): %v", err)
	}
	if string(payload) != "new-rootfs" {
		t.Fatalf("recreated rootfs contents = %q, want %q", string(payload), "new-rootfs")
	}
}

func TestRestoreBackupStagesFilesBeforeReplacingActiveInstance(t *testing.T) {
	ctx := context.Background()
	cfg := loadProvisionTestConfig(t, nil)
	st := newProvisionTestStore(t, cfg)
	p := &Provisioner{cfg: cfg, log: slog.New(slog.NewTextHandler(io.Discard, nil)), store: st}

	oldReflinkCloneFile := reflinkCloneFile
	t.Cleanup(func() {
		reflinkCloneFile = oldReflinkCloneFile
	})
	reflinkCloneFile = func(_ context.Context, src, dest string) error {
		payload, err := os.ReadFile(src)
		if err != nil {
			return err
		}
		return os.WriteFile(dest, payload, 0o644)
	}

	inst := provisionTestInstance(cfg, "demo", model.StateStopped, time.Date(2026, time.March, 29, 12, 0, 0, 0, time.UTC))
	if err := os.MkdirAll(filepath.Dir(inst.RootFSPath), 0o755); err != nil {
		t.Fatalf("MkdirAll(instance dir): %v", err)
	}
	if err := os.WriteFile(inst.RootFSPath, []byte("backup-rootfs"), 0o644); err != nil {
		t.Fatalf("WriteFile(rootfs): %v", err)
	}
	if err := os.WriteFile(inst.SerialLogPath, []byte("backup-serial\n"), 0o644); err != nil {
		t.Fatalf("WriteFile(serial): %v", err)
	}
	if err := st.CreateInstance(ctx, inst); err != nil {
		t.Fatalf("CreateInstance(): %v", err)
	}

	backup, err := p.CreateBackup(ctx, inst.Name)
	if err != nil {
		t.Fatalf("CreateBackup(): %v", err)
	}
	if err := os.WriteFile(inst.RootFSPath, []byte("live-rootfs"), 0o644); err != nil {
		t.Fatalf("WriteFile(live rootfs): %v", err)
	}
	if err := os.WriteFile(inst.SerialLogPath, []byte("live-serial\n"), 0o644); err != nil {
		t.Fatalf("WriteFile(live serial): %v", err)
	}

	reflinkCloneFile = func(_ context.Context, src, dest string) error {
		if filepath.Base(src) == backupSerialLogName {
			return errors.New("simulated restore failure")
		}
		payload, err := os.ReadFile(src)
		if err != nil {
			return err
		}
		return os.WriteFile(dest, payload, 0o644)
	}

	_, _, err = p.RestoreBackup(ctx, inst.Name, backup.ID)
	if err == nil || !strings.Contains(err.Error(), "simulated restore failure") {
		t.Fatalf("RestoreBackup() error = %v", err)
	}

	rootfsPayload, err := os.ReadFile(inst.RootFSPath)
	if err != nil {
		t.Fatalf("ReadFile(rootfs): %v", err)
	}
	if string(rootfsPayload) != "live-rootfs" {
		t.Fatalf("rootfs contents after failed staged restore = %q, want %q", string(rootfsPayload), "live-rootfs")
	}
	serialPayload, err := os.ReadFile(inst.SerialLogPath)
	if err != nil {
		t.Fatalf("ReadFile(serial): %v", err)
	}
	if string(serialPayload) != "live-serial\n" {
		t.Fatalf("serial contents after failed staged restore = %q, want %q", string(serialPayload), "live-serial\n")
	}
	stored, err := st.GetInstance(ctx, inst.Name)
	if err != nil {
		t.Fatalf("GetInstance(): %v", err)
	}
	if stored.RootFSSizeBytes != inst.RootFSSizeBytes || stored.VCPUCount != inst.VCPUCount || stored.MemoryMiB != inst.MemoryMiB {
		t.Fatalf("stored instance changed after failed staged restore: %#v", stored)
	}
}

func TestCommitStagedRestoreFilesRollsBackEarlierReplacements(t *testing.T) {
	dir := t.TempDir()
	serialDest := filepath.Join(dir, "serial.log")
	blockedDest := filepath.Join(dir, "rootfs.img")

	if err := os.WriteFile(serialDest, []byte("live-serial\n"), 0o644); err != nil {
		t.Fatalf("WriteFile(serial dest): %v", err)
	}
	if err := os.Mkdir(blockedDest, 0o755); err != nil {
		t.Fatalf("Mkdir(blocked dest): %v", err)
	}

	writeStage := func(pattern, payload string) string {
		t.Helper()
		tmp, err := os.CreateTemp(dir, pattern)
		if err != nil {
			t.Fatalf("CreateTemp(%s): %v", pattern, err)
		}
		path := tmp.Name()
		if _, err := tmp.WriteString(payload); err != nil {
			_ = tmp.Close()
			t.Fatalf("WriteString(%s): %v", path, err)
		}
		if err := tmp.Close(); err != nil {
			t.Fatalf("Close(%s): %v", path, err)
		}
		return path
	}

	_, err := commitStagedRestoreFiles([]stagedRestoreFile{
		{dest: serialDest, tmp: writeStage(".srv-stage-serial-*", "backup-serial\n")},
		{dest: blockedDest, tmp: writeStage(".srv-stage-rootfs-*", "backup-rootfs")},
	})
	if err == nil {
		t.Fatal("commitStagedRestoreFiles() unexpectedly succeeded")
	}

	serialPayload, err := os.ReadFile(serialDest)
	if err != nil {
		t.Fatalf("ReadFile(serial dest): %v", err)
	}
	if string(serialPayload) != "live-serial\n" {
		t.Fatalf("serial contents after rollback = %q, want %q", string(serialPayload), "live-serial\n")
	}
	info, err := os.Stat(blockedDest)
	if err != nil {
		t.Fatalf("Stat(blocked dest): %v", err)
	}
	if !info.IsDir() {
		t.Fatalf("blocked dest should remain a directory after rollback")
	}
	leftovers, err := filepath.Glob(filepath.Join(dir, ".srv-restore-old-*"))
	if err != nil {
		t.Fatalf("Glob(restore old files): %v", err)
	}
	if len(leftovers) != 0 {
		t.Fatalf("rollback copies should be cleaned up, found %v", leftovers)
	}
}

func TestWaitForTailnetJoinFailsFastWhenGuestProcessExits(t *testing.T) {
	cfg := loadProvisionTestConfig(t, map[string]string{
		"SRV_GUEST_READY_TIMEOUT": "30s",
	})
	p := &Provisioner{cfg: cfg, log: slog.New(slog.NewTextHandler(io.Discard, nil))}

	_, _, err := p.waitForTailnetJoinAfter(context.Background(), "demo", math.MaxInt32, tailnetDeviceSnapshot{}, false)
	if !errors.Is(err, errGuestExited) {
		t.Fatalf("waitForTailnetJoin() error = %v, want %v", err, errGuestExited)
	}
}

func TestBaseRootFSInUse(t *testing.T) {
	cfg := loadProvisionTestConfig(t, nil)
	p := &Provisioner{cfg: cfg}

	oldLoopDevicesForPath := loopDevicesForPath
	t.Cleanup(func() { loopDevicesForPath = oldLoopDevicesForPath })

	loopDevicesForPath = func(path string) (string, error) {
		if path != cfg.BaseRootFSPath {
			t.Fatalf("loopDevicesForPath called with %q, want %q", path, cfg.BaseRootFSPath)
		}
		return "/dev/loop7", nil
	}
	inUse, err := p.baseRootFSInUse(cfg.BaseRootFSPath)
	if err != nil {
		t.Fatalf("baseRootFSInUse() error = %v", err)
	}
	if !inUse {
		t.Fatalf("baseRootFSInUse() = false, want true")
	}

	loopDevicesForPath = func(string) (string, error) {
		return "", nil
	}
	inUse, err = p.baseRootFSInUse(cfg.BaseRootFSPath)
	if err != nil {
		t.Fatalf("baseRootFSInUse() error = %v", err)
	}
	if inUse {
		t.Fatalf("baseRootFSInUse() = true, want false")
	}
}

func TestEnsureCreatePrereqsChecksReflinkCloneability(t *testing.T) {
	cfg := loadProvisionTestConfig(t, map[string]string{
		"SRV_GUEST_AUTH_TAGS": "tag:microvm",
	})
	if err := os.MkdirAll(cfg.ImagesDir(), 0o755); err != nil {
		t.Fatalf("MkdirAll(images): %v", err)
	}
	kernelPath := filepath.Join(cfg.ImagesDir(), "vmlinux")
	rootfsPath := filepath.Join(cfg.ImagesDir(), "rootfs.img")
	if err := os.WriteFile(kernelPath, []byte("kernel"), 0o644); err != nil {
		t.Fatalf("WriteFile(kernel): %v", err)
	}
	if err := os.WriteFile(rootfsPath, []byte("rootfs"), 0o644); err != nil {
		t.Fatalf("WriteFile(rootfs): %v", err)
	}
	if err := os.MkdirAll(cfg.InstancesDir(), 0o770); err != nil {
		t.Fatalf("MkdirAll(instances dir): %v", err)
	}
	cfg.BaseKernelPath = kernelPath
	cfg.BaseRootFSPath = rootfsPath
	oldLoopDevicesForPath := loopDevicesForPath
	oldReflinkCloneFile := reflinkCloneFile
	t.Cleanup(func() {
		loopDevicesForPath = oldLoopDevicesForPath
		reflinkCloneFile = oldReflinkCloneFile
	})
	loopDevicesForPath = func(string) (string, error) {
		return "", nil
	}

	t.Run("accepts reflink-capable storage", func(t *testing.T) {
		var src, dest string
		reflinkCloneFile = func(_ context.Context, gotSrc, gotDest string) error {
			src = gotSrc
			dest = gotDest
			return nil
		}
		p := &Provisioner{cfg: cfg, tsClient: &tailscale.Client{}}
		if err := p.ensureCreatePrereqs(context.Background(), false, config.Image{Kernel: kernelPath, RootFS: rootfsPath}, model.Instance{Kind: model.KindVM}); err != nil {
			t.Fatalf("ensureCreatePrereqs() error = %v", err)
		}
		if src != cfg.BaseRootFSPath {
			t.Fatalf("reflinkCloneFile src = %q, want %q", src, cfg.BaseRootFSPath)
		}
		if !strings.HasPrefix(dest, cfg.InstancesDir()+string(os.PathSeparator)) {
			t.Fatalf("reflinkCloneFile dest = %q, want path under %q", dest, cfg.InstancesDir())
		}
	})

	t.Run("accepts installer-style data dir permissions", func(t *testing.T) {
		dataDirInfo, err := os.Stat(cfg.DataDirAbs())
		if err != nil {
			t.Fatalf("Stat(data dir): %v", err)
		}
		dataDirMode := dataDirInfo.Mode().Perm()
		t.Cleanup(func() {
			if err := os.Chmod(cfg.DataDirAbs(), dataDirMode); err != nil {
				t.Fatalf("restore data dir mode: %v", err)
			}
		})

		if err := os.MkdirAll(cfg.InstancesDir(), 0o770); err != nil {
			t.Fatalf("MkdirAll(instances dir): %v", err)
		}
		if err := os.Chmod(cfg.InstancesDir(), 0o770); err != nil {
			t.Fatalf("Chmod(instances dir): %v", err)
		}
		if err := os.Chmod(cfg.DataDirAbs(), 0o555); err != nil {
			t.Fatalf("Chmod(data dir): %v", err)
		}

		var dest string
		reflinkCloneFile = func(_ context.Context, _, gotDest string) error {
			dest = gotDest
			return nil
		}

		p := &Provisioner{cfg: cfg, tsClient: &tailscale.Client{}}
		if err := p.ensureCreatePrereqs(context.Background(), false, config.Image{Kernel: kernelPath, RootFS: rootfsPath}, model.Instance{Kind: model.KindVM}); err != nil {
			t.Fatalf("ensureCreatePrereqs() with installer-style permissions error = %v", err)
		}
		if !strings.HasPrefix(dest, cfg.InstancesDir()+string(os.PathSeparator)) {
			t.Fatalf("reflinkCloneFile dest = %q, want path under %q", dest, cfg.InstancesDir())
		}
	})

	t.Run("rejects storage without reflink support", func(t *testing.T) {
		reflinkCloneFile = func(context.Context, string, string) error {
			return errors.New("operation not supported")
		}
		p := &Provisioner{cfg: cfg, tsClient: &tailscale.Client{}}
		err := p.ensureCreatePrereqs(context.Background(), false, config.Image{Kernel: kernelPath, RootFS: rootfsPath}, model.Instance{Kind: model.KindVM})
		if err == nil || !strings.Contains(err.Error(), "must be reflink-cloneable into data dir") {
			t.Fatalf("ensureCreatePrereqs() error = %v", err)
		}
	})
}

func TestResolveCreateOptions(t *testing.T) {
	cfg := loadProvisionTestConfig(t, nil)
	p := &Provisioner{cfg: cfg}

	resolved, needsResize, err := p.resolveCreateOptions(CreateOptions{VCPUCount: 4, MemoryMiB: 2048, RootFSSizeBytes: 8 << 30}, 4<<30)
	if err != nil {
		t.Fatalf("resolveCreateOptions() error = %v", err)
	}
	if resolved.VCPUCount != 4 || resolved.MemoryMiB != 2048 || resolved.RootFSSizeBytes != 8<<30 {
		t.Fatalf("resolveCreateOptions() = %#v", resolved)
	}
	if !needsResize {
		t.Fatalf("resolveCreateOptions() needsResize = false, want true")
	}

	resolved, needsResize, err = p.resolveCreateOptions(CreateOptions{}, 4<<30)
	if err != nil {
		t.Fatalf("resolveCreateOptions(defaults) error = %v", err)
	}
	if resolved.VCPUCount != cfg.VCPUCount || resolved.MemoryMiB != cfg.MemoryMiB || resolved.RootFSSizeBytes != 4<<30 {
		t.Fatalf("resolveCreateOptions(defaults) = %#v", resolved)
	}
	if needsResize {
		t.Fatalf("resolveCreateOptions(defaults) needsResize = true, want false")
	}

	if _, _, err := p.resolveCreateOptions(CreateOptions{RootFSSizeBytes: (4 << 30) - 1}, 4<<30); err == nil || !strings.Contains(err.Error(), "smaller than the base image size") {
		t.Fatalf("resolveCreateOptions(smaller rootfs) error = %v", err)
	}
	if _, _, err := p.resolveCreateOptions(CreateOptions{VCPUCount: 3}, 4<<30); err == nil || !strings.Contains(err.Error(), "vm vcpu count must be 1 or an even number") {
		t.Fatalf("resolveCreateOptions(odd vcpus) error = %v", err)
	}
	if _, _, err := p.resolveCreateOptions(CreateOptions{VCPUCount: config.MaxVCPUCount + 1}, 4<<30); err == nil || !strings.Contains(err.Error(), "vm vcpu count must be <= 32") {
		t.Fatalf("resolveCreateOptions(too many vcpus) error = %v", err)
	}
}

func TestCreateMemoryPoolRejectsWhenHostMemoryBudgetIsExceeded(t *testing.T) {
	ctx := context.Background()
	cfg := loadProvisionTestConfig(t, nil)
	st := newProvisionTestStore(t, cfg)
	p := &Provisioner{
		cfg:   cfg,
		log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		store: st,
		readHostMemoryBytes: func() (int64, error) {
			return 1024 * format.MiB, nil
		},
	}

	if _, err := p.CreateMemoryPool(ctx, "pool-a", model.Actor{UserLogin: "alice@example.com", NodeName: "laptop"}, 768*format.MiB); err == nil || !strings.Contains(err.Error(), "insufficient host memory reservation budget") {
		t.Fatalf("CreateMemoryPool() error = %v", err)
	}
	pools, err := st.ListMemoryPools(ctx)
	if err != nil {
		t.Fatalf("ListMemoryPools(): %v", err)
	}
	if len(pools) != 0 {
		t.Fatalf("ListMemoryPools() = %#v, want no pools", pools)
	}
}

func TestResizeMemoryPool(t *testing.T) {
	for _, tc := range []struct {
		name      string
		size      int64
		state     string
		pid       int
		runnerErr error
		wantErr   string
	}{
		{name: "shrink to largest member", size: 768 * format.MiB, state: model.StateStopped},
		{name: "below largest member", size: 768*format.MiB - 1, state: model.StateStopped, wantErr: "exceeds memory pool"},
		{name: "grow to budget", size: 1536 * format.MiB, state: model.StateStopped},
		{name: "over budget", size: 1536*format.MiB + 1, state: model.StateStopped, wantErr: "insufficient host memory"},
		{name: "running", size: 768 * format.MiB, state: model.StateReady},
		{name: "grow running", size: 1536 * format.MiB, state: model.StateReady},
		{name: "starting", size: 768 * format.MiB, state: model.StateProvisioning, wantErr: "must be ready or stopped"},
		{name: "stopping", size: 768 * format.MiB, state: model.StateStopping, wantErr: "must be ready or stopped"},
		{name: "failed", size: 768 * format.MiB, state: model.StateFailed, wantErr: "must be ready or stopped"},
		{name: "stale pid", size: 768 * format.MiB, state: model.StateStopped, pid: 123, wantErr: "must be ready or stopped"},
		{name: "no-op running", size: 1024 * format.MiB, state: model.StateReady},
		{name: "zero", size: 0, state: model.StateStopped, wantErr: "must be positive"},
		{name: "negative", size: -1, state: model.StateStopped, wantErr: "must be positive"},
		{name: "busy pool", size: 768 * format.MiB, state: model.StateReady, runnerErr: &vmrunner.MemoryPoolResizeRejected{Reason: "too busy to shrink"}, wantErr: "too busy to shrink"},
		{name: "empty pool", size: 1},
		{name: "deleted member", size: 1, state: model.StateDeleted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			cfg := loadProvisionTestConfig(t, nil)
			st := newProvisionTestStore(t, cfg)
			p := &Provisioner{cfg: cfg, store: st, vmRunner: &recordingVMRunner{resizeMemoryPoolErr: tc.runnerErr},
				readHostMemoryBytes: func() (int64, error) { return (hostMemoryReserveMiB + 1536) * format.MiB, nil },
			}
			now := time.Date(2026, time.March, 29, 12, 0, 0, 0, time.UTC)
			pool := model.MemoryPool{ID: "pool-id", Name: "pool-a", ReservedBytes: 1024 * format.MiB, CreatedAt: now, UpdatedAt: now, CreatedByUser: "alice"}
			if err := st.CreateMemoryPool(ctx, pool); err != nil {
				t.Fatal(err)
			}
			if tc.state != "" {
				// Their sum exceeds the shrink target; each guest must fit independently.
				for i, ram := range []int64{512, 768} {
					inst := provisionTestInstance(cfg, fmt.Sprintf("member-%d", i), tc.state, now)
					inst.MemoryMode, inst.MemoryPoolID, inst.MemoryMiB = model.MemoryModePool, pool.ID, ram
					inst.FirecrackerPID = tc.pid
					if err := st.CreateInstance(ctx, inst); err != nil {
						t.Fatal(err)
					}
				}
			}
			resized, err := p.ResizeMemoryPool(ctx, pool.Name, tc.size)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error = %v, want %q", err, tc.wantErr)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if err := st.CheckMemoryPoolResize(ctx, pool.ID); err != nil {
				t.Fatalf("terminal result left a pending operation: %v", err)
			}
			stored, err := st.GetMemoryPoolByName(ctx, pool.Name)
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantErr != "" || tc.size == pool.ReservedBytes {
				if !reflect.DeepEqual(stored, pool) {
					t.Fatalf("pool changed on failure/no-op: %+v", stored)
				}
			} else {
				if stored.ReservedBytes != tc.size || !stored.UpdatedAt.After(now) || !reflect.DeepEqual(stored, resized) {
					t.Fatalf("unexpected pool: %+v, returned %+v", stored, resized)
				}
				stored.ReservedBytes, stored.UpdatedAt = pool.ReservedBytes, pool.UpdatedAt
				if !reflect.DeepEqual(stored, pool) {
					t.Fatalf("resize changed pool identity: %+v", stored)
				}
				reserved, err := p.totalReservedHostMemoryBytes(ctx, "")
				if err != nil || reserved != tc.size {
					t.Fatalf("reserved = %d, %v; want %d", reserved, err, tc.size)
				}
			}
		})
	}
}

type delayedPoolRunner struct {
	noopVMRunner
	resize func(context.Context, vmrunner.ResizeMemoryPoolRequest) error
}

func (r delayedPoolRunner) ResizeMemoryPool(ctx context.Context, req vmrunner.ResizeMemoryPoolRequest) error {
	return r.resize(ctx, req)
}

func TestPendingPoolResizeFencesConcurrentDelete(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cfg := loadProvisionTestConfig(t, nil)
	st := newProvisionTestStore(t, cfg)
	started := make(chan vmrunner.ResizeMemoryPoolRequest, 1)
	runner := delayedPoolRunner{resize: func(ctx context.Context, req vmrunner.ResizeMemoryPoolRequest) error {
		started <- req
		<-ctx.Done()
		return ctx.Err()
	}}
	p := &Provisioner{cfg: cfg, store: st, vmRunner: runner, readHostMemoryBytes: func() (int64, error) { return 8 << 30, nil }}
	pool, err := p.CreateMemoryPool(ctx, "pool-a", model.Actor{}, 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	requestCtx, interrupt := context.WithCancel(ctx)
	defer interrupt()
	done := make(chan error, 1)
	go func() {
		_, err := p.ResizeMemoryPool(requestCtx, pool.Name, 2<<30)
		done <- err
	}()
	var req vmrunner.ResizeMemoryPoolRequest
	select {
	case req = <-started:
	case err := <-done:
		t.Fatal("resize did not reach runner:", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	// An independent admission mutex and an empty pool leave the durable
	// resize fence as the only thing preventing deletion during the RPC.
	record := &recordingVMRunner{}
	other := &Provisioner{cfg: cfg, store: st, vmRunner: record}
	_, deleteErr := other.DeleteMemoryPool(ctx, pool.Name)
	interrupt()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupted resize: %v", err)
	}
	if deleteErr == nil || !strings.Contains(deleteErr.Error(), "resize pending") || len(record.deletedPools) != 0 {
		t.Fatalf("delete not fenced: %v, runner calls: %+v", deleteErr, record.deletedPools)
	}
	stored, err := st.GetMemoryPoolByName(ctx, pool.Name)
	if err != nil || stored.ID != pool.ID || stored.ReservedBytes != 2<<30 {
		t.Fatalf("lost reservation: %+v, %v", stored, err)
	}
	op, err := st.PendingMemoryPoolResize(ctx, pool.ID)
	if err != nil || op.RequestID == "" || op.RequestID != req.RequestID || op.SizeBytes != stored.ReservedBytes {
		t.Fatalf("lost resize request: %+v, %v", op, err)
	}
	if _, err := other.ResizeMemoryPool(ctx, pool.Name, op.SizeBytes); err != nil {
		t.Fatal(err)
	}
	if _, err := other.DeleteMemoryPool(ctx, pool.Name); err != nil {
		t.Fatal(err)
	}
	if _, found, err := st.FindMemoryPoolByName(ctx, pool.Name); err != nil || found || len(record.deletedPools) != 1 {
		t.Fatalf("pool not removed after retry: found=%t, runner calls=%+v, err=%v", found, record.deletedPools, err)
	}
	if err := st.CheckMemoryPoolResize(ctx, pool.ID); err != nil {
		t.Fatal(err)
	}
}

func TestPoolShrinkRestartAfterRunnerSuccess(t *testing.T) {
	ctx := t.Context()
	cfg := loadProvisionTestConfig(t, nil)
	st := newProvisionTestStore(t, cfg)
	now := time.Now().UTC()
	pool := model.MemoryPool{ID: "pool-id", Name: "pool-a", ReservedBytes: 4 << 30, CreatedAt: now, UpdatedAt: now}
	if err := st.CreateMemoryPool(ctx, pool); err != nil {
		t.Fatal(err)
	}
	requestCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var applied vmrunner.ResizeMemoryPoolRequest
	calls := 0
	runner := delayedPoolRunner{resize: func(_ context.Context, req vmrunner.ResizeMemoryPoolRequest) error {
		calls++
		if calls == 1 {
			applied = req
			cancel() // Runner succeeded, but SQLite cannot commit the smaller reservation.
		} else if req != applied {
			t.Fatalf("retry changed runner request: %+v, want %+v", req, applied)
		}
		return nil
	}}
	p := &Provisioner{cfg: cfg, store: st, vmRunner: runner}
	if _, err := p.ResizeMemoryPool(requestCtx, pool.Name, 2<<30); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected canceled finish, got %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st = newProvisionTestStore(t, cfg)
	if got, err := st.GetMemoryPoolByID(ctx, pool.ID); err != nil || got.ReservedBytes != pool.ReservedBytes {
		t.Fatalf("released reservation before commit: %+v, %v", got, err)
	}
	if op, err := st.PendingMemoryPoolResize(ctx, pool.ID); err != nil || op.RequestID == "" || op.RequestID != applied.RequestID || op.SizeBytes != 2<<30 {
		t.Fatalf("lost pending shrink: %+v, %v", op, err)
	}
	p = &Provisioner{cfg: cfg, store: st, vmRunner: runner}
	if _, err := p.ResizeMemoryPool(ctx, pool.Name, 2<<30); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("expected initial runner call and one retry, got %d calls", calls)
	}
	if got, err := st.GetMemoryPoolByID(ctx, pool.ID); err != nil || got.ReservedBytes != 2<<30 {
		t.Fatalf("shrink not committed: %+v, %v", got, err)
	}
	if err := st.CheckMemoryPoolResize(ctx, pool.ID); err != nil {
		t.Fatal(err)
	}
}

func TestCanceledPoolResizeFencesLaterOperations(t *testing.T) {
	ctx := context.Background()
	cfg := loadProvisionTestConfig(t, nil)
	st := newProvisionTestStore(t, cfg)
	now := time.Now().UTC()
	pool := model.MemoryPool{ID: "pool-id", Name: "pool-a", ReservedBytes: 1 << 30, CreatedAt: now, UpdatedAt: now}
	if err := st.CreateMemoryPool(ctx, pool); err != nil {
		t.Fatal(err)
	}
	inst := provisionTestInstance(cfg, "member", model.StateStopped, now)
	inst.MemoryMode, inst.MemoryPoolID, inst.MemoryMiB = model.MemoryModePool, pool.ID, 512
	if err := st.CreateInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	arrived := make(chan struct{})
	first := true
	var original vmrunner.ResizeMemoryPoolRequest
	runner := delayedPoolRunner{resize: func(ctx context.Context, req vmrunner.ResizeMemoryPoolRequest) error {
		if first {
			first = false
			original = req
			close(arrived)
			<-ctx.Done() // The server may still apply this request after the client returns.
			return ctx.Err()
		}
		if req.SizeBytes == 2<<30 && req != original {
			return errors.New("retry changed operation identity")
		}
		return nil
	}}
	p := &Provisioner{cfg: cfg, store: st, vmRunner: runner, readHostMemoryBytes: func() (int64, error) { return 8 << 30, nil }}
	requestCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := p.ResizeMemoryPool(requestCtx, pool.Name, 2<<30); done <- err }()
	<-arrived
	cancel()
	if err := <-done; err == nil {
		t.Fatal("canceled resize succeeded")
	}
	// Reconstruct the control plane: the fence must survive its restart.
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st = newProvisionTestStore(t, cfg)
	p = &Provisioner{cfg: cfg, store: st, vmRunner: runner, readHostMemoryBytes: func() (int64, error) { return 8 << 30, nil }}
	if _, err := p.ResizeMemoryPool(ctx, pool.Name, 1<<30); err == nil || !strings.Contains(err.Error(), "pending") {
		t.Fatalf("later resize was not fenced: %v", err)
	}
	if _, err := p.DeleteMemoryPool(ctx, pool.Name); err == nil || !strings.Contains(err.Error(), "pending") {
		t.Fatalf("delete was not fenced: %v", err)
	}
	if _, err := p.Resize(ctx, inst.Name, CreateOptions{MemoryMiB: 768}); err == nil || !strings.Contains(err.Error(), "pending") {
		t.Fatalf("member RAM change was not fenced: %v", err)
	}
	stored, err := st.GetMemoryPoolByName(ctx, pool.Name)
	if err != nil || stored.ReservedBytes != 2<<30 {
		t.Fatalf("reservation released: %+v, %v", stored, err)
	}
	if _, err := p.ResizeMemoryPool(ctx, pool.Name, 2<<30); err != nil {
		t.Fatal(err)
	}
	if _, err := p.ResizeMemoryPool(ctx, pool.Name, 1<<30); err != nil {
		t.Fatal(err)
	}
}

func TestResizeMemoryPoolRetriesFailedGrowth(t *testing.T) {
	ctx := context.Background()
	cfg := loadProvisionTestConfig(t, nil)
	st := newProvisionTestStore(t, cfg)
	runner := &recordingVMRunner{resizeMemoryPoolErr: errors.New("runner unavailable"), livePoolSize: 1024 * format.MiB}
	p := &Provisioner{cfg: cfg, store: st, vmRunner: runner,
		readHostMemoryBytes: func() (int64, error) { return (hostMemoryReserveMiB + 1536) * format.MiB, nil },
	}
	now := time.Now().UTC()
	pool := model.MemoryPool{ID: "pool-id", Name: "pool-a", ReservedBytes: 1024 * format.MiB, CreatedAt: now, UpdatedAt: now}
	if err := st.CreateMemoryPool(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if _, err := p.ResizeMemoryPool(ctx, pool.Name, 1536*format.MiB); err == nil || !strings.Contains(err.Error(), "reservation retained") {
		t.Fatalf("error = %v", err)
	}
	stored, err := st.GetMemoryPoolByName(ctx, pool.Name)
	if err != nil || stored.ReservedBytes != 1536*format.MiB || runner.livePoolSize != 1024*format.MiB {
		t.Fatalf("reservation not retained: %+v, live %d, %v", stored, runner.livePoolSize, err)
	}
	if _, err := p.CreateMemoryPool(ctx, "other", model.Actor{}, 1); err == nil {
		t.Fatal("uncertain growth released host budget")
	}
	runner.resizeMemoryPoolErr = nil
	if _, err := p.ResizeMemoryPool(ctx, pool.Name, 1536*format.MiB); err != nil {
		t.Fatal(err)
	}
	if runner.livePoolSize != 1536*format.MiB {
		t.Fatalf("retry did not apply live limit: %d", runner.livePoolSize)
	}
}

func TestRejectedPoolGrowthRetainsReservation(t *testing.T) {
	ctx := context.Background()
	cfg := loadProvisionTestConfig(t, nil)
	st := newProvisionTestStore(t, cfg)
	runner := &recordingVMRunner{resizeMemoryPoolErr: &vmrunner.MemoryPoolResizeRejected{Reason: "cannot read limit"}}
	p := &Provisioner{cfg: cfg, store: st, vmRunner: runner,
		readHostMemoryBytes: func() (int64, error) { return 8 << 30, nil },
	}
	now := time.Now().UTC()
	pool := model.MemoryPool{ID: "pool-id", Name: "pool-a", ReservedBytes: 1 << 30, CreatedAt: now, UpdatedAt: now}
	if err := st.CreateMemoryPool(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if _, err := p.ResizeMemoryPool(ctx, pool.Name, 2<<30); err == nil {
		t.Fatal("rejected growth succeeded")
	}
	stored, err := st.GetMemoryPoolByName(ctx, pool.Name)
	if err != nil || stored.ReservedBytes != 2<<30 {
		t.Fatalf("reservation = %+v, %v", stored, err)
	}
	if err := st.CheckMemoryPoolResize(ctx, pool.ID); err != nil {
		t.Fatalf("confirmed rejection left fence: %v", err)
	}
	runner.resizeMemoryPoolErr = nil
	if _, err := p.ResizeMemoryPool(ctx, pool.Name, 1<<30); err != nil {
		t.Fatal(err)
	}
	stored, err = st.GetMemoryPoolByName(ctx, pool.Name)
	if err != nil || stored.ReservedBytes != 1<<30 {
		t.Fatalf("reservation not recovered: %+v, %v", stored, err)
	}
}

func TestDeleteMemoryPoolKeepsStoreRecordWhenVMRunnerCleanupFails(t *testing.T) {
	ctx := context.Background()
	cfg := loadProvisionTestConfig(t, nil)
	st := newProvisionTestStore(t, cfg)
	pool := model.MemoryPool{
		ID:            "pool-a-id",
		Name:          "pool-a",
		ReservedBytes: 1024 * format.MiB,
		CreatedAt:     time.Date(2026, time.March, 29, 12, 0, 0, 0, time.UTC),
		UpdatedAt:     time.Date(2026, time.March, 29, 12, 0, 0, 0, time.UTC),
		CreatedByUser: "alice@example.com",
		CreatedByNode: "laptop",
	}
	if err := st.CreateMemoryPool(ctx, pool); err != nil {
		t.Fatalf("CreateMemoryPool(): %v", err)
	}

	stub := &recordingVMRunner{deleteMemoryPoolErr: errors.New("cleanup failed")}
	p := &Provisioner{
		cfg:      cfg,
		log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
		store:    st,
		vmRunner: stub,
	}

	if _, err := p.DeleteMemoryPool(ctx, pool.Name); err == nil || !strings.Contains(err.Error(), "cleanup failed") {
		t.Fatalf("DeleteMemoryPool() error = %v", err)
	}
	if !reflect.DeepEqual(stub.deletedPools, []vmrunner.MemoryPoolRequest{{Name: pool.Name}}) {
		t.Fatalf("DeleteMemoryPool() vmrunner calls = %#v", stub.deletedPools)
	}
	if _, found, err := st.FindMemoryPoolByName(ctx, pool.Name); err != nil {
		t.Fatalf("FindMemoryPoolByName(): %v", err)
	} else if !found {
		t.Fatal("DeleteMemoryPool() should leave the pool record in place when vmrunner cleanup fails")
	}
}

func TestCreateRejectsPooledInstanceLargerThanPoolReservation(t *testing.T) {
	ctx := context.Background()
	oldLoopDevicesForPath := loopDevicesForPath
	oldReflinkCloneFile := reflinkCloneFile
	t.Cleanup(func() {
		loopDevicesForPath = oldLoopDevicesForPath
		reflinkCloneFile = oldReflinkCloneFile
	})

	baseDir := t.TempDir()
	baseKernel := filepath.Join(baseDir, "images", "vmlinux")
	baseRootFS := filepath.Join(baseDir, "images", "rootfs.img")
	cfg := loadProvisionTestConfig(t, map[string]string{
		"SRV_BASE_KERNEL":     baseKernel,
		"SRV_BASE_ROOTFS":     baseRootFS,
		"TS_TAILNET":          "tailnet.example.com",
		"TS_CLIENT_SECRET":    "secret",
		"SRV_GUEST_AUTH_TAGS": "tag:microvm",
	})
	st := newProvisionTestStore(t, cfg)
	p := &Provisioner{
		cfg:           cfg,
		log:           slog.New(slog.NewTextHandler(io.Discard, nil)),
		store:         st,
		tsClient:      &tailscale.Client{},
		networkHelper: panicNetworkHelper{t: t},
		vmRunner:      panicVMRunner{t: t},
		readHostMemoryBytes: func() (int64, error) {
			return 8 * 1024 * format.MiB, nil
		},
		readFilesystemUsage: func(string) (host.FilesystemUsage, error) {
			return host.FilesystemUsage{Total: 128 * format.GiB, Available: 127 * format.GiB, Used: format.GiB}, nil
		},
	}
	if err := os.MkdirAll(cfg.InstancesDir(), 0o770); err != nil {
		t.Fatalf("MkdirAll(instances dir): %v", err)
	}
	for _, path := range []string{baseKernel, baseRootFS} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("MkdirAll(%q): %v", filepath.Dir(path), err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
			t.Fatalf("WriteFile(%q): %v", path, err)
		}
	}
	if err := os.Truncate(baseRootFS, 4*format.MiB); err != nil {
		t.Fatalf("Truncate(baseRootFS): %v", err)
	}
	loopDevicesForPath = func(string) (string, error) { return "", nil }
	reflinkCloneFile = func(context.Context, string, string) error { return nil }

	pool := model.MemoryPool{
		ID:            "pool-a-id",
		Name:          "pool-a",
		ReservedBytes: 1024 * format.MiB,
		CreatedAt:     time.Date(2026, time.March, 29, 12, 0, 0, 0, time.UTC),
		UpdatedAt:     time.Date(2026, time.March, 29, 12, 0, 0, 0, time.UTC),
		CreatedByUser: "alice@example.com",
		CreatedByNode: "laptop",
	}
	if err := st.CreateMemoryPool(ctx, pool); err != nil {
		t.Fatalf("CreateMemoryPool(): %v", err)
	}

	if _, err := p.Create(ctx, "demo", model.Actor{UserLogin: "alice@example.com", NodeName: "laptop"}, CreateOptions{MemoryMiB: 2048, MemoryPoolName: pool.Name}); !errors.Is(err, ErrCreateRejected) || !strings.Contains(err.Error(), "exceeds memory pool") {
		t.Fatalf("Create() pooled capacity error = %v", err)
	}
	if _, err := p.Create(ctx, "demo", model.Actor{UserLogin: "alice@example.com", NodeName: "laptop"}, CreateOptions{MemoryMiB: 512, MemoryPoolName: "missing"}); !errors.Is(err, ErrCreateRejected) || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("Create() missing pool error = %v", err)
	}
	if _, found, err := st.FindInstance(ctx, "demo"); err != nil {
		t.Fatalf("FindInstance(): %v", err)
	} else if found {
		t.Fatal("Create() should fail before persisting an instance row")
	}
}

func TestCreateRejectsWhenHostDiskSpaceIsLow(t *testing.T) {
	oldLoopDevicesForPath := loopDevicesForPath
	oldReflinkCloneFile := reflinkCloneFile
	t.Cleanup(func() {
		loopDevicesForPath = oldLoopDevicesForPath
		reflinkCloneFile = oldReflinkCloneFile
	})

	baseDir := t.TempDir()
	baseKernel := filepath.Join(baseDir, "images", "vmlinux")
	baseRootFS := filepath.Join(baseDir, "images", "rootfs.img")
	cfg := loadProvisionTestConfig(t, map[string]string{
		"SRV_BASE_KERNEL":     baseKernel,
		"SRV_BASE_ROOTFS":     baseRootFS,
		"TS_TAILNET":          "tailnet.example.com",
		"TS_CLIENT_SECRET":    "secret",
		"SRV_GUEST_AUTH_TAGS": "tag:microvm",
	})
	st := newProvisionTestStore(t, cfg)
	p := &Provisioner{
		cfg:      cfg,
		log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
		store:    st,
		tsClient: &tailscale.Client{},
		readHostMemoryBytes: func() (int64, error) {
			return 8 * 1024 * format.MiB, nil
		},
		readFilesystemUsage: func(string) (host.FilesystemUsage, error) {
			return host.FilesystemUsage{Total: 128 * format.GiB, Available: 512 * format.MiB, Used: 127 * format.GiB}, nil
		},
	}
	if err := os.MkdirAll(cfg.InstancesDir(), 0o770); err != nil {
		t.Fatalf("MkdirAll(instances dir): %v", err)
	}

	for _, path := range []string{baseKernel, baseRootFS} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("MkdirAll(%q): %v", filepath.Dir(path), err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
			t.Fatalf("WriteFile(%q): %v", path, err)
		}
	}
	if err := os.Truncate(baseRootFS, 4*format.MiB); err != nil {
		t.Fatalf("Truncate(baseRootFS): %v", err)
	}

	loopDevicesForPath = func(string) (string, error) { return "", nil }
	reflinkCloneFile = func(context.Context, string, string) error { return nil }

	if _, err := p.Create(context.Background(), "demo", model.Actor{UserLogin: "alice@example.com"}, CreateOptions{}); err == nil || !strings.Contains(err.Error(), "insufficient available disk space") {
		t.Fatalf("Create() disk capacity error = %v", err)
	}
	p.cfg.Images = map[string]config.Image{"debian-13": {Kernel: baseKernel, RootFS: baseRootFS}}
	p.cfg.BaseRootFSPath = "/unavailable/arch/rootfs.img"
	if _, err := p.Create(context.Background(), "demo", model.Actor{UserLogin: "alice@example.com"}, CreateOptions{Image: "debian-13"}); err == nil || !strings.Contains(err.Error(), "insufficient available disk space") {
		t.Fatalf("Create() must use the selected rootfs for admission, not the Arch default: %v", err)
	}
	if _, err := p.Create(context.Background(), "demo", model.Actor{}, CreateOptions{Image: "unknown"}); err == nil || !strings.Contains(err.Error(), "unknown image") {
		t.Fatalf("Create() must reject an unknown image before touching storage: %v", err)
	}
	if _, found, err := st.FindInstance(context.Background(), "demo"); err != nil {
		t.Fatalf("FindInstance(): %v", err)
	} else if found {
		t.Fatal("Create() should fail before persisting an instance row")
	}
}

func TestEffectiveMachineConfigUsesInstanceOverrides(t *testing.T) {
	cfg := loadProvisionTestConfig(t, nil)
	p := &Provisioner{cfg: cfg}
	inst := provisionTestInstance(cfg, "demo", model.StateStopped, time.Now().UTC())
	inst.VCPUCount = 4
	inst.MemoryMiB = 4096

	if got := p.effectiveVCPUCount(inst); got != 4 {
		t.Fatalf("effectiveVCPUCount() = %d, want 4", got)
	}
	if got := p.effectiveMemoryMiB(inst); got != 4096 {
		t.Fatalf("effectiveMemoryMiB() = %d, want 4096", got)
	}

	inst.VCPUCount = 0
	inst.MemoryMiB = 0
	if got := p.effectiveVCPUCount(inst); got != cfg.VCPUCount {
		t.Fatalf("effectiveVCPUCount() fallback = %d, want %d", got, cfg.VCPUCount)
	}
	if got := p.effectiveMemoryMiB(inst); got != cfg.MemoryMiB {
		t.Fatalf("effectiveMemoryMiB() fallback = %d, want %d", got, cfg.MemoryMiB)
	}
}

func TestEnsureInstanceRuntimePermissions(t *testing.T) {
	cfg := loadProvisionTestConfig(t, nil)
	p := &Provisioner{cfg: cfg}
	inst := provisionTestInstance(cfg, "demo", model.StateStopped, time.Now().UTC())

	if err := os.MkdirAll(filepath.Dir(inst.RootFSPath), 0o755); err != nil {
		t.Fatalf("MkdirAll(instance dir): %v", err)
	}
	if err := os.WriteFile(inst.RootFSPath, []byte("rootfs"), 0o644); err != nil {
		t.Fatalf("WriteFile(rootfs): %v", err)
	}
	if err := os.WriteFile(inst.LogPath, []byte("log"), 0o644); err != nil {
		t.Fatalf("WriteFile(log): %v", err)
	}
	if err := os.WriteFile(inst.SerialLogPath, []byte("serial"), 0o644); err != nil {
		t.Fatalf("WriteFile(serial): %v", err)
	}

	if err := p.ensureInstanceRuntimePermissions(inst); err != nil {
		t.Fatalf("ensureInstanceRuntimePermissions(): %v", err)
	}

	assertMode := func(path string, want os.FileMode) {
		t.Helper()
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("Stat(%s): %v", path, err)
		}
		if got := info.Mode().Perm(); got != want {
			t.Fatalf("mode for %s = %o, want %o", path, got, want)
		}
	}

	assertMode(filepath.Dir(inst.RootFSPath), 0o770)
	assertMode(inst.RootFSPath, 0o660)
	assertMode(inst.LogPath, 0o644)
	assertMode(inst.SerialLogPath, 0o644)
}

func TestEnsureStartPrereqsAllowsStoppedInstanceWithoutStoredTailnetIdentity(t *testing.T) {
	firecrackerBin := filepath.Join(t.TempDir(), "bin", "firecracker")
	cfg := loadProvisionTestConfig(t, map[string]string{
		"SRV_FIRECRACKER_BIN": firecrackerBin,
	})
	p := &Provisioner{cfg: cfg, tsClient: &tailscale.Client{}}
	inst := provisionTestInstance(cfg, "demo", model.StateStopped, time.Date(2026, time.March, 29, 12, 0, 0, 0, time.UTC))
	p.applyConfiguredBootArtifacts(&inst)

	if err := os.MkdirAll(filepath.Dir(inst.RootFSPath), 0o755); err != nil {
		t.Fatalf("MkdirAll(instance dir): %v", err)
	}
	for _, path := range []string{inst.RootFSPath, inst.KernelPath, inst.InitrdPath, cfg.FirecrackerBinary} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("MkdirAll(%q): %v", filepath.Dir(path), err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
			t.Fatalf("WriteFile(%q): %v", path, err)
		}
	}

	if err := p.ensureStartPrereqs(inst); err != nil {
		t.Fatalf("ensureStartPrereqs() without prior tailnet identity: %v", err)
	}

	inst.TailscaleName = "demo.tailnet"
	if err := p.ensureStartPrereqs(inst); err != nil {
		t.Fatalf("ensureStartPrereqs() with prior tailnet identity: %v", err)
	}
	if err := os.Remove(inst.RootFSPath); err != nil {
		t.Fatal(err)
	}
	if p.ensureStartPrereqs(inst) == nil {
		t.Fatal("missing image accepted")
	}
	inst.RootFSBinding = model.RootFSBinding{Pool: "thin", Token: "59a91679-dc44-40b6-809b-7f336d0a73d1"}
	if err := p.ensureStartPrereqs(inst); err != nil {
		t.Fatal(err)
	}
	if err := p.ensureInstanceRuntimePermissions(inst); err != nil {
		t.Fatal(err)
	}
}

func TestEnsureStartPrereqsRejectsDeletingInstance(t *testing.T) {
	cfg := loadProvisionTestConfig(t, nil)
	p := &Provisioner{cfg: cfg, tsClient: &tailscale.Client{}}
	inst := provisionTestInstance(cfg, "demo", model.StateDeleting, time.Date(2026, time.March, 29, 12, 0, 0, 0, time.UTC))

	if err := p.ensureStartPrereqs(inst); err == nil || !strings.Contains(err.Error(), `instance "demo" is being deleted`) {
		t.Fatalf("ensureStartPrereqs() error = %v", err)
	}
}

func TestStartRejectsWhenHostMemoryIsLow(t *testing.T) {
	ctx := context.Background()
	cfg := loadProvisionTestConfig(t, nil)
	st := newProvisionTestStore(t, cfg)
	p := &Provisioner{
		cfg:           cfg,
		log:           slog.New(slog.NewTextHandler(io.Discard, nil)),
		store:         st,
		tsClient:      &tailscale.Client{},
		networkHelper: panicNetworkHelper{t: t},
		vmRunner:      panicVMRunner{t: t},
		readHostMemoryBytes: func() (int64, error) {
			return 1024 * format.MiB, nil
		},
	}
	inst := provisionTestInstance(cfg, "demo", model.StateStopped, time.Date(2026, time.March, 29, 12, 0, 0, 0, time.UTC))
	if err := os.MkdirAll(filepath.Dir(inst.RootFSPath), 0o755); err != nil {
		t.Fatalf("MkdirAll(rootfs dir): %v", err)
	}
	for _, path := range []string{inst.RootFSPath, inst.KernelPath, inst.InitrdPath} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("MkdirAll(%q): %v", filepath.Dir(path), err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
			t.Fatalf("WriteFile(%q): %v", path, err)
		}
	}
	if err := st.CreateInstance(ctx, inst); err != nil {
		t.Fatalf("CreateInstance(): %v", err)
	}

	if _, err := p.Start(ctx, inst.Name); !errors.Is(err, ErrStartRejected) || !strings.Contains(err.Error(), "insufficient host memory") {
		t.Fatalf("Start() memory capacity error = %v", err)
	}
}

func TestStartReconcilesLateTailnetJoinForRunningInstance(t *testing.T) {
	oldListTailnetDevices := listTailnetDevices
	t.Cleanup(func() { listTailnetDevices = oldListTailnetDevices })
	listTailnetDevices = func(context.Context, *tailscale.Client) ([]tailscale.Device, error) {
		return []tailscale.Device{{
			NodeID:    "node-demo",
			Hostname:  "demo",
			Name:      "demo.tailnet.ts.net",
			Addresses: []string{"100.64.0.10"},
		}}, nil
	}

	ctx := context.Background()
	cfg := loadProvisionTestConfig(t, nil)
	st := newProvisionTestStore(t, cfg)
	p := &Provisioner{cfg: cfg, log: slog.New(slog.NewTextHandler(io.Discard, nil)), store: st, tsClient: &tailscale.Client{}, localClient: &readinessTestClient{}, vmRunner: panicVMRunner{t}}
	inst := provisionTestInstance(cfg, "demo", model.StateAwaitingTailnet, time.Date(2026, time.March, 29, 12, 0, 0, 0, time.UTC))
	inst.SocketPath = readinessTestSocket(t)
	inst.FirecrackerPID = os.Getpid()
	inst.TailscaleName = "demo"
	inst.TailscaleIP = "100.64.0.10"
	inst.LastError = errGuestNotReady.Error()
	if err := st.CreateInstance(ctx, inst); err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}

	wrongRuntime := inst
	wrongRuntime.FirecrackerPID = os.Getppid()
	if err := st.UpdateInstance(ctx, wrongRuntime); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Start(ctx, "demo"); err == nil {
		t.Fatal("accepted an API socket belonging to a different runtime")
	}
	if err := st.UpdateInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	got, err := p.Start(ctx, "demo")
	if err != nil {
		t.Fatalf("Start(): %v", err)
	}
	if got.State != model.StateReady {
		t.Fatalf("Start() state = %q, want %q", got.State, model.StateReady)
	}
	if got.TailscaleName != "demo" {
		t.Fatalf("Start() tailscale name = %q, want demo", got.TailscaleName)
	}
	if got.TailscaleIP != "100.64.0.10" {
		t.Fatalf("Start() tailscale ip = %q, want 100.64.0.10", got.TailscaleIP)
	}
	if got.LastError != "" {
		t.Fatalf("Start() last error = %q, want empty", got.LastError)
	}

	stored, err := st.GetInstance(ctx, "demo")
	if err != nil {
		t.Fatalf("GetInstance(): %v", err)
	}
	if stored.State != model.StateReady || stored.TailscaleName != "demo" || stored.TailscaleIP != "100.64.0.10" {
		t.Fatalf("stored instance = %#v", stored)
	}
}

func TestWarmStartReadinessAndRecovery(t *testing.T) {
	for _, scenario := range []string{"debian-image", "unchanged-last-seen", "lost-start-response", "unknown-start", "probe-timeout", "cancel-after-boot", "cancel-node-only-start", "cancel-node-only-reconcile", "cancel-during-probe", "api-error", "wrong-node", "duplicate-name", "ping-error-result", "wrong-peer", "address-mismatch", "key-change"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			cfg := loadProvisionTestConfig(t, map[string]string{"SRV_GUEST_READY_TIMEOUT": "40ms"})
			cfg.OutboundInterface = "eth0"
			st := newProvisionTestStore(t, cfg)
			inst := provisionTestInstance(cfg, "demo", model.StateStopped, time.Now().UTC())
			inst.TailscaleName, inst.TailscaleIP = "demo", "100.64.0.10"
			if strings.HasPrefix(scenario, "cancel-node-only") {
				inst.TailscaleName, inst.TailscaleIP = "", ""
			}
			inst.InitrdPath = ""
			if scenario == "debian-image" {
				inst.Image = "debian-13"
				cfg.BaseKernelPath = "/unrelated/arch/vmlinux"
				cfg.BaseInitrdPath = "/unrelated/arch/initrd"
			}
			// Managed readiness must use the privileged runner's attestation;
			// the control plane cannot access the jailed API socket.
			inst.SocketPath = filepath.Join(t.TempDir(), "inaccessible.sock")
			for _, path := range []string{inst.RootFSPath, inst.KernelPath} {
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte("fixture"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if err := st.CreateInstance(ctx, inst); err != nil {
				t.Fatal(err)
			}
			booted, recover := false, false
			oldList := listTailnetDevices
			t.Cleanup(func() { listTailnetDevices = oldList })
			listTailnetDevices = func(context.Context, *tailscale.Client) ([]tailscale.Device, error) {
				if booted && !recover && scenario == "api-error" {
					return nil, errors.New("control API unavailable")
				}
				device := tailscale.Device{NodeID: "node-demo", Hostname: "demo", Addresses: []string{"100.64.0.10"}, LastSeen: &tailscale.Time{Time: time.Unix(123, 0)}}
				if booted && scenario != "unchanged-last-seen" {
					device.LastSeen = &tailscale.Time{Time: time.Unix(456, 0)}
				}
				if booted && !recover && scenario == "duplicate-name" {
					return []tailscale.Device{device, device}, nil
				}
				if booted && !recover && scenario == "wrong-node" {
					device.NodeID = "another-node"
				}
				return []tailscale.Device{device}, nil
			}
			client := &readinessTestClient{}
			if scenario == "ping-error-result" {
				client.ping = func(context.Context, netip.Addr) (*ipnstate.PingResult, error) {
					return &ipnstate.PingResult{IP: "100.64.0.10", NodeIP: "100.64.0.10", Err: "no matching peer"}, nil
				}
			}
			if scenario == "wrong-peer" || scenario == "address-mismatch" || scenario == "key-change" {
				calls := 0
				client.status = func() (*ipnstate.Status, error) {
					status, _ := (&readinessTestClient{}).Status(context.Background())
					calls++
					for _, peer := range status.Peer {
						switch scenario {
						case "wrong-peer":
							peer.ID = "another-node"
						case "address-mismatch":
							peer.TailscaleIPs = []netip.Addr{netip.MustParseAddr("100.64.0.11")}
						case "key-change":
							if calls > 1 {
								peer.PublicKey = key.NewNode().Public()
							}
						}
					}
					return status, nil
				}
			}
			if scenario == "probe-timeout" || scenario == "cancel-during-probe" {
				client.ping = func(probeCtx context.Context, _ netip.Addr) (*ipnstate.PingResult, error) {
					if scenario == "cancel-during-probe" {
						cancel()
					}
					<-probeCtx.Done()
					return nil, probeCtx.Err()
				}
			}
			runner := readinessStartRunner{panicVMRunner: panicVMRunner{t}, lostResponse: scenario == "lost-start-response" || scenario == "unknown-start", unknown: func() bool { return scenario == "unknown-start" && !recover }, start: func() {
				if booted {
					t.Fatal("recovery attempted a second boot")
				}
				booted = true
				if scenario == "cancel-after-boot" || strings.HasPrefix(scenario, "cancel-node-only") {
					cancel()
				}
			}}
			p := &Provisioner{cfg: cfg, log: slog.New(slog.NewTextHandler(io.Discard, nil)), store: st, tsClient: &tailscale.Client{}, localClient: client, networkHelper: noopNetworkHelper{}, vmRunner: runner, readHostMemoryBytes: func() (int64, error) { return 64 << 30, nil }}
			_, err := p.Start(ctx, inst.Name)
			if scenario == "debian-image" || scenario == "unchanged-last-seen" || scenario == "lost-start-response" {
				if err != nil {
					t.Fatal(err)
				}
			} else {
				if err == nil {
					t.Fatal("unverified guest was marked ready")
				}
				if strings.HasPrefix(scenario, "cancel-") && !errors.Is(err, context.Canceled) {
					t.Fatalf("lost cancellation cause: %v", err)
				}
				pending, readErr := st.GetInstance(context.Background(), inst.Name)
				if readErr != nil {
					t.Fatal(readErr)
				}
				wantState, wantPID := model.StateAwaitingTailnet, os.Getpid()
				if scenario == "unknown-start" {
					wantState, wantPID = model.StateProvisioning, 0
				}
				if pending.State != wantState || pending.FirecrackerPID != wantPID || pending.LastError == "" || pending.StartRequestID == "" || pending.StartBootID == "" {
					t.Fatalf("lost pending runtime: %#v", pending)
				}
				if _, err := os.Stat(inst.RootFSPath); err != nil {
					t.Fatalf("lost guest disk: %v", err)
				}
				recover = true
				client.ping = nil
				client.status = nil
				// Recovery also commits and rereads SQLite state. Only the failed
				// probe needs the short deadline, not the successful retry.
				p.cfg.GuestReadyTimeout = time.Second
				var recovered model.Instance
				if scenario == "cancel-node-only-reconcile" {
					recovered, err = p.ReconcileInstance(context.Background(), inst.Name)
				} else {
					recovered, err = p.Start(context.Background(), inst.Name)
				}
				if err != nil {
					t.Fatalf("recover: %v", err)
				}
				if recovered.StartRequestID != pending.StartRequestID {
					t.Fatal("recovery replaced the launch attempt")
				}
			}
			ready, err := st.GetInstance(context.Background(), inst.Name)
			if err != nil {
				t.Fatal(err)
			}
			if ready.State != model.StateReady || ready.FirecrackerPID != os.Getpid() || ready.LastError != "" || ready.TailscaleIP != "100.64.0.10" {
				t.Fatalf("unexpected ready state: %#v", ready)
			}
			if ready.Image != inst.Image || ready.KernelPath != inst.KernelPath || ready.InitrdPath != inst.InitrdPath {
				t.Fatalf("start changed the selected image or boot artifacts: %#v", ready)
			}
		})
	}
}

func TestColdReadinessRequiresThisGuestsEnrollment(t *testing.T) {
	oldList := listTailnetDevices
	t.Cleanup(func() { listTailnetDevices = oldList })
	listTailnetDevices = func(context.Context, *tailscale.Client) ([]tailscale.Device, error) {
		return []tailscale.Device{{NodeID: "node-demo", Hostname: "demo", Addresses: []string{"100.64.0.10"}}}, nil
	}
	for _, scenario := range []string{"matching", "old-nonce", "wrong-node", "missing", "conflicting"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			cfg := loadProvisionTestConfig(t, map[string]string{"SRV_GUEST_READY_TIMEOUT": "20ms"})
			st := newProvisionTestStore(t, cfg)
			inst := provisionTestInstance(cfg, "demo", model.StateAwaitingTailnet, time.Now().UTC())
			inst.SocketPath, inst.FirecrackerPID = readinessTestSocket(t), os.Getpid()
			inst.StartRequestID, inst.StartBootID = "this-attempt", "test-boot"
			inst.TailscaleName, inst.TailscaleIP = "", ""
			inst.SerialLogPath = filepath.Join(t.TempDir(), "serial.log")
			nonce, node := "this-attempt", "node-demo"
			if scenario == "old-nonce" {
				nonce = "old-attempt"
			}
			if scenario == "wrong-node" {
				node = "other-node"
			}
			report := fmt.Sprintf("srv-enrollment: {\"nonce\":%q,\"node_id\":%q}\n", nonce, node)
			if scenario == "missing" {
				report = "guest booted\n"
			}
			if scenario == "conflicting" {
				report += "srv-enrollment: {\"nonce\":\"this-attempt\",\"node_id\":\"other-node\"}\n"
			}
			if err := os.WriteFile(inst.SerialLogPath, []byte(report), 0600); err != nil {
				t.Fatal(err)
			}
			if err := st.CreateInstance(ctx, inst); err != nil {
				t.Fatal(err)
			}
			runner := readinessStartRunner{panicVMRunner: panicVMRunner{t}, start: func() { t.Fatal("pending cold guest rebooted") }}
			p := &Provisioner{cfg: cfg, store: st, log: slog.New(slog.NewTextHandler(io.Discard, nil)), vmRunner: runner, tsClient: &tailscale.Client{}, localClient: &readinessTestClient{}}
			_, err := p.ReconcileInstance(ctx, inst.Name)
			if (err == nil) != (scenario == "matching") {
				t.Fatalf("unexpected readiness: %v", err)
			}
			got, err := st.GetInstance(ctx, inst.Name)
			if err != nil {
				t.Fatal(err)
			}
			want := model.StateAwaitingTailnet
			if scenario == "matching" {
				want = model.StateReady
			}
			if got.State != want || got.FirecrackerPID != os.Getpid() {
				t.Fatalf("unexpected state: %#v", got)
			}
			if scenario == "matching" && got.TailnetNodeID != "node-demo" {
				t.Fatal("enrollment identity was not saved")
			}
		})
	}
}

func TestFailedShutdownPreservesGuestOnDeleteAndRestore(t *testing.T) {
	for _, operation := range []string{"delete", "restore"} {
		t.Run(operation, func(t *testing.T) {
			ctx := context.Background()
			cfg := loadProvisionTestConfig(t, nil)
			st := newProvisionTestStore(t, cfg)
			inst := provisionTestInstance(cfg, "demo", model.StateReady, time.Now().UTC())
			inst.FirecrackerPID = os.Getpid()
			if err := os.MkdirAll(filepath.Dir(inst.RootFSPath), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(inst.RootFSPath, []byte("guest-data"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(inst.SerialLogPath, []byte("reboot: Power off not available: System halted instead\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := st.CreateInstance(ctx, inst); err != nil {
				t.Fatal(err)
			}
			p := &Provisioner{cfg: cfg, store: st, log: slog.New(slog.NewTextHandler(io.Discard, nil)), vmRunner: readinessStopRunner{panicVMRunner{t}}, networkHelper: panicNetworkHelper{t}}
			p.SetCleanup("backend", func(context.Context, model.Instance) error { return nil })
			var err error
			if operation == "delete" {
				_, err = p.Delete(ctx, inst.Name)
			} else {
				err = p.RestoreInstance(ctx, inst.Name)
			}
			if err == nil {
				t.Fatal("failed shutdown reported success")
			}
			got, err := st.GetInstance(ctx, inst.Name)
			if err != nil {
				t.Fatal(err)
			}
			want := model.StateStopping
			if operation == "delete" {
				want = model.StateDeleting
			}
			if got.State != want || got.FirecrackerPID != inst.FirecrackerPID {
				t.Fatalf("runtime forgotten: %#v", got)
			}
			data, err := os.ReadFile(inst.RootFSPath)
			if err != nil || string(data) != "guest-data" {
				t.Fatalf("guest disk changed: %q, %v", data, err)
			}
		})
	}
}

func TestReconciliationRetriesCleanupWithoutReleasingGuest(t *testing.T) {
	for _, intent := range []string{model.StateReady, model.StateStopping, model.StateDeleting} {
		t.Run(intent, func(t *testing.T) {
			ctx := context.Background()
			cfg := loadProvisionTestConfig(t, nil)
			st := newProvisionTestStore(t, cfg)
			inst := provisionTestInstance(cfg, "demo", intent, time.Now().UTC())
			inst.FirecrackerPID = math.MaxInt32
			if err := os.MkdirAll(filepath.Dir(inst.RootFSPath), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(inst.RootFSPath, []byte("preserve-me"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := st.CreateInstance(ctx, inst); err != nil {
				t.Fatal(err)
			}
			p := &Provisioner{cfg: cfg, store: st, log: slog.New(slog.NewTextHandler(io.Discard, nil)), vmRunner: noopVMRunner{}, networkHelper: failingCleanupNetworkHelper{}}
			p.SetCleanup("backend", func(context.Context, model.Instance) error { return nil })
			if _, err := p.ReconcileInstance(ctx, inst.Name); err == nil {
				t.Fatal("failed cleanup reported success")
			}
			pending, err := st.GetInstance(ctx, inst.Name)
			if err != nil {
				t.Fatal(err)
			}
			wantPending := model.StateStopping
			if intent == model.StateDeleting {
				wantPending = intent
			}
			if pending.State != wantPending || pending.FirecrackerPID != inst.FirecrackerPID {
				t.Fatalf("cleanup intent lost: %#v", pending)
			}
			if _, err := p.CreateBackup(ctx, inst.Name); err == nil {
				t.Fatal("backup bypassed incomplete lifecycle cleanup")
			}
			if data, err := os.ReadFile(inst.RootFSPath); err != nil || string(data) != "preserve-me" {
				t.Fatalf("disk changed: %q %v", data, err)
			}
			p.networkHelper = noopNetworkHelper{}
			got, err := p.ReconcileInstance(ctx, inst.Name)
			if err != nil {
				t.Fatal(err)
			}
			want := model.StateStopped
			if intent == model.StateDeleting {
				want = model.StateDeleted
			}
			if got.State != want || got.FirecrackerPID != 0 {
				t.Fatalf("cleanup not completed: %#v", got)
			}
			if _, err := p.ReconcileInstance(ctx, inst.Name); err != nil {
				t.Fatalf("repeat reconcile: %v", err)
			}
		})
	}
}

type failingCleanupNetworkHelper struct{ noopNetworkHelper }

func (failingCleanupNetworkHelper) FinalizeInstanceNetwork(context.Context, nethelper.FinalizeRequest) error {
	return errors.New("network helper unavailable")
}

func (failingCleanupNetworkHelper) CleanupInstanceNetwork(context.Context, nethelper.CleanupRequest) error {
	return errors.New("network helper unavailable")
}

func TestInterruptedStopCannotBePromotedOrAutoStarted(t *testing.T) {
	ctx := context.Background()
	cfg := loadProvisionTestConfig(t, nil)
	st := newProvisionTestStore(t, cfg)
	inst := provisionTestInstance(cfg, "demo", model.StateAwaitingTailnet, time.Now().UTC())
	inst.FirecrackerPID = os.Getpid()
	inst.TailscaleName, inst.TailscaleIP = "demo", "100.64.0.10"
	if err := st.CreateInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	p := &Provisioner{cfg: cfg, store: st, log: slog.New(slog.NewTextHandler(io.Discard, nil)), vmRunner: readinessStopRunner{panicVMRunner{t}}, networkHelper: panicNetworkHelper{t}}
	if _, err := p.Stop(ctx, inst.Name); err == nil {
		t.Fatal("failed shutdown reported success")
	}
	pending, err := st.GetInstance(ctx, inst.Name)
	if err != nil {
		t.Fatal(err)
	}
	if pending.State != model.StateStopping || pending.FirecrackerPID != inst.FirecrackerPID || pending.LastError == "" {
		t.Fatalf("lost stop intent/runtime: %#v", pending)
	}
	p.vmRunner = panicVMRunner{t}
	if _, err := p.Start(ctx, inst.Name); err == nil {
		t.Fatal("start overrode stop intent")
	}
	// Even after the old process exits, inspect and startup must leave the
	// unfinished helper cleanup for an explicit stop retry.
	pending.FirecrackerPID = 1 << 30
	if err := st.UpdateInstance(ctx, pending); err != nil {
		t.Fatal(err)
	}
	if _, err := p.ReconcileInstanceRuntime(ctx, inst.Name); err != nil {
		t.Fatal(err)
	}
	if err := p.RestoreInstance(ctx, inst.Name); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Start(ctx, inst.Name); err == nil {
		t.Fatal("exited runtime erased stop intent")
	}
	got, err := st.GetInstance(ctx, inst.Name)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, pending) {
		t.Fatalf("stop intent changed: %#v", got)
	}
	allocatedMemory := func() int64 {
		t.Helper()
		summary, err := p.CapacitySummary(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, resource := range summary.Capacity {
			if resource.Resource == "memory" {
				return resource.Allocated
			}
		}
		t.Fatal("capacity summary omitted memory")
		return 0
	}
	if allocatedMemory() == 0 {
		t.Fatal("unfinished stop released its memory reservation")
	}
	p.vmRunner, p.networkHelper = noopVMRunner{}, noopNetworkHelper{}
	if _, err := p.Stop(ctx, inst.Name); err != nil {
		t.Fatal(err)
	}
	got, err = st.GetInstance(ctx, inst.Name)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != model.StateStopped || got.FirecrackerPID != 0 || got.LastError != "" {
		t.Fatalf("stop retry did not finish: %#v", got)
	}
	if allocatedMemory() != 0 {
		t.Fatal("completed stop retained its memory reservation")
	}
}

func TestEnsureStartPrereqsPreservesStoredKernelPath(t *testing.T) {
	currentKernel := filepath.Join(t.TempDir(), "images", "current-vmlinux")
	cfg := loadProvisionTestConfig(t, map[string]string{
		"SRV_BASE_KERNEL": currentKernel,
	})
	p := &Provisioner{cfg: cfg, tsClient: &tailscale.Client{}}
	inst := provisionTestInstance(cfg, "demo", model.StateStopped, time.Date(2026, time.March, 29, 12, 0, 0, 0, time.UTC))
	inst.KernelPath = filepath.Join(t.TempDir(), "images", "old-vmlinux")
	storedKernel := inst.KernelPath
	inst.TailscaleName = "demo.tailnet"
	p.applyConfiguredBootArtifacts(&inst)

	for _, path := range []string{inst.RootFSPath, inst.KernelPath, inst.InitrdPath} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("MkdirAll(%q): %v", filepath.Dir(path), err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
			t.Fatalf("WriteFile(%q): %v", path, err)
		}
	}

	if err := p.ensureStartPrereqs(inst); err != nil {
		t.Fatalf("ensureStartPrereqs() with refreshed base kernel: %v", err)
	}

	if inst.KernelPath != storedKernel {
		t.Fatalf("applyConfiguredBootArtifacts() kernel path = %q, want %q", inst.KernelPath, storedKernel)
	}
}

func TestCheckRootFSRunsForcedRepairOnlyForStoppedInstance(t *testing.T) {
	tests := []struct {
		name       string
		state      string
		livePID    bool
		exitCode   int
		wantErr    string
		wantCalled bool
	}{
		{name: "clean", state: model.StateStopped, exitCode: 0, wantCalled: true},
		{name: "corrected", state: model.StateStopped, exitCode: 1, wantCalled: true},
		{name: "uncorrected", state: model.StateStopped, exitCode: 4, wantErr: "check rootfs filesystem", wantCalled: true},
		{name: "running", state: model.StateReady, exitCode: 0, wantErr: "must be stopped before fsck"},
		{name: "stopped with live pid", state: model.StateStopped, livePID: true, exitCode: 0, wantErr: "must be stopped before fsck"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			cfg := loadProvisionTestConfig(t, nil)
			st := newProvisionTestStore(t, cfg)
			p := &Provisioner{cfg: cfg, log: slog.New(slog.NewTextHandler(io.Discard, nil)), store: st}

			inst := provisionTestInstance(cfg, "demo", tt.state, time.Date(2026, time.March, 29, 12, 0, 0, 0, time.UTC))
			if tt.livePID {
				inst.FirecrackerPID = os.Getpid()
			}
			if err := os.MkdirAll(filepath.Dir(inst.RootFSPath), 0o755); err != nil {
				t.Fatalf("MkdirAll(rootfs dir): %v", err)
			}
			if err := os.WriteFile(inst.RootFSPath, []byte("rootfs"), 0o644); err != nil {
				t.Fatalf("WriteFile(rootfs): %v", err)
			}
			if err := st.CreateInstance(ctx, inst); err != nil {
				t.Fatalf("CreateInstance: %v", err)
			}

			binDir := filepath.Join(t.TempDir(), "bin")
			if err := os.MkdirAll(binDir, 0o755); err != nil {
				t.Fatalf("MkdirAll(bin): %v", err)
			}
			callsPath := filepath.Join(t.TempDir(), "calls")
			e2fsck := filepath.Join(binDir, "e2fsck")
			script := fmt.Sprintf("#!/bin/sh\necho e2fsck \"$@\" >> %q\nexit %d\n", callsPath, tt.exitCode)
			if err := os.WriteFile(e2fsck, []byte(script), 0o755); err != nil {
				t.Fatalf("WriteFile(e2fsck): %v", err)
			}
			t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

			if tt.name == "clean" {
				offloadTestDisk(t, p, inst)
			}
			_, err := p.CheckRootFS(ctx, inst.Name)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("CheckRootFS(): %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("CheckRootFS() error = %v, want containing %q", err, tt.wantErr)
			}

			calls, readErr := os.ReadFile(callsPath)
			if tt.wantCalled {
				if readErr != nil {
					t.Fatalf("ReadFile(calls): %v", readErr)
				}
				want := fmt.Sprintf("e2fsck -f -p %s\n", inst.RootFSPath)
				if string(calls) != want {
					t.Fatalf("fsck calls = %q, want %q", string(calls), want)
				}
			} else if !os.IsNotExist(readErr) {
				t.Fatalf("e2fsck unexpectedly ran, calls = %q, read error = %v", string(calls), readErr)
			}

			events, err := st.ListEvents(ctx, inst.ID, 10)
			if err != nil {
				t.Fatalf("ListEvents(): %v", err)
			}
			var checked bool
			for _, evt := range events {
				if evt.Type == "storage" && evt.Message == "rootfs filesystem checked" {
					checked = true
				}
			}
			if want := tt.wantErr == ""; checked != want {
				t.Fatalf("filesystem checked event = %v, want %v; events = %#v", checked, want, events)
			}
			stored, err := st.GetInstance(ctx, inst.Name)
			if err != nil {
				t.Fatalf("GetInstance(): %v", err)
			}
			if stored.State != tt.state || stored.FirecrackerPID != inst.FirecrackerPID {
				t.Fatalf("CheckRootFS changed lifecycle state: before=%#v after=%#v", inst, stored)
			}
		})
	}
}

func TestResizeStoppedInstanceUpdatesStoredConfigAndGrowsRootFS(t *testing.T) {
	const testMiB = int64(1024 * 1024)

	ctx := context.Background()
	cfg := loadProvisionTestConfig(t, nil)
	st := newProvisionTestStore(t, cfg)
	p := &Provisioner{cfg: cfg, log: slog.New(slog.NewTextHandler(io.Discard, nil)), store: st}

	inst := provisionTestInstance(cfg, "demo", model.StateStopped, time.Date(2026, time.March, 29, 12, 0, 0, 0, time.UTC))
	inst.RootFSSizeBytes = 8 * testMiB
	if err := os.MkdirAll(filepath.Dir(inst.RootFSPath), 0o755); err != nil {
		t.Fatalf("MkdirAll(rootfs dir): %v", err)
	}
	if err := os.WriteFile(inst.RootFSPath, nil, 0o644); err != nil {
		t.Fatalf("WriteFile(rootfs): %v", err)
	}
	if err := os.Truncate(inst.RootFSPath, inst.RootFSSizeBytes); err != nil {
		t.Fatalf("Truncate(rootfs): %v", err)
	}
	if err := st.CreateInstance(ctx, inst); err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}

	binDir := filepath.Join(t.TempDir(), "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatalf("MkdirAll(bin): %v", err)
	}
	callsPath := filepath.Join(t.TempDir(), "calls")
	e2fsck := filepath.Join(binDir, "e2fsck")
	if err := os.WriteFile(e2fsck, []byte("#!/bin/sh\necho e2fsck \"$@\" >> \""+callsPath+"\"\nexit 1\n"), 0o755); err != nil {
		t.Fatalf("WriteFile(e2fsck): %v", err)
	}
	resize2fs := filepath.Join(binDir, "resize2fs")
	if err := os.WriteFile(resize2fs, []byte("#!/bin/sh\necho resize2fs \"$@\" >> \""+callsPath+"\"\nexit 0\n"), 0o755); err != nil {
		t.Fatalf("WriteFile(resize2fs): %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	offloadTestDisk(t, p, inst)
	resized, err := p.Resize(ctx, inst.Name, CreateOptions{VCPUCount: 4, MemoryMiB: 4096, RootFSSizeBytes: 12 * testMiB})
	if err != nil {
		t.Fatalf("Resize(): %v", err)
	}
	if resized.VCPUCount != 4 || resized.MemoryMiB != 4096 || resized.RootFSSizeBytes != 12*testMiB {
		t.Fatalf("Resize() returned %#v", resized)
	}

	info, err := os.Stat(inst.RootFSPath)
	if err != nil {
		t.Fatalf("Stat(rootfs): %v", err)
	}
	if info.Size() != 12*testMiB {
		t.Fatalf("rootfs size after resize = %d, want %d", info.Size(), 12*testMiB)
	}
	calls, err := os.ReadFile(callsPath)
	if err != nil {
		t.Fatalf("ReadFile(calls): %v", err)
	}
	wantCalls := fmt.Sprintf("e2fsck -f -p %s\nresize2fs %s\n", inst.RootFSPath, inst.RootFSPath)
	if string(calls) != wantCalls {
		t.Fatalf("resize tool calls = %q, want %q", string(calls), wantCalls)
	}

	stored, err := st.GetInstance(ctx, inst.Name)
	if err != nil {
		t.Fatalf("GetInstance(): %v", err)
	}
	if stored.VCPUCount != 4 || stored.MemoryMiB != 4096 || stored.RootFSSizeBytes != 12*testMiB {
		t.Fatalf("stored instance = %#v", stored)
	}

	events, err := st.ListEvents(ctx, inst.ID, 10)
	if err != nil {
		t.Fatalf("ListEvents(): %v", err)
	}
	var sawResize bool
	var sawStorage bool
	for _, evt := range events {
		if evt.Type == "resize" && evt.Message == "instance config updated" {
			sawResize = true
		}
		if evt.Type == "storage" && evt.Message == "rootfs expanded for instance" {
			sawStorage = true
		}
	}
	if !sawResize || !sawStorage {
		t.Fatalf("expected resize and storage events, got %#v", events)
	}
}

func TestResizeFailsWhenRootFSCheckCannotRepair(t *testing.T) {
	const testMiB = int64(1024 * 1024)

	ctx := context.Background()
	cfg := loadProvisionTestConfig(t, nil)
	st := newProvisionTestStore(t, cfg)
	p := &Provisioner{cfg: cfg, log: slog.New(slog.NewTextHandler(io.Discard, nil)), store: st}

	inst := provisionTestInstance(cfg, "demo", model.StateStopped, time.Date(2026, time.March, 29, 12, 0, 0, 0, time.UTC))
	inst.RootFSSizeBytes = 8 * testMiB
	if err := os.MkdirAll(filepath.Dir(inst.RootFSPath), 0o755); err != nil {
		t.Fatalf("MkdirAll(rootfs dir): %v", err)
	}
	if err := os.WriteFile(inst.RootFSPath, nil, 0o644); err != nil {
		t.Fatalf("WriteFile(rootfs): %v", err)
	}
	if err := os.Truncate(inst.RootFSPath, inst.RootFSSizeBytes); err != nil {
		t.Fatalf("Truncate(rootfs): %v", err)
	}
	if err := st.CreateInstance(ctx, inst); err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}

	binDir := filepath.Join(t.TempDir(), "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatalf("MkdirAll(bin): %v", err)
	}
	callsPath := filepath.Join(t.TempDir(), "calls")
	e2fsck := filepath.Join(binDir, "e2fsck")
	if err := os.WriteFile(e2fsck, []byte("#!/bin/sh\necho e2fsck \"$@\" >> \""+callsPath+"\"\necho unrepaired >&2\nexit 4\n"), 0o755); err != nil {
		t.Fatalf("WriteFile(e2fsck): %v", err)
	}
	resize2fs := filepath.Join(binDir, "resize2fs")
	if err := os.WriteFile(resize2fs, []byte("#!/bin/sh\necho resize2fs \"$@\" >> \""+callsPath+"\"\nexit 0\n"), 0o755); err != nil {
		t.Fatalf("WriteFile(resize2fs): %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	_, err := p.Resize(ctx, inst.Name, CreateOptions{RootFSSizeBytes: 12 * testMiB})
	if err == nil || !strings.Contains(err.Error(), "check rootfs filesystem before resize") {
		t.Fatalf("Resize() error = %v, want rootfs check error", err)
	}
	info, err := os.Stat(inst.RootFSPath)
	if err != nil {
		t.Fatalf("Stat(rootfs): %v", err)
	}
	if info.Size() != 8*testMiB {
		t.Fatalf("rootfs size after failed resize = %d, want %d", info.Size(), 8*testMiB)
	}
	calls, err := os.ReadFile(callsPath)
	if err != nil {
		t.Fatalf("ReadFile(calls): %v", err)
	}
	wantCalls := fmt.Sprintf("e2fsck -f -p %s\n", inst.RootFSPath)
	if string(calls) != wantCalls {
		t.Fatalf("resize tool calls = %q, want %q", string(calls), wantCalls)
	}
}

func TestResizeRetriesFilesystemResizeWhenImageFileAlreadyExpanded(t *testing.T) {
	const testMiB = int64(1024 * 1024)

	ctx := context.Background()
	cfg := loadProvisionTestConfig(t, nil)
	st := newProvisionTestStore(t, cfg)
	p := &Provisioner{cfg: cfg, log: slog.New(slog.NewTextHandler(io.Discard, nil)), store: st,
		// No room for a full virtual rootfs reservation, but the runtime floor
		// remains available for this sparse image's filesystem resize.
		readFilesystemUsage: func(string) (host.FilesystemUsage, error) {
			return host.FilesystemUsage{Total: hostDiskReserveBytes + 1, Used: 1, Available: hostDiskReserveBytes}, nil
		},
	}

	inst := provisionTestInstance(cfg, "demo", model.StateStopped, time.Date(2026, time.March, 29, 12, 0, 0, 0, time.UTC))
	inst.RootFSSizeBytes = 8 * testMiB
	if err := os.MkdirAll(filepath.Dir(inst.RootFSPath), 0o755); err != nil {
		t.Fatalf("MkdirAll(rootfs dir): %v", err)
	}
	if err := os.WriteFile(inst.RootFSPath, nil, 0o644); err != nil {
		t.Fatalf("WriteFile(rootfs): %v", err)
	}
	if err := os.Truncate(inst.RootFSPath, 12*testMiB); err != nil {
		t.Fatalf("Truncate(rootfs): %v", err)
	}
	if err := st.CreateInstance(ctx, inst); err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}

	binDir := filepath.Join(t.TempDir(), "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatalf("MkdirAll(bin): %v", err)
	}
	callsPath := filepath.Join(t.TempDir(), "calls")
	e2fsck := filepath.Join(binDir, "e2fsck")
	if err := os.WriteFile(e2fsck, []byte("#!/bin/sh\necho e2fsck \"$@\" >> \""+callsPath+"\"\nexit 0\n"), 0o755); err != nil {
		t.Fatalf("WriteFile(e2fsck): %v", err)
	}
	resize2fs := filepath.Join(binDir, "resize2fs")
	if err := os.WriteFile(resize2fs, []byte("#!/bin/sh\necho resize2fs \"$@\" >> \""+callsPath+"\"\nexit 0\n"), 0o755); err != nil {
		t.Fatalf("WriteFile(resize2fs): %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	resized, err := p.Resize(ctx, inst.Name, CreateOptions{RootFSSizeBytes: 12 * testMiB})
	if err != nil {
		t.Fatalf("Resize(): %v", err)
	}
	if resized.RootFSSizeBytes != 12*testMiB {
		t.Fatalf("Resize() rootfs size = %d, want %d", resized.RootFSSizeBytes, 12*testMiB)
	}
	calls, err := os.ReadFile(callsPath)
	if err != nil {
		t.Fatalf("ReadFile(calls): %v", err)
	}
	wantCalls := fmt.Sprintf("e2fsck -f -p %s\nresize2fs %s\n", inst.RootFSPath, inst.RootFSPath)
	if string(calls) != wantCalls {
		t.Fatalf("resize tool calls = %q, want %q", string(calls), wantCalls)
	}
}

func TestE2fsckExitCodeAllowsContinue(t *testing.T) {
	tests := []struct {
		code int
		want bool
	}{
		{code: 0, want: true},
		{code: 1, want: true},
		{code: 2, want: true},
		{code: 3, want: true},
		{code: 4, want: false},
		{code: 5, want: false},
		{code: 8, want: false},
		{code: 16, want: false},
		{code: 32, want: false},
		{code: 128, want: false},
		{code: -1, want: false},
	}

	for _, tt := range tests {
		t.Run(fmt.Sprintf("%d", tt.code), func(t *testing.T) {
			if got := e2fsckExitCodeAllowsContinue(tt.code); got != tt.want {
				t.Fatalf("e2fsckExitCodeAllowsContinue(%d) = %v, want %v", tt.code, got, tt.want)
			}
		})
	}
}

func TestResizeRejectsShrinkingRootFS(t *testing.T) {
	const testMiB = int64(1024 * 1024)

	ctx := context.Background()
	cfg := loadProvisionTestConfig(t, nil)
	st := newProvisionTestStore(t, cfg)
	p := &Provisioner{cfg: cfg, log: slog.New(slog.NewTextHandler(io.Discard, nil)), store: st}

	inst := provisionTestInstance(cfg, "demo", model.StateStopped, time.Date(2026, time.March, 29, 12, 0, 0, 0, time.UTC))
	inst.RootFSSizeBytes = 8 * testMiB
	if err := os.MkdirAll(filepath.Dir(inst.RootFSPath), 0o755); err != nil {
		t.Fatalf("MkdirAll(rootfs dir): %v", err)
	}
	if err := os.WriteFile(inst.RootFSPath, nil, 0o644); err != nil {
		t.Fatalf("WriteFile(rootfs): %v", err)
	}
	if err := os.Truncate(inst.RootFSPath, inst.RootFSSizeBytes); err != nil {
		t.Fatalf("Truncate(rootfs): %v", err)
	}
	if err := st.CreateInstance(ctx, inst); err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}

	_, err := p.Resize(ctx, inst.Name, CreateOptions{RootFSSizeBytes: 4 * testMiB})
	if err == nil || !strings.Contains(err.Error(), "smaller than the current image size") {
		t.Fatalf("Resize() shrink error = %v", err)
	}

	info, err := os.Stat(inst.RootFSPath)
	if err != nil {
		t.Fatalf("Stat(rootfs): %v", err)
	}
	if info.Size() != 8*testMiB {
		t.Fatalf("rootfs size changed after failed shrink: %d", info.Size())
	}
}

func TestResizeRejectsPooledGuestMemoryLargerThanPoolReservation(t *testing.T) {
	ctx := context.Background()
	cfg := loadProvisionTestConfig(t, nil)
	st := newProvisionTestStore(t, cfg)
	p := &Provisioner{cfg: cfg, log: slog.New(slog.NewTextHandler(io.Discard, nil)), store: st, vmRunner: noopVMRunner{}}

	pool := model.MemoryPool{
		ID:            "pool-a-id",
		Name:          "pool-a",
		ReservedBytes: 1024 * format.MiB,
		CreatedAt:     time.Date(2026, time.March, 29, 12, 0, 0, 0, time.UTC),
		UpdatedAt:     time.Date(2026, time.March, 29, 12, 0, 0, 0, time.UTC),
		CreatedByUser: "alice@example.com",
		CreatedByNode: "laptop",
	}
	if err := st.CreateMemoryPool(ctx, pool); err != nil {
		t.Fatalf("CreateMemoryPool(): %v", err)
	}

	inst := provisionTestInstance(cfg, "demo", model.StateStopped, time.Date(2026, time.March, 29, 12, 0, 0, 0, time.UTC))
	inst.MemoryMode = model.MemoryModePool
	inst.MemoryPoolID = pool.ID
	inst.MemoryMiB = 512
	if err := st.CreateInstance(ctx, inst); err != nil {
		t.Fatalf("CreateInstance(): %v", err)
	}

	if _, err := p.Resize(ctx, inst.Name, CreateOptions{MemoryMiB: 2048}); err == nil || !strings.Contains(err.Error(), "exceeds memory pool") {
		t.Fatalf("Resize() pooled capacity error = %v", err)
	}
	stored, err := st.GetInstance(ctx, inst.Name)
	if err != nil {
		t.Fatalf("GetInstance(): %v", err)
	}
	if stored.MemoryMiB != 512 {
		t.Fatalf("stored.MemoryMiB = %d, want 512", stored.MemoryMiB)
	}
}

func TestResizeRejectsGrowingRootFSWhenHostDiskSpaceIsLow(t *testing.T) {
	const testMiB = int64(1024 * 1024)

	ctx := context.Background()
	cfg := loadProvisionTestConfig(t, nil)
	st := newProvisionTestStore(t, cfg)
	p := &Provisioner{
		cfg:   cfg,
		log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		store: st,
		readFilesystemUsage: func(string) (host.FilesystemUsage, error) {
			return host.FilesystemUsage{Total: 128 * format.GiB, Available: 256 * format.MiB, Used: 127 * format.GiB}, nil
		},
	}

	inst := provisionTestInstance(cfg, "demo", model.StateStopped, time.Date(2026, time.March, 29, 12, 0, 0, 0, time.UTC))
	inst.RootFSSizeBytes = 8 * testMiB
	if err := os.MkdirAll(filepath.Dir(inst.RootFSPath), 0o755); err != nil {
		t.Fatalf("MkdirAll(rootfs dir): %v", err)
	}
	if err := os.WriteFile(inst.RootFSPath, nil, 0o644); err != nil {
		t.Fatalf("WriteFile(rootfs): %v", err)
	}
	if err := os.Truncate(inst.RootFSPath, inst.RootFSSizeBytes); err != nil {
		t.Fatalf("Truncate(rootfs): %v", err)
	}
	if err := st.CreateInstance(ctx, inst); err != nil {
		t.Fatalf("CreateInstance(): %v", err)
	}

	binDir := filepath.Join(t.TempDir(), "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatalf("MkdirAll(bin): %v", err)
	}
	e2fsck := filepath.Join(binDir, "e2fsck")
	if err := os.WriteFile(e2fsck, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatalf("WriteFile(e2fsck): %v", err)
	}
	resize2fs := filepath.Join(binDir, "resize2fs")
	if err := os.WriteFile(resize2fs, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatalf("WriteFile(resize2fs): %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	if _, err := p.Resize(ctx, inst.Name, CreateOptions{RootFSSizeBytes: 12 * testMiB}); err == nil || !strings.Contains(err.Error(), "insufficient available disk space") {
		t.Fatalf("Resize() disk capacity error = %v", err)
	}
}

func TestCapacitySummaryIncludesDiskStorageDetails(t *testing.T) {
	oldReadProcMountInfo := storage.ReadProcMountInfo
	oldReadDirNames := storage.ReadDirNames
	oldReadTrimmedFile := storage.ReadTrimmedFile
	oldPathExists := storage.PathExists
	t.Cleanup(func() {
		storage.ReadProcMountInfo = oldReadProcMountInfo
		storage.ReadDirNames = oldReadDirNames
		storage.ReadTrimmedFile = oldReadTrimmedFile
		storage.PathExists = oldPathExists
	})

	ctx := context.Background()
	cfg := loadProvisionTestConfig(t, nil)
	st := newProvisionTestStore(t, cfg)
	for i, state := range []string{model.StateStopped, model.StateReady, model.StateFailed, model.StateDeleting, model.StateDeleted} {
		inst := provisionTestInstance(cfg, fmt.Sprintf("physical-%d", i), state, time.Now().UTC())
		inst.RootFSSizeBytes = 1024 * format.GiB
		if err := st.CreateInstance(ctx, inst); err != nil {
			t.Fatal(err)
		}
	}
	filesystemUsage := host.FilesystemUsage{
		Total:     128 * 1024 * format.MiB,
		Used:      37 * 1024 * format.MiB,
		Available: 89 * 1024 * format.MiB,
	}
	p := &Provisioner{
		cfg:   cfg,
		log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		store: st,
		readHostMemoryBytes: func() (int64, error) {
			return 8 * 1024 * format.MiB, nil
		},
		readFilesystemUsage: func(string) (host.FilesystemUsage, error) {
			return filesystemUsage, nil
		},
	}
	if err := os.MkdirAll(cfg.InstancesDir(), 0o755); err != nil {
		t.Fatalf("MkdirAll(instances dir): %v", err)
	}

	storage.ReadProcMountInfo = func() ([]byte, error) {
		line := fmt.Sprintf("36 25 0:32 / %s rw,relatime - btrfs /dev/md0 rw\n", cfg.InstancesDir())
		return []byte(line), nil
	}
	storage.ReadDirNames = func(path string) ([]string, error) {
		switch path {
		case "/sys/fs/btrfs":
			return []string{"fsid-1"}, nil
		case "/sys/fs/btrfs/fsid-1/devices":
			return []string{"md0"}, nil
		case "/sys/fs/btrfs/fsid-1/devinfo":
			return []string{"1"}, nil
		default:
			return nil, os.ErrNotExist
		}
	}
	storage.ReadTrimmedFile = func(path string) (string, error) {
		switch path {
		case "/sys/class/block/md0/dev":
			return "9:0", nil
		case "/sys/fs/btrfs/fsid-1/devinfo/1/missing":
			return "0", nil
		case "/sys/fs/btrfs/fsid-1/devinfo/1/error_stats":
			return "write_errs 0\nread_errs 0\nflush_errs 0\ncorruption_errs 0\ngeneration_errs 0", nil
		case "/sys/class/block/md0/md/array_state":
			return "clean", nil
		case "/sys/class/block/md0/md/degraded":
			return "0", nil
		case "/sys/class/block/md0/md/sync_action":
			return "idle", nil
		default:
			return "", os.ErrNotExist
		}
	}
	storage.PathExists = func(string) bool { return false }

	summary, err := p.CapacitySummary(ctx)
	if err != nil {
		t.Fatalf("CapacitySummary(): %v", err)
	}

	resources := make(map[string]host.CapacityResource, len(summary.Capacity))
	for _, resource := range summary.Capacity {
		resources[resource.Resource] = resource
	}
	disk := resources["disk"]
	want := []host.CapacityDetail{
		{Label: "BTRFS", Value: "DEVICE STATS CLEAN"},
		{Label: "MDADM", Value: "HEALTH O.K."},
	}
	if !reflect.DeepEqual(disk.Details, want) {
		t.Fatalf("disk details = %#v, want %#v", disk.Details, want)
	}
	wantFilesystem := &host.CapacityFilesystem{
		Used:      filesystemUsage.Used,
		Available: filesystemUsage.Available,
	}
	if disk.Total != filesystemUsage.Total || !reflect.DeepEqual(disk.Filesystem, wantFilesystem) {
		t.Fatalf("disk filesystem usage = %#v with total %d, want %#v with total %d", disk.Filesystem, disk.Total, wantFilesystem, filesystemUsage.Total)
	}
	if disk.Allocated != filesystemUsage.Used || disk.Budget != filesystemUsage.Total-hostDiskReserveBytes || disk.Left != filesystemUsage.Available-hostDiskReserveBytes {
		t.Fatalf("disk capacity must report measured usage, not logical reservations: %+v", disk)
	}
	if !strings.Contains(disk.Note, "measured") || !strings.Contains(disk.Note, "no virtual disk capacity promise") {
		t.Fatalf("disk note must distinguish physical measurement from a virtual promise: %q", disk.Note)
	}
	filesystemUsage.Available = hostDiskReserveBytes - 1
	summary, err = p.CapacitySummary(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, resource := range summary.Capacity {
		if resource.Resource == "disk" && resource.Left != -1 {
			t.Fatalf("disk status must show a breached floor, not clamp or promise capacity: %+v", resource)
		}
	}
}

func TestDiskCapacityUsesMeasuredBytesForSparseDeletedAndDeletingInstances(t *testing.T) {
	ctx := context.Background()
	cfg := loadProvisionTestConfig(t, nil)
	db := newProvisionTestStore(t, cfg)
	rootfsPath := filepath.Join(t.TempDir(), "rootfs.img")
	if err := os.WriteFile(rootfsPath, []byte("payload"), 0o644); err != nil {
		t.Fatalf("WriteFile(rootfs): %v", err)
	}
	if err := os.Truncate(rootfsPath, 64*format.MiB); err != nil {
		t.Fatalf("Truncate(rootfs): %v", err)
	}

	info, err := os.Stat(rootfsPath)
	if err != nil {
		t.Fatalf("Stat(rootfs): %v", err)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("Stat(rootfs) sys = %T, want *syscall.Stat_t", info.Sys())
	}

	p := &Provisioner{cfg: cfg, store: db,
		readFilesystemUsage: func(string) (host.FilesystemUsage, error) {
			return host.FilesystemUsage{Total: hostDiskReserveBytes + st.Blocks*512, Used: st.Blocks * 512, Available: hostDiskReserveBytes}, nil
		},
	}
	for _, state := range []string{model.StateDeleted, model.StateDeleting} {
		inst := provisionTestInstance(cfg, state, state, time.Now().UTC())
		inst.RootFSPath = rootfsPath
		inst.RootFSSizeBytes = 64 * format.MiB
		if err := db.CreateInstance(ctx, inst); err != nil {
			t.Fatal(err)
		}
		summary, err := p.CapacitySummary(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, resource := range summary.Capacity {
			if resource.Resource == "disk" && (resource.Allocated != st.Blocks*512 || resource.Left != 0) {
				t.Fatalf("%s sparse disk must use measured bytes exactly once: %+v", state, resource)
			}
		}
	}
}

func TestEnsureHostDiskCapacityUsesMeasuredAvailabilityIncludingRetainedDeletedFiles(t *testing.T) {
	ctx := context.Background()
	cfg := loadProvisionTestConfig(t, nil)
	st := newProvisionTestStore(t, cfg)
	rootfsPath := filepath.Join(cfg.InstancesDir(), "deleted", "rootfs.img")
	if err := os.MkdirAll(filepath.Dir(rootfsPath), 0o755); err != nil {
		t.Fatalf("MkdirAll(rootfs dir): %v", err)
	}
	if err := os.WriteFile(rootfsPath, []byte("payload"), 0o644); err != nil {
		t.Fatalf("WriteFile(rootfs): %v", err)
	}
	if err := os.Truncate(rootfsPath, 64*format.MiB); err != nil {
		t.Fatalf("Truncate(rootfs): %v", err)
	}

	info, err := os.Stat(rootfsPath)
	if err != nil {
		t.Fatalf("Stat(rootfs): %v", err)
	}
	stInfo, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("Stat(rootfs) sys = %T, want *syscall.Stat_t", info.Sys())
	}
	allocatedBytes := stInfo.Blocks * 512

	deleted := provisionTestInstance(cfg, "deleted", model.StateDeleted, time.Date(2026, time.March, 29, 12, 0, 0, 0, time.UTC))
	deleted.RootFSPath = rootfsPath
	deleted.RootFSSizeBytes = 64 * format.MiB
	deletedAt := deleted.CreatedAt.Add(time.Minute)
	deleted.DeletedAt = &deletedAt
	if err := st.CreateInstance(ctx, deleted); err != nil {
		t.Fatalf("CreateInstance(deleted): %v", err)
	}

	available := hostDiskReserveBytes - 1
	p := &Provisioner{
		cfg:   cfg,
		log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		store: st,
		readFilesystemUsage: func(string) (host.FilesystemUsage, error) {
			return host.FilesystemUsage{Total: 20 * format.GiB, Used: allocatedBytes, Available: available}, nil
		},
	}

	if err := p.checkDiskBudget(0); err == nil || !strings.Contains(err.Error(), "insufficient available disk space") {
		t.Fatalf("checkDiskBudget() error = %v", err)
	}
	available = hostDiskReserveBytes
	if err := p.checkDiskBudget(0); err != nil {
		t.Fatalf("virtual request and retained file must not be added to measured usage: %v", err)
	}
	// Admission does not consult the instance database at all, so virtual
	// commitments cannot turn into a lifetime rootfs reservation ledger.
	p.store = nil
	if err := p.checkDiskBudget(0); err != nil {
		t.Fatalf("disk admission should require only measured availability: %v", err)
	}
}

func TestDiskCapacityFailsClosedWithoutAvailableMeasurement(t *testing.T) {
	cfg := loadProvisionTestConfig(t, nil)
	p := &Provisioner{cfg: cfg, store: newProvisionTestStore(t, cfg),
		readFilesystemBytes: func(string) (int64, error) { return 128 * format.GiB, nil },
	}
	if err := p.checkDiskBudget(0); err == nil || !strings.Contains(err.Error(), "available bytes") {
		t.Fatalf("total-only measurement must not admit writes: %v", err)
	}
	if _, err := p.CapacitySummary(context.Background()); err == nil || !strings.Contains(err.Error(), "available bytes") {
		t.Fatalf("total-only measurement must not report invented availability: %v", err)
	}
}

func TestStartRejectsWhenRuntimeDiskFloorIsNotAvailable(t *testing.T) {
	ctx := context.Background()
	cfg := loadProvisionTestConfig(t, nil)
	st := newProvisionTestStore(t, cfg)
	inst := provisionTestInstance(cfg, "demo", model.StateStopped, time.Now().UTC())
	if err := os.MkdirAll(filepath.Dir(inst.RootFSPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(inst.RootFSPath, []byte("rootfs"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	p := &Provisioner{cfg: cfg, store: st,
		log:           slog.New(slog.NewTextHandler(io.Discard, nil)),
		networkHelper: panicNetworkHelper{t: t}, vmRunner: panicVMRunner{t: t},
		readFilesystemUsage: func(string) (host.FilesystemUsage, error) {
			return host.FilesystemUsage{Total: 20 * format.GiB, Used: 19 * format.GiB, Available: hostDiskReserveBytes - 1}, nil
		},
	}
	if _, err := p.Start(ctx, inst.Name); err == nil || !strings.Contains(err.Error(), "insufficient available disk space") {
		t.Fatalf("Start must reject before runtime setup: %v", err)
	}
	stored, err := st.GetInstance(ctx, inst.Name)
	if err != nil || stored.State != model.StateStopped {
		t.Fatalf("Start floor rejection must leave the stopped instance unchanged: %+v %v", stored, err)
	}
}

func TestProcessExistsTreatsPermissionDeniedAsRunning(t *testing.T) {
	oldSignalProcess := signalProcess
	t.Cleanup(func() {
		signalProcess = oldSignalProcess
	})

	signalProcess = func(pid int, sig syscall.Signal) error {
		if pid != 4321 {
			t.Fatalf("signalProcess pid = %d, want 4321", pid)
		}
		if sig != 0 {
			t.Fatalf("signalProcess signal = %d, want 0", sig)
		}
		return syscall.EPERM
	}
	if !processExists(4321) {
		t.Fatal("processExists() = false, want true for EPERM")
	}

	signalProcess = func(pid int, sig syscall.Signal) error {
		return syscall.ESRCH
	}
	if processExists(4321) {
		t.Fatal("processExists() = true, want false for ESRCH")
	}
}

func TestReconcileInstanceRuntimeMarksExitedRuntimeStopped(t *testing.T) {
	oldSignalProcess := signalProcess
	t.Cleanup(func() { signalProcess = oldSignalProcess })
	signalProcess = func(pid int, sig syscall.Signal) error {
		if pid != 4321 {
			t.Fatalf("signalProcess pid = %d, want 4321", pid)
		}
		return syscall.ESRCH
	}

	cfg := loadProvisionTestConfig(t, nil)
	st := newProvisionTestStore(t, cfg)
	p := &Provisioner{
		cfg:           cfg,
		log:           slog.New(slog.NewTextHandler(io.Discard, nil)),
		store:         st,
		networkHelper: noopNetworkHelper{},
		vmRunner:      noopVMRunner{},
	}
	inst := provisionTestInstance(cfg, "demo", model.StateReady, time.Now().UTC())
	inst.FirecrackerPID = 4321
	if err := st.CreateInstance(context.Background(), inst); err != nil {
		t.Fatalf("CreateInstance(): %v", err)
	}

	got, err := p.ReconcileInstanceRuntime(context.Background(), inst.Name)
	if err != nil {
		t.Fatalf("ReconcileInstanceRuntime(): %v", err)
	}
	if got.State != model.StateStopped || got.FirecrackerPID != 0 {
		t.Fatalf("reconciled instance = state %q pid %d, want stopped pid 0", got.State, got.FirecrackerPID)
	}
}

func TestRestoreInstancesAutoStartsReadyInstanceWithStaleRuntime(t *testing.T) {
	oldSignalProcess := signalProcess
	oldListTailnetDevices := listTailnetDevices
	t.Cleanup(func() {
		signalProcess = oldSignalProcess
		listTailnetDevices = oldListTailnetDevices
	})
	signalProcess = func(pid int, sig syscall.Signal) error {
		if pid == 4321 {
			return syscall.ESRCH
		}
		return oldSignalProcess(pid, sig)
	}
	deviceCalls := 0
	listTailnetDevices = func(context.Context, *tailscale.Client) ([]tailscale.Device, error) {
		deviceCalls++
		if deviceCalls == 1 {
			return nil, nil
		}
		return []tailscale.Device{{
			NodeID:    "node-demo",
			Hostname:  "demo",
			Name:      "demo.tailnet.ts.net",
			Addresses: []string{"100.64.0.10"},
		}}, nil
	}

	ctx := context.Background()
	cfg := loadProvisionTestConfig(t, map[string]string{"SRV_GUEST_READY_TIMEOUT": "50ms"})
	cfg.OutboundInterface = "eth0"
	st := newProvisionTestStore(t, cfg)
	runner := &recordingVMRunner{startPID: os.Getpid()}
	p := &Provisioner{
		cfg:                 cfg,
		log:                 slog.New(slog.NewTextHandler(io.Discard, nil)),
		store:               st,
		tsClient:            &tailscale.Client{},
		localClient:         &readinessTestClient{},
		networkHelper:       noopNetworkHelper{},
		vmRunner:            runner,
		readHostMemoryBytes: func() (int64, error) { return 64 << 30, nil },
	}
	inst := provisionTestInstance(cfg, "demo", model.StateReady, time.Date(2026, time.March, 29, 12, 0, 0, 0, time.UTC))
	inst.FirecrackerPID = 4321
	inst.TailscaleName = "demo"
	inst.TailscaleIP = "100.64.0.9"
	inst.TailnetNodeID = "node-demo"
	inst.InitrdPath = ""
	inst.SocketPath = readinessTestSocket(t)
	for _, path := range []string{inst.RootFSPath, inst.KernelPath} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("MkdirAll(%q): %v", filepath.Dir(path), err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
			t.Fatalf("WriteFile(%q): %v", path, err)
		}
	}
	if err := st.CreateInstance(ctx, inst); err != nil {
		t.Fatalf("CreateInstance(): %v", err)
	}

	if err := p.RestoreInstances(ctx); err != nil {
		t.Fatalf("RestoreInstances(): %v", err)
	}
	if len(runner.started) != 1 {
		t.Fatalf("StartInstanceVM calls = %d, want 1", len(runner.started))
	}
	got, err := st.GetInstance(ctx, inst.Name)
	if err != nil {
		t.Fatalf("GetInstance(): %v", err)
	}
	if got.State != model.StateReady || got.FirecrackerPID != os.Getpid() || got.TailscaleIP != "100.64.0.10" {
		t.Fatalf("restored instance = state %q pid %d ip %q, want ready pid %d ip 100.64.0.10", got.State, got.FirecrackerPID, got.TailscaleIP, os.Getpid())
	}
}

func TestSerialLogShowsGuestHalted(t *testing.T) {
	path := filepath.Join(t.TempDir(), "serial.log")
	if err := os.WriteFile(path, []byte("systemd-shutdown[1]: Powering off.\nreboot: Power off not available: System halted instead\n"), 0o644); err != nil {
		t.Fatalf("WriteFile(serial): %v", err)
	}
	if !serialLogShowsGuestHalted(path) {
		t.Fatal("serialLogShowsGuestHalted() = false, want true")
	}
	if err := os.WriteFile(path, []byte("reboot: Power off not available: System halted instead\n[    0.000000] Linux version 6.12.79\n"), 0o644); err != nil {
		t.Fatalf("WriteFile(serial): %v", err)
	}
	if serialLogShowsGuestHalted(path) {
		t.Fatal("serialLogShowsGuestHalted() = true after later boot log, want false")
	}
	for log, clean := range map[string]bool{
		"[ 3.67] reboot: Restarting system\r\n":                                                 true,
		"[ 3.67] reboot: Restarting system\r\n[ 3.68] reboot: machine restart\r\n":              true,
		"reboot: Restarting system\nLinux version 6.1\nKernel panic\nreboot: machine restart\n": false,
	} {
		if err := os.WriteFile(path, []byte(log), 0644); err != nil {
			t.Fatal(err)
		}
		if serialLogShowsGuestHalted(path) != clean {
			t.Errorf("expected clean=%t for %q", clean, log)
		}
	}
}

func TestShouldAutoStartAfterStartup(t *testing.T) {
	tests := []struct {
		state string
		want  bool
	}{
		{state: model.StateReady, want: true},
		{state: model.StateProvisioning, want: true},
		{state: model.StateAwaitingTailnet, want: true},
		{state: model.StateStopped, want: false},
		{state: model.StateFailed, want: false},
		{state: model.StateDeleting, want: false},
		{state: model.StateDeleted, want: false},
	}
	for _, tt := range tests {
		inst := model.Instance{State: tt.state}
		if got := shouldAutoStartAfterStartup(inst); got != tt.want {
			t.Fatalf("shouldAutoStartAfterStartup(%q) = %v, want %v", tt.state, got, tt.want)
		}
	}
}

func TestHelperFunctions(t *testing.T) {
	valid := []string{"demo", "demo-1", strings.Repeat("a", 63)}
	invalid := []string{"Demo", "-demo", "demo-", "demo_1", strings.Repeat("a", 64)}
	for _, name := range valid {
		if !validName.MatchString(name) {
			t.Fatalf("validName rejected %q", name)
		}
	}
	for _, name := range invalid {
		if validName.MatchString(name) {
			t.Fatalf("validName accepted %q", name)
		}
	}

	if got := tapName("demo"); got != tapName("demo") || len(got) != 14 || !strings.HasPrefix(got, "tap-") {
		t.Fatalf("tapName(demo) = %q", got)
	}
	if matched, _ := regexp.MatchString(`^02:fc:[0-9a-f]{2}:[0-9a-f]{2}:[0-9a-f]{2}:[0-9a-f]{2}$`, guestMAC("demo")); !matched {
		t.Fatalf("guestMAC(demo) did not match expected format")
	}
	if got := kernelArgs(""); got != "console=ttyS0 reboot=k panic=1 root=/dev/vda rw TERM=dumb i8042.dumbkbd" {
		t.Fatalf("kernelArgs() = %q", got)
	}
	if got := kernelArgs("quiet loglevel=3"); got != "console=ttyS0 reboot=k panic=1 root=/dev/vda rw TERM=dumb i8042.dumbkbd quiet loglevel=3" {
		t.Fatalf("kernelArgs(extra) = %q", got)
	}
	if got, err := directChildPath("/tmp/srv", "demo"); err != nil || got != "/tmp/srv/demo" {
		t.Fatalf("directChildPath() = (%q, %v)", got, err)
	}
	for _, name := range []string{"", ".", "..", "nested/demo"} {
		if _, err := directChildPath("/tmp/srv", name); err == nil {
			t.Fatalf("directChildPath(%q) unexpectedly succeeded", name)
		}
	}
	if got := firstNonEmpty("", "  ", "value", "other"); got != "value" {
		t.Fatalf("firstNonEmpty() = %q, want value", got)
	}
	if got := prefixBeforeDot("demo.tailnet.example"); got != "demo" {
		t.Fatalf("prefixBeforeDot() = %q, want demo", got)
	}
	if got := trimDot("demo."); got != "demo" {
		t.Fatalf("trimDot() = %q, want demo", got)
	}
	if got := uint32ToIP(0x0a000001).String(); got != "10.0.0.1" {
		t.Fatalf("uint32ToIP() = %q, want 10.0.0.1", got)
	}
}

func TestGuestAuthTagsForUser(t *testing.T) {
	p := &Provisioner{cfg: config.Config{
		GuestAuthTags: []string{"tag:microvm"},
		GuestUserAuthTags: map[string]string{
			"rene@example.com": "tag:rene",
		},
	}}

	tests := []struct {
		name  string
		login string
		want  []string
	}{
		{name: "mapped login", login: "rene@example.com", want: []string{"tag:rene"}},
		{name: "case insensitive login", login: "RENE@EXAMPLE.COM", want: []string{"tag:rene"}},
		{name: "unmapped login", login: "alice@example.com", want: []string{"tag:microvm"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := p.guestAuthTagsForUser(tt.login); !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("guestAuthTagsForUser(%q) = %#v, want %#v", tt.login, got, tt.want)
			}
		})
	}
}

func loadProvisionTestConfig(t *testing.T, env map[string]string) config.Config {
	t.Helper()
	cfg := loadProvisionConfig(t, env)
	useTestDiskStorage(t)
	return cfg
}

func loadProvisionConfig(t *testing.T, env map[string]string) config.Config {
	t.Helper()
	oldArgs := os.Args
	oldCommandLine := flag.CommandLine

	fs := flag.NewFlagSet("srv.test", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	flag.CommandLine = fs
	os.Args = []string{"srv.test"}
	t.Cleanup(func() {
		flag.CommandLine = oldCommandLine
		os.Args = oldArgs
	})

	dataDir := t.TempDir()
	t.Setenv("SRV_DATA_DIR", dataDir)
	t.Setenv("SRV_VM_NETWORK_CIDR", "10.0.0.0/29")
	for key, value := range env {
		t.Setenv(key, value)
	}

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load(): %v", err)
	}
	return cfg
}

func newProvisionTestStore(t *testing.T, cfg config.Config) *store.Store {
	t.Helper()
	st, err := store.Open(cfg.DatabasePath())
	if err != nil {
		t.Fatalf("store.Open(%q): %v", cfg.DatabasePath(), err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Fatalf("Close(): %v", err)
		}
	})
	return st
}

func provisionTestInstance(cfg config.Config, name, state string, createdAt time.Time) model.Instance {
	instanceDir := filepath.Join(cfg.InstancesDir(), name)
	return model.Instance{
		ID:              name + "-id",
		Name:            name,
		State:           state,
		CreatedAt:       createdAt,
		UpdatedAt:       createdAt.Add(30 * time.Second),
		CreatedByUser:   "alice@example.com",
		CreatedByNode:   "laptop",
		VCPUCount:       cfg.VCPUCount,
		MemoryMiB:       cfg.MemoryMiB,
		RootFSSizeBytes: 4 << 30,
		RootFSPath:      filepath.Join(instanceDir, "disk", "rootfs.img"),
		KernelPath:      filepath.Join(cfg.ImagesDir(), "vmlinux"),
		InitrdPath:      filepath.Join(cfg.ImagesDir(), "initrd.img"),
		SocketPath:      filepath.Join(instanceDir, "firecracker.sock"),
		LogPath:         filepath.Join(instanceDir, "firecracker.log"),
		SerialLogPath:   filepath.Join(instanceDir, "serial.log"),
		TapDevice:       "tap-1234567890",
		GuestMAC:        "02:fc:aa:bb:cc:dd",
		NetworkCIDR:     "10.0.0.0/30",
		HostAddr:        "10.0.0.1/30",
		GuestAddr:       "10.0.0.2/30",
		GatewayAddr:     "10.0.0.1",
	}
}

type panicNetworkHelper struct {
	t *testing.T
}

func (h panicNetworkHelper) SetupInstanceNetwork(context.Context, nethelper.SetupRequest) error {
	h.t.Fatalf("SetupInstanceNetwork() should not be called")
	return nil
}

func (h panicNetworkHelper) CleanupInstanceNetwork(context.Context, nethelper.CleanupRequest) error {
	h.t.Fatalf("CleanupInstanceNetwork() should not be called")
	return nil
}

type noopNetworkHelper struct{}

func (noopNetworkHelper) FinalizeInstanceNetwork(context.Context, nethelper.FinalizeRequest) error {
	return nil
}

func (h panicNetworkHelper) FinalizeInstanceNetwork(context.Context, nethelper.FinalizeRequest) error {
	h.t.Fatal("FinalizeInstanceNetwork must not be called")
	return nil
}

func (noopNetworkHelper) SetupInstanceNetwork(context.Context, nethelper.SetupRequest) error {
	return nil
}

func (noopNetworkHelper) CleanupInstanceNetwork(context.Context, nethelper.CleanupRequest) error {
	return nil
}

type readinessTestClient struct {
	ping   func(context.Context, netip.Addr) (*ipnstate.PingResult, error)
	status func() (*ipnstate.Status, error)
}

type readinessStartRunner struct {
	panicVMRunner
	start        func()
	lostResponse bool
	unknown      func() bool
}

type readinessStopRunner struct{ panicVMRunner }

func (readinessStopRunner) StopInstanceVM(context.Context, vmrunner.StopRequest) error {
	return context.DeadlineExceeded
}

func (r readinessStartRunner) StartInstanceVM(context.Context, vmrunner.StartRequest) (vmrunner.StartResponse, error) {
	r.start()
	if r.lostResponse {
		return vmrunner.StartResponse{}, context.DeadlineExceeded
	}
	return vmrunner.StartResponse{Outcome: vmrunner.StartRunning, PID: os.Getpid()}, nil
}

func (r readinessStartRunner) ResolveInstanceStart(context.Context, vmrunner.StartResultRequest) (vmrunner.StartResponse, error) {
	if r.unknown != nil && r.unknown() {
		return vmrunner.StartResponse{Outcome: vmrunner.StartUnknown, Reason: "launch quarantined"}, nil
	}
	return vmrunner.StartResponse{Outcome: vmrunner.StartRunning, PID: os.Getpid()}, nil
}

func (c *readinessTestClient) Status(context.Context) (*ipnstate.Status, error) {
	if c.status != nil {
		return c.status()
	}
	return &ipnstate.Status{Peer: map[key.NodePublic]*ipnstate.PeerStatus{
		{}: {ID: "node-demo", HostName: "demo", TailscaleIPs: []netip.Addr{netip.MustParseAddr("100.64.0.10")}},
	}}, nil
}

func (c *readinessTestClient) Ping(ctx context.Context, ip netip.Addr, kind tailcfg.PingType) (*ipnstate.PingResult, error) {
	if kind != tailcfg.PingTSMP {
		return nil, errors.New("expected TSMP")
	}
	if c.ping != nil {
		return c.ping(ctx, ip)
	}
	return &ipnstate.PingResult{IP: ip.String(), NodeIP: ip.String()}, nil
}

func readinessTestSocket(t *testing.T) string {
	t.Helper()
	// Keep the UNIX socket below Linux's path-length limit.
	dir, err := os.MkdirTemp("", "srv-readiness-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "api.sock")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	return path
}

type panicVMRunner struct {
	t *testing.T
}

func (r panicVMRunner) StartInstanceVM(context.Context, vmrunner.StartRequest) (vmrunner.StartResponse, error) {
	r.t.Fatalf("StartInstanceVM() should not be called")
	return vmrunner.StartResponse{}, nil
}

func (r panicVMRunner) StopInstanceVM(context.Context, vmrunner.StopRequest) error {
	r.t.Fatalf("StopInstanceVM() should not be called")
	return nil
}

func (r panicVMRunner) ReadInstanceMetrics(context.Context, vmrunner.MetricsRequest) (vmrunner.MetricsResponse, error) {
	r.t.Fatalf("ReadInstanceMetrics() should not be called")
	return vmrunner.MetricsResponse{}, nil
}

func (r panicVMRunner) DeleteMemoryPool(context.Context, vmrunner.MemoryPoolRequest) error {
	r.t.Fatalf("DeleteMemoryPool() should not be called")
	return nil
}

func (r panicVMRunner) ResizeMemoryPool(context.Context, vmrunner.ResizeMemoryPoolRequest) error {
	r.t.Fatalf("ResizeMemoryPool() should not be called")
	return nil
}

type noopVMRunner struct{}

func (noopVMRunner) VerifyInstanceAbsent(context.Context, vmrunner.StartResultRequest) error {
	return nil
}

func (r readinessStopRunner) VerifyInstanceAbsent(context.Context, vmrunner.StartResultRequest) error {
	r.t.Fatal("VerifyInstanceAbsent must not be called")
	return nil
}

func (r readinessStopRunner) ColdDisk(context.Context, vmrunner.ColdRequest) (vmrunner.ColdStatus, error) {
	return vmrunner.ColdStatus{Phase: "hot"}, nil
}

func (noopVMRunner) ColdDisk(context.Context, vmrunner.ColdRequest) (vmrunner.ColdStatus, error) {
	return vmrunner.ColdStatus{Phase: "hot"}, nil
}

func (noopVMRunner) StartInstanceVM(context.Context, vmrunner.StartRequest) (vmrunner.StartResponse, error) {
	return vmrunner.StartResponse{}, nil
}

func (noopVMRunner) StopInstanceVM(context.Context, vmrunner.StopRequest) error {
	return nil
}

func (noopVMRunner) ReadInstanceMetrics(context.Context, vmrunner.MetricsRequest) (vmrunner.MetricsResponse, error) {
	return vmrunner.MetricsResponse{}, nil
}

func (noopVMRunner) DeleteMemoryPool(context.Context, vmrunner.MemoryPoolRequest) error {
	return nil
}

func (noopVMRunner) ResizeMemoryPool(context.Context, vmrunner.ResizeMemoryPoolRequest) error {
	return nil
}

type recordingVMRunner struct {
	noopVMRunner
	deletedPools        []vmrunner.MemoryPoolRequest
	deleteMemoryPoolErr error
	resizeMemoryPoolErr error
	livePoolSize        int64
	started             []vmrunner.StartRequest
	startPID            int
}

func (r *recordingVMRunner) StartInstanceVM(_ context.Context, req vmrunner.StartRequest) (vmrunner.StartResponse, error) {
	r.started = append(r.started, req)
	return vmrunner.StartResponse{Outcome: vmrunner.StartRunning, PID: r.startPID}, nil
}

func (*recordingVMRunner) StopInstanceVM(context.Context, vmrunner.StopRequest) error {
	return nil
}

func (r *recordingVMRunner) ResolveInstanceStart(context.Context, vmrunner.StartResultRequest) (vmrunner.StartResponse, error) {
	return vmrunner.StartResponse{Outcome: vmrunner.StartRunning, PID: r.startPID}, nil
}

func (*recordingVMRunner) ReadInstanceMetrics(context.Context, vmrunner.MetricsRequest) (vmrunner.MetricsResponse, error) {
	return vmrunner.MetricsResponse{}, nil
}

func (r *recordingVMRunner) DeleteMemoryPool(_ context.Context, req vmrunner.MemoryPoolRequest) error {
	r.deletedPools = append(r.deletedPools, req)
	return r.deleteMemoryPoolErr
}

func (r *recordingVMRunner) ResizeMemoryPool(_ context.Context, req vmrunner.ResizeMemoryPoolRequest) error {
	if r.resizeMemoryPoolErr == nil {
		r.livePoolSize = req.SizeBytes
	}
	return r.resizeMemoryPoolErr
}
