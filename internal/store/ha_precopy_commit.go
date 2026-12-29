package store

import (
	"context"
	"encoding/json"
	"errors"
)

// ReserveHAReturn claims only the request ID. The standby must remain the
// current binding for fenced takeover while its owner is still running.
func (s *Store) ReserveHAReturn(ctx context.Context, held HAOperation, previous string) error {
	if held.Action != "reserve-disable" || held.Phase != "completed" || held.Step != "reserved" || !validHAID(held.ID) || !validHAID(previous) || !json.Valid([]byte(held.Payload)) {
		return errors.New("invalid HA return reservation")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := insertHAPreCopy(ctx, tx, held, previous, ""); err != nil {
		return err
	}
	var id string
	if err := tx.QueryRowContext(ctx, selectHAStandbyID, previous, held.InstanceID, held.Name, held.Source, held.Target, held.ResourceID, held.Topology, held.Generation).Scan(&id); err != nil {
		return err
	}
	return tx.Commit()
}

// Keep the ID occupied so a delayed reserve cannot revive an aborted job.
func (s *Store) CancelHAReturn(ctx context.Context, held HAOperation) error {
	var id string
	return s.db.QueryRowContext(ctx, `UPDATE ha_operations SET step='aborted' WHERE id=? AND action='reserve-disable'
		AND phase='completed' AND step='reserved' AND payload=? RETURNING id`, held.ID, held.Payload).Scan(&id)
}

const selectHAStandbyID = `SELECT id FROM ha_operations WHERE id=? AND instance_id=? AND name=? AND source=? AND target=? AND resource_id=? AND topology=? AND generation=?
	AND phase='completed' AND step='standby' AND id IN (SELECT operation_id FROM ha_bindings)`

// BindHAReturn converts the ID claim and displaces the exact standby in one
// transaction. The caller has already checked the predecessor's local disks.
func (s *Store) BindHAReturn(ctx context.Context, held, standby HAOperation, payload string) error {
	if held.Action != "reserve-disable" || held.Phase != "completed" || held.Step != "reserved" || !json.Valid([]byte(payload)) {
		return errors.New("invalid HA return binding")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var id string
	if err := tx.QueryRowContext(ctx, `UPDATE ha_bindings SET operation_id=? WHERE operation_id=(`+selectHAStandbyID+`) RETURNING operation_id`, held.ID, standby.ID, held.InstanceID, held.Name, held.Source, held.Target, held.ResourceID, held.Topology, held.Generation).Scan(&id); err != nil {
		return err
	}
	old, err := readHA(tx.QueryRowContext(ctx, selectHA+`WHERE id=? AND previous_id=?`, held.ID, standby.ID))
	if err != nil || old != held {
		return errors.Join(err, errors.New("HA return reservation changed"))
	}
	if _, err := tx.ExecContext(ctx, `UPDATE ha_operations SET action='disable',phase='running',step='standby',payload=? WHERE id=?`, payload, held.ID); err != nil {
		return err
	}
	return tx.Commit()
}

// RejectHACommit consumes the request without granting stop authority, either
// before the first round or after a fresh sync failed the downtime gate.
func (s *Store) RejectHACommit(ctx context.Context, job HAOperation, id string, requested int64) error {
	initial := job.Step == "preparing" && job.Round == 0 && requested == 0
	fresh := job.Step == "prepared" && job.Round > 0 && requested == job.Round-1
	if !job.isHAPreCopy() || job.Phase != "running" || !validHAID(id) || !initial && !fresh {
		return errors.New("invalid HA commit rejection")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	receipt := job.preCopyReceipt(id, job.Actor, "commit", requested)
	receipt.Phase, receipt.Step = "blocked", "blocked"
	if _, err := insertHAPreCopy(ctx, tx, receipt, job.ID, ""); err != nil {
		return err
	}
	if err := currentHAPreCopy(ctx, tx, job); err != nil {
		return err
	}
	return tx.Commit()
}

// BeginHACommit grants stop authority once. A retry must read its receipt.
func (s *Store) BeginHACommit(ctx context.Context, job HAOperation, id string, requested int64) (HAOperation, error) {
	if !job.isHAPreCopy() || job.Phase != "running" || job.Step != "prepared" || !validHAID(id) ||
		job.Round < 1 || requested != job.Round-1 || !json.Valid([]byte(job.RoundData)) {
		return job, errors.New("invalid HA pre-copy commit")
	}
	return s.beginHACopyStep(ctx, job, job.preCopyReceipt(id, job.Actor, "commit", requested), "stopping")
}

// SaveHACommit never rewinds a decision. Recovery can continue from the
// final copy, but must carry its verified receipt unchanged into committing.
func (s *Store) SaveHACommit(ctx context.Context, job HAOperation, id, step, data string) (HAOperation, error) {
	var allowed string
	switch job.Step {
	case "stopping":
		allowed = "stopped"
	case "stopped":
		allowed = "finalizing"
	case "finalizing":
		allowed = "verified"
	case "verified":
		if step == "committing" && data != job.RoundData {
			return job, errors.New("HA verification changed")
		}
		allowed = "committing"
	case "committing":
		allowed = "committing"
	default:
		return job, errors.New("no active HA commit")
	}
	next := job
	if step == "recovery_required" {
		next.Phase = step
	} else if step == allowed && json.Valid([]byte(data)) {
		next.Step, next.RoundData = step, data
	} else {
		return job, errors.New("invalid HA commit transition")
	}
	return s.updateHACommit(ctx, job, id, next, step != "recovery_required")
}

// FinishHACommit replaces only the preparation, retaining its ID for normal
// HA follow-ups. The action receipt keeps its own immutable request payload.
func (s *Store) FinishHACommit(ctx context.Context, job HAOperation, id, payload string) (HAOperation, error) {
	if job.Step != "committing" || !json.Valid([]byte(payload)) {
		return job, errors.New("invalid HA commit completion")
	}
	next := job
	next.Phase, next.Payload = "completed", payload
	next.Action, next.Step = "enable", "owned"
	if job.Action == "precopy-disable" {
		next.Action, next.Step = "disable", "retired"
	}
	return s.updateHACommit(ctx, job, id, next, true)
}

func (s *Store) updateHACommit(ctx context.Context, job HAOperation, id string, next HAOperation, requireStopped bool) (HAOperation, error) {
	resume := job.Step == "finalizing" || job.Step == "verified" || job.Step == "committing"
	if !job.isHAPreCopy() || !validHAID(id) || job.Round < 1 ||
		job.Phase != "running" && !(resume && job.Phase == "recovery_required") {
		return job, errors.New("no active HA commit")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return job, err
	}
	defer tx.Rollback()
	if err := currentHAPreCopy(ctx, tx, job); err != nil {
		return job, err
	}
	receipt, err := readHA(tx.QueryRowContext(ctx, selectHA+`WHERE id=? AND previous_id=?`, id, job.ID))
	// The caller requested the round before the fresh pre-stop sync.
	if err != nil || receipt != job.preCopyReceipt(id, job.Actor, "commit", job.Round-1) {
		return job, errors.Join(errors.New("stale HA commit receipt"), err)
	}
	if requireStopped {
		if err := checkHAPreCopySource(ctx, tx, job, false, true); err != nil {
			return job, err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE ha_operations SET phase=?,step=?,round_data=? WHERE id=?`,
		next.Phase, next.Step, next.RoundData, id); err != nil {
		return job, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE ha_operations SET phase=?,step=?,round_data=?,action=?,payload=? WHERE id=?`,
		next.Phase, next.Step, next.RoundData, next.Action, next.Payload, job.ID); err != nil {
		return job, err
	}
	if next.Step == "retired" {
		if _, err := tx.ExecContext(ctx, `DELETE FROM ha_bindings WHERE operation_id=?`, job.ID); err != nil {
			return job, err
		}
	}
	if err := tx.Commit(); err != nil {
		return job, err
	}
	return next, nil
}

// Clear the activation request on both receipts in one compare-and-swap.
func (s *Store) ConfirmHAActivation(ctx context.Context, job HAOperation, id, data string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `UPDATE ha_operations SET round_data=? WHERE phase='completed' AND step='owned' AND round_data=? AND
		((id=? AND action='enable' AND id IN (SELECT operation_id FROM ha_bindings)) OR (id=? AND previous_id=? AND action='precopy-commit'))`, data, job.RoundData, job.ID, id, job.ID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 2 {
		return errors.New("HA activation changed")
	}
	return tx.Commit()
}

// AdoptHAStandby keeps the original peer claims in place for takeover.
func (s *Store) AdoptHAStandby(ctx context.Context, job HAOperation, payload string) error {
	if job.Action != "precopy-enable" || job.Step != "preparing" || (job.Phase != "running" && job.Phase != "recovery_required") || !json.Valid([]byte(payload)) {
		return errors.New("invalid HA standby adoption")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := currentHAPreCopy(ctx, tx, job); err != nil {
		return err
	}
	var identity string
	if err := tx.QueryRowContext(ctx, `SELECT precopy_identity FROM ha_operations WHERE id=?
		AND NOT EXISTS (SELECT 1 FROM instances WHERE id=? OR name=?)`, job.ID, job.InstanceID, job.Name).Scan(&identity); err != nil {
		return err
	}
	var local haPreCopyIdentity
	if json.Unmarshal([]byte(identity), &local) != nil || local.Version != 1 || local.Standby == nil || !local.Standby.valid() {
		return errors.New("missing HA standby identity")
	}
	if err := local.Standby.check(ctx, tx, job.ID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE ha_operations SET action='enable',phase='completed',step='standby',payload=? WHERE id=?`, payload, job.ID); err != nil {
		return err
	}
	return tx.Commit()
}
