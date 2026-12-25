package service

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"

	"srv/internal/model"
	"srv/internal/store"
)

func (a *App) validTakeoverIntent(op store.HAOperation, b haBinding) bool {
	q, h := b.Request, a.cfg.HA
	i := q.Set.Source
	return op.Action == "takeover" && op.Step == "promoting" && op.Phase == "recovery_required" &&
		i >= 0 && i < 2 && h.Data[i].Name == op.Source && h.Data[1-i].Name == op.Target && op.Source == a.cfg.Hostname &&
		op.Topology == h.Digest() && q.Set.Topology == op.Topology && q.Set.ResourceID == op.ResourceID &&
		q.Set.ConfigHash == fmt.Sprintf("%x", sha256.Sum256(b.Config)) && q.InstanceID == op.InstanceID && q.Name == op.Name &&
		q.OperationID == op.ID && q.Generation == op.Generation && op.Generation > 1 && q.Action == "takeover" &&
		q.TakeoverBoot != "" && b.Previous != "" && b.Release == "" && !b.Running
}

// Only a fresh, purpose-bound management proof reaches this path. Persist
// the new generation before touching the VM or asking DRBD to change roles.
// Return the last committed generation even if a later step fails.
func (a *App) promoteTakeover(ctx context.Context, op store.HAOperation, b haBinding, boot string) (int64, error) {
	q := &b.Request
	b.Previous, b.Release, b.Running = q.OperationID, "", false
	q.OperationID, q.Action, q.TakeoverBoot = op.ID, "takeover", boot
	q.Set.Source, q.Generation = 1-q.Set.Source, q.Generation+1
	payload, err := json.Marshal(b)
	if err != nil {
		return op.Generation, err
	}
	previous := op.Generation
	if op.Phase == "recovery_required" {
		if string(payload) != op.Payload {
			return previous, errors.New("takeover binding or boot changed")
		}
		op, err = a.store.ResumeHATakeover(ctx, op)
	} else {
		op, err = a.store.PromoteHATakeover(ctx, op, string(payload))
	}
	if err != nil {
		return previous, err
	}
	if err := a.provisioner.MaterializeHA(ctx, op, b.Config, q.Disks); err != nil {
		return op.Generation, a.recoveryHA(op, err)
	}
	if err := a.takeoverReceipt(ctx, b); err != nil {
		return op.Generation, a.recoveryHA(op, err)
	}
	if err := a.advanceHA(ctx, &op, b, "owned", "completed"); err != nil {
		return op.Generation, a.recoveryHA(op, err)
	}
	return op.Generation, nil
}

func (a *App) takeoverReceipt(ctx context.Context, b haBinding) error {
	r, err := a.callHA(ctx, b.Request.Set.Source, b)
	if err != nil {
		return err
	}
	if r.Step != "owned" || r.BootID == "" || r.BootID != b.Request.TakeoverBoot || !reflect.DeepEqual(r.Set, b.Request.Set) {
		return errors.New("emergency promotion not confirmed for this boot and disk set")
	}
	return nil
}

// A missing reply is not permission to replay the promotion. Only the
// runner's matching Primary on the original boot can complete the journal.
func (a *App) reconcileTakeover(ctx context.Context, op store.HAOperation) (store.HAOperation, error) {
	var b haBinding
	if json.Unmarshal([]byte(op.Payload), &b) != nil || !a.validTakeoverIntent(op, b) {
		return op, errors.New("no matching emergency promotion to reconcile")
	}
	inst, err := a.store.GetInstance(ctx, op.Name)
	if err != nil || inst.ID != op.InstanceID || inst.State != model.StateStopped || inst.FirecrackerPID != 0 {
		return op, errors.New("expected stopped takeover instance")
	}
	b.Request.Action = "takeover-status"
	if err := a.takeoverReceipt(ctx, b); err != nil {
		return op, err
	}
	return a.store.CompleteHATakeover(ctx, op)
}
