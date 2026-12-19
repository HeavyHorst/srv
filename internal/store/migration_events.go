package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"srv/internal/model"
)

// ConfirmPreCopy persists the event in the same transaction as the promotion.
// The caller holds the instance lock and has validated the pending generation.
func (s *Store) ConfirmPreCopy(ctx context.Context, j model.PreCopy) error {
	journal, err := json.Marshal(j)
	if err != nil {
		return err
	}
	message := fmt.Sprintf("confirmed pre-copy round %d at %s", j.Generation, j.ConfirmedAt)
	if j.Sample.Elapsed > 0 {
		message += fmt.Sprintf(" (%d bytes in %s)", j.Sample.Bytes, j.Sample.Elapsed)
	}
	if j.Estimate > 0 {
		message += ", estimated downtime " + j.Estimate.String()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `UPDATE pre_copies SET journal=? WHERE job_id=? AND instance_id=?
		AND json_extract(journal,'$.aborting')=0 AND json_extract(journal,'$.pending')=? AND ?<>''`,
		string(journal), j.ID, j.InstanceID, j.Confirmed, j.Confirmed)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return errors.New("no matching pending pre-copy round")
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO instance_events(instance_id,created_at,type,message,payload)
		VALUES (?,?,'migration-round',?,json_object('generation',?,'bytes',?,'elapsed_ns',?,'transfer_ns',?,'estimate_ns',?))`,
		j.InstanceID, j.ConfirmedAt, message, j.Generation, j.Sample.Bytes, j.Sample.Elapsed, j.Sample.Transfer, j.Estimate)
	if err != nil {
		return err
	}
	return tx.Commit()
}

// RecordMigrationCutover accepts only the first report for a completed source
// incarnation. Never persist a migration token in an instance event.
func (s *Store) RecordMigrationCutover(ctx context.Context, instanceID, token string, elapsed time.Duration) error {
	if elapsed <= 0 || token == "" {
		return errors.New("invalid migration cutover report")
	}
	result, err := s.db.ExecContext(ctx, `INSERT INTO instance_events(instance_id,created_at,type,message,payload)
		SELECT instance_id,?,'migration-cutover',?,json_object('duration_ns',?) FROM migrations
		WHERE instance_id=? AND token=? AND phase='completed' AND was_running=1
		AND NOT EXISTS (SELECT 1 FROM instance_events WHERE instance_id=? AND type='migration-cutover')`,
		timeString(time.Now()), "measured cutover to target start: "+elapsed.String(), elapsed, instanceID, token, instanceID)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return errors.New("no matching unreported migration cutover")
	}
	return nil
}

// MigrationSnapshotStats reports the oldest confirmed generation still used
// by an active job. Starting another round does not refresh its parent's age.
func (s *Store) MigrationSnapshotStats(ctx context.Context) (int, time.Time, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT json_extract(journal,'$.confirmed_at') FROM pre_copies WHERE json_extract(journal,'$.aborting')=0`)
	if err != nil {
		return 0, time.Time{}, err
	}
	defer rows.Close()
	var jobs int
	var oldest time.Time
	for rows.Next() {
		var stamp string
		if err := rows.Scan(&stamp); err != nil {
			return 0, time.Time{}, err
		}
		jobs++
		if stamp != "" {
			at, err := time.Parse(time.RFC3339Nano, stamp)
			if err != nil {
				return 0, time.Time{}, err
			}
			if oldest.IsZero() || at.Before(oldest) {
				oldest = at
			}
		}
	}
	return jobs, oldest, rows.Err()
}
