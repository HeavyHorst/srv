package store

import (
	"context"
	"errors"
)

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
