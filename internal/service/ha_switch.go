package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"

	"srv/internal/model"
	"srv/internal/store"
	"srv/internal/vmrunner"
)

// Older services reject the new wire field rather than attesting to runner
// support based on a successful monitoring request. Never persist the flag.
func (a *App) preflightHAHandoff(ctx context.Context, b haBinding, action string) error {
	owner := b.Request.Set.Source
	check := "standby-preflight"
	switch action {
	case "switch":
		check = "switch-preflight"
		if err := a.admitHAHandoff(ctx, owner); err != nil {
			return err
		}
	case "disable":
		if err := a.requireHAPoolAdmission(ctx, owner); err != nil {
			return err
		}
	}
	b.PoolPreflight = action != "recover"
	_, err := a.haReceipt(ctx, 1-owner, b, check, "standby")
	return err
}

func (a *App) haReceipt(ctx context.Context, node int, b haBinding, action, step string) (string, error) {
	b.Request.Action = action
	r, err := a.callHA(ctx, node, b)
	if err != nil {
		return "", fmt.Errorf("%s node %d: %w", action, node, err)
	}
	receipt := r.BootID
	if b.PoolPreflight && !r.PoolAdmission {
		return "", errors.New("HA peer did not confirm pool admission")
	}
	if action == "standby-preflight" {
		receipt = r.Previous
		if receipt != b.Previous {
			return "", errors.New("standby predecessor changed")
		}
	}
	if r.Step != step || receipt == "" || !reflect.DeepEqual(r.Set, b.Request.Set) {
		return "", fmt.Errorf("inconsistent %s receipt from node %d", action, node)
	}
	return receipt, nil
}

func (a *App) transitionHA(ctx context.Context, inst model.Instance, previous store.HAOperation, b haBinding, id, actor, action string) (op store.HAOperation, err error) {
	config, err := a.provisioner.HAConfig(ctx, inst, action == "switch")
	if err != nil {
		return op, err
	}
	if previous.Step != "owned" || b.Request.Generation != previous.Generation || b.Request.OperationID != previous.ID || !bytes.Equal(config, b.Config) {
		return op, errors.New("HA owner or configuration changed")
	}
	owner := b.Request.Set.Source
	peer := 1 - owner
	b.Previous = previous.ID
	b.Request.OperationID, b.Running, b.Release = id, action == "switch" && inst.State == model.StateReady, ""
	if action == "switch" {
		if _, err = a.haReceipt(ctx, owner, b, "backup-check", "backup-clear"); err != nil {
			return op, err
		}
		if _, err = a.haReceipt(ctx, 2, b, "switch-check", "standby"); err != nil {
			return op, err
		}
	}
	// A released peer may still need our current receipt after a lost reply.
	// Do not replace it, even for a recovery in the same generation.
	if err = a.preflightHAHandoff(ctx, b, action); err != nil {
		return op, err
	}
	op, fresh, err := a.store.BeginHATransition(ctx, previous, id, actor, action)
	if err != nil || !fresh {
		return op, err
	}
	defer func() {
		if err != nil && op.Phase != "failed" {
			err = a.recoveryHA(op, err)
		}
	}()
	if err = a.reserveHAPeer(ctx, &op, previous, b); err != nil {
		return op, err
	}
	if action == "recover" {
		if err = a.advanceHA(ctx, &op, b, "recovering", "running"); err != nil {
			return op, err
		}
		// Resolving a stale start can clean up networking and persist a stop.
		inst, err = a.provisioner.ReconcileInstanceRuntime(ctx, inst.Name)
		if err != nil {
			return op, err
		}
		if inst.ID != op.InstanceID || inst.State != model.StateStopped || inst.FirecrackerPID != 0 {
			return op, errors.New("stopped VM required")
		}
		all := []int{owner, peer, 2}
		for _, stage := range []haStage{{"recover-up", "recover-up", all}, {"recover-check", "recover-check", all}, {"recover-owner", "owned", []int{owner}}, {"recover-standby", "standby", []int{peer, 2}}} {
			b.Request.Action = stage.action
			for _, node := range stage.nodes {
				if _, err = a.haReceipt(ctx, node, b, stage.action, stage.step); err != nil {
					return op, err
				}
			}
		}
		b.Request.Action = "recover-owner"
		err = a.advanceHA(ctx, &op, b, "owned", "completed")
		return op, err
	}
	b.Request.Action = "switch-check"
	if err = a.advanceHA(ctx, &op, b, "releasing", "running"); err != nil {
		return op, err
	}
	if b.Running {
		// Peer reservation may have taken time. Never stop a guest on
		// the strength of the earlier probe alone.
		if _, err = a.haReceipt(ctx, owner, b, "backup-check", "backup-clear"); err != nil {
			return op, err
		}
		if err = a.confirmHAPreparation(ctx, action, b); err != nil {
			return op, err
		}
		if inst, err = a.provisioner.StopHASwitch(ctx, op); err != nil {
			return op, err
		}
	}
	if inst.State != model.StateStopped || inst.FirecrackerPID != 0 {
		return op, errors.New("HA source did not stop")
	}
	if err = a.confirmHAPreparation(ctx, action, b); err != nil {
		return op, err
	}
	b.Release, err = a.haReceipt(ctx, owner, b, "release", "released")
	if err != nil {
		return op, err
	}
	b.Request.Set.Source, b.Request.Generation, b.Request.Action = peer, op.Generation, "switch-standby"
	for _, node := range []int{owner, 2} {
		if _, err = a.haReceipt(ctx, node, b, "switch-standby", "standby"); err != nil {
			return op, err
		}
	}
	if err = a.advanceHA(ctx, &op, b, "released", "running"); err != nil {
		return op, err
	}
	if _, err = a.haReceipt(ctx, peer, b, "acquire", "owned"); err != nil {
		return op, err
	}
	err = a.advanceHA(ctx, &op, b, "standby", "completed")
	return op, err
}

// A lost response permits only a read of the current owner's receipt. Never
// replay promotion or start, even if the original SSH connection disappeared.
func (a *App) confirmSwitch(ctx context.Context, op store.HAOperation) (store.HAOperation, error) {
	var b haBinding
	if json.Unmarshal([]byte(op.Payload), &b) != nil || b.Release == "" || b.Request.Set.Source < 0 || b.Request.Set.Source > 1 || a.cfg.HA.Data[b.Request.Set.Source].Name != op.Source {
		return op, errors.New("missing HA release")
	}
	if _, err := a.haReceipt(ctx, b.Request.Set.Source, b, "confirm-owner", "owned"); err != nil {
		return op, err
	}
	return a.store.ConfirmHARelease(ctx, op, op.Payload)
}

// This read runs while the other end of the SSH exchange holds its instance
// lock. Only the current binding, never an older operation, can attest release.
func (a *App) switchReceipt(ctx context.Context, b haBinding) (vmrunner.HAResult, error) {
	q := b.Request
	op, err := a.store.HAForName(ctx, q.Name)
	var saved haBinding
	if err != nil || op.Action != "switch" || op.ID != q.OperationID || op.Generation != q.Generation || op.ResourceID != q.Set.ResourceID || op.InstanceID != q.InstanceID || op.Source != a.cfg.HA.Data[q.Set.Source].Name || json.Unmarshal([]byte(op.Payload), &saved) != nil || !reflect.DeepEqual(saved.Request.Set, q.Set) || saved.Release == "" || saved.Release != b.Release || saved.Running != b.Running || saved.Previous != b.Previous {
		return vmrunner.HAResult{}, errors.New("invalid HA switch receipt")
	}
	if q.Action == "confirm-release" && op.Target == a.cfg.Hostname && op.Step == "released" && (op.Phase == "running" || op.Phase == "recovery_required") ||
		q.Action == "confirm-owner" && op.Source == a.cfg.Hostname && op.Step == "owned" && op.Phase == "completed" {
		return vmrunner.HAResult{Set: q.Set, Step: op.Step, BootID: saved.Release}, nil
	}
	return vmrunner.HAResult{}, errors.New("HA switch not confirmed")
}

func (a *App) peerTransition(ctx context.Context, b haBinding, actor string) (res vmrunner.HAResult, err error) {
	q := b.Request
	op, err := a.store.HAForName(ctx, q.Name)
	var local haBinding
	if err != nil || op.InstanceID != q.InstanceID || op.ResourceID != q.Set.ResourceID || op.Topology != q.Set.Topology || json.Unmarshal([]byte(op.Payload), &local) != nil || !bytes.Equal(local.Config, b.Config) || len(local.Request.Disks) != len(q.Disks) {
		return res, errors.New("HA peer binding changed")
	}
	for i, d := range local.Request.Disks {
		if d.ID != q.Disks[i].ID || d.Attached != q.Disks[i].Attached || d.Block.SizeBytes != q.Disks[i].Block.SizeBytes {
			return res, errors.New("HA peer disk changed")
		}
	}
	b.Request.Disks = local.Request.Disks
	if q.Action == "prepare-status" {
		if op.Action == "switch" {
			if op.ID != q.OperationID || op.Actor != actor || op.Phase != "running" || op.Step != "prepared" || op.Generation != q.Generation+1 || op.Source != a.cfg.Hostname || local.Previous != b.Previous || local.Running != b.Running || !reflect.DeepEqual(local.Request.Set, q.Set) {
				return res, errors.New("missing HA switch reservation")
			}
		} else if (op.Action != "disable" && op.Action != "recover") || !matchesHAReservation(op, b, local, actor, op.Action) {
			return res, errors.New("missing HA reservation")
		}
		if op.Action != "recover" {
			if err := a.admitHAHandoff(ctx, 1-q.Set.Source); err != nil {
				return res, err
			}
		}
		return vmrunner.HAResult{Set: q.Set, Step: op.Action + "-prepared", Previous: b.Previous, PoolAdmission: op.Action != "recover"}, nil
	}
	if q.Action == "standby-preflight" || q.Action == "switch-preflight" || isHAReservation(q.Action) {
		if op.Target != a.cfg.Hostname || op.Source != a.cfg.HA.Data[q.Set.Source].Name || op.Generation != q.Generation || local.Request.OperationID != b.Previous || !reflect.DeepEqual(local.Request.Set, q.Set) {
			return res, errors.New("stale HA standby")
		}
		if isHAReservation(q.Action) && op.Action == "takeover" && op.Phase == "awaiting_proof" {
			return vmrunner.HAResult{Set: q.Set, Step: "rejected", Previous: b.Previous}, nil
		}
		if op.Phase != "completed" || op.Step != "standby" || op.ID != b.Previous {
			return res, errors.New("stale HA standby")
		}
		if q.Action == "standby-preflight" && !b.PoolPreflight {
			return vmrunner.HAResult{Set: q.Set, Step: "standby", Previous: op.ID}, nil
		}
		if q.Action != "recover-reserve" {
			if err := a.admitHAHandoff(ctx, 1-q.Set.Source); err != nil {
				if isHAReservation(q.Action) {
					return vmrunner.HAResult{Set: q.Set, Step: "rejected", Previous: op.ID}, nil
				}
				return res, err
			}
		}
		if q.Action == "standby-preflight" {
			return vmrunner.HAResult{Set: q.Set, Step: "standby", Previous: op.ID, PoolAdmission: true}, nil
		}
		if q.Action == "switch-check" || q.Action == "switch-preflight" {
			b.Request.Action = "switch-check"
			if q.Action == "switch-preflight" {
				if err = a.provisioner.CheckHASwitch(ctx, b.Config, b.Request.Disks); err != nil {
					return res, err
				}
				res, err = vmrunner.NewClient(a.cfg.VMRunnerSocketPath).ApplyHA(ctx, b.Request)
				res.PoolAdmission = err == nil // Runner inventory and fresh capacity checked above.
				return res, err
			}
			rejected := vmrunner.HAResult{Set: q.Set, Step: "rejected", Previous: op.ID}
			if res, err = vmrunner.NewClient(a.cfg.VMRunnerSocketPath).ApplyHA(ctx, b.Request); err != nil || res.Step != "standby" || res.BootID == "" || !reflect.DeepEqual(res.Set, q.Set) {
				return rejected, nil
			}
			attempted := false
			err = a.provisioner.PrepareHASwitch(ctx, b.Config, b.Request.Disks, func() error {
				attempted = true
				next, fresh, err := a.store.BeginHATransition(ctx, op, q.OperationID, actor, "switch")
				if err != nil || !fresh {
					return errors.Join(err, errors.New("HA transition already bound"))
				}
				if err := a.advanceHA(ctx, &next, b, "prepared", "running"); err != nil {
					return a.recoveryHA(next, err)
				}
				return nil
			})
			if !attempted {
				return rejected, nil
			}
			res.PoolAdmission = true
			return res, err
		}
		var fresh bool
		if q.Action == "disable-reserve" {
			op, fresh, err = a.store.BeginHAFollowup(ctx, op.ResourceID, op.Generation, q.OperationID, actor, "disable")
		} else {
			op, fresh, err = a.store.BeginHATransition(ctx, op, q.OperationID, actor, "recover")
		}
		if err != nil || !fresh {
			return res, errors.Join(err, errors.New("HA transition already bound"))
		}
		return vmrunner.HAResult{Set: q.Set, Step: "reserved", Previous: b.Previous, PoolAdmission: q.Action == "disable-reserve"}, nil
	} else if q.Action == "recover-up" {
		if !matchesHAReservation(op, b, local, actor, "recover") {
			return res, errors.New("missing HA recovery reservation")
		}
	} else if op.Phase != "running" || op.Actor != actor || op.ID != q.OperationID || op.Generation != q.Generation || local.Running != b.Running || local.Previous != b.Previous {
		return res, errors.New("stale HA transition")
	}
	defer func() {
		if err != nil && op.Phase != "completed" {
			err = a.recoveryHA(op, err)
		}
	}()
	switch q.Action {
	case "acquire":
		set := local.Request.Set
		set.Source = 1 - set.Source
		if op.Step != "prepared" || op.Source != a.cfg.Hostname || b.Release == "" || !reflect.DeepEqual(set, q.Set) {
			return res, errors.New("invalid HA acquisition")
		}
		if _, err = a.haReceipt(ctx, 1-q.Set.Source, b, "confirm-release", "released"); err != nil {
			return res, err
		}
		if err = a.provisioner.MaterializeHA(ctx, op, b.Config, b.Request.Disks); err != nil {
			return res, err
		}
		if err = a.advanceHA(ctx, &op, b, "acquiring", "running"); err != nil {
			return res, err
		}
	case "recover-up":
		if err = a.advanceHA(ctx, &op, b, "recovering", "running"); err != nil {
			return res, err
		}
	case "recover-check", "recover-standby":
		if op.Step != "recovering" || !reflect.DeepEqual(local.Request.Set, q.Set) {
			return res, errors.New("invalid HA recovery")
		}
	}
	res, err = vmrunner.NewClient(a.cfg.VMRunnerSocketPath).ApplyHA(ctx, b.Request)
	if err != nil || res.BootID == "" || !reflect.DeepEqual(res.Set, q.Set) {
		return res, errors.Join(err, errors.New("invalid HA runner receipt"))
	}
	if q.Action == "recover-up" || q.Action == "recover-check" {
		return res, nil
	}
	if q.Action == "acquire" && b.Running {
		if res.Step != "owned" {
			return res, errors.New("HA acquisition not confirmed")
		}
		if err = a.advanceHA(ctx, &op, b, "starting", "running"); err != nil {
			return res, err
		}
		if err = a.provisioner.StartHASwitch(ctx, op); err != nil {
			return res, err
		}
	}
	return res, a.advanceHA(ctx, &op, b, res.Step, "completed")
}
