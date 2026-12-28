package service

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"srv/internal/model"
	"srv/internal/store"
	"srv/internal/vmrunner"
)

type liveRejoin struct {
	Version int                  `json:"version"`
	Owner   vmrunner.HALiveOwner `json:"owner"`
	Boots   [3]string            `json:"boots"`
	Stopped bool                 `json:"stopped,omitempty"`
}

func (l liveRejoin) valid(owner int) bool {
	if l.Version != 1 || l.Owner.BootID != l.Boots[owner] || l.Owner.RequestID == "" || l.Owner.PID <= 1 || l.Owner.Ticks == 0 {
		return false
	}
	for i, boot := range l.Boots {
		id, err := uuid.Parse(boot)
		if err != nil || id == uuid.Nil || id.String() != boot || slices.Contains(l.Boots[:i], boot) {
			return false
		}
	}
	return true
}

func (a *App) cmdHARejoin(ctx context.Context, actor string, req commandRequest) (result commandResult, err error) {
	args := req.args
	if len(args) == 3 && args[2] == "--inventory" {
		ops, err := a.store.HABindings(ctx)
		if err != nil {
			return commandFailure(1, err)
		}
		if req.format == outputFormatJSON {
			return jsonResult(ops)
		}
		var out strings.Builder
		for _, op := range ops {
			fmt.Fprintf(&out, "%s %s generation %d %s %s/%s %s\n", op.Name, op.ResourceID, op.Generation, op.Source, op.Phase, op.Step, op.ID)
		}
		return commandResult{stdout: out.String()}, nil
	}
	if len(args) < 7 || args[3] != "--generation" || args[5] != "--request-id" {
		return commandFailure(2, errors.New("usage: ha rejoin NAME --generation N --request-id ID [--live [--stopped] [--connect]]"))
	}
	var mode rejoinMode
	options := args[7:]
	if len(options) > 0 && options[0] == "--live" {
		mode.live, options = true, options[1:]
		if len(options) > 0 && options[0] == "--stopped" {
			mode.stopped, options = true, options[1:]
		}
		if len(options) > 0 && options[0] == "--connect" {
			mode.connect, options = true, options[1:]
		}
	}
	if len(options) > 0 {
		return commandFailure(2, errors.New("expected [--live [--stopped] [--connect]]"))
	}
	gen, err := strconv.ParseInt(args[4], 10, 64)
	id, e := uuid.Parse(args[6])
	if err != nil || gen < 1 || e != nil || id == uuid.Nil || id.String() != args[6] {
		return commandFailure(2, errors.New("expected positive generation and canonical request UUID"))
	}
	audit := haAudit{actor: actor, action: "rejoin", id: args[6], name: args[2], generation: gen}
	if mode.live {
		audit.action += "-live"
	}
	if mode.stopped {
		audit.action += "-stopped"
	}
	if mode.connect {
		audit.action += "-connect"
	}
	var op store.HAOperation
	defer func() { a.logLocalHA(audit, op, err) }()
	unlock := a.acquireInstance(args[2], false)
	if unlock == nil {
		return commandFailure(1, errors.New("instance_busy"))
	}
	defer unlock()
	op, err = a.rejoin(ctx, args[2], gen, args[6], actor, mode)
	if err != nil {
		return commandFailure(1, err)
	}
	return haOperationResult(req, op)
}

// Every resource must have a known owner before any path can be opened.
// The returning node still has the displaced owners in its old database.
func (a *App) rejoinResources(ctx context.Context, op store.HAOperation, displaced *store.HAOperation) ([]string, error) {
	ops, err := a.store.HABindings(ctx)
	if err != nil {
		return nil, err
	}
	if displaced != nil {
		// Only this peer request has established a matching displaced owner.
		i := slices.Index(ops, *displaced)
		if i < 0 || !a.haMaintenance {
			return nil, errors.New("changed displaced HA binding")
		}
		ops[i] = op
	}
	return activeRejoinResources(ops, a.cfg.HA.Digest(), a.cfg.Hostname, a.haMaintenance)
}

func activeRejoinResources(ops []store.HAOperation, topology, host string, maintenance bool) ([]string, error) {
	var ids []string
	for _, op := range ops {
		// A retired standby retains a start fence, not a replica to reconnect.
		if op.Action == "disable" && op.Phase == "completed" && op.Step == "retired" {
			continue
		}
		stable := op.Phase == "completed" && (op.Step == "owned" || op.Step == "standby" && maintenance)
		pending := op.Action == "rejoin" && (op.Step == "reserved" || op.Step == "isolated" || op.LiveRejoin && op.Step == "connecting") && (op.Phase == "running" || op.Phase == "recovery_required")
		if (!stable && !pending) || op.Topology != topology || !maintenance && op.Source != host {
			return nil, fmt.Errorf("unresolved HA binding: %s", op.Name)
		}
		ids = append(ids, op.ResourceID)
	}
	slices.Sort(ids)
	return ids, nil
}

func (a *App) beginRejoin(ctx context.Context, op store.HAOperation, b haBinding, id, actor string, displaced *store.HAOperation) (store.HAOperation, error) {
	b.Request.Rejoin = nil
	b.Previous, b.Release, b.Running = op.ID, "", false
	b.Request.OperationID, b.Request.TakeoverBoot = id, ""
	b.Request.Action = "recover-owner"
	if a.haMaintenance {
		b.Request.Action = "recover-standby"
	}
	payload, err := json.Marshal(b)
	if err != nil {
		return op, err
	}
	owner := a.cfg.HA.Data[b.Request.Set.Source].Name
	if displaced != nil {
		return a.store.BeginDisplacedHARejoin(ctx, op, *displaced, id, actor, owner, string(payload))
	}
	return a.store.BeginHARejoin(ctx, op, id, actor, owner, string(payload))
}

type rejoinMode struct{ live, stopped, connect bool }

func (a *App) rejoin(ctx context.Context, name string, gen int64, id, actor string, mode rejoinMode) (store.HAOperation, error) {
	live, connect := mode.live, mode.connect
	op, err := a.store.HAForName(ctx, name)
	var b haBinding
	h := a.cfg.HA
	if err != nil || op.Source != a.cfg.Hostname || op.Generation != gen || op.Topology != h.Digest() || json.Unmarshal([]byte(op.Payload), &b) != nil {
		return op, errors.New("stale HA rejoin binding")
	}
	q := b.Request
	owner := q.Set.Source
	peer := 1 - owner
	if owner < 0 || owner > 1 || h.Data[owner].Name != op.Source || h.Data[peer].Name != op.Target || h.Data[peer].Asset == "" || q.Name != name || q.InstanceID != op.InstanceID || q.OperationID != op.ID || q.Generation != gen || q.Set.ResourceID != op.ResourceID || q.Set.Topology != op.Topology {
		return op, errors.New("invalid HA owner receipt")
	}
	if op.ID == id {
		if op.Action != "rejoin" || op.Actor != actor || live != (b.LiveRejoin != nil) || live && !b.LiveRejoin.valid(owner) {
			return op, errors.New("rejoin request ID already bound")
		}
		if mode.stopped && !connect && op.Step == "connecting" {
			return op, errors.New("already connecting; resume with --live --connect")
		}
		if mode.stopped && connect && !b.LiveRejoin.Stopped {
			return op, errors.New("first confirm isolation with --live --stopped")
		}
		if op.Phase == "completed" || live && !mode.stopped && !connect && op.Step != "reserved" {
			return op, nil
		}
	} else if op.Step != "owned" || op.Phase != "completed" {
		return op, errors.New("expected current HA owner or original rejoin ID")
	}
	if connect && (op.ID != id || op.Step != "isolated" && op.Step != "connecting") {
		return op, errors.New("--connect requires an isolated live rejoin with the same request ID")
	}
	if op.ID != id {
		if _, err := a.store.HAOperation(ctx, id); !errors.Is(err, sql.ErrNoRows) {
			return op, errors.Join(err, errors.New("rejoin request ID already bound"))
		}
		b.LiveRejoin = nil
	}
	inst, err := a.store.GetInstance(ctx, name)
	if err != nil || inst.ID != op.InstanceID {
		return op, errors.New("missing HA owner instance")
	}
	// Before connect the operator must explicitly choose a stopped check.
	// Once authorized, a guest exit can only continue the original direction.
	stopped := mode.stopped || live && op.ID == id && op.Step == "connecting" && inst.State == model.StateStopped
	if live && !stopped {
		if b.LiveRejoin != nil && b.LiveRejoin.Stopped {
			return op, errors.New("rejoin requires the stopped owner")
		}
		if inst.State != model.StateReady || inst.FirecrackerPID <= 1 || inst.StartBootID == "" || inst.StartRequestID == "" {
			return op, errors.New("live rejoin requires a running HA owner")
		}
		observed, err := vmrunner.ObserveHALiveOwner(inst.StartRequestID, inst.StartBootID, inst.FirecrackerPID)
		if err != nil || b.LiveRejoin != nil && b.LiveRejoin.Owner != observed {
			return op, errors.Join(err, errors.New("live HA owner changed"))
		}
		if b.LiveRejoin == nil {
			b.LiveRejoin = &liveRejoin{Version: 1, Owner: observed}
		}
	} else if inst.State != model.StateStopped || inst.FirecrackerPID != 0 || inst.StopSaveState {
		return op, errors.New("stop the HA owner before rejoin")
	}
	config, err := a.provisioner.HAConfig(ctx, inst, false)
	if err != nil || !bytes.Equal(config, b.Config) {
		return op, errors.New("rejoin owner configuration changed")
	}
	ids, err := a.rejoinResources(ctx, op, nil)
	if err != nil {
		return op, err
	}
	prev := op
	if op.ID == id {
		prev, err = a.store.HAOperation(ctx, b.Previous)
	}
	if err != nil || prev.ResourceID != op.ResourceID || prev.Generation != op.Generation || prev.Step != "owned" || prev.Phase != "completed" {
		return op, errors.New("missing rejoin predecessor")
	}
	remoteID := prev.ID
	var takeoverBoot string
	if prev.Action == "takeover" {
		var before haBinding
		if json.Unmarshal([]byte(prev.Payload), &before) != nil || before.Previous == "" || before.Request.Action != "takeover" || before.Request.OperationID != prev.ID || before.Request.TakeoverBoot == "" || before.Request.Generation != gen || !reflect.DeepEqual(before.Request.Set, q.Set) {
			return op, errors.New("missing takeover predecessor")
		}
		remoteID, takeoverBoot = before.Previous, before.Request.TakeoverBoot
	}
	b.Request.OperationID, b.Request.TakeoverBoot = id, ""
	// Stopped rejoin otherwise preflights only the returning node. Check
	// the local intent before reserving or resuming either direction.
	if boot, err := a.haReceipt(ctx, owner, b, "backup-check", "backup-clear"); err != nil {
		return op, err
	} else if takeoverBoot != "" && boot != takeoverBoot {
		return op, errors.New("HA takeover boot changed")
	}
	markStopped := stopped && b.LiveRejoin != nil && !b.LiveRejoin.Stopped
	if markStopped {
		b.LiveRejoin.Stopped = true
	}
	var grant *vmrunner.HALiveGrant
	call := func(node int, action string, lineage []vmrunner.HAGeneration) (vmrunner.HAResult, error) {
		proof := &vmrunner.HARejoin{Previous: remoteID, Resources: ids}
		if node == owner {
			proof.Previous = prev.ID
		}
		if live && b.LiveRejoin == nil {
			// Only the owner can recover a reservation lost with SQLite.
			proof.Stopped, proof.Version = true, 2
		} else if live {
			proof.Live, proof.Version, proof.ExpectedBoot = &b.LiveRejoin.Owner, b.LiveRejoin.protocol(), b.LiveRejoin.Boots[node]
			proof.Stopped = stopped
			if node == owner {
				proof.Returning = lineage
				if action != "rejoin-preflight" {
					proof.Reservation = &vmrunner.HALiveReservation{Actor: actor, Boots: b.LiveRejoin.Boots}
				}
			} else if action == "rejoin-link" {
				proof.Grant = grant
			}
		} else {
			proof.Owner = lineage
		}
		b.Request.Action, b.Request.Rejoin = action, proof
		out := b
		if node == peer && takeoverBoot != "" && (action == "rejoin-preflight" || action == "rejoin-probe" || action == "rejoin-isolate") {
			// Attest the completed takeover to the authenticated returning
			// peer, not the witness or the local owner runner.
			out.Previous, out.Request.TakeoverBoot = prev.ID, takeoverBoot
		}
		r, err := a.callHA(ctx, node, out)
		if err != nil {
			return r, fmt.Errorf("%s on node %d: %w", action, node, err)
		}
		if r.RejoinVersion != proof.Version || r.BootID == "" || proof.ExpectedBoot != "" && r.BootID != proof.ExpectedBoot || !reflect.DeepEqual(r.Set, b.Request.Set) {
			return r, errors.New("invalid HA rejoin response")
		}
		return r, nil
	}
	if op.ID != id {
		// A second ID on the same maintenance boot must not replace either binding.
		nodes := []int{peer}
		if live {
			nodes = []int{owner, peer, 2}
		}
		restored := false
		for _, node := range nodes {
			r, err := call(node, "rejoin-preflight", nil)
			if err == nil && node == owner && r.Reservation != nil {
				if r.Reservation.Actor != actor || r.Step != "isolated" && r.Step != "owned" {
					return op, errors.New("conflicting live rejoin reservation")
				}
				if stopped {
					if r.ReservedOwner == nil || r.ReservedOwner.BootID != r.BootID {
						return op, errors.New("missing stopped rejoin owner receipt")
					}
					b.LiveRejoin = &liveRejoin{Version: 1, Owner: *r.ReservedOwner, Stopped: true}
				}
				b.LiveRejoin.Boots = r.Reservation.Boots
				restored = true
				break
			}
			if err != nil || r.Step != "eligible" || stopped {
				return op, errors.Join(err, errors.New("host not eligible for rejoin"))
			}
			if live {
				b.LiveRejoin.Boots[node] = r.BootID
			}
		}
		if live && !b.LiveRejoin.valid(owner) {
			return op, errors.New("invalid live rejoin boots")
		}
		if live && !restored {
			probe, err := call(peer, "rejoin-probe", nil)
			if err != nil || probe.Step != "eligible" || len(probe.Lineage) != len(q.Set.Sizes) {
				return op, errors.Join(err, errors.New("missing isolated peer lineage"))
			}
			// Fence new starts before publishing reserved in SQLite. The
			// grant used to connect is always obtained afresh below.
			if local, err := call(owner, "rejoin-isolate", probe.Lineage); err != nil || local.Step != "isolated" || local.Grant == nil {
				return op, errors.Join(err, errors.New("live direction not confirmed"))
			}
		}
		op, err = a.beginRejoin(ctx, op, b, id, actor, nil)
		if err != nil {
			return op, err
		}
	}
	remote, err := call(peer, "rejoin-isolate", nil)
	if err != nil {
		return op, err
	}
	var lineage []vmrunner.HAGeneration
	if remote.Step == "isolated" {
		w, err := call(2, "rejoin-isolate", nil)
		if err != nil || w.Step != "isolated" {
			return op, errors.Join(err, errors.New("witness did not confirm rejoin"))
		}
		var returning []vmrunner.HAGeneration
		if live {
			returning = remote.Lineage
		}
		local, err := call(owner, "rejoin-isolate", returning)
		if err != nil || local.Step != "isolated" {
			return op, errors.Join(err, errors.New("missing owner lineage"))
		}
		if live {
			grant = local.Grant
			if grant == nil || grant.Stopped != stopped || grant.OperationID != id || grant.Generation != gen || grant.Owner != b.LiveRejoin.Owner || len(grant.Lineage) != len(q.Set.Sizes) {
				return op, errors.New("invalid owner reservation")
			}
			if stopped {
				err = vmrunner.CheckHALineage(grant.Lineage, returning)
			} else {
				err = vmrunner.CheckHALiveLineage(grant.Lineage, returning)
			}
		} else {
			err = vmrunner.CheckHALineage(local.Lineage, remote.Lineage)
		}
		if err != nil {
			return op, err
		}
		lineage = local.Lineage
	}
	// A lost reply may leave the peer already connecting or synchronized.
	// Only its durable direction check permits continuation in those states.
	ahead := live && (remote.Step == "connecting" || remote.Step == "standby") && op.Step != "connecting"
	confirmResume := func() error {
		for _, node := range []int{2, owner} {
			r, err := call(node, "rejoin-resume", nil)
			finished := remote.Step == "standby" && (node == 2 && r.Step == "standby" || node == owner && r.Step == "owned")
			if err != nil || r.Step != "isolated" && !finished {
				return errors.Join(err, errors.New("unconfirmed rejoin boot"))
			}
		}
		return nil
	}
	if remote.Step == "connecting" || live && remote.Step == "standby" {
		if err := confirmResume(); err != nil {
			return op, err
		}
	} else if remote.Step != "isolated" && remote.Step != "standby" {
		return op, errors.New("unexpected rejoin phase")
	}
	if markStopped {
		op, err = a.store.MarkHARejoinStopped(ctx, op)
		if err != nil {
			return op, err
		}
	}
	if op.Step == "reserved" {
		if ahead {
			return a.store.RestoreHAConnecting(ctx, op)
		}
		return a.store.MarkHAIsolated(ctx, op)
	}
	if live && !connect {
		if ahead {
			return a.store.MarkHAConnecting(ctx, op)
		}
		return op, nil
	}
	if live && connect && op.Step == "isolated" {
		op, err = a.store.MarkHAConnecting(ctx, op)
		if err != nil {
			return op, err
		}
	}
	if live && op.Step != "connecting" || !live && op.Step != "isolated" {
		return op, errors.New("missing isolated rejoin checkpoint")
	}
	if live {
		// Each link needs fresh boot receipts from the other two nodes.
		r, err := call(peer, "rejoin-link", nil)
		if err != nil {
			return op, err
		}
		if r.MoreLinks {
			grant = nil
			if err := confirmResume(); err != nil {
				return op, err
			}
			if r, err := call(peer, "rejoin-link", nil); err != nil || r.MoreLinks {
				return op, err
			}
		}
	} else if remote.Step == "isolated" || remote.Step == "connecting" {
		if _, err := call(peer, "rejoin-connect", lineage); err != nil {
			return op, err
		}
	}
	for _, node := range []int{peer, 2, owner} {
		r, err := call(node, "rejoin-finish", nil)
		if err != nil {
			return op, err
		}
		if live && node == peer && r.Step == "connecting" {
			return op, nil
		}
		if node == owner && r.Step != "owned" || node != owner && r.Step != "standby" {
			return op, errors.New("rejoin not synchronized")
		}
	}
	return a.store.CompleteHARejoin(ctx, op, "owned")
}

func (l liveRejoin) protocol() int {
	if l.Stopped {
		return 2
	}
	return 1
}

func (b haBinding) validPeerRejoin(witness bool) bool {
	q, live := b.Request, b.LiveRejoin
	p := q.Rejoin
	if p.Reservation != nil || p.Returning != nil || witness && (q.Action == "rejoin-connect" || q.Action == "rejoin-link" || q.Action == "rejoin-probe") {
		return false
	}
	if live == nil {
		return !p.Stopped && p.Version == 0 && p.ExpectedBoot == "" && p.Live == nil && p.Grant == nil && q.Action != "rejoin-probe" && q.Action != "rejoin-link"
	}
	if q.Action == "rejoin-connect" || p.Stopped != live.Stopped || p.Version != live.protocol() || live.Version != 1 || p.Live == nil || *p.Live != live.Owner || p.Owner != nil || p.Grant != nil && q.Action != "rejoin-link" {
		return false
	}
	if p.Stopped && (q.Action == "rejoin-preflight" || q.Action == "rejoin-probe") {
		return false
	}
	if q.Action == "rejoin-preflight" {
		return p.ExpectedBoot == ""
	}
	node := 1 - q.Set.Source
	if witness {
		node = 2
	}
	return live.valid(q.Set.Source) && p.ExpectedBoot == live.Boots[node]
}

func (a *App) peerRejoin(ctx context.Context, b haBinding, actor string) (vmrunner.HAResult, error) {
	var zero vmrunner.HAResult
	q := b.Request
	op, err := a.store.HAForName(ctx, q.Name)
	if err != nil {
		return zero, err
	}
	var displaced *store.HAOperation
	var preparation haBinding
	if q.TakeoverBoot != "" && (!haPreCopyID(q.TakeoverBoot) || !haPreCopyID(b.Previous) || b.Previous == q.Rejoin.Previous || b.Previous == q.OperationID ||
		q.Rejoin.Live != nil && q.Rejoin.Live.BootID != q.TakeoverBoot || q.Action != "rejoin-preflight" && q.Action != "rejoin-probe" && q.Action != "rejoin-isolate") {
		return zero, errors.New("invalid takeover receipt")
	}
	if op.Action == "precopy-disable" {
		job := op
		displaced = &job
		op, err = a.store.DisplacedHAOwner(ctx, job, q.Rejoin.Previous)
		if err != nil || !a.haMaintenance || job.Source != a.cfg.Hostname || job.Target != a.cfg.HA.Data[q.Set.Source].Name ||
			q.TakeoverBoot == "" || b.Previous == job.ID || json.Unmarshal([]byte(job.Payload), &preparation) != nil {
			return zero, errors.New("unconfirmed takeover of HA preparation")
		}
	}
	q.TakeoverBoot = ""
	ids, err := a.rejoinResources(ctx, op, displaced)
	if err != nil || !slices.Equal(ids, q.Rejoin.Resources) {
		return zero, errors.New("rejoin resource lists differ")
	}
	var local haBinding
	if op.InstanceID != q.InstanceID || op.ResourceID != q.Set.ResourceID || json.Unmarshal([]byte(op.Payload), &local) != nil || !bytes.Equal(local.Config, b.Config) || len(local.Request.Disks) != len(q.Disks) {
		return zero, errors.New("missing local rejoin binding")
	}
	for i, d := range local.Request.Disks {
		if d.ID != q.Disks[i].ID || d.Attached != q.Disks[i].Attached || d.Block.SizeBytes != q.Disks[i].Block.SizeBytes {
			return zero, errors.New("rejoin disk changed")
		}
	}
	q.Disks = local.Request.Disks
	runner := vmrunner.NewClient(a.cfg.VMRunnerSocketPath)
	apply := func() (vmrunner.HAResult, error) {
		if displaced != nil {
			request := q
			request.TakeoverBoot = b.Request.TakeoverBoot
			return runner.ApplyDisplacedRejoin(ctx, request, preparation.Request)
		}
		return runner.ApplyHA(ctx, q)
	}
	owner := a.cfg.HA.Data[q.Set.Source].Name
	// A stopped retry may tighten an existing reservation, but may never
	// substitute a start attempt or return to the running protocol.
	stopPeer := op.ID == q.OperationID && local.LiveRejoin != nil && !local.LiveRejoin.Stopped && q.Rejoin.Stopped
	if stopPeer {
		if q.Action != "rejoin-isolate" && op.Phase != "completed" {
			return zero, errors.New("missing stopped peer check")
		}
		local.LiveRejoin.Stopped = true
	}
	if op.ID != q.OperationID {
		before := q.Set
		generation := q.Generation
		if op.Source != owner {
			before.Source = 1 - before.Source
			generation--
		}
		if (q.Action != "rejoin-isolate" && q.Action != "rejoin-preflight" && q.Action != "rejoin-probe") || op.Phase != "completed" || q.Rejoin.Previous != op.ID || generation != op.Generation || !reflect.DeepEqual(local.Request.Set, before) || (op.Source == owner) != (op.Step == "standby") {
			return zero, errors.New("wrong peer rejoin predecessor")
		}
		if displaced != nil {
			job := preparation.Request
			if job.PreCopy == nil || job.PreCopy.Direction != "disable" || job.PreCopy.Actor != displaced.Actor || job.PreCopy.Previous != op.ID || preparation.Previous != op.ID || job.OperationID != displaced.ID || job.Name != q.Name || job.InstanceID != q.InstanceID || job.Generation != op.Generation || !reflect.DeepEqual(job.Set, before) || !reflect.DeepEqual(job.Disks, q.Disks) || !bytes.Equal(preparation.Config, b.Config) {
				return zero, errors.New("displaced HA preparation changed")
			}
			if _, err := a.store.HAOperation(ctx, q.OperationID); !errors.Is(err, sql.ErrNoRows) {
				return zero, errors.New("rejoin request ID already bound")
			}
			preparation.Request.Action = "precopy-reserve"
		}
		if q.Action == "rejoin-preflight" {
			return apply()
		}
		if q.Action == "rejoin-isolate" {
			if displaced != nil {
				r, err := apply()
				if err != nil || r.Step != "invalidated" || r.Previous != displaced.ID || r.BootID == "" || r.RejoinVersion != q.Rejoin.Version || q.Rejoin.ExpectedBoot != "" && r.BootID != q.Rejoin.ExpectedBoot || !reflect.DeepEqual(r.Set, q.Set) {
					return zero, errors.Join(err, errors.New("unconfirmed displaced preparation"))
				}
			}
			local.Request, local.LiveRejoin = q, b.LiveRejoin
			if q.Rejoin.Stopped {
				// A restored peer database can still describe the old boot's
				// process. Reserve first, then reconcile and confirm the stop.
				original := *b.LiveRejoin
				original.Stopped = false
				local.LiveRejoin, stopPeer = &original, true
			}
			op, err = a.beginRejoin(ctx, op, local, q.OperationID, actor, displaced)
			if err != nil {
				return zero, err
			}
			displaced = nil
		}
	} else if op.Action != "rejoin" || op.Actor != actor || op.Generation != q.Generation || op.Source != owner || op.Target != a.cfg.Hostname || local.Previous != q.Rejoin.Previous || !reflect.DeepEqual(local.Request.Set, q.Set) || !reflect.DeepEqual(local.LiveRejoin, b.LiveRejoin) {
		return zero, errors.New("conflicting rejoin request")
	}
	if op.Step == "reserved" || q.Action == "rejoin-probe" {
		if q.Action != "rejoin-isolate" && q.Action != "rejoin-probe" {
			return zero, errors.New("returning host not isolated")
		}
		inst, found, err := a.store.FindInstance(ctx, q.Name)
		if err != nil {
			return zero, err
		}
		if found && inst.ID != q.InstanceID {
			return zero, errors.New("wrong local VM incarnation")
		}
		if found && (inst.State != model.StateStopped || inst.FirecrackerPID != 0) {
			switch {
			case inst.State == model.StateStopping:
				inst, err = a.finishHARejoinStop(ctx, inst)
			case previousBootRuntime(inst):
				inst, err = a.provisioner.ReconcileInstanceRuntime(ctx, q.Name)
			default:
				return zero, errors.New("unexpected runtime in maintenance")
			}
			if err != nil || inst.State != model.StateStopped || inst.FirecrackerPID != 0 {
				return zero, errors.Join(err, errors.New("old runtime not stopped"))
			}
		}
	}
	r, err := apply()
	if err != nil || r.BootID == "" || r.RejoinVersion != q.Rejoin.Version || q.Rejoin.ExpectedBoot != "" && r.BootID != q.Rejoin.ExpectedBoot || !reflect.DeepEqual(r.Set, q.Set) {
		return zero, errors.Join(err, errors.New("unconfirmed returning runner"))
	}
	if stopPeer && op.Phase != "completed" {
		op, err = a.store.MarkHARejoinStopped(ctx, op)
		if err != nil {
			return zero, err
		}
	}
	// SQLite may be older than the matching same-boot runner journal.
	if op.Step == "reserved" && (r.Step == "isolated" || r.Step == "connecting" || r.Step == "standby") {
		op, err = a.store.MarkHAIsolated(ctx, op)
		if err != nil {
			return zero, err
		}
	}
	if op.Step == "isolated" && r.Step == "standby" && (b.LiveRejoin == nil || q.Action == "rejoin-finish") {
		_, err = a.store.CompleteHARejoin(ctx, op, "standby")
	}
	return r, err
}
