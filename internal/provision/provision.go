package provision

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"log/slog"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
	"tailscale.com/client/local"
	"tailscale.com/client/tailscale/v2"

	"srv/internal/config"
	"srv/internal/format"
	"srv/internal/host"
	"srv/internal/model"
	"srv/internal/nethelper"
	"srv/internal/storage"
	"srv/internal/store"
	"srv/internal/version"
	"srv/internal/vmrunner"
)

const (
	hostMemoryReserveMiB = int64(512)
	hostDiskReserveBytes = storage.DiskRuntimeFloorBytes
	guestHaltTailBytes   = int64(64 << 10)
)

var (
	// ErrStartRejected marks completed validation with no new runtime start
	// submitted. Reconciliation, hydration and launch errors are not rejections.
	ErrStartRejected = errors.New("start rejected before runtime admission")
	// ErrCreateRejected marks a create refused by admission before any
	// instance directory, disk or record was allocated.
	ErrCreateRejected = errors.New("create rejected before allocation")
	errGuestNotReady  = errors.New("guest never joined the tailnet before timeout")
	errGuestExited    = errors.New("guest exited before joining the tailnet")
	errStartUncertain = errors.New("VM start outcome is unknown; resources retained")
	validName         = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
	signalProcess     = syscall.Kill

	listTailnetDevices = func(ctx context.Context, client *tailscale.Client) ([]tailscale.Device, error) {
		return client.Devices().List(ctx)
	}
	loopDevicesForPath = func(path string) (string, error) {
		output, err := exec.Command("losetup", "-j", path, "--output", "NAME", "--noheadings").CombinedOutput()
		if err != nil {
			return "", fmt.Errorf("list loop devices for %s: %w: %s", path, err, strings.TrimSpace(string(output)))
		}
		return strings.TrimSpace(string(output)), nil
	}
	removeTree       = storage.RemoveTree
	removePathAll    = func(path string) error { return storage.RemoveTree(context.Background(), path) }
	reflinkCloneFile = func(ctx context.Context, src, dest string) error {
		cmd := exec.CommandContext(ctx, "cp", "--reflink=always", src, dest)
		if output, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("reflink clone %s -> %s: %w: %s", src, dest, err, strings.TrimSpace(string(output)))
		}
		return nil
	}
)

type Provisioner struct {
	cfg                 config.Config
	log                 *slog.Logger
	store               *store.Store
	tsClient            *tailscale.Client
	localClient         tailnetLocalClient
	networkHelper       networkHelper
	vmRunner            vmRunner
	readHostMemoryBytes func() (int64, error)
	readFilesystemBytes func(path string) (int64, error)
	readFilesystemUsage func(path string) (host.FilesystemUsage, error)
	admissionMu         sync.Mutex
	payloadAdmission    storage.PayloadAdmission
	backendID           string
	closeGateways       func(context.Context, model.Instance) error
	monitoring          *monitoringWorker
}

type networkHelper interface {
	SetupInstanceNetwork(ctx context.Context, req nethelper.SetupRequest) error
	CleanupInstanceNetwork(ctx context.Context, req nethelper.CleanupRequest) error
}

type vmRunner interface {
	StartInstanceVM(ctx context.Context, req vmrunner.StartRequest) (vmrunner.StartResponse, error)
	StopInstanceVM(ctx context.Context, req vmrunner.StopRequest) error
	ReadInstanceMetrics(ctx context.Context, req vmrunner.MetricsRequest) (vmrunner.MetricsResponse, error)
	DeleteMemoryPool(ctx context.Context, req vmrunner.MemoryPoolRequest) error
	ResizeMemoryPool(ctx context.Context, req vmrunner.ResizeMemoryPoolRequest) error
}

type guestBootstrap = vmrunner.Bootstrap
type guestMetadata = vmrunner.Metadata

type tailnetDeviceSnapshot struct {
	DeviceID string
}

type CreateOptions struct {
	Storage         string
	Image           string
	Template        string
	Kind            string
	GuestNetwork    string
	VCPUCount       int64
	MemoryMiB       int64
	MemoryPoolName  string
	FixedMemory     bool
	RootFSSizeBytes int64
}

func New(cfg config.Config, logger *slog.Logger, st *store.Store) (*Provisioner, error) {
	p := &Provisioner{
		cfg:                 cfg,
		log:                 logger,
		store:               st,
		networkHelper:       nethelper.NewClient(cfg.NetHelperSocketPath),
		vmRunner:            vmrunner.NewClient(cfg.VMRunnerSocketPath),
		readHostMemoryBytes: host.DefaultReadHostMemoryBytes,
		readFilesystemUsage: host.DefaultReadFilesystemUsage,
	}
	if cfg.Tailnet != "" && cfg.TailscaleClientSecret != "" {
		client := &tailscale.Client{
			Tailnet:   cfg.Tailnet,
			UserAgent: "srv-control-plane",
			Auth: &tailscale.OAuth{
				ClientID:     firstNonEmpty(cfg.TailscaleClientID, "srv-control-plane"),
				ClientSecret: cfg.TailscaleClientSecret,
			},
		}
		if baseURL := strings.TrimRight(cfg.TailscaleAPIBaseURL, "/"); baseURL != "" {
			parsedBaseURL, err := url.Parse(baseURL)
			if err != nil {
				return nil, fmt.Errorf("parse tailscale api base url: %w", err)
			}
			client.BaseURL = parsedBaseURL
		}
		p.tsClient = client
	}
	return p, nil
}

// SetLocalClient must be called before serving lifecycle commands.
func (p *Provisioner) SetLocalClient(client *local.Client) {
	p.localClient = client
}

func (p *Provisioner) CreateMemoryPool(ctx context.Context, name string, actor model.Actor, sizeBytes int64) (model.MemoryPool, error) {
	if !validName.MatchString(name) {
		return model.MemoryPool{}, fmt.Errorf("invalid memory pool name %q", name)
	}
	if sizeBytes <= 0 {
		return model.MemoryPool{}, errors.New("memory pool size must be positive")
	}

	var pool model.MemoryPool
	err := func() error {
		p.admissionMu.Lock()
		defer p.admissionMu.Unlock()

		if err := p.ensureHostMemoryReservationCapacity(ctx, "", sizeBytes); err != nil {
			return err
		}

		now := time.Now().UTC()
		pool = model.MemoryPool{
			ID:            uuid.NewString(),
			Name:          name,
			ReservedBytes: sizeBytes,
			CreatedAt:     now,
			UpdatedAt:     now,
			CreatedByUser: actor.UserLogin,
			CreatedByNode: actor.NodeName,
		}
		return p.store.CreateMemoryPool(ctx, pool)
	}()
	if err != nil {
		return model.MemoryPool{}, err
	}
	return pool, nil
}

func (p *Provisioner) ResizeMemoryPool(ctx context.Context, name string, sizeBytes int64) (model.MemoryPool, error) {
	if sizeBytes <= 0 {
		return model.MemoryPool{}, errors.New("memory pool size must be positive")
	}
	p.admissionMu.Lock()
	defer p.admissionMu.Unlock()

	pool, err := p.store.GetMemoryPoolByName(ctx, name)
	if err != nil {
		return model.MemoryPool{}, err
	}
	if p.vmRunner == nil {
		return model.MemoryPool{}, errors.New("memory pool resize requires the VM runner")
	}
	op, err := p.store.PendingMemoryPoolResize(ctx, pool.ID)
	if err != nil {
		return model.MemoryPool{}, err
	}
	if op.RequestID != "" {
		if op.SizeBytes != sizeBytes {
			return model.MemoryPool{}, fmt.Errorf("memory pool resize pending; retry pool resize %s --size %dB", name, op.SizeBytes)
		}
		return p.finishMemoryPoolResize(ctx, pool, op)
	}
	previousSize := pool.ReservedBytes
	pool.ReservedBytes = sizeBytes
	running := false
	instances, err := p.store.ListInstances(ctx, false)
	if err != nil {
		return model.MemoryPool{}, err
	}
	for _, inst := range instances {
		if inst.MemoryPoolID != pool.ID {
			continue
		}
		if inst.State != model.StateReady && (inst.State != model.StateStopped || inst.FirecrackerPID != 0) {
			return model.MemoryPool{}, fmt.Errorf("memory pool %q member %q must be ready or stopped before resizing (state: %s)", name, inst.Name, inst.State)
		}
		running = running || inst.State == model.StateReady
		if err := p.migrationFence(ctx, inst.Name); err != nil {
			return model.MemoryPool{}, err
		}
		if err := ensureMemoryPoolSupportsGuestMemory(pool, p.effectiveMemoryMiB(inst)); err != nil {
			return model.MemoryPool{}, err
		}
	}
	if sizeBytes > previousSize {
		if err := p.ensureHostMemoryReservationCapacity(ctx, "", sizeBytes-previousSize); err != nil {
			return model.MemoryPool{}, err
		}
	}
	pool.ReservedBytes = max(previousSize, sizeBytes)
	if sizeBytes > previousSize {
		pool.UpdatedAt = time.Now().UTC()
	}
	op = store.MemoryPoolResize{RequestID: uuid.NewString(), SizeBytes: sizeBytes, Running: running}
	// Persist the fence and reserve growth atomically, before sending anything.
	if err := p.store.BeginMemoryPoolResize(ctx, pool, op); err != nil {
		return model.MemoryPool{}, err
	}
	return p.finishMemoryPoolResize(ctx, pool, op)
}

func (p *Provisioner) finishMemoryPoolResize(ctx context.Context, pool model.MemoryPool, op store.MemoryPoolResize) (model.MemoryPool, error) {
	err := p.vmRunner.ResizeMemoryPool(ctx, vmrunner.ResizeMemoryPoolRequest{RequestID: op.RequestID, Name: pool.Name, SizeBytes: op.SizeBytes, Running: op.Running})
	var rejected *vmrunner.MemoryPoolResizeRejected
	if err != nil && !errors.As(err, &rejected) {
		return model.MemoryPool{}, fmt.Errorf("pool resize pending, reservation retained; retry pool resize %s --size %dB: %w", pool.Name, op.SizeBytes, err)
	}
	if err == nil && pool.ReservedBytes != op.SizeBytes {
		pool.ReservedBytes = op.SizeBytes
		pool.UpdatedAt = time.Now().UTC()
	}
	// Only a durable runner outcome permits clearing the fence. A canceled DB
	// write leaves the same operation recoverable, including terminal rejection.
	if finishErr := p.store.FinishMemoryPoolResize(ctx, pool, op.RequestID); finishErr != nil {
		return model.MemoryPool{}, errors.Join(err, finishErr)
	}
	return pool, err
}

func (p *Provisioner) DeleteMemoryPool(ctx context.Context, name string) (model.MemoryPool, error) {
	var pool model.MemoryPool
	err := func() error {
		p.admissionMu.Lock()
		defer p.admissionMu.Unlock()

		current, found, err := p.store.FindMemoryPoolByName(ctx, name)
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("memory pool %q does not exist", name)
		}
		if err := p.store.CheckMemoryPoolResize(ctx, current.ID); err != nil {
			return err
		}
		members, err := p.store.CountMemoryPoolMembers(ctx, current.ID)
		if err != nil {
			return err
		}
		if members > 0 {
			return fmt.Errorf("memory pool %q still has %d member VM%s", name, members, pluralSuffix(members))
		}
		if p.vmRunner != nil {
			if err := p.vmRunner.DeleteMemoryPool(ctx, vmrunner.MemoryPoolRequest{Name: current.Name}); err != nil {
				return err
			}
		}
		if err := p.store.DeleteMemoryPool(ctx, current.ID); err != nil {
			return err
		}
		pool = current
		return nil
	}()
	if err != nil {
		return model.MemoryPool{}, err
	}
	return pool, nil
}

func (p *Provisioner) Create(ctx context.Context, name string, actor model.Actor, opts CreateOptions) (inst model.Instance, err error) {
	if !validName.MatchString(name) {
		return model.Instance{}, fmt.Errorf("invalid instance name %q", name)
	}
	if err := p.store.CheckHAFence(ctx, name); err != nil {
		return inst, err
	}
	if opts.Kind == "" {
		opts.Kind = model.KindVM
	}
	if opts.Kind != model.KindVM && opts.Kind != model.KindOrb {
		return model.Instance{}, errors.New("invalid instance kind")
	}
	if opts.Storage != "" && (opts.Kind != model.KindVM || !validName.MatchString(opts.Storage)) {
		return model.Instance{}, errors.New("storage requires a VM and a pool alias")
	}
	if !model.ValidGuestNetwork(opts.GuestNetwork) || (opts.GuestNetwork != model.GuestNetworkTailnet && opts.Kind != model.KindVM) {
		return model.Instance{}, errors.New("guest network must be tailnet, host or external-only on an ordinary VM")
	}
	imageName := opts.Image
	if imageName == "" {
		imageName = "arch"
	}
	image, err := p.cfg.ResolveImage(imageName)
	if err != nil {
		return model.Instance{}, err
	}
	var template templateManifest
	if opts.Template != "" {
		dir, manifest, err := p.readTemplate(opts.Template, actor)
		if err != nil {
			return model.Instance{}, err
		}
		if (model.Instance{Kind: manifest.Kind}).KindName() != opts.Kind {
			return model.Instance{}, errors.New("template workload kind does not match requested instance")
		}
		if manifest.Image != imageName {
			return model.Instance{}, fmt.Errorf("template image %q does not match requested image %q", manifest.Image, imageName)
		}
		template = manifest
		if manifest.Version == 3 {
			boot, err := templateBootFiles(ctx, dir, manifest)
			if err != nil {
				return model.Instance{}, err
			}
			image.Kernel, image.Initrd = boot.KernelPath, boot.InitrdPath
		}
		image.RootFS = templateDiskPath(dir, manifest)
	}
	baseRootFSSize, err := p.rootFSSize(image.RootFS)
	if err != nil {
		return model.Instance{}, err
	}
	resolved, needsResize, err := p.resolveCreateOptions(opts, baseRootFSSize)
	if err != nil {
		return model.Instance{}, err
	}
	if err := p.ensureCreatePrereqs(ctx, needsResize, image, model.Instance{Kind: opts.Kind, GuestNetwork: opts.GuestNetwork}); err != nil {
		return model.Instance{}, err
	}
	if err := p.checkRootPool(ctx, name, opts.Storage, resolved.RootFSSizeBytes); err != nil {
		return model.Instance{}, fmt.Errorf("%w: %w", ErrCreateRejected, err)
	}
	var pool model.MemoryPool
	err = func() error {
		p.admissionMu.Lock()
		defer p.admissionMu.Unlock()

		if resolved.MemoryPoolName != "" {
			resolvedPool, err := p.requireMemoryPoolByName(ctx, resolved.MemoryPoolName)
			if err != nil {
				return fmt.Errorf("%w: %w", ErrCreateRejected, err)
			}
			if err := ensureMemoryPoolSupportsGuestMemory(resolvedPool, resolved.MemoryMiB); err != nil {
				return fmt.Errorf("%w: %w", ErrCreateRejected, err)
			}
			pool = resolvedPool
		} else {
			if err := p.ensureHostMemoryCapacity(ctx, "", resolved.MemoryMiB); err != nil {
				return fmt.Errorf("%w: %w", ErrCreateRejected, err)
			}
		}
		if err := p.checkDiskBudget(rootStagingBytes(opts.Storage, baseRootFSSize, resolved.RootFSSizeBytes)); err != nil {
			return fmt.Errorf("%w: %w", ErrCreateRejected, err)
		}

		instanceDir, err := p.prepareInstanceDir(ctx, name)
		if err != nil {
			return err
		}
		if template.Version == 3 {
			bootDir, err := os.MkdirTemp(instanceDir, "upgrade-template-")
			if err == nil {
				for _, source := range []string{image.Kernel, image.Initrd} {
					if source != "" {
						err = cloneUpgradeFile(ctx, source, filepath.Join(bootDir, filepath.Base(source)), false)
						if err != nil {
							break
						}
					}
				}
			}
			if err == nil {
				var boot vmrunner.BootFiles
				boot, err = templateBootFiles(ctx, bootDir, template)
				image.Kernel, image.Initrd = boot.KernelPath, boot.InitrdPath
			}
			if err == nil {
				err = storage.SyncPath(bootDir)
			}
			if err == nil {
				err = storage.SyncPath(instanceDir)
			}
			if err != nil {
				_ = removePathAll(instanceDir)
				return err
			}
		}

		networkCIDR, hostAddr, guestAddr, gateway, err := p.allocateNetwork(ctx)
		if err != nil {
			_ = removePathAll(instanceDir)
			return err
		}

		now := time.Now().UTC()
		inst = model.Instance{
			ID:              uuid.NewString(),
			Kind:            opts.Kind,
			GuestNetwork:    opts.GuestNetwork,
			Name:            name,
			Image:           imageName,
			State:           model.StateProvisioning,
			CreatedAt:       now,
			UpdatedAt:       now,
			CreatedByUser:   actor.UserLogin,
			CreatedByNode:   actor.NodeName,
			VCPUCount:       resolved.VCPUCount,
			MemoryMiB:       resolved.MemoryMiB,
			MemoryMode:      model.MemoryModeFixed,
			RootFSSizeBytes: resolved.RootFSSizeBytes,
			RootFSPath:      filepath.Join(instanceDir, "disk", "rootfs.img"),
			KernelPath:      image.Kernel,
			InitrdPath:      image.Initrd,
			SocketPath:      filepath.Join(instanceDir, "firecracker.sock"),
			LogPath:         filepath.Join(instanceDir, "firecracker.log"),
			SerialLogPath:   filepath.Join(instanceDir, "serial.log"),
			TapDevice:       tapName(name),
			GuestMAC:        guestMAC(name),
			NetworkCIDR:     networkCIDR,
			HostAddr:        hostAddr,
			GuestAddr:       guestAddr,
			GatewayAddr:     gateway,
		}
		if pool.ID != "" {
			inst.MemoryMode = model.MemoryModePool
			inst.MemoryPoolID = pool.ID
		}

		if err := p.store.CreateInstance(ctx, inst); err != nil {
			_ = removePathAll(instanceDir)
			return err
		}
		return nil
	}()
	if err != nil {
		return model.Instance{}, err
	}
	p.recordEvent(inst.ID, "create", "instance record created", nil)

	cleanup := true
	defer func() {
		if cleanup && inst.FirecrackerPID == 0 && !errors.Is(err, errStartUncertain) {
			_ = p.cleanupNetworking(context.Background(), inst)
			_ = p.removeInstanceDir(inst.Name)
			inst.State = model.StateFailed
			inst.LastError = firstNonEmpty(inst.LastError, "provisioning failed")
			inst.UpdatedAt = time.Now().UTC()
			_ = p.store.UpdateInstance(context.Background(), inst)
		}
	}()

	if err := p.cloneInstanceDisk(ctx, image.RootFS, inst.RootFSPath, opts.Template != ""); err != nil {
		inst.LastError = err.Error()
		return inst, err
	}
	p.recordEvent(inst.ID, "storage", "rootfs cloned from base image", map[string]any{"dest": inst.RootFSPath})
	if needsResize {
		if err := p.growRootFS(inst.RootFSPath, inst.RootFSSizeBytes); err != nil {
			inst.LastError = err.Error()
			return inst, err
		}
		p.recordEvent(inst.ID, "storage", "rootfs expanded for instance", map[string]any{"size_bytes": inst.RootFSSizeBytes})
	}
	if err := p.ensureInstanceRuntimePermissions(inst); err != nil {
		inst.LastError = err.Error()
		return inst, err
	}
	if opts.Storage != "" && opts.Storage != "btrfs" {
		if err := p.store.MarkRootCreate(ctx, inst.ID); err != nil {
			return inst, err
		}
		inst.State = model.StateStopped
		if err := p.store.UpdateInstance(ctx, inst); err != nil {
			return inst, err
		}
		// A lost reply can leave either disk authoritative. Recovery now
		// belongs to disk move, never to the create directory rollback.
		cleanup = false
		inst, err = p.MoveRootFS(ctx, name, opts.Storage)
		if err != nil {
			return inst, err
		}
		// Stopping released the reservation. Use the same admission and
		// durable provisioning transition as an explicit recovery start.
		return p.Start(ctx, name)
	}
	return p.firstBoot(ctx, inst, pool, false)
}

func (p *Provisioner) firstBoot(ctx context.Context, initial model.Instance, pool model.MemoryPool, discardState bool) (inst model.Instance, err error) {
	inst = initial
	if err := p.setupNetworking(ctx, inst); err != nil {
		inst.LastError = err.Error()
		return inst, err
	}
	p.recordEvent(inst.ID, "network", "tap device and NAT configured", map[string]any{"tap": inst.TapDevice, "network": inst.NetworkCIDR})

	guestAuthTags := p.guestAuthTagsForUser(inst.CreatedByUser)
	var authKey string
	if inst.GuestTailnet() {
		var keyID string
		authKey, keyID, err = p.mintGuestAuthKey(ctx, guestAuthTags)
		if err != nil {
			inst.LastError = err.Error()
			return inst, err
		}
		defer func() {
			if err == nil || (inst.FirecrackerPID == 0 && !errors.Is(err, errStartUncertain)) {
				_ = p.deleteAuthKey(context.Background(), keyID)
			}
		}()
		if err := p.store.RecordEnrollmentKey(ctx, inst.ID, keyID); err != nil {
			return inst, fmt.Errorf("persist enrollment key identity: %w", err)
		}
	} else {
		guestAuthTags = nil
	}
	zenGatewayPort, deepseekGatewayPort := p.providerGatewayPorts(inst)

	bootstrap := guestBootstrap{
		Version:             1,
		Hostname:            inst.Name,
		TailscaleAuthKey:    authKey,
		TailscaleControlURL: p.cfg.GuestTailscaleControlURL,
		TailscaleTags:       guestAuthTags,
		GuestNetwork:        inst.GuestNetwork,
		ZenGatewayPort:      zenGatewayPort,
		DeepSeekGatewayPort: deepseekGatewayPort,
	}
	if inst.GuestNetwork != model.GuestNetworkTailnet {
		bootstrap.TailscaleControlURL = "" // Not even the coordination URL.
	}
	if err := p.writeMetadataFile(inst, bootstrap); err != nil {
		inst.LastError = err.Error()
		return inst, err
	}
	p.recordEvent(inst.ID, "bootstrap", "guest bootstrap metadata written", map[string]any{"tailscale_tags": guestAuthTags})

	pid, err := p.startFirecracker(ctx, &inst, pool, bootstrap, discardState)
	if err != nil {
		inst.LastError = err.Error()
		return inst, err
	}
	inst.FirecrackerPID = pid
	inst.State = awaitingState(inst)
	inst.UpdatedAt = time.Now().UTC()
	if err := p.persistInstance(inst); err != nil {
		inst.LastError = err.Error()
		return inst, err
	}
	p.recordEvent(inst.ID, "firecracker", "microVM started", map[string]any{"pid": pid})

	if !inst.GuestTailnet() {
		return p.waitForHostOnlyReadiness(ctx, inst)
	}
	observed := inst
	device, tailscaleIP, err := p.waitForEnrollment(ctx, inst)
	if err != nil {
		inst.LastError = err.Error()
		inst.UpdatedAt = time.Now().UTC()
		err = errors.Join(err, p.persistInstance(inst))
		return inst, err
	}

	inst.State = model.StateReady
	inst.TailscaleName = firstNonEmpty(device.Hostname, device.Name, inst.Name)
	inst.TailnetNodeID = device.NodeID
	inst.TailscaleIP = tailscaleIP
	inst.LastError = ""
	inst.UpdatedAt = time.Now().UTC()
	if err := p.store.UpdateInstanceRuntime(ctx, observed, inst); err != nil {
		inst.LastError = err.Error()
		return inst, err
	}
	p.recordEvent(inst.ID, "tailnet", "guest joined the tailnet", map[string]any{"tailscale_name": inst.TailscaleName, "tailscale_ip": tailscaleIP})
	p.requestMonitoring(inst.Name)
	return inst, nil
}

func (p *Provisioner) RestoreInstances(ctx context.Context) error {
	instances, err := p.store.ListInstances(ctx, false)
	if err != nil {
		return err
	}
	for _, inst := range instances {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := p.RestoreInstance(ctx, inst.Name); err != nil {
			p.log.Error("restore instance after startup", "name", inst.Name, "state", inst.State, "err", err)
		}
	}
	return nil
}

// RestoreInstance reloads state after the caller acquires the instance lock.
func (p *Provisioner) RestoreInstance(ctx context.Context, name string) error {
	inst, err := p.store.GetInstance(ctx, name)
	if err != nil {
		return err
	}
	if op, live, err := p.localHABinding(ctx, inst, true); err != nil {
		return err
	} else if op.ResourceID != "" || live != nil {
		// Runtime observation only: never recover original disks or autostart.
		return p.resolveRuntime(ctx, &inst)
	}
	if inst.KindName() == model.KindVM && inst.State != model.StateDeleted {
		dir, err := p.instanceDir(name)
		if err != nil {
			return err
		}
		if err := cleanupBackupScratch(dir); err != nil {
			return err
		}
	}
	return p.restoreInstance(ctx, inst)
}

func (p *Provisioner) restoreInstance(ctx context.Context, inst model.Instance) error {
	if err := p.liveMigrationFence(ctx, inst); err != nil {
		// Even a preparing transfer must not resurrect a previous runtime.
		return err
	}
	if inst.KindName() == model.KindVM && inst.State == model.StateStopped && inst.FirecrackerPID == 0 {
		root, err := p.volumesDir(inst.Name)
		if err != nil {
			return err
		}
		if op, err := readBlockOperation(root, inst.Name); err != nil {
			return err
		} else if op != nil {
			if err := p.volumeFence(ctx, inst.Name); err != nil {
				return err
			}
			if _, err := p.recoverBlock(ctx, root, *op, vmrunner.BlockRequest{}); err != nil {
				return err
			}
		}
	}
	if pending, err := p.store.HasExecutingOrbCacheStop(ctx, inst.Name, inst.StartRequestID, inst.StartBootID); err != nil || pending {
		return err
	}
	shouldAutoStart := shouldAutoStartAfterStartup(inst)
	policy, err := p.store.VMPolicy(ctx, inst.ID)
	if err != nil {
		return err
	}
	if policy.Restart == "no" {
		shouldAutoStart = false
	}
	wasActive := inst.State == model.StateReady || inst.State == model.StateAwaitingGuest || inst.State == model.StateAwaitingTailnet
	if err := p.resolveRuntime(ctx, &inst); err != nil {
		return err
	}
	if inst.State == model.StateStopping || inst.State == model.StateDeleting {
		return nil // Reconciliation resumes shutdown intent without auto-starting.
	}
	if inst.FirecrackerPID > 0 && processExists(inst.FirecrackerPID) && !serialLogShowsGuestHalted(inst.SerialLogPath) {
		if inst.ExternalOnly() {
			// The running guest keeps its old rules across a service restart;
			// bring them in line with the current configuration.
			return p.reapplyExternalNetwork(ctx, inst)
		}
		return nil
	}
	if wasActive && inst.State == model.StateStopped && (policy.Restart == "always" || policy.Restart == "on-failure") {
		// A same-boot exit belongs to the normal retry path, including its
		// persisted deadline. After a host reboot, recover even a drained VM.
		boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
		if err != nil {
			return err
		}
		if inst.StartBootID == strings.TrimSpace(string(boot)) {
			_, err := p.ReconcileInstance(ctx, inst.Name)
			return err
		}
	}
	if inst.FirecrackerPID != 0 {
		var err error
		inst, err = p.Stop(ctx, inst.Name)
		if err != nil {
			return fmt.Errorf("stop stale runtime before restore: %w", err)
		}
	}
	if !shouldAutoStart {
		return nil
	}
	if inst.GuestTailnet() && !hasTailnetIdentity(inst) {
		p.recordEvent(inst.ID, "startup", "instance was left offline after control-plane startup because it never completed initial tailnet bootstrap", nil)
		return nil
	}
	p.recordEvent(inst.ID, "startup", "restarting instance automatically after control-plane startup", nil)
	if _, err := p.Start(ctx, inst.Name); err != nil {
		p.recordEvent(inst.ID, "startup", "automatic restart after control-plane startup failed", map[string]any{"error": err.Error()})
		return err
	}
	return nil
}

func (p *Provisioner) ReconcileInstanceRuntime(ctx context.Context, name string) (model.Instance, error) {
	inst, err := p.store.GetInstance(ctx, name)
	if err != nil {
		return model.Instance{}, err
	}
	_, err = p.reconcileRuntime(ctx, inst)
	if err != nil {
		return inst, err
	}
	return p.store.GetInstance(ctx, name)
}

// ReconcileInstance resumes durable intent, including opt-in restart policies.
// The caller must hold the same instance lock as interactive lifecycle commands.
func (p *Provisioner) ReconcileInstance(ctx context.Context, name string) (model.Instance, error) {
	inst, offload, err := p.ReconcileInstanceForSweep(ctx, name)
	if offload {
		p.OffloadAfterStop(ctx, name)
	}
	return inst, err
}

// ReconcileInstanceForSweep leaves a confirmed stop's transfer to the caller,
// which must keep the instance lock but use a separate transfer deadline.
func (p *Provisioner) ReconcileInstanceForSweep(ctx context.Context, name string) (model.Instance, bool, error) {
	inst, err := p.store.GetInstance(ctx, name)
	if err != nil {
		return inst, false, err
	}
	if op, live, err := p.localHABinding(ctx, inst, true); err != nil {
		return inst, false, err
	} else if op.ResourceID != "" || live != nil {
		inst, err = p.ReconcileInstanceRuntime(ctx, name)
		return inst, false, err
	}
	if inst.State == model.StateDeleting {
		inst, err = p.Delete(ctx, name)
		return inst, false, err
	}
	// Only the original bound request may resume a cache stop. A plain stop
	// here could force-kill before the cache RPC even reached the runner.
	if stop, pending, err := p.store.ExecutingOrbCacheStop(ctx, inst.Name, inst.StartRequestID, inst.StartBootID); err != nil || pending {
		if err != nil {
			return inst, false, err
		}
		return p.finishExitedCacheStop(ctx, inst, stop)
	}
	inst, err = p.reconcileInstancePolicy(ctx, name)
	return inst, false, err
}

func (p *Provisioner) reconcileInstancePolicy(ctx context.Context, name string) (model.Instance, error) {
	inst, err := p.ReconcileInstanceRuntime(ctx, name)
	if err != nil {
		return inst, err
	}
	switch inst.State {
	case model.StateStopping:
		// A failed RPC may mean either a rejected save or a lost response.
		// Only an explicit stop may replace the strict save with a shutdown.
		return p.StopWithOptions(ctx, name, StopOptions{SaveState: inst.StopRetryIntent() == model.StopStrictSave, reconciling: true})
	case model.StateStopped:
		if inst.KindName() != model.KindVM {
			return inst, nil
		}
		start, err := p.store.BeginRestart(ctx, inst.ID, time.Now())
		if err != nil || !start {
			return inst, err
		}
		started, err := p.Start(ctx, name)
		if started.FirecrackerPID > 0 {
			p.recordEvent(inst.ID, "auto-restart", "restarted VM after unexpected exit", nil)
		} else if err != nil {
			p.recordEvent(inst.ID, "restart-failed", "automatic VM restart failed", map[string]any{"error": err.Error()})
		}
		return started, err
	case model.StateAwaitingTailnet:
		_, err = p.reconcileLateTailnetJoin(ctx, &inst)
	case model.StateAwaitingGuest:
		return p.waitForHostOnlyReadiness(ctx, inst)
	}
	return inst, err
}

// A cache stop fails if its guest outlives the runner's wait, and only the
// original request may finish it. Once the runner reports the VM absent, finish
// that request here, so the Orb releases its memory reservation without
// waiting for the provider to touch this Orb again.
func (p *Provisioner) finishExitedCacheStop(ctx context.Context, inst model.Instance, stop store.LifecycleRequest) (model.Instance, bool, error) {
	result, err := p.startResult(ctx, inst)
	if err != nil || result.Outcome != vmrunner.StartAbsent {
		return inst, false, err
	}
	offload := p.cfg.ColdStorageAfterStop && p.cfg.ColdStorageHost != ""
	opts := StopOptions{CacheState: !offload, CacheStopID: stop.ID}
	// The runtime is absent. Only verify its bound receipt, using the sweep
	// deadline rather than starting another full shutdown wait.
	if err := p.sendStop(ctx, inst, opts); err != nil {
		return inst, false, err
	}
	if inst.State != model.StateStopped || inst.FirecrackerPID != 0 {
		inst, err = p.finishStoppedInstance(ctx, inst)
		if err != nil {
			return inst, false, err
		}
	}
	finishCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if ok, err := p.store.FinishLifecycleRequest(finishCtx, stop.ID, stop.Actor, 0); err != nil || !ok {
		return inst, false, errors.Join(errors.New("finish interrupted cache stop receipt"), err)
	}
	return inst, offload, nil
}

func (p *Provisioner) OffloadAfterStop(ctx context.Context, name string) {
	if _, err := p.ColdDisk(ctx, name, "offload"); err != nil {
		p.log.Warn("cold disk offload after stop failed; stop succeeded", "name", name, "err", err)
	}
}

func (p *Provisioner) ReconcileInstancesRuntime(ctx context.Context) error {
	instances, err := p.store.ListInstances(ctx, false)
	if err != nil {
		return err
	}
	for _, inst := range instances {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if _, err := p.reconcileRuntime(ctx, inst); err != nil {
			p.log.Warn("reconcile instance runtime", "name", inst.Name, "state", inst.State, "err", err)
		}
	}
	return nil
}

func (p *Provisioner) reconcileRuntime(ctx context.Context, inst model.Instance) (bool, error) {
	if err := p.store.CheckCleanupFence(ctx, inst.ID); err != nil {
		return false, err
	}
	if pending, err := p.store.HasExecutingOrbCacheStop(ctx, inst.Name, inst.StartRequestID, inst.StartBootID); err != nil || pending {
		return false, err
	}
	if inst.StartRequestID != "" {
		if err := p.resolveRuntime(ctx, &inst); err != nil {
			return false, err
		}
	}
	if inst.State == model.StateStopping || inst.State == model.StateStopped || inst.State == model.StateDeleted || inst.State == model.StateDeleting || inst.State == model.StateFailed {
		return false, nil
	}
	if inst.FirecrackerPID <= 0 {
		return false, nil
	}

	runtimeExited := !processExists(inst.FirecrackerPID)
	guestHalted := false
	if !runtimeExited {
		guestHalted = serialLogShowsGuestHalted(inst.SerialLogPath)
	}
	if !runtimeExited && !guestHalted {
		return false, nil
	}
	if inst.StartRequestID != "" && runtimeExited {
		// The process can exit just after resolution. Let the runner confirm
		// absence and clean its owned runtime before releasing the network.
		if err := p.resolveRuntime(ctx, &inst); err != nil {
			return false, err
		}
		return inst.FirecrackerPID == 0, nil
	}

	if runtimeExited {
		p.recordEvent(inst.ID, "runtime", "firecracker process exited outside srv stop", map[string]any{"pid": inst.FirecrackerPID})
	} else {
		p.recordEvent(inst.ID, "runtime", "guest halted; stopping firecracker runtime", map[string]any{"pid": inst.FirecrackerPID})
	}
	if err := p.queueRestart(ctx, inst, guestHalted || serialLogShowsGuestHalted(inst.SerialLogPath)); err != nil {
		return false, err
	}
	// Stop persists cleanup intent first and retains it on either helper failure.
	_, err := p.StopWithOptions(ctx, inst.Name, StopOptions{reconciling: true})
	return err == nil, err
}

func (p *Provisioner) Stop(ctx context.Context, name string) (model.Instance, error) {
	return p.StopWithOptions(ctx, name, StopOptions{})
}

// SaveState must save RAM or fail. CacheState saves RAM only if the runner's
// RAM cache admits it, and otherwise stops the instance normally.
type StopOptions struct {
	SaveState, CacheState bool
	// ForRestart requires start authority before stopping a running guest.
	ForRestart     bool
	reconciling    bool
	migrationToken string
	liveOwner      *vmrunner.HALiveOwner
	// CacheStopID binds the stop to this exact managed start attempt.
	CacheStopID string
}

func (p *Provisioner) StopWithOptions(ctx context.Context, name string, opts StopOptions) (model.Instance, error) {
	inst, err := p.store.GetInstance(ctx, name)
	if err != nil {
		return model.Instance{}, err
	}
	if op, live, err := p.localHABinding(ctx, inst, opts == (StopOptions{})); err != nil {
		return inst, err
	} else if op.ResourceID != "" && (opts.SaveState || opts.CacheState || opts.CacheStopID != "") {
		return inst, errors.New("HA forbids RAM snapshots and cache stops")
	} else {
		opts.liveOwner = live
	}
	return p.stopInstance(ctx, inst, opts)
}

func (p *Provisioner) stopInstance(ctx context.Context, inst model.Instance, opts StopOptions) (model.Instance, error) {
	name := inst.Name
	if inst.State == model.StateDeleting {
		return inst, fmt.Errorf("instance %q is being deleted; stop cannot cancel deletion", name)
	}
	if inst.State == model.StateDeleted {
		return inst, fmt.Errorf("instance %q is already deleted", name)
	}
	// Neither a sweep nor a repeated stop may submit another shutdown while
	// migration recovery is resolving the original runner receipt.
	m, err := p.store.GetMigration(ctx, inst.ID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return inst, err
	}
	if m.Phase == "returning" || m.Phase == "stopping" && (inst.State != model.StateReady || opts.migrationToken == "" || opts.migrationToken != m.Token) {
		return inst, fmt.Errorf("instance %q is fenced by migration (%s)", name, m.Phase)
	}
	if opts.CacheStopID == "" {
		pending, err := p.store.HasExecutingOrbCacheStop(ctx, inst.Name, inst.StartRequestID, inst.StartBootID)
		if err != nil {
			return inst, err
		}
		if pending {
			return inst, errors.New("resume the original cache stop before issuing another stop")
		}
	}
	strict := model.RequestedStop(opts.SaveState, opts.CacheState) == model.StopStrictSave
	if strict && inst.State == model.StateStopped && inst.FirecrackerPID == 0 {
		return inst, fmt.Errorf("instance %q is already stopped", name)
	}
	// Reject unsupported strict saves before recording any stop intent.
	if strict && inst.KindName() == model.KindVM {
		if inst.RootFSMove != "" {
			return inst, rootPending(inst)
		}
		volumes, err := p.ListVolumes(name)
		if err != nil {
			return inst, err
		}
		for _, v := range volumes {
			if v.Attached && v.Block.Device != "" {
				return inst, fmt.Errorf("stop --save-state is not supported with attached block volume %q", v.ID)
			}
		}
	}
	if !opts.reconciling && inst.KindName() == model.KindVM {
		cancelled, err := p.store.CancelRestart(ctx, inst.ID)
		if err != nil {
			return inst, err
		}
		if cancelled && inst.State == model.StateStopped && inst.FirecrackerPID == 0 {
			p.recordEvent(inst.ID, "stop", "pending automatic restart cancelled", nil)
			return inst, nil
		}
	}
	if inst.State == model.StateStopped && inst.FirecrackerPID == 0 {
		if opts.CacheStopID != "" {
			// The instance write may have preceded the lifecycle receipt write.
			// Still require runner proof of this stop, not just a stopped VM.
			return inst, p.stopFirecrackerWithState(ctx, inst, opts)
		}
		return inst, fmt.Errorf("instance %q is already stopped", name)
	}
	if strict && inst.GuestNetwork != model.GuestNetworkTailnet {
		// A RAM resume skips the guest bootstrap, so it can never report this
		// start attempt's boot nonce.
		return inst, fmt.Errorf("instance %q uses guest network %s; stop --save-state is not supported", name, inst.GuestNetwork)
	}
	if inst.GuestNetwork != model.GuestNetworkTailnet || inst.RootFSMove != "" {
		opts.CacheState = false
	}

	// Persist intent before calling the helper: a timed-out helper request may
	// still be shutting the guest down. Readiness must not override that intent.
	inst.State = model.StateStopping
	inst.StopSaveState = strict
	inst.LastError = "stop has not completed; retry stop if interrupted"
	if strict {
		inst.LastError = "stop --save-state has not completed; retry stop --save-state if interrupted"
	}
	inst.UpdatedAt = time.Now().UTC()
	if err := p.store.UpdateInstance(ctx, inst); err != nil {
		return inst, err
	}
	p.recordEvent(inst.ID, "stop", "stop requested", nil)
	if err := p.resolveRuntime(ctx, &inst); err != nil {
		return inst, err
	}
	if opts.liveOwner != nil {
		// Only the original owner may be stopped. A lost stop reply can
		// leave stopping persisted even after the runner confirms absence.
		if !matchesHALiveOwner(*opts.liveOwner, inst) {
			return inst, errors.New("HA live owner changed")
		}
		if inst.FirecrackerPID == 0 {
			return p.finishStoppedInstance(context.WithoutCancel(ctx), inst)
		}
	}
	if err := p.stopFirecrackerWithState(ctx, inst, opts); err != nil {
		return inst, err
	}
	return p.finishStoppedInstance(context.WithoutCancel(ctx), inst)
}

func (p *Provisioner) finishStoppedInstance(ctx context.Context, inst model.Instance) (model.Instance, error) {
	if err := p.cleanupNetworking(ctx, inst); err != nil {
		return inst, err
	}

	inst.State = model.StateStopped
	inst.StopSaveState = false
	inst.FirecrackerPID = 0
	inst.LastError = ""
	inst.UpdatedAt = time.Now().UTC()
	persistCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := p.store.UpdateInstance(persistCtx, inst); err != nil {
		return inst, err
	}
	p.recordEvent(inst.ID, "stop", "instance stopped", nil)
	return inst, nil
}

func (p *Provisioner) CheckRootFS(ctx context.Context, name string) (model.Instance, error) {
	if err := p.migrationFence(ctx, name); err != nil {
		return model.Instance{}, err
	}
	inst, err := p.store.GetInstance(ctx, name)
	if err != nil {
		return model.Instance{}, err
	}
	if inst.State == model.StateDeleted {
		return inst, fmt.Errorf("instance %q is deleted", name)
	}
	if inst.State != model.StateStopped {
		return inst, fmt.Errorf("instance %q must be stopped before fsck (current state: %s)", name, inst.State)
	}
	if inst.FirecrackerPID > 0 && processExists(inst.FirecrackerPID) {
		return inst, fmt.Errorf("instance %q must be stopped before fsck", name)
	}
	if err := p.diskMutationFence(ctx, inst); err != nil {
		return inst, err
	}
	if inst.RootFSBinding.Managed() {
		_, err := p.blockRequest(ctx, rootVolume(inst, inst.RootFSBinding).blockRequest(name, "check"))
		return inst, err
	}
	// The caller retains the lifecycle lock while hydration waits for payload.
	p.admissionMu.Lock()
	defer p.admissionMu.Unlock()
	if _, err := exec.LookPath("e2fsck"); err != nil {
		return inst, errors.New("fsck requires e2fsck on the host")
	}
	if err := runRootFSCheck(inst.RootFSPath, "check rootfs filesystem"); err != nil {
		return inst, err
	}
	p.recordEvent(inst.ID, "storage", "rootfs filesystem checked", nil)
	return inst, nil
}

func (p *Provisioner) Resize(ctx context.Context, name string, opts CreateOptions) (model.Instance, error) {
	if opts.FixedMemory && opts.MemoryPoolName != "" {
		return model.Instance{}, errors.New("--pool and --fixed-memory are mutually exclusive")
	}
	if err := p.migrationFence(ctx, name); err != nil {
		return model.Instance{}, err
	}
	var inst model.Instance
	err := func() error {
		p.admissionMu.Lock()
		defer p.admissionMu.Unlock()

		current, err := p.store.GetInstance(ctx, name)
		if err != nil {
			return err
		}
		inst = current
		if current.State == model.StateDeleted {
			return fmt.Errorf("instance %q is deleted", name)
		}
		if current.State != model.StateStopped {
			return fmt.Errorf("instance %q must be stopped before resize (current state: %s)", name, current.State)
		}
		if current.FirecrackerPID > 0 && processExists(current.FirecrackerPID) {
			return fmt.Errorf("instance %q must be stopped before resize", name)
		}

		resized := current
		if resized.FirecrackerPID > 0 {
			resized.FirecrackerPID = 0
		}
		if opts.VCPUCount > 0 {
			resized.VCPUCount = opts.VCPUCount
		}
		if opts.MemoryPoolName != "" {
			pool, err := p.requireMemoryPoolByName(ctx, opts.MemoryPoolName)
			if err != nil {
				return err
			}
			resized.MemoryMode = model.MemoryModePool
			resized.MemoryPoolID = pool.ID
		}
		if opts.FixedMemory {
			resized.MemoryMode = model.MemoryModeFixed
			resized.MemoryPoolID = ""
		}
		if opts.MemoryMiB > 0 {
			resized.MemoryMiB = opts.MemoryMiB
		}
		if err := validateMachineShape(p.effectiveVCPUCount(resized), p.effectiveMemoryMiB(resized)); err != nil {
			return err
		}
		if resized.UsesMemoryPool() && (opts.MemoryPoolName != "" || opts.MemoryMiB > 0) {
			pool, err := p.requireMemoryPoolForInstance(ctx, resized)
			if err != nil {
				return err
			}
			if err := ensureMemoryPoolSupportsGuestMemory(pool, p.effectiveMemoryMiB(resized)); err != nil {
				return err
			}
		}
		// Import/delete take payload before admission. Never wait for the
		// runner's payload lock while holding admission; lifecycle stays locked.
		p.admissionMu.Unlock()
		// Only the identical grow can resume a partially extended LV.
		fenced := current
		if current.RootFSBinding.Managed() && opts.RootFSSizeBytes > current.RootFSSizeBytes && current.RootFSMove == growIntent(opts.RootFSSizeBytes) {
			fenced.RootFSMove = ""
		}
		hydrateErr := p.diskMutationFence(ctx, fenced)
		if hydrateErr == nil && current.RootFSBinding.Managed() && opts.RootFSSizeBytes > 0 {
			hydrateErr = p.growRootLV(ctx, current, opts.RootFSSizeBytes)
			resized.RootFSSizeBytes = opts.RootFSSizeBytes
		}
		p.admissionMu.Lock()
		if hydrateErr != nil {
			return hydrateErr
		}
		// The pool may have been resized or deleted while admission was unlocked.
		// Check its ID, not its name: a recreated pool is a different pool.
		if resized.UsesMemoryPool() {
			pool, err := p.requireMemoryPoolForInstance(ctx, resized)
			if err != nil {
				return err
			}
			if err := ensureMemoryPoolSupportsGuestMemory(pool, p.effectiveMemoryMiB(resized)); err != nil {
				return err
			}
		}
		if opts.RootFSSizeBytes > 0 && !current.RootFSBinding.Managed() {
			currentFileSize, err := p.rootFSSize(resized.RootFSPath)
			if err != nil {
				return err
			}
			if opts.RootFSSizeBytes < currentFileSize {
				return fmt.Errorf("rootfs size %d bytes is smaller than the current image size %d bytes", opts.RootFSSizeBytes, currentFileSize)
			}
			needsFilesystemResize := opts.RootFSSizeBytes > currentFileSize || opts.RootFSSizeBytes > current.RootFSSizeBytes
			if needsFilesystemResize {
				if err := ensureRootFSResizeTools("resize with a larger rootfs"); err != nil {
					return err
				}
				if err := p.checkDiskBudget(0); err != nil {
					return err
				}
				if err := p.growRootFS(resized.RootFSPath, opts.RootFSSizeBytes); err != nil {
					return err
				}
				p.recordEvent(current.ID, "storage", "rootfs expanded for instance", map[string]any{"size_bytes": opts.RootFSSizeBytes})
			}
			resized.RootFSSizeBytes = opts.RootFSSizeBytes
		}

		resized.LastError = ""
		resized.UpdatedAt = time.Now().UTC()
		if err := p.store.UpdateInstance(ctx, resized); err != nil {
			return err
		}
		p.recordEvent(resized.ID, "resize", "instance config updated", map[string]any{
			"vcpus":             p.effectiveVCPUCount(resized),
			"memory_mib":        p.effectiveMemoryMiB(resized),
			"memory_pool_id":    resized.MemoryPoolID,
			"rootfs_size_bytes": resized.RootFSSizeBytes,
		})
		inst = resized
		return nil
	}()
	if err != nil {
		return inst, err
	}
	return inst, nil
}

func (p *Provisioner) Start(ctx context.Context, name string) (inst model.Instance, err error) {
	return p.StartWithOptions(ctx, name, StartOptions{})
}

type StartOptions struct {
	DiscardState  bool
	switchReceipt *store.HAOperation
	haCommitID    string
}

// StartHACommit is called only by the winner of the final journal transition.
func (p *Provisioner) StartHACommit(ctx context.Context, name, id string) (model.Instance, error) {
	return p.StartWithOptions(ctx, name, StartOptions{haCommitID: id})
}

func (p *Provisioner) StartWithOptions(ctx context.Context, name string, opts StartOptions) (inst model.Instance, err error) {
	return p.startWithOptions(ctx, name, opts, nil)
}

func (p *Provisioner) startWithOptions(ctx context.Context, name string, opts StartOptions, returning *model.PreCopy) (inst model.Instance, err error) {
	// A live copy never owns the guest. A new start invalidates its start
	// binding, while the stopped migration fence still forbids resurrection.
	inst, err = p.store.GetInstance(ctx, name)
	if err != nil {
		return inst, err
	}
	owner := func(inst model.Instance) (store.HAOperation, error) {
		if op := opts.switchReceipt; op != nil {
			return *op, p.requireHASwitch(ctx, *op, "starting", op.Source)
		}
		return p.localHA(ctx, inst)
	}
	ha, err := owner(inst)
	if err != nil {
		return inst, fmt.Errorf("%w: %w", ErrStartRejected, err)
	}
	bound := ha.ResourceID != ""
	if bound && (opts.DiscardState || returning != nil) {
		return inst, fmt.Errorf("%w: HA requires an explicit disk-only start", ErrStartRejected)
	}
	if err := p.startMigrationFence(ctx, inst, returning); err != nil {
		return inst, err
	}
	// Fence before reconciliation, hydration or recording a start attempt.
	root, err := p.volumesDir(name)
	if err != nil {
		return inst, err
	}
	if op, err := readBlockOperation(root, name); err != nil {
		return inst, err
	} else if op != nil {
		return inst, fmt.Errorf("%w: pending block operation %s %s", ErrStartRejected, op.Request.Action, op.Request.ID)
	}
	inst, err = p.ReconcileInstanceRuntime(ctx, name)
	if err != nil {
		return model.Instance{}, err
	}
	// A persisted stop may still need the old start identity to finish its receipt.
	if pending, err := p.store.HasExecutingOrbCacheStop(ctx, inst.Name, inst.StartRequestID, inst.StartBootID); err != nil {
		return inst, err
	} else if pending {
		return inst, fmt.Errorf("%w: resume the original cache stop before starting", ErrStartRejected)
	}
	p.applyConfiguredBootArtifacts(&inst)
	if !inst.GuestTailnet() && inst.State == model.StateAwaitingGuest && inst.FirecrackerPID > 0 && processExists(inst.FirecrackerPID) {
		return p.waitForHostOnlyReadiness(ctx, inst)
	}
	if inst.State == model.StateAwaitingTailnet && inst.FirecrackerPID > 0 && processExists(inst.FirecrackerPID) {
		reconciled, err := p.reconcileLateTailnetJoin(ctx, &inst)
		if err != nil {
			return inst, err
		}
		if reconciled {
			return inst, nil
		}
	}
	if inst.FirecrackerPID > 0 && processExists(inst.FirecrackerPID) {
		return inst, fmt.Errorf("instance %q is already running", name)
	}

	if returning == nil && !bound {
		if err := p.hydrateColdDisk(ctx, inst); err != nil {
			return inst, err
		}
	}
	var haVolumes []string
	var pool model.MemoryPool
	var firstBoot bool
	err = func() error {
		p.admissionMu.Lock()
		defer p.admissionMu.Unlock()

		current, err := p.store.GetInstance(ctx, name)
		if err != nil {
			return err
		}
		if err := p.startMigrationFence(ctx, current, returning); err != nil {
			return err
		}
		if _, err := p.reconcileRuntime(ctx, current); err != nil {
			return err
		}
		current, err = p.store.GetInstance(ctx, name)
		if err != nil {
			return err
		}
		p.applyConfiguredBootArtifacts(&current)
		inst = current
		if op, err := owner(current); err != nil || op != ha {
			return errors.Join(ErrStartRejected, errors.New("HA binding changed during start"), err)
		}
		if bound {
			haVolumes, err = p.checkHAStart(ctx, current, ha)
			if err != nil {
				return fmt.Errorf("%w: %w", ErrStartRejected, err)
			}
		}
		if current.State == model.StateProvisioning {
			return fmt.Errorf("instance %q is already starting", name)
		}
		if err := p.checkDiskBudget(0); err != nil {
			return fmt.Errorf("%w: %w", ErrStartRejected, err)
		}
		if !bound && !current.RootFSBinding.Managed() {
			if err := p.ensureDiskLayout(ctx, &current); err != nil {
				return err
			}
		}
		inst = current
		if err := p.checkStartPrereqs(current, bound); err != nil {
			return fmt.Errorf("%w: %w", ErrStartRejected, err)
		}
		if current.FirecrackerPID > 0 && processExists(current.FirecrackerPID) {
			return fmt.Errorf("instance %q is already running", name)
		}
		if !bound && current.KindName() == model.KindVM && current.State == model.StateStopped && current.FirecrackerPID == 0 &&
			current.StartRequestID == "" && current.StartBootID == "" && !hasTailnetIdentity(current) {
			firstBoot, err = p.store.PendingRootCreate(ctx, current.ID)
			if err != nil {
				return err
			}
			if firstBoot && current.GuestTailnet() && len(p.cfg.GuestAuthTags) == 0 {
				return fmt.Errorf("%w: first boot requires SRV_GUEST_AUTH_TAGS", ErrStartRejected)
			}
		}
		if current.UsesMemoryPool() {
			resolvedPool, err := p.requireMemoryPoolForInstance(ctx, current)
			if err != nil {
				return fmt.Errorf("%w: %w", ErrStartRejected, err)
			}
			if err := ensureMemoryPoolSupportsGuestMemory(resolvedPool, p.effectiveMemoryMiB(current)); err != nil {
				return fmt.Errorf("%w: %w", ErrStartRejected, err)
			}
			pool = resolvedPool
		} else {
			if err := p.ensureHostMemoryCapacity(ctx, current.Name, p.effectiveMemoryMiB(current)); err != nil {
				return fmt.Errorf("%w: %w", ErrStartRejected, err)
			}
		}

		current.State = model.StateProvisioning
		current.FirecrackerPID = 0
		current.LastError = ""
		current.UpdatedAt = time.Now().UTC()
		if err := p.store.UpdateInstance(ctx, current); err != nil {
			return err
		}
		inst = current
		return nil
	}()
	if err != nil {
		return inst, err
	}
	cleanup := true
	defer func() {
		if errors.Is(err, errStartUncertain) {
			cleanup = false
		}
		if cleanup {
			_ = p.cleanupNetworking(context.Background(), inst)
			inst.State = model.StateStopped
			inst.FirecrackerPID = 0
			inst.LastError = firstNonEmpty(inst.LastError, "start failed")
			inst.UpdatedAt = time.Now().UTC()
			_ = p.store.UpdateInstance(context.Background(), inst)
		}
	}()
	if inst.GuestNetwork != model.GuestNetworkTailnet && !opts.DiscardState {
		// Never resume saved RAM: readiness requires a fresh boot report.
		if err := p.ramStateFence(inst.Name); err != nil {
			return inst, fmt.Errorf("guests without a tailnet cannot resume saved RAM; start %s --discard-state cold-boots it: %w", inst.Name, err)
		}
	}
	var previousDevice tailnetDeviceSnapshot
	var hadPreviousDevice bool
	if inst.GuestTailnet() && !firstBoot {
		previousDevice, hadPreviousDevice, err = p.currentDeviceSnapshot(ctx, inst.Name)
		if err != nil {
			return inst, err
		}
		if inst.TailnetNodeID != "" {
			if hadPreviousDevice && previousDevice.DeviceID != inst.TailnetNodeID {
				return inst, errors.New("stored tailnet node identity changed")
			}
			previousDevice.DeviceID, hadPreviousDevice = inst.TailnetNodeID, true
		}
		if !hadPreviousDevice {
			return inst, errors.New("warm start requires an existing tailnet device identity")
		}
		inst.TailnetNodeID = previousDevice.DeviceID
	}
	if err := p.cleanupNetworking(context.Background(), inst); err != nil {
		return inst, fmt.Errorf("cleanup stale networking before start: %w", err)
	}
	if !bound {
		if err := p.ensureInstanceRuntimePermissions(inst); err != nil {
			return inst, err
		}
	}
	p.recordEvent(inst.ID, "start", "start requested", nil)
	if firstBoot {
		inst, err = p.firstBoot(ctx, inst, pool, opts.DiscardState)
		cleanup = inst.FirecrackerPID == 0
		return inst, err
	}

	if err := p.setupNetworking(ctx, inst); err != nil {
		inst.LastError = err.Error()
		return inst, err
	}
	p.recordEvent(inst.ID, "network", "tap device and NAT configured", map[string]any{"tap": inst.TapDevice, "network": inst.NetworkCIDR})
	zenGatewayPort, deepseekGatewayPort := p.providerGatewayPorts(inst)

	bootstrap := guestBootstrap{
		Version:             1,
		Hostname:            inst.Name,
		GuestNetwork:        inst.GuestNetwork,
		ZenGatewayPort:      zenGatewayPort,
		DeepSeekGatewayPort: deepseekGatewayPort,
	}
	if inst.GuestNetwork == model.GuestNetworkTailnet {
		bootstrap.TailscaleControlURL, bootstrap.TailscaleTags = p.cfg.GuestTailscaleControlURL, p.cfg.GuestAuthTags
	}
	requestID := uuid.NewString()
	if returning != nil {
		requestID = migrationReturnID(*returning)
	} else if opts.haCommitID != "" {
		requestID = uuid.NewSHA1(uuid.NameSpaceOID, []byte("ha-start:"+opts.haCommitID)).String()
	}
	pid, err := p.startFirecrackerWithID(ctx, &inst, pool, bootstrap, opts.DiscardState, requestID, ha, haVolumes)
	if err != nil {
		inst.LastError = err.Error()
		return inst, err
	}
	// Once booted, a caller disconnect or persistence failure must not tear down
	// a guest that may already be serving traffic. Readiness can be retried.
	cleanup = false
	inst.State = awaitingState(inst)
	inst.FirecrackerPID = pid
	inst.LastError = ""
	inst.UpdatedAt = time.Now().UTC()
	persistCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := p.store.UpdateInstance(persistCtx, inst); err != nil {
		inst.LastError = err.Error()
		return inst, err
	}
	p.recordEvent(inst.ID, "firecracker", "microVM started", map[string]any{"pid": pid})

	if !inst.GuestTailnet() {
		return p.waitForHostOnlyReadiness(ctx, inst)
	}
	observed := inst
	runtimeIdentity, err := p.instanceRuntimeIdentity(ctx, inst)
	var tailscaleName, tailscaleIP string
	if err == nil {
		tailscaleName, tailscaleIP, err = p.waitForTailnetJoinAfter(ctx, inst.Name, inst.FirecrackerPID, previousDevice, hadPreviousDevice)
	}
	if err == nil {
		currentRuntime, runtimeErr := p.instanceRuntimeIdentity(ctx, inst)
		if runtimeErr != nil || currentRuntime != runtimeIdentity {
			err = errors.Join(errors.New("guest runtime changed during readiness check"), runtimeErr)
		}
	}
	if err != nil {
		inst.LastError = err.Error()
		inst.UpdatedAt = time.Now().UTC()
		persistCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if persistErr := p.store.UpdateInstanceRuntime(persistCtx, observed, inst); persistErr != nil {
			return inst, errors.Join(err, persistErr)
		}
		p.recordEvent(inst.ID, "tailnet", "guest readiness incomplete after start; retry start to check the existing guest", map[string]any{"error": err.Error()})
		return inst, err
	}

	inst.State = model.StateReady
	inst.TailscaleName = tailscaleName
	if hadPreviousDevice {
		inst.TailnetNodeID = previousDevice.DeviceID
	}
	inst.TailscaleIP = tailscaleIP
	inst.LastError = ""
	inst.UpdatedAt = time.Now().UTC()
	if err := p.store.UpdateInstanceRuntime(ctx, observed, inst); err != nil {
		inst = observed
		inst.LastError = err.Error()
		return inst, err
	}
	p.recordEvent(inst.ID, "tailnet", "guest rejoined the tailnet", map[string]any{"tailscale_name": tailscaleName, "tailscale_ip": tailscaleIP})
	p.requestMonitoring(inst.Name)

	cleanup = false
	return inst, nil
}

func (p *Provisioner) reconcileLateTailnetJoin(ctx context.Context, inst *model.Instance) (bool, error) {
	if inst == nil || inst.State != model.StateAwaitingTailnet {
		return false, nil
	}
	ctx, cancel := context.WithTimeout(ctx, p.cfg.GuestReadyTimeout)
	defer cancel()
	runtime, err := p.instanceRuntimeIdentity(ctx, *inst)
	if err != nil {
		return false, err
	}
	device, ok, err := p.findDevice(ctx, inst.Name)
	if err != nil {
		return false, err
	}
	var ip string
	if !hasTailnetIdentity(*inst) {
		device, ip, err = p.waitForEnrollment(ctx, *inst)
		if err != nil {
			return false, err
		}
	} else if !ok {
		return false, errors.New("guest is not present in the tailnet; instance left intact")
	} else {
		if inst.TailnetNodeID != "" && inst.TailnetNodeID != device.NodeID {
			return false, errors.New("stored tailnet node identity changed")
		}
		ip, err = p.verifyLivePeer(ctx, device, inst.TailscaleIP)
		if err != nil {
			return false, err
		}
	}
	currentRuntime, err := p.instanceRuntimeIdentity(ctx, *inst)
	if err != nil || currentRuntime != runtime {
		return false, fmt.Errorf("guest runtime changed during readiness check: %w", errors.Join(err, errGuestNotReady))
	}
	tailnetName := firstNonEmpty(device.Hostname, device.Name, inst.Name)
	updated := *inst
	updated.State = model.StateReady
	updated.TailnetNodeID = device.NodeID
	updated.TailscaleName, updated.TailscaleIP = tailnetName, ip
	updated.LastError = ""
	updated.UpdatedAt = time.Now().UTC()
	if err := p.store.UpdateInstanceRuntime(ctx, *inst, updated); err != nil {
		return false, err
	}
	*inst, err = p.store.GetInstance(ctx, inst.Name)
	if err != nil {
		return false, err
	}
	p.recordEvent(inst.ID, "tailnet", "guest joined the tailnet after readiness timeout; state reconciled on demand", map[string]any{"tailscale_name": inst.TailscaleName, "tailscale_ip": inst.TailscaleIP})
	p.requestMonitoring(inst.Name)
	return true, nil
}

func (p *Provisioner) prepareInstanceDir(ctx context.Context, name string) (string, error) {
	instanceDir, existing, err := p.checkInstanceDirReusable(ctx, name)
	if err != nil {
		return "", err
	}
	if existing != nil {
		if existing.RootFSMove != "" || existing.State != model.StateDeleted && existing.RootFSBinding.Managed() {
			return "", errors.New("delete the managed rootfs before reusing this name")
		}
		if err := p.cleanupColdForRemoval(ctx, *existing); err != nil {
			return "", err
		}
		// Reuse removes the tombstone that authorizes deferred cold cleanup.
		token, err := p.store.PendingColdTransfer(ctx, existing.ID)
		if err != nil {
			return "", err
		}
		if token != "" {
			q := vmrunner.MigrationDiskRequest{Action: "cleanup", Name: name, InstanceID: existing.ID, Token: token}
			if _, err := p.migrationDiskRPC(ctx, q, nil, nil); err != nil {
				return "", fmt.Errorf("clean completed migration before reusing %s: %w", name, err)
			}
		}
		if err := cleanupInstanceTree(ctx, instanceDir); err != nil {
			return "", fmt.Errorf("remove instance directory %s: %w", instanceDir, err)
		}
		if err := p.store.DeleteInstance(ctx, name); err != nil {
			return "", err
		}
	}
	if err := os.Mkdir(instanceDir, 0o770); err != nil {
		if os.IsExist(err) {
			return "", fmt.Errorf("instance %q already exists on disk", name)
		}
		return "", fmt.Errorf("create instance directory: %w", err)
	}
	if err := os.Chmod(instanceDir, 0o770); err != nil {
		return "", fmt.Errorf("set instance directory permissions: %w", err)
	}
	return instanceDir, nil
}

// Cleanup must survive request cancellation without dropping the payload locks
// inherited by storage subprocesses. Bound each attempt, not the whole import.
func cleanupInstanceTree(ctx context.Context, path string) error {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	return removeTree(cleanupCtx, path)
}

// checkInstanceDirReusable removes no disk or row. Runtime reconciliation may
// still repair metadata/networking. Import uses this before disk admission,
// so an ordinary space denial cannot destroy a failed incarnation.
func (p *Provisioner) checkInstanceDirReusable(ctx context.Context, name string) (string, *model.Instance, error) {
	instanceDir, err := p.instanceDir(name)
	if err != nil {
		return "", nil, err
	}
	if err := storage.RequireBtrfs(p.cfg.InstancesDir()); err != nil {
		return "", nil, err
	}
	if existing, found, err := p.store.FindInstance(ctx, name); err != nil {
		return "", nil, err
	} else if found {
		// Only an explicitly deleted completed source may be replaced. A
		// failed incarnation is not permission to remove its durable fence.
		migration, err := p.store.GetMigration(ctx, existing.ID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", nil, err
		}
		if err == nil && migration.Phase != "aborted" && !(existing.State == model.StateDeleted && migration.Phase == "completed") {
			return "", nil, fmt.Errorf("instance %q is fenced by migration (%s)", name, migration.Phase)
		}
		switch existing.State {
		case model.StateFailed, model.StateDeleted:
			if err := p.CheckNoVolumes(name); err != nil {
				return "", nil, err
			}
			if existing.State != model.StateDeleted {
				if err := p.migrationFence(ctx, name); err != nil {
					return "", nil, err
				}
			}
			if err := p.resolveRuntime(ctx, &existing); err != nil {
				return "", nil, err
			}
			if existing.FirecrackerPID != 0 {
				return "", nil, errors.New("existing runtime must be stopped before reuse")
			}
			if err := p.coldDiskFence(ctx, existing, true); err != nil {
				return "", nil, err
			}
			return instanceDir, &existing, nil
		default:
			return "", nil, fmt.Errorf("instance %q already exists with state %s", name, existing.State)
		}
	}
	if _, err := os.Lstat(instanceDir); err == nil {
		return "", nil, fmt.Errorf("instance %q already exists on disk", name)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", nil, err
	}
	return instanceDir, nil, nil
}

func (p *Provisioner) ensureCreatePrereqs(ctx context.Context, needsResize bool, image config.Image, inst model.Instance) error {
	for _, path := range []string{image.Kernel, image.RootFS} {
		if path == "" {
			return errors.New("create requires kernel and rootfs paths (SRV_BASE_KERNEL/SRV_BASE_ROOTFS or SRV_IMAGES_FILE)")
		}
		if _, err := os.Stat(path); err != nil {
			return fmt.Errorf("required file %s: %w", path, err)
		}
	}
	if image.Initrd != "" {
		if _, err := os.Stat(image.Initrd); err != nil {
			return fmt.Errorf("required file %s: %w", image.Initrd, err)
		}
	}
	inUse, err := p.baseRootFSInUse(image.RootFS)
	if err != nil {
		return err
	}
	if inUse {
		return fmt.Errorf("base rootfs image %s is still attached to a loop device; wait for the image build or mount to finish before creating instances", image.RootFS)
	}
	if needsResize {
		if err := ensureRootFSResizeTools("create with a custom rootfs size"); err != nil {
			return err
		}
	}
	if inst.GuestTailnet() && p.tsClient == nil {
		return errors.New("create requires TS_TAILNET and TS_CLIENT_SECRET so the control plane can mint one-off guest auth keys")
	}
	if inst.GuestTailnet() && len(p.cfg.GuestAuthTags) == 0 {
		return errors.New("create requires SRV_GUEST_AUTH_TAGS so minted guest auth keys carry an allowed tag")
	}
	if err := p.ensureExternalPolicy(inst); err != nil {
		return err
	}
	if err := p.ensureRootFSReflinkSupport(ctx, image.RootFS); err != nil {
		return err
	}
	return nil
}

func (p *Provisioner) ensureRootFSReflinkSupport(ctx context.Context, rootfs string) error {
	probeParent := p.cfg.InstancesDir()
	if err := storage.RequireBtrfs(probeParent); err != nil {
		return err
	}
	probeDir, err := os.MkdirTemp(probeParent, ".srv-reflink-check-")
	if err != nil {
		return fmt.Errorf("create reflink probe dir in %s: %w", probeParent, err)
	}
	defer func() {
		_ = os.RemoveAll(probeDir)
	}()

	probePath := filepath.Join(probeDir, filepath.Base(rootfs))
	if err := reflinkCloneFile(ctx, rootfs, probePath); err != nil {
		return fmt.Errorf("base rootfs %s must be reflink-cloneable into data dir %s on the same reflink-capable filesystem: %w", rootfs, p.cfg.DataDirAbs(), err)
	}
	return nil
}

func (p *Provisioner) configuredKernelPath(inst model.Instance) string {
	return strings.TrimSpace(inst.KernelPath)
}

func (p *Provisioner) configuredInitrdPath(inst model.Instance) string {
	return strings.TrimSpace(inst.InitrdPath)
}

func (p *Provisioner) applyConfiguredBootArtifacts(inst *model.Instance) {
	if inst == nil {
		return
	}
	inst.KernelPath = p.configuredKernelPath(*inst)
	inst.InitrdPath = p.configuredInitrdPath(*inst)
}

func (p *Provisioner) ensureStartPrereqs(inst model.Instance) error {
	return p.checkStartPrereqs(inst, false)
}

func (p *Provisioner) checkStartPrereqs(inst model.Instance, ha bool) error {
	if err := p.upgradeFence(inst.Name); err != nil {
		return err
	}
	if inst.State == model.StateStopping {
		return fmt.Errorf("instance %q has an incomplete stop; retry stop before starting", inst.Name)
	}
	if inst.State == model.StateDeleted {
		return fmt.Errorf("instance %q is deleted", inst.Name)
	}
	if inst.State == model.StateDeleting {
		return fmt.Errorf("instance %q is being deleted", inst.Name)
	}
	if err := p.ensureExternalPolicy(inst); err != nil {
		return err
	}
	if inst.GuestTailnet() && p.tsClient == nil {
		return errors.New("start requires TS_TAILNET and TS_CLIENT_SECRET so the control plane can observe guest tailnet readiness")
	}
	files := []string{inst.KernelPath}
	if !ha && !inst.RootFSBinding.Managed() {
		files = append(files, inst.RootFSPath)
	}
	for _, path := range files {
		if path == "" {
			return fmt.Errorf("instance %q is missing required runtime paths", inst.Name)
		}
		if _, err := os.Stat(path); err != nil {
			return fmt.Errorf("required file %s: %w", path, err)
		}
	}
	if initrdPath := inst.InitrdPath; initrdPath != "" {
		if _, err := os.Stat(initrdPath); err != nil {
			return fmt.Errorf("required file %s: %w", initrdPath, err)
		}
	}
	return nil
}

func (p *Provisioner) baseRootFSInUse(rootfs string) (bool, error) {
	loops, err := loopDevicesForPath(rootfs)
	if err != nil {
		return false, err
	}
	return loops != "", nil
}

func (p *Provisioner) rootFSSize(path string) (int64, error) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, fmt.Errorf("stat rootfs %s: %w", path, err)
	}
	return info.Size(), nil
}

func (p *Provisioner) CapacitySummary(ctx context.Context) (host.CapacitySummary, error) {
	if p == nil || p.store == nil {
		return host.CapacitySummary{}, errors.New("provisioner is unavailable")
	}

	instances, err := p.store.ListInstances(ctx, false)
	if err != nil {
		return host.CapacitySummary{}, fmt.Errorf("list instances: %w", err)
	}
	pools, err := p.store.ListMemoryPools(ctx)
	if err != nil {
		return host.CapacitySummary{}, fmt.Errorf("list memory pools: %w", err)
	}

	stateCounts := make(map[string]int)
	var runningCount int
	var allocatedVCPUs int64
	for _, inst := range instances {
		stateCounts[inst.State]++
		if instanceHasActiveRuntime(inst) {
			runningCount++
			allocatedVCPUs += p.effectiveVCPUCount(inst)
		}
	}
	fixedReservedBytes, err := p.fixedReservedMemoryBytes(ctx, instances, "")
	if err != nil {
		return host.CapacitySummary{}, err
	}
	var poolReservedBytes int64
	for _, pool := range pools {
		poolReservedBytes += pool.ReservedBytes
	}
	allocatedMemoryBytes := fixedReservedBytes + poolReservedBytes
	memoryDetails := []host.CapacityDetail{
		{Label: "fixed", Value: format.BinarySize(fixedReservedBytes)},
		{Label: "pools", Value: fmt.Sprintf("%s across %d pool%s", format.BinarySize(poolReservedBytes), len(pools), pluralSuffix(len(pools)))},
	}

	readHostMemoryBytes := p.readHostMemoryBytes
	if readHostMemoryBytes == nil {
		readHostMemoryBytes = host.DefaultReadHostMemoryBytes
	}
	totalMemoryBytes, err := readHostMemoryBytes()
	if err != nil {
		return host.CapacitySummary{}, fmt.Errorf("read host memory status: %w", err)
	}
	memoryReserveBytes := hostMemoryReserveMiB * format.MiB
	memoryBudgetBytes := max(totalMemoryBytes-memoryReserveBytes, int64(0))

	statusFilesystemPath := p.cfg.InstancesDir()
	if _, statErr := os.Stat(statusFilesystemPath); errors.Is(statErr, os.ErrNotExist) {
		statusFilesystemPath = p.cfg.DataDirAbs()
	}
	filesystemUsage, _, err := p.filesystemUsage(statusFilesystemPath)
	if err != nil {
		return host.CapacitySummary{}, fmt.Errorf("read filesystem status for %s: %w", statusFilesystemPath, err)
	}
	totalDiskBytes := filesystemUsage.Total
	diskBudgetBytes := totalDiskBytes - storage.DiskRuntimeFloorBytes
	diskDetails := p.capacityStorageDetails(ctx, statusFilesystemPath)
	capacityFilesystem := &host.CapacityFilesystem{
		Used:      filesystemUsage.Used,
		Available: filesystemUsage.Available,
	}

	hostCPUs := int64(runtime.NumCPU())

	cpuInfo := host.ReadCPUInfo()
	cpuInfo.Load1m, cpuInfo.Load5m, cpuInfo.Load15m = host.ReadLoadAvg()

	return host.CapacitySummary{
		Version:  version.Version,
		Hostname: p.cfg.Hostname,
		OS:       host.ReadOSInfo(),
		CPU:      cpuInfo,
		Instances: host.CapacityInstances{
			Total:   len(instances),
			Running: runningCount,
			Stopped: stateCounts[model.StateStopped],
			Failed:  stateCounts[model.StateFailed],
			ByState: stateCounts,
		},
		Capacity: []host.CapacityResource{
			{
				Resource:  "cpu",
				Unit:      "vcpu",
				Allocated: allocatedVCPUs,
				Budget:    hostCPUs,
				Left:      hostCPUs - allocatedVCPUs,
				Total:     hostCPUs,
				Advisory:  true,
				Note:      "advisory only; overcommit allowed",
			},
			{
				Resource:      "memory",
				Unit:          "bytes",
				Allocated:     allocatedMemoryBytes,
				Budget:        memoryBudgetBytes,
				Left:          memoryBudgetBytes - allocatedMemoryBytes,
				Total:         totalMemoryBytes,
				Reserve:       memoryReserveBytes,
				FixedReserved: fixedReservedBytes,
				PoolReserved:  poolReservedBytes,
				PoolCount:     len(pools),
				Note:          fmt.Sprintf("%s total - %s host reserve", format.BinarySize(totalMemoryBytes), format.BinarySize(memoryReserveBytes)),
				Details:       memoryDetails,
			},
			{
				Resource:   "disk",
				Unit:       "bytes",
				Allocated:  filesystemUsage.Used,
				Budget:     diskBudgetBytes,
				Left:       filesystemUsage.Available - storage.DiskRuntimeFloorBytes,
				Total:      totalDiskBytes,
				Filesystem: capacityFilesystem,
				Reserve:    storage.DiskRuntimeFloorBytes,
				Note:       fmt.Sprintf("measured filesystem usage; %s runtime free-space floor; no virtual disk capacity promise", format.BinarySize(storage.DiskRuntimeFloorBytes)),
				Details:    diskDetails,
			},
		},
	}, nil
}

func (p *Provisioner) ensureHostMemoryCapacity(ctx context.Context, excludeName string, requestedMemoryMiB int64) error {
	return p.ensureHostMemoryReservationCapacity(ctx, excludeName, vmrunner.FixedMemoryLimitBytes(requestedMemoryMiB))
}

func (p *Provisioner) ensureHostMemoryReservationCapacity(ctx context.Context, excludeName string, requestedBytes int64) error {
	readHostMemoryBytes := p.readHostMemoryBytes
	if readHostMemoryBytes == nil {
		readHostMemoryBytes = host.DefaultReadHostMemoryBytes
	}
	totalBytes, err := readHostMemoryBytes()
	if err != nil {
		return fmt.Errorf("read host memory status: %w", err)
	}
	reservedBytes, err := p.totalReservedHostMemoryBytes(ctx, excludeName)
	if err != nil {
		return err
	}
	budgetBytes := max(totalBytes-hostMemoryReserveMiB*format.MiB, int64(0))
	if reservedBytes+requestedBytes > budgetBytes {
		return fmt.Errorf(
			"insufficient host memory reservation budget: reserving %s across fixed VMs and memory pools would exceed %s (%s total minus %s reserve)",
			format.BinarySize(reservedBytes+requestedBytes),
			format.BinarySize(budgetBytes),
			format.BinarySize(totalBytes),
			format.BinarySize(hostMemoryReserveMiB*format.MiB),
		)
	}
	return nil
}

// Charge the runtime floor plus physical staging, never lifetime virtual sizes.
func (p *Provisioner) checkDiskBudget(payload int64) error {
	filesystemUsage, _, err := p.filesystemUsage(p.cfg.InstancesDir())
	if err != nil {
		return fmt.Errorf("read filesystem status for %s: %w", p.cfg.InstancesDir(), err)
	}
	if err := storage.CheckAvailableSpace(filesystemUsage.Available, payload); err != nil {
		return fmt.Errorf("host disk capacity in %s: %w", p.cfg.InstancesDir(), err)
	}
	return nil
}

func (p *Provisioner) filesystemUsage(path string) (host.FilesystemUsage, bool, error) {
	if p.readFilesystemUsage != nil {
		usage, err := p.readFilesystemUsage(path)
		return usage, true, err
	}
	if p.readFilesystemBytes != nil {
		return host.FilesystemUsage{}, false, errors.New("filesystem measurement must include available bytes, not only total capacity")
	}
	usage, err := host.DefaultReadFilesystemUsage(path)
	return usage, true, err
}

func (p *Provisioner) fixedReservedMemoryBytes(ctx context.Context, instances []model.Instance, excludeName string) (int64, error) {
	switches, err := p.store.HASwitchMemoryMiB(ctx)
	if err != nil {
		return 0, fmt.Errorf("list HA switch memory reservations: %w", err)
	}
	var total int64
	for _, inst := range instances {
		if strings.EqualFold(inst.Name, excludeName) || !instanceReservesFixedHostMemory(inst) {
			continue
		}
		// Start publishes provisioning before the switch receipt leaves starting.
		delete(switches, inst.Name)
		total += vmrunner.FixedMemoryLimitBytes(p.effectiveMemoryMiB(inst))
	}
	for name, mib := range switches {
		if !strings.EqualFold(name, excludeName) {
			total += vmrunner.FixedMemoryLimitBytes(mib)
		}
	}
	return total, nil
}

func (p *Provisioner) totalReservedHostMemoryBytes(ctx context.Context, excludeName string) (int64, error) {
	instances, err := p.store.ListInstances(ctx, false)
	if err != nil {
		return 0, fmt.Errorf("list instances for memory capacity: %w", err)
	}
	fixedReservedBytes, err := p.fixedReservedMemoryBytes(ctx, instances, excludeName)
	if err != nil {
		return 0, err
	}
	pools, err := p.store.ListMemoryPools(ctx)
	if err != nil {
		return 0, fmt.Errorf("list memory pools for memory capacity: %w", err)
	}
	var poolReservedBytes int64
	for _, pool := range pools {
		poolReservedBytes += pool.ReservedBytes
	}
	return fixedReservedBytes + poolReservedBytes, nil
}

func instanceHasActiveRuntime(inst model.Instance) bool {
	if inst.FirecrackerPID > 0 {
		return processExists(inst.FirecrackerPID)
	}
	return inst.State == model.StateProvisioning
}

func instanceReservesFixedHostMemory(inst model.Instance) bool {
	if inst.NormalizedMemoryMode() != model.MemoryModeFixed {
		return false
	}
	if inst.State == model.StateStopping || inst.State == model.StateDeleting {
		return true
	}
	if inst.StartRequestID != "" && (inst.State == model.StateProvisioning || inst.State == model.StateAwaitingTailnet || inst.State == model.StateAwaitingGuest || inst.State == model.StateReady) {
		return true
	}
	return instanceHasActiveRuntime(inst)
}

func (p *Provisioner) resolveCreateOptions(opts CreateOptions, baseRootFSSize int64) (CreateOptions, bool, error) {
	if strings.TrimSpace(opts.MemoryPoolName) != "" && opts.MemoryMiB <= 0 {
		return CreateOptions{}, false, errors.New("pooled instances require an explicit guest-visible --ram")
	}
	resolved := CreateOptions{
		VCPUCount:       p.effectiveVCPUCount(model.Instance{VCPUCount: opts.VCPUCount}),
		MemoryMiB:       p.effectiveMemoryMiB(model.Instance{MemoryMiB: opts.MemoryMiB}),
		MemoryPoolName:  strings.TrimSpace(opts.MemoryPoolName),
		RootFSSizeBytes: opts.RootFSSizeBytes,
	}
	if resolved.RootFSSizeBytes == 0 {
		resolved.RootFSSizeBytes = baseRootFSSize
	}
	if err := validateMachineShape(resolved.VCPUCount, resolved.MemoryMiB); err != nil {
		return CreateOptions{}, false, err
	}
	if resolved.RootFSSizeBytes < baseRootFSSize {
		return CreateOptions{}, false, fmt.Errorf("rootfs size %d bytes is smaller than the base image size %d bytes", resolved.RootFSSizeBytes, baseRootFSSize)
	}
	return resolved, resolved.RootFSSizeBytes > baseRootFSSize, nil
}

func (p *Provisioner) cloneRootFS(ctx context.Context, source, dest string) error {
	if err := reflinkCloneFile(ctx, source, dest); err != nil {
		return fmt.Errorf("reflink rootfs clone: %w", err)
	}
	if err := os.Chmod(dest, 0o660); err != nil {
		return fmt.Errorf("set rootfs permissions: %w", err)
	}
	return nil
}

func (p *Provisioner) growRootFS(path string, sizeBytes int64) error {
	if err := runRootFSCheck(path, "check rootfs filesystem before resize"); err != nil {
		return err
	}
	if err := os.Truncate(path, sizeBytes); err != nil {
		return fmt.Errorf("expand rootfs image to %d bytes: %w", sizeBytes, err)
	}
	cmd := exec.Command("resize2fs", path)
	if output, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("resize rootfs filesystem: %w: %s", err, strings.TrimSpace(string(output)))
	}
	return nil
}

func ensureRootFSResizeTools(context string) error {
	if _, err := exec.LookPath("e2fsck"); err != nil {
		return fmt.Errorf("%s requires e2fsck on the host", context)
	}
	if _, err := exec.LookPath("resize2fs"); err != nil {
		return fmt.Errorf("%s requires resize2fs on the host", context)
	}
	return nil
}

func runRootFSCheck(path, label string) error {
	return runRootFSCheckContext(context.Background(), path, label)
}

func runRootFSCheckContext(ctx context.Context, path, label string) error {
	cmd := exec.CommandContext(ctx, "e2fsck", "-f", "-p", path)
	output, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err == nil {
		return nil
	}
	if exitErr, ok := err.(*exec.ExitError); ok && e2fsckExitCodeAllowsContinue(exitErr.ExitCode()) {
		return nil
	}
	return fmt.Errorf("%s: %w: %s", label, err, strings.TrimSpace(string(output)))
}

func e2fsckExitCodeAllowsContinue(code int) bool {
	// e2fsck uses bit flags. Bits 0 and 1 mean errors were corrected and/or a
	// reboot would be needed for a mounted root filesystem. This rootfs image is
	// offline during resize, so continuing is safe as long as no fatal or
	// uncorrected-error bits are set.
	return code&^3 == 0
}

func (p *Provisioner) ensureInstanceRuntimePermissions(inst model.Instance) error {
	if inst.RootFSBinding.Managed() {
		return nil
	}
	instanceDir := filepath.Dir(inst.RootFSPath)
	if err := os.Chmod(instanceDir, 0o770); err != nil {
		return fmt.Errorf("set instance directory permissions: %w", err)
	}
	if err := os.Chmod(inst.RootFSPath, 0o660); err != nil {
		return fmt.Errorf("set rootfs permissions: %w", err)
	}
	// The vm runner owns runtime log creation and may hand existing files to the
	// jailer identity on first boot, so leave log paths alone during restart.
	return nil
}

func (p *Provisioner) allocateNetwork(ctx context.Context) (networkCIDR, hostAddr, guestAddr, gateway string, err error) {
	used, err := p.store.UsedNetworks(ctx)
	if err != nil {
		return "", "", "", "", err
	}

	baseIP, baseNet, err := net.ParseCIDR(p.cfg.VMNetworkCIDR)
	if err != nil {
		return "", "", "", "", fmt.Errorf("parse vm network cidr: %w", err)
	}
	ones, bits := baseNet.Mask.Size()
	if bits != 32 || ones > 30 {
		return "", "", "", "", fmt.Errorf("vm network cidr %s must be an IPv4 prefix with room for /30 allocations", p.cfg.VMNetworkCIDR)
	}

	base := binary.BigEndian.Uint32(baseIP.To4())
	size := uint32(1) << (32 - ones)
	for offset := uint32(0); offset+4 <= size; offset += 4 {
		subnetIP := uint32ToIP(base + offset)
		subnet := (&net.IPNet{IP: subnetIP, Mask: net.CIDRMask(30, 32)}).String()
		if _, exists := used[subnet]; exists {
			continue
		}
		host := uint32ToIP(base + offset + 1)
		guest := uint32ToIP(base + offset + 2)
		return subnet, host.String() + "/30", guest.String() + "/30", host.String(), nil
	}
	return "", "", "", "", errors.New("no free /30 network blocks remain")
}

func (p *Provisioner) setupNetworking(ctx context.Context, inst model.Instance) error {
	if p.networkHelper == nil {
		return errors.New("network helper client is unavailable")
	}
	outbound, err := p.outboundInterface(ctx)
	if err != nil {
		return err
	}
	return p.networkHelper.SetupInstanceNetwork(ctx, p.networkSetupRequest(inst, outbound))
}

func (p *Provisioner) networkSetupRequest(inst model.Instance, outbound string) nethelper.SetupRequest {
	req := nethelper.SetupRequest{
		InstanceID:        inst.ID,
		TapDevice:         inst.TapDevice,
		HostAddr:          inst.HostAddr,
		NetworkCIDR:       inst.NetworkCIDR,
		OutboundInterface: outbound,
	}
	if inst.ExternalOnly() {
		req.GuestAddr = inst.GuestAddr
		req.ExternalUplinks = append([]string(nil), p.cfg.ExternalUplinks...)
		req.DenyCIDRs = append([]string{p.cfg.VMNetworkCIDR}, p.cfg.ExternalDenyCIDRs...)
	}
	return req
}

// ensureExternalPolicy refuses to activate an external-only guest without an
// approved uplink; the helper would otherwise have nothing to confine it to.
func (p *Provisioner) ensureExternalPolicy(inst model.Instance) error {
	if inst.ExternalOnly() && len(p.cfg.ExternalUplinks) == 0 {
		return errors.New("external-only guests require SRV_EXTERNAL_UPLINKS")
	}
	return nil
}

// VerifyExternalNetwork checks a running external-only guest's host policy.
// On failure the helper has already taken the guest's TAP down.
func (p *Provisioner) VerifyExternalNetwork(ctx context.Context, inst model.Instance) error {
	helper, ok := p.networkHelper.(interface {
		VerifyExternalNetwork(context.Context, nethelper.SetupRequest) error
	})
	if !ok {
		return errors.New("network helper cannot verify external-only policy")
	}
	outbound, err := p.outboundInterface(ctx)
	if err != nil {
		return err
	}
	return helper.VerifyExternalNetwork(ctx, p.networkSetupRequest(inst, outbound))
}

func (p *Provisioner) reapplyExternalNetwork(ctx context.Context, inst model.Instance) error {
	helper, ok := p.networkHelper.(interface {
		ReapplyExternalNetwork(context.Context, nethelper.SetupRequest) error
	})
	if !ok {
		return errors.New("network helper cannot reapply external-only policy")
	}
	if err := p.ensureExternalPolicy(inst); err != nil {
		return err
	}
	outbound, err := p.outboundInterface(ctx)
	if err != nil {
		return err
	}
	if err := helper.ReapplyExternalNetwork(ctx, p.networkSetupRequest(inst, outbound)); err != nil {
		return fmt.Errorf("reapply external-only policy: %w", err)
	}
	return nil
}

// External-only guests get no host-side credentialed gateways.
func (p *Provisioner) providerGatewayPorts(inst model.Instance) (zen, deepseek int) {
	if inst.ExternalOnly() {
		return 0, 0
	}
	if strings.TrimSpace(p.cfg.ZenAPIKey) != "" {
		zen = p.cfg.ZenGatewayPort
	}
	if strings.TrimSpace(p.cfg.DeepSeekAPIKey) != "" {
		deepseek = p.cfg.DeepSeekGatewayPort
	}
	return zen, deepseek
}

func (p *Provisioner) cleanupNetworking(ctx context.Context, inst model.Instance) error {
	if p.networkHelper == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	outbound, _ := p.outboundInterface(ctx)
	return p.networkHelper.CleanupInstanceNetwork(ctx, nethelper.CleanupRequest{
		InstanceID:        inst.ID,
		TapDevice:         inst.TapDevice,
		NetworkCIDR:       inst.NetworkCIDR,
		OutboundInterface: outbound,
	})
}

func (p *Provisioner) guestAuthTagsForUser(userLogin string) []string {
	userTag := p.cfg.GuestUserAuthTags[strings.ToLower(strings.TrimSpace(userLogin))]
	if userTag != "" {
		return []string{userTag}
	}
	return append([]string(nil), p.cfg.GuestAuthTags...)
}

func (p *Provisioner) mintGuestAuthKey(ctx context.Context, tags []string) (secret string, keyID string, err error) {
	caps := tailscale.KeyCapabilities{
		Devices: struct {
			Create struct {
				Reusable      bool     `json:"reusable"`
				Ephemeral     bool     `json:"ephemeral"`
				Tags          []string `json:"tags"`
				Preauthorized bool     `json:"preauthorized"`
			} `json:"create"`
		}{},
	}
	caps.Devices.Create.Reusable = false
	caps.Devices.Create.Ephemeral = false
	caps.Devices.Create.Preauthorized = true
	caps.Devices.Create.Tags = tags
	meta, err := p.tsClient.Keys().CreateAuthKey(ctx, tailscale.CreateKeyRequest{
		Capabilities:  caps,
		ExpirySeconds: int64(p.cfg.GuestAuthExpiry / time.Second),
	})
	if err != nil {
		return "", "", fmt.Errorf("mint guest auth key: %w", err)
	}
	if meta != nil {
		keyID = meta.ID
		secret = meta.Key
	}
	return secret, keyID, nil
}

func (p *Provisioner) deleteAuthKey(ctx context.Context, id string) error {
	if id == "" || p.tsClient == nil {
		return nil
	}
	return p.tsClient.Keys().Delete(ctx, id)
}

func (p *Provisioner) writeMetadataFile(inst model.Instance, bootstrap guestBootstrap) error {
	redacted := bootstrap
	redacted.TailscaleAuthKey = "[redacted]"
	payload, err := json.MarshalIndent(guestMetadata{SRV: redacted}, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal bootstrap metadata: %w", err)
	}
	dir, err := p.instanceDir(inst.Name)
	if err != nil {
		return err
	}
	path := filepath.Join(dir, "meta.json")
	if err := os.WriteFile(path, payload, 0o640); err != nil {
		return fmt.Errorf("write metadata file: %w", err)
	}
	return nil
}

func (p *Provisioner) startFirecracker(ctx context.Context, inst *model.Instance, pool model.MemoryPool, bootstrap guestBootstrap, discardState bool) (int, error) {
	return p.startFirecrackerWithID(ctx, inst, pool, bootstrap, discardState, uuid.NewString(), store.HAOperation{}, nil)
}

func (p *Provisioner) startFirecrackerWithID(ctx context.Context, inst *model.Instance, pool model.MemoryPool, bootstrap guestBootstrap, discardState bool, requestID string, ha store.HAOperation, volumes []string) (int, error) {
	if p.vmRunner == nil {
		return 0, errors.New("vm runner client is unavailable")
	}
	policy, err := p.store.VMPolicy(ctx, inst.ID)
	if err != nil {
		return 0, err
	}
	if ha.ResourceID == "" {
		volumes, err = p.AttachedVolumes(inst.Name)
		if err != nil {
			return 0, err
		}
	}
	bootID, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return 0, err
	}
	inst.StartRequestID, inst.StartBootID = requestID, strings.TrimSpace(string(bootID))
	inst.UpdatedAt = time.Now().UTC()
	if err := p.store.UpdateInstance(ctx, *inst); err != nil {
		return 0, err
	}
	if bootstrap.TailscaleAuthKey != "" {
		bootstrap.EnrollmentNonce = inst.StartRequestID
	}
	if inst.KindName() == model.KindVM && !inst.GuestTailnet() {
		bootstrap.BootNonce = inst.StartRequestID
	}
	var root *vmrunner.BlockVolume
	if b := inst.RootFSBinding; ha.ResourceID == "" && b.Managed() {
		volume := rootVolume(*inst, b)
		root = &volume.Block
	}
	resp, err := p.vmRunner.StartInstanceVM(ctx, vmrunner.StartRequest{
		HAResource: ha.ResourceID, HAGeneration: ha.Generation,
		InstanceID: inst.ID, RequestID: inst.StartRequestID, HostBootID: inst.StartBootID,
		RootFS:                 root,
		ShutdownTimeoutSeconds: policy.ShutdownSeconds,
		Volumes:                volumes,
		DiscardState:           discardState,
		Kind:                   inst.KindName(),
		KernelPath:             inst.KernelPath,
		InitrdPath:             inst.InitrdPath,
		Name:                   inst.Name,
		TapDevice:              inst.TapDevice,
		GuestMAC:               inst.GuestMAC,
		GuestAddr:              inst.GuestAddr,
		GatewayAddr:            inst.GatewayAddr,
		Nameservers:            p.cfg.VMDNSServers,
		VCPUCount:              p.effectiveVCPUCount(*inst),
		MemoryMiB:              p.effectiveMemoryMiB(*inst),
		MemoryMode:             inst.NormalizedMemoryMode(),
		MemoryPoolName:         pool.Name,
		MemoryPoolSizeBytes:    pool.ReservedBytes,
		KernelArgs:             kernelArgs(p.cfg.ExtraKernelArgs),
		Bootstrap:              bootstrap,
	})
	if err != nil {
		recoverCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		var resolveErr error
		resp, resolveErr = p.startResult(recoverCtx, *inst)
		if resolveErr != nil {
			err = errors.Join(err, resolveErr)
		}
	}
	if resp.Outcome == vmrunner.StartRunning && resp.PID > 0 {
		return resp.PID, nil
	}
	if resp.Outcome == vmrunner.StartAbsent {
		return 0, errors.Join(fmt.Errorf("start was fenced without a runtime: %s", resp.Reason), err)
	}
	err = errors.Join(errStartUncertain, err, errors.New(resp.Reason))
	inst.LastError = err.Error()
	return 0, errors.Join(err, p.persistInstance(*inst))
}

func (p *Provisioner) instanceDir(name string) (string, error) {
	instanceDir, err := directChildPath(p.cfg.InstancesDir(), name)
	if err != nil {
		return "", fmt.Errorf("resolve instance directory for %q: %w", name, err)
	}
	return instanceDir, nil
}

func (p *Provisioner) removeInstanceDir(name string) error {
	instanceDir, err := p.instanceDir(name)
	if err != nil {
		return err
	}
	if err := removePathAll(instanceDir); err != nil {
		return fmt.Errorf("remove instance directory %s: %w", instanceDir, err)
	}
	return nil
}

func (p *Provisioner) effectiveVCPUCount(inst model.Instance) int64 {
	if inst.VCPUCount > 0 {
		return inst.VCPUCount
	}
	return p.cfg.VCPUCount
}

func (p *Provisioner) effectiveMemoryMiB(inst model.Instance) int64 {
	if inst.MemoryMiB > 0 {
		return inst.MemoryMiB
	}
	return p.cfg.MemoryMiB
}

func (p *Provisioner) requireMemoryPoolByName(ctx context.Context, name string) (model.MemoryPool, error) {
	pool, found, err := p.store.FindMemoryPoolByName(ctx, name)
	if err != nil {
		return model.MemoryPool{}, fmt.Errorf("load memory pool %q: %w", name, err)
	}
	if !found {
		return model.MemoryPool{}, fmt.Errorf("memory pool %q does not exist", name)
	}
	if err := p.store.CheckMemoryPoolResize(ctx, pool.ID); err != nil {
		return model.MemoryPool{}, err
	}
	return pool, nil
}

func (p *Provisioner) memoryPoolForInstance(ctx context.Context, inst model.Instance) (model.MemoryPool, bool, error) {
	if !inst.UsesMemoryPool() {
		return model.MemoryPool{}, false, nil
	}
	pool, err := p.store.GetMemoryPoolByID(ctx, inst.MemoryPoolID)
	if err != nil {
		return model.MemoryPool{}, false, fmt.Errorf("load memory pool for instance %q: %w", inst.Name, err)
	}
	return pool, true, nil
}

func (p *Provisioner) requireMemoryPoolForInstance(ctx context.Context, inst model.Instance) (model.MemoryPool, error) {
	pool, ok, err := p.memoryPoolForInstance(ctx, inst)
	if err != nil {
		return model.MemoryPool{}, err
	}
	if !ok {
		return model.MemoryPool{}, fmt.Errorf("instance %q does not use a memory pool", inst.Name)
	}
	if err := p.store.CheckMemoryPoolResize(ctx, pool.ID); err != nil {
		return model.MemoryPool{}, err
	}
	return pool, nil
}

func ensureMemoryPoolSupportsGuestMemory(pool model.MemoryPool, guestMemoryMiB int64) error {
	guestBytes := guestMemoryMiB * format.MiB
	if guestBytes > pool.ReservedBytes {
		return fmt.Errorf(
			"guest-visible memory %s exceeds memory pool %q reservation %s",
			format.BinarySize(guestBytes),
			pool.Name,
			format.BinarySize(pool.ReservedBytes),
		)
	}
	return nil
}

func pluralSuffix(count int) string {
	if count == 1 {
		return ""
	}
	return "s"
}

func validateMachineShape(vcpus, memoryMiB int64) error {
	return config.ValidateMachineShape(vcpus, memoryMiB)
}

func (p *Provisioner) capacityStorageDetails(ctx context.Context, path string) []host.CapacityDetail {
	details := storage.StorageDetails(ctx, path)
	result := make([]host.CapacityDetail, len(details))
	for i, d := range details {
		result[i] = host.CapacityDetail{Label: d.Label, Value: d.Value}
	}
	return result
}

func (p *Provisioner) waitForTailnetJoinAfter(ctx context.Context, name string, firecrackerPID int, previous tailnetDeviceSnapshot, hadPrevious bool) (string, string, error) {
	deadlineCtx, cancel := context.WithTimeout(ctx, p.cfg.GuestReadyTimeout)
	defer cancel()

	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()

	var lastErr error
	for {
		if err := deadlineCtx.Err(); err != nil {
			return "", "", errors.Join(errGuestNotReady, err, lastErr)
		}
		if firecrackerPID > 0 && !processExists(firecrackerPID) {
			return "", "", errGuestExited
		}
		device, ok, err := p.findDevice(deadlineCtx, name)
		if err == nil && ok {
			ip := ""
			if !hadPrevious || deviceIdentifier(device) != previous.DeviceID {
				err = errors.New("tailnet device identity changed during warm start")
			} else {
				ip, err = p.verifyLivePeer(deadlineCtx, device, "")
			}
			if err == nil {
				return firstNonEmpty(device.Hostname, device.Name, name), ip, nil
			}
		}
		lastErr = err
		select {
		case <-deadlineCtx.Done():
			return "", "", errors.Join(errGuestNotReady, deadlineCtx.Err(), lastErr)
		case <-ticker.C:
		}
	}
}

func (p *Provisioner) findDevice(ctx context.Context, name string) (tailscale.Device, bool, error) {
	if p.tsClient == nil {
		return tailscale.Device{}, false, errors.New("tailscale device client is unavailable")
	}
	devices, err := listTailnetDevices(ctx, p.tsClient)
	if err != nil {
		return tailscale.Device{}, false, fmt.Errorf("list tailscale devices: %w", err)
	}
	var match tailscale.Device
	found := false
	for _, device := range devices {
		if strings.EqualFold(device.Hostname, name) || strings.EqualFold(trimDot(prefixBeforeDot(device.Name)), name) {
			if found {
				return tailscale.Device{}, false, fmt.Errorf("ambiguous tailnet hostname %q", name)
			}
			match, found = device, true
		}
	}
	return match, found, nil
}

func (p *Provisioner) currentDeviceSnapshot(ctx context.Context, name string) (tailnetDeviceSnapshot, bool, error) {
	device, ok, err := p.findDevice(ctx, name)
	if err != nil {
		return tailnetDeviceSnapshot{}, false, err
	}
	if !ok {
		return tailnetDeviceSnapshot{}, false, nil
	}
	return tailnetDeviceSnapshot{DeviceID: deviceIdentifier(device)}, true, nil
}

func deviceIdentifier(device tailscale.Device) string {
	if device.NodeID != "" {
		return device.NodeID
	}
	return device.ID
}

func (p *Provisioner) stopFirecracker(ctx context.Context, inst model.Instance) error {
	return p.stopFirecrackerWithState(ctx, inst, StopOptions{})
}

func (p *Provisioner) stopFirecrackerWithState(ctx context.Context, inst model.Instance, opts StopOptions) error {
	// The runner uses the deadline persisted at boot. Allow its full range
	// even during recovery when the control plane has stale metadata.
	timeout := 320 * time.Second
	switch model.RequestedStop(opts.SaveState, opts.CacheState) {
	case model.StopStrictSave:
		timeout = 10 * time.Minute
	case model.StopCache:
		// The runner budgets three minutes for the snapshot. Leave room for
		// fallback without using up the dispatcher's 270-second SSH deadline.
		timeout = 4 * time.Minute
		if inst.KindName() == model.KindVM {
			timeout += 5 * time.Minute
		}
	}
	stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()
	return p.sendStop(stopCtx, inst, opts)
}

func (p *Provisioner) sendStop(ctx context.Context, inst model.Instance, opts StopOptions) error {
	if p.vmRunner == nil {
		return errors.New("vm runner client is unavailable")
	}
	if err := p.vmRunner.StopInstanceVM(ctx, vmrunner.StopRequest{
		InstanceID: inst.ID, RequestID: inst.StartRequestID, HostBootID: inst.StartBootID,
		SaveState: opts.SaveState, CacheState: opts.CacheState, CacheStopID: opts.CacheStopID,
		Name: inst.Name,
		PID:  inst.FirecrackerPID,
	}); err != nil {
		return fmt.Errorf("stop firecracker for %q: %w", inst.Name, err)
	}
	return nil
}

func (p *Provisioner) ReadInstanceMetrics(ctx context.Context, name string) (vmrunner.MetricsResponse, error) {
	if p.vmRunner == nil {
		return vmrunner.MetricsResponse{}, errors.New("vm runner client is unavailable")
	}
	resp, err := p.vmRunner.ReadInstanceMetrics(ctx, vmrunner.MetricsRequest{Name: name})
	if err != nil {
		return vmrunner.MetricsResponse{}, fmt.Errorf("read firecracker metrics for %q: %w", name, err)
	}
	return resp, nil
}

func (p *Provisioner) outboundInterface(ctx context.Context) (string, error) {
	if p.cfg.OutboundInterface != "" {
		return p.cfg.OutboundInterface, nil
	}
	output, err := exec.CommandContext(ctx, "ip", "route", "show", "default").CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("detect outbound interface: %w: %s", err, strings.TrimSpace(string(output)))
	}
	fields := strings.Fields(string(output))
	for i := 0; i < len(fields)-1; i++ {
		if fields[i] == "dev" {
			return strings.TrimSpace(fields[i+1]), nil
		}
	}
	return "", errors.New("could not determine outbound interface from default route")
}

func (p *Provisioner) recordEvent(instanceID, eventType, message string, payload any) {
	text := ""
	if payload != nil {
		if encoded, err := json.Marshal(payload); err == nil {
			text = string(encoded)
		}
	}
	if err := p.store.RecordEvent(context.Background(), model.InstanceEvent{
		InstanceID: instanceID,
		CreatedAt:  time.Now().UTC(),
		Type:       eventType,
		Message:    message,
		Payload:    text,
	}); err != nil {
		p.log.Error("record instance event", "instance_id", instanceID, "type", eventType, "err", err)
	}
}

func hasTailnetIdentity(inst model.Instance) bool {
	return strings.TrimSpace(inst.TailnetNodeID) != "" || strings.TrimSpace(inst.TailscaleName) != "" || strings.TrimSpace(inst.TailscaleIP) != ""
}

func shouldAutoStartAfterStartup(inst model.Instance) bool {
	switch inst.State {
	case model.StateDeleted, model.StateDeleting, model.StateFailed, model.StateStopped, model.StateStopping:
		return false
	default:
		return true
	}
}

func directChildPath(base, name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", errors.New("name is empty")
	}
	if name == "." || name == ".." || filepath.Base(name) != name {
		return "", fmt.Errorf("name %q must be a single path segment", name)
	}
	return filepath.Join(filepath.Clean(base), name), nil
}

func tapName(name string) string {
	h := fnv.New64a()
	_, _ = h.Write([]byte(name))
	return fmt.Sprintf("tap-%010x", h.Sum64())[:14]
}

func guestMAC(name string) string {
	h := fnv.New32a()
	_, _ = h.Write([]byte(name))
	buf := make([]byte, 2)
	_, _ = rand.Read(buf)
	sum := h.Sum32()
	return fmt.Sprintf("02:fc:%02x:%02x:%02x:%02x", byte(sum>>24), byte(sum>>16), buf[0], buf[1])
}

func processExists(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := signalProcess(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func serialLogShowsGuestHalted(path string) bool {
	if path == "" {
		return false
	}
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return false
	}
	offset := info.Size() - guestHaltTailBytes
	if offset < 0 {
		offset = 0
	}
	buf := make([]byte, info.Size()-offset)
	if _, err := file.ReadAt(buf, offset); err != nil && !errors.Is(err, io.EOF) {
		return false
	}
	text := strings.TrimRight(string(buf), "\x00\t\n\v\f\r ")
	// The Arch image maps poweroff to reboot=k to exit Firecracker. A panic
	// can also end in machine restart, but skips the orderly restart message.
	if strings.HasSuffix(text, "reboot: machine restart") {
		last := strings.LastIndexByte(text, '\n')
		return last >= 0 && strings.HasSuffix(strings.TrimRight(text[:last], "\r"), "reboot: Restarting system")
	}
	return strings.HasSuffix(text, "reboot: Power off not available: System halted instead") ||
		strings.HasSuffix(text, "reboot: System halted") || strings.HasSuffix(text, "reboot: Power down") ||
		strings.HasSuffix(text, "reboot: Restarting system")
}

func uint32ToIP(v uint32) net.IP {
	buf := make([]byte, 4)
	binary.BigEndian.PutUint32(buf, v)
	return net.IP(buf)
}

func kernelArgs(extra string) string {
	base := []string{"console=ttyS0", "reboot=k", "panic=1", "root=/dev/vda", "rw", "TERM=dumb", "i8042.dumbkbd"}
	if extra != "" {
		base = append(base, strings.Fields(extra)...)
	}
	return strings.Join(base, " ")
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func prefixBeforeDot(v string) string {
	part, _, _ := strings.Cut(v, ".")
	return part
}

func trimDot(v string) string {
	return strings.TrimSuffix(v, ".")
}
