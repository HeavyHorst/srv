package provision

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"path/filepath"

	"srv/internal/config"
	"srv/internal/model"
	"srv/internal/offsite"
	"srv/internal/store"
	"srv/internal/vmrunner"
)

// HAPlanDisks reads the source under the caller's instance lock. Do not run
// offlineStorageFence here: it revokes start grants even before a disk write.
func (p *Provisioner) HAPlanDisks(ctx context.Context, inst model.Instance) ([]VolumeInfo, []string) {
	return p.haPlanDisks(ctx, inst, false)
}

// HAPlanPreCopyDisks checks local inventory under the same lock. The runner
// verifies the live owner and claims separately, not via the offline proof.
func (p *Provisioner) HAPlanPreCopyDisks(ctx context.Context, inst model.Instance) ([]VolumeInfo, []string) {
	return p.haPlanDisks(ctx, inst, true)
}

func (p *Provisioner) haPlanDisks(ctx context.Context, inst model.Instance, live bool) ([]VolumeInfo, []string) {
	if err := p.store.CheckHAFence(ctx, inst.Name); err != nil {
		return nil, []string{"lifecycle_fenced"}
	}
	var blockers []string
	if p.checkDiskBudget(0) != nil {
		blockers = append(blockers, "disk_capacity_unavailable")
	}
	if live {
		if inst.KindName() != model.KindVM || inst.State != model.StateReady || inst.FirecrackerPID <= 1 ||
			inst.StartRequestID == "" || inst.StartBootID == "" || inst.StopSaveState {
			blockers = append(blockers, "running_required")
		}
	} else if inst.State != model.StateStopped || inst.FirecrackerPID != 0 {
		blockers = append(blockers, "stop_required")
	}
	if err := p.migrationFence(ctx, inst.Name); err != nil {
		blockers = append(blockers, "lifecycle_fenced")
	}
	if err := p.ramStateFence(inst.Name); err != nil {
		blockers = append(blockers, "ram_state_pending")
	}
	dir, err := p.instanceDir(inst.Name)
	if err != nil || inst.RootFSMove != "" || absentPath(filepath.Join(dir, "disk-migration.json")) != nil {
		blockers = append(blockers, "disk_move_pending")
	}
	if err := p.coldDiskFence(ctx, inst, true); err != nil {
		blockers = append(blockers, "cold_state_not_clear")
	}
	if !inst.RootFSBinding.Valid() || coldDiskRootFSPresent(inst) != nil ||
		!inst.RootFSBinding.Managed() && (err != nil || inst.RootFSPath != filepath.Join(dir, "disk", "rootfs.img") ||
			validateDiskLayout(ctx, dir) != nil || checkImageSize(inst.RootFSPath, inst.RootFSSizeBytes) != nil) {
		blockers = append(blockers, "root_unavailable")
	}
	volumes, err := p.ListVolumes(inst.Name)
	if err != nil {
		return nil, append(blockers, "volume_inventory_unavailable")
	}
	if _, err := attachedVolumeIDs(volumes); err != nil {
		blockers = append(blockers, "too_many_attached_volumes")
	}
	disks := append([]VolumeInfo{rootVolume(inst, inst.RootFSBinding)}, volumes...)
	blocks := make(map[string]vmrunner.BlockVolume)
	for _, v := range disks {
		if v.BackupPolicy == "exclude" {
			blockers = append(blockers, "backup_excluded:"+v.ID)
		}
		if v.Block.Device != "" {
			blockers = append(blockers, "raw_device:"+v.ID)
		} else if v.Block.Storage != "" {
			blocks[v.ID] = v.Block
		}
	}
	// Even an image-only VM can still have a runtime or orphaned claims.
	if !live && len(blockers) == 0 {
		runner, ok := p.vmRunner.(interface {
			VerifyHASource(context.Context, string, map[string]vmrunner.BlockVolume, *vmrunner.StartResultRequest) error
		})
		var last *vmrunner.StartResultRequest
		if inst.StartRequestID != "" || inst.StartBootID != "" {
			last = &vmrunner.StartResultRequest{Name: inst.Name, InstanceID: inst.ID, RequestID: inst.StartRequestID, HostBootID: inst.StartBootID}
		}
		if !ok || runner.VerifyHASource(ctx, inst.Name, blocks, last) != nil {
			blockers = append(blockers, "source_unverified")
		}
	}
	return disks, blockers
}

// The service binds the ordered disk set separately. Keep this allowlist
// independent of the local runtime, paths, claim tokens and restart timers.
type haConfig struct {
	Version       int            `json:"version"`
	ID            string         `json:"instance_id"`
	Name          string         `json:"name"`
	Owner         string         `json:"owner"`
	Image         string         `json:"image"`
	VCPUs         int64          `json:"vcpus"`
	MemoryMiB     int64          `json:"memory_mib"`
	RootBytes     int64          `json:"root_bytes"`
	GuestNetwork  string         `json:"guest_network"`
	MAC           string         `json:"mac"`
	CIDR          string         `json:"cidr"`
	Host          string         `json:"host"`
	Guest         string         `json:"guest"`
	Gateway       string         `json:"gateway"`
	TailnetNode   string         `json:"tailnet_node"`
	TailscaleName string         `json:"tailscale_name"`
	TailscaleIP   string         `json:"tailscale_ip"`
	BackupSeries  string         `json:"backup_series"`
	Policy        store.VMPolicy `json:"policy"`
	Boot          haBoot         `json:"boot"`
}

type haBoot struct {
	Kernel       string `json:"kernel_sha256"`
	Initrd       string `json:"initrd_sha256"`
	Settings     string `json:"settings_sha256"`
	BackupPolicy string `json:"backup_policy"`
}

func (p *Provisioner) haBoot(ctx context.Context, inst model.Instance) (haBoot, error) {
	var b haBoot
	policy, err := haBackupPolicy(offsite.StoresPath, inst.Name)
	if err != nil {
		return b, err
	}
	b.BackupPolicy = policy
	if err := p.ensureExternalPolicy(inst); err != nil {
		return b, err
	}
	if inst.GuestTailnet() && p.tsClient == nil {
		return b, errors.New("HA requires local tailnet credentials")
	}
	resolver, ok := p.vmRunner.(interface {
		ResolveBootArtifacts(context.Context, vmrunner.StartRequest) (vmrunner.BootFiles, error)
	})
	if !ok {
		return b, errors.New("HA requires runner boot-artifact resolution")
	}
	p.applyConfiguredBootArtifacts(&inst)
	files, err := resolver.ResolveBootArtifacts(ctx, vmrunner.StartRequest{Name: inst.Name, KernelPath: inst.KernelPath, InitrdPath: inst.InitrdPath})
	if err != nil {
		return b, err
	}
	if b.Kernel, err = diskDigest(ctx, files.KernelPath); err != nil {
		return b, err
	}
	if files.InitrdPath != "" {
		if b.Initrd, err = diskDigest(ctx, files.InitrdPath); err != nil {
			return b, err
		}
	}
	zen, deepseek := p.providerGatewayPorts(inst)
	settings := []any{kernelArgs(p.cfg.ExtraKernelArgs), p.cfg.VMDNSServers, zen, deepseek}
	if inst.GuestTailnet() {
		settings = append(settings, p.cfg.GuestTailscaleControlURL, p.cfg.GuestAuthTags)
	}
	data, err := json.Marshal(settings)
	if err != nil {
		return b, err
	}
	b.Settings = fmt.Sprintf("%x", sha256.Sum256(data))
	return b, nil
}

func (c haConfig) validate() error {
	if c.Version != 1 || !validName.MatchString(c.Name) || c.ID == "" || c.Image == "" || c.Owner == "" || c.BackupSeries == "" || c.RootBytes <= 0 || c.RootBytes%512 != 0 {
		return errors.New("invalid HA VM description")
	}
	if c.Policy.RestartDue != 0 || c.Policy.ShutdownSeconds < 0 || c.Policy.ShutdownSeconds > 300 ||
		c.Policy.Restart != "" && c.Policy.Restart != "always" && c.Policy.Restart != "on-failure" && c.Policy.Restart != "no" {
		return errors.New("invalid HA lifecycle policy")
	}
	if err := config.ValidateMachineShape(c.VCPUs, c.MemoryMiB); err != nil {
		return err
	}
	mac, err := net.ParseMAC(c.MAC)
	subnet, parseErr := netip.ParsePrefix(c.CIDR)
	if err != nil || len(mac) != 6 || parseErr != nil || !subnet.Addr().Is4() || subnet.Bits() != 30 || subnet != subnet.Masked() ||
		c.Gateway != subnet.Addr().Next().String() || c.Host != c.Gateway+"/30" || c.Guest != subnet.Addr().Next().Next().String()+"/30" ||
		!model.ValidGuestNetwork(c.GuestNetwork) || c.GuestNetwork == model.GuestNetworkTailnet && c.TailnetNode == "" {
		return errors.New("invalid or incomplete HA guest network identity")
	}
	return nil
}

// HAConfig checks the local configuration under the instance lock. Only a
// handoff needs a live archive, never a start or same-owner boot recovery.
func (p *Provisioner) HAConfig(ctx context.Context, inst model.Instance, handoff bool) ([]byte, error) {
	if inst.KindName() != model.KindVM || inst.NormalizedMemoryMode() != model.MemoryModeFixed || inst.MemoryPoolID != "" {
		return nil, errors.New("HA requires a fixed-memory VM without a local memory pool")
	}
	if integrations, err := p.store.ListInstanceIntegrations(ctx, inst.ID); err != nil {
		return nil, err
	} else if len(integrations) != 0 {
		return nil, errors.New("HA cannot transfer host-local integration bindings")
	}
	if enabled, err := p.store.WazuhOptIn(ctx, inst.ID); err != nil {
		return nil, err
	} else if enabled {
		return nil, errors.New("HA cannot transfer Wazuh enrollment")
	}
	policy, err := p.store.VMPolicy(ctx, inst.ID)
	if err != nil {
		return nil, err
	}
	policy.RestartDue = 0
	c := haConfig{Version: 1, ID: inst.ID, Name: inst.Name, Owner: inst.CreatedByUser, Image: inst.ImageName(),
		VCPUs: p.effectiveVCPUCount(inst), MemoryMiB: p.effectiveMemoryMiB(inst), RootBytes: inst.RootFSSizeBytes,
		GuestNetwork: inst.GuestNetwork, MAC: inst.GuestMAC, CIDR: inst.NetworkCIDR, Host: inst.HostAddr, Guest: inst.GuestAddr,
		Gateway: inst.GatewayAddr, TailnetNode: inst.TailnetNodeID, TailscaleName: inst.TailscaleName, TailscaleIP: inst.TailscaleIP,
		BackupSeries: inst.BackupSeries(), Policy: policy}
	if err := c.validate(); err != nil {
		return nil, err
	}
	if c.Boot, err = p.haBoot(ctx, inst); err != nil {
		return nil, err
	}
	if handoff {
		if err := verifyHABackupPolicy(ctx, inst.Name, c.Boot.BackupPolicy); err != nil {
			return nil, err
		}
	}
	return json.Marshal(c)
}

// CheckHAConfig resolves only target-local boot files, never paths supplied by a peer.
func (p *Provisioner) CheckHAConfig(ctx context.Context, data []byte) error {
	var c haTarget
	if err := p.checkHATarget(ctx, data, true, &c); err != nil || c.local == nil {
		return err
	}
	op, err := p.store.HAForName(ctx, c.Name)
	if err != nil || op.Target != p.cfg.Hostname || op.InstanceID != c.ID || op.Action != "enable" || op.Phase != "running" {
		return errors.New("HA target is not a reserved standby")
	}
	return nil
}

// HAStandbyDisks accepts only portable descriptors from the peer. The original
// local LV claims stay on this host, including those on detached volumes.
func (p *Provisioner) HAStandbyDisks(ctx context.Context, data []byte, q vmrunner.HARequest) ([]vmrunner.HADisk, error) {
	var c haTarget
	if err := p.checkHATarget(ctx, data, true, &c); err != nil {
		return nil, err
	}
	for _, d := range q.Disks {
		if d.Block != (vmrunner.BlockVolume{SizeBytes: d.Block.SizeBytes}) {
			return nil, errors.New("unexpected peer HA disk binding")
		}
	}
	if c.local == nil {
		return q.Disks, nil
	}
	op, err := p.store.HAForName(ctx, c.Name)
	var local haEnvelope
	if err != nil || op.Target != p.cfg.Hostname || op.InstanceID != c.ID ||
		!(op.Action == "disable" && op.Step == "retired" && op.Phase == "completed" || op.Action == "enable" && op.ID == q.OperationID) ||
		json.Unmarshal([]byte(op.Payload), &local) != nil || len(local.Request.Disks) != len(q.Disks) {
		return nil, errors.New("no matching retained HA standby")
	}
	inst := *c.local
	if !inst.RootFSBinding.Valid() || coldDiskRootFSPresent(inst) != nil || !inst.RootFSBinding.Managed() && checkImageSize(inst.RootFSPath, inst.RootFSSizeBytes) != nil {
		return nil, errors.New("retained HA root unavailable")
	}
	volumes, err := p.ListVolumes(c.Name)
	if err != nil || len(volumes)+1 != len(q.Disks) {
		return nil, errors.New("retained HA volumes changed")
	}
	for i, v := range append([]VolumeInfo{rootVolume(inst, inst.RootFSBinding)}, volumes...) {
		d, wire := local.Request.Disks[i], q.Disks[i]
		if d.ID != v.ID || d.Attached != (i == 0 || v.Attached) || d.Block.SizeBytes != v.SizeBytes ||
			d.ID != wire.ID || d.Attached != wire.Attached || d.Block.SizeBytes != wire.Block.SizeBytes ||
			d.Block.Token != v.Block.Token || d.Block.Storage != v.Block.Storage || v.Block.Device != "" {
			return nil, errors.New("retained HA disk binding changed")
		}
	}
	return local.Request.Disks, nil
}

type haTarget struct {
	haConfig
	image config.Image
	local *model.Instance
}

func (p *Provisioner) checkHATarget(ctx context.Context, data []byte, verifyStore bool, c *haTarget) error {
	if err := json.Unmarshal(data, &c.haConfig); err != nil {
		return err
	}
	canonical, err := json.Marshal(c.haConfig)
	if err != nil || !bytes.Equal(data, canonical) {
		return errors.New("noncanonical HA configuration")
	}
	if err := c.validate(); err != nil {
		return err
	}
	pool, err := netip.ParsePrefix(p.cfg.VMNetworkCIDR)
	if err != nil || pool.Bits() > 30 || !pool.Contains(netip.MustParseAddr(c.Gateway)) {
		return errors.New("HA guest subnet outside target VM network")
	}
	instances, err := p.store.ListInstances(ctx, false)
	if err != nil {
		return err
	}
	for _, local := range instances {
		if local.Name == c.Name && local.ID == c.ID {
			c.local = &local
			continue
		}
		if local.Name == c.Name || local.ID == c.ID || local.TapDevice == tapName(c.Name) || local.NetworkCIDR == c.CIDR || local.GuestMAC == c.MAC || c.TailnetNode != "" && local.TailnetNodeID == c.TailnetNode || local.BackupSeries() == c.BackupSeries {
			return errors.New("HA guest identity or network already in use")
		}
	}
	if err := p.ensureHostMemoryCapacity(ctx, c.Name, c.MemoryMiB); err != nil {
		return err
	}
	if c.local != nil {
		if c.local.State != model.StateStopped || c.local.FirecrackerPID != 0 || c.local.RootFSMove != "" || c.local.StopSaveState {
			return errors.New("HA standby is not stopped or has pending storage changes")
		}
		if err := p.ramStateFence(c.Name); err != nil {
			return err
		}
		current, err := p.HAConfig(ctx, *c.local, verifyStore)
		if err != nil {
			return err
		}
		if !bytes.Equal(current, data) {
			return errors.New("HA standby configuration changed")
		}
		return nil
	}
	c.image, err = p.cfg.ResolveImage(c.Image)
	if err != nil {
		return err
	}
	boot, err := p.haBoot(ctx, model.Instance{Name: c.Name, GuestNetwork: c.GuestNetwork, KernelPath: c.image.Kernel, InitrdPath: c.image.Initrd})
	if err != nil {
		return err
	}
	if boot != c.Boot {
		return errors.New("HA boot artifacts, settings or backup policy differ")
	}
	if verifyStore {
		return verifyHABackupPolicy(ctx, c.Name, boot.BackupPolicy)
	}
	return nil
}

func (p *Provisioner) localHA(ctx context.Context, inst model.Instance) (store.HAOperation, error) {
	op, _, err := p.localHABinding(ctx, inst, false)
	return op, err
}

// A live owner permits only observation and plain shutdown of that attempt.
// Its runtime may still be local even though an HA reservation fences disks.
func (p *Provisioner) localHABinding(ctx context.Context, inst model.Instance, existingRuntime bool) (store.HAOperation, *vmrunner.HALiveOwner, error) {
	op, err := p.store.HAForName(ctx, inst.Name)
	if errors.Is(err, sql.ErrNoRows) {
		return store.HAOperation{}, nil, nil
	}
	if err != nil {
		return op, nil, err
	}
	denied := fmt.Errorf("HA operation %s does not grant local ownership", op.ID)
	if op.InstanceID != inst.ID || op.Name != inst.Name || op.Source != p.cfg.Hostname || op.ResourceID == "" || op.Generation < 1 {
		return op, nil, denied
	}
	preCopy := op.Action == "precopy-enable" || op.Action == "precopy-disable"
	if !preCopy && op.Step == "owned" && op.Phase == "completed" {
		return op, nil, nil
	}
	if !existingRuntime {
		return op, nil, denied
	}
	var b struct {
		haEnvelope
		Live struct {
			Owner vmrunner.HALiveOwner `json:"owner"`
		} `json:"live_rejoin"`
	}
	if json.Unmarshal([]byte(op.Payload), &b) != nil {
		return op, nil, denied
	}
	if !preCopy {
		if op.Action == "rejoin" && op.LiveRejoin && (op.Phase == "running" || op.Phase == "recovery_required") &&
			(op.Step == "reserved" || op.Step == "isolated" || op.Step == "connecting") && matchesHALiveOwner(b.Live.Owner, inst) {
			return op, &b.Live.Owner, nil
		}
		return op, nil, denied
	}
	prep := b.Request.PreCopy
	copying := op.Step == "copying" || op.Step == "dirty" || op.Step == "prepared" || op.Step == "stopping"
	if prep == nil || (op.Phase != "pending" && op.Phase != "running" && op.Phase != "recovery_required") ||
		(!copying && op.Step != "preparing" && op.Step != "aborting") || !matchesHALiveOwner(prep.Owner, inst) {
		return op, nil, denied
	}
	if op.Action == "precopy-enable" {
		if prep.Previous != "" {
			return op, nil, denied
		}
		return store.HAOperation{}, &prep.Owner, nil
	}
	prev, err := p.store.HAOperation(ctx, prep.Previous)
	if err != nil || prev.Step != "owned" || prev.Phase != "completed" || prev.InstanceID != op.InstanceID || prev.Name != op.Name ||
		prev.Source != op.Source || prev.Target != op.Target || prev.Topology != op.Topology || prev.ResourceID != op.ResourceID || prev.Generation != op.Generation {
		return op, nil, errors.Join(denied, err)
	}
	return prev, &prep.Owner, nil
}

func matchesHALiveOwner(owner vmrunner.HALiveOwner, inst model.Instance) bool {
	if inst.KindName() != model.KindVM || inst.StopSaveState || owner.PID <= 1 || owner.Ticks == 0 || owner.RequestID == "" || owner.BootID == "" ||
		owner.RequestID != inst.StartRequestID || owner.BootID != inst.StartBootID {
		return false
	}
	switch inst.State {
	case model.StateReady:
		return inst.FirecrackerPID == owner.PID
	case model.StateStopping:
		return inst.FirecrackerPID == owner.PID || inst.FirecrackerPID == 0
	case model.StateStopped:
		return inst.FirecrackerPID == 0
	}
	return false
}

type haEnvelope struct {
	Config  json.RawMessage    `json:"config"`
	Request vmrunner.HARequest `json:"request"`
}

func (p *Provisioner) checkHAStart(ctx context.Context, inst model.Instance, op store.HAOperation) ([]string, error) {
	if op.Action == "enable" && op.RoundData != "" {
		var pending struct{ Activation json.RawMessage }
		if json.Unmarshal([]byte(op.RoundData), &pending) != nil || pending.Activation != nil {
			return nil, errors.New("HA standby activation incomplete; replay commit before starting")
		}
	}
	if p.cfg.HA == nil || op.Topology != p.cfg.HA.Digest() || inst.RootFSMove != "" || inst.StopSaveState {
		return nil, errors.New("HA configuration changed or pending storage change")
	}
	if err := p.ramStateFence(inst.Name); err != nil {
		return nil, err
	}
	var envelope haEnvelope
	if err := json.Unmarshal([]byte(op.Payload), &envelope); err != nil {
		return nil, err
	}
	current, err := p.HAConfig(ctx, inst, false)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(current, envelope.Config) {
		return nil, errors.New("HA configuration changed since enable")
	}
	// Use the committed attachment order, never the old volume directory.
	// The runner checks it against its independent durable device set.
	var ids []string
	for i, disk := range envelope.Request.Disks {
		if i > 0 && disk.Attached {
			ids = append(ids, disk.ID)
		}
	}
	return ids, nil
}
