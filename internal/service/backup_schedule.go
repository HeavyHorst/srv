package service

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"sync"
	"time"

	"srv/internal/model"
	"srv/internal/offsite"
	"srv/internal/provision"
	"srv/internal/store"
	"srv/internal/transfer"
)

// Local progress is only a polling optimization. On restart or handover the
// store arbitrates both the slot and the last successful restore drill.
type scheduleState struct {
	sync.Mutex
	byID map[string]scheduledRun
}

type scheduledRun struct {
	hash, store         string
	slot                int64
	next                time.Time
	job, problem        string
	owner, blockedState string
	generation          int64
	blockedSlot         int64
}

// A full client can revoke a receipt even if the drill never returns success.
// Keep the slot: refreshing maintenance must not replay the upload.
func (s *scheduleState) invalidate(store string) {
	s.Lock()
	defer s.Unlock()
	for id, run := range s.byID {
		if run.store == store {
			run.next = time.Time{}
			s.byID[id] = run
		}
	}
}

func (s *scheduleState) get(id string) scheduledRun {
	s.Lock()
	defer s.Unlock()
	return s.byID[id]
}

func (s *scheduleState) set(id string, r scheduledRun) {
	s.Lock()
	defer s.Unlock()
	if s.byID == nil {
		s.byID = make(map[string]scheduledRun)
	}
	s.byID[id] = r
}

func (a *App) pruneOffsiteRefs(ctx context.Context, path string) error {
	images, thin, err := offsite.ReferenceStores(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	instances, err := a.store.ListInstances(ctx, false)
	if err != nil {
		return err
	}
	for _, vm := range instances {
		if vm.KindName() != model.KindVM {
			continue
		}
		unlock := a.acquireInstance(vm.Name, false)
		if unlock == nil {
			continue
		}
		work, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := a.provisioner.PruneOffsiteRefs(work, vm, images, thin)
		cancel()
		unlock()
		if err != nil {
			a.log.Warn("prune offsite references", "instance", vm.Name, "err", err)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	return nil
}

func (a *App) runBackupSchedule(ctx context.Context, path string) {
	ctx = transfer.WithPriority(a.transferContext(ctx), transfer.Backup)
	var nextPrune time.Time
	for ctx.Err() == nil {
		if time.Now().After(nextPrune) {
			if err := a.pruneOffsiteRefs(ctx, path); err != nil && ctx.Err() == nil {
				a.log.Warn("image store inventory", "err", err)
			}
			nextPrune = time.Now().Add(time.Hour)
		}
		if err := a.backupTick(ctx, path); err != nil && ctx.Err() == nil {
			a.log.Error("backup schedule", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		// Avoid repeatedly racing the 30-second reconciliation sweep for
		// the same instance lock. Backup slots still use wall-clock time.
		case <-time.After(59 * time.Second):
		}
	}
}

// Standbys and unfinished handoffs have no local schedule, even if a VM
// record remains on the old host after a switch.
func (a *App) scheduleOwner(ctx context.Context, inst model.Instance) (store.HAOperation, bool, error) {
	binding, err := a.store.HAReservation(ctx, inst.Name)
	if err != nil || binding == "" {
		return store.HAOperation{}, err == nil, err
	}
	op, err := a.store.HAForName(ctx, inst.Name)
	if inst.State != model.StateReady && (inst.State != model.StateStopped || inst.FirecrackerPID != 0) {
		return op, false, err
	}
	return op, op.ID == binding && op.InstanceID == inst.ID && op.Source == a.cfg.Hostname && op.Phase == "completed" && op.Step == "owned", err
}

func (a *App) backupTick(ctx context.Context, path string) error {
	plan, err := offsite.ReadSchedule(path)
	if err != nil || plan == nil {
		return err
	}
	instances, err := a.store.ListInstances(ctx, false)
	if err != nil {
		return err
	}
	live := make(map[string]bool)
	batches := make(map[string][]scheduledVM)
	receipts := make(map[string]map[string]bool)
	for _, inst := range instances {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if inst.KindName() != model.KindVM {
			continue
		}
		p, err := plan.Resolve(path, inst.Name)
		if p.Name == "exclude" {
			continue
		}
		op, eligible, e := a.scheduleOwner(ctx, inst)
		if e != nil {
			return e
		}
		if !eligible {
			continue
		}
		live[inst.ID] = true
		prev := a.backupSchedule.get(inst.ID)
		now := time.Now()
		ha := op.ID != ""
		if prev.owner != op.ID || prev.generation != op.Generation || ha && a.provisioner.HAPublicationPending(p.Config.StoreID, inst.BackupSeries()) {
			prev = scheduledRun{}
		}
		if ha {
			if err == nil && prev.hash == p.Hash && prev.blockedState == inst.State && prev.blockedSlot == p.Slot(now) && now.Before(prev.next) {
				continue
			}
		}
		sameSlot := err == nil && prev.hash == p.Hash && prev.slot == p.Slot(now)
		if sameSlot && now.Before(prev.next) {
			if prev.problem != "" {
				continue
			}
			// Another host can revoke a drill. One listing per store lets
			// us notice without checking every manifest or disk again.
			id := p.Config.StoreID
			if _, ok := receipts[id]; !ok {
				s, e := offsite.Open(p.Config)
				if e == nil {
					receipts[id], e = s.ReceiptPresence(ctx)
				}
				if e != nil {
					receipts[id] = nil
				}
			}
			if receipts[id] == nil || receipts[id][inst.BackupSeries()] {
				continue
			}
		}
		run := scheduledRun{hash: p.Hash, store: p.Config.StoreID, owner: op.ID, generation: op.Generation}
		if sameSlot {
			run = prev
		} else if err == nil {
			err = a.runScheduled(ctx, path, inst, p, now, &run)
		}
		vm := scheduledVM{inst, p, run}
		if err != nil {
			a.recordSchedule(ctx, inst, run, err)
		} else if ha {
			// Serialize the whole drill and sweep against switch, not just
			// the last recheck. Never hold locks for two guests together.
			if unlock := a.acquireInstance(inst.Name, false); unlock != nil {
				work, done := a.interruptibleHAWork(ctx, inst)
				a.maintainScheduled(work, path, []scheduledVM{vm}, true)
				done()
				unlock()
			}
		} else {
			batches[p.Config.StoreID] = append(batches[p.Config.StoreID], vm)
		}
	}
	for _, batch := range batches {
		a.maintainScheduled(ctx, path, batch, false)
	}
	a.backupSchedule.Lock()
	for id := range a.backupSchedule.byID {
		if !live[id] {
			delete(a.backupSchedule.byID, id)
		}
	}
	a.backupSchedule.Unlock()
	return ctx.Err()
}

type scheduledVM struct {
	inst model.Instance
	p    offsite.Assignment
	run  scheduledRun
}

func (a *App) recordSchedule(ctx context.Context, inst model.Instance, run scheduledRun, err error) {
	run.problem = ""
	if err != nil {
		run.problem = err.Error()
		if a.backupSchedule.get(inst.ID).problem != run.problem && ctx.Err() == nil {
			a.log.Warn("scheduled backup deferred", "instance", inst.Name, "reason", run.problem)
		}
	}
	a.backupSchedule.set(inst.ID, run)
}

func (a *App) runScheduled(ctx context.Context, path string, inst model.Instance, p offsite.Assignment, now time.Time, run *scheduledRun) error {
	s, err := offsite.Open(p.Config)
	if err != nil {
		return errors.New("cannot open policy store")
	}
	slot := p.Slot(now)
	r := offsiteRequest{action: "create", name: inst.Name, instanceID: inst.ID, automatic: true, store: p.Store, storeID: p.Config.StoreID, freezeCommand: p.Config.FreezeCommand, policy: &p, storesPath: path,
		options: p.Config.CaptureOptions()}
	r.options.Slot, r.options.PolicyHash = slot, p.Hash
	j, err := a.startBackupJob(ctx, r, func(work context.Context, out *backupResult) error {
		return a.runOffsite(work, model.Actor{}, s, r, out)
	})
	if err != nil {
		return err
	}
	run.job = j.initial.JobID
	a.backupSchedule.set(inst.ID, *run)
	select {
	case <-ctx.Done():
		j.cancel()
		<-j.done
		return ctx.Err()
	case <-j.done:
	}
	if j.final.Error != "" {
		if j.final.blocked != "" {
			run.blockedSlot, run.blockedState = slot, inst.State
			run.next = time.Now().Add(5 * time.Minute)
		}
		return errors.New(j.final.Error)
	}
	run.slot = slot
	return nil
}

func checkPolicy(path, name string, expected offsite.Assignment) error {
	plan, err := offsite.ReadSchedule(path)
	if err != nil || plan == nil {
		return errors.New("backup schedule unavailable")
	}
	current, err := plan.Resolve(path, name)
	got, want := current.Config.CaptureOptions(), expected.Config.CaptureOptions()
	if err != nil || current.Hash != expected.Hash || got.Incremental != want.Incremental || got.ImageMode != want.ImageMode {
		return errors.New("backup policy changed; retry next tick")
	}
	return nil
}

func haLivePolicyError(p offsite.Assignment) error {
	if !p.Freeze {
		return errors.New("live HA backup requires freeze: true and a --ha-v1 freeze_command")
	}
	return provision.CheckHAHook(p.Config.FreezeCommand)
}

func (a *App) scheduledCapture(ctx context.Context, s *offsite.Store, inst model.Instance, r offsiteRequest, out *backupResult) error {
	r.options.CheckPolicy = func() error { return checkPolicy(r.storesPath, r.name, *r.policy) }
	if err := r.options.CheckPolicy(); err != nil {
		return err
	}
	if err := a.checkBackupStart(ctx, inst); err != nil {
		return err
	}
	op, eligible, err := a.scheduleOwner(ctx, inst)
	ha := op.ID != ""
	if err != nil || !eligible {
		return errors.New("cannot confirm backup ownership")
	}
	recheck := func() error {
		if ha {
			if err := a.provisioner.CheckHABackupMaintenance(ctx, inst, r.storeID, r.policy.Hash); err != nil {
				return err
			}
		} else if err := a.provisioner.CheckSeriesOwner(ctx, inst); err != nil {
			return err
		}
		return r.options.CheckPolicy()
	}
	var blocked error
	if ha && inst.State == model.StateReady {
		blocked = haLivePolicyError(*r.policy)
	} else if ha && r.policy.Freeze {
		blocked = errors.New("live HA policy requires a running owner; use a manual backup while stopped")
	}
	if blocked != nil {
		// The previous owner may already have covered the slot. Never run a
		// dump or a guest hook just to find out, nor trust the status cache.
		if err := a.provisioner.ResolveHAPublication(ctx, inst, s, r.storeID); err != nil {
			return err
		}
		if err := recheck(); err != nil {
			return err
		}
		m := maintenance(inst.BackupSeries(), *r.policy)
		m.TestOnly, m.Recheck = true, recheck
		info, rawErr := s.PublishedSlot(ctx, m.Series, r.options.Slot, r.policy.Hash, &m, provision.ValidateOffsite)
		if rawErr == nil && info.ID == "" {
			out.blocked = "maintenance_required"
			if inst.State == model.StateStopped {
				out.blocked = "live_guest_required"
			}
			return errors.Join(blocked, r.options.CheckPolicy())
		}
		return errors.Join(out.created(info, rawErr), r.options.CheckPolicy())
	}
	info, rawErr := a.provisioner.CreateOffsite(ctx, inst, r.freezeCommand, s, r.storeID, r.options)
	captureErr := out.created(info, rawErr)
	if err := r.options.CheckPolicy(); err != nil {
		return errors.Join(captureErr, err)
	}
	if errors.Is(rawErr, offsite.ErrUnlock) || errors.Is(rawErr, offsite.ErrPublishUnknown) || errors.Is(rawErr, provision.ErrThawUnconfirmed) {
		return captureErr
	}
	// A blocked live capture must not suppress a due test of an existing
	// generation. Only a successful capture authorizes retention.
	if captureErr != nil {
		if err := recheck(); err != nil {
			return errors.Join(captureErr, err)
		}
		m := maintenance(inst.BackupSeries(), *r.policy)
		m.TestOnly, m.Recheck = true, recheck
		results, err := s.MaintainBatch(ctx, []offsite.Maintenance{m}, false, provision.ValidateOffsite)
		err = errors.Join(err, results[m.Series].Err)
		return errors.Join(captureErr, backupResult{Action: "restore-test"}.storeError(err, false))
	}
	return nil
}

func (a *App) checkBackupStart(ctx context.Context, inst model.Instance) error {
	pending, err := a.store.HasLiveMigrationStart(ctx, inst)
	if err != nil {
		return errors.New("cannot check migration start grant")
	}
	if pending {
		return errors.New("migration start pending")
	}
	return nil
}

func maintenance(series string, p offsite.Assignment) offsite.Maintenance {
	return offsite.Maintenance{Series: series, PolicyHash: p.Hash, KeepDays: p.KeepDays, TestInterval: time.Duration(p.TestDays) * 24 * time.Hour}
}

// Never hold a batch of instance locks during remote reads. Recheck the
// assignment after queued captures and before retiring any generation.
func (a *App) maintainScheduled(ctx context.Context, path string, batch []scheduledVM, haLocked bool) {
	started := time.Now()
	var requests []offsite.Maintenance
	var pending []scheduledVM
	for _, vm := range batch {
		m := maintenance(vm.inst.BackupSeries(), vm.p)
		if haLocked {
			// Switch and lifecycle mutations require our instance lock. Check
			// the local binding and on-disk policy without spawning a runner.
			m.BeforeDelete = func() error {
				op, err := a.store.HAForName(ctx, vm.inst.Name)
				if err != nil || op.ID != vm.run.owner || op.Generation != vm.run.generation || op.InstanceID != vm.inst.ID || op.Source != a.cfg.Hostname || op.Phase != "completed" || op.Step != "owned" {
					return errors.New("HA backup ownership changed")
				}
				return checkPolicy(path, vm.inst.Name, vm.p)
			}
		}
		m.Recheck = func() error {
			if !haLocked {
				unlock := a.acquireInstance(vm.inst.Name, false)
				if unlock == nil {
					return errors.New("instance busy during backup maintenance")
				}
				defer unlock()
			}
			current, err := a.store.GetInstance(ctx, vm.inst.Name)
			if err != nil || current.ID != vm.inst.ID || current.BackupSeries() != m.Series {
				return errors.New("backup series changed")
			}
			if err := a.checkBackupStart(ctx, current); err != nil {
				return err
			}
			if haLocked {
				if err := a.provisioner.CheckHABackupMaintenance(ctx, current, vm.p.Config.StoreID, vm.p.Hash); err != nil {
					return err
				}
			} else if err := a.provisioner.CheckSeriesOwner(ctx, current); err != nil {
				return err
			}
			return checkPolicy(path, current.Name, vm.p)
		}
		if err := m.Recheck(); err != nil {
			if haLocked {
				a.logHA(haAudit{origin: "scheduler", action: "backup-maintenance", name: vm.inst.Name, id: vm.run.owner, generation: vm.run.generation, reason: "maintenance_blocked", duration: time.Since(started)})
			}
			a.recordSchedule(ctx, vm.inst, vm.run, err)
			continue
		}
		requests = append(requests, m)
		pending = append(pending, vm)
	}
	if len(requests) == 0 {
		return
	}
	s, err := offsite.Open(pending[0].p.Config)
	var results map[string]offsite.SeriesResult
	if err == nil {
		results, err = s.MaintainBatch(ctx, requests, false, provision.ValidateOffsite)
	}
	for i, vm := range pending {
		result := results[requests[i].Series]
		problem := err
		if problem == nil {
			problem = result.Err
		}
		// Bound stale receipts from remote clients without rechecking all
		// chunk objects. Retry failed maintenance separately from capture.
		now := time.Now()
		next := time.Unix(vm.run.slot+int64(vm.p.EveryHours)*3600, 0)
		refresh := now.Add(time.Hour)
		if problem != nil {
			refresh = now.Add(15 * time.Minute)
			if !errors.Is(problem, offsite.ErrPolicyConflict) {
				problem = backupResult{Action: "restore-test or retention"}.storeError(problem, false)
			}
		} else if result.Latest.ID == "" || result.LastTest.IsZero() {
			vm.run.slot = 0
			refresh = now
			problem = errors.New("cannot confirm restore-test receipt")
		} else if due := result.LastTest.Add(requests[i].TestInterval); due.Before(refresh) {
			refresh = due
		}
		if refresh.Before(next) {
			next = refresh
		}
		vm.run.next = next
		a.recordSchedule(ctx, vm.inst, vm.run, problem)
		if haLocked {
			a.logHA(haAudit{origin: "scheduler", action: "backup-maintenance", name: vm.inst.Name, id: vm.run.owner, generation: vm.run.generation, reason: haErrorReason(problem), duration: time.Since(started)})
		}
		if haLocked && problem == nil {
			a.log.Info("HA backup maintenance completed", "instance", vm.inst.Name, "slot", vm.run.slot)
		}
	}
}

type scheduleRow struct {
	Name         string          `json:"name"`
	Series       string          `json:"series_id"`
	Policy       string          `json:"policy"`
	Store        string          `json:"store,omitempty"`
	Job          string          `json:"job_id,omitempty"`
	Last         time.Time       `json:"last_backup,omitzero"`
	Test         time.Time       `json:"last_restore_test,omitzero"`
	TestedBackup time.Time       `json:"tested_backup,omitzero"`
	Next         time.Time       `json:"next_backup,omitzero"`
	Problem      string          `json:"problem,omitempty"`
	Preview      *offsite.Report `json:"preview,omitempty"`
	fallback     string
}

func (a *App) showBackupSchedule(ctx context.Context, path string, dry bool, format outputFormat) (commandResult, error) {
	plan, err := offsite.ReadSchedule(path)
	if err != nil {
		return commandFailure(1, err)
	}
	rows := []scheduleRow{}
	if plan != nil {
		instances, err := a.store.ListInstances(ctx, false)
		if err != nil {
			return commandFailure(1, err)
		}
		batches := make(map[string][]statusRequest)
		for _, inst := range instances {
			if inst.KindName() != model.KindVM {
				continue
			}
			op, eligible, err := a.scheduleOwner(ctx, inst)
			if err != nil {
				return commandFailure(1, err)
			}
			if !eligible {
				continue
			}
			p, err := plan.Resolve(path, inst.Name)
			row := scheduleRow{Name: inst.Name, Series: inst.BackupSeries(), Policy: p.Name, Store: p.Store}
			if err == nil && p.Name != "exclude" {
				if r := a.backupSchedule.get(inst.ID); r.hash == p.Hash {
					row.Job, row.Problem = r.job, r.problem
				}
				id := p.Config.StoreID
				batches[id] = append(batches[id], statusRequest{len(rows), p, op.ID != "" && inst.State == model.StateReady})
			}
			if err != nil {
				row.Problem = err.Error()
			}
			rows = append(rows, row)
		}
		for _, batch := range batches {
			scheduleStatus(ctx, batch, dry, rows)
		}
	}
	if format == outputFormatJSON {
		return jsonResult(map[string]any{"enabled": plan != nil, "instances": rows})
	}
	var b strings.Builder
	fmt.Fprintf(&b, "enabled: %t\n", plan != nil)
	stamp := func(t time.Time) string {
		if t.IsZero() {
			return "-"
		}
		return t.UTC().Format(time.RFC3339)
	}
	for _, r := range rows {
		fmt.Fprintf(&b, "%s policy=%s store=%s series=%s last=%s restore-test=%s tested-backup=%s next=%s job=%s %s\n", r.Name, r.Policy, r.Store, r.Series, stamp(r.Last), stamp(r.Test), stamp(r.TestedBackup), stamp(r.Next), r.Job, r.Problem)
		if r.Preview != nil {
			fmt.Fprintf(&b, "  would expire: %v\n", r.Preview.Expired)
		}
	}
	return commandResult{stdout: b.String()}, nil
}

type statusRequest struct {
	index     int
	p         offsite.Assignment
	runningHA bool
}

func scheduleStatus(ctx context.Context, batch []statusRequest, dry bool, rows []scheduleRow) {
	cfg := batch[0].p.Config
	var err error
	var results map[string]offsite.SeriesResult
	if dry {
		var requests []offsite.Maintenance
		for _, q := range batch {
			requests = append(requests, maintenance(rows[q.index].Series, q.p))
		}
		var s *offsite.Store
		s, err = offsite.Open(cfg)
		if err == nil {
			results, err = s.MaintainBatch(ctx, requests, true, provision.ValidateOffsite)
		}
	} else {
		var series []string
		for _, q := range batch {
			series = append(series, rows[q.index].Series)
		}
		results, err = offsite.ObserveSchedule(ctx, cfg, series)
	}
	now := time.Now()
	for _, q := range batch {
		row := &rows[q.index]
		r, ok := results[row.Series]
		if err != nil || !ok || r.Err != nil && !errors.Is(r.Err, offsite.ErrPolicyConflict) {
			row.Problem = "cannot read backup inventory or verify replacement"
			continue
		}
		row.Last, row.Test, row.TestedBackup = r.Latest.CreatedAt, r.LastTest, r.TestedBackup
		row.fallback = r.Latest.Fallback
		slot := q.p.Slot(now)
		covered, conflict := r.SlotCovered(slot, q.p.Hash)
		if conflict != nil {
			row.Problem = conflict.Error()
			continue
		}
		if covered {
			slot += int64(q.p.EveryHours) * 3600
		} else if q.runningHA && row.Problem == "" {
			if err := haLivePolicyError(q.p); err != nil {
				row.Problem = err.Error()
			}
		}
		row.Next = time.Unix(slot, 0).UTC()
		if r.Err != nil {
			// A later manual backup can block retention, not erase coverage.
			row.Problem = r.Err.Error()
		} else if dry {
			row.Preview = &r.Report
		}
	}
}
