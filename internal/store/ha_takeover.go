package store

import (
	"context"
	"errors"
	"math"
)

// BeginHATakeover reserves a standby without changing the owner or generation.
func (s *Store) BeginHATakeover(ctx context.Context, previous HAOperation, id, actor string) (HAOperation, error) {
	if previous.Phase != "completed" || previous.Step != "standby" || previous.Generation == math.MaxInt64 {
		return HAOperation{}, errors.New("invalid HA takeover predecessor")
	}
	op, _, err := s.beginHAFollowup(ctx, previous.ResourceID, previous.Generation, id, actor, "takeover", &previous)
	if err != nil {
		return HAOperation{}, err
	}
	if !op.awaitingProof() {
		return HAOperation{}, errors.New("HA takeover request retired")
	}
	return op, nil
}

func (op HAOperation) awaitingProof() bool {
	return op.Action == "takeover" && op.Phase == "awaiting_proof" && (op.Step == "prepared" || op.Step == "proof_checked")
}

// ConfirmHATakeover records a check, not authority. A fresh challenge may
// recheck the current proof_checked receipt, never a stale prepared receipt.
func (s *Store) ConfirmHATakeover(ctx context.Context, op HAOperation) error {
	if !op.awaitingProof() {
		return errors.New("no pending HA takeover")
	}
	_, err := s.advanceHA(ctx, op, "proof_checked", op.Phase, op.Payload, true)
	return err
}

// PromoteHATakeover consumes the pending receipt and records the caller's
// verified proof with the new generation before any runner action.
func (s *Store) PromoteHATakeover(ctx context.Context, op HAOperation, payload string) (HAOperation, error) {
	if !op.awaitingProof() || op.Generation == math.MaxInt64 || payload == "" || payload == op.Payload {
		return HAOperation{}, errors.New("invalid HA takeover promotion")
	}
	return s.advanceHA(ctx, op, "promoting", "running", payload, true)
}

// ResumeHATakeover requires fresh proof and confirmation from runner and
// witness that promotion has not happened. Never allocate a second generation.
func (s *Store) ResumeHATakeover(ctx context.Context, op HAOperation) (HAOperation, error) {
	if op.Action != "takeover" || op.Phase != "recovery_required" || op.Step != "promoting" {
		return HAOperation{}, errors.New("no interrupted HA promotion")
	}
	return s.advanceHA(ctx, op, op.Step, "running", op.Payload, true)
}

// CompleteHATakeover records a promotion already confirmed by the runner.
func (s *Store) CompleteHATakeover(ctx context.Context, op HAOperation) (HAOperation, error) {
	if op.Action != "takeover" || op.Phase != "recovery_required" || op.Step != "promoting" {
		return HAOperation{}, errors.New("no interrupted HA promotion")
	}
	return s.advanceHA(ctx, op, "owned", "completed", op.Payload, true)
}

// CancelHATakeover restores the bound standby, retaining the failed request ID.
func (s *Store) CancelHATakeover(ctx context.Context, op HAOperation) error {
	if !op.awaitingProof() {
		return errors.New("no pending HA takeover")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	current, err := readHA(tx.QueryRowContext(ctx, selectHA+`WHERE id=(SELECT operation_id FROM ha_bindings WHERE name=? AND instance_id=? AND resource_id=?)`, op.Name, op.InstanceID, op.ResourceID))
	if err != nil || current != op {
		return errors.Join(err, errors.New("stale HA takeover"))
	}
	if _, err := tx.ExecContext(ctx, `UPDATE ha_operations SET phase='failed' WHERE id=?`, op.ID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE ha_bindings SET operation_id=(SELECT previous_id FROM ha_operations WHERE id=?) WHERE operation_id=?`, op.ID, op.ID); err != nil {
		return err
	}
	return tx.Commit()
}

// HAAffected is a partial inventory: only this database's current bindings.
// A switch swaps the hosts before the previous owner has released the VM.
func (s *Store) HAAffected(ctx context.Context, source string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT b.name FROM ha_bindings b JOIN ha_operations o ON o.id=b.operation_id
		WHERE o.source=?1 OR (o.action='switch' AND o.phase<>'completed' AND o.target=?1) ORDER BY b.name`, source)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	return names, rows.Err()
}
