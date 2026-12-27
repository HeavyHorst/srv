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
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"srv/internal/config"
	"srv/internal/model"
	"srv/internal/store"
	"srv/internal/vmrunner"
	"tailscale.com/client/tailscale/v2"
)

func advancePolicyHA(t *testing.T, p *Provisioner, op store.HAOperation, payload string, steps ...string) store.HAOperation {
	t.Helper()
	for i, step := range steps {
		phase := "running"
		if i == len(steps)-1 {
			phase = "completed"
		}
		var err error
		op, err = p.store.AdvanceHA(t.Context(), op, step, phase, payload)
		if err != nil {
			t.Fatal(err)
		}
	}
	return op
}

func bindPolicyHA(t *testing.T, p *Provisioner, inst model.Instance, payload string, standby bool) store.HAOperation {
	t.Helper()
	op, _, err := p.store.BeginHAEnable(t.Context(), store.HAEnableRequest{ID: uuid.NewString(), Actor: "admin", Name: inst.Name, InstanceID: inst.ID, Source: "a", Target: "b", Topology: p.cfg.HA.Digest()})
	if err != nil {
		t.Fatal(err)
	}
	op = advancePolicyHA(t, p, op, payload, "reserved", "allocated", "configured", "ready", "bootstrap", "synced", "copied", "owned")
	if !standby {
		return op
	}
	// A former owner still has a local instance and the original LV claims.
	op, _, err = p.store.BeginHATransition(t.Context(), op, uuid.NewString(), "admin", "switch")
	if err != nil {
		t.Fatal(err)
	}
	return advancePolicyHA(t, p, op, payload, "releasing", "released", "standby")
}

type policyBackupRunner struct {
	offsiteRunner
	disks  map[string][]byte
	called bool
}

func (r *policyBackupRunner) BackupBlocks(_ context.Context, _, _ string, requests []vmrunner.BlockRequest, _ map[string]string, consume func(string, int64, int64, io.Reader) error) error {
	r.called = true
	if len(requests) != len(r.disks) {
		return errors.New("incomplete LV group")
	}
	for _, q := range requests {
		if err := consume(q.ID, 0, q.Block.SizeBytes, bytes.NewReader(r.disks[q.ID])); err != nil {
			return err
		}
	}
	return nil
}

func TestHAProvisionPolicyMatrix(t *testing.T) {
	for _, role := range []string{"owner", "standby", "lvm"} {
		t.Run(role, func(t *testing.T) {
			for _, action := range []string{
				"save-state", "cache-state", "discard-state", "resize", "grow", "attach", "detach", "fsck", "upgrade",
				"status", "offload", "hydrate", "purge", "migration", "local-backup", "restore", "delete",
			} {
				t.Run(action, func(t *testing.T) { testHAProvisionPolicy(t, role, action) })
			}
		})
	}
}

func testHAProvisionPolicy(t *testing.T, role, action string) {
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	cfg := loadProvisionTestConfig(t, nil)
	r := &rootRunner{cleanupRunner: cleanupRunner{verify: func() error { return nil }}, token: uuid.NewString()}
	p := &Provisioner{cfg: cfg, store: newProvisionTestStore(t, cfg), vmRunner: r}
	p.cfg.Hostname, p.cfg.HA, p.cfg.OutboundInterface = "a", &config.HA{}, "fixture0"
	p.networkHelper = cleanupNetwork{verify: func() error { return nil }}
	p.SetCleanup("test", func(context.Context, model.Instance) error { return nil })
	p.readHostMemoryBytes = func() (int64, error) { return 16 << 30, nil }
	p.log = slog.New(slog.NewTextHandler(io.Discard, nil))
	inst := provisionTestInstance(cfg, "demo", model.StateStopped, time.Now())
	inst.ID = uuid.NewString()
	dir := filepath.Join(cfg.InstancesDir(), inst.Name)
	must(os.MkdirAll(dir, 0700))
	inst.GuestNetwork, inst.InitrdPath, inst.RootFSSizeBytes = model.GuestNetworkHost, "", 32<<20
	// Host-network guests cannot save RAM even without HA.
	if action == "save-state" || action == "cache-state" {
		inst.GuestNetwork, inst.TailnetNodeID = model.GuestNetworkTailnet, "node-demo"
		p.tsClient = &tailscale.Client{}
	}
	data := vmrunner.BlockVolume{Storage: "fast", Token: uuid.NewString(), SizeBytes: 16 << 20, FS: "ext4"}
	if action == "local-backup" || action == "restore" {
		inst.RootFSSizeBytes, data.SizeBytes = 4096, 4096
	}
	templateTestBootFiles(t, inst)
	must(p.store.CreateInstance(ctx, inst))
	must(p.store.UpdateRootFS(ctx, &inst, model.RootFSBinding{Pool: "thin", Token: uuid.NewString()}, "", inst.RootFSSizeBytes))
	root := rootVolume(inst, inst.RootFSBinding)
	disks := []vmrunner.HADisk{{ID: root.ID, Block: root.Block, Attached: true}}
	if action != "delete" {
		vol := filepath.Join(dir, "volumes/db")
		must(os.MkdirAll(vol, 0700))
		must(writeBinding(vol, data))
		if action != "attach" {
			writeVolumeFixture(t, dir, "volumes/db/attached", "")
		}
		disks = append(disks, vmrunner.HADisk{ID: "db", Block: data, Attached: action != "attach"})
	}
	var backup BackupInfo
	var capture *policyBackupRunner
	var err error
	if action == "local-backup" || action == "restore" {
		image := make([]byte, 4096)
		image[1080], image[1081], image[1120] = 0x53, 0xef, 0x40
		capture = &policyBackupRunner{
			offsiteRunner: offsiteRunner{&volumeTestRunner{cleanupRunner: r.cleanupRunner}},
			disks:         map[string][]byte{root.ID: image, "db": bytes.Repeat([]byte("D"), 4096)},
		}
		if action == "restore" {
			useBackupTestClone(t)
			p.vmRunner = capture
			backup, err = p.CreateBackup(ctx, inst.Name)
			must(err)
		}
	}
	boot := &bootReportRunner{serial: inst.SerialLogPath, report: true}
	boot.instancesDir = p.cfg.InstancesDir()
	p.vmRunner = boot
	var op store.HAOperation
	if role != "lvm" {
		cfg, err := p.HAConfig(ctx, inst, true)
		must(err)
		payload, err := json.Marshal(haEnvelope{Config: cfg, Request: vmrunner.HARequest{Disks: disks}})
		must(err)
		op = bindPolicyHA(t, p, inst, string(payload), role == "standby")
	}
	if action == "save-state" || action == "cache-state" {
		inst.State, inst.FirecrackerPID, boot.running = model.StateReady, os.Getpid(), true
		must(p.store.UpdateInstance(ctx, inst))
	}
	inst, err = p.store.GetInstance(ctx, inst.Name)
	must(err)
	before, err := p.ListVolumes(inst.Name)
	must(err)
	p.vmRunner = r
	want := `instance "demo" is fenced by HA operation ` + op.ID
	var check func(model.Instance) bool
	switch action {
	case "save-state", "cache-state", "discard-state":
		p.vmRunner = boot
		if action == "discard-state" {
			want = "HA requires an explicit disk-only start"
			_, err = p.StartWithOptions(ctx, inst.Name, StartOptions{DiscardState: true})
			check = func(i model.Instance) bool {
				return i.State == model.StateReady && len(boot.starts) == 1 && boot.starts[0].DiscardState
			}
		} else {
			want = "HA forbids RAM snapshots and cache stops"
			opts := StopOptions{SaveState: action == "save-state", CacheState: action == "cache-state"}
			_, err = p.StopWithOptions(ctx, inst.Name, opts)
			check = func(i model.Instance) bool {
				return i.State == model.StateStopped && len(boot.stops) == 1 && boot.stops[0].SaveState == opts.SaveState && boot.stops[0].CacheState == opts.CacheState
			}
		}
		if role == "standby" {
			want = "HA operation " + op.ID + " does not grant local ownership"
		}
	case "resize":
		_, err = p.Resize(ctx, inst.Name, CreateOptions{RootFSSizeBytes: 6 << 30})
		check = func(i model.Instance) bool {
			return i.RootFSSizeBytes == 6<<30 && i.RootFSBinding == inst.RootFSBinding && len(r.requests) == 1 && r.requests[0].Action == "grow"
		}
	case "attach", "detach", "grow":
		var size int64
		if action == "grow" {
			size = 32 << 20
		}
		err = p.ChangeVolume(ctx, inst.Name, action, "db", size)
		check = func(i model.Instance) bool {
			volumes, err := p.ListVolumes(i.Name)
			must(err)
			if action == "grow" {
				data.SizeBytes = size
			}
			return len(volumes) == 1 && volumes[0].Block == data && volumes[0].Attached == (action != "detach")
		}
	case "fsck":
		_, err = p.CheckRootFS(ctx, inst.Name)
		check = func(i model.Instance) bool {
			return len(r.requests) == 1 && r.requests[0].Action == "check" && r.requests[0].Block.Token == i.RootFSBinding.Token
		}
	case "upgrade":
		up := &upgradeRootRunner{rootRunner: *r, dir: t.TempDir()}
		p.vmRunner, r = up, &up.rootRunner
		if role == "lvm" {
			templateTestTools(t)
			templateTestImage(t, filepath.Join(up.dir, inst.RootFSBinding.Token), map[string]string{"usr/lib/modules/old/old.ko": "old"})
			prepareManagedUpgrade(t, p, inst)
		}
		_, err = p.UpgradeKernel(ctx, inst.Name, false)
		check = func(i model.Instance) bool {
			return i.RootFSBinding.Token == r.token && i.KernelPath != inst.KernelPath
		}
	case "status", "offload", "hydrate", "purge":
		p.cfg.ColdStorageHost = "cold.example"
		cold := &managedColdRunner{rootRunner: r, phase: "hot", want: rootVolume(inst, inst.RootFSBinding).Block}
		if action == "hydrate" {
			cold.phase = "cold"
		}
		p.vmRunner = cold
		phase := cold.phase
		var status vmrunner.ColdStatus
		status, err = p.ColdDisk(ctx, inst.Name, action)
		if role != "lvm" && (cold.phase != phase || len(cold.actions) != 0) {
			t.Errorf("unexpected cold storage actions: %v", cold.actions)
		}
		check = func(model.Instance) bool {
			return slices.Contains(cold.actions, action) && status.Phase == cold.phase && status.Remote == (action != "purge") && (status.Phase == "cold") == (action == "offload")
		}
	case "migration":
		_, err = p.PrepareMigration(ctx, inst.Name, "b", "token", ImportOptions{Storage: "thin"})
		check = func(i model.Instance) bool {
			m, err := p.store.GetMigration(ctx, i.ID)
			must(err)
			return m.Phase == "prepared" && m.Storage == "thin" && m.Target == "b"
		}
	case "local-backup":
		// Ordinary LV snapshots must not be used for the owner's DRBD backup.
		p.vmRunner = capture
		backup, err = p.CreateBackup(ctx, inst.Name)
		if role != "lvm" && capture.called {
			t.Error("snapshot of backing LVs requested")
		}
		check = func(i model.Instance) bool {
			must(p.VerifyBackup(ctx, i.Name, backup.ID))
			return capture.called
		}
	case "restore":
		restore := &restoreRunner{cleanupRunner: r.cleanupRunner, writes: make(map[string][]byte)}
		p.vmRunner = restore
		_, _, err = p.RestoreBackup(ctx, inst.Name, backup.ID)
		if role != "lvm" && (len(restore.requests) != 0 || len(restore.writes) != 0) {
			t.Error("restore reached LV runner")
		}
		check = func(i model.Instance) bool {
			volumes, err := p.ListVolumes(i.Name)
			must(err)
			return i.RootFSBinding.Pool == "thin" && i.RootFSBinding != inst.RootFSBinding && bytes.Equal(restore.writes[i.RootFSBinding.Token], capture.disks[root.ID]) &&
				len(volumes) == 1 && volumes[0].Block.Token != data.Token && bytes.Equal(restore.writes[volumes[0].Block.Token], capture.disks["db"])
		}
	case "delete":
		_, err = p.Delete(ctx, inst.Name)
		check = func(i model.Instance) bool {
			return i.State == model.StateDeleted && i.DeletedAt != nil && slices.ContainsFunc(r.requests, func(q vmrunner.BlockRequest) bool {
				return q.Action == "release" && q.Block.Token == inst.RootFSBinding.Token
			})
		}
	}
	got, readErr := p.store.GetInstance(ctx, inst.Name)
	must(readErr)
	if role == "lvm" {
		must(err)
		if !check(got) {
			t.Fatalf("missing normal operation result: %+v, requests=%+v", got, r.requests)
		}
		return
	}
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("got %v, want %q", err, want)
	}
	if got != inst || len(r.requests)+len(boot.starts)+len(boot.stops) != 0 {
		t.Errorf("changed instance or contacted runner: %+v, requests=%+v", got, r.requests)
	}
	if binding, err := p.store.HAForName(ctx, inst.Name); err != nil || binding != op {
		t.Errorf("HA binding changed: %+v, %v", binding, err)
	}
	if after, err := p.ListVolumes(inst.Name); err != nil || !slices.Equal(before, after) {
		t.Errorf("volumes changed: %+v, %v", after, err)
	}
	if _, err := p.store.GetMigration(ctx, inst.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("unexpected migration: %v", err)
	}
	must(p.store.CheckCleanupFence(ctx, inst.ID))
	must(p.ramStateFence(inst.Name))
	must(p.upgradeFence(inst.Name))
}

func policyLabel(value string) string {
	if value == "" {
		return "none"
	}
	return value
}

func newPolicyInstance(t *testing.T, cfg config.Config, st *store.Store, name, migration, importPhase, fence string) model.Instance {
	t.Helper()
	ctx := context.Background()
	inst := provisionTestInstance(cfg, name, model.StateStopped, time.Date(2026, 4, 5, 12, 0, 0, 0, time.UTC))
	inst.Kind, inst.Image, inst.TailnetNodeID = model.KindOrb, "amp-orb", ""
	if err := os.MkdirAll(filepath.Dir(inst.RootFSPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(inst.RootFSPath, []byte("policy data"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	requestID := "req-" + name
	if admitted, err := st.AdmitLifecycleRequest(ctx, store.LifecycleRequest{ID: requestID, Actor: "owner", Command: "delete-proof", Name: name, Arguments: "bound"}); err != nil || !admitted {
		t.Fatalf("admit %s: admitted=%v err=%v", name, admitted, err)
	}
	if migration != "" {
		if err := st.PutMigration(ctx, model.Migration{InstanceID: inst.ID, Token: "tok", Target: "target", Phase: migration}); err != nil {
			t.Fatal(err)
		}
	}
	if importPhase != "" {
		if err := st.PutImportReceipt(ctx, model.ImportReceipt{InstanceID: inst.ID, Phase: importPhase}); err != nil {
			t.Fatal(err)
		}
	}
	if fence != "" {
		if err := st.BeginCleanup(ctx, requestID, "owner", inst); err != nil {
			t.Fatal(err)
		}
	}
	return inst
}

func TestProvisionPolicyMatrix(t *testing.T) {
	ctx := context.Background()
	cfg := loadProvisionTestConfig(t, nil)
	st := newProvisionTestStore(t, cfg)
	p := &Provisioner{
		cfg:           cfg,
		store:         st,
		log:           slog.New(slog.NewTextHandler(io.Discard, nil)),
		vmRunner:      cleanupRunner{verify: func() error { return nil }},
		networkHelper: cleanupNetwork{verify: func() error { return nil }},
	}

	migrations := []string{"", "preparing", "prepared", "completed", "aborted"}
	imports := []string{"", "importing", "imported"}
	fences := []string{"", "fenced"}
	for _, migration := range migrations {
		for _, importPhase := range imports {
			for _, fence := range fences {
				// A preparing/prepared/completed migration cannot coexist with
				// an importing receipt through the public import path:
				// ReserveImportReceipt refuses an existing instance ID, and
				// PrepareMigration is fenced while the receipt is importing. A
				// preparing retry would bypass that fence, so do not model an
				// unreachable mixed state as policy.
				if importPhase == "importing" && (migration == "preparing" || migration == "prepared" || migration == "completed") {
					continue
				}
				name := "policy-" + policyLabel(migration) + "-" + policyLabel(importPhase) + "-" + policyLabel(fence)
				t.Run(name, func(t *testing.T) {
					prepareInst := newPolicyInstance(t, cfg, st, name+"-prep", migration, importPhase, fence)
					deleteInst := newPolicyInstance(t, cfg, st, name+"-del", migration, importPhase, fence)

					prepareWant := fence == "" && importPhase != "importing"
					token, target := "tok-new", "target-new"
					if migration == "preparing" || migration == "prepared" || migration == "completed" {
						// Interrupted preparation retries with the same binding;
						// a changed token or target must be rejected.
						token, target = "tok", "target"
					}
					if migration == "preparing" && fence == "" && importPhase != "importing" {
						if _, err := p.PrepareMigration(ctx, prepareInst.Name, target+"-changed", token+"-changed"); err == nil {
							t.Fatal("PrepareMigration() accepted a changed binding for an interrupted preparation")
						}
					}
					prepared, err := p.PrepareMigration(ctx, prepareInst.Name, target, token)
					if prepareWant {
						if err != nil {
							t.Fatalf("PrepareMigration() = %+v, %v; want success", prepared, err)
						}
						wantPhase := "prepared"
						if migration == "completed" {
							wantPhase = "completed"
						}
						if prepared.Phase != wantPhase {
							t.Fatalf("PrepareMigration() phase = %q, want %q", prepared.Phase, wantPhase)
						}
					} else if err == nil {
						t.Fatalf("PrepareMigration() succeeded in fence=%q import=%q", fence, importPhase)
					}

					// This is the owning delete request, so its own fence permits
					// resumption. Only an active outgoing migration excludes delete.
					deleteWant := migration == "" || migration == "aborted" || migration == "completed"
					_, err = p.DeleteWithProof(ctx, deleteInst, "req-"+deleteInst.Name, "owner", "backend-one", func(context.Context, model.Instance) error { return nil })
					stored, getErr := st.GetInstance(ctx, deleteInst.Name)
					if getErr != nil {
						t.Fatal(getErr)
					}
					if deleteWant {
						if err != nil {
							t.Fatalf("DeleteWithProof() = %v; want success", err)
						}
						if stored.State != model.StateDeleted || stored.DeletedAt == nil {
							t.Fatalf("deleted instance = %+v", stored)
						}
						if _, statErr := os.Stat(deleteInst.RootFSPath); !errors.Is(statErr, os.ErrNotExist) {
							t.Fatalf("rootfs remains after delete: %v", statErr)
						}
						if _, receiptErr := st.CleanupReceipt(ctx, "req-"+deleteInst.Name, "owner"); receiptErr != nil {
							t.Fatalf("missing receipt: %v", receiptErr)
						}
					} else {
						if err == nil {
							t.Fatalf("DeleteWithProof() succeeded in migration=%q import=%q fence=%q", migration, importPhase, fence)
						}
						if stored.State == model.StateDeleted {
							t.Fatalf("failed delete tombstoned the instance: %+v", stored)
						}
						if _, statErr := os.Stat(deleteInst.RootFSPath); statErr != nil {
							t.Fatalf("failed delete removed the rootfs: %v", statErr)
						}
						if _, receiptErr := st.CleanupReceipt(ctx, "req-"+deleteInst.Name, "owner"); receiptErr == nil {
							t.Fatal("failed delete published a receipt")
						}
					}
				})
			}
		}
	}
}
