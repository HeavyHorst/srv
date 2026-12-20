package provision

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"

	"github.com/google/uuid"
	"srv/internal/model"
	"srv/internal/storage"
)

// CheckMigrationStorage supplements import placement (which already charges
// the entire staging image) before the coordinator shuts down the source.
func (p *Provisioner) CheckMigrationStorage(ctx context.Context, name, pool string, size int64) error {
	if !validName.MatchString(name) || !validName.MatchString(pool) || size <= 0 {
		return errors.New("invalid cold migration storage request")
	}
	return p.checkRootPool(ctx, name, pool, size)
}

// importRootLV runs under the importer's payload and lifecycle locks. The
// import receipt, not the temporary stopped state required by UpdateRootFS,
// fences starts until FinalizeImport commits. MoveRootFS itself would try to
// reacquire payload and reject the incomplete receipt.
func (p *Provisioner) importRootLV(ctx context.Context, i *model.Instance, pool string, cleanup *bool) error {
	disk := filepath.Dir(i.RootFSPath)
	id, err := storage.ValidateDiskSubvolume(ctx, disk)
	if err != nil {
		return err
	}
	i.State = model.StateStopped
	if err := p.store.UpdateInstance(ctx, *i); err != nil {
		return err
	}
	m := rootMove{Instance: i.ID, Operation: uuid.NewString(), Target: pool, Size: i.RootFSSizeBytes, Image: id}
	if err := p.saveRootMove(ctx, i, m, m.From); err != nil {
		return err
	}
	*cleanup = false
	m.To, err = p.moveToLV(ctx, *i, m)
	if err != nil {
		// Cancel by operation even if the allocation response was lost.
		cancelErr := p.cancelRootMove(context.WithoutCancel(ctx), i, m, disk)
		*cleanup = cancelErr == nil
		return errors.Join(err, cancelErr)
	}
	if err := p.saveRootMove(ctx, i, m, m.To); err != nil {
		return err
	}
	if err := p.finishImportRoot(ctx, i, m); err != nil {
		return err
	}
	i.State = model.StateProvisioning
	return p.store.UpdateInstance(ctx, *i)
}

// BeginCleanup requires an empty journal. Under the lifecycle lock, the
// importing receipt still fences starts across reconciliation and admission.
func (p *Provisioner) reconcileImportRoot(ctx context.Context, i *model.Instance, dir, requestID, actor string) error {
	request, err := p.store.GetLifecycleRequest(ctx, requestID, actor)
	if err != nil {
		return err
	}
	if request.Name != i.Name || (request.Command != "delete" && request.Command != "delete-proof") ||
		(request.Phase != "admitted" && request.Phase != "failed" && request.Phase != "cancelled") {
		return errors.New("invalid import cleanup request")
	}
	current, err := p.store.GetInstance(ctx, i.Name)
	if err != nil {
		return err
	}
	disk := filepath.Join(dir, "disk")
	if current != *i || i.KindName() != model.KindVM || i.State != model.StateStopped || i.FirecrackerPID != 0 ||
		i.StartRequestID != "" || i.StartBootID != "" || i.RootFSPath != filepath.Join(disk, backupRootFSName) {
		return errors.New("unexpected interrupted import state")
	}
	var m rootMove
	if err := json.Unmarshal([]byte(i.RootFSMove), &m); err != nil {
		return err
	}
	op, err := uuid.Parse(m.Operation)
	if err != nil || op == uuid.Nil || op.String() != m.Operation || m.Instance != i.ID ||
		m.Size <= 0 || m.Size%512 != 0 || m.Size != i.RootFSSizeBytes || m.Target == "btrfs" || !validName.MatchString(m.Target) ||
		m.From != (model.RootFSBinding{}) || !m.To.Valid() || m.To != i.RootFSBinding || m.To.Managed() && m.To.Pool != m.Target ||
		m.Image.UUID == "" || m.Image.ID == "" || len(m.Digest) != 0 {
		return errors.New("invalid import rootfs move journal")
	}
	ctx, release, err := p.acquirePayload(ctx, nil)
	if err != nil {
		return err
	}
	defer release()
	if !m.To.Managed() {
		// The allocation may have completed without returning its token.
		return p.cancelRootMove(ctx, i, m, disk)
	}
	// After the switch, retain the exact claim for normal fenced release.
	return p.finishImportRoot(ctx, i, m)
}

func (p *Provisioner) finishImportRoot(ctx context.Context, i *model.Instance, m rootMove) error {
	if err := removeRootImage(ctx, filepath.Dir(i.RootFSPath), m.Image); err != nil {
		return err
	}
	return p.store.UpdateRootFS(ctx, i, m.To, "", m.Size)
}
