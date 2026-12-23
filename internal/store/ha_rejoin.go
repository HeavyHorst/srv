package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
)

// Only the displaced owner missed the generation change during takeover.
func (previous HAOperation) rejoinResult(owner string) (HAOperation, error) {
	if previous.Phase != "completed" || (previous.Step != "owned" && previous.Step != "standby") {
		return HAOperation{}, errors.New("invalid HA rejoin predecessor")
	}
	if owner != previous.Source {
		if owner != previous.Target || previous.Step != "owned" || previous.Generation == math.MaxInt64 {
			return HAOperation{}, errors.New("invalid HA rejoin owner")
		}
		previous.Source, previous.Target = previous.Target, previous.Source
		previous.Generation++
		previous.Step = "standby"
	}
	return previous, nil
}

// BeginHARejoin consumes the exact current binding. Resume via HAForName,
// never by reusing an operation ID.
func (s *Store) BeginHARejoin(ctx context.Context, previous HAOperation, id, actor, owner, payload string) (HAOperation, error) {
	if !validHAID(id) || actor == "" || !json.Valid([]byte(payload)) || payload == previous.Payload {
		return HAOperation{}, errors.New("invalid HA rejoin request")
	}
	op, err := previous.rejoinResult(owner)
	if err != nil {
		return HAOperation{}, err
	}
	op.ID, op.Actor, op.Payload = id, actor, payload
	op.Action, op.Phase, op.Step = "rejoin", "running", "reserved"
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return HAOperation{}, err
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, `INSERT INTO ha_operations(id,actor,instance_id,name,source,target,topology,resource_id,generation,phase,step,action,payload,previous_id)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, op.ID, op.Actor, op.InstanceID, op.Name, op.Source, op.Target, op.Topology,
		op.ResourceID, op.Generation, op.Phase, op.Step, op.Action, op.Payload, previous.ID)
	if err != nil {
		return HAOperation{}, err
	}
	current, err := readHA(tx.QueryRowContext(ctx, selectHA+`WHERE id=(SELECT operation_id FROM ha_bindings WHERE resource_id=? AND name=? AND instance_id=?)`, op.ResourceID, op.Name, op.InstanceID))
	if err != nil || current != previous {
		return HAOperation{}, errors.Join(err, errors.New("stale HA rejoin predecessor"))
	}
	if _, err := tx.ExecContext(ctx, `UPDATE ha_bindings SET operation_id=? WHERE operation_id=?`, id, previous.ID); err != nil {
		return HAOperation{}, err
	}
	if err := tx.Commit(); err != nil {
		return HAOperation{}, err
	}
	return op, nil
}

// MarkHAIsolated requires fresh runner checks, including after interruption.
func (s *Store) MarkHAIsolated(ctx context.Context, op HAOperation) (HAOperation, error) {
	if op.Action != "rejoin" || op.Step != "reserved" || (op.Phase != "running" && op.Phase != "recovery_required") {
		return HAOperation{}, errors.New("no reserved HA rejoin")
	}
	return s.advanceHA(ctx, op, "isolated", "running", op.Payload, true)
}

// CompleteHARejoin records a verified resync without changing the owner.
func (s *Store) CompleteHARejoin(ctx context.Context, op HAOperation, step string) (HAOperation, error) {
	if op.Action != "rejoin" || op.Step != "isolated" || (op.Phase != "running" && op.Phase != "recovery_required") {
		return HAOperation{}, errors.New("no isolated HA rejoin")
	}
	return s.advanceHA(ctx, op, step, "completed", op.Payload, true)
}

// Both hosts can have an owned predecessor. Derive the local role from
// the bound predecessor and the surviving owner, not from VM presence.
func checkHARejoin(ctx context.Context, tx *sql.Tx, next HAOperation, local bool) error {
	prior, err := readHA(tx.QueryRowContext(ctx, selectHA+`WHERE id=(SELECT previous_id FROM ha_operations WHERE id=?)`, next.ID))
	if err != nil {
		return err
	}
	want, err := prior.rejoinResult(next.Source)
	if err != nil {
		return err
	}
	if next.Step != want.Step || next.Generation != want.Generation || next.Target != want.Target {
		return errors.New("invalid HA rejoin completion")
	}
	if !local {
		var claim bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM ha_standbys WHERE resource_id=?)`, next.ResourceID).Scan(&claim); err != nil {
			return err
		}
		if prior.Step != "standby" || !claim {
			return errors.New("missing HA rejoin instance or standby")
		}
	}
	return nil
}
