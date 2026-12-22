package provision

import (
	"context"
	"errors"
	"fmt"

	"srv/internal/model"
	"srv/internal/store"
	"srv/internal/vmrunner"
)

type haBackupKey struct{}

// Only the initial backup runs inside a source reservation. Offline volumes
// re-enter requireExistingInstance, so check the same receipt there too.
func (p *Provisioner) checkBackupAccess(ctx context.Context, name string) error {
	op, ok := ctx.Value(haBackupKey{}).(store.HAOperation)
	if !ok {
		return p.store.CheckHAFence(ctx, name)
	}
	bound, err := p.store.HAForName(ctx, name)
	if err != nil || bound != op || op.Action != "enable" || op.Phase != "pending" || op.Step != "staging" || op.Source != p.cfg.Hostname {
		return errors.New("HA backup reservation changed")
	}
	return nil
}

func (p *Provisioner) CreateHABackup(ctx context.Context, op store.HAOperation) (BackupInfo, error) {
	current, err := p.store.HAOperation(ctx, op.ID)
	if err != nil || current != op || op.Phase != "pending" || op.Source != p.cfg.Hostname || (op.Action != "enable" && op.Action != "purge") {
		return BackupInfo{}, errors.New("HA backup requires a pending local request")
	}
	inst, err := p.requireBackupVM(ctx, op.Name)
	if err != nil || inst.ID != op.InstanceID || inst.State != model.StateStopped || inst.FirecrackerPID != 0 {
		return BackupInfo{}, errors.New("HA backup requires the same stopped VM")
	}
	if op.Action == "enable" {
		ctx = context.WithValue(ctx, haBackupKey{}, op)
	}
	return p.CreateBackup(ctx, op.Name)
}

func (p *Provisioner) VerifyHABackup(ctx context.Context, op store.HAOperation, id string, disks []vmrunner.HADisk) error {
	if op.Action == "enable" {
		ctx = context.WithValue(ctx, haBackupKey{}, op)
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
