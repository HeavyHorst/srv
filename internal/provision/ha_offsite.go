package provision

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"time"

	"github.com/google/uuid"
	"srv/internal/model"
	"srv/internal/offsite"
	"srv/internal/storage"
	"srv/internal/vmrunner"
)

type haOffsiteRunner interface {
	BackupHA(context.Context, vmrunner.HARequest, func(io.Reader) error) error
}

type haCapture struct {
	runner haOffsiteRunner
	q      vmrunner.HARequest
	inst   model.Instance
	policy string
	owner  *vmrunner.HALiveOwner
}

// The caller holds the instance lock. Never consult the old local disk layout,
// which may be stale on the original owner and absent after a handoff.
func (p *Provisioner) haOffsite(ctx context.Context, expected model.Instance, freeze []string) (*haCapture, error) {
	h, err := p.haBackupOwner(ctx, expected, freeze)
	if err == nil && h != nil && h.owner != nil {
		return nil, errors.New("live HA backup requires a coordinated capture")
	}
	return h, err
}

func (p *Provisioner) haBackupOwner(ctx context.Context, expected model.Instance, freeze []string) (*haCapture, error) {
	op, err := p.localHA(ctx, expected)
	if err == nil && op.ID == "" {
		// Only in-process runners can lack this method. A production client
		// must check even after both daemons have lost their HA config.
		r, ok := p.vmRunner.(interface {
			CheckHAUnbound(context.Context, string) error
		})
		if !ok && p.cfg.HA != nil || ok && r.CheckHAUnbound(ctx, expected.Name) != nil {
			return nil, errors.New("runner cannot confirm absence of HA backup fence")
		}
	}
	if err != nil || op.ID == "" {
		return nil, err
	}
	inst, err := p.requireBackupVM(ctx, expected.Name)
	if err != nil || inst.ID != expected.ID || inst.BackupSeries() != expected.BackupSeries() || inst.StopSaveState || inst.RootFSMove != "" {
		return nil, errors.New("HA backup owner changed or pending storage operation")
	}
	var owner *vmrunner.HALiveOwner
	if len(freeze) == 0 {
		if inst.State != model.StateStopped || inst.FirecrackerPID != 0 {
			return nil, errors.New("HA backup requires the same stopped owner in a maintenance window")
		}
	} else {
		if inst.State != model.StateReady || inst.FirecrackerPID <= 1 {
			return nil, ErrFreezeStopped
		}
		if expected.State != inst.State || expected.StartRequestID != inst.StartRequestID || expected.StartBootID != inst.StartBootID || expected.FirecrackerPID != inst.FirecrackerPID || inst.StartRequestID == "" || inst.StartBootID == "" {
			return nil, errors.New("live HA start identity changed")
		}
		if _, err := p.checkHAStart(ctx, inst, op); err != nil {
			return nil, err
		}
		live, err := vmrunner.ObserveHALiveOwner(inst.StartRequestID, inst.StartBootID, inst.FirecrackerPID)
		if err != nil {
			return nil, errors.New("cannot observe live HA owner")
		}
		owner = &live
	}
	if err := p.checkMigrationOwnership(ctx, inst); err != nil {
		return nil, err
	}
	if err := p.upgradeFence(inst.Name); err != nil {
		return nil, err
	}
	if err := p.ramStateFence(inst.Name); err != nil {
		return nil, err
	}
	var b haEnvelope
	if json.Unmarshal([]byte(op.Payload), &b) != nil {
		return nil, errors.New("invalid HA backup binding")
	}
	q := b.Request
	policy, err := HABackupBinding(inst, q, b.Config)
	if err != nil {
		return nil, err
	}
	if p.cfg.HA == nil || op.Topology != p.cfg.HA.Digest() || q.Set.Topology != op.Topology ||
		q.Set.ResourceID != op.ResourceID || q.Generation != op.Generation ||
		len(q.Disks) == 0 || len(q.Disks) != len(q.Set.Sizes) ||
		q.Set.Sizes[0] != inst.RootFSSizeBytes || q.Disks[0].ID != vmrunner.RootClaimID(inst.ID) {
		return nil, errors.New("HA backup binding changed")
	}
	if owner != nil {
		return &haCapture{q: q, inst: inst, policy: policy, owner: owner}, nil
	}
	r, ok := p.vmRunner.(haOffsiteRunner)
	if !ok {
		return nil, errors.New("runner lacks HA backup support")
	}
	// Probe before opening the store: even an already published slot or a
	// configured dump command requires the current boot's ownership proof.
	if err := r.BackupHA(ctx, q, nil); err != nil {
		return nil, errors.New("runner cannot confirm stopped HA owner")
	}
	return &haCapture{runner: r, q: q, inst: inst, policy: policy}, nil
}

var ErrHAPublishReceipt = errors.New("could not finalize the local HA publication receipt; check the receipt before retrying")

// The caller already holds the instance lock. Never reacquire it from the store callback.
func (p *Provisioner) createHAOffsite(ctx context.Context, h *haCapture, freeze []string, s *offsite.Store, storeID string, opts offsite.CreateOptions) (offsite.Info, error) {
	if opts.Slot != 0 {
		if err := h.checkPolicy(opts.PolicyHash); err != nil {
			return offsite.Info{}, OffsiteBlocked{err}
		}
	}
	opts.SeriesID = h.inst.BackupSeries()
	if h.owner == nil {
		return s.CreateFullSeries(ctx, h.inst.Name, storeID, opts, func(_ offsite.Info, save offsite.SaveDisk) (json.RawMessage, error) {
			return h.capture(ctx, save)
		})
	}
	r, ok := p.vmRunner.(liveHARunner)
	if !ok || storeID == "" {
		return offsite.Info{}, OffsiteBlocked{errors.New("live HA backup requires an initialized store and compatible runner")}
	}
	if opts.JobID == "" {
		opts.JobID = uuid.NewString()
	}
	b := vmrunner.HALiveBackup{Binding: h.q, Owner: *h.owner, JobID: opts.JobID, SeriesID: opts.SeriesID, StoreID: storeID, PolicyHash: opts.PolicyHash, Slot: opts.Slot}
	if err := r.LiveBackup(ctx, b, nil); err != nil {
		return offsite.Info{}, OffsiteBlocked{errors.New("runner cannot confirm synchronized live HA owner")}
	}
	if err := checkHAHook(freeze); err != nil {
		return offsite.Info{}, OffsiteBlocked{err}
	}
	checkOwner := func(ctx context.Context) error {
		current, err := p.haBackupOwner(ctx, h.inst, freeze)
		if err != nil || current == nil || current.owner == nil || *current.owner != b.Owner || !reflect.DeepEqual(current.q, b.Binding) {
			return errors.New("live HA owner changed during backup")
		}
		if b.Slot != 0 {
			return current.checkPolicy(b.PolicyHash)
		}
		return nil
	}
	var captured time.Time
	var publishing bool
	journal := p.haPublishReceipt(storeID, opts.SeriesID)
	opts.Live = &offsite.LivePublication{
		CapturedAt: func() time.Time { return captured },
		BeforePublish: func(ctx context.Context, info offsite.Info) error {
			if captured.IsZero() || !info.CreatedAt.Equal(captured) || info.ID != b.ManifestID || info.InstanceID != h.inst.ID || info.SeriesID != b.SeriesID || info.PolicyHash != b.PolicyHash || info.Slot != b.Slot {
				return errors.New("HA manifest does not match the completed capture")
			}
			f, err := os.OpenFile(journal, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
			if err != nil {
				return err
			}
			publishing = true
			err = json.NewEncoder(f).Encode(struct {
				vmrunner.HALiveBackup
				Captured time.Time
			}{b, captured})
			if err := errors.Join(err, f.Sync(), f.Close(), storage.SyncPath(p.cfg.StateDir())); err != nil {
				return err
			}
			if err := checkOwner(ctx); err != nil {
				return err
			}
			probe := b
			probe.ManifestID = ""
			return r.LiveBackup(ctx, probe, nil)
		},
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	info, err := s.CreateFullSeries(ctx, h.inst.Name, storeID, opts, func(info offsite.Info, save offsite.SaveDisk) (json.RawMessage, error) {
		if err := checkOwner(ctx); err != nil {
			return nil, err
		}
		b.ManifestID = info.ID
		var streamed time.Time
		at, err := CaptureHALive(ctx, r, b, h.inst.GuestMAC, freeze, func(at time.Time, src io.Reader) error {
			// A stalled store may be blocked inside Put, not reading the runner.
			timer := time.AfterFunc(time.Until(at.Add(vmrunner.HAStreamTimeout)), cancel)
			defer timer.Stop()
			streamed = at
			return h.saveDisks(ctx, src, save)
		})
		if err != nil {
			return nil, err
		}
		if at.IsZero() || !at.Equal(streamed) {
			return nil, errors.New("missing HA stream completion")
		}
		captured = at
		return h.metadata(at)
	})
	if publishing && !errors.Is(err, offsite.ErrPublishUnknown) {
		if cleanup := errors.Join(os.Remove(journal), storage.SyncPath(p.cfg.StateDir())); cleanup != nil {
			err = errors.Join(err, ErrHAPublishReceipt, cleanup)
		}
	}
	return info, err
}

// HABackupBinding identifies the configured series even for a running guest.
// It does not check ownership or authorize a capture.
func HABackupBinding(inst model.Instance, q vmrunner.HARequest, data json.RawMessage) (string, error) {
	var c haConfig
	if json.Unmarshal(data, &c) != nil || c.ID != inst.ID || c.Name != inst.Name || c.BackupSeries != inst.BackupSeries() || c.RootBytes != inst.RootFSSizeBytes ||
		q.Name != inst.Name || q.InstanceID != inst.ID || q.Set.ConfigHash != fmt.Sprintf("%x", sha256.Sum256(data)) {
		return "", errors.New("HA backup identity or series mismatch")
	}
	return c.Boot.BackupPolicy, nil
}

func (p *Provisioner) CheckHAOffsitePolicy(ctx context.Context, inst model.Instance, hash string) error {
	h, err := p.haOffsite(ctx, inst, nil)
	if err != nil {
		return err
	}
	return h.checkPolicy(hash)
}

func (h *haCapture) checkPolicy(hash string) error {
	if h == nil || hash == "" || hash == "none" || hash == "exclude" || h.policy != hash {
		return errors.New("HA backup policy changed or not enabled for stopped maintenance")
	}
	return nil
}

func (h *haCapture) capture(ctx context.Context, save offsite.SaveDisk) (json.RawMessage, error) {
	metadata, err := h.metadata(time.Now().UTC())
	if err != nil {
		return nil, err
	}
	return metadata, h.runner.BackupHA(ctx, h.q, func(src io.Reader) error {
		return h.saveDisks(ctx, src, save)
	})
}

func (h *haCapture) metadata(at time.Time) (json.RawMessage, error) {
	m := portableManifestFromInstance(at, h.inst)
	// The backup is a portable copy, not an authorization to reuse the
	// network identity or any local backing LV, even on an older importer.
	m.Version, m.ManagedRoot = 6, false
	m.Instance.ID, m.Instance.GuestNetwork = h.inst.ID, model.GuestNetworkExternalOnly
	m.Instance.TailscaleName, m.Instance.TailscaleIP = "", ""
	for i, d := range h.q.Disks[1:] {
		m.Volumes = append(m.Volumes, VolumeInfo{ID: d.ID, Attached: d.Attached, SizeBytes: h.q.Set.Sizes[i+1]})
	}
	metadata, err := json.Marshal(struct {
		portableManifest
		HA bool `json:"ha"`
	}{m, true})
	if err != nil {
		return nil, err
	}
	return metadata, ValidateOffsite(metadata)
}

func (h *haCapture) saveDisks(ctx context.Context, src io.Reader, save offsite.SaveDisk) error {
	for i, disk := range h.q.Disks {
		size := h.q.Set.Sizes[i]
		if err := save(offsiteKey(h.inst, disk.ID), size, func(_ context.Context, w io.Writer) error {
			_, err := io.CopyN(w, src, size)
			return err
		}); err != nil {
			return err
		}
	}
	return ctx.Err()
}
