package service

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"srv/internal/model"
	"srv/internal/offsite"
	"srv/internal/provision"
	"srv/internal/store"
)

// Key snapshots by operation, not name: after a handoff the new owner must
// consult the shared store before reporting coverage. Never cache credentials.
type haBackup struct {
	checked, next, testDue, testedBackup time.Time
	last                                 time.Time
	fullScans                            []string
	problem                              string
	live                                 bool
}

// DeltaWriter records per-disk fallback text, not a metric label. Count each
// reason once per binding, even for mixed full/delta captures. No fallback
// field (including legacy manifests) says nothing about the capture mode.
func haFullScanIssues(fallback string) []string {
	var issues []string
	for entry := range strings.SplitSeq(fallback, "; ") {
		_, reason, ok := strings.Cut(entry, ": ")
		if !ok { // An index-limit message continues after the semicolon.
			continue
		}
		var code string
		switch reason {
		case "no parent", "expired parent", "unusable parent index", "geometry changed", "local delta unavailable", "incremental disabled", "legacy runner":
			code = strings.ReplaceAll(reason, " ", "_")
		case "index limit exceeded", "delta index limit exceeded":
			code = "index_limit"
		default:
			code = "other"
		}
		issue := "backup_full_scan_" + code
		if !slices.Contains(issues, issue) {
			issues = append(issues, issue)
		}
	}
	if fallback != "" && len(issues) == 0 {
		return []string{"backup_full_scan_other"}
	}
	return issues
}

func (a *App) watchHABackups(ctx context.Context, path string) {
	for ctx.Err() == nil {
		work, cancel := context.WithTimeout(ctx, 30*time.Second)
		snapshot := a.readHABackups(work, path)
		cancel()
		a.haMonitor.Lock()
		a.haMonitor.backups = snapshot
		a.haMonitor.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Minute):
		}
	}
}

func (a *App) monitorBackupOwner(op store.HAOperation) bool {
	return op.Source == a.cfg.Hostname && (op.Phase == "completed" && op.Step == "owned" || op.Action == "rejoin" && op.Phase != "completed")
}

func (a *App) readHABackups(ctx context.Context, path string) map[string]haBackup {
	ops, err := a.store.HABindings(ctx)
	if err != nil || len(ops) == 0 {
		return nil
	}
	plan, err := offsite.ReadSchedule(path)
	if err != nil {
		return nil
	}
	result := make(map[string]haBackup)
	rows := make([]scheduleRow, len(ops))
	batches := make(map[string][]statusRequest)
	for i, op := range ops {
		if !a.monitorBackupOwner(op) {
			continue
		}
		if plan == nil {
			result[op.ID] = haBackup{checked: time.Now(), problem: "backup_unconfigured"}
			continue
		}
		p, err := plan.Resolve(path, op.Name)
		if err != nil {
			continue
		}
		if p.Name == "exclude" {
			result[op.ID] = haBackup{checked: time.Now(), problem: "backup_unconfigured"}
			continue
		}
		inst, found, err := a.store.FindInstance(ctx, op.Name)
		if err != nil || !found || inst.ID != op.InstanceID {
			continue
		}
		var b haBinding
		if json.Unmarshal([]byte(op.Payload), &b) != nil {
			continue
		}
		policy, err := provision.HABackupBinding(inst, b.Request, b.Config)
		if err != nil || policy != p.Hash {
			result[op.ID] = haBackup{checked: time.Now(), problem: "backup_policy_mismatch"}
			continue
		}
		rows[i].Series = inst.BackupSeries()
		batches[p.Config.StoreID] = append(batches[p.Config.StoreID], statusRequest{index: i, p: p})
	}
	for _, batch := range batches {
		scheduleStatus(ctx, batch, false, rows)
		for _, q := range batch {
			r := rows[q.index]
			if r.Problem == "" && !r.Next.IsZero() {
				result[ops[q.index].ID] = haBackup{checked: time.Now(), next: r.Next, testDue: r.Test.Add(time.Duration(q.p.TestDays) * 24 * time.Hour),
					last: r.Last, fullScans: haFullScanIssues(r.fallback),
					testedBackup: r.TestedBackup, live: haLivePolicyError(q.p) == nil}
			}
		}
	}
	return result
}

func (m *haMonitor) backupIssues(op store.HAOperation, inst *model.Instance, counts map[string]int, now time.Time) (b haBackup) {
	m.Lock()
	b = m.backups[op.ID]
	m.Unlock()
	if inst == nil || b.checked.After(now) || now.Sub(b.checked) > 6*time.Minute {
		counts["backup_unknown"]++
		return haBackup{}
	}
	if b.problem != "" {
		counts[b.problem]++
		return
	}
	due, test := !now.Before(b.next), !now.Before(b.testDue)
	if due {
		counts["backup_due"]++
	}
	if test {
		counts["restore_test_due"]++
	}
	if due && !b.live && (inst.State != model.StateStopped || inst.FirecrackerPID != 0) {
		counts["maintenance_required"]++
	}
	if due && b.live && inst.State != model.StateReady {
		counts["live_guest_required"]++
	}
	return b
}

func (a *App) backupHealth(op store.HAOperation, inst *model.Instance, h *haHealth, now time.Time, publishing bool) {
	if h.Cleanup {
		h.BackupIssues = append(h.BackupIssues, "backup_cleanup_pending")
	}
	if publishing {
		h.BackupPhase = "publishing"
		h.BackupIssues = append(h.BackupIssues, "backup_publication_pending")
	}
	if !a.monitorBackupOwner(op) {
		return
	}
	issues := make(map[string]int)
	b := a.haMonitor.backupIssues(op, inst, issues, now)
	// A visible manifest may still be awaiting publication confirmation.
	if !publishing && !b.last.IsZero() && !slices.Contains(h.BackupIssues, "backup_journal_unavailable") {
		if b.last.After(b.checked) {
			issues["backup_unknown"]++
		} else {
			h.BackupAge = new(int64(now.Sub(b.last).Seconds()))
			h.BackupIssues = append(h.BackupIssues, b.fullScans...)
		}
	}
	for reason := range issues {
		h.BackupIssues = append(h.BackupIssues, reason)
	}
	slices.Sort(h.BackupIssues)
	if !b.testedBackup.IsZero() && !b.testedBackup.After(now) {
		h.TestedAge = new(int64(now.Sub(b.testedBackup).Seconds()))
	}
}
