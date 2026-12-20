package provision

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"

	"srv/internal/model"
	"srv/internal/storage"
	"srv/internal/vmrunner"
)

func (p *Provisioner) acquirePayload(ctx context.Context, native *storage.Cutover) (context.Context, func(), error) {
	leave, err := p.payloadAdmission.Enter(native)
	if err != nil {
		return ctx, nil, err
	}
	ctx, release, err := storage.AcquirePayload(ctx, p.cfg.DataDirAbs())
	if err != nil {
		leave()
		return ctx, nil, err
	}
	return ctx, func() { release(); leave() }, nil
}

func (p *Provisioner) migrationDiskRPC(ctx context.Context, q vmrunner.MigrationDiskRequest, in io.Reader, out io.Writer) (vmrunner.MigrationDiskResult, error) {
	runner, ok := p.vmRunner.(interface {
		MigrationDisk(context.Context, vmrunner.MigrationDiskRequest, io.Reader, io.Writer) (vmrunner.MigrationDiskResult, error)
	})
	if !ok {
		return vmrunner.MigrationDiskResult{}, errors.New("runner does not support native migration")
	}
	return runner.MigrationDisk(ctx, q, in, out)
}

// The service binds the disk under its instance lock before releasing live
// transfers. The final generation requires the durable fence and its token.
func (p *Provisioner) TransferMigrationDisk(ctx context.Context, q vmrunner.MigrationDiskRequest, in io.Reader, out io.Writer) (vmrunner.MigrationDiskResult, error) {
	switch q.Action {
	case "prepare", "send-base", "send-disk", "cleanup":
		var inst model.Instance
		var err error
		if q.PreCopy && q.Action == "cleanup" && q.Job != nil && q.Job.Aborting {
			// The service verified the cancelled journal, not the current VM.
			break
		}
		if q.PreCopy {
			inst, err = p.store.GetInstance(ctx, q.Name)
			if err != nil {
				return vmrunner.MigrationDiskResult{}, err
			}
			if inst.ID != q.InstanceID || inst.KindName() != model.KindVM {
				return vmrunner.MigrationDiskResult{}, errors.New("pre-copy requires the original VM")
			}
			j, err := p.store.PreCopy(ctx, inst.ID)
			if err != nil || q.Job == nil || j.ID == "" || j != *q.Job || j.Aborting || q.Token == "" {
				return vmrunner.MigrationDiskResult{}, errors.New("pre-copy journal changed")
			}
			if q.Action == "cleanup" {
				if j.Phase() != model.PreCopyPruning || j.Retired != q.Token {
					return vmrunner.MigrationDiskResult{}, errors.New("generation is not retired")
				}
			} else {
				if j.Phase() != model.PreCopySyncing || inst.State != model.StateReady || j.Pending != q.Token || j.Confirmed != q.Previous || j.StartID != inst.StartRequestID {
					return vmrunner.MigrationDiskResult{}, errors.New("pre-copy round or VM start changed")
				}
				if err := p.liveMigrationFence(ctx, inst); err != nil {
					return vmrunner.MigrationDiskResult{}, err
				}
			}
		} else {
			phase := "prepared"
			if q.Action == "cleanup" {
				// The source may already be a tombstone after the target boot.
				// Only the completed transfer owns this private snapshot.
				phase = "completed"
				inst, err = p.store.GetInstance(ctx, q.Name)
			} else {
				inst, err = p.requireStoppedInstance(ctx, q.Name)
			}
			if err != nil {
				return vmrunner.MigrationDiskResult{}, err
			}
			m, err := p.store.GetMigration(ctx, inst.ID)
			if err != nil {
				return vmrunner.MigrationDiskResult{}, err
			}
			if inst.ID != q.InstanceID || m.Token != q.Token || m.Phase != phase {
				return vmrunner.MigrationDiskResult{}, fmt.Errorf("native transfer requires the matching %s migration", phase)
			}
		}
	case "reserve-cutover":
		release, err := p.payloadAdmission.Reserve(q.Cutover())
		if err != nil {
			return vmrunner.MigrationDiskResult{}, err
		}
		defer release()
	case "check", "base-present", "receive-base", "receive-disk", "drop-precopy":
	default:
		return vmrunner.MigrationDiskResult{}, errors.New("unsupported native transfer action")
	}
	q.Job = nil
	result, err := p.migrationDiskRPC(ctx, q, in, out)
	if err == nil && !q.PreCopy && q.Previous == "" && (q.Action == "prepare" || q.Action == "cleanup") {
		err = p.store.SetColdTransferSnapshot(ctx, q.InstanceID, q.Token, q.Action == "prepare")
	}
	return result, err
}

func (p *Provisioner) MigrationStatus(ctx context.Context, name string) (model.Migration, error) {
	inst, err := p.store.GetInstance(ctx, name)
	if err != nil {
		return model.Migration{}, err
	}
	return p.store.GetMigration(ctx, inst.ID)
}

func (p *Provisioner) migrationFence(ctx context.Context, name string) error {
	if err := p.upgradeFence(name); err != nil {
		return err
	}
	return p.migrationOnlyFence(ctx, name)
}

func (p *Provisioner) migrationOnlyFence(ctx context.Context, name string) error {
	inst, err := p.store.GetInstance(ctx, name)
	if err != nil {
		return err
	}
	if err := p.store.CheckPreCopyFence(ctx, inst.ID); err != nil {
		return err
	}
	return p.stoppedMigrationFence(ctx, inst)
}

func (p *Provisioner) liveMigrationFence(ctx context.Context, inst model.Instance) error {
	if err := p.upgradeFence(inst.Name); err != nil {
		return err
	}
	return p.stoppedMigrationFence(ctx, inst)
}

func (p *Provisioner) stoppedMigrationFence(ctx context.Context, inst model.Instance) error {
	name := inst.Name
	if err := p.store.CheckCleanupFence(ctx, inst.ID); err != nil {
		return err
	}
	r, err := p.store.GetImportReceipt(ctx, inst.ID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil && r.Phase != "imported" {
		return fmt.Errorf("instance %q is fenced by incomplete import", name)
	}
	m, err := p.MigrationStatus(ctx, name)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if m.Phase != "aborted" {
		return fmt.Errorf("instance %q is fenced by migration (%s)", name, m.Phase)
	}
	return nil
}

// migrationTransition decides commands against an existing source journal.
// Returning the current phase is a replay, except preparing resumes the work.
func migrationTransition(phase, command string) (string, error) {
	switch phase {
	case "preparing", "prepared":
		switch command {
		case "prepare":
			return phase, nil
		case "recover":
			return "aborted", nil
		case "complete":
			if phase == "prepared" {
				return "completed", nil
			}
		}
	case "completed":
		switch command {
		case "prepare", "complete":
			return phase, nil
		case "recover":
			return "", errors.New("completed migration cannot be aborted; delete the source instead")
		}
	case "aborted":
		switch command {
		case "prepare":
			return "preparing", nil // New attempt; caller requires a fresh token.
		case "recover":
			return phase, nil
		}
	default:
		return "", fmt.Errorf("unknown migration phase %q", phase)
	}
	return "", fmt.Errorf("cannot %s migration in phase %q", command, phase)
}

// PrepareMigration requires the caller's instance lock. Admission serializes the
// durable fence with runtime admission; a failed/cancelled stop leaves it fenced.
func (p *Provisioner) PrepareMigration(ctx context.Context, name, target, token string, options ...ImportOptions) (model.Migration, error) {
	return p.prepareMigration(ctx, name, target, token, "", options...)
}

func (p *Provisioner) PreparePreCopy(ctx context.Context, name, target, token, generation string, opts ImportOptions) (model.Migration, error) {
	return p.prepareMigration(ctx, name, target, token, generation, opts)
}

func (p *Provisioner) prepareMigration(ctx context.Context, name, target, token, generation string, options ...ImportOptions) (model.Migration, error) {
	if _, err := p.AttachedVolumes(name); err != nil {
		return model.Migration{}, err
	}
	opts := ImportOptions{}
	if len(options) > 0 {
		opts = options[0]
	}
	p.admissionMu.Lock()
	defer p.admissionMu.Unlock()
	inst, err := p.store.GetInstance(ctx, name)
	if err != nil {
		return model.Migration{}, err
	}
	if target == "" || token == "" || inst.State == model.StateDeleted || inst.State == model.StateDeleting {
		return model.Migration{}, fmt.Errorf("invalid migration source, target or token")
	}
	if inst.RootFSMove != "" {
		return model.Migration{}, rootPending(inst)
	}
	if opts.Storage != "" && (generation != "" || inst.KindName() != model.KindVM) {
		return model.Migration{}, errors.New("--storage requires cold VM migration")
	}
	if inst.RootFSBinding.Managed() && opts.Storage == "" {
		return model.Migration{}, errors.New("managed root requires cold migration with --storage POOL or --storage btrfs")
	}
	if err := opts.Validate(inst.UsesMemoryPool()); err != nil {
		return model.Migration{}, err
	}
	m, err := p.store.GetMigration(ctx, inst.ID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return m, err
	}
	newAttempt := errors.Is(err, sql.ErrNoRows)
	if !newAttempt {
		next, err := migrationTransition(m.Phase, "prepare")
		if err != nil {
			return m, err
		}
		newAttempt = next != m.Phase
		if newAttempt {
			if m.Token == token {
				return m, errors.New("recovered migration requires a fresh token")
			}
		} else if m.Token != token || m.Target != target || m.MemoryPoolName != opts.MemoryPoolName || m.FixedMemory != opts.FixedMemory {
			return m, errors.New("migration already exists with different token, target or recovery outcome")
		} else if next != "preparing" {
			return m, nil
		}
	}
	// Before the runner accepts a strict save there is no RAM manifest yet.
	// Neither a new migration nor a retry may replace it with a plain stop.
	if inst.StopRetryIntent() == model.StopStrictSave {
		return m, errors.New("finish pending RAM save before migration")
	}
	if err := p.ramStateFence(name); err != nil {
		return m, err
	}
	if newAttempt {
		if generation != "" {
			j, err := p.store.PreCopy(ctx, inst.ID)
			if err != nil || j.ID != token || j.Target != target || j.Confirmed != generation || !j.Phase().CanCutover() || j.StartID != inst.StartRequestID || inst.State != model.StateReady || j.Pool != opts.MemoryPoolName || j.Fixed != opts.FixedMemory {
				return m, errors.New("pre-copy changed before cutover")
			}
			if err := p.checkDowntime(inst, j); err != nil {
				return m, err
			}
			if err := p.liveMigrationFence(ctx, inst); err != nil {
				return m, err
			}
		} else if err := p.migrationFence(ctx, name); err != nil {
			return m, err
		}
		pending, err := p.store.HasExecutingOrbCacheStop(ctx, inst.Name, inst.StartRequestID, inst.StartBootID)
		if err != nil {
			return m, err
		}
		if pending {
			// A migration fence would prevent the original stop from resuming.
			return m, errors.New("resume the original cache stop before preparing migration")
		}
		bindings, err := p.store.ListInstanceIntegrations(ctx, inst.ID)
		if err != nil {
			return m, err
		}
		if len(bindings) != 0 {
			return m, fmt.Errorf("migration of integrations is not supported")
		}
		m = model.Migration{InstanceID: inst.ID, Token: token, Target: target, WasRunning: inst.State == model.StateReady || inst.State == model.StateAwaitingTailnet || instanceHasActiveRuntime(inst), Phase: "preparing"}
		m.MemoryPoolName, m.FixedMemory = opts.MemoryPoolName, opts.FixedMemory
		if err := p.store.PutMigration(ctx, m); err != nil {
			return m, err
		}
	}
	if err := p.resolveRuntime(ctx, &inst); err != nil {
		return m, err
	}
	if inst.State != model.StateStopped || inst.FirecrackerPID != 0 {
		inst, err = p.Stop(ctx, name)
		if err != nil {
			return m, err
		}
	}
	if err := p.ramStateFence(name); err != nil {
		return m, err
	}
	// The lifecycle lock and durable migration fence span hydration and transfer
	// preparation, so retention cannot evict the restored disk between commands.
	// Import/delete acquire payload before admission, so release admission while
	// the runner waits for payload and downloads the disk.
	p.admissionMu.Unlock()
	hydrateErr := p.hydrateColdDisk(ctx, inst)
	p.admissionMu.Lock()
	if hydrateErr != nil {
		return m, hydrateErr
	}
	m.Phase = "prepared"
	return m, p.store.PutMigration(ctx, m)
}

// FinishMigration never starts a runtime. Recovery confirmation is checked by
// the service; callers must independently establish the destination is gone.
func (p *Provisioner) FinishMigration(ctx context.Context, name, token string, recoverSource bool) (model.Migration, error) {
	p.admissionMu.Lock()
	defer p.admissionMu.Unlock()
	m, err := p.MigrationStatus(ctx, name)
	if err != nil {
		return m, err
	}
	if m.Token != token {
		return m, fmt.Errorf("migration token mismatch")
	}
	command := "complete"
	if recoverSource {
		command = "recover"
	}
	next, err := migrationTransition(m.Phase, command)
	if err != nil || next == m.Phase {
		return m, err
	}
	m.Phase = next
	return m, p.store.PutMigration(ctx, m)
}
