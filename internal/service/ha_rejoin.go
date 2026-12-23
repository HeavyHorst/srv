package service

import (
	"bytes"
	"context"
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

func (a *App) cmdHARejoin(ctx context.Context, actor string, req commandRequest) (commandResult, error) {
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
	if len(args) != 7 || args[3] != "--generation" || args[5] != "--request-id" {
		return commandFailure(2, errors.New("usage: ha rejoin NAME --generation N --request-id ID"))
	}
	gen, err := strconv.ParseInt(args[4], 10, 64)
	id, e := uuid.Parse(args[6])
	if err != nil || gen < 1 || e != nil || id == uuid.Nil || id.String() != args[6] {
		return commandFailure(2, errors.New("expected positive generation and canonical request UUID"))
	}
	unlock := a.acquireInstance(args[2], false)
	if unlock == nil {
		return commandFailure(1, errors.New("instance_busy"))
	}
	defer unlock()
	op, err := a.rejoin(ctx, args[2], gen, args[6], actor)
	if err != nil {
		return commandFailure(1, err)
	}
	return haOperationResult(req, op)
}

// Every resource must have a known owner before any path can be opened.
// The returning node still has the displaced owners in its old database.
func (a *App) rejoinResources(ctx context.Context) ([]string, error) {
	ops, err := a.store.HABindings(ctx)
	if err != nil {
		return nil, err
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
		pending := op.Action == "rejoin" && (op.Step == "reserved" || op.Step == "isolated") && (op.Phase == "running" || op.Phase == "recovery_required")
		if (!stable && !pending) || op.Topology != topology || !maintenance && op.Source != host {
			return nil, fmt.Errorf("unresolved HA binding: %s", op.Name)
		}
		ids = append(ids, op.ResourceID)
	}
	slices.Sort(ids)
	return ids, nil
}

func (a *App) beginRejoin(ctx context.Context, op store.HAOperation, b haBinding, id, actor string) (store.HAOperation, error) {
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
	return a.store.BeginHARejoin(ctx, op, id, actor, a.cfg.HA.Data[b.Request.Set.Source].Name, string(payload))
}

func (a *App) rejoin(ctx context.Context, name string, gen int64, id, actor string) (store.HAOperation, error) {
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
		if op.Action != "rejoin" || op.Actor != actor {
			return op, errors.New("rejoin request ID already bound")
		}
		if op.Phase == "completed" {
			return op, nil
		}
	} else if op.Step != "owned" || op.Phase != "completed" {
		return op, errors.New("expected current HA owner or original rejoin ID")
	}
	inst, err := a.store.GetInstance(ctx, name)
	if err != nil || inst.ID != op.InstanceID || inst.State != model.StateStopped || inst.FirecrackerPID != 0 {
		return op, errors.New("stop the HA owner before rejoin")
	}
	config, err := a.provisioner.HAConfig(ctx, inst, false)
	if err != nil || !bytes.Equal(config, b.Config) {
		return op, errors.New("rejoin owner configuration changed")
	}
	ids, err := a.rejoinResources(ctx)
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
	if prev.Action == "takeover" {
		var before haBinding
		if json.Unmarshal([]byte(prev.Payload), &before) != nil || before.Previous == "" {
			return op, errors.New("missing takeover predecessor")
		}
		remoteID = before.Previous
	}
	b.Request.OperationID, b.Request.TakeoverBoot = id, ""
	call := func(node int, action string, lineage []vmrunner.HAGeneration) (vmrunner.HAResult, error) {
		proof := &vmrunner.HARejoin{Previous: remoteID, Resources: ids, Owner: lineage}
		if node == owner {
			proof.Previous = prev.ID
		}
		b.Request.Action, b.Request.Rejoin = action, proof
		r, err := a.callHA(ctx, node, b)
		if err != nil {
			return r, fmt.Errorf("%s on node %d: %w", action, node, err)
		}
		if r.BootID == "" || !reflect.DeepEqual(r.Set, b.Request.Set) {
			return r, errors.New("invalid HA rejoin response")
		}
		return r, nil
	}
	if op.ID != id {
		// A second ID on the same maintenance boot must not replace either binding.
		if r, err := call(peer, "rejoin-preflight", nil); err != nil || r.Step != "eligible" {
			return op, errors.Join(err, errors.New("returning host not eligible for rejoin"))
		}
		op, err = a.beginRejoin(ctx, op, b, id, actor)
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
		local, err := call(owner, "rejoin-isolate", nil)
		if err != nil || local.Step != "isolated" || len(local.Lineage) != len(q.Set.Sizes) {
			return op, errors.Join(err, errors.New("missing owner lineage"))
		}
		if err := vmrunner.CheckHALineage(local.Lineage, remote.Lineage); err != nil {
			return op, err
		}
		if op.Step == "reserved" {
			return a.store.MarkHAIsolated(ctx, op)
		}
		lineage = local.Lineage
	}
	if op.Step != "isolated" {
		return op, errors.New("missing isolated rejoin checkpoint")
	}
	// A lost reply may leave the peer already connecting or synchronized.
	// Only its durable direction check permits continuation in those states.
	if remote.Step == "connecting" {
		for _, node := range []int{2, owner} {
			if r, err := call(node, "rejoin-resume", nil); err != nil || r.Step != "isolated" {
				return op, errors.Join(err, errors.New("unconfirmed rejoin boot"))
			}
		}
	}
	if remote.Step == "isolated" || remote.Step == "connecting" {
		if _, err := call(peer, "rejoin-connect", lineage); err != nil {
			return op, err
		}
	} else if remote.Step != "standby" {
		return op, errors.New("unexpected rejoin phase")
	}
	for _, node := range []int{peer, 2, owner} {
		r, err := call(node, "rejoin-finish", nil)
		if err != nil {
			return op, err
		}
		if node == owner && r.Step != "owned" || node != owner && r.Step != "standby" {
			return op, errors.New("rejoin not synchronized")
		}
	}
	return a.store.CompleteHARejoin(ctx, op, "owned")
}

func (a *App) peerRejoin(ctx context.Context, b haBinding, actor string) (vmrunner.HAResult, error) {
	var zero vmrunner.HAResult
	q := b.Request
	ids, err := a.rejoinResources(ctx)
	if err != nil || !slices.Equal(ids, q.Rejoin.Resources) {
		return zero, errors.New("rejoin resource lists differ")
	}
	op, err := a.store.HAForName(ctx, q.Name)
	var local haBinding
	if err != nil || op.InstanceID != q.InstanceID || op.ResourceID != q.Set.ResourceID || json.Unmarshal([]byte(op.Payload), &local) != nil || !bytes.Equal(local.Config, b.Config) || len(local.Request.Disks) != len(q.Disks) {
		return zero, errors.New("missing local rejoin binding")
	}
	for i, d := range local.Request.Disks {
		if d.ID != q.Disks[i].ID || d.Attached != q.Disks[i].Attached || d.Block.SizeBytes != q.Disks[i].Block.SizeBytes {
			return zero, errors.New("rejoin disk changed")
		}
	}
	q.Disks = local.Request.Disks
	owner := a.cfg.HA.Data[q.Set.Source].Name
	if op.ID != q.OperationID {
		before := q.Set
		generation := q.Generation
		if op.Source != owner {
			before.Source = 1 - before.Source
			generation--
		}
		if (q.Action != "rejoin-isolate" && q.Action != "rejoin-preflight") || q.Rejoin.Previous != op.ID || generation != op.Generation || !reflect.DeepEqual(local.Request.Set, before) || (op.Source == owner) != (op.Step == "standby") {
			return zero, errors.New("wrong peer rejoin predecessor")
		}
		if q.Action == "rejoin-preflight" {
			return vmrunner.NewClient(a.cfg.VMRunnerSocketPath).ApplyHA(ctx, q)
		}
		local.Request = q
		op, err = a.beginRejoin(ctx, op, local, q.OperationID, actor)
		if err != nil {
			return zero, err
		}
	} else if op.Action != "rejoin" || op.Actor != actor || op.Generation != q.Generation || op.Source != owner || op.Target != a.cfg.Hostname || local.Previous != q.Rejoin.Previous || !reflect.DeepEqual(local.Request.Set, q.Set) {
		return zero, errors.New("conflicting rejoin request")
	}
	if op.Step == "reserved" {
		if q.Action != "rejoin-isolate" {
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
	r, err := vmrunner.NewClient(a.cfg.VMRunnerSocketPath).ApplyHA(ctx, q)
	if err != nil || r.BootID == "" || !reflect.DeepEqual(r.Set, q.Set) {
		return zero, errors.Join(err, errors.New("unconfirmed returning runner"))
	}
	// SQLite may be older than the matching same-boot runner journal.
	if op.Step == "reserved" && (r.Step == "isolated" || r.Step == "connecting" || r.Step == "standby") {
		op, err = a.store.MarkHAIsolated(ctx, op)
		if err != nil {
			return zero, err
		}
	}
	if op.Step == "isolated" && r.Step == "standby" {
		_, err = a.store.CompleteHARejoin(ctx, op, "standby")
	}
	return r, err
}
