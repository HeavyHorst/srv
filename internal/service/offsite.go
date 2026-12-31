package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"srv/internal/front"
	"srv/internal/model"
	"srv/internal/offsite"
	"srv/internal/provision"
	"srv/internal/transfer"
	"srv/internal/vmrunner"
)

func isOffsiteBackup(args []string) bool {
	return front.ClassifyBackup(args) != front.LocalBackup
}

type offsiteRequest struct {
	storage                 string
	action, store, name, id string
	instanceID              string
	freeze, wait, dryRun    bool
	automatic               bool
	storeID                 string
	options                 offsite.CreateOptions
	policy                  *offsite.Assignment
	storesPath              string
	freezeCommand           []string
	days                    int
	targets                 map[string]string
}

var offsiteUsage = errors.New("invalid offsite backup arguments; see help backup")

func parseOffsite(args []string) (offsiteRequest, error) {
	var r offsiteRequest
	if len(args) >= 2 && args[1] == "schedule" && (len(args) == 2 || len(args) == 3 && args[2] == "--dry-run") {
		return offsiteRequest{action: "schedule", wait: true, dryRun: len(args) == 3}, nil
	}
	if len(args) == 4 && args[1] == "init" && args[2] == "--store" && args[3] != "" && !strings.HasPrefix(args[3], "--") {
		return offsiteRequest{action: "init", wait: true, store: args[3]}, nil
	}
	if len(args) < 3 {
		return r, offsiteUsage
	}
	r.action = args[1]
	args = args[2:]
	value := func() string {
		if len(args) == 0 || strings.HasPrefix(args[0], "--") {
			return ""
		}
		v := strings.TrimSpace(args[0])
		args = args[1:]
		return v
	}
	if r.action != "vacuum" && r.action != "purge" {
		first := value()
		if first == "" {
			return r, offsiteUsage
		}
		switch r.action {
		case "status", "watch":
			if len(args) != 0 {
				return r, offsiteUsage
			}
			r.id = first
			return r, nil
		case "create", "list":
			r.name = first
		case "verify", "restore-test":
			r.id = first
		case "restore":
			r.id, r.name = first, value()
			if r.name == "" {
				return r, offsiteUsage
			}
			var err error
			r.targets, args, err = parseVolumeTargets(args, "")
			if err != nil {
				return r, err
			}
		default:
			return r, offsiteUsage
		}
	}
	var confirm bool
	for len(args) > 0 {
		flag := args[0]
		args = args[1:]
		switch {
		case flag == "--storage" && r.action == "restore" && r.storage == "":
			if r.storage = value(); !validIntegrationName.MatchString(r.storage) {
				return r, offsiteUsage
			}
		case flag == "--store" && r.store == "":
			if r.store = value(); r.store == "" {
				return r, offsiteUsage
			}
		case flag == "--wait" && !r.wait && r.action != "list":
			r.wait = true
		case flag == "--freeze" && !r.freeze && r.action == "create":
			r.freeze = true
		case flag == "--automatic" && !r.automatic && (r.action == "create" || r.action == "restore-test" || r.action == "vacuum"):
			r.automatic = true
		case flag == "--dry-run" && !r.dryRun && (r.action == "vacuum" || r.action == "purge"):
			r.dryRun = true
		case flag == "--confirm" && !confirm && r.action == "purge":
			confirm = true
		case flag == "--instance-id" && r.instanceID == "" && r.action == "purge":
			v := value()
			id, err := uuid.Parse(v)
			if err != nil || id == uuid.Nil || len(v) != 36 {
				return r, errors.New("--instance-id requires a nonzero UUID")
			}
			r.instanceID = id.String()
		case flag == "--keep-days" && r.days == 0 && r.action == "vacuum":
			days, err := strconv.Atoi(value())
			if err != nil || days < 7 || days > 365000 {
				return r, errors.New("--keep-days must be between 7 and 365000")
			}
			r.days = days
		default:
			return r, offsiteUsage
		}
	}
	if r.store == "" || r.action == "vacuum" && r.days == 0 {
		return r, offsiteUsage
	}
	if r.action == "purge" && (r.instanceID == "" || confirm == r.dryRun) {
		return r, errors.New("purge requires --instance-id UUID and exactly one of --dry-run or --confirm")
	}
	return r, nil
}

type backupResult struct {
	blocked    string
	JobID      string          `json:"job_id,omitempty"`
	Action     string          `json:"action"`
	Status     string          `json:"status"`
	Store      string          `json:"store"`
	Name       string          `json:"instance,omitempty"`
	InstanceID string          `json:"instance_id,omitempty"`
	ID         string          `json:"backup_id,omitempty"`
	Backup     *offsite.Info   `json:"backup,omitempty"`
	Report     *offsite.Report `json:"report,omitempty"`
	Error      string          `json:"error,omitempty"`
}

func (r backupResult) render(format outputFormat) (commandResult, error) {
	var result commandResult
	if format == outputFormatJSON {
		var err error
		result, err = jsonResult(r)
		if err != nil {
			return result, err
		}
	} else {
		var b strings.Builder
		if r.JobID != "" {
			fmt.Fprintln(&b, "job-id:", r.JobID)
		}
		fmt.Fprintf(&b, "action: %s\nstatus: %s\nstore: %s\n", r.Action, r.Status, r.Store)
		if r.Name != "" {
			fmt.Fprintln(&b, "instance:", r.Name)
		}
		if r.InstanceID != "" {
			fmt.Fprintln(&b, "instance-id:", r.InstanceID)
		}
		if r.ID != "" {
			fmt.Fprintln(&b, "backup-id:", r.ID)
		}
		if r.Report != nil {
			if err := json.NewEncoder(&b).Encode(r.Report); err != nil {
				return commandResult{exitCode: 1}, err
			}
		}
		result.stdout = b.String()
	}
	if r.Error != "" {
		result.stderr, result.exitCode = r.Error+"\n", 1
		return result, errors.New(r.Error)
	}
	return result, nil
}

const maxBackupJobs = 128

type backupJobs struct {
	mu     sync.Mutex
	closed bool
	jobs   []*backupJob            // bounded history of background jobs only
	active map[*backupJob]struct{} // foreground and background
}

type backupJob struct {
	initial backupResult
	final   backupResult // published by closing done
	done    chan struct{}
	cancel  context.CancelFunc
}

func (j *backupJob) completed() bool {
	select {
	case <-j.done:
		return true
	default:
		return false
	}
}

// Track both kinds of work until cleanup finishes, before the database closes.
func (b *backupJobs) beginLocked(parent context.Context) (context.Context, *backupJob) {
	ctx, cancel := context.WithCancel(parent)
	j := &backupJob{done: make(chan struct{}), cancel: cancel}
	if b.active == nil {
		b.active = make(map[*backupJob]struct{})
	}
	b.active[j] = struct{}{}
	return ctx, j
}

func (b *backupJobs) finish(j *backupJob) {
	j.cancel()
	b.mu.Lock()
	delete(b.active, j)
	close(j.done)
	b.mu.Unlock()
}

func (b *backupJobs) beginForeground(parent context.Context) (context.Context, func(), error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil, nil, errors.New("server shutting down")
	}
	ctx, j := b.beginLocked(parent)
	return ctx, func() { b.finish(j) }, nil
}

func (b *backupJobs) shutdown() {
	b.mu.Lock()
	b.closed = true
	jobs := slices.Collect(maps.Keys(b.active))
	b.mu.Unlock()
	for _, j := range jobs {
		j.cancel()
	}
	for _, j := range jobs {
		<-j.done
	}
}

func (b *backupJobs) find(id string) *backupJob {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, j := range b.jobs {
		if j.initial.JobID == id {
			return j
		}
	}
	return nil
}

func (a *App) startBackupJob(parent context.Context, r offsiteRequest, run func(context.Context, *backupResult) error) (*backupJob, error) {
	b := &a.backupJobs
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil, errors.New("server shutting down")
	}
	if len(b.jobs) == maxBackupJobs {
		i := slices.IndexFunc(b.jobs, (*backupJob).completed)
		if i < 0 {
			return nil, errors.New("too many active backup jobs")
		}
		b.jobs = slices.Delete(b.jobs, i, i+1)
	}
	ctx, j := b.beginLocked(context.WithoutCancel(parent))
	j.initial = r.result()
	j.initial.JobID = uuid.NewString()
	b.jobs = append(b.jobs, j)
	go func() {
		defer b.finish(j)
		j.final = j.initial.execute(ctx, run)
	}()
	return j, nil
}

func (r offsiteRequest) result() backupResult {
	return backupResult{Action: r.action, Store: r.store, Name: r.name, InstanceID: r.instanceID, ID: r.id, Status: "running"}
}

func (r backupResult) execute(ctx context.Context, run func(context.Context, *backupResult) error) backupResult {
	r.finish(run(ctx, &r))
	return r
}

func (r *backupResult) finish(err error) {
	r.Status = "succeeded"
	if err != nil {
		r.Status, r.Error = "failed", err.Error()
	}
}

func (b *backupJobs) status(ctx context.Context, r offsiteRequest, format outputFormat) (commandResult, error) {
	j := b.find(r.id)
	if j == nil {
		return commandFailure(1, errors.New("unknown backup job"))
	}
	if r.action == "watch" {
		select {
		case <-ctx.Done():
			return commandFailure(1, ctx.Err())
		case <-j.done:
		}
	} else if !j.completed() {
		return j.initial.render(format)
	}
	return j.final.render(format)
}

func (a *App) cmdOffsiteBackup(ctx context.Context, actor model.Actor, args []string, format outputFormat, storesPath string) (commandResult, error) {
	if !a.isAdmin(actor) {
		return commandFailure(1, errors.New("offsite backup requires admin access"))
	}
	r, err := parseOffsite(args)
	if err != nil {
		return commandFailure(2, err)
	}
	if r.action == "status" || r.action == "watch" {
		return a.backupJobs.status(ctx, r, format)
	}
	if r.wait || r.action == "list" {
		var done func()
		ctx, done, err = a.backupJobs.beginForeground(ctx)
		if err != nil {
			return commandFailure(1, err)
		}
		defer done()
	}
	if r.action == "schedule" {
		return a.showBackupSchedule(ctx, storesPath, r.dryRun, format)
	}
	cfg, err := offsite.ReadStore(storesPath, r.store)
	if err != nil {
		return commandFailure(1, err)
	}
	r.storeID, r.options = cfg.StoreID, cfg.CaptureOptions()
	if r.automatic || r.action == "vacuum" {
		plan, e := offsite.ReadSchedule(storesPath)
		if e != nil || plan != nil {
			return commandFailure(1, errors.New("disable legacy timers and use backup schedule for policy retention"))
		}
	}
	if r.freeze {
		if len(cfg.FreezeCommand) == 0 || !strings.HasPrefix(cfg.FreezeCommand[0], "/") {
			return commandFailure(1, errors.New("--freeze requires an absolute freeze_command for this store"))
		}
		r.freezeCommand = cfg.FreezeCommand
	}
	s, err := offsite.Open(cfg)
	if err != nil {
		return commandFailure(1, errors.New("cannot open backup store"))
	}
	if r.action == "init" {
		id, err := s.Initialize(ctx)
		if err != nil {
			return commandFailure(1, r.result().storeError(err, false))
		}
		if format == outputFormatJSON {
			return jsonResult(map[string]string{"store_id": id})
		}
		return commandResult{stdout: "store-id: " + id + "\n"}, nil
	}
	if r.action == "list" {
		return r.list(ctx, s, format)
	}
	run := func(ctx context.Context, out *backupResult) error {
		return a.runOffsite(ctx, actor, s, r, out)
	}
	if r.wait {
		return r.result().execute(ctx, run).render(format)
	}
	j, err := a.startBackupJob(ctx, r, run)
	if err != nil {
		return commandFailure(1, err)
	}
	return j.initial.render(format)
}

func (r offsiteRequest) list(ctx context.Context, s *offsite.Store, format outputFormat) (commandResult, error) {
	infos, err := s.List(ctx, r.name)
	if err != nil {
		return commandFailure(1, r.result().storeError(err, false))
	}
	if format == outputFormatJSON {
		return jsonResult(map[string]any{"instance": r.name, "store": r.store, "backups": infos})
	}
	var b strings.Builder
	fmt.Fprintln(&b, "ID\tCreated At\tSize (bytes)\tUploaded (bytes)\tInstance UUID")
	for _, info := range infos {
		fmt.Fprintf(&b, "%s\t%s\t%d\t%d\t%s\n", info.ID, info.CreatedAt.Format(time.RFC3339), info.SizeBytes, info.UploadedBytes, info.InstanceID)
	}
	return commandResult{stdout: b.String()}, nil
}

// Caller holds the instance lock. A stop can arrive between acquiring it
// and reading the binding, so check for an already queued stop as well.
func (a *App) interruptibleHAWork(ctx context.Context, inst model.Instance) (context.Context, func()) {
	work, cancel := context.WithCancel(ctx)
	a.lockMu.Lock()
	entry := a.locks[inst.Name]
	entry.workInstanceID, entry.abortWork = inst.ID, cancel
	if entry.stops[inst.ID] > 0 {
		cancel()
	}
	a.lockMu.Unlock()
	return work, func() {
		a.lockMu.Lock()
		entry.workInstanceID, entry.abortWork = "", nil
		entry.syncJob, entry.syncID, entry.syncRound = "", "", 0
		a.lockMu.Unlock()
		cancel()
	}
}

func (a *App) runOffsite(ctx context.Context, actor model.Actor, s *offsite.Store, r offsiteRequest, out *backupResult) (result error) {
	if r.action == "restore" {
		ctx = transfer.WithPriority(ctx, transfer.Restore)
	} else if r.automatic {
		ctx = transfer.WithPriority(ctx, transfer.Backup)
	}
	if r.name != "" {
		unlock := a.acquireInstance(r.name, false)
		if unlock == nil {
			return errors.New("instance is busy; retry backup operation later")
		}
		if r.action == "restore" {
			defer a.syncManagedGatewaysBestEffort()
		}
		defer unlock()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var err error
	var imported bool
	switch r.action {
	case "create":
		r.options.JobID = out.JobID
		ctx = vmrunner.WithHAPeerCheck(ctx, a.checkHAReplica)
		inst, err := a.store.GetInstance(ctx, r.name)
		if err != nil || r.instanceID != "" && r.instanceID != inst.ID {
			return errors.New("backup instance missing or replaced")
		}
		if a.cfg.HA != nil {
			if op, e := a.store.HAForName(ctx, inst.Name); e == nil && op.InstanceID == inst.ID {
				var done func()
				ctx, done = a.interruptibleHAWork(ctx, inst)
				defer done()
				started := time.Now()
				defer func() {
					reason := haErrorReason(result)
					switch {
					case out.blocked != "":
						reason = out.blocked
					case errors.Is(result, offsite.ErrPublishUnknown):
						reason = "publication_unconfirmed"
					case errors.Is(result, provision.ErrHAPublishReceipt):
						reason = "receipt_cleanup"
					case errors.Is(result, provision.ErrThawUnconfirmed):
						reason = "thaw_unconfirmed"
					case a.provisioner.HAPublicationPending(r.storeID, inst.BackupSeries()):
						reason = "publication_unconfirmed"
					case result != nil && ctx.Err() != nil:
						reason = haErrorReason(ctx.Err())
					}
					origin := "local"
					if r.policy != nil {
						origin = "scheduler"
					}
					a.logHA(haAudit{origin: origin, actor: actor.UserLogin, action: "backup", name: inst.Name, id: op.ID, generation: op.Generation, reason: reason, duration: time.Since(started)})
				}()
			}
		}
		if r.policy != nil {
			return a.scheduledCapture(ctx, s, inst, r, out)
		}
		return out.created(a.provisioner.CreateOffsite(ctx, inst, r.freezeCommand, s, r.storeID, r.options))
	case "restore":
		if inst, found, e := a.store.FindInstance(ctx, r.name); e != nil {
			return e
		} else if found && inst.State != model.StateDeleted {
			return errors.New("restore refuses to replace an existing instance")
		}
		var inst model.Instance
		err = s.Restore(ctx, r.id, func(metadata json.RawMessage, load func(string, int64, io.Writer) error) error {
			var e error
			inst, e = a.provisioner.RestoreOffsite(ctx, actor, r.name, r.storage, metadata, load)
			imported = e == nil
			return e
		})
		if err == nil {
			return a.applyRestoredVolumeTargets(ctx, inst, r.targets)
		}
	case "verify":
		err = s.Verify(ctx, r.id, provision.ValidateOffsite)
	case "restore-test":
		err = s.RestoreTest(ctx, r.id, provision.ValidateOffsite)
		a.backupSchedule.invalidate(r.storeID)
	case "vacuum", "purge":
		var report offsite.Report
		if r.action == "purge" {
			report, err = s.Purge(ctx, r.instanceID, r.dryRun)
		} else {
			report, err = s.Vacuum(ctx, r.days, r.dryRun, provision.ValidateOffsite)
		}
		if err == nil {
			out.Report = &report
		}
	}
	return out.storeError(err, imported)
}

func (a *App) applyRestoredVolumeTargets(ctx context.Context, inst model.Instance, targets map[string]string) error {
	if len(targets) == 0 {
		return nil
	}
	if inst.State != model.StateStopped {
		return errors.New("restored VM is not stopped; volume targets not applied")
	}
	if err := a.provisioner.ApplyVolumeTargets(ctx, inst.Name, targets); err != nil {
		return fmt.Errorf("restored VM stopped; retry remaining conversions with volume move: %w", err)
	}
	return nil
}

func (r *backupResult) created(info offsite.Info, err error) error {
	if errors.Is(err, provision.ErrHAReadWindow) {
		r.blocked = "read_window_insufficient"
	}
	if blocked, ok := err.(provision.OffsiteBlocked); ok {
		return blocked
	}
	if errors.Is(err, offsite.ErrPublishUnknown) {
		r.ID = info.ID
		return r.storeError(err, false)
	}
	if info.ID != "" {
		r.Backup, r.ID = &info, info.ID
		if err != nil && !errors.Is(err, offsite.ErrUnlock) && !errors.Is(err, provision.ErrHAPublishReceipt) {
			return errors.New("backup committed; local reference update failed, next backup may require a full scan")
		}
	}
	return r.storeError(err, false)
}

// Storage errors may contain authenticated URLs. Never persist them in
// job history or return them to the SSH command audit.
func (r backupResult) storeError(err error, imported bool) error {
	if err == nil {
		return nil
	}
	const warning = "failed to release store lock; check and recover the store lock before retrying"
	if errors.Is(err, provision.ErrHAPublishReceipt) {
		msg := provision.ErrHAPublishReceipt
		if r.Backup != nil {
			msg = fmt.Errorf("backup committed; %w", msg)
		}
		if errors.Is(err, offsite.ErrUnlock) {
			return errors.Join(msg, errors.New(warning))
		}
		return msg
	}
	if errors.Is(err, offsite.ErrPublishUnknown) {
		if errors.Is(err, offsite.ErrUnlock) {
			return errors.Join(offsite.ErrPublishUnknown, errors.New(warning))
		}
		return offsite.ErrPublishUnknown
	}
	thaw := errors.Is(err, provision.ErrThawUnconfirmed)
	if errors.Is(err, offsite.ErrUnlock) {
		switch {
		case thaw:
			return errors.Join(provision.ErrThawUnconfirmed, errors.New(warning))
		case r.Action == "create" && r.ID != "":
			return errors.New("backup committed; " + warning)
		case imported:
			return fmt.Errorf("restored VM %s exists stopped; volume targets skipped; %s", r.Name, warning)
		default:
			return errors.New(warning)
		}
	}
	if thaw {
		return provision.ErrThawUnconfirmed
	}
	if errors.Is(err, offsite.ErrSlotConflict) {
		return offsite.ErrSlotConflict
	}
	for _, reason := range []error{provision.ErrFreezeStopped, provision.ErrOfflineVolume} {
		if errors.Is(err, reason) {
			return reason
		}
	}
	return fmt.Errorf("offsite backup %s failed", r.Action)
}
