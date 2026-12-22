package provision

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"time"

	"srv/internal/model"
	"srv/internal/offsite"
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
	if err := p.store.CheckHAFence(ctx, q.Name); err != nil {
		return vmrunner.MigrationDiskResult{}, err
	}
	// Only the local inventory can authorize the runner to open a claim.
	q.Plan = nil
	q.PackedCleanup = q.Action == "cleanup" && q.Job != nil && q.Job.Inventory != ""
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
			if q.SparseCutover {
				if q.Previous == "" || q.Action != "prepare" && q.Action != "send-disk" {
					return vmrunner.MigrationDiskResult{}, errors.New("invalid sparse final transfer")
				}
				phase = "sealed"
			}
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
		if q.Action == "prepare" && (q.PreCopy || q.Previous != "") {
			j, err := p.store.PreCopy(ctx, inst.ID)
			if err != nil || j.ID == "" || j.Confirmed != q.Previous || (!q.PreCopy && j.ID != q.Token) || (q.PreCopy && j != *q.Job) {
				return vmrunner.MigrationDiskResult{}, errors.New("pre-copy parent changed")
			}
			q.Plan, err = p.migrationPlan(inst, j)
			if err != nil {
				return vmrunner.MigrationDiskResult{}, err
			}
			if q.Plan != nil && q.Plan.Identity() != j.Inventory {
				return vmrunner.MigrationDiskResult{}, errors.New("unbound pre-copy inventory")
			}
			if q.Plan != nil {
				q.Plan.Sparse = j.Sparse && (q.PreCopy || q.SparseCutover)
			}
		}
	case "reserve-cutover", "reserve-source":
		release, err := p.payloadAdmission.Reserve(q.Cutover())
		if err != nil {
			return vmrunner.MigrationDiskResult{}, err
		}
		defer release()
	case "index-status", "index-refresh", "index-check", "index-confirmed":
		if !q.TargetIndex {
			j, err := p.store.PreCopy(ctx, q.InstanceID)
			if err != nil || j.Aborting || j.Name != q.Name || j.BlockVerify == "" || j.Inventory != q.Binding || (j.Confirmed != q.Token && !(q.Action == "index-check" && j.Pending == q.Token)) {
				return vmrunner.MigrationDiskResult{}, errors.New("pre-copy verification journal changed")
			}
		}
	case "check", "base-present", "receive-base", "receive-disk", "drop-precopy", "stage-ready":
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

// CheckOffsiteOwner runs under the instance lock. Live pre-copy alone does
// not transfer ownership, but a stopped cutover or unconfirmed import does.
func (p *Provisioner) CheckOffsiteOwner(ctx context.Context, inst model.Instance) error {
	current, err := p.requireBackupVM(ctx, inst.Name)
	if err != nil {
		return err
	}
	if current.ID != inst.ID || current.BackupSeries() != inst.BackupSeries() {
		return errors.New("offsite instance or backup series changed")
	}
	if err := p.CheckSeriesOwner(ctx, current); err != nil {
		return err
	}
	if current.RootFSMove != "" || current.StopRetryIntent() == model.StopStrictSave || current.State != model.StateReady && current.State != model.StateStopped {
		return errors.New("offsite backup requires a ready or stopped VM without pending disk or RAM changes")
	}
	if err := p.ramStateFence(current.Name); err != nil {
		return err
	}
	return p.coldDiskFence(ctx, current, false)
}

// CheckSeriesOwner allows a drill of a stored generation even when the
// current disk cannot be captured. The caller holds the instance lock.
func (p *Provisioner) CheckSeriesOwner(ctx context.Context, inst model.Instance) error {
	if inst.KindName() != model.KindVM || inst.State == model.StateDeleted || inst.State == model.StateDeleting {
		return errors.New("no active VM for backup series")
	}
	return p.liveMigrationFence(ctx, inst)
}

func (p *Provisioner) stoppedMigrationFence(ctx context.Context, inst model.Instance) error {
	if err := p.store.CheckHAFence(ctx, inst.Name); err != nil {
		return err
	}
	return p.checkMigrationOwnership(ctx, inst)
}

func (p *Provisioner) checkMigrationOwnership(ctx context.Context, inst model.Instance) error {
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
	if err == nil && r.MigrationPeer != "" && (r.BackupSeriesID == "" || inst.BackupSeriesID != r.BackupSeriesID) {
		return fmt.Errorf("instance %q is fenced by unconfirmed migration ownership", name)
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
	case "released":
		switch command {
		case "complete":
			return "completed", nil
		case "recover":
			return "aborted", nil
		}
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
	if err := p.store.CheckHAFence(ctx, name); err != nil {
		return model.Migration{}, err
	}
	if _, err := p.AttachedVolumes(name); err != nil {
		return model.Migration{}, err
	}
	opts := ImportOptions{}
	if len(options) > 0 {
		opts = options[0]
	}
	if opts.SparseCutover && generation == "" {
		return model.Migration{}, errors.New("sparse cutover requires pre-copy")
	}
	// Store verification can wait on remote I/O. Hold the instance lock,
	// not host-wide runtime admission, while checking the target assignment.
	binding, err := offsite.BindingFor(ctx, name)
	if err != nil {
		return model.Migration{}, err
	}
	if binding != opts.OffsiteBinding {
		return model.Migration{}, errors.New("offsite store or policy mismatch; source not prepared")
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
	if opts.Storage != "" && inst.KindName() != model.KindVM {
		return model.Migration{}, errors.New("--storage requires VM migration")
	}
	if inst.RootFSBinding.Managed() && opts.Storage == "" {
		return model.Migration{}, errors.New("managed root requires migration with --storage POOL or --storage btrfs")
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
		if opts.SparseCutover && m.Phase != "aborted" {
			return m, errors.New("sparse cutover already started; inspect migration status")
		}
		next, err := migrationTransition(m.Phase, "prepare")
		if err != nil {
			return m, err
		}
		newAttempt = next != m.Phase
		if newAttempt {
			if m.Token == token {
				return m, errors.New("recovered migration requires a fresh token")
			}
		} else if m.Token != token || m.Target != target || m.MemoryPoolName != opts.MemoryPoolName || m.FixedMemory != opts.FixedMemory || m.Storage != opts.Storage || m.OffsiteBinding != binding {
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
			if err != nil || j.ID != token || j.Target != target || j.Confirmed != generation || !j.Phase().CanCutover() || j.StartID != inst.StartRequestID || inst.State != model.StateReady || j.Pool != opts.MemoryPoolName || j.Fixed != opts.FixedMemory || j.Storage != opts.Storage {
				return m, errors.New("pre-copy changed before cutover")
			}
			if err := p.liveMigrationFence(ctx, inst); err != nil {
				return m, err
			}
			plan, err := p.migrationPlan(inst, j)
			if err != nil {
				return m, err
			}
			if opts.SparseCutover {
				if plan == nil || !j.Sparse || j.Generation < 2 || j.Interval != 0 || !freshConfirmation(j.ConfirmedAt, time.Now()) || !validAcknowledgement(j.Sample) || j.Sample.PackWrites < 0 {
					return m, errors.New("sparse cutover needs a fresh confirmed pack delta")
				}
			}
			if plan != nil {
				if j.Inventory == "" {
					return m, errors.New("pre-copy disk set changed before cutover")
				}
				q := vmrunner.MigrationDiskRequest{Action: "check", DirectBtrfs: true, BoundReceipts: true, Name: name, InstanceID: inst.ID, Token: token, Previous: generation, Plan: plan}
				q.SparseCutover = opts.SparseCutover
				q.EstimatedBytes = min(plan.Size, max(j.Sample.PackWrites, j.Sample.Bytes))
				if _, err := p.migrationDiskRPC(ctx, q, nil, nil); err != nil {
					return m, fmt.Errorf("source cutover capacity: %w", err)
				}
			}
			if err := p.checkDowntime(inst, &j); err != nil {
				return m, err
			}
			if j.Inventory != "" && j.BlockVerify != "" {
				check := vmrunner.MigrationDiskRequest{Action: "index-check", PreCopy: true, Name: name, InstanceID: inst.ID, Token: generation, Binding: j.Inventory, VerifyReserve: j.VerifyWindow()}
				if _, err := p.migrationDiskRPC(ctx, check, nil, nil); err != nil {
					return m, fmt.Errorf("source cutover verification: %w", err)
				}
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
		m.Storage = opts.Storage
		m.OffsiteBinding = binding
		if opts.SparseCutover {
			m.Phase = "stopping"
		}
		if err := p.store.PutMigration(ctx, m); err != nil {
			return m, err
		}
	}
	if err := p.resolveRuntime(ctx, &inst); err != nil {
		return m, err
	}
	if inst.State != model.StateStopped || inst.FirecrackerPID != 0 {
		if !newAttempt {
			// A replay cannot renew the other host's admission, even if the
			// caller omits the generation from the retried request.
			j, err := p.store.PreCopy(ctx, inst.ID)
			if err != nil {
				return m, err
			}
			if j.Inventory != "" {
				return m, errors.New("interrupted packed cutover; recover and repeat admission before stopping")
			}
		}
		inst, err = p.StopWithOptions(ctx, name, StopOptions{migrationToken: token})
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
	cutover := vmrunner.SourceCutover(inst.Name, inst.ID, token, opts.MigrationPeer)
	hydrateErr := p.hydrateForCutover(ctx, inst, &cutover)
	p.admissionMu.Lock()
	if hydrateErr != nil {
		return m, hydrateErr
	}
	if opts.SparseCutover {
		m.Phase = "sealed"
		return m, p.store.TransitionMigration(ctx, inst.ID, token, "stopping", m.Phase)
	}
	m.Phase = "prepared"
	return m, p.store.PutMigration(ctx, m)
}

// ReleaseSparseMigration runs under the instance lock after the coordinator
// checked the private target receipt. The key never leaves here on failure.
func (p *Provisioner) ReleaseSparseMigration(ctx context.Context, q vmrunner.MigrationDiskRequest) error {
	if err := p.store.CheckHAFence(ctx, q.Name); err != nil {
		return err
	}
	m, err := p.MigrationStatus(ctx, q.Name)
	if err != nil {
		return err
	}
	j, err := p.store.PreCopy(ctx, m.InstanceID)
	d := q.Transfer
	if err != nil || !j.Sparse || m.Token != j.ID || m.Token != q.Token || m.Phase != "sealed" || m.InstanceID != q.InstanceID || m.Target != j.Target || d.SetID != j.Inventory || d.Previous != j.Confirmed || d.Disk.ID != m.Token || d.ReleaseHash == "" {
		return errors.New("sparse final generation or source fence changed")
	}
	check := vmrunner.MigrationDiskRequest{Action: "release-key", Name: q.Name, InstanceID: m.InstanceID, Token: m.Token, Transfer: d}
	result, err := p.migrationDiskRPC(ctx, check, nil, nil)
	if err != nil {
		return err
	}
	if !d.AllowsRelease(result.ReleaseKey) {
		return errors.New("invalid sparse release binding")
	}
	return p.store.TransitionMigration(ctx, m.InstanceID, m.Token, "sealed", "released")
}

// FinishMigration never starts a runtime. Recovery confirmation is checked by
// the service; callers must independently establish the destination is gone.
func (p *Provisioner) FinishMigration(ctx context.Context, name, token string, recoverSource bool) (model.Migration, error) {
	p.admissionMu.Lock()
	defer p.admissionMu.Unlock()
	if err := p.store.CheckHAFence(ctx, name); err != nil {
		return model.Migration{}, err
	}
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
