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
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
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
	switch {
	case (plan && len(args) == 6 || verb == "enable" && len(args) == 8) && args[3] == "--to" && args[4] == target && args[5] == "--pre-copy":
	case verb == "disable" && len(args) == 10 && args[3] == "--pool" && args[4] == "local" && args[5] == "--generation" && args[7] == "--pre-copy":
		gen, err = strconv.ParseInt(args[6], 10, 64)
		if err != nil || gen < 1 {
			return commandFailure(2, errors.New("stale_generation"))
		}
	case (verb == "sync" || verb == "commit" || verb == "abort") && len(args) == 7 && args[3] == "--round" && haPreCopyID(args[2]) && args[2] != id:
		if args[4] != "0" {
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
	if unlock == nil {
		return commandFailure(1, errors.New("instance_busy"))
	}
	defer unlock()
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
		if verb != "abort" {
			if err = a.store.RecordHAPreCopyRejection(ctx, op, id, actor, verb, 0); err != nil {
				return commandFailure(1, err)
			}
			return commandFailure(1, errors.New("HA pre-copy data path unavailable; no copy or stop performed"))
		}
		if err = a.abortHAPreCopy(ctx, op, id, actor, source); err != nil {
			return commandFailure(1, err)
		}
		op, err = a.store.HAOperation(ctx, op.ID)
		if err != nil {
			return commandFailure(1, err)
		}
		return haOperationResult(req, op)
	}
	key := store.HAEnableRequest{ID: id, Actor: actor, InstanceID: inst.ID, Name: name, Source: a.cfg.Hostname, Target: target, Topology: h.Digest()}
	if !plan {
		old, lookup := a.store.HAOperation(ctx, id)
		if lookup == nil {
			if old.HAEnableRequest != key || old.Action != audit.action || old.Generation != gen {
				return commandFailure(1, errors.New("HA request ID already bound"))
			}
			return haOperationResult(req, old)
		}
		if !errors.Is(lookup, sql.ErrNoRows) {
			return commandFailure(1, lookup)
		}
	}
	r := haReport{Name: name, instanceID: inst.ID, Source: key.Source, Target: target, Witness: h.Witness.Name, Downtime: "unknown", Blockers: []string{}, PreCopy: true, LocalIO: "no transfer", Replication: "kernel managed"}
	b, err := a.preflightHAPreCopy(ctx, inst, key, source, gen, verb == "disable", &r)
	if plan {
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
	if err = a.preCopyPair(ctx, b, source, "precopy-reserve", "reserved"); err == nil {
		err = a.store.SetHAPreCopyPhase(ctx, op, "running")
	}
	if err != nil {
		return commandFailure(1, errors.Join(err, a.store.SetHAPreCopyPhase(context.WithoutCancel(ctx), op, "recovery_required")))
	}
	op.Phase = "running"
	return haOperationResult(req, op)
}

func (a *App) preflightHAPreCopy(ctx context.Context, inst model.Instance, key store.HAEnableRequest, source int, gen int64, disable bool, r *haReport) (b haBinding, err error) {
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
	b.Request.PreCopy = &vmrunner.HAPreCopy{Version: 1, Direction: direction, Owner: owner, Series: inst.BackupSeries(), Previous: b.Previous, Actor: key.Actor}
	data, err := json.Marshal(b)
	if err != nil {
		return b, err
	}
	b.Request.PreCopy.Binding = fmt.Sprintf("%x", sha256.Sum256(data))
	return b, a.preCopyPair(ctx, b, source, "precopy-check", "checked")
}

func (a *App) preCopyPair(ctx context.Context, b haBinding, source int, action, step string) error {
	b.Request.Action = action
	order := [2]int{source, 1 - source}
	if action == "precopy-abort" {
		order = [2]int{1 - source, source}
	}
	for _, node := range order {
		res, err := a.callHA(ctx, node, b)
		if err != nil || !b.Request.MatchesPreCopy(res) {
			return errors.Join(fmt.Errorf("%s: missing HA pre-copy v1 %s receipt", a.cfg.HA.Data[node].Name, step), err)
		}
	}
	return nil
}

func (a *App) abortHAPreCopy(ctx context.Context, op store.HAOperation, id, actor string, source int) error {
	var b haBinding
	if json.Unmarshal([]byte(op.Payload), &b) != nil || b.Request.PreCopy == nil || b.Request.PreCopy.Version != 1 || b.Request.OperationID != op.ID || b.Request.Name != op.Name || b.Request.InstanceID != op.InstanceID || b.Request.Set.ResourceID != op.ResourceID || b.Request.Set.Source != source || b.Request.Set.Topology != op.Topology || b.Request.Generation != op.Generation || b.Request.PreCopy.Actor != actor {
		return errors.New("invalid HA pre-copy receipt")
	}
	if err := a.store.BeginHAPreCopyAbort(ctx, op, id, actor); err != nil {
		return err
	}
	// The client ID belongs to the source database. Both runners close the
	// same immutable job even if a restored database lost that client ID.
	b.Request.PreCopy.AbortID = uuid.NewSHA1(uuid.NameSpaceOID, []byte("ha-abort:"+op.ID)).String()
	if err := a.preCopyPair(ctx, b, source, "precopy-abort", "aborted"); err != nil {
		return err
	}
	return a.store.FinishHAPreCopyAbort(ctx, op, id, actor)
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
	b.Request.Action, b.Request.PreCopy = "", &prep
	payload, err := json.Marshal(b)
	if err != nil {
		return res, err
	}
	op := store.HAOperation{HAEnableRequest: store.HAEnableRequest{ID: q.OperationID, Actor: actor, InstanceID: q.InstanceID, Name: q.Name, Source: a.cfg.HA.Data[q.Set.Source].Name, Target: a.cfg.Hostname, Topology: q.Set.Topology}, ResourceID: q.Set.ResourceID, Generation: q.Generation, Action: "precopy-enable", Step: "preparing", Phase: "pending", Payload: string(payload)}
	if lookup == nil {
		op.Phase, op.Step = old.Phase, old.Step
		if op != old {
			if q.Action == "precopy-abort" && (old.Action != op.Action || old.ResourceID != op.ResourceID) {
				// An unrelated SQLite request may have won the ID race after
				// preflight. Never release it; close only our runner intent.
				return runner.ApplyHA(ctx, q)
			}
			return res, errors.New("HA request ID already bound")
		}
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
