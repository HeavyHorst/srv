package provision

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"os"
	"time"

	"github.com/google/uuid"
	"srv/internal/model"
	"srv/internal/vmrunner"
)

const bulkSampleBytes = 1 << 20

func validBulkSample(s model.PreCopySample) bool {
	return s.Bytes >= bulkSampleBytes && s.Transfer > 0 && s.Elapsed >= s.Transfer
}

func freshConfirmation(at string, now time.Time) bool {
	confirmed, err := time.Parse(time.RFC3339Nano, at)
	return err == nil && !confirmed.After(now) && now.Sub(confirmed) <= time.Minute
}

func preCopyAllowed(phase model.PreCopyPhase, action string) bool {
	switch action {
	case "pre-create":
		return phase == model.PreCopyInitializing
	case "pre-sync":
		return phase.Active() && phase != model.PreCopyPruning
	case "pre-confirm":
		return phase == model.PreCopySyncing
	case "pre-prune":
		return phase == model.PreCopyPruning
	case "pre-pause":
		return phase.Active()
	case "pre-abort":
		return true // An admin can retire a malformed job without losing its tokens.
	case "pre-remove":
		return phase == model.PreCopyAborting || phase == model.PreCopyCompleted
	}
	return false
}

// AdvancePreCopy runs under the service instance lock. Every transition checks
// the frontend's last observation so a delayed acknowledgement cannot promote
// a superseded snapshot or dispose of another job's parent.
func (p *Provisioner) AdvancePreCopy(ctx context.Context, inst model.Instance, action string, seen model.PreCopy, sample *model.PreCopySample) (model.PreCopy, error) {
	var j model.PreCopy
	var err error
	if seen.Aborting || action == "pre-abort" {
		j, err = p.store.PreCopyByID(ctx, seen.ID)
		if err == nil && (j.InstanceID != inst.ID || seen.Aborting && !j.Aborting) {
			return model.PreCopy{}, errors.New("no matching pre-copy cleanup")
		}
		if err == nil && action == "pre-abort" && j.Aborting {
			return j, nil // Completion already retired this job atomically.
		}
	} else {
		j, err = p.store.PreCopy(ctx, inst.ID)
	}
	if err != nil {
		return j, err
	}
	if action == "pre-status" {
		if j.ID == "" {
			return j, errors.New("no pre-copy job")
		}
		return j, nil
	}
	if action == "pre-create" {
		if err := requireImageRoot(inst); err != nil {
			return j, err
		}
		if j.ID != "" || seen.InstanceID != inst.ID || seen.Target == "" || inst.KindName() != model.KindVM || inst.StartRequestID == "" {
			return j, errors.New("pre-copy already exists or source is not a bound VM")
		}
		if seen.Interval < 0 || seen.Budget < 0 || seen.Bandwidth < 0 {
			return j, errors.New("invalid pre-copy timing or bandwidth")
		}
		j = model.PreCopy{ID: uuid.NewString(), Name: inst.Name, Owner: inst.CreatedByUser, InstanceID: inst.ID, StartID: inst.StartRequestID, Target: seen.Target, HostKey: seen.HostKey, Pool: seen.Pool, Fixed: seen.Fixed, Interval: seen.Interval, Budget: seen.Budget}
		j.Bandwidth = seen.Bandwidth
		j.Scheduler = seen.Scheduler
		j.Coordinator, j.CoordinatorLogin = seen.Coordinator, seen.CoordinatorLogin
	} else if j.ID == "" || j != seen {
		return j, errors.New("pre-copy changed; check status")
	}
	phase := j.Phase()
	if !preCopyAllowed(phase, action) {
		return j, fmt.Errorf("cannot %s pre-copy in phase %s", action, phase)
	}
	switch action {
	case "pre-pause":
		j.Interval = 0
	case "pre-abort":
		m, err := p.store.GetMigration(ctx, inst.ID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return j, err
		}
		if err == nil && m.Phase != "aborted" && !(m.Token == j.ID && m.Phase == "completed") {
			return j, errors.New("cutover in progress; use migration recovery")
		}
		j.Aborting = true
		j.Interval = 0
	case "pre-remove":
		// A completed job can outlive the stopped source and its migration
		// record. The runner checks the original token and snapshot receipt.
		if phase == model.PreCopyCompleted {
			q := vmrunner.MigrationDiskRequest{Action: "cleanup", Name: j.Name, InstanceID: j.InstanceID, Token: j.ID}
			if _, err := p.migrationDiskRPC(ctx, q, nil, nil); err != nil {
				return j, fmt.Errorf("final source snapshot cleanup pending: %w", err)
			}
		}
		return model.PreCopy{}, p.store.DeletePreCopy(ctx, j.ID)
	case "pre-prune":
		j.Retired = ""
	case "pre-create", "pre-sync", "pre-confirm":
		if inst.StartRequestID != j.StartID || inst.State != model.StateReady {
			return j, errors.New("pre-copy VM start changed")
		}
		if err := p.liveMigrationFence(ctx, inst); err != nil {
			return j, err
		}
		if action == "pre-confirm" {
			j.Sample = model.PreCopySample{}
			if sample != nil {
				j.Sample = *sample
			}
			j.Retired, j.Confirmed, j.Pending = j.Confirmed, j.Pending, ""
			j.Generation++
			now := time.Now().UTC()
			j.ConfirmedAt = now.Format(time.RFC3339Nano)
			if j.RoundStarted > 0 && validBulkSample(j.Sample) {
				j.BulkSample, j.BulkConfirmedAt = j.Sample, j.ConfirmedAt
			}
			j.RemainingBytes, err = p.remainingMigrationBytes(inst, false)
			if err != nil {
				return j, err
			}
			if j.Budget > 0 && j.Generation > 1 {
				j.Estimate = estimateDowntime(j, now)
			}
			return j, p.store.ConfirmPreCopy(ctx, j)
		} else if phase != model.PreCopySyncing {
			j.Pending = uuid.NewString()
			// The previous snapshot existed by confirmation; the next cannot
			// precede this request. Use that minimum gap, not request spacing.
			// Keep the request start as the upper bound on snapshot age.
			previous := j.RoundStarted
			j.LastStarted, j.RoundStarted = 0, time.Now().UnixNano()
			if confirmed, err := time.Parse(time.RFC3339Nano, j.ConfirmedAt); err == nil && previous > 0 &&
				!confirmed.Before(time.Unix(0, previous)) && confirmed.Before(time.Unix(0, j.RoundStarted)) {
				j.LastStarted = confirmed.UnixNano()
			}
			j.Estimate = 0
		} else {
			// A retry may reuse a cached manifest or create the snapshot only
			// now. Neither its hash time nor its snapshot spacing is reliable.
			j.RoundStarted = 0
		}
	}
	return j, p.store.SavePreCopy(ctx, j)
}

// MigrationAdmissionBytes reserves the same log allowance as portable import.
func (p *Provisioner) MigrationAdmissionBytes(inst model.Instance) (int64, error) {
	return p.remainingMigrationBytes(inst, true)
}

func (p *Provisioner) remainingMigrationBytes(inst model.Instance, reserveLogs bool) (int64, error) {
	volumes, err := p.ListVolumes(inst.Name)
	if err != nil {
		return 0, err
	}
	var total int64
	for _, path := range []string{inst.SerialLogPath, inst.LogPath} {
		st, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return 0, err
		}
		if !st.Mode().IsRegular() {
			return 0, errors.New("invalid migration log")
		}
		if reserveLogs {
			total += portableLogMaxSize
		} else {
			total += min(st.Size(), portableLogMaxSize)
		}
	}
	for _, v := range volumes {
		for range v.images() {
			if v.SizeBytes <= 0 || v.SizeBytes > math.MaxInt64-total {
				return 0, errors.New("invalid migration payload size")
			}
			total += v.SizeBytes
		}
	}
	return total, nil
}

// Charge at least the last measured delta. Project additional writes through
// shutdown at the observed dirty rate. The fixed allowance covers shutdown,
// metadata, import and boot; it is an estimate, not a guest readiness SLA.
func estimateDowntime(j model.PreCopy, now time.Time) time.Duration {
	const reserve = 15 * time.Second
	m := j.Sample
	gap := time.Duration(j.RoundStarted - j.LastStarted)
	age := now.Sub(time.Unix(0, j.RoundStarted))
	if j.Generation < 2 || j.LastStarted <= 0 || gap <= 0 || age < 0 || m.Bytes <= 0 || m.Transfer <= 0 || m.Elapsed < m.Transfer || j.RemainingBytes < 0 {
		return 0
	}
	projected := max(1.0, (float64(age)+float64(reserve))/float64(gap))
	// Sender writes can finish in SSH buffers long before acknowledgement.
	// Price extra bytes at the verified round rate. Small rounds can price
	// their own dirty growth and small logs, not a bulk payload.
	rate := m
	if !validBulkSample(m) {
		if validBulkSample(j.BulkSample) && freshConfirmation(j.BulkConfirmedAt, now) {
			rate = j.BulkSample
		} else if j.RemainingBytes >= bulkSampleBytes {
			return 0
		}
	}
	extra := float64(m.Bytes)*(projected-1) + float64(j.RemainingBytes)
	transfer := float64(m.Transfer) + extra*float64(rate.Elapsed)/float64(rate.Bytes)
	// Publish verifies the full disk again after receive. We don't time that
	// pass separately, so allow another whole round, which includes verification.
	estimate := float64(reserve) + float64(m.Elapsed-m.Transfer) + 1.5*transfer + float64(m.Elapsed)
	if estimate >= math.MaxInt64 {
		return 0
	}
	return time.Duration(math.Ceil(estimate))
}

func (p *Provisioner) checkDowntime(inst model.Instance, j model.PreCopy) error {
	if j.Interval != 0 {
		return errors.New("stop periodic sync before cutover")
	}
	if j.Budget == 0 {
		return nil
	}
	now := time.Now()
	if !freshConfirmation(j.ConfirmedAt, now) {
		return errors.New("stale downtime estimate; sync again")
	}
	remaining, err := p.remainingMigrationBytes(inst, false)
	if err != nil {
		return err
	}
	j.RemainingBytes = remaining
	est := estimateDowntime(j, time.Now())
	if est <= 0 || est > j.Budget {
		return fmt.Errorf("downtime estimate %s unavailable or exceeds %s; source not prepared", est, j.Budget)
	}
	return nil
}
