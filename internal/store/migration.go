package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"srv/internal/model"
)

func (s *Store) PreCopy(ctx context.Context, id string) (model.PreCopy, error) {
	return readPreCopy(s.db.QueryRowContext(ctx, `SELECT job_id,instance_id,journal FROM pre_copies WHERE instance_id=? AND json_extract(journal,'$.aborting')=0`, id))
}

func (s *Store) PreCopyByID(ctx context.Context, jobID string) (model.PreCopy, error) {
	return readPreCopy(s.db.QueryRowContext(ctx, `SELECT job_id,instance_id,journal FROM pre_copies WHERE job_id=?`, jobID))
}

// A cleanup may outlive the VM and coexist with another job of the same name.
func (s *Store) ListPreCopies(ctx context.Context, name string) ([]model.PreCopy, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT job_id,instance_id,journal FROM pre_copies WHERE json_extract(journal,'$.name')=? ORDER BY json_extract(journal,'$.aborting'),job_id`, name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var jobs []model.PreCopy
	for rows.Next() {
		j, err := readPreCopy(rows)
		if err != nil {
			return nil, err
		}
		jobs = append(jobs, j)
	}
	return jobs, rows.Err()
}

func readPreCopy(row interface{ Scan(...any) error }) (model.PreCopy, error) {
	var j model.PreCopy
	var jobID, id, data string
	err := row.Scan(&jobID, &id, &data)
	if errors.Is(err, sql.ErrNoRows) {
		return j, nil
	}
	if err != nil {
		return j, err
	}
	if err := json.Unmarshal([]byte(data), &j); err != nil || j.ID == "" || j.ID != jobID || j.InstanceID != id {
		return j, errors.New("invalid pre-copy journal")
	}
	return j, nil
}

// The backend holds the instance lock across each read/transition/write.
func (s *Store) SavePreCopy(ctx context.Context, j model.PreCopy) error {
	data, err := json.Marshal(j)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO pre_copies(job_id,instance_id,journal) VALUES (?,?,?) ON CONFLICT(job_id) DO UPDATE SET journal=excluded.journal`, j.ID, j.InstanceID, string(data))
	return err
}

func (s *Store) DeletePreCopy(ctx context.Context, jobID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM pre_copies WHERE job_id=? AND json_extract(journal,'$.aborting')=1`, jobID)
	return err
}

func (s *Store) CheckPreCopyFence(ctx context.Context, id string) error {
	j, err := s.PreCopy(ctx, id)
	if err != nil {
		return err
	}
	if j.ID != "" {
		return errors.New("active pre-copy; commit or abort it first")
	}
	return nil
}

func (s *Store) GetMigration(ctx context.Context, instanceID string) (model.Migration, error) {
	var m model.Migration
	err := s.db.QueryRowContext(ctx, `SELECT instance_id, token, target, was_running, phase, memory_pool_name, fixed_memory, return_outcome, offsite_binding, storage FROM migrations WHERE instance_id = ?`, instanceID).Scan(&m.InstanceID, &m.Token, &m.Target, &m.WasRunning, &m.Phase, &m.MemoryPoolName, &m.FixedMemory, &m.ReturnOutcome, &m.OffsiteBinding, &m.Storage)
	return m, err
}

func (s *Store) PutMigration(ctx context.Context, m model.Migration) error {
	exec := s.db.ExecContext
	var tx *sql.Tx
	if m.Phase == "stopping" {
		// Only sparse cutover enters stopping. Keep the choice with the job:
		// recovery can replace the migration before cleanup is retried.
		var err error
		tx, err = s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		exec = tx.ExecContext
		result, err := exec(ctx, `UPDATE pre_copies SET journal=json_set(journal,'$.sparse_cutover',json('true'))
			WHERE instance_id=? AND job_id=? AND json_extract(journal,'$.aborting')=0
			AND json_extract(journal,'$.sparse')=1 AND json_extract(journal,'$.inventory')<>''`, m.InstanceID, m.Token)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			return errors.New("no matching active sparse pre-copy")
		}
	}
	_, err := exec(ctx, `INSERT INTO migrations(instance_id, token, target, was_running, phase, memory_pool_name, fixed_memory, return_outcome, offsite_binding, storage) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT(instance_id) DO UPDATE SET token=excluded.token, target=excluded.target, was_running=excluded.was_running, phase=excluded.phase, memory_pool_name=excluded.memory_pool_name, fixed_memory=excluded.fixed_memory, return_outcome=excluded.return_outcome, offsite_binding=excluded.offsite_binding, storage=excluded.storage`, m.InstanceID, m.Token, m.Target, m.WasRunning, m.Phase, m.MemoryPoolName, m.FixedMemory, m.ReturnOutcome, m.OffsiteBinding, m.Storage)
	if err != nil || tx == nil {
		return err
	}
	return tx.Commit()
}

// TransitionMigration elects a single winner even across concurrent cutover
// commands. Terminal updates also retire the matching pre-copy via pre_copy_terminal.
func (s *Store) TransitionMigration(ctx context.Context, id, token, from, to string) error {
	return s.transitionMigration(ctx, id, token, from, to, "")
}

func (s *Store) FinishMigrationReturn(ctx context.Context, m model.Migration) error {
	if m.Phase != "returning" && m.Phase != "stopping" || m.ReturnOutcome == "" {
		return errors.New("invalid migration return")
	}
	return s.transitionMigration(ctx, m.InstanceID, m.Token, m.Phase, "aborted", m.ReturnOutcome)
}

func (s *Store) transitionMigration(ctx context.Context, id, token, from, to, outcome string) error {
	result, err := s.db.ExecContext(ctx, `UPDATE migrations SET return_outcome=?, phase=? WHERE instance_id=? AND token=? AND phase=?`, outcome, to, id, token, from)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("migration attempt changed or no longer in phase %q", from)
	}
	return nil
}

// Cold transfers have no pre-copy journal. Bind cleanup to the exact attempt,
// so neither portable exports nor later attempts inherit its snapshot.
func (s *Store) SetColdTransferSnapshot(ctx context.Context, id, token string, pending bool) error {
	_, err := s.db.ExecContext(ctx, `UPDATE migrations SET snapshot_token=CASE WHEN ? THEN token ELSE '' END WHERE instance_id=? AND token=?`, pending, id, token)
	return err
}

func (s *Store) PendingColdTransfer(ctx context.Context, id string) (string, error) {
	var token string
	err := s.db.QueryRowContext(ctx, `SELECT token FROM migrations WHERE instance_id=? AND phase='completed' AND snapshot_token=token`, id).Scan(&token)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return token, err
}

func (s *Store) GetImportReceipt(ctx context.Context, instanceID string) (model.ImportReceipt, error) {
	var r model.ImportReceipt
	err := s.db.QueryRowContext(ctx, `SELECT instance_id, token, source_instance_id, exported_at, phase, backup_series_id, migration_peer, offsite_binding FROM import_receipts WHERE instance_id = ?`, instanceID).Scan(&r.InstanceID, &r.Token, &r.SourceInstanceID, &r.ExportedAt, &r.Phase, &r.BackupSeriesID, &r.MigrationPeer, &r.OffsiteBinding)
	return r, err
}

func (s *Store) PutImportReceipt(ctx context.Context, r model.ImportReceipt) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO import_receipts(instance_id, token, source_instance_id, exported_at, phase, backup_series_id, migration_peer, offsite_binding)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT(instance_id) DO UPDATE SET token=excluded.token, source_instance_id=excluded.source_instance_id, exported_at=excluded.exported_at, phase=excluded.phase,
		backup_series_id=excluded.backup_series_id, migration_peer=excluded.migration_peer, offsite_binding=excluded.offsite_binding`, r.InstanceID, r.Token, r.SourceInstanceID, r.ExportedAt, r.Phase, r.BackupSeriesID, r.MigrationPeer, r.OffsiteBinding)
	return err
}

// ReserveImportReceipt cannot modify the journal of any visible incarnation,
// including a differently named instance carrying the artifact's ID. The
// absence check and receipt write are one SQLite statement; an orphan receipt
// left before reservation creation may safely be replaced on retry.
func (s *Store) ReserveImportReceipt(ctx context.Context, r model.ImportReceipt) error {
	result, err := s.db.ExecContext(ctx, `INSERT INTO import_receipts(instance_id, token, source_instance_id, exported_at, phase, backup_series_id, migration_peer, offsite_binding)
		SELECT ?, ?, ?, ?, ?, ?, ?, ? WHERE NOT EXISTS (SELECT 1 FROM instances WHERE id = ?)
		ON CONFLICT(instance_id) DO UPDATE SET token=excluded.token, source_instance_id=excluded.source_instance_id, exported_at=excluded.exported_at, phase=excluded.phase,
		backup_series_id=excluded.backup_series_id, migration_peer=excluded.migration_peer, offsite_binding=excluded.offsite_binding`, r.InstanceID, r.Token, r.SourceInstanceID, r.ExportedAt, r.Phase, r.BackupSeriesID, r.MigrationPeer, r.OffsiteBinding, r.InstanceID)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("import instance ID %q already exists", r.InstanceID)
	}
	return nil
}

// ConfirmBackupSeries is replayable and does not invalidate the migration start grant.
func (s *Store) ConfirmBackupSeries(ctx context.Context, id, source, token, peer, binding string) error {
	result, err := s.db.ExecContext(ctx, `UPDATE instances SET backup_series_id=r.backup_series_id
		FROM import_receipts AS r WHERE instances.id=? AND r.instance_id=instances.id AND instances.deleted_at IS NULL
		AND r.phase='imported' AND r.migration_peer<>'' AND r.migration_peer=? AND r.source_instance_id=?
		AND r.token<>'' AND r.token=? AND r.offsite_binding=? AND r.backup_series_id<>''
		AND instances.backup_series_id IN ('', r.backup_series_id)`, id, peer, source, token, binding)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return errors.New("no matching authenticated migration receipt for backup series")
	}
	return nil
}

// A peer may start only its freshly imported, unchanged VM. The permanent
// receipt remains available for recovery after the grant has been consumed.
func (s *Store) GrantMigrationStart(ctx context.Context, inst model.Instance, token, peer, login string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO migration_starts(instance_id,token,peer,login,imported_at,expires) VALUES(?,?,?,?,?,?)`, inst.ID, token, peer, login, timeString(inst.UpdatedAt), time.Now().Add(5*time.Minute).Unix())
	return err
}

const liveMigrationStart = `instance_id=? AND imported_at=? AND expires>?
	AND EXISTS (SELECT 1 FROM import_receipts r WHERE r.instance_id=migration_starts.instance_id AND r.token=migration_starts.token AND r.phase='imported')`

// HasLiveMigrationStart checks for an unused peer grant without consuming it.
func (s *Store) HasLiveMigrationStart(ctx context.Context, inst model.Instance) (bool, error) {
	var live bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM migration_starts WHERE `+liveMigrationStart+`)`, inst.ID, timeString(inst.UpdatedAt), time.Now().Unix()).Scan(&live)
	return live, err
}

func (s *Store) ConsumeMigrationStart(ctx context.Context, inst model.Instance, token, peer, login string) error {
	result, err := s.db.ExecContext(ctx, `DELETE FROM migration_starts WHERE `+liveMigrationStart+` AND token=? AND peer=? AND login=?`, inst.ID, timeString(inst.UpdatedAt), time.Now().Unix(), token, peer, login)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return errors.New("start requires the matching migration receipt and unused peer grant")
	}
	return nil
}

// FinalizeImport atomically releases the destination start fence and records
// the committed stopped instance after all artifact files are durable.
func (s *Store) FinalizeImport(ctx context.Context, instanceID string, updatedAt time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `UPDATE instances SET state = ?, firecracker_pid = 0, last_error = '', deleted_at = NULL, updated_at = ? WHERE id = ? AND state = 'provisioning'`, model.StateStopped, timeString(updatedAt), instanceID)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return fmt.Errorf("import reservation missing: %v", err)
	}
	result, err = tx.ExecContext(ctx, `UPDATE import_receipts SET phase = 'imported' WHERE instance_id = ? AND phase = 'importing'`, instanceID)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return fmt.Errorf("import receipt missing: %v", err)
	}
	return tx.Commit()
}

// RevokeMigrationStart leaves the permanent import receipt intact. Call under
// the instance lock before changing disks independently of instances.updated_at.
func (s *Store) RevokeMigrationStart(ctx context.Context, instanceID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM migration_starts WHERE instance_id=?`, instanceID)
	return err
}
