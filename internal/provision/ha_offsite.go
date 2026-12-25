package provision

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"srv/internal/model"
	"srv/internal/offsite"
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
}

// The caller holds the instance lock. Never consult the old local disk layout,
// which may be stale on the original owner and absent after a handoff.
func (p *Provisioner) haOffsite(ctx context.Context, expected model.Instance, freeze []string) (*haCapture, error) {
	op, err := p.localHA(ctx, expected)
	if err != nil || op.ID == "" {
		return nil, err
	}
	inst, err := p.requireBackupVM(ctx, expected.Name)
	if err != nil || inst.ID != expected.ID || inst.BackupSeries() != expected.BackupSeries() || inst.State != model.StateStopped || inst.FirecrackerPID != 0 || inst.StopSaveState || inst.RootFSMove != "" {
		return nil, errors.New("HA backup requires the same stopped owner in a maintenance window")
	}
	if len(freeze) != 0 {
		return nil, ErrFreezeStopped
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
	m := portableManifestFromInstance(time.Now().UTC(), h.inst)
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
	if err := ValidateOffsite(metadata); err != nil {
		return nil, err
	}
	err = h.runner.BackupHA(ctx, h.q, func(src io.Reader) error {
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
	})
	return metadata, err
}
