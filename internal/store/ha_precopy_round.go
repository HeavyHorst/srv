package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
)

func (s *Store) ScheduledHARounds(ctx context.Context, host string) ([]HAOperation, error) {
	rows, err := s.db.QueryContext(ctx, selectHA+`WHERE id IN (SELECT operation_id FROM ha_bindings)
		AND source=? AND action IN ('precopy-enable','precopy-disable') AND phase='running' AND step IN ('preparing','prepared')
		AND json_extract(payload,'$.sync_interval')>0
		AND EXISTS (SELECT 1 FROM instances i WHERE i.id=ha_operations.instance_id AND i.state='ready'
			AND i.start_request_id=json_extract(precopy_identity,'$.request'))`, host)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var jobs []HAOperation
	for rows.Next() {
		job, err := readHA(rows)
		if err != nil {
			return nil, err
		}
		jobs = append(jobs, job)
	}
	return jobs, rows.Err()
}

// SaveHAStandbyAllocation also checks the live network claim. Only an exact
// replay confirmed by the runner can move an interrupted standby to running.
func (s *Store) SaveHAStandbyAllocation(ctx context.Context, op HAOperation, i HAStandbyIdentity, data string) error {
	if op.Action != "precopy-enable" || op.Step != "preparing" || op.Round != 0 || op.Generation != 1 ||
		(op.Phase != "running" && !(op.Phase == "recovery_required" && data != "" && data == op.RoundData)) ||
		(data != "" && !json.Valid([]byte(data))) || !i.valid() {
		return errors.New("invalid HA standby allocation")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := currentHAPreCopy(ctx, tx, op); err != nil {
		return err
	}
	if err := i.check(ctx, tx, op.ID); err != nil {
		return err
	}
	identity, err := json.Marshal(haPreCopyIdentity{Version: 1, Standby: &i})
	if err != nil {
		return err
	}
	var id string
	if err := tx.QueryRowContext(ctx, `UPDATE ha_operations SET phase='running',round_data=? WHERE id=? AND precopy_identity=? RETURNING id`, data, op.ID, string(identity)).Scan(&id); err != nil {
		return err
	}
	return tx.Commit()
}

// BeginHARound grants exactly one writer the current source round. Replays
// must read the sync receipt instead of starting another copy.
func (s *Store) BeginHARound(ctx context.Context, op HAOperation, id, actor string, round int64) (HAOperation, error) {
	if !op.isHAPreCopy() || op.Phase != "running" || (op.Step != "preparing" && op.Step != "prepared") ||
		!validHAID(id) || actor == "" || round != op.Round || round < 0 || round == math.MaxInt64 {
		return op, errors.New("invalid HA pre-copy round")
	}
	return s.beginHACopyStep(ctx, op, op.preCopyReceipt(id, actor, "sync", round), "copying")
}

// Claim the request ID and the running guest together, before copying or stopping.
func (s *Store) beginHACopyStep(ctx context.Context, op, receipt HAOperation, step string) (HAOperation, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return op, err
	}
	defer tx.Rollback()
	receipt.Step = step
	fresh, err := insertHAPreCopy(ctx, tx, receipt, op.ID, "")
	if err != nil {
		return op, err
	}
	if !fresh {
		return op, errors.New("HA pre-copy request already started")
	}
	if err := currentHAPreCopy(ctx, tx, op); err != nil {
		return op, err
	}
	if err := checkHAPreCopyStart(ctx, tx, op, false); err != nil {
		return op, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE ha_operations SET step=? WHERE id=?`, step, op.ID); err != nil {
		return op, err
	}
	if err := tx.Commit(); err != nil {
		return op, err
	}
	op.Step = step
	return op, nil
}

// SaveHARound journals placement before writes and confirms only a dirty
// round. Losing the source start may prevent progress, never fencing.
func (s *Store) SaveHARound(ctx context.Context, op HAOperation, id, step, data string) (HAOperation, error) {
	resume := step == "resume-allocation"
	if !op.isHAPreCopy() || (!resume && op.Phase != "running") || (op.Step != "copying" && op.Step != "dirty") || !validHAID(id) {
		return op, errors.New("no active HA pre-copy round")
	}
	next := op
	switch {
	case resume:
		var state struct{ AllocationID string }
		if op.Action != "precopy-enable" || op.Phase != "recovery_required" || op.Step != "copying" || op.Round != 0 ||
			json.Unmarshal([]byte(op.RoundData), &state) != nil || state.AllocationID != id {
			return op, errors.New("no interrupted HA pre-copy allocation")
		}
		next.Phase = "running"
	case step == "recovery_required":
		next.Phase = step
	case step == "copying" && op.Step == "copying":
		next.RoundData = data
	case step == "dirty" && op.Step == "copying" && op.RoundData != "":
		next.Step = step
		if data != "" {
			next.RoundData = data
		}
	case step == "prepared" && op.Step == "dirty":
		next.Step, next.RoundData = step, data
		next.Round++
	default:
		return op, errors.New("invalid HA pre-copy round transition")
	}
	if step != "recovery_required" && !json.Valid([]byte(next.RoundData)) {
		return op, errors.New("invalid HA pre-copy round data")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return op, err
	}
	defer tx.Rollback()
	phase := next.Phase
	if step == "prepared" {
		phase = "completed"
	}
	var bound string
	err = tx.QueryRowContext(ctx, `UPDATE ha_operations SET phase=?,step=?,round=?,round_data=?
		WHERE id=? AND previous_id=? AND action='precopy-sync' AND phase=? AND step=? AND round=? AND round_data=?
		RETURNING id`, phase, next.Step, next.Round, next.RoundData, id, op.ID, op.Phase, op.Step, op.Round, op.RoundData).Scan(&bound)
	if err != nil {
		return op, fmt.Errorf("save HA pre-copy sync receipt: %w", err)
	}
	if err := currentHAPreCopy(ctx, tx, op); err != nil {
		return op, err
	}
	if step != "recovery_required" {
		if err := checkHAPreCopyStart(ctx, tx, op, false); err != nil {
			return op, err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE ha_operations SET phase=?,step=?,round=?,round_data=? WHERE id=?`,
		next.Phase, next.Step, next.Round, next.RoundData, op.ID); err != nil {
		return op, err
	}
	if err := tx.Commit(); err != nil {
		return op, err
	}
	return next, nil
}
