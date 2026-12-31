package service

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"slices"
	"sync"
	"time"

	"srv/internal/model"
	"srv/internal/provision"
	"srv/internal/store"
	"srv/internal/vmrunner"
)

// Observation history is deliberately process-local. It is never a start
// credential. Only decreasing data-peer counters count as resync progress.
type haMonitor struct {
	sync.Mutex
	inventory     haObservation
	bindings      map[string]store.HAOperation
	lastInventory time.Time
	history       map[string]haHistory
	backups       map[string]haBackup
}

type haHistory struct {
	id, phase, step                   string
	since, changed, sampled, complete time.Time
	volumes                           map[int]haCounter
}

type haCounter struct {
	remaining uint64
	changed   time.Time
}

type haHealth struct {
	Role          string         `json:"role"`
	Issues        []string       `json:"issues"`
	BackupIssues  []string       `json:"backup_issues,omitempty"`
	Volumes       []rejoinVolume `json:"volumes,omitempty"`
	Age           int64          `json:"observed_phase_seconds"`
	Idle          int64          `json:"without_progress_seconds"`
	InventoryAge  *int64         `json:"inventory_age_seconds,omitempty"`
	BackupPhase   string         `json:"backup_phase,omitempty"`
	BackupSeconds *int64         `json:"backup_seconds,omitempty"`
	Reserve       *int64         `json:"backup_min_reserve_bytes,omitempty"`
	Cleanup       bool           `json:"backup_cleanup_pending,omitempty"`
	BackupAge     *int64         `json:"backup_age_seconds,omitempty"`
	TestedAge     *int64         `json:"tested_backup_age_seconds,omitempty"`
}

func (h *haHealth) flag(reason string) {
	if !slices.Contains(h.Issues, reason) {
		h.Issues = append(h.Issues, reason)
	}
}

func (a *App) monitorInventory(ctx context.Context) haObservation {
	if a.cfg.HA == nil {
		return haObservation{Error: "inventory_unavailable"}
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	return a.localHAInventory(ctx, "")
}

// Only the periodic sampler publishes inventory. Bracket the runner read with
// this binding snapshot and the scrape's live query, never the other way round.
func (a *App) sampleHAInventory(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	bindings := a.monitorBindings(ctx)
	inv := a.monitorInventory(ctx)
	m := &a.haMonitor
	m.Lock()
	m.inventory, m.bindings = inv, bindings
	if inv.Error == "" {
		m.lastInventory = inv.ObservedAt
	}
	m.Unlock()
}

// A nil map means even absence is unknown. An empty map confirms no bindings.
func (a *App) monitorBindings(ctx context.Context) map[string]store.HAOperation {
	ops, err := a.store.HABindings(ctx)
	if err != nil {
		return nil
	}
	active := make(map[string]store.HAOperation, len(ops))
	for _, op := range ops {
		if op.Step != "retired" || op.Phase != "completed" {
			active[op.ResourceID] = op
		}
	}
	return active
}

func (inv haObservation) fresh(now time.Time) bool {
	return inv.Error == "" && !inv.ObservedAt.IsZero() && !inv.ObservedAt.After(now) && now.Sub(inv.ObservedAt) <= 30*time.Second
}

func (h *haHealth) physical(r vmrunner.HAResource) {
	if r.Role != "Primary" && r.Role != "Secondary" {
		h.flag("incomplete")
		return
	}
	h.Role = r.Role
	if r.PeerRoles[2] == "Primary" || r.Role == "Primary" && (r.PeerRoles[0] == "Primary" || r.PeerRoles[1] == "Primary") {
		h.flag("role_conflict")
	}
	if r.Role == "Primary" {
		if r.Suspended != "" && r.Suspended != "no" {
			h.flag("io_suspended")
		}
		for _, v := range r.Volumes {
			if v.Quorum == "no" {
				h.flag("no_quorum")
			}
		}
	}
}

func (a *App) localHealth(op store.HAOperation, inv haObservation, now time.Time) haHealth {
	h := haHealth{Role: "unknown", Issues: []string{}}
	if !inv.fresh(now) {
		h.flag("inventory_unavailable")
		return h
	}
	proof, ok := inv.receipts[op.ResourceID]
	if proof.ReferenceUnknown {
		h.flag("inventory_unavailable")
	}
	if proof.BackupBlocked {
		h.flag("backup_recovery")
	}
	h.BackupPhase = proof.BackupPhase
	h.Cleanup = proof.BackupCleanup || proof.BackupPhase == "cleanup_pending"
	if !proof.BackupStarted.IsZero() && !proof.BackupStarted.After(now) {
		h.BackupSeconds = new(int64(now.Sub(proof.BackupStarted).Seconds()))
	}
	if proof.BackupReserveBytes > 0 || proof.BackupPhase == "streaming" {
		h.Reserve = &proof.BackupReserveBytes
	}
	cfg := a.cfg.HA
	for _, r := range inv.Resources {
		if r.Name != "srv-"+op.ResourceID {
			continue
		}
		h.physical(r)
		var b haBinding
		if cfg == nil || op.Topology != cfg.Digest() || json.Unmarshal([]byte(op.Payload), &b) != nil || b.Request.Set.ResourceID != op.ResourceID || len(b.Request.Set.Sizes) == 0 {
			h.flag("history_missing")
			return h
		}
		local := 0
		if a.cfg.Hostname == cfg.Data[1].Name {
			local = 1
		}
		peer := 1 - local
		owner := op.Source == a.cfg.Hostname
		primary := h.Role == "Primary"
		for _, id := range []int{peer, 2} {
			if r.Connections[id] == "Connected" && r.PeerRoles[id] != "Primary" && r.PeerRoles[id] != "Secondary" {
				h.flag("incomplete")
			}
		}
		// Switch reserves the future source before releasing the old one.
		// During the handoff both nodes may legitimately be Secondary.
		released := op.Action == "switch" && op.Step == "released"
		prepared := op.Phase == "awaiting_proof"
		rejoining := op.Action == "rejoin" && op.Phase != "completed"
		if op.Phase == "completed" || prepared || released || rejoining && op.Step != "reserved" {
			if primary != owner || op.Phase == "completed" && owner != (op.Step == "owned") {
				h.flag("role_conflict")
			}
			id, step := op.ID, op.Step
			if prepared {
				id, step = b.Request.OperationID, "standby"
			} else if released {
				step = "standby"
			}
			stepOK := proof.Step == step
			if rejoining {
				stepOK = proof.Step == "isolated" || owner && proof.Step == "owned" || !owner && (proof.Step == "connecting" || proof.Step == "standby")
			}
			switch {
			case !ok:
				h.flag("receipt_missing")
			case !proof.CurrentBoot || !proof.FenceOK || proof.Pending || !stepOK || proof.OperationHash != sha256.Sum256([]byte(id)) ||
				proof.Generation != op.Generation || proof.InstanceID != op.InstanceID || proof.Topology != op.Topology ||
				proof.Source != b.Request.Set.Source || (proof.Source == local) != owner:
				h.flag("receipt_conflict")
			}
		}
		if r.Suspended == "" || len(r.Volumes) != len(b.Request.Set.Sizes) || r.Connections[peer] == "" || r.Connections[2] == "" {
			h.flag("incomplete")
		}
		if rejoining && owner && !primary {
			h.flag("role_conflict")
		}
		if r.Connections[2] != "Connected" {
			h.flag("witness_missing")
		}
		if r.Connections[peer] != "Connected" {
			h.flag("data_missing")
		}
		h.Volumes = make([]rejoinVolume, len(b.Request.Set.Sizes))
		for i := range h.Volumes {
			h.Volumes[i] = rejoinVolume{Number: i, Replication: "unknown", RemainingKiB: "unknown"}
		}
		for _, v := range r.Volumes {
			if v.Number < 0 || v.Number >= len(h.Volumes) || h.Volumes[v.Number].Replication != "unknown" {
				h.flag("incomplete")
				continue
			}
			pv := v.Peers[peer]
			if w := v.Peers[2]; r.Connections[2] == "Connected" && (w.Disk != "Diskless" || w.Replication != "Established") {
				h.flag("witness_missing")
			}
			if v.Quorum != "yes" && v.Quorum != "no" || v.Disk == "" || pv.Replication == "" || pv.Disk == "" {
				h.flag("incomplete")
			}
			if v.Disk != "UpToDate" {
				h.flag("local_disk")
			}
			if pv.Disk != "UpToDate" || pv.Replication != "Established" {
				h.flag("data_missing")
			}
			vol := &h.Volumes[v.Number]
			vol.Replication = pv.Replication
			if kib, ok := v.OutOfSyncKiB[peer]; ok {
				vol.RemainingKiB = kib
			} else if r.Connections[peer] == "Connected" {
				h.flag("incomplete")
			}
			if vol.syncing() {
				source := pv.Replication == "SyncSource" || pv.Replication == "PausedSyncS"
				if source != owner && (op.Action != "switch" || op.Phase == "completed" || released) || primary && !source {
					h.flag("wrong_direction")
				}
			}
		}
		return h
	}
	if op.Action == "enable" && (op.Step == "staging" || op.Step == "reserved" || op.Step == "allocated") || op.Action == "disable" && (op.Step == "down" || op.Step == "retired") {
		return h
	}
	h.flag("resource_missing")
	return h
}

func (v rejoinVolume) syncing() bool {
	switch v.Replication {
	case "SyncSource", "SyncTarget", "PausedSyncS", "PausedSyncT":
		return true
	}
	return false
}

func (m *haMonitor) observe(op store.HAOperation, inv haObservation, h *haHealth, now time.Time) {
	m.Lock()
	defer m.Unlock()
	if m.history == nil {
		m.history = make(map[string]haHistory)
	}
	p := m.history[op.ResourceID]
	if now.Before(p.sampled) {
		return
	}
	if p.id != op.ID || p.phase != op.Phase || p.step != op.Step {
		p = haHistory{id: op.ID, phase: op.Phase, step: op.Step, since: now, changed: now, complete: p.complete, volumes: make(map[int]haCounter)}
	}
	if h.Role != "unknown" && !slices.Contains(h.Issues, "incomplete") && !slices.Contains(h.Issues, "history_missing") && !slices.Contains(h.Issues, "receipt_missing") {
		p.complete = inv.ObservedAt
	}
	if !p.complete.IsZero() {
		h.InventoryAge = new(int64(now.Sub(p.complete).Seconds()))
	}
	p.sampled = now
	for i, v := range h.Volumes {
		if !v.syncing() {
			if v.Replication == "Established" {
				if _, ok := p.volumes[i]; ok {
					delete(p.volumes, i)
					p.changed = now
				}
			}
			continue
		}
		kib, ok := v.RemainingKiB.(uint64)
		if !ok {
			continue
		}
		c, seen := p.volumes[i]
		if !seen || kib < c.remaining {
			c.changed, p.changed = now, now
			c.remaining = kib
		}
		p.volumes[i] = c
		h.Volumes[i].Idle = new(int64(now.Sub(c.changed).Seconds()))
	}
	h.Age, h.Idle = int64(now.Sub(p.since).Seconds()), int64(now.Sub(p.changed).Seconds())
	m.history[op.ResourceID] = p
}

func (a *App) haMetrics(ctx context.Context, instances []model.Instance) metricFamilies {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	out := metricFamilies{}
	m := &a.haMonitor
	m.Lock()
	inv, sampled, last := m.inventory, m.bindings, m.lastInventory
	m.Unlock()
	if !last.IsZero() {
		out.add("ha_inventory_last_success_timestamp_seconds", "", last.Unix())
	}
	active := a.monitorBindings(ctx)
	out.add("ha_bindings_up", "", active != nil)
	if active == nil {
		return out
	}
	var publishing map[string]bool
	if paths, err := provision.HAPublicationJournals(a.cfg.StateDir()); err == nil {
		publishing = provision.HAPublicationInstances(paths)
		out.add("ha_publications_pending", "", len(paths))
	}
	if publishing == nil {
		out.add("ha_resources", `reason="backup_journal_unavailable"`, 1)
	}
	now := time.Now()
	fresh := inv.fresh(now)
	out.add("ha_inventory_up", "", fresh)
	if fresh {
		out.add("ha_pool_free_bytes", "", inv.FreeBytes)
	}
	byID := make(map[string]*model.Instance)
	for i := range instances {
		byID[instances[i].ID] = &instances[i]
	}
	roles := make(map[string]int)
	counts := make(map[string]int)
	var stalled, waiting int64 = -1, -1
	var longest, oldest, oldestTested, reserve int64 = -1, -1, -1, -1
	phases := make(map[string]int)
	for id, op := range active {
		h := haHealth{Role: "unknown"}
		if sampled[id] == op {
			h = a.localHealth(op, inv, now)
		} else {
			h.flag("inventory_unavailable")
		}
		if publishing == nil {
			h.BackupIssues = append(h.BackupIssues, "backup_journal_unavailable")
		}
		a.backupHealth(op, byID[op.InstanceID], &h, now, publishing[op.InstanceID])
		for _, reason := range h.BackupIssues {
			if reason != "backup_journal_unavailable" { // Already reported once per host.
				counts[reason]++
			}
		}
		if h.BackupAge != nil {
			oldest = max(oldest, *h.BackupAge)
		}
		if h.TestedAge != nil {
			oldestTested = max(oldestTested, *h.TestedAge)
		}
		if h.BackupSeconds != nil {
			longest = max(longest, *h.BackupSeconds)
		}
		if h.Reserve != nil && (reserve < 0 || *h.Reserve < reserve) {
			reserve = *h.Reserve
		}
		switch h.BackupPhase {
		case "reserved", "capturing", "streaming", "cleanup_pending", "publishing":
			phases[h.BackupPhase]++
		}
		roles[h.Role]++
		m.observe(op, inv, &h, now)
		for _, reason := range h.Issues {
			counts[reason]++
		}
		for _, v := range h.Volumes {
			if v.Idle != nil {
				stalled = max(stalled, *v.Idle)
			}
		}
		if op.Phase != "completed" {
			waiting = max(waiting, h.Idle)
			switch op.Phase {
			case "awaiting_proof", "recovery_required", "running", "pending":
				counts[op.Phase]++
			default:
				counts["history_missing"]++
			}
		}
	}
	for _, r := range inv.Resources {
		id := r.ManagedID()
		op, bound := active[id]
		if !fresh || id == "" || bound && sampled[id] == op {
			continue
		}
		// Physical faults need no binding. Orphans require two observations
		// of absence: a just-retired resource may still be in the sample.
		var h haHealth
		h.physical(r)
		for _, issue := range h.Issues {
			counts[issue]++
		}
		if bound {
			continue // Already counted as unknown above.
		}
		if _, wasBound := sampled[id]; sampled == nil || wasBound {
			counts["inventory_unavailable"]++
			continue
		}
		counts["unbound_resource"]++
		if proof, ok := inv.receipts[id]; !ok {
			counts["receipt_missing"]++
		} else if proof.BackupBlocked {
			counts["backup_recovery"]++
		} else if proof.ReferenceUnknown {
			counts["inventory_unavailable"]++
		}
	}
	m.Lock()
	for id := range m.history {
		if _, ok := active[id]; !ok {
			delete(m.history, id)
		}
	}
	m.Unlock()
	for role, n := range roles {
		out.add("ha_bindings", `role="`+role+`"`, n)
	}
	for phase, n := range phases {
		out.add("ha_backups", `phase="`+phase+`"`, n)
	}
	for reason, n := range counts {
		out.add("ha_resources", `reason="`+reason+`"`, n)
	}
	addKnown := func(name string, value int64) {
		if value >= 0 {
			out.add(name, "", value)
		}
	}
	addKnown("ha_backup_max_duration_seconds", longest)
	addKnown("ha_backup_max_age_seconds", oldest)
	addKnown("ha_tested_backup_max_age_seconds", oldestTested)
	addKnown("ha_backup_min_reserve_bytes", reserve)
	addKnown("ha_resync_max_idle_seconds", stalled)
	addKnown("ha_operation_max_idle_seconds", waiting)
	return out
}
