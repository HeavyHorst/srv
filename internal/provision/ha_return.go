package provision

import (
	"context"
	"errors"

	"srv/internal/model"
	"srv/internal/offsite"
	"srv/internal/vmrunner"
)

// SyncHAReturn uses the assigned, trusted HA freeze hook. No snapshot bytes
// cross the socket and nothing is published into the backup series.
func (p *Provisioner) SyncHAReturn(ctx context.Context, inst model.Instance, job vmrunner.HARequest, id string, round int64) (vmrunner.HADataResult, error) {
	var zero vmrunner.HADataResult
	r, ok := p.vmRunner.(interface {
		liveHARunner
		HAReturnReceipt(context.Context, vmrunner.HARequest, string, int64) (*vmrunner.HADataResult, error)
	})
	if !ok || job.Action != "precopy-reserve" || job.PreCopy == nil || job.PreCopy.Direction != "disable" ||
		job.Name != inst.Name || job.InstanceID != inst.ID || job.PreCopy.Series != inst.BackupSeries() ||
		inst.State != model.StateReady || !matchesHALiveOwner(job.PreCopy.Owner, inst) {
		return zero, errors.New("HA return requires the reserved live owner and capture runner")
	}
	prior, err := r.HAReturnReceipt(ctx, job, id, round)
	if err != nil {
		return zero, err
	}
	if prior != nil {
		return *prior, nil
	}
	schedule, err := offsite.ReadSchedule(offsite.StoresPath)
	if err != nil || schedule == nil {
		return zero, errors.Join(err, errors.New("HA return requires a freeze policy"))
	}
	a, err := schedule.Resolve(offsite.StoresPath, inst.Name)
	if err != nil || !a.Freeze {
		return zero, errors.Join(err, errors.New("HA return requires a trusted HA freeze hook"))
	}
	b := vmrunner.HALiveBackup{Binding: job, Owner: job.PreCopy.Owner, JobID: id, SeriesID: job.PreCopy.Series,
		StoreID: a.Config.StoreID, ManifestID: job.OperationID, PolicyHash: a.Hash, Slot: round}
	if _, err := CaptureHALive(ctx, r, b, inst.GuestMAC, a.Config.FreezeCommand, nil); err != nil {
		return zero, err
	}
	data, err := r.HAReturnReceipt(ctx, job, id, round)
	if err != nil || data == nil {
		return zero, errors.Join(err, errors.New("missing HA return receipt"))
	}
	return *data, nil
}
