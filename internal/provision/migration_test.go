package provision

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"srv/internal/host"
	"srv/internal/model"
	"srv/internal/storage"
	"srv/internal/vmrunner"
	"tailscale.com/client/tailscale/v2"
)

func TestCheckOffsiteOwner(t *testing.T) {
	ctx := t.Context()
	p, dir := volumeBackupFixture(t)
	i, err := p.store.GetInstance(ctx, "demo")
	if err != nil {
		t.Fatal(err)
	}
	check := func(allowed bool) {
		t.Helper()
		if err := p.CheckOffsiteOwner(ctx, i); (err == nil) != allowed {
			t.Fatalf("expected owner=%t, got %v", allowed, err)
		}
	}
	check(true)
	if err := p.store.SavePreCopy(ctx, model.PreCopy{InstanceID: i.ID, ID: "token", Sparse: true, Inventory: "set"}); err != nil {
		t.Fatal(err)
	}
	check(true) // A live round does not transfer ownership.
	for _, phase := range []string{"preparing", "stopping", "sealed", "released", "prepared", "completed", "aborted"} {
		if err := p.store.PutMigration(ctx, model.Migration{InstanceID: i.ID, Token: "token", Phase: phase}); err != nil {
			t.Fatal(err)
		}
		check(phase == "aborted")
	}
	r := model.ImportReceipt{InstanceID: i.ID, Token: "token", SourceInstanceID: "source", Phase: "importing", BackupSeriesID: "original", MigrationPeer: "peer"}
	for _, r.Phase = range []string{"importing", "imported"} {
		if err := p.store.PutImportReceipt(ctx, r); err != nil {
			t.Fatal(err)
		}
		check(false)
	}
	if err := p.store.ConfirmBackupSeries(ctx, i.ID, r.SourceInstanceID, r.Token, r.MigrationPeer, ""); err != nil {
		t.Fatal(err)
	}
	check(false) // stale scheduler inventory
	i, err = p.store.GetInstance(ctx, i.Name)
	if err != nil {
		t.Fatal(err)
	}
	check(true)
	if err := os.Mkdir(filepath.Join(dir, "ram-state"), 0700); err != nil {
		t.Fatal(err)
	}
	check(false)
	if err := os.Remove(filepath.Join(dir, "ram-state")); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(coldDiskMarker{InstanceID: i.ID, Phase: "cold", Remote: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cold-disk.json"), b, 0600); err != nil {
		t.Fatal(err)
	}
	check(false)
}

type cutoverRunner struct {
	noopVMRunner
	ready func()
}

func (r cutoverRunner) MigrationDisk(context.Context, vmrunner.MigrationDiskRequest, io.Reader, io.Writer) (vmrunner.MigrationDiskResult, error) {
	r.ready()
	return vmrunner.MigrationDiskResult{}, nil
}

func TestTransferPayloadAdmission(t *testing.T) {
	p := volumeDestination(t)
	p.readFilesystemUsage = func(string) (host.FilesystemUsage, error) {
		return host.FilesystemUsage{Available: 4 << 30}, nil
	}
	m := validPortableManifest()
	q := vmrunner.MigrationDiskRequest{Action: "reserve-cutover", Name: m.Instance.Name, InstanceID: m.Instance.ID, Token: "transfer", ReceiverPeer: "frontend"}
	reserve := func() error {
		_, err := p.TransferMigrationDisk(t.Context(), q, nil, io.Discard)
		return err
	}
	_, release, err := p.acquirePayload(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, q.Action = range []string{"reserve-source", "reserve-cutover"} {
		if err := reserve(); err == nil || !strings.Contains(err.Error(), "target busy") {
			t.Fatalf("%s during payload transfer: %v", q.Action, err)
		}
	}
	release()
	staged := errors.New("reached staging")
	tryImport := func(manifest portableManifest, opts ImportOptions) error {
		_, _, err := p.importManifest(t.Context(), model.Actor{}, manifest, opts, func(ctx context.Context, _ stageImportFile) error {
			var cmd exec.Cmd
			storage.InheritLocks(ctx, &cmd)
			if len(cmd.ExtraFiles) == 0 {
				t.Fatal("import lost inherited payload flock")
			}
			if err := reserve(); err == nil || !strings.Contains(err.Error(), "target busy") {
				t.Fatalf("cutover during import: %v", err)
			}
			return staged
		})
		return err
	}
	restore := ImportOptions{offsiteRestore: true}
	if err := tryImport(m, restore); !errors.Is(err, staged) {
		t.Fatal(err)
	}
	p.vmRunner = cutoverRunner{ready: func() {
		blocked := func(err error) {
			t.Helper()
			if err == nil || !strings.Contains(err.Error(), "cutover in progress") {
				t.Fatalf("expected cutover conflict, got %v", err)
			}
		}
		blocked(tryImport(m, ImportOptions{}))
		blocked(tryImport(m, restore))
		native := m
		native.NativeDisk = &vmrunner.MigrationDisk{}
		native.MigrationToken = "other"
		opts := ImportOptions{nativeMigration: true, MigrationPeer: q.ReceiverPeer}
		blocked(tryImport(native, opts))
		native.MigrationToken = q.Token
		blocked(tryImport(native, ImportOptions{nativeMigration: true, MigrationPeer: "other"}))
		native.Instance.ID = "other"
		blocked(tryImport(native, opts))
		native.Instance.ID = q.InstanceID
		native.Instance.Name = "other"
		blocked(tryImport(native, opts))
		native.Instance.Name = q.Name
		if q.Action == "reserve-source" {
			blocked(tryImport(native, opts))
		} else if err := tryImport(native, opts); !errors.Is(err, staged) {
			t.Fatalf("matching native import: %v", err)
		}
		// The coordinator has not yet checked the receipt.
		blocked(p.backupBlockSlot(t.Context(), q.Name, "", VolumeInfo{}))
	}}
	for _, q.Action = range []string{"reserve-source", "reserve-cutover"} {
		if err := reserve(); err != nil {
			t.Fatal(err)
		}
	}
	if err := tryImport(m, ImportOptions{}); !errors.Is(err, staged) {
		t.Fatalf("after reservation: %v", err)
	}
}

func TestNativeMigrationRejectsCorruptTrailerAfterVolume(t *testing.T) {
	ctx := t.Context()
	dst := volumeDestination(t)
	m := validPortableManifest()
	m.Version = 6
	m.MigrationToken = "transfer"
	m.NativeDisk = &vmrunner.MigrationDisk{}
	m.NativeDisk.Disk.ID, m.NativeDisk.Disk.Size = m.MigrationToken, m.Instance.RootFSSizeBytes
	m.Volumes = []VolumeInfo{{ID: "db", SizeBytes: 512}}
	payload, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	var stream bytes.Buffer
	tw, zw, err := newPortableArtifactTarWriter(&stream)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeTarBytes(tw, backupManifestName, payload, 0640, m.ExportedAt); err != nil {
		t.Fatal(err)
	}
	if err := writeTarBytes(tw, "volumes/db/data.img", make([]byte, 512), 0660, m.ExportedAt); err != nil {
		t.Fatal(err)
	}
	// Flush even the tar EOF blocks before the final zstd block and checksum.
	if err := errors.Join(tw.Close(), zw.Flush(), zw.Close()); err != nil {
		t.Fatal(err)
	}
	stream.Bytes()[stream.Len()-1] ^= 1
	var id string
	_, _, err = dst.ImportInstanceWithOptions(ctx, model.Actor{}, bytes.NewReader(stream.Bytes()), ImportOptions{nativeMigration: true}, func(p ImportProgress) {
		if p.CompletedBytes == 512 {
			inst, err := dst.store.GetInstance(ctx, m.Instance.Name)
			if err != nil {
				t.Fatal(err)
			}
			id = inst.ID
		}
	})
	if id == "" || !errors.Is(err, zstd.ErrCRCMismatch) {
		t.Fatalf("expected checksum failure after staging volume, reservation=%q err=%v", id, err)
	}
	if receipt, err := dst.store.GetImportReceipt(ctx, id); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("unexpected migration receipt: %+v, %v", receipt, err)
	}
}

func TestColdCleanupAfterSourceDeletion(t *testing.T) {
	ctx := t.Context()
	cfg := loadProvisionTestConfig(t, nil)
	p := &Provisioner{cfg: cfg, store: newProvisionTestStore(t, cfg), vmRunner: migrationRunner{}}
	inst := provisionTestInstance(cfg, "source", model.StateStopped, time.Now().UTC())
	if err := p.store.CreateInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	m := model.Migration{InstanceID: inst.ID, Token: "final", Phase: "prepared"}
	if err := p.store.PutMigration(ctx, m); err != nil {
		t.Fatal(err)
	}
	q := vmrunner.MigrationDiskRequest{Name: inst.Name, Action: "cleanup", InstanceID: inst.ID, Token: m.Token}
	if _, err := p.TransferMigrationDisk(ctx, q, nil, nil); err == nil {
		t.Fatal("removed the final disk before commit")
	}
	m.Phase = "completed"
	if err := p.store.PutMigration(ctx, m); err != nil {
		t.Fatal(err)
	}
	// The operator deletes the completed source while target start is pending.
	inst.State = model.StateDeleted
	if err := p.store.UpdateInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	if _, err := p.TransferMigrationDisk(ctx, q, nil, nil); err != nil {
		t.Fatal(err)
	}
	q.Token = "unrelated"
	if _, err := p.TransferMigrationDisk(ctx, q, nil, nil); err == nil {
		t.Fatal("removed an unrelated snapshot")
	}
}

func TestPreCopyJournalRecovery(t *testing.T) {
	ctx := t.Context()
	cfg := loadProvisionTestConfig(t, nil)
	p := &Provisioner{cfg: cfg, store: newProvisionTestStore(t, cfg)}
	i := provisionTestInstance(cfg, "source", model.StateReady, time.Now().UTC())
	i.StartRequestID = "boot"
	if err := p.store.CreateInstance(ctx, i); err != nil {
		t.Fatal(err)
	}
	advance := func(action string, seen model.PreCopy) model.PreCopy {
		t.Helper()
		j, err := p.AdvancePreCopy(ctx, i, action, seen, nil)
		if err != nil {
			t.Fatal(action, err)
		}
		return j
	}
	initial := advance("pre-create", model.PreCopy{InstanceID: i.ID, Target: "b", HostKey: "pinned"})
	if _, err := p.PrepareMigration(ctx, i.Name, "b", "other"); err == nil {
		t.Fatal("cold migration bypassed active job")
	}
	first := advance("pre-confirm", initial)
	pending := advance("pre-sync", first)
	p = &Provisioner{cfg: cfg, store: newProvisionTestStore(t, cfg)}
	got := advance("pre-status", model.PreCopy{})
	if got != pending || got.Pending == first.Confirmed || got.Confirmed != initial.Pending || got.Generation != 1 || got.ConfirmedAt == "" {
		t.Fatalf("lost generation: %+v", got)
	}
	pending = advance("pre-sync", got)
	if pending.Pending != got.Pending || pending.RoundStarted != 0 {
		t.Fatal("retry replaced pending snapshot or retained unreliable timing")
	}
	if _, err := p.PreparePreCopy(ctx, i.Name, "b", first.ID, first.Confirmed, ImportOptions{}); err == nil {
		t.Fatal("cutover during pending sync")
	}
	second := advance("pre-confirm", pending)
	if second.Generation != 2 || second.Retired != first.Confirmed || second.Confirmed != pending.Pending {
		t.Fatal(second)
	}
	if _, err := p.AdvancePreCopy(ctx, i, "pre-confirm", pending, nil); err == nil {
		t.Fatal("stale acknowledgement accepted")
	}
	second = advance("pre-prune", second)
	i.StartRequestID = "replacement"
	if _, err := p.AdvancePreCopy(ctx, i, "pre-sync", second, nil); err == nil {
		t.Fatal("restarted source accepted")
	}
	m := model.Migration{InstanceID: i.ID, Target: "b", Token: second.ID, Phase: "preparing"}
	if err := p.store.PutMigration(ctx, m); err != nil {
		t.Fatal(err)
	}
	if _, err := p.AdvancePreCopy(ctx, i, "pre-abort", second, nil); err == nil {
		t.Fatal("abort raced cutover")
	}
	m.Phase = "completed"
	if err := p.store.PutMigration(ctx, m); err != nil {
		t.Fatal(err)
	}
	// Lose the completion reply before the coordinator can request cleanup.
	p = &Provisioner{cfg: cfg, store: newProvisionTestStore(t, cfg), vmRunner: migrationRunner{}}
	if err := p.store.CheckPreCopyFence(ctx, i.ID); err != nil {
		t.Fatal("completed source still has a live fence", err)
	}
	if cleanup := advance("pre-status", model.PreCopy{ID: second.ID, Aborting: true}); !cleanup.Aborting || !cleanup.Completed || cleanup.Confirmed != second.Confirmed {
		t.Fatal("lost pending cleanup", cleanup)
	}
	advance("pre-remove", advance("pre-abort", second))
	if err := p.store.CheckPreCopyFence(ctx, i.ID); err != nil {
		t.Fatal(err)
	}
	if err := p.migrationFence(ctx, i.Name); err == nil {
		t.Fatal("cleanup released completed migration fence")
	}
}

func TestUnknownMigrationPhaseRetainsSourceFence(t *testing.T) {
	ctx := context.Background()
	cfg := loadProvisionTestConfig(t, nil)
	st := newProvisionTestStore(t, cfg)
	p := &Provisioner{cfg: cfg, store: st}
	inst := provisionTestInstance(cfg, "source", model.StateReady, time.Now().UTC())
	if err := st.CreateInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	m := model.Migration{InstanceID: inst.ID, Target: "target", Token: "token", Phase: "future-phase"}
	if err := st.PutMigration(ctx, m); err != nil {
		t.Fatal(err)
	}
	_, prepareErr := p.PrepareMigration(ctx, inst.Name, m.Target, m.Token)
	_, completeErr := p.FinishMigration(ctx, inst.Name, m.Token, false)
	_, recoverErr := p.FinishMigration(ctx, inst.Name, m.Token, true)
	if prepareErr == nil || completeErr == nil || recoverErr == nil {
		t.Fatalf("unknown phase accepted: prepare=%v complete=%v recover=%v", prepareErr, completeErr, recoverErr)
	}
	if got, err := p.MigrationStatus(ctx, inst.Name); err != nil || got != m {
		t.Fatalf("migration journal changed: %+v, %v", got, err)
	}
	if err := p.migrationOnlyFence(ctx, inst.Name); err == nil || !strings.Contains(err.Error(), m.Phase) {
		t.Fatalf("expected source to remain fenced by phase %q, got %v", m.Phase, err)
	}
	if got, err := st.GetInstance(ctx, inst.Name); err != nil || got.State != model.StateReady {
		t.Fatalf("source no longer ready: state=%q, %v", got.State, err)
	}
}

func TestCompletedMigrationDeletePreservesSharedTailnetIdentity(t *testing.T) {
	ctx := context.Background()
	cfg := loadProvisionTestConfig(t, nil)
	st := newProvisionTestStore(t, cfg)
	// An unconfigured API client fails if deletion touches the tailnet API.
	p := &Provisioner{cfg: cfg, store: st, log: slog.New(slog.NewTextHandler(io.Discard, nil)), vmRunner: noopVMRunner{}, tsClient: &tailscale.Client{}}
	p.networkHelper = noopNetworkHelper{}
	p.SetCleanup("backend", func(context.Context, model.Instance) error { return nil })
	inst := provisionTestInstance(cfg, "moved", model.StateStopped, time.Now().UTC())
	inst.TailnetNodeID = "shared-node"
	if err := os.MkdirAll(filepath.Dir(inst.RootFSPath), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(inst.RootFSPath, []byte("disk"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	if _, err := p.PrepareMigration(ctx, inst.Name, "destination", "transfer"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Delete(ctx, inst.Name); err == nil {
		t.Fatal("active source deleted")
	}
	if _, err := p.FinishMigration(ctx, inst.Name, "transfer", false); err != nil {
		t.Fatal(err)
	}
	deleted, err := p.Delete(ctx, inst.Name)
	if err != nil || deleted.State != model.StateDeleted {
		t.Fatalf("delete moved source: %+v, %v", deleted, err)
	}
}

func TestRecoveredMigrationRequiresFreshToken(t *testing.T) {
	ctx := context.Background()
	cfg := loadProvisionTestConfig(t, nil)
	st := newProvisionTestStore(t, cfg)
	p := &Provisioner{cfg: cfg, store: st, vmRunner: noopVMRunner{}}
	inst := provisionTestInstance(cfg, "retry", model.StateStopped, time.Now().UTC())
	if err := os.MkdirAll(filepath.Dir(inst.RootFSPath), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(inst.RootFSPath, []byte("disk"), 0600); err != nil {
		t.Fatal(err)
	}
	offloadTestDisk(t, p, inst)
	if err := st.CreateInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	available := p.vmRunner
	disk := vmrunner.MigrationDiskRequest{Name: inst.Name, InstanceID: inst.ID, Token: "old", ReceiverPeer: "front", Action: "reserve-source"}
	p.vmRunner = coldTestRunner{call: func(q vmrunner.ColdRequest) (vmrunner.ColdStatus, error) {
		if q.Action == "hydrate" {
			if q.Cutover == nil || *q.Cutover != disk.Cutover() || !q.Cutover.Source || q.Cutover.Peer != "front" {
				t.Fatalf("forwarded hydration cutover: %+v", q.Cutover)
			}
			return vmrunner.ColdStatus{}, errors.New("remote unavailable")
		}
		return vmrunner.ColdStatus{Phase: "cold", Remote: true, JournalPresent: true}, nil
	}}
	if _, err := p.PrepareMigration(ctx, inst.Name, "destination", "old", ImportOptions{MigrationPeer: "front"}); err == nil || !strings.Contains(err.Error(), "remote unavailable") {
		t.Fatalf("unavailable source must fail preparation: %v", err)
	}
	if m, err := p.MigrationStatus(ctx, inst.Name); err != nil || m.Phase != "preparing" {
		t.Fatalf("failed hydration lost migration fence: %+v %v", m, err)
	}
	if _, err := os.Stat(inst.RootFSPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed hydration fabricated a disk: %v", err)
	}
	disk.Action, disk.ReceiverPeer = "prepare", ""
	p.vmRunner = coldTestRunner{call: func(q vmrunner.ColdRequest) (vmrunner.ColdStatus, error) {
		if q.Action == "hydrate" && (q.Cutover == nil || *q.Cutover != disk.Cutover() || q.Cutover.Peer != "") {
			t.Fatalf("direct retry cutover: %+v", q.Cutover)
		}
		return available.(coldTestRunner).call(q)
	}}
	if _, err := p.PrepareMigration(ctx, inst.Name, "destination", "old"); err != nil {
		t.Fatal(err)
	}
	if payload, err := os.ReadFile(inst.RootFSPath); err != nil || string(payload) != "disk" {
		t.Fatalf("migration did not restore original disk: %q %v", payload, err)
	}
	if _, err := p.ColdDisk(ctx, inst.Name, "offload"); err == nil || !strings.Contains(err.Error(), "fenced by migration") {
		t.Fatalf("prepared migration allowed retention offload: %v", err)
	}
	if _, err := p.FinishMigration(ctx, inst.Name, "old", true); err != nil {
		t.Fatal(err)
	}
	if _, err := p.PrepareMigration(ctx, inst.Name, "destination", "old"); err == nil {
		t.Fatal("old transfer resumed after recovery")
	}
	if _, err := p.PrepareMigration(ctx, inst.Name, "destination", "fresh"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.FinishMigration(ctx, inst.Name, "old", true); err == nil {
		t.Fatal("stale token removed fresh fence")
	}
}

func TestMigrationDestinationPolicyPersists(t *testing.T) {
	for _, opts := range []ImportOptions{{MemoryPoolName: "destination-pool", Storage: "thin"}, {FixedMemory: true}} {
		t.Run(opts.MemoryPoolName, func(t *testing.T) {
			ctx := context.Background()
			cfg := loadProvisionTestConfig(t, nil)
			st := newProvisionTestStore(t, cfg)
			p := &Provisioner{cfg: cfg, store: st, vmRunner: noopVMRunner{}}
			inst := provisionTestInstance(cfg, "pooled", model.StateStopped, time.Now().UTC())
			inst.MemoryMode, inst.MemoryPoolID = "pool", "source-local-id"
			if err := os.MkdirAll(filepath.Dir(inst.RootFSPath), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(inst.RootFSPath, []byte("disk"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := st.CreateInstance(ctx, inst); err != nil {
				t.Fatal(err)
			}
			if _, err := p.PrepareMigration(ctx, inst.Name, "target", "token"); err == nil {
				t.Fatal("implicit pool conversion accepted")
			}
			if _, err := p.PrepareMigration(ctx, inst.Name, "target", "token", opts); err != nil {
				t.Fatal(err)
			}
			m, err := p.MigrationStatus(ctx, inst.Name)
			if err != nil || m.MemoryPoolName != opts.MemoryPoolName || m.FixedMemory != opts.FixedMemory || m.Storage != opts.Storage {
				t.Fatalf("policy lost: %+v %v", m, err)
			}
			if _, err := p.PrepareMigration(ctx, inst.Name, "target", "token", opts); err != nil {
				t.Fatal(err)
			}
			if _, err := p.PrepareMigration(ctx, inst.Name, "target", "token", ImportOptions{MemoryPoolName: "changed"}); err == nil {
				t.Fatal("retry changed policy")
			}
			opts.Storage = "btrfs"
			if _, err := p.PrepareMigration(ctx, inst.Name, "target", "token", opts); err == nil {
				t.Fatal("retry changed destination storage")
			}
		})
	}
}

func TestPooledPortablePolicy(t *testing.T) {
	inst := model.Instance{MemoryMode: "pool", MemoryPoolID: "never-portable", Image: "arch", CreatedByUser: "owner"}
	m := portableManifestFromInstance(time.Now(), inst)
	if m.Version != 3 || m.Instance.MemoryMode != "pool" {
		t.Fatalf("unsafe pooled artifact: %+v", m)
	}
	if portableArtifactInfoFromManifest(m).CreatedByUser != "owner" {
		t.Fatal("missing owner")
	}
	if err := (ImportOptions{}).Validate(true); err == nil {
		t.Fatal("implicit conversion accepted")
	}
	if err := (ImportOptions{FixedMemory: true}).Validate(true); err != nil {
		t.Fatal(err)
	}
	if err := (ImportOptions{MemoryPoolName: "local"}).Validate(true); err != nil {
		t.Fatal(err)
	}
	if err := (ImportOptions{MemoryPoolName: "local", FixedMemory: true}).Validate(false); err == nil {
		t.Fatal("conflicting options accepted")
	}
	m.Version = 2
	if err := m.validate(); err == nil {
		t.Fatal("pooled artifact accepted as old version")
	}
}

func TestImportDestinationMemoryPolicy(t *testing.T) {
	for _, sourceMode := range []string{"fixed", "pool"} {
		for _, policy := range []string{"implicit", "fixed", "pool", "missing"} {
			t.Run(sourceMode+"/"+policy, func(t *testing.T) {
				ctx := context.Background()
				cfg := loadProvisionTestConfig(t, nil)
				st := newProvisionTestStore(t, cfg)
				p := &Provisioner{cfg: cfg, store: st, log: slog.New(slog.NewTextHandler(io.Discard, nil)), readFilesystemUsage: host.DefaultReadFilesystemUsage}
				now := time.Now().UTC()
				pool := model.MemoryPool{ID: "destination-local-id", Name: "destination", ReservedBytes: 1024 * 1024 * 1024, CreatedAt: now, UpdatedAt: now}
				if err := st.CreateMemoryPool(ctx, pool); err != nil {
					t.Fatal(err)
				}
				inst := provisionTestInstance(cfg, "imported", model.StateStopped, now)
				if err := os.MkdirAll(cfg.InstancesDir(), 0o770); err != nil {
					t.Fatal(err)
				}
				inst.MemoryMode, inst.MemoryPoolID, inst.MemoryMiB, inst.VCPUCount, inst.RootFSSizeBytes = sourceMode, "source-local-id", 512, 1, 6
				m := portableManifestFromInstance(now, inst)
				stream := portableArtifactTestStream(t, m, map[string][]byte{backupRootFSName: []byte("rootfs")})
				opts := ImportOptions{}
				switch policy {
				case "fixed":
					opts.FixedMemory = true
				case "pool":
					opts.MemoryPoolName = "destination"
				case "missing":
					opts.MemoryPoolName = "missing"
				}
				got, _, err := p.ImportInstanceWithOptions(ctx, model.Actor{}, bytes.NewReader(stream), opts)
				if policy == "missing" || sourceMode == "pool" && policy == "implicit" {
					if err == nil {
						t.Fatal("invalid import accepted")
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if got.State != model.StateStopped {
					t.Fatalf("import not stopped: %+v", got)
				}
				if policy == "pool" {
					if got.MemoryMode != "pool" || got.MemoryPoolID != pool.ID {
						t.Fatalf("wrong destination pool: %+v", got)
					}
				} else if got.MemoryMode != "fixed" || got.MemoryPoolID != "" {
					t.Fatalf("source pool leaked: %+v", got)
				}
			})
		}
	}
}

type migrationStopFailureRunner struct {
	noopVMRunner
	stopErr error
}

func (r migrationStopFailureRunner) StopInstanceVM(context.Context, vmrunner.StopRequest) error {
	return r.stopErr
}

func TestMigrationCannotDowngradePendingSave(t *testing.T) {
	ctx := t.Context()
	p, _ := volumeFixture(t)
	inst, err := p.store.GetInstance(ctx, "demo")
	if err != nil {
		t.Fatal(err)
	}
	inst.State, inst.StopSaveState = model.StateStopping, true
	if err := p.store.UpdateInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	for _, retry := range []bool{false, true} {
		if retry {
			if err := p.store.PutMigration(ctx, model.Migration{InstanceID: inst.ID, Target: "dest", Token: "token", Phase: "preparing"}); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := p.PrepareMigration(ctx, inst.Name, "dest", "token"); err == nil || !strings.Contains(err.Error(), "pending RAM save") {
			t.Fatal("expected strict save fence", err)
		}
		if _, err := p.store.GetMigration(ctx, inst.ID); !retry && !errors.Is(err, sql.ErrNoRows) {
			t.Fatal("rejected migration left an intent", err)
		}
		if current, err := p.store.GetInstance(ctx, inst.Name); err != nil || current.State != model.StateStopping || !current.StopSaveState {
			t.Fatal("migration lost strict save intent", err)
		}
	}
}

func TestFailedMigrationStopRetainsFence(t *testing.T) {
	ctx := context.Background()
	cfg := loadProvisionTestConfig(t, nil)
	st := newProvisionTestStore(t, cfg)
	stopErr := errors.New("runtime helper unavailable")
	p := &Provisioner{cfg: cfg, store: st, log: slog.New(slog.NewTextHandler(io.Discard, nil)), vmRunner: migrationStopFailureRunner{stopErr: stopErr}}
	inst := provisionTestInstance(cfg, "uncertain", model.StateReady, time.Now().UTC())
	if err := st.CreateInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	// The runtime helper is unavailable for stop, so export/complete and all
	// starts must remain prohibited rather than rolling back the durable fence.
	if _, err := p.PrepareMigration(ctx, inst.Name, "destination", "transfer"); !errors.Is(err, stopErr) {
		t.Fatalf("migration must reach and fail stop confirmation: %v", err)
	}
	m, err := p.MigrationStatus(ctx, inst.Name)
	if err != nil || m.Phase != "preparing" || !m.WasRunning {
		t.Fatalf("lost stop fence: %+v, %v", m, err)
	}
	if _, err := p.Start(ctx, inst.Name); err == nil {
		t.Fatal("source started after unconfirmed stop")
	}
	if _, err := p.FinishMigration(ctx, inst.Name, "transfer", false); err == nil {
		t.Fatal("unprepared migration completed")
	}
	if _, err := p.ExportInstance(ctx, inst.Name, io.Discard); err == nil {
		t.Fatal("unconfirmed source exported")
	}
	job := model.PreCopy{InstanceID: inst.ID, ID: m.Token, Confirmed: "parent", Inventory: "set", BlockVerify: "incremental"}
	if err := st.SavePreCopy(ctx, job); err != nil {
		t.Fatal(err)
	}
	for _, generation := range []string{job.Confirmed, ""} {
		if _, err := p.PreparePreCopy(ctx, inst.Name, m.Target, m.Token, generation, ImportOptions{}); err == nil || !strings.Contains(err.Error(), "repeat admission") {
			t.Fatalf("indexed retry with generation %q reached stop: %v", generation, err)
		}
	}
}

func TestImportInstanceIDCollisionPreservesExistingJournal(t *testing.T) {
	ctx := context.Background()
	cfg := loadProvisionTestConfig(t, map[string]string{"SRV_VM_NETWORK_CIDR": "10.0.0.0/28"})
	st := newProvisionTestStore(t, cfg)
	p := &Provisioner{cfg: cfg, store: st, log: slog.New(slog.NewTextHandler(io.Discard, nil)), vmRunner: noopVMRunner{}, readFilesystemUsage: host.DefaultReadFilesystemUsage}
	inst := provisionTestInstance(cfg, "existing", model.StateStopped, time.Now().UTC())
	if err := os.MkdirAll(filepath.Dir(inst.RootFSPath), 0o770); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(inst.RootFSPath, []byte("original source disk"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	if _, err := p.PrepareMigration(ctx, inst.Name, "destination", "original-token"); err != nil {
		t.Fatal(err)
	}
	before, err := st.GetInstance(ctx, inst.Name)
	if err != nil {
		t.Fatal(err)
	}
	migrationBefore, err := p.MigrationStatus(ctx, inst.Name)
	if err != nil {
		t.Fatal(err)
	}
	manifest := portableManifest{Version: portableManifestVersion, MigrationToken: "collision-token", ExportedAt: time.Now().UTC(), Instance: portableInstance{ID: inst.ID, Name: "different-name", CreatedAt: inst.CreatedAt, RootFSSizeBytes: 6}, Files: backupFiles{RootFS: backupRootFSName}}
	for _, phase := range []string{"importing", "imported"} {
		t.Run(phase, func(t *testing.T) {
			manifest.Instance.Name = "different-" + phase
			stream := portableArtifactTestStream(t, manifest, map[string][]byte{backupRootFSName: []byte("rootfs")})
			receipt := model.ImportReceipt{InstanceID: inst.ID, Token: "original-token", SourceInstanceID: "original-source", ExportedAt: "original-export", Phase: phase}
			if err := st.PutImportReceipt(ctx, receipt); err != nil {
				t.Fatal(err)
			}
			imported, _, err := p.ImportInstance(ctx, model.Actor{}, bytes.NewReader(stream))
			if err != nil || imported.ID == inst.ID || imported.ID == "" {
				t.Fatalf("import must allocate a distinct incarnation: %+v, %v", imported, err)
			}
			got, err := st.GetImportReceipt(ctx, inst.ID)
			if err != nil || got != receipt {
				t.Fatalf("existing receipt changed: %+v, %v", got, err)
			}
			after, err := st.GetInstance(ctx, inst.Name)
			if err != nil || !reflect.DeepEqual(before, after) {
				t.Fatalf("existing instance changed: %+v, %v", after, err)
			}
			migrationAfter, err := p.MigrationStatus(ctx, inst.Name)
			if err != nil || migrationAfter != migrationBefore {
				t.Fatalf("existing source fence changed: %+v, %v", migrationAfter, err)
			}
			payload, err := os.ReadFile(inst.RootFSPath)
			if err != nil || string(payload) != "original source disk" {
				t.Fatalf("existing disk changed: %q, %v", payload, err)
			}
			importReceipt, err := st.GetImportReceipt(ctx, imported.ID)
			if err != nil || importReceipt.SourceInstanceID != inst.ID || importReceipt.Token != manifest.MigrationToken || importReceipt.Phase != "imported" {
				t.Fatalf("new incarnation receipt: %+v, %v", importReceipt, err)
			}
		})
	}
}
