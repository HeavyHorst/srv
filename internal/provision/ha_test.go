package provision

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"srv/internal/config"
	"srv/internal/host"
	"srv/internal/model"
	"srv/internal/storage"
	"srv/internal/store"
	"srv/internal/vmrunner"
)

type haSourceRunner struct {
	coldTestRunner
	name   string
	blocks map[string]vmrunner.BlockVolume
	last   *vmrunner.StartResultRequest
	err    error
}

func (r *haSourceRunner) VerifyHASource(_ context.Context, name string, blocks map[string]vmrunner.BlockVolume, last *vmrunner.StartResultRequest) error {
	r.name, r.blocks, r.last = name, blocks, last
	return r.err
}

func TestHAPlanPreCopyDisks(t *testing.T) {
	p, dir := volumeBackupFixture(t)
	inst, err := p.store.GetInstance(t.Context(), "demo")
	if err != nil {
		t.Fatal(err)
	}
	inst.RootFSSizeBytes = 512
	r := &haSourceRunner{err: errors.New("offline check on live source")}
	r.call = func(vmrunner.ColdRequest) (vmrunner.ColdStatus, error) {
		return vmrunner.ColdStatus{Phase: "hot"}, nil
	}
	p.vmRunner = r
	if _, blockers := p.HAPlanPreCopyDisks(t.Context(), inst); !slices.Contains(blockers, "running_required") {
		t.Fatal("accepted stopped guest", blockers)
	}
	inst.State, inst.FirecrackerPID = model.StateReady, os.Getpid()
	inst.StartRequestID, inst.StartBootID = uuid.NewString(), uuid.NewString()
	writeVolumeFixture(t, dir, "volumes/data/data.img", "D")
	if disks, blockers := p.HAPlanPreCopyDisks(t.Context(), inst); len(blockers) != 0 || len(disks) != 2 || disks[1].Attached || r.name != "" {
		t.Fatal(disks, blockers, r.name)
	}
	if _, blockers := p.HAPlanDisks(t.Context(), inst); !slices.Contains(blockers, "stop_required") {
		t.Fatal("offline path accepted running source", blockers)
	}
	inst.RootFSPath = filepath.Join(dir, "other.img")
	if _, blockers := p.HAPlanPreCopyDisks(t.Context(), inst); !slices.Contains(blockers, "root_unavailable") {
		t.Fatal("accepted wrong root", blockers)
	}
}

func TestHAPreCopyRuntime(t *testing.T) {
	for _, action := range []string{"precopy-enable", "precopy-disable"} {
		t.Run(action, func(t *testing.T) {
			ctx := t.Context()
			cfg := loadProvisionTestConfig(t, nil)
			cfg.Hostname, cfg.HA = "a", &config.HA{}
			r := &orbLifecycleRunner{running: true}
			p := &Provisioner{cfg: cfg, store: newProvisionTestStore(t, cfg), vmRunner: r}
			inst := provisionTestInstance(cfg, "demo", model.StateStopped, time.Now())
			inst.ID = uuid.NewString()
			if err := p.store.CreateInstance(ctx, inst); err != nil {
				t.Fatal(err)
			}
			var previous store.HAOperation
			op := store.HAOperation{HAEnableRequest: store.HAEnableRequest{Actor: "admin", InstanceID: inst.ID, Name: inst.Name, Source: "a", Target: "b", Topology: cfg.HA.Digest()}, ResourceID: uuid.NewString(), Generation: 1}
			if action == "precopy-disable" {
				previous = bindPolicyHA(t, p, inst, "{}", false)
				op = previous
			}
			inst.State, inst.FirecrackerPID = model.StateReady, os.Getpid()
			inst.StartRequestID, inst.StartBootID = uuid.NewString(), uuid.NewString()
			if err := p.store.UpdateInstance(ctx, inst); err != nil {
				t.Fatal(err)
			}
			owner := vmrunner.HALiveOwner{RequestID: inst.StartRequestID, BootID: inst.StartBootID, PID: inst.FirecrackerPID, Ticks: 42}
			payload, err := json.Marshal(haEnvelope{Request: vmrunner.HARequest{PreCopy: &vmrunner.HAPreCopy{Owner: owner, Previous: previous.ID}}})
			if err != nil {
				t.Fatal(err)
			}
			op.ID, op.Action, op.Step, op.Phase, op.Payload = uuid.NewString(), action, "preparing", "pending", string(payload)
			if err := p.store.BeginHAPreCopy(ctx, op, previous.ID, &inst, nil); err != nil {
				t.Fatal(err)
			}
			if got, live, err := p.localHABinding(ctx, inst, true); err != nil || got != previous || live == nil || *live != owner {
				t.Fatal(got, live, err)
			}
			changed := inst
			changed.StartBootID = uuid.NewString()
			if _, _, err := p.localHABinding(ctx, changed, true); err == nil {
				t.Fatal("accepted a different boot")
			}
			if err := p.RestoreInstance(ctx, inst.Name); err != nil {
				t.Fatal(err)
			}
			if action == "precopy-enable" {
				if err := p.store.SetHAPreCopyPhase(ctx, op, "running"); err != nil {
					t.Fatal(err)
				}
				op.Phase = "running"
				id := uuid.NewString()
				op, err = p.store.BeginHARound(ctx, op, id, op.Actor, 0)
				if err != nil {
					t.Fatal(err)
				}
				for _, step := range []string{"copying", "dirty", "prepared"} {
					op, err = p.store.SaveHARound(ctx, op, id, step, "{}")
					if err != nil {
						t.Fatal(err)
					}
					if got, live, err := p.localHABinding(ctx, inst, true); err != nil || got != previous || live == nil || *live != owner {
						t.Fatal(step, got, live, err)
					}
					if _, _, err := p.localHABinding(ctx, inst, false); err == nil {
						t.Fatal("allowed new writer", step)
					}
				}
			}
			if err := p.store.BeginHAPreCopyAbort(ctx, op, uuid.NewString(), op.Actor); err != nil {
				t.Fatal(err)
			}
			if err := p.store.InterruptHA(ctx); err != nil {
				t.Fatal(err)
			}
			if got, offload, err := p.ReconcileInstanceForSweep(ctx, inst.Name); err != nil || offload || got.State != model.StateReady {
				t.Fatal(got.State, offload, err)
			}
			for _, opts := range []StopOptions{{SaveState: true}, {CacheState: true}, {ForRestart: true}} {
				if _, err := p.StopWithOptions(ctx, inst.Name, opts); err == nil {
					t.Fatal("allowed special stop", opts)
				}
			}
			if got, err := p.Stop(ctx, inst.Name); err != nil || got.State != model.StateStopped || len(r.stops) != 1 || r.stops[0].RequestID != owner.RequestID {
				t.Fatal(got.State, r.stops, err)
			}
			if _, err := p.Start(ctx, inst.Name); !errors.Is(err, ErrStartRejected) || len(r.starts) != 0 {
				t.Fatal("start not fenced", err)
			}
			if _, err := p.CreateBackup(ctx, inst.Name); err == nil || !strings.Contains(err.Error(), op.ID) {
				t.Fatal("backup not fenced", err)
			}
			if err := p.volumeFence(ctx, inst.Name); err == nil || !strings.Contains(err.Error(), op.ID) {
				t.Fatal("storage not fenced", err)
			}
		})
	}
}

func TestHAPlanDisksVerifiesSource(t *testing.T) {
	p, dir := volumeBackupFixture(t)
	inst, err := p.store.GetInstance(t.Context(), "demo")
	if err != nil {
		t.Fatal(err)
	}
	inst.RootFSSizeBytes = 512
	r := &haSourceRunner{err: errors.New("stale runtime")}
	r.call = func(vmrunner.ColdRequest) (vmrunner.ColdStatus, error) {
		return vmrunner.ColdStatus{Phase: "hot"}, nil
	}
	p.vmRunner = r
	if _, blockers := p.HAPlanDisks(t.Context(), inst); !slices.Contains(blockers, "source_unverified") || r.name != inst.Name || r.blocks == nil || len(r.blocks) != 0 {
		t.Fatalf("image-only proof: %v, %v", blockers, r.blocks)
	}
	r.err = nil
	inst.StartRequestID, inst.StartBootID = uuid.NewString(), uuid.NewString()
	for _, file := range []string{"other.img", "rootfs.img", ".disk-migration-stage", "disk/extra"} {
		writeVolumeFixture(t, dir, file, "X")
		path := filepath.Join(dir, file)
		probe := inst
		if file == "other.img" {
			probe.RootFSPath = path
		}
		if _, blockers := p.HAPlanDisks(t.Context(), probe); !slices.Contains(blockers, "root_unavailable") {
			t.Fatalf("accepted %s: %v", file, blockers)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	for _, free := range []int64{-1, storage.DiskRuntimeFloorBytes - 1, storage.DiskRuntimeFloorBytes} {
		p.readFilesystemUsage = func(string) (host.FilesystemUsage, error) {
			if free < 0 {
				return host.FilesystemUsage{}, errors.New("unknown space")
			}
			return host.FilesystemUsage{Available: free}, nil
		}
		_, blockers := p.HAPlanDisks(t.Context(), inst)
		if slices.Contains(blockers, "disk_capacity_unavailable") != (free < storage.DiskRuntimeFloorBytes) {
			t.Fatalf("%d bytes: %v", free, blockers)
		}
	}
	if r.last == nil || *r.last != (vmrunner.StartResultRequest{Name: inst.Name, InstanceID: inst.ID, RequestID: inst.StartRequestID, HostBootID: inst.StartBootID}) {
		t.Fatalf("missing last start proof: %+v", r.last)
	}
	for _, id := range []string{"a", "b", "c", "d", "e", "f", "g", "h", "i"} {
		writeVolumeFixture(t, dir, "volumes/"+id+"/data.img", "D")
		if id != "i" {
			writeVolumeFixture(t, dir, "volumes/"+id+"/attached", "")
		}
	}
	if disks, blockers := p.HAPlanDisks(t.Context(), inst); len(disks) != 10 || len(blockers) != 0 {
		t.Fatal("eight attached plus one detached", disks, blockers)
	}
	writeVolumeFixture(t, dir, "volumes/i/attached", "")
	if _, blockers := p.HAPlanDisks(t.Context(), inst); !slices.Contains(blockers, "too_many_attached_volumes") {
		t.Fatal("accepted nine attached volumes", blockers)
	}
	if err := os.Remove(filepath.Join(dir, "volumes/i/attached")); err != nil {
		t.Fatal(err)
	}
	inst.RootFSBinding = model.RootFSBinding{Pool: "fast", Token: uuid.NewString()}
	data := vmrunner.BlockVolume{Storage: "fast", Token: uuid.NewString(), FS: "xfs", SizeBytes: 4096}
	path := filepath.Join(dir, "volumes", "detached")
	if err := os.MkdirAll(path, 0700); err != nil {
		t.Fatal(err)
	}
	if err := writeBinding(path, data); err != nil {
		t.Fatal(err)
	}
	r.err = nil
	want := map[string]vmrunner.BlockVolume{vmrunner.RootClaimID(inst.ID): rootVolume(inst, inst.RootFSBinding).Block, "detached": data}
	if _, blockers := p.HAPlanDisks(t.Context(), inst); len(blockers) != 0 || !maps.Equal(r.blocks, want) {
		t.Fatalf("managed proof: %v, %v", blockers, r.blocks)
	}
	p.vmRunner = r.coldTestRunner
	if _, blockers := p.HAPlanDisks(t.Context(), inst); !slices.Contains(blockers, "source_unverified") {
		t.Fatalf("legacy runner: %v", blockers)
	}
}

func TestHABackupPolicy(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "backup-stores.json")
	if policy, err := haBackupPolicy(path, "demo"); err != nil || policy != "none" {
		t.Fatalf("without schedule: %q, %v", policy, err)
	}
	schedule := `{"default":"daily","policies":{"daily":{"store":"remote","every_hours":24,"keep_days":7,"restore_test_days":1}},"overrides":{"demo":"exclude"}}`
	if err := os.WriteFile(filepath.Join(dir, "backup-policies.json"), []byte(schedule), 0600); err != nil {
		t.Fatal(err)
	}
	if policy, err := haBackupPolicy(path, "demo"); err != nil || policy != "exclude" {
		t.Fatalf("excluded: %q, %v", policy, err)
	}
	if _, err := haBackupPolicy(path, "scheduled"); err == nil {
		t.Fatal("accepted a policy without a store")
	}
	if err := os.WriteFile(path, []byte(`{"remote":{"directory":"/backups","store_id":"14d397c4-8ec1-4391-b0aa-bbfc048179cb","freeze_command":["/bin/freeze"]}}`), 0600); err != nil {
		t.Fatal(err)
	}
	// Ordinary starts can compare the configured policy without a mounted
	// archive. A handoff must reject a hash absent from the host's binding.
	hash, err := haBackupPolicy(path, "scheduled")
	if err != nil || len(hash) != 64 {
		t.Fatal(hash, err)
	}
	if err := verifyHABackupPolicy(t.Context(), "scheduled", hash); err == nil {
		t.Fatal("accepted a configured hash without the matching store binding")
	}
	for _, policy := range []string{"none", "exclude"} {
		if err := verifyHABackupPolicy(t.Context(), "demo", policy); err != nil {
			t.Fatal(policy, err)
		}
	}
	freeze := strings.Replace(schedule, `"every_hours":24`, `"every_hours":24,"freeze":true`, 1)
	if err := os.WriteFile(filepath.Join(dir, "backup-policies.json"), []byte(freeze), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := haBackupPolicy(path, "scheduled"); err == nil || !strings.Contains(err.Error(), "--ha-v1") {
		t.Fatal("accepted a legacy freeze hook", err)
	}
	if err := os.WriteFile(path, []byte(`{"remote":{"directory":"/backups","store_id":"14d397c4-8ec1-4391-b0aa-bbfc048179cb","freeze_command":["/bin/freeze","--ha-v1"]}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if live, err := haBackupPolicy(path, "scheduled"); err != nil || len(live) != 64 || live == hash {
		t.Fatal("live policy did not get a distinct binding", live, err)
	}
}

func TestHAStandbyNetworkAllocation(t *testing.T) {
	ctx := t.Context()
	cfg := loadProvisionTestConfig(t, nil)
	cfg.VMNetworkCIDR = "10.0.0.0/29"
	p := &Provisioner{cfg: cfg, store: newProvisionTestStore(t, cfg)}
	op := store.HAOperation{HAEnableRequest: store.HAEnableRequest{ID: uuid.NewString(), Actor: "node:a", InstanceID: uuid.NewString(), Name: "peer", Source: "a", Target: "b", Topology: "pair"}, ResourceID: uuid.NewString(), Action: "enable", Generation: 1}
	if err := p.store.BeginHAStandby(ctx, op, store.HAStandbyIdentity{CIDR: "10.0.0.0/30", MAC: "02:fc:aa:bb:cc:ee", BackupSeries: op.InstanceID}); err != nil {
		t.Fatal(err)
	}
	if cidr, _, _, _, err := p.allocateNetwork(ctx); err != nil || cidr != "10.0.0.4/30" {
		t.Fatal(cidr, err)
	}
	p.cfg.VMNetworkCIDR = "10.0.0.0/30"
	if _, _, _, _, err := p.allocateNetwork(ctx); err == nil {
		t.Fatal("allocated reserved subnet")
	}
}

func TestHARetainedStandbyDisks(t *testing.T) {
	ctx := t.Context()
	cfg := loadProvisionTestConfig(t, nil)
	cfg.Hostname, cfg.HA, cfg.OutboundInterface = "a", &config.HA{}, "fixture0"
	p := &Provisioner{cfg: cfg, store: newProvisionTestStore(t, cfg), readHostMemoryBytes: func() (int64, error) { return 16 << 30, nil }}
	inst := provisionTestInstance(cfg, "guest", model.StateStopped, time.Now())
	inst.ID, inst.GuestNetwork = uuid.NewString(), model.GuestNetworkHost
	p.vmRunner = &bootReportRunner{serial: inst.SerialLogPath, report: true}
	templateTestBootFiles(t, inst)
	if err := p.store.CreateInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	if err := p.store.UpdateRootFS(ctx, &inst, model.RootFSBinding{Pool: "thin", Token: uuid.NewString()}, "", inst.RootFSSizeBytes); err != nil {
		t.Fatal(err)
	}
	data, err := p.HAConfig(ctx, inst, true)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(cfg.InstancesDir(), inst.Name, "volumes", "archive")
	if err := os.MkdirAll(path, 0700); err != nil {
		t.Fatal(err)
	}
	archive := vmrunner.BlockVolume{Storage: "thin", Token: uuid.NewString(), SizeBytes: 4096}
	if err := writeBinding(path, archive); err != nil {
		t.Fatal(err)
	}
	root := rootVolume(inst, inst.RootFSBinding)
	disks := []vmrunner.HADisk{{ID: root.ID, Block: root.Block, Attached: true}, {ID: "archive", Block: archive}}
	payload, err := json.Marshal(haEnvelope{Config: data, Request: vmrunner.HARequest{Disks: disks}})
	if err != nil {
		t.Fatal(err)
	}
	op := bindPolicyHA(t, p, inst, string(payload), true)
	for _, action := range []string{"disable", "purge"} {
		op, _, err = p.store.BeginHAFollowup(ctx, op.ResourceID, 2, uuid.NewString(), "node:b", action)
		if err != nil {
			t.Fatal(err)
		}
		if action == "disable" {
			op = advancePolicyHA(t, p, op, string(payload), "down", "retired")
		} else {
			op = advancePolicyHA(t, p, op, string(payload), "purged")
		}
	}
	if _, err := p.Start(ctx, inst.Name); !errors.Is(err, ErrStartRejected) {
		t.Fatal("retired VM not fenced", err)
	}
	q := vmrunner.HARequest{Action: "reserve", Name: inst.Name, InstanceID: inst.ID, Disks: slices.Clone(disks)}
	for i, d := range disks {
		q.Disks[i].Block = vmrunner.BlockVolume{SizeBytes: d.Block.SizeBytes}
	}
	if got, err := p.HAStandbyDisks(ctx, data, q); err != nil || !slices.Equal(got, disks) {
		t.Fatal("lost original claims", got, err)
	}
	q.Disks[1].Attached = true
	if _, err := p.HAStandbyDisks(ctx, data, q); err == nil {
		t.Fatal("accepted changed attachment")
	}
}

func TestHAOwnedLifecycle(t *testing.T) {
	ctx := t.Context()
	cfg := loadProvisionTestConfig(t, nil)
	cfg.Hostname, cfg.HA, cfg.OutboundInterface = "a", &config.HA{}, "fixture0"
	cfg.ExtraKernelArgs = "private=secret"
	inst := provisionTestInstance(cfg, "guest", model.StateStopped, time.Now())
	inst.ID, inst.GuestNetwork = uuid.NewString(), model.GuestNetworkHost
	templateTestBootFiles(t, inst)
	// There is no original root or volume image to hydrate, chmod or open.
	if err := os.MkdirAll(filepath.Dir(inst.SerialLogPath), 0700); err != nil {
		t.Fatal(err)
	}
	runner := &bootReportRunner{serial: inst.SerialLogPath, report: true}
	p := &Provisioner{cfg: cfg, store: newProvisionTestStore(t, cfg), vmRunner: runner, networkHelper: noopNetworkHelper{},
		readHostMemoryBytes: func() (int64, error) { return 16 << 30, nil }}
	if err := p.store.CreateInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	if err := p.store.SetVMPolicy(ctx, inst.ID, store.VMPolicy{Restart: "always"}); err != nil {
		t.Fatal(err)
	}
	data, err := p.HAConfig(ctx, inst, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{cfg.DataDirAbs(), inst.TapDevice, "secret"} {
		if strings.Contains(string(data), private) {
			t.Fatal("HA configuration leaked local settings")
		}
	}
	peerCfg := loadProvisionTestConfig(t, nil)
	peerCfg.ExtraKernelArgs = cfg.ExtraKernelArgs
	peerCfg.BaseKernelPath, peerCfg.BaseInitrdPath = inst.KernelPath, inst.InitrdPath
	peer := &Provisioner{cfg: peerCfg, store: newProvisionTestStore(t, peerCfg), vmRunner: runner, readHostMemoryBytes: p.readHostMemoryBytes}
	if err := peer.CheckHAConfig(ctx, data); err != nil {
		t.Fatal(err)
	}
	peer.cfg.BaseInitrdPath = ""
	if err := peer.CheckHAConfig(ctx, data); err == nil {
		t.Fatal("accepted a different target initrd")
	}
	op, _, err := p.store.BeginHAEnable(ctx, store.HAEnableRequest{ID: uuid.NewString(), Actor: "admin", Name: inst.Name, InstanceID: inst.ID, Source: "a", Target: "b", Topology: cfg.HA.Digest()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Start(ctx, inst.Name); !errors.Is(err, ErrStartRejected) {
		t.Fatalf("staging start: %v", err)
	}
	for _, step := range []string{"reserved", "allocated", "configured", "ready", "bootstrap", "synced", "copied", "owned"} {
		phase := "running"
		if step == "owned" {
			phase = "completed"
		}
		op, err = p.store.AdvanceHA(ctx, op, step, phase, `{"config":`+string(data)+`,"request":{"disks":[{"id":"root","attached":true},{"id":"cold"},{"id":"data","attached":true}]}}`)
		if err != nil {
			t.Fatal(err)
		}
	}
	for name, run := range map[string]func() error{
		"backup":    func() error { _, err := p.CreateBackup(ctx, inst.Name); return err },
		"verify":    func() error { return p.VerifyBackup(ctx, inst.Name, "id") },
		"offsite":   func() error { return p.CheckOffsiteOwner(ctx, inst) },
		"restore":   func() error { _, _, err := p.RestoreBackup(ctx, inst.Name, "id"); return err },
		"export":    func() error { _, err := p.ExportInstance(ctx, inst.Name, nil); return err },
		"migration": func() error { _, err := p.PrepareMigration(ctx, inst.Name, "b", "token"); return err },
		"resize":    func() error { _, err := p.Resize(ctx, inst.Name, CreateOptions{MemoryMiB: 512}); return err },
		"upgrade":   func() error { _, err := p.UpgradeKernel(ctx, inst.Name, false); return err },
		"fsck":      func() error { _, err := p.CheckRootFS(ctx, inst.Name); return err },
		"attach":    func() error { return p.ChangeVolume(ctx, inst.Name, "attach", "cold", 0) },
		"detach":    func() error { return p.ChangeVolume(ctx, inst.Name, "detach", "data", 0) },
		"cold":      func() error { _, err := p.ColdDisk(ctx, inst.Name, "hydrate"); return err },
		"delete":    func() error { _, err := p.Delete(ctx, inst.Name); return err },
		"discard": func() error {
			_, err := p.StartWithOptions(ctx, inst.Name, StartOptions{DiscardState: true})
			return err
		},
	} {
		if err := run(); err == nil || !strings.Contains(err.Error(), "HA") {
			t.Errorf("%s not fenced by HA: %v", name, err)
		}
	}
	p.cfg.Hostname = "b"
	if _, err := p.Start(ctx, inst.Name); !errors.Is(err, ErrStartRejected) {
		t.Fatalf("foreign source start: %v", err)
	}
	p.cfg.Hostname, p.cfg.ExtraKernelArgs = "a", "changed"
	if _, err := p.Start(ctx, inst.Name); !errors.Is(err, ErrStartRejected) {
		t.Fatalf("changed config start: %v", err)
	}
	p.cfg.ExtraKernelArgs = cfg.ExtraKernelArgs
	if _, err := p.Start(ctx, inst.Name); err != nil {
		t.Fatal(err)
	}
	if len(runner.starts) != 1 || runner.starts[0].HAResource != op.ResourceID || runner.starts[0].HAGeneration != op.Generation || runner.starts[0].RootFS != nil || !slices.Equal(runner.starts[0].Volumes, []string{"data"}) {
		t.Fatalf("unexpected start: %+v", runner.starts)
	}
	for _, opts := range []StopOptions{{SaveState: true}, {CacheState: true}} {
		if _, err := p.StopWithOptions(ctx, inst.Name, opts); err == nil || len(runner.stops) != 0 {
			t.Fatal("RAM stop not fenced")
		}
	}
	runner.running = false
	if err := p.RestoreInstance(ctx, inst.Name); err != nil {
		t.Fatal(err)
	}
	if got, err := p.ReconcileInstance(ctx, inst.Name); err != nil || got.State != model.StateStopped || len(runner.starts) != 1 {
		t.Fatalf("unexpected automatic restart: %s, %v", got.State, err)
	}
	if policy, err := p.store.VMPolicy(ctx, inst.ID); err != nil || policy.RestartDue != 0 {
		t.Fatalf("HA restart queued: %+v, %v", policy, err)
	}
}
