package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"

	"srv/internal/store"
	"srv/internal/vmrunner"
)

func (a *App) haReturnClaim(q vmrunner.HARequest, actor, binding string) store.HAOperation {
	return store.HAOperation{
		HAEnableRequest: store.HAEnableRequest{ID: q.OperationID, Actor: actor, InstanceID: q.InstanceID, Name: q.Name,
			Source: a.cfg.HA.Data[q.Set.Source].Name, Target: a.cfg.Hostname, Topology: q.Set.Topology},
		ResourceID: q.Set.ResourceID, Generation: q.Generation, Action: "reserve-disable", Step: "reserved", Phase: "completed",
		Payload: fmt.Sprintf(`{"binding":%q}`, binding),
	}
}

// A lost reply can leave the runner one step ahead of the peer database,
// or both ahead of the coordinator. Reconcile the same request in either case.
func (a *App) peerHAReturn(ctx context.Context, b haBinding, actor string, runner *vmrunner.Client) (vmrunner.HAResult, error) {
	var zero vmrunner.HAResult
	q := b.Request
	if !haPreCopyID(b.ReturnCommit) || b.ReturnCommit == q.OperationID || len(b.ReturnBinding) != 64 || len(b.Digest) != 64 || !haPreCopyID(b.Previous) ||
		q.Action != "disable-reserve" && q.Action != "down" && q.Action != "retire" {
		return zero, errors.New("invalid HA return decision")
	}
	held := a.haReturnClaim(q, actor, b.ReturnBinding)
	op, err := a.store.HAOperation(ctx, q.OperationID)
	if err != nil {
		return zero, err
	}
	reserved := vmrunner.HAResult{Set: q.Set, Step: "reserved", Previous: b.Previous}
	if op == held && q.Action == "disable-reserve" {
		check := b
		check.Request.Action = "standby-preflight"
		if _, err := a.peerTransition(ctx, check, actor); err != nil {
			return zero, err
		}
		standby, err := a.store.HAForName(ctx, q.Name)
		var local haBinding
		if err != nil || standby.ID != b.Previous || json.Unmarshal([]byte(standby.Payload), &local) != nil {
			return zero, errors.New("missing HA return standby")
		}
		b.Request.Disks = local.Request.Disks
		payload, err := json.Marshal(b)
		if err != nil {
			return zero, err
		}
		return reserved, a.store.BindHAReturn(ctx, held, standby, string(payload))
	}
	var local haBinding
	if op.HAEnableRequest != held.HAEnableRequest || op.ResourceID != held.ResourceID || op.Generation != held.Generation || op.Action != "disable" || json.Unmarshal([]byte(op.Payload), &local) != nil {
		return zero, errors.New("missing HA return decision")
	}
	// Reconstruct the exact wire request from the pinned local reservation.
	expected := local
	expected.Request.Disks = append([]vmrunner.HADisk(nil), local.Request.Disks...)
	for i, disk := range expected.Request.Disks {
		expected.Request.Disks[i].Block = vmrunner.BlockVolume{SizeBytes: disk.Block.SizeBytes}
	}
	b.Request.Action = "disable-reserve"
	if !reflect.DeepEqual(b, expected) {
		return zero, errors.New("HA return decision changed")
	}
	if op.Step != "retired" {
		current, err := a.store.HAForName(ctx, q.Name)
		if err != nil || current != op || op.Phase != "running" && op.Phase != "recovery_required" {
			return zero, errors.New("inactive HA return")
		}
	} else if op.Phase != "completed" {
		return zero, errors.New("incomplete HA retirement")
	}
	if q.Action == "disable-reserve" && op.Step == "standby" {
		return reserved, nil
	}
	from, to, phase := "standby", "down", "running"
	if q.Action == "retire" {
		from, to, phase = "down", "retired", "completed"
	} else if q.Action != "down" {
		return zero, errors.New("stale HA return reservation")
	}
	if op.Step != from && op.Step != to {
		return zero, errors.New("out-of-order HA return")
	}
	q.Disks = local.Request.Disks
	r, err := runner.ApplyHA(ctx, q)
	if err != nil || r.Step != to || r.BootID == "" || !reflect.DeepEqual(r.Set, q.Set) {
		return zero, errors.Join(err, errors.New("missing HA return runner receipt"))
	}
	if op.Step == from {
		_, err = a.store.AdvanceHA(ctx, op, to, phase, op.Payload)
	}
	return r, err
}
