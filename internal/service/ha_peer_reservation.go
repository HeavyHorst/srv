package service

import (
	"context"
	"errors"
	"reflect"

	"srv/internal/store"
)

func isHAReservation(action string) bool {
	return action == "switch-check" || action == "disable-reserve" || action == "recover-reserve"
}

// The preflight is read-only. After journaling local intent, bind the peer
// before stopping, restoring or reattaching anything on the owner. Only an
// explicit rejection for this predecessor permits restoring the old receipt.
func (a *App) reserveHAPeer(ctx context.Context, op *store.HAOperation, previous store.HAOperation, b haBinding) error {
	b.Request.Action = op.Action + "-reserve"
	if op.Action == "switch" {
		b.Request.Action = "switch-check"
	}
	r, err := a.callHA(ctx, 1-b.Request.Set.Source, b)
	if err != nil || !reflect.DeepEqual(r.Set, b.Request.Set) {
		return errors.Join(err, errors.New("unconfirmed HA preparation"))
	}
	if r.Step == "rejected" && r.Previous == previous.ID {
		if err := a.store.RejectHAPreparation(ctx, *op, previous); err != nil {
			return err
		}
		op.Phase = "failed"
		return errors.New("HA target rejected preparation; source unchanged")
	}
	if op.Action == "switch" {
		if r.Step != "standby" || r.BootID == "" {
			return errors.New("invalid HA preparation receipt")
		}
	} else if r.Step != "reserved" || r.Previous != previous.ID {
		return errors.New("invalid HA reservation receipt")
	}
	return nil
}

// A pending reservation still carries the exact predecessor's local disks.
func matchesHAReservation(op store.HAOperation, b, local haBinding, actor, action string) bool {
	q := b.Request
	return op.Action == action && op.Phase == "pending" && op.Step == "standby" && op.Actor == actor &&
		op.ID == q.OperationID && op.Generation == q.Generation && local.Request.OperationID == b.Previous &&
		reflect.DeepEqual(local.Request.Set, q.Set)
}
