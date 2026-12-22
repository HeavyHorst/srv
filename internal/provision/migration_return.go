package provision

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/google/uuid"

	"srv/internal/model"
	"srv/internal/vmrunner"
)

// The runner request is persisted on the instance before dispatch. Deriving
// it from the immutable job lets recovery recognize only this one boot.
func migrationReturnID(j model.PreCopy) string {
	return uuid.NewSHA1(uuid.NameSpaceURL, []byte("srv:return:"+j.InstanceID+":"+j.ID+":"+j.StartID)).String()
}

// ReturnSparseMigration requires the coordinator's authorization and the
// service instance lock throughout, including the normal boot admission path.
func (p *Provisioner) ReturnSparseMigration(ctx context.Context, name, token string) (model.Migration, error) {
	return p.returnSparseMigration(ctx, name, token, false)
}

// RepairSparseReturn requires direct admin authorization and the instance lock.
// It can retire a consumed return attempt, but must never dispatch a boot.
func (p *Provisioner) RepairSparseReturn(ctx context.Context, name, token string) (model.Migration, error) {
	return p.returnSparseMigration(ctx, name, token, true)
}

func (p *Provisioner) returnSparseMigration(ctx context.Context, name, token string, repair bool) (model.Migration, error) {
	if err := p.store.CheckHAFence(ctx, name); err != nil {
		return model.Migration{}, err
	}
	inst, err := p.store.GetInstance(ctx, name)
	if err != nil {
		return model.Migration{}, err
	}
	m, err := p.store.GetMigration(ctx, inst.ID)
	if err != nil {
		return m, err
	}
	if token == "" || m.Token != token {
		return m, errors.New("migration token mismatch")
	}
	switch m.Phase {
	case "aborted":
		return m, nil // Lost reply, possibly after cleanup or another local start.
	case "stopping", "sealed", "returning":
	default:
		return m, fmt.Errorf("cannot return migration in phase %q", m.Phase)
	}
	j, err := p.store.PreCopy(ctx, inst.ID)
	if err != nil {
		return m, err
	}
	if !m.WasRunning || inst.KindName() != model.KindVM || inst.StopSaveState || inst.StartBootID == "" ||
		!j.Sparse || j.ID != token || j.Name != name || j.Target != m.Target || j.StartID == "" ||
		!j.Phase().CanCutover() || j.Inventory == "" || !j.DiskSets {
		return m, errors.New("sparse migration source binding changed")
	}
	if inst.StartRequestID != j.StartID && (m.Phase != "returning" || inst.StartRequestID != migrationReturnID(j)) {
		return m, errors.New("migration source start changed")
	}
	// Stop persists StateStopping before submitting the RPC. Only an untouched
	// ready instance with a confirmed live receipt proves no stop was sent.
	noStop := m.Phase == "stopping" && inst.State == model.StateReady
	if repair {
		if m.Phase != "returning" || inst.StartRequestID != migrationReturnID(j) {
			return m, errors.New("no consumed local return attempt to repair")
		}
		if err := p.repairAbsentReturn(ctx, inst, j); err != nil {
			return m, err
		}
	} else if noStop {
		result, err := p.startResult(ctx, inst)
		if err != nil {
			return m, err
		}
		if result.Outcome != vmrunner.StartRunning || result.PID <= 0 || result.PID != inst.FirecrackerPID {
			return m, errStartUncertain
		}
	} else {
		if m.Phase != "returning" {
			if err := p.store.TransitionMigration(ctx, inst.ID, token, m.Phase, "returning"); err != nil {
				return m, err
			}
			m.Phase = "returning"
		}
		if err := p.returnOriginalVM(ctx, inst, j); err != nil {
			return m, err
		}
	}
	m.ReturnOutcome = "restarted locally"
	if repair {
		m.ReturnOutcome = "local return attempt fenced by admin, source stopped"
	} else if noStop {
		m.ReturnOutcome = "aborted without stopping"
	}
	// Persist the result with the terminal fence, even if the reply is lost.
	if err := p.store.FinishMigrationReturn(ctx, m); err != nil {
		return m, err
	}
	m.Phase = "aborted"
	p.recordEvent(inst.ID, "migration", m.ReturnOutcome, nil)
	return m, nil
}

func (p *Provisioner) repairAbsentReturn(ctx context.Context, inst model.Instance, j model.PreCopy) error {
	switch inst.State {
	case model.StateStopped, model.StateProvisioning, model.StateAwaitingGuest, model.StateAwaitingTailnet, model.StateReady:
	default:
		return fmt.Errorf("cannot repair local return in state %q", inst.State)
	}
	if _, err := p.migrationPlan(inst, j); err != nil {
		return err
	}
	// Resolve fences a delayed dispatch. Independently require a vacant
	// runtime (including the runner's cgroup).
	result, err := p.startResult(ctx, inst)
	if err != nil || result.Outcome != vmrunner.StartAbsent || result.PID != 0 || processExists(inst.FirecrackerPID) {
		return errors.Join(errStartUncertain, err)
	}
	proof, ok := p.vmRunner.(interface {
		VerifyInstanceIdle(context.Context, string) error
	})
	if !ok {
		return errStartUncertain
	}
	if err := proof.VerifyInstanceIdle(ctx, inst.Name); err != nil {
		return errors.Join(errStartUncertain, err)
	}
	if _, err := p.finishStoppedInstance(ctx, inst); err != nil {
		return err
	}
	// Earlier reconciliation may have queued an automatic restart on exit.
	_, err = p.store.CancelRestart(ctx, inst.ID)
	return err
}

func (p *Provisioner) returnOriginalVM(ctx context.Context, inst model.Instance, j model.PreCopy) error {
	if _, err := p.migrationPlan(inst, j); err != nil {
		return err
	}
	if err := p.resolveRuntime(ctx, &inst); err != nil {
		return err
	}
	if inst.StartRequestID == migrationReturnID(j) {
		// Never submit a second boot, even if the first exited or the runner
		// fenced the persisted request before it arrived.
		if inst.FirecrackerPID <= 0 {
			return fmt.Errorf("local return boot absent; source remains fenced; source admin can run migration return %s %s --repair", inst.Name, j.ID)
		}
		switch inst.State {
		case model.StateAwaitingGuest:
			var err error
			inst, err = p.waitForHostOnlyReadiness(ctx, inst)
			if err != nil {
				return err
			}
		case model.StateAwaitingTailnet:
			if _, err := p.reconcileLateTailnetJoin(ctx, &inst); err != nil {
				return err
			}
		}
	} else {
		if inst.FirecrackerPID != 0 {
			return errors.New("migration stop not confirmed; source remains fenced")
		}
		if inst.State == model.StateStopping {
			var err error
			inst, err = p.finishStoppedInstance(ctx, inst)
			if err != nil {
				return err
			}
		}
		if inst.State != model.StateStopped {
			return errors.New("migration source is not stopped")
		}
		// Cleanup takes the runner's source flock, draining any final pack
		// writer even when the prepare RPC disconnected. Never restore a pack.
		q := vmrunner.MigrationDiskRequest{Action: "cleanup", Name: j.Name, InstanceID: j.InstanceID, Token: j.ID, PackedCleanup: true}
		if _, err := p.migrationDiskRPC(ctx, q, nil, nil); err != nil {
			return fmt.Errorf("drain final migration pack: %w", err)
		}
		var err error
		inst, err = p.startWithOptions(ctx, inst.Name, StartOptions{DiscardState: true}, &j)
		if err != nil {
			return err
		}
	}
	if inst.State != model.StateReady || inst.StartRequestID != migrationReturnID(j) {
		return errors.New("local return boot not ready")
	}
	return nil
}

// The only exception to the normal migration fence is an unconsumed return
// of the original, stopped VM. Keep all other fences and forbid hydration or
// legacy disk conversion on this path.
func (p *Provisioner) startMigrationFence(ctx context.Context, inst model.Instance, j *model.PreCopy) error {
	if j == nil {
		if err := p.upgradeFence(inst.Name); err != nil {
			return err
		}
		return p.checkMigrationOwnership(ctx, inst)
	}
	if err := p.store.CheckHAFence(ctx, inst.Name); err != nil {
		return err
	}
	m, err := p.store.GetMigration(ctx, inst.ID)
	if err != nil {
		return err
	}
	if m.Phase != "returning" || !m.WasRunning || m.Token != j.ID || inst.ID != j.InstanceID ||
		inst.StartRequestID != j.StartID || inst.State != model.StateStopped || inst.FirecrackerPID != 0 {
		return errors.New("local return start no longer authorized")
	}
	if err := p.upgradeFence(inst.Name); err != nil {
		return err
	}
	if err := p.store.CheckCleanupFence(ctx, inst.ID); err != nil {
		return err
	}
	r, err := p.store.GetImportReceipt(ctx, inst.ID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil && r.Phase != "imported" {
		return errors.New("incomplete import blocks local return")
	}
	if err := p.ramStateFence(inst.Name); err != nil {
		return err
	}
	if err := p.coldDiskFence(ctx, inst, false); err != nil {
		return err
	}
	dir, err := p.instanceDir(inst.Name)
	if err != nil {
		return err
	}
	if err := absentPath(filepath.Join(dir, "disk-migration.json")); err != nil {
		return err
	}
	if !inst.RootFSBinding.Managed() {
		info, err := os.Lstat(inst.RootFSPath)
		if err != nil {
			return err
		}
		if inst.RootFSPath != filepath.Join(dir, "disk", "rootfs.img") || !info.Mode().IsRegular() ||
			info.Size() != inst.RootFSSizeBytes || info.Sys().(*syscall.Stat_t).Nlink != 1 {
			return errors.New("original migration root image changed")
		}
	}
	return nil
}
