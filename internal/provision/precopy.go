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

func validAcknowledgement(s model.PreCopySample) bool {
	return s.Bytes > 0 && s.Transfer > 0 && s.Transfer <= s.Acknowledged && s.Acknowledged <= s.Elapsed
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
	case "pre-confirm", "pre-retire-pending":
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
	if err := p.store.CheckHAFence(ctx, inst.Name); err != nil {
		return model.PreCopy{}, err
	}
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
		if seen.Storage != "" && !validName.MatchString(seen.Storage) {
			return j, errors.New("invalid pre-copy storage")
		}
		if j.ID != "" || seen.InstanceID != inst.ID || seen.Target == "" || inst.KindName() != model.KindVM || inst.StartRequestID == "" {
			return j, errors.New("pre-copy already exists or source is not a bound VM")
		}
		if seen.Interval < 0 || seen.Budget < 0 || seen.Bandwidth < 0 {
			return j, errors.New("invalid pre-copy timing or bandwidth")
		}
		j = model.PreCopy{ID: uuid.NewString(), Name: inst.Name, Owner: inst.CreatedByUser, InstanceID: inst.ID, StartID: inst.StartRequestID, Target: seen.Target, HostKey: seen.HostKey, Pool: seen.Pool, Fixed: seen.Fixed, Interval: seen.Interval, Budget: seen.Budget}
		j.Bandwidth = seen.Bandwidth
		j.DiskSets, j.Storage = seen.DiskSets, seen.Storage
		j.Sparse = seen.Sparse && seen.DiskSets
		j.BlockVerify = seen.BlockVerify
		if j.Budget > 0 && j.Storage != "" && j.Storage != "btrfs" {
			if missing := seen.RootRates.Missing(); missing != "" {
				return j, fmt.Errorf("cannot estimate downtime for disk=rootfs pool=%s: unknown %s rate", j.Storage, missing)
			}
			j.RootRates = seen.RootRates
		}
		j.Scheduler = seen.Scheduler
		j.Coordinator, j.CoordinatorLogin = seen.Coordinator, seen.CoordinatorLogin
	} else if j.ID == "" || j != seen {
		return j, errors.New("pre-copy changed; check status")
	}
	phase := j.Phase()
	if action == "pre-window" && phase.CanCutover() && j.Inventory != "" && j.BlockVerify != "" {
		// The coordinator needs the source clock and current log sizes, not
		// a journal transition. Keep the confirmed job intact for cleanup.
		err := p.checkDowntime(inst, &j)
		return j, err
	}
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
		// Recovery can abort after the final pack has pinned LV snapshots.
		// Cleanup is idempotent even if cutover never started.
		if phase == model.PreCopyCompleted || j.Inventory != "" {
			q := vmrunner.MigrationDiskRequest{Action: "cleanup", Name: j.Name, InstanceID: j.InstanceID, Token: j.ID, PackedCleanup: j.Inventory != ""}
			if _, err := p.migrationDiskRPC(ctx, q, nil, nil); err != nil {
				return j, fmt.Errorf("final source snapshot cleanup pending: %w", err)
			}
		}
		return model.PreCopy{}, p.store.DeletePreCopy(ctx, j.ID)
	case "pre-retire-pending":
		if j.Confirmed == "" || j.Inventory == "" || j.BlockVerify == "" {
			return j, errors.New("no confirmed indexed parent")
		}
		// Keep the cleanup token durable until both hosts acknowledge removal.
		j.Retired, j.Pending = j.Pending, ""
		j.RoundStarted, j.LastStarted = 0, 0
	case "pre-prune":
		j.Retired = ""
	case "pre-create", "pre-sync", "pre-confirm":
		if inst.StartRequestID != j.StartID || inst.State != model.StateReady {
			return j, errors.New("pre-copy VM start changed")
		}
		if err := p.liveMigrationFence(ctx, inst); err != nil {
			return j, err
		}
		plan, err := p.migrationPlan(inst, j)
		if err != nil {
			return j, err
		}
		if plan != nil {
			if action != "pre-create" && j.Inventory == "" {
				return j, errors.New("pre-copy disk set changed")
			}
			j.Inventory = plan.Identity()
		}
		if action == "pre-confirm" {
			if j.Inventory != "" && j.BlockVerify != "" {
				check := vmrunner.MigrationDiskRequest{Action: "index-check", PreCopy: true, Name: j.Name, InstanceID: j.InstanceID, Token: j.Pending, Binding: j.Inventory}
				if _, err := p.migrationDiskRPC(ctx, check, nil, nil); err != nil {
					return j, fmt.Errorf("confirm source verification: %w", err)
				}
			}
			j.Sample = model.PreCopySample{}
			if sample != nil {
				j.Sample = *sample
			}
			j.Retired, j.Confirmed, j.Pending = j.Confirmed, j.Pending, ""
			j.Generation++
			now := time.Now().UTC()
			j.ConfirmedAt = now.Format(time.RFC3339Nano)
			if j.RoundStarted <= 0 || j.Sample.Elapsed > now.Sub(time.Unix(0, j.RoundStarted)) {
				j.Sample.Acknowledged = 0
			}
			if j.RoundStarted > 0 && validBulkSample(j.Sample) {
				j.BulkSample, j.BulkConfirmedAt = j.Sample, j.ConfirmedAt
			}
			j.RemainingBytes, err = p.cutoverBytes(inst, j)
			if err != nil {
				return j, err
			}
			if j.Budget > 0 || j.BlockVerify != "" && j.Inventory != "" {
				j.Estimate, j.EstimateDetail = estimateDowntime(j, inst.RootFSSizeBytes, now)
			}
			return j, p.store.ConfirmPreCopy(ctx, j)
		} else if phase != model.PreCopySyncing {
			j.Pending = uuid.NewString()
			// The previous snapshot already existed when transfer began. Only
			// count that interval if the whole measurement fits the source clock.
			previous := j.RoundStarted
			j.LastStarted, j.RoundStarted = 0, time.Now().UnixNano()
			if confirmed, err := time.Parse(time.RFC3339Nano, j.ConfirmedAt); err == nil && previous > 0 &&
				!confirmed.Before(time.Unix(0, previous)) && confirmed.Before(time.Unix(0, j.RoundStarted)) {
				j.LastStarted = confirmed.UnixNano()
				if validAcknowledgement(j.Sample) && j.Sample.Elapsed <= confirmed.Sub(time.Unix(0, previous)) {
					j.LastStarted -= int64(j.Sample.Acknowledged)
				}
			}
			j.Estimate, j.EstimateDetail = 0, ""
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

// A packed receive accounts for its writes under the payload lock. Only logs
// still travel outside the pack; import splits the verified pack by reflink.
func (p *Provisioner) PackedAdmissionBytes(inst model.Instance) (int64, error) {
	return migrationBytes(inst, nil, true)
}

func (p *Provisioner) remainingMigrationBytes(inst model.Instance, reserveLogs bool) (int64, error) {
	volumes, err := p.ListVolumes(inst.Name)
	if err != nil {
		return 0, err
	}
	return migrationBytes(inst, volumes, reserveLogs)
}

func (p *Provisioner) cutoverBytes(inst model.Instance, j model.PreCopy) (int64, error) {
	if j.Inventory == "" {
		return p.remainingMigrationBytes(inst, false)
	}
	// All volumes travel in the timed stream. Only logs remain to send.
	return migrationBytes(inst, nil, false)
}

func migrationBytes(inst model.Instance, volumes []VolumeInfo, reserveLogs bool) (int64, error) {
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
func estimateDowntime(j model.PreCopy, rootBytes int64, now time.Time) (time.Duration, string) {
	const reserve = 15 * time.Second
	m := j.Sample
	gap := time.Duration(j.RoundStarted - j.LastStarted)
	age := now.Sub(time.Unix(0, j.RoundStarted))
	if j.Generation < 2 || j.LastStarted <= 0 || gap <= 0 || age < 0 {
		return 0, "need two reliably timed snapshots; sync again"
	}
	if m.Bytes <= 0 || m.Transfer <= 0 || m.Elapsed < m.Transfer || j.RemainingBytes < 0 {
		return 0, "missing or invalid stream measurement; sync again"
	}
	projected := max(1.0, (float64(age)+float64(reserve))/float64(gap))
	// Sender writes can finish in SSH buffers long before acknowledgement.
	// Price extra bytes at the verified round rate. Small rounds can price
	// their own dirty growth and small logs, not a bulk payload.
	rate := m
	if !validBulkSample(m) {
		if validBulkSample(j.BulkSample) && freshConfirmation(j.BulkConfirmedAt, now) {
			rate = j.BulkSample
		} else if j.RemainingBytes >= bulkSampleBytes || j.BlockVerify != "" && j.Inventory != "" {
			return 0, "remaining payload requires a verified stream of at least 1 MiB in the last minute"
		}
	}
	extra := float64(m.Bytes)*(projected-1) + float64(j.RemainingBytes)
	// Snapshot setup is fixed work. Legacy samples lack separate timings.
	verified := rate.Elapsed
	if validAcknowledgement(rate) {
		verified = rate.Acknowledged
	}
	transfer := float64(m.Transfer) + extra*float64(verified)/float64(rate.Bytes)
	// Allow another whole round for publish, even for an indexed clone.
	estimate := float64(reserve) + float64(m.Elapsed-m.Transfer) + 1.5*transfer + float64(m.Elapsed)
	if j.BlockVerify != "" && j.Inventory != "" {
		// The observed round already includes local work. Charge projected
		// growth separately: sparse writes can touch many more blocks than
		// their byte count suggests.
		for _, cost := range []time.Duration{m.SourceIndex.IndexTime, m.TargetIndex.IndexTime, m.TargetIndex.DeltaTime} {
			if cost <= 0 || cost > m.Elapsed {
				return 0, "missing or invalid block verification measurement; sync again"
			}
			estimate += (projected - 1) * float64(cost)
		}
	}
	if estimate >= math.MaxInt64 {
		return 0, "stream estimate exceeds duration range"
	}
	disk := m.SlowestDisk
	detail := ""
	if j.Storage != "" && j.Storage != "btrfs" {
		r := j.RootRates
		if missing := r.Missing(); missing != "" {
			return 0, fmt.Sprintf("disk=rootfs pool=%s: unknown %s rate", j.Storage, missing)
		}
		if rootBytes <= 0 {
			return 0, "disk=rootfs: invalid root size"
		}
		// Staging reads and LV writes form one pipeline. Verification reads
		// the LV afterwards. Apply the transfer margin to both local passes.
		work := float64(rootBytes) * float64(time.Second)
		copyTime := work / float64(min(r.StagingRead, r.PoolWrite))
		readback := work / float64(r.PoolRead)
		estimate += 1.5 * (copyTime + readback)
		if estimate >= math.MaxInt64 {
			return 0, "disk=rootfs: target I/O estimate exceeds duration range"
		}
		if disk == "" || copyTime+readback >= float64(m.DiskElapsed) {
			disk = "rootfs"
		}
		detail = fmt.Sprintf(" pool=%s root-copy=%s root-readback=%s", j.Storage, time.Duration(math.Ceil(copyTime)), time.Duration(math.Ceil(readback)))
	}
	if disk != "" {
		detail = "limiting-disk=" + disk + detail
	}
	return time.Duration(math.Ceil(estimate)), detail
}

// Refresh the verification lower bound on a private copy of the confirmed job.
func (p *Provisioner) checkDowntime(inst model.Instance, j *model.PreCopy) error {
	if j.Interval != 0 {
		return errors.New("stop periodic sync before cutover")
	}
	if j.Budget == 0 && (j.Inventory == "" || j.BlockVerify == "") {
		return nil
	}
	if j.Budget > 0 && !freshConfirmation(j.ConfirmedAt, time.Now()) {
		return errors.New("stale downtime estimate; sync again")
	}
	remaining, err := p.cutoverBytes(inst, *j)
	if err != nil {
		return err
	}
	j.RemainingBytes = remaining
	measurement := *j
	if j.Budget == 0 && j.RootRates.Missing() != "" {
		// Unbudgeted LV jobs don't record target rates. The stream and
		// verification work still give a lower bound without the LV copy.
		measurement.Storage = ""
	}
	est, detail := estimateDowntime(measurement, inst.RootFSSizeBytes, time.Now())
	j.Estimate = max(j.Estimate, est)
	if j.Budget == 0 {
		return nil // Legacy samples may lack timings; VerifyWindow still applies.
	}
	if est <= 0 {
		return fmt.Errorf("downtime estimate %s unavailable: %s; source not prepared", est, detail)
	}
	if est > j.Budget {
		if detail != "" {
			detail = "; " + detail
		}
		return fmt.Errorf("downtime estimate %s exceeds %s%s; source not prepared", est, j.Budget, detail)
	}
	return nil
}
