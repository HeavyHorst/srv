package provision

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"

	"srv/internal/model"
	"srv/internal/offsite"
	"srv/internal/transfer"
	"srv/internal/vmrunner"
)

var ErrThawUnconfirmed = errors.New("guest filesystem thaw not confirmed; check the guest before retrying")
var ErrFreezeStopped = errors.New("--freeze requires a running VM")
var ErrOfflineVolume = errors.New("offline volume backup requires a stopped VM")

type freezeHook struct {
	cmd *exec.Cmd
	in  io.WriteCloser
	out io.ReadCloser
}

func startFreezeHook(ctx context.Context, name string, argv []string) (*freezeHook, error) {
	if len(argv) == 0 {
		return nil, errors.New("missing freeze command")
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Env = append(os.Environ(), "SRV_BACKUP_VM="+name)
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		in.Close()
		return nil, err
	}
	cmd.Cancel = func() error {
		in.Close()
		out.Close()
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &freezeHook{cmd, in, out}, nil
}

func (h *freezeHook) expect(line string) error {
	b := make([]byte, len(line))
	if _, err := io.ReadFull(h.out, b); err != nil || string(b) != line {
		return errors.New("guest did not acknowledge filesystem freeze or thaw")
	}
	return nil
}

// The guest has its own thaw watchdog. Require a positive acknowledgement:
// a lost connection or early watchdog expiry invalidates the entire capture.
func freezeGuest(ctx context.Context, name string, argv []string) (func() error, error) {
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	h, err := startFreezeHook(ctx, name, argv)
	if err != nil {
		cancel()
		return nil, err
	}
	if err := h.expect("FROZEN\n"); err != nil {
		h.in.Close()
		cancel()
		h.cmd.Wait()
		// The guest may already have frozen a subset of its mounts.
		return nil, errors.Join(ErrThawUnconfirmed, err)
	}
	return sync.OnceValue(func() error {
		defer cancel()
		_, writeErr := io.WriteString(h.in, "THAW\n")
		h.in.Close()
		err := h.expect("THAWED\n")
		h.out.Close()
		if err != nil {
			err = errors.Join(ErrThawUnconfirmed, err)
		}
		return errors.Join(writeErr, err, h.cmd.Wait())
	}), nil
}

// CaptureOffsite runs under the caller's instance lock. Each save must consume
// its stream synchronously. Without freeze, live captures are per disk only.
func (p *Provisioner) CaptureOffsite(ctx context.Context, name string, freeze []string, save offsite.SaveDisk) (json.RawMessage, error) {
	vm, err := p.requireBackupVM(ctx, name)
	if err != nil {
		return nil, err
	}
	if ha, err := p.haOffsite(ctx, vm, freeze); err != nil {
		return nil, err
	} else if ha != nil {
		return ha.capture(ctx, save)
	}
	if err := p.CheckSeriesOwner(ctx, vm); err != nil {
		return nil, err
	}
	return p.captureOffsite(ctx, vm, freeze, save, &offsiteCapture{})
}

type offsiteBlockRunner interface {
	OffsiteBlocks(context.Context, string, string, string, []vmrunner.BlockRequest, map[string]string, func() error, func(string, int64, bool) error, func(string, int64, int64, io.Reader) error) error
	FinishOffsiteBlocks(context.Context, string, string, string, []vmrunner.BlockRequest, bool) error
}

type offsiteImageRunner interface {
	OffsiteImage(context.Context, vmrunner.OffsiteImageRequest, func(string, int64, bool) error, func(string, int64, int64, io.Reader) error) error
	FinishOffsiteImages(context.Context, string, string, string, string, bool) error
}

// Only runners that actually started a capture have a candidate to finish.
type offsiteCapture struct {
	opts     offsite.CreateOptions
	scope    string
	writer   *offsite.DeltaWriter
	blocks   offsiteBlockRunner
	requests []vmrunner.BlockRequest
	images   offsiteImageRunner
}

func offsiteScope(storeID, series string) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte(storeID+":"+series)).String()
}

func (p *Provisioner) haPublishReceipt(storeID, series string) string {
	return filepath.Join(p.cfg.StateDir(), "ha-publish-"+offsiteScope(storeID, series)+".json")
}

func (p *Provisioner) PruneOffsiteRefs(ctx context.Context, inst model.Instance, images, thin []string) error {
	if id, err := p.store.HAReservation(ctx, inst.Name); err != nil || id != "" {
		// No local delta references are used or modified during HA.
		return err
	}
	r, ok := p.vmRunner.(interface {
		PruneOffsiteRefs(context.Context, string, string, []string, []string) error
	})
	if !ok {
		return nil
	}
	scopes := func(stores []string) []string {
		keep := make([]string, len(stores))
		for i, id := range stores {
			keep[i] = offsiteScope(id, inst.BackupSeries())
		}
		return keep
	}
	return r.PruneOffsiteRefs(ctx, inst.Name, inst.ID, scopes(images), scopes(thin))
}

func offsiteKey(inst model.Instance, id string) string {
	if id == vmrunner.RootClaimID(inst.ID) {
		return "rootfs"
	}
	return "volume-" + id
}

// The owner check runs before opening the store, so callers can distinguish
// a local lifecycle fence from a potentially sensitive remote error.
type OffsiteBlocked struct{ error }

func (e OffsiteBlocked) Unwrap() error { return e.error }

func (p *Provisioner) ResolveHAPublication(ctx context.Context, inst model.Instance, s *offsite.Store, storeID string) error {
	// Disabling HA does not change the series or resolve an ambiguous PUT.
	if storeID != "" {
		if err := p.resolveHAJournal(ctx, p.haPublishReceipt(storeID, inst.BackupSeries()), "", s); err != nil {
			return OffsiteBlocked{errors.New("unresolved HA manifest publication; check the publication journal and store lock")}
		}
	}
	return nil
}

// CreateOffsite holds the caller's instance lock across capture, publication
// and reference promotion. A replayed slot never calls the capture callback.
func (p *Provisioner) CreateOffsite(ctx context.Context, inst model.Instance, freeze []string, s *offsite.Store, storeID string, opts offsite.CreateOptions) (offsite.Info, error) {
	if err := p.ResolveHAPublication(ctx, inst, s, storeID); err != nil {
		return offsite.Info{}, err
	}
	// Recheck after taking the store lock, before even the dump command.
	opts.CheckStore = func(id string) error {
		if storeID != "" && storeID != id || id != "" && p.HAPublicationPending(id, inst.BackupSeries()) {
			return OffsiteBlocked{errors.New("backup store changed or HA publication still pending")}
		}
		return nil
	}
	if ha, err := p.haBackupOwner(ctx, inst, freeze); err != nil {
		return offsite.Info{}, OffsiteBlocked{err}
	} else if ha != nil {
		return p.createHAOffsite(ctx, ha, freeze, s, storeID, opts)
	}
	if err := p.CheckOffsiteOwner(ctx, inst); err != nil {
		return offsite.Info{}, OffsiteBlocked{err}
	}
	if storeID != "" || inst.BackupSeriesID != "" {
		opts.SeriesID = inst.BackupSeries()
	}
	c := offsiteCapture{opts: opts}
	info, err := s.CreateSeries(ctx, inst.Name, opts, func(save offsite.SaveDisk, d *offsite.DeltaWriter) (json.RawMessage, error) {
		if d != nil {
			if storeID == "" {
				return nil, errors.New("incremental backup requires store identity")
			}
			c.writer = d
			c.scope = offsiteScope(storeID, opts.SeriesID)
		}
		return p.captureOffsite(ctx, inst, freeze, save, &c)
	})
	if c.writer == nil {
		return info, err
	}
	cleanup := context.WithoutCancel(ctx)
	generation := c.writer.Generation
	// Both sets follow the same publication decision, even if one runner
	// confirmation fails. Neither can invalidate the published manifest.
	published := err == nil && info.ID == generation
	if c.blocks != nil {
		err = errors.Join(err, c.blocks.FinishOffsiteBlocks(cleanup, inst.Name, c.scope, generation, c.requests, published))
	}
	cleanup, cancel := context.WithTimeout(cleanup, time.Minute)
	defer cancel()
	if c.images != nil {
		err = errors.Join(err, c.images.FinishOffsiteImages(cleanup, inst.Name, inst.ID, c.scope, generation, published))
	} else if published && opts.ImageMode == "delta" {
		if r, ok := p.vmRunner.(interface {
			ClearOffsiteImages(context.Context, string, string, string) error
		}); ok {
			err = errors.Join(err, r.ClearOffsiteImages(cleanup, inst.Name, inst.ID, c.scope))
		}
	}
	return info, err
}

func (p *Provisioner) captureOffsite(ctx context.Context, expected model.Instance, freeze []string, save offsite.SaveDisk, c *offsiteCapture) (_ json.RawMessage, retErr error) {
	name := expected.Name
	if err := p.checkDiskBudget(0); err != nil {
		return nil, err
	}
	inst, err := p.requireExistingInstance(ctx, name)
	if err != nil {
		return nil, err
	}
	if inst.ID != expected.ID || inst.BackupSeries() != expected.BackupSeries() {
		return nil, errors.New("backup source changed")
	}
	if len(freeze) > 0 && (inst.State != model.StateReady || inst.FirecrackerPID <= 1) {
		return nil, ErrFreezeStopped
	}
	root, err := p.volumesDir(name)
	if err != nil {
		return nil, err
	}
	dir := filepath.Dir(root)
	if _, err := p.backupLayout(ctx, &inst); err != nil {
		return nil, err
	}
	volumes, err := p.backupSources(ctx, name, root)
	if err != nil {
		return nil, err
	}
	m := portableManifestFromInstance(time.Now().UTC(), inst)
	// Retention groups generations by VM incarnation, even after name reuse.
	m.Instance.ID = inst.ID
	for _, v := range volumes {
		// Rollback slots, policy and device claims are local to this host.
		m.Version = max(m.Version, 6)
		m.Volumes = append(m.Volumes, VolumeInfo{ID: v.ID, Attached: v.Attached, SizeBytes: v.SizeBytes})
	}
	if err := m.validate(); err != nil {
		return nil, err
	}
	metadata, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	if len(metadata) > portableManifestMaxSize {
		return nil, errors.New("offsite manifest exceeds size limit")
	}

	// Pin all image disks before the first potentially slow upload. Block
	// snapshots are owned and released by the runner during their streams.
	stage, err := os.MkdirTemp(dir, ".offsite-")
	if err != nil {
		return nil, err
	}
	defer func() {
		if err := os.RemoveAll(stage); err != nil {
			retErr = errors.Join(retErr, err)
		}
	}()
	clone := func(id, path string, size int64) error {
		dest := filepath.Join(stage, id)
		if err := reflinkCloneFile(ctx, path, dest); err != nil {
			return err
		}
		return checkImageSize(dest, size)
	}
	requests := snapshotRequests(inst, volumes)
	thaw := func() error { return nil }
	if len(freeze) > 0 {
		if len(requests) > 0 {
			runner, ok := p.vmRunner.(interface {
				CheckSnapshotBlocks(context.Context, string, []vmrunner.BlockRequest) error
			})
			if !ok {
				return nil, errors.New("runner lacks LVM snapshot preflight")
			}
			if err := runner.CheckSnapshotBlocks(ctx, name, requests); err != nil {
				return nil, err
			}
		}
		thaw, err = freezeGuest(ctx, name, freeze)
		if err != nil {
			return nil, err
		}
		defer func() {
			if err := thaw(); err != nil && !errors.Is(retErr, err) {
				retErr = errors.Join(retErr, err)
			}
		}()
	}
	if !m.ManagedRoot {
		if err := clone("rootfs", inst.RootFSPath, inst.RootFSSizeBytes); err != nil {
			return nil, err
		}
	}
	for _, v := range volumes {
		if v.Block.Token == "" {
			if err := clone("volume-"+v.ID, filepath.Join(root, v.ID, "data.img"), v.SizeBytes); err != nil {
				return nil, err
			}
		}
	}
	if err := p.captureOffsiteBlocks(ctx, inst, requests, thaw, save, c); err != nil {
		return nil, err
	}
	if !m.ManagedRoot {
		if err := p.saveOffsiteImage(ctx, inst, stage, "rootfs", inst.RootFSSizeBytes, save, c); err != nil {
			return nil, err
		}
	}
	for _, v := range volumes {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		id := "volume-" + v.ID
		if v.Block.Token == "" {
			err = p.saveOffsiteImage(ctx, inst, stage, id, v.SizeBytes, save, c)
		} else if !snapshotLV(v) {
			err = save(id, v.SizeBytes, func(ctx context.Context, w io.Writer) error {
				return p.captureBlock(ctx, name, v, w)
			})
		}
		if err != nil {
			return nil, fmt.Errorf("capture %s: %w", id, err)
		}
	}
	return metadata, ctx.Err()
}

func (p *Provisioner) captureOffsiteBlocks(ctx context.Context, inst model.Instance, requests []vmrunner.BlockRequest, thaw func() error, save offsite.SaveDisk, c *offsiteCapture) error {
	if len(requests) == 0 {
		return thaw()
	}
	group, cancel := context.WithCancel(ctx)
	defer cancel()
	full := func(id string, size int64, r io.Reader) error {
		return save(offsiteKey(inst, id), size, func(work context.Context, w io.Writer) error {
			stop := context.AfterFunc(work, cancel)
			defer stop()
			_, err := io.CopyN(w, r, size)
			return err
		})
	}
	if !c.opts.Incremental {
		runner, ok := p.vmRunner.(interface {
			SnapshotBlocks(context.Context, string, []vmrunner.BlockRequest, func() error, func(string, int64, io.Reader) error) error
		})
		if !ok {
			return errors.New("runner lacks grouped LVM snapshots")
		}
		return runner.SnapshotBlocks(group, inst.Name, requests, thaw, full)
	}
	c.blocks, _ = p.vmRunner.(offsiteBlockRunner)
	if c.blocks == nil {
		return errors.New("runner lacks incremental block backups")
	}
	c.requests = requests
	parents := make(map[string]string)
	for _, q := range requests {
		if parent := c.writer.Parents[offsiteKey(inst, q.ID)]; parent != "" && offsite.FitsIndex(q.Block.SizeBytes, true) {
			parents[q.ID] = parent
		}
	}
	// A disk without a delta index arrives as one complete range. Keep
	// all LVs in the same snapshot group, even when their indexes differ.
	var fullSize int64
	return c.blocks.OffsiteBlocks(group, inst.Name, c.scope, c.writer.Generation, requests, parents, thaw, func(id string, size int64, incremental bool) error {
		fullSize = 0
		if !incremental && !offsite.FitsIndex(size, true) {
			fullSize = size
			return nil
		}
		return c.writer.Begin(offsiteKey(inst, id), size, incremental)
	}, func(id string, offset, length int64, data io.Reader) error {
		if fullSize != 0 {
			if offset != 0 || length != fullSize {
				return errors.New("incomplete full backup range")
			}
			return full(id, length, data)
		}
		return c.writer.Write(offsiteKey(inst, id), offset, length, data)
	})
}

func (p *Provisioner) saveOffsiteImage(ctx context.Context, inst model.Instance, stage, id string, size int64, save offsite.SaveDisk, c *offsiteCapture) error {
	if c.opts.ImageMode == "delta" && offsite.FitsIndex(size, true) {
		c.images, _ = p.vmRunner.(offsiteImageRunner)
		if c.images == nil {
			return errors.New("runner lacks incremental image backups")
		}
		q := vmrunner.OffsiteImageRequest{Name: inst.Name, InstanceID: inst.ID, Scope: c.scope, Generation: c.writer.Generation,
			Parent: c.writer.Parents[id], Stage: filepath.Base(stage), ID: id, Size: size}
		return c.images.OffsiteImage(ctx, q, c.writer.Begin, c.writer.Write)
	}
	return save(id, size, func(work context.Context, w io.Writer) error {
		f, err := os.Open(filepath.Join(stage, id))
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = io.CopyN(w, transfer.Reader(work, f, transfer.Read, ""), size)
		return err
	})
}

// ValidateOffsite checks the same metadata as restore before retention can
// retire an older generation. It does not require a destination VM.
func ValidateOffsite(metadata json.RawMessage) error {
	_, err := parseOffsiteManifest(metadata)
	return err
}

func parseOffsiteManifest(metadata json.RawMessage) (portableManifest, error) {
	var m portableManifest
	if len(metadata) > portableManifestMaxSize {
		return m, errors.New("invalid offsite manifest size")
	}
	if err := json.Unmarshal(metadata, &m); err != nil {
		return m, err
	}
	if err := m.validate(); err != nil {
		return m, err
	}
	if m.Instance.Kind == model.KindOrb || m.NativeDisk != nil || m.MigrationToken != "" || m.Files.SerialLog != "" || m.Files.FirecrackerLog != "" {
		return m, errors.New("expected an offsite VM disk backup")
	}
	for _, v := range m.Volumes {
		if v.Backup || v.BackupPolicy != "" {
			return m, errors.New("unexpected local volume metadata in offsite backup")
		}
	}
	return m, nil
}

// RestoreOffsite reuses the portable importer's admission, reservation and
// rollback. The caller holds the destination instance lock throughout.
func (p *Provisioner) RestoreOffsite(ctx context.Context, actor model.Actor, name, pool string, metadata json.RawMessage, load func(id string, size int64, w io.Writer) error) (model.Instance, error) {
	if !validName.MatchString(name) {
		return model.Instance{}, errors.New("invalid offsite destination name")
	}
	m, err := parseOffsiteManifest(metadata)
	if err != nil {
		return model.Instance{}, err
	}
	var source struct {
		HA bool `json:"ha"`
	}
	if err := json.Unmarshal(metadata, &source); err != nil {
		return model.Instance{}, err
	}
	if source.HA {
		if m.Instance.Name == name {
			return model.Instance{}, errors.New("HA restore requires a different VM name")
		}
		m.Instance.GuestNetwork = model.GuestNetworkExternalOnly
		m.Version = max(m.Version, 5)
	}
	if m.Instance.Name != name {
		m.Instance.Name = name
		m.Instance.TailscaleName, m.Instance.TailscaleIP = "", ""
		// The disk still holds tailscaled's state. A renamed clone must
		// bootstrap without starting it, even with empty host metadata.
		if m.Instance.GuestNetwork == model.GuestNetworkTailnet {
			m.Instance.GuestNetwork = model.GuestNetworkHost
			m.Version = max(m.Version, 5)
		}
	}
	opts := ImportOptions{offsiteRestore: true, FixedMemory: true, Storage: pool}
	inst, _, err := p.importManifest(ctx, actor, m, opts, func(ctx context.Context, stage stageImportFile) error {
		for hdr, v := range m.diskHeaders {
			if err := ctx.Err(); err != nil {
				return err
			}
			id := "rootfs"
			if v.ID != "" {
				id = "volume-" + v.ID
			}
			if err := stage(hdr.Name, func(tmp *os.File) error {
				return writeBlockImage(ctx, tmp, id, hdr.Size, func(w io.Writer) error { return load(id, hdr.Size, w) })
			}); err != nil {
				return fmt.Errorf("load %s: %w", id, err)
			}
		}
		return ctx.Err()
	})
	return inst, err
}
