package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/google/uuid"
	"srv/internal/model"
	"srv/internal/store"
	"srv/internal/transfer"
	"srv/internal/vmrunner"
)

func haPreCopyID(id string) bool {
	u, err := uuid.Parse(id)
	return err == nil && u != uuid.Nil && u.String() == id
}

func (a *App) cmdHAPreCopy(ctx context.Context, actor string, req commandRequest) (result commandResult, err error) {
	args := req.args
	h := a.cfg.HA
	source := 0
	if a.cfg.Hostname == h.Data[1].Name {
		source = 1
	}
	target := h.Data[1-source].Name
	if h.Data[source].Name != a.cfg.Hostname || len(args) < 6 {
		return commandFailure(2, errors.New("invalid HA pre-copy command; see help ha"))
	}
	limit := 20 * time.Second
	if args[1] == "sync" || args[1] == "abort" {
		limit = 24 * time.Hour
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	verb, name, id := args[1], args[2], args[len(args)-1]
	plan := verb == "plan"
	if plan {
		id = uuid.NewString()
	} else if args[len(args)-2] != "--request-id" || !haPreCopyID(id) {
		return commandFailure(2, errors.New("--request-id requires a canonical UUID"))
	}
	var op store.HAOperation
	audit := haAudit{actor: actor, id: id, action: "precopy-" + verb}
	defer func() { a.logLocalHA(audit, op, err) }()
	gen := int64(1)
	var requested int64
	var interval, budget time.Duration
	if verb == "enable" && len(args) > 8 && len(args)%2 == 0 {
		for i := 6; i < len(args)-2; i += 2 {
			d, e := time.ParseDuration(args[i+1])
			if e != nil || d <= 0 {
				return commandFailure(2, errors.New("invalid HA duration"))
			}
			switch {
			case args[i] == "--sync-interval" && interval == 0 && d >= time.Second:
				interval = d
			case args[i] == "--max-downtime" && budget == 0:
				budget = d
			default:
				return commandFailure(2, errors.New("invalid HA pre-copy option"))
			}
		}
		args = args[:8]
	}
	switch {
	case (plan && len(args) == 6 || verb == "enable" && len(args) == 8) && args[3] == "--to" && args[4] == target && args[5] == "--pre-copy":
	case verb == "disable" && len(args) == 10 && args[3] == "--pool" && args[4] == "local" && args[5] == "--generation" && args[7] == "--pre-copy":
		gen, err = strconv.ParseInt(args[6], 10, 64)
		if err != nil || gen < 1 {
			return commandFailure(2, errors.New("stale_generation"))
		}
	case (verb == "sync" || verb == "commit" || verb == "abort") && len(args) == 7 && args[3] == "--round" && haPreCopyID(args[2]) && args[2] != id:
		requested, err = strconv.ParseInt(args[4], 10, 64)
		if err != nil || requested < 0 || strconv.FormatInt(requested, 10) != args[4] {
			return commandFailure(1, errors.New("stale HA pre-copy round"))
		}
		op, err = a.store.HAOperation(ctx, args[2])
		if err != nil || op.Source != a.cfg.Hostname || op.Target != target || op.Actor != actor || op.Topology != h.Digest() || (op.Action != "precopy-enable" && op.Action != "precopy-disable") {
			return commandFailure(1, errors.New("unknown HA pre-copy binding"))
		}
		name, gen = op.Name, op.Generation
	default:
		return commandFailure(2, errors.New("invalid HA pre-copy destination, action or round; see help ha"))
	}
	audit.name, audit.generation = name, gen
	unlock := a.acquireInstance(name, false)
	if unlock == nil && verb == "abort" && requested == op.Round && op.Action == "precopy-enable" {
		// Never interrupt a backup, a replacement job or a different round.
		if _, lookup := a.store.HAOperation(ctx, id); errors.Is(lookup, sql.ErrNoRows) {
			a.lockMu.Lock()
			entry := a.locks[name]
			match := entry != nil && entry.workInstanceID == op.InstanceID && entry.syncJob == op.ID && entry.syncRound == requested && entry.syncID != id
			if match {
				entry.abortWork()
			}
			a.lockMu.Unlock()
			if match {
				unlock = a.lockInstance(name)
			}
		}
	}
	if unlock == nil {
		return commandFailure(1, errors.New("instance_busy"))
	}
	defer unlock()
	if verb == "abort" {
		// Cancellation can leave a newer placement or a dirty candidate.
		current, e := a.store.HAOperation(ctx, op.ID)
		if e != nil || current.HAEnableRequest != op.HAEnableRequest || current.ResourceID != op.ResourceID || current.Payload != op.Payload || current.Action != op.Action {
			return commandFailure(1, errors.New("HA pre-copy binding changed"))
		}
		op = current
	}
	inst, err := a.store.GetInstance(ctx, name)
	if err != nil {
		return commandFailure(1, err)
	}
	ctx, done := a.interruptibleHAWork(ctx, inst)
	defer done()
	if op.ID != "" {
		if inst.ID != op.InstanceID {
			return commandFailure(1, errors.New("HA instance changed"))
		}
		var b haBinding
		if json.Unmarshal([]byte(op.Payload), &b) != nil || b.Round != nil || b.Request.Action != "" || b.Request.PreCopy == nil ||
			b.Request.PreCopy.Version != 1 || b.Request.PreCopy.AbortID != "" || "precopy-"+b.Request.PreCopy.Direction != op.Action ||
			b.Request.OperationID != op.ID || b.Request.Name != op.Name || b.Request.InstanceID != op.InstanceID || b.Request.Set.ResourceID != op.ResourceID ||
			b.Request.Set.Source != source || b.Request.Set.Topology != op.Topology || b.Request.Generation != op.Generation || b.Request.PreCopy.Actor != actor {
			return commandFailure(1, errors.New("invalid HA pre-copy receipt"))
		}
		switch {
		case verb == "sync" && op.Action == "precopy-enable":
			a.lockMu.Lock()
			entry := a.locks[name]
			entry.syncJob, entry.syncID, entry.syncRound = op.ID, id, requested
			a.lockMu.Unlock()
			op, err = a.syncHA(ctx, op, b, id, requested)
		case requested != op.Round:
			return commandFailure(1, errors.New("stale HA pre-copy round"))
		case verb == "abort":
			if err = a.abortHAPreCopy(ctx, op, b, id); err != nil {
				return commandFailure(1, err)
			}
			op, err = a.store.HAOperation(ctx, op.ID)
		default:
			if err = a.store.RecordHAPreCopyRejection(ctx, op, id, actor, verb, requested); err != nil {
				return commandFailure(1, err)
			}
			return commandFailure(1, errors.New("HA pre-copy data path unavailable; no copy or stop performed"))
		}
		if err != nil {
			return commandFailure(1, err)
		}
		return haOperationResult(req, op)
	}
	key := store.HAEnableRequest{ID: id, Actor: actor, InstanceID: inst.ID, Name: name, Source: a.cfg.Hostname, Target: target, Topology: h.Digest()}
	if !plan {
		old, lookup := a.store.HAOperation(ctx, id)
		if lookup == nil {
			var saved haBinding
			if old.HAEnableRequest != key || old.Action != audit.action || old.Generation != gen || json.Unmarshal([]byte(old.Payload), &saved) != nil || saved.Interval != interval || saved.Budget != budget {
				return commandFailure(1, errors.New("HA request ID already bound"))
			}
			return haOperationResult(req, old)
		}
		if !errors.Is(lookup, sql.ErrNoRows) {
			return commandFailure(1, lookup)
		}
	}
	r := haReport{Name: name, instanceID: inst.ID, Source: key.Source, Target: target, Witness: h.Witness.Name, Downtime: "unknown", Blockers: []string{}, PreCopy: true, Replication: "kernel managed"}
	b, err := a.preflightHAPreCopy(ctx, inst, key, source, gen, verb == "disable", interval, budget, &r)
	if plan {
		rates, ok := a.transfers.Rates[h.Data[source].Pool]
		if !ok {
			rates = a.transfers.Rates[""]
		}
		r.LocalIO = fmt.Sprintf("source by pool; DRBD read %d B/s, write %d B/s (0 = unlimited)", rates[transfer.Read], rates[transfer.Write])
		if err != nil {
			r.Blockers = append(r.Blockers, "precopy_preflight_failed")
		}
		if req.format == outputFormatJSON {
			return jsonResult(r)
		}
		return commandResult{stdout: r.text()}, nil
	}
	if err != nil {
		return commandFailure(1, err)
	}
	if len(r.Blockers) != 0 {
		return commandFailure(1, fmt.Errorf("HA blocked: %v", r.Blockers))
	}
	payload, err := json.Marshal(b)
	if err != nil {
		return commandFailure(1, err)
	}
	op = store.HAOperation{HAEnableRequest: key, Action: audit.action, Phase: "pending", Step: "preparing", Generation: gen, ResourceID: b.Request.Set.ResourceID, Payload: string(payload)}
	if err = a.store.BeginHAPreCopy(ctx, op, b.Previous, &inst, nil); err != nil {
		return commandFailure(1, err)
	}
	if err = a.preCopyPair(ctx, b, "precopy-reserve"); err == nil {
		err = a.store.SetHAPreCopyPhase(ctx, op, "running")
	}
	if err != nil {
		return commandFailure(1, errors.Join(err, a.store.SetHAPreCopyPhase(context.WithoutCancel(ctx), op, "recovery_required")))
	}
	op.Phase = "running"
	return haOperationResult(req, op)
}

func (a *App) preflightHAPreCopy(ctx context.Context, inst model.Instance, key store.HAEnableRequest, source int, gen int64, disable bool, interval, budget time.Duration, r *haReport) (b haBinding, err error) {
	direction := "enable"
	if !disable {
		volumes, blockers := a.provisioner.HAPlanPreCopyDisks(ctx, inst)
		r.Blockers = append(r.Blockers, blockers...)
		if err = r.sizeDisks(volumes); err != nil {
			return b, err
		}
		r.Nodes = a.haInventory(ctx, inst.Name)
		r.checkNodes()
		r.checkResources(a.cfg.HA)
		if len(r.Blockers) != 0 {
			return b, nil
		}
		b.Config, err = a.provisioner.HAConfig(ctx, inst, true)
		if err != nil {
			return b, err
		}
		b.bindEnable(inst, key.ID, source, key.Topology, volumes)
		b.Request.Set.ResourceID = uuid.NewString()
	} else {
		direction = "disable"
		old, e := a.store.HAForName(ctx, inst.Name)
		if e != nil || old.Step != "owned" || old.Phase != "completed" || old.Action == "takeover" || old.Generation != gen || old.Source != key.Source || old.Target != key.Target || old.InstanceID != key.InstanceID || old.Topology != key.Topology || json.Unmarshal([]byte(old.Payload), &b) != nil || b.Request.OperationID != old.ID || b.Request.Set.ResourceID != old.ResourceID || b.Request.Set.Source != source || b.Request.Generation != gen {
			return b, errors.New("stale HA owner or generation")
		}
		config, e := a.provisioner.HAConfig(ctx, inst, false)
		if e != nil || !bytes.Equal(config, b.Config) {
			return b, errors.New("HA configuration changed")
		}
		b = haBinding{Request: vmrunner.HARequest{Set: b.Request.Set, Name: inst.Name, InstanceID: inst.ID, Disks: b.Request.Disks, Generation: gen, OperationID: key.ID}, Config: config, Previous: old.ID}
	}
	if inst.State != model.StateReady || inst.FirecrackerPID <= 1 || inst.StartRequestID == "" || inst.StartBootID == "" {
		return b, errors.New("running VM required")
	}
	owner, err := vmrunner.ObserveHALiveOwner(inst.StartRequestID, inst.StartBootID, inst.FirecrackerPID)
	if err != nil {
		return b, err
	}
	b.Interval, b.Budget = interval, budget
	b.Request.PreCopy = &vmrunner.HAPreCopy{Version: 1, Direction: direction, Owner: owner, Series: inst.BackupSeries(), Previous: b.Previous, Actor: key.Actor}
	data, err := json.Marshal(b)
	if err != nil {
		return b, err
	}
	b.Request.PreCopy.Binding = fmt.Sprintf("%x", sha256.Sum256(data))
	return b, a.preCopyPair(ctx, b, "precopy-check")
}

func (a *App) preCopyPair(ctx context.Context, b haBinding, action string) error {
	b.Request.Action = action
	source := b.Request.Set.Source
	order := [2]int{source, 1 - source}
	if action == "precopy-abort" {
		order = [2]int{1 - source, source}
	}
	for _, node := range order {
		res, err := a.callHA(ctx, node, b)
		if err != nil || !b.Request.MatchesPreCopy(res) {
			return errors.Join(fmt.Errorf("%s: missing HA pre-copy v1 receipt for %s", a.cfg.HA.Data[node].Name, action), err)
		}
	}
	return nil
}

func (a *App) abortHAPreCopy(ctx context.Context, op store.HAOperation, b haBinding, id string) error {
	if err := a.store.BeginHAPreCopyAbort(ctx, op, id, op.Actor); err != nil {
		return err
	}
	// The client ID belongs to the source database. Both runners close the
	// same immutable job even if a restored database lost that client ID.
	abortID := uuid.NewSHA1(uuid.NameSpaceOID, []byte("ha-abort:"+op.ID)).String()
	if op.Step != "aborted" && op.Action == "precopy-enable" {
		if err := a.abortHAEnableRound(ctx, b, op, abortID); err != nil {
			return err
		}
	}
	b.Request.PreCopy.AbortID = abortID
	if err := a.preCopyPair(ctx, b, "precopy-abort"); err != nil {
		return err
	}
	return a.store.FinishHAPreCopyAbort(ctx, op, id, op.Actor)
}

func (a *App) abortHAEnableRound(ctx context.Context, b haBinding, op store.HAOperation, abortID string) error {
	if op.RoundData == "" {
		// SQLite may have rolled back before the first sync. Only use the
		// runner's placement for teardown; never publish it as a sync base.
		q := b.Request
		p := *q.PreCopy
		p.AbortID = abortID
		q.Action, q.PreCopy = "precopy-abort-check", &p
		res, err := vmrunner.NewClient(a.cfg.VMRunnerSocketPath).ApplyHA(ctx, q)
		if err != nil {
			return err
		}
		if res.Set.Nodes[q.Set.Source].Port == 0 {
			return nil
		}
		data, err := json.Marshal(haRoundState{Set: res.Set})
		if err != nil {
			return err
		}
		op.RoundData = string(data)
	}
	return a.cleanupHARound(ctx, b, op, abortID)
}

func (b haBinding) teardownRound() bool {
	return b.Round != nil && (b.Round.Action == "down" || b.Round.Action == "purge")
}

// The disable peer keeps its ordinary standby binding so it can still fence
// a failed owner. Only enable needs a new SQLite name and network reservation.
func (a *App) peerPreCopy(ctx context.Context, b haBinding, actor string, identity store.HAStandbyIdentity) (res vmrunner.HAResult, err error) {
	q := b.Request
	p := q.PreCopy
	if p.Version != 1 || p.Series != identity.BackupSeries || p.Previous != b.Previous || len(q.Disks) != len(q.Set.Sizes) || b.LiveRejoin != nil || b.Running || b.Release != "" || b.Digest != "" || b.Backup != "" {
		return res, errors.New("inconsistent HA pre-copy binding")
	}
	runner := vmrunner.NewClient(a.cfg.VMRunnerSocketPath)
	if p.Direction == "disable" {
		if b.Round != nil {
			return res, errors.New("HA rounds require an enable reservation")
		}
		if q.Action != "precopy-abort" {
			check := b
			check.Request.Action = "standby-preflight"
			check.Request.PreCopy = nil
			if _, err := a.peerTransition(ctx, check, actor); err != nil {
				return res, err
			}
		}
		return runner.ApplyHA(ctx, q)
	}
	if p.Direction != "enable" {
		return res, errors.New("invalid HA pre-copy direction")
	}
	old, lookup := a.store.HAOperation(ctx, q.OperationID)
	if lookup != nil && !errors.Is(lookup, sql.ErrNoRows) {
		return res, lookup
	}
	// Normalize the wire action so reserve and abort compare the same intent.
	prep := *p
	prep.AbortID = ""
	intent := b
	intent.Round = nil
	intent.Request.Action, intent.Request.PreCopy = "", &prep
	payload, err := json.Marshal(intent)
	if err != nil {
		return res, err
	}
	op := store.HAOperation{HAEnableRequest: store.HAEnableRequest{ID: q.OperationID, Actor: actor, InstanceID: q.InstanceID, Name: q.Name, Source: a.cfg.HA.Data[q.Set.Source].Name, Target: a.cfg.Hostname, Topology: q.Set.Topology}, ResourceID: q.Set.ResourceID, Generation: q.Generation, Action: "precopy-enable", Step: "preparing", Phase: "pending", Payload: string(payload)}
	if lookup == nil {
		op.Phase, op.Step = old.Phase, old.Step
		if op != old {
			// After rollback an unrelated request can own this ID. Never
			// release it; let the runner verify only our original teardown.
			if old.Action != op.Action || old.ResourceID != op.ResourceID {
				if b.teardownRound() {
					return b.applyRound(ctx, runner)
				}
				if q.Action == "precopy-abort" {
					return runner.ApplyHA(ctx, q)
				}
			}
			return res, errors.New("HA request ID already bound")
		}
	}
	if b.Round != nil {
		// A restored peer may have no reservation in SQLite. Only teardown
		// can rely on the runner's exact job and target journals alone.
		if (lookup != nil || op.Phase != "running") && !b.teardownRound() {
			return res, errors.New("missing HA peer reservation")
		}
		return b.applyRound(ctx, runner)
	}
	if q.Action == "precopy-abort" {
		res, err = runner.ApplyHA(ctx, q)
		if err == nil && lookup == nil && op.Step != "aborted" {
			err = a.store.ReleaseHAPreCopyStandby(ctx, op)
		}
		return res, err
	}
	if lookup == nil && (op.Step != "preparing" || op.Phase != "running") {
		return res, errors.New("HA pre-copy no longer active")
	}
	if lookup != nil {
		if err := a.store.CheckHAPreCopyStandby(ctx, op, identity); err != nil {
			return res, err
		}
		if _, err = a.provisioner.HAStandbyDisks(ctx, b.Config, q); err != nil {
			return res, err
		}
	}
	// Consult the runner first: an abort may already have closed this ID
	// without SQLite ever seeing the corresponding reservation.
	res, err = runner.ApplyHA(ctx, q)
	if err != nil || q.Action == "precopy-check" || lookup == nil {
		return res, err
	}
	if err = a.store.BeginHAPreCopy(ctx, op, "", nil, &identity); err == nil {
		err = a.store.SetHAPreCopyPhase(ctx, op, "running")
	}
	return res, err
}
