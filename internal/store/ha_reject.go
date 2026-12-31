package store

import (
	"context"
	"database/sql"
	"errors"
)

// RejectHAEnable consumes an unallocated cold enable after the runner has
// tombstoned the placement. A retained standby must never become unbound.
func (s *Store) RejectHAEnable(ctx context.Context, op HAOperation, standby *HAStandbyIdentity) error {
	if op.Action != "enable" || op.Generation != 1 || op.Step != "staging" || op.Phase != "running" {
		return errors.New("cannot reject active HA enable")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	current, err := readHA(tx.QueryRowContext(ctx, selectHA+`WHERE id=(SELECT operation_id FROM ha_bindings WHERE name=? AND instance_id=? AND resource_id=?)`, op.Name, op.InstanceID, op.ResourceID))
	if err != nil || current != op {
		return errors.Join(err, errors.New("stale HA enable"))
	}
	if standby != nil {
		if err := standby.check(ctx, tx, op.ID); err != nil {
			return err
		}
	} else {
		var ok int
		if err := tx.QueryRowContext(ctx, `SELECT 1 FROM instances WHERE id=? AND name=? AND kind='vm' AND state='stopped' AND firecracker_pid=0 AND deleted_at IS NULL`, op.InstanceID, op.Name).Scan(&ok); err != nil {
			return err
		}
	}
	var previous sql.NullString
	if err := tx.QueryRowContext(ctx, `UPDATE ha_operations SET phase='failed' WHERE id=? RETURNING previous_id`, op.ID).Scan(&previous); err != nil {
		return err
	}
	if previous.Valid {
		prior, err := readHA(tx.QueryRowContext(ctx, selectHA+`WHERE id=? AND action='disable' AND phase='completed' AND step='retired'
			AND EXISTS (SELECT 1 FROM ha_operations WHERE previous_id=? AND action='purge' AND phase='completed' AND step='purged')`, previous.String, previous.String))
		if err != nil || standby == nil || prior.Name != op.Name || prior.InstanceID != op.InstanceID || prior.Topology != op.Topology || prior.Source != op.Source || prior.Target != op.Target {
			return errors.Join(err, errors.New("invalid retired HA standby"))
		}
		_, err = tx.ExecContext(ctx, `UPDATE ha_bindings SET operation_id=?,resource_id=? WHERE operation_id=?`, prior.ID, prior.ResourceID, op.ID)
		if err != nil {
			return err
		}
	} else if _, err := tx.ExecContext(ctx, `DELETE FROM ha_bindings WHERE operation_id=?`, op.ID); err != nil {
		return err
	}
	return tx.Commit()
}

// RejectHASwitch restores the exact owner receipt only before releasing starts.
// Keep the failed request ID bound so a retry cannot initiate another switch.
func (s *Store) RejectHASwitch(ctx context.Context, op, previous HAOperation) error {
	if op.Action != "switch" || op.Phase != "pending" || op.Step != "owned" || previous.Step != "owned" || previous.Phase != "completed" {
		return errors.New("cannot reject active HA switch")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	current, err := readHA(tx.QueryRowContext(ctx, selectHA+`WHERE id=(SELECT operation_id FROM ha_bindings WHERE name=?)`, op.Name))
	if err != nil || current != op {
		return errors.Join(err, errors.New("stale HA switch"))
	}
	prior, err := readHA(tx.QueryRowContext(ctx, selectHA+`WHERE id=(SELECT previous_id FROM ha_operations WHERE id=?)`, op.ID))
	if err != nil || prior != previous {
		return errors.Join(err, errors.New("stale HA owner"))
	}
	if _, err = tx.ExecContext(ctx, `UPDATE ha_operations SET phase='failed' WHERE id=?`, op.ID); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE ha_bindings SET operation_id=? WHERE operation_id=?`, previous.ID, op.ID); err != nil {
		return err
	}
	return tx.Commit()
}
