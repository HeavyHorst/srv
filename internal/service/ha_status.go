package service

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"srv/internal/model"
	"srv/internal/provision"
	"srv/internal/store"
	"srv/internal/vmrunner"
)

func (a *App) haBindingStatus(ctx context.Context, req commandRequest, op store.HAOperation, state string) (commandResult, error) {
	phase, owner := op.Phase, "unknown"
	inv := a.monitorInventory(ctx)
	now := time.Now()
	health := a.localHealth(op, inv, now)
	paths, err := provision.HAPublicationJournals(a.cfg.StateDir())
	publishing := provision.HAPublicationInstances(paths)
	if err != nil || publishing == nil {
		health.BackupIssues = append(health.BackupIssues, "backup_journal_unavailable")
	}
	a.backupHealth(op, &model.Instance{State: state}, &health, now, publishing[op.InstanceID])
	a.haMonitor.observe(op, inv, &health, now)
	var progress *liveRejoinProgress
	if phase == "completed" {
		phase = op.Step
		if phase == "owned" || phase == "standby" {
			owner = op.Source
		}
	} else if op.Action == "rejoin" {
		var b haBinding
		if json.Unmarshal([]byte(op.Payload), &b) == nil && b.LiveRejoin != nil {
			owner = op.Source
			progress = a.liveRejoinStatus(inv, op, b.Request.Set, health.Volumes)
		}
	}
	reason := ""
	switch {
	case op.Action == "takeover" && phase == "owned":
		reason = "rejoin_pending"
	case op.Action == "takeover" && phase == "recovery_required":
		reason = "promotion_unconfirmed"
	case phase == "standby" || phase == "awaiting_proof":
		reason = a.standbyBlocker(inv, op)
	}
	if req.format == outputFormatJSON {
		out := map[string]any{"name": op.Name, "configured": a.cfg.HA != nil, "phase": phase, "operation_id": op.ID, "resource_id": op.ResourceID, "generation": op.Generation, "step": op.Step, "owner": owner, "state": state}
		out["health"] = health
		if reason != "" {
			out["takeover_status"] = reason
		}
		if progress != nil {
			out["live_rejoin"], out["rejoin_status"], out["volumes"] = true, progress.status, progress.volumes
			if progress.reason != "" {
				out["reason"] = progress.reason
			}
			if progress.blocking >= 0 {
				out["blocking_volume"] = progress.blocking
			}
		}
		return jsonResult(out)
	}
	var out strings.Builder
	fmt.Fprintf(&out, "%s: %s (%s), owner %s, generation %d, guest %s, operation %s", op.Name, phase, op.Step, owner, op.Generation, state, op.ID)
	if reason != "" {
		fmt.Fprintf(&out, ", %s", reason)
	}
	if progress != nil {
		fmt.Fprintf(&out, ", live_rejoin: true, rejoin_status: %s", progress.status)
		if progress.reason != "" {
			fmt.Fprintf(&out, ", reason: %s", progress.reason)
		}
		if progress.blocking >= 0 {
			fmt.Fprintf(&out, ", blocking_volume: %d", progress.blocking)
		}
	}
	fmt.Fprintf(&out, ", role: %s, issues: %v, observed_phase_seconds: %d, without_progress_seconds: %d", health.Role, health.Issues, health.Age, health.Idle)
	if health.InventoryAge != nil {
		fmt.Fprintf(&out, ", inventory_age_seconds: %d", *health.InventoryAge)
	}
	if len(health.BackupIssues) != 0 {
		fmt.Fprintf(&out, ", backup_issues: %v", health.BackupIssues)
	}
	if health.BackupPhase != "" || health.Cleanup {
		fmt.Fprintf(&out, ", backup_phase: %s, backup_cleanup_pending: %t", health.BackupPhase, health.Cleanup)
	}
	if health.BackupSeconds != nil {
		fmt.Fprintf(&out, ", backup_seconds: %d", *health.BackupSeconds)
	}
	if health.Reserve != nil {
		fmt.Fprintf(&out, ", backup_min_reserve_bytes: %d", *health.Reserve)
	}
	if health.BackupAge != nil {
		fmt.Fprintf(&out, ", backup_age_seconds: %d", *health.BackupAge)
	}
	if health.TestedAge != nil {
		fmt.Fprintf(&out, ", tested_backup_age_seconds: %d", *health.TestedAge)
	}
	volumes := health.Volumes
	if progress != nil {
		volumes = progress.volumes
	}
	for _, v := range volumes {
		fmt.Fprintf(&out, "\n  volume %d: %s, remaining_kib: %v", v.Number, v.Replication, v.RemainingKiB)
		if v.Idle != nil {
			fmt.Fprintf(&out, ", without_progress_seconds: %d", *v.Idle)
		}
	}
	out.WriteByte('\n')
	return commandResult{stdout: out.String()}, nil
}

type liveRejoinProgress struct {
	status, reason string
	blocking       int
	volumes        []rejoinVolume
}

type rejoinVolume struct {
	Number       int    `json:"number"`
	Replication  string `json:"replication"`
	RemainingKiB any    `json:"remaining_kib"`
	Idle         *int64 `json:"without_progress_seconds,omitempty"`
}

// Show the local data link, never the witness bitmap. Only the runner can
// confirm completion, even if every observed volume is already Established.
func (a *App) liveRejoinStatus(inv haObservation, op store.HAOperation, set vmrunner.HASet, volumes []rejoinVolume) *liveRejoinProgress {
	p := &liveRejoinProgress{status: op.Step, blocking: -1, volumes: volumes}
	if volumes == nil {
		p.volumes = make([]rejoinVolume, len(set.Sizes))
		for i := range p.volumes {
			p.volumes[i] = rejoinVolume{Number: i, Replication: "unknown", RemainingKiB: "unknown"}
		}
	}
	h := a.cfg.HA
	if h == nil || h.Digest() != op.Topology || set.ResourceID != op.ResourceID || set.Source < 0 || set.Source > 1 || len(set.Sizes) == 0 {
		p.reason = "history_missing"
		return p
	}
	peer, expected := 1-set.Source, "SyncSource"
	if a.cfg.Hostname == op.Target {
		peer, expected = set.Source, "SyncTarget"
	}
	if inv.Error != "" {
		p.reason = inv.Error
		return p
	}
	for _, r := range inv.Resources {
		if r.Name != "srv-"+op.ResourceID {
			continue
		}
		observed := make([]*vmrunner.HAVolume, len(p.volumes))
		for i := range r.Volumes {
			v := &r.Volumes[i]
			if v.Number < 0 || v.Number >= len(p.volumes) {
				continue
			}
			observed[v.Number] = v
		}
		// Only the owner journals connecting. The returning runner may
		// already be resyncing while its service still records isolated.
		connectedTarget := op.Step == "isolated" && a.cfg.Hostname == op.Target && r.Connections[peer] == "Connected"
		if op.Step != "connecting" && !connectedTarget {
			return p
		}
		syncing := -1
		for i, v := range observed {
			vol := p.volumes[i]
			if vol.Replication == expected && syncing < 0 {
				syncing = i
				p.status = "syncing"
			}
			if p.blocking >= 0 {
				continue
			}
			switch {
			case v == nil:
				p.reason = "volume_missing"
			case v.Quorum != "yes":
				p.reason = "no_quorum"
			case vol.Replication == expected:
				continue
			case vol.Replication != "Established":
				p.reason = vol.Replication
			case v.Disk != "UpToDate" || v.Peers[peer].Disk != "UpToDate":
				p.reason = "stale_disk"
			default:
				continue
			}
			p.blocking = i
		}
		// Report a stalled volume before one making normal progress.
		if p.blocking < 0 && syncing >= 0 {
			p.reason, p.blocking = "resync_in_progress", syncing
		}
		return p
	}
	p.reason = "resource_missing"
	return p
}

// Local diagnostics only. These observations never grant a promotion.
func (a *App) standbyBlocker(inv haObservation, op store.HAOperation) string {
	var b haBinding
	if a.cfg.HA == nil || op.Topology != a.cfg.HA.Digest() || json.Unmarshal([]byte(op.Payload), &b) != nil || b.Request.Set.ResourceID != op.ResourceID || len(b.Request.Set.Sizes) == 0 {
		return "history_missing"
	}
	for _, r := range inv.Resources {
		if r.Name != "srv-"+op.ResourceID || len(r.Volumes) != len(b.Request.Set.Sizes) {
			continue
		}
		if reason := standbyDiskBlocker(r.Volumes); reason != "" {
			return reason
		}
		if op.Phase == "awaiting_proof" || r.Connections[b.Request.Set.Source] != "Connected" {
			return "fresh_proof_required"
		}
		return ""
	}
	return "history_missing"
}

func standbyDiskBlocker(volumes []vmrunner.HAVolume) string {
	reason := ""
	for _, v := range volumes {
		if v.Disk == "Outdated" || v.Disk == "Inconsistent" {
			return "stale_disk"
		}
		if v.Disk != "UpToDate" || v.Quorum != "yes" {
			reason = "history_missing"
		}
	}
	return reason
}
