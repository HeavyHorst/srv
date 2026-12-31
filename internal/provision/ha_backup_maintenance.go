package provision

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"srv/internal/model"
	"srv/internal/vmrunner"
)

// CheckHABackupMaintenance requires the instance lock. A live probe attests
// the running boot and bound disks, not the files for a future guest start.
// Without a manifest ID it cannot reserve a capture or change the guest.
func (p *Provisioner) CheckHABackupMaintenance(ctx context.Context, expected model.Instance, storeID, hash string) error {
	if p.HAPublicationPending(storeID, expected.BackupSeries()) {
		return errors.New("unresolved HA manifest publication")
	}
	h, err := p.inspectHABackupOwner(ctx, expected, haMaintenance)
	if err != nil {
		return err
	}
	if err := h.checkPolicy(hash); err != nil {
		return err
	}
	if h.owner == nil {
		return nil // The stopped path already probed the runner.
	}
	probe := vmrunner.HALiveBackup{Binding: h.q, Owner: *h.owner, JobID: uuid.NewString(), SeriesID: h.inst.BackupSeries(), StoreID: storeID, PolicyHash: hash}
	r, ok := p.vmRunner.(liveHARunner)
	if !ok {
		return errors.New("runner lacks HA live backup support")
	}
	if _, _, err := r.ProbeHALive(ctx, probe); err != nil {
		return errors.New("runner cannot confirm synchronized live HA owner")
	}
	return nil
}
