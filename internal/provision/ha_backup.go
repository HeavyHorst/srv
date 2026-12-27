package provision

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"srv/internal/model"
	"srv/internal/store"
	"srv/internal/vmrunner"
)

func (p *Provisioner) requireHABackup(ctx context.Context, op store.HAOperation) error {
	current, err := p.store.HAOperation(ctx, op.ID)
	if err != nil || current != op || op.Phase != "pending" || op.Source != p.cfg.Hostname || op.Action != "purge" || op.Step != "retired" {
		return errors.New("HA backup requires a pending local purge")
	}
	inst, err := p.requireBackupVM(ctx, op.Name)
	if err != nil || inst.ID != op.InstanceID || inst.State != model.StateStopped || inst.FirecrackerPID != 0 {
		return errors.New("HA backup requires the same stopped VM")
	}
	return nil
}

func (p *Provisioner) CreateHABackup(ctx context.Context, op store.HAOperation) (BackupInfo, error) {
	if err := p.requireHABackup(ctx, op); err != nil {
		return BackupInfo{}, err
	}
	return p.CreateBackup(ctx, op.Name)
}

func (p *Provisioner) VerifyHABackup(ctx context.Context, op store.HAOperation, id string, disks []vmrunner.HADisk) error {
	if err := p.requireHABackup(ctx, op); err != nil {
		return err
	}
	var binding struct {
		Backup string `json:"backup"`
	}
	if id == "" || json.Unmarshal([]byte(op.Payload), &binding) != nil || binding.Backup != id {
		return errors.New("HA verification requires the backup recorded for this purge")
	}
	if len(disks) == 0 {
		return errors.New("HA verification requires the retired disk set")
	}
	return p.verifyInstanceBackup(ctx, op.Name, id, disks)
}

func (m backupManifest) checkHADisks(want []vmrunner.HADisk) error {
	got := m.backupDisks()
	if len(got) != len(want) {
		return errors.New("backup does not cover the HA disk set")
	}
	for i, d := range got {
		if d.ID != want[i].ID || d.Size != want[i].Block.SizeBytes {
			return fmt.Errorf("backup does not match HA disk %q", want[i].ID)
		}
	}
	return nil
}
