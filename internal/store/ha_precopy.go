package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"srv/internal/model"
)

func (op HAOperation) isHAPreCopy() bool {
	return op.Action == "precopy-enable" || op.Action == "precopy-disable"
}

// Keep the local start or standby claims even after abort removes the fence.
// The service's full preparation payload is opaque and compared byte for byte.
type haPreCopyIdentity struct {
	Version int                `json:"version"`
	Round   int64              `json:"round"`
	Request string             `json:"request,omitempty"`
	Boot    string             `json:"boot,omitempty"`
	PID     int                `json:"pid,omitempty"`
	Series  string             `json:"series,omitempty"`
	Standby *HAStandbyIdentity `json:"standby,omitempty"`
}

// insertHAPreCopy takes the SQLite writer lock before inspecting the binding.
// Preparation progress is not part of the original request.
func insertHAPreCopy(ctx context.Context, tx *sql.Tx, op HAOperation, previous, identity string) (bool, error) {
	result, err := tx.ExecContext(ctx, `INSERT INTO ha_operations(id,actor,instance_id,name,source,target,topology,resource_id,generation,phase,step,action,payload,previous_id,precopy_identity,round,round_data)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,NULLIF(?,''),?,?,?) ON CONFLICT(id) DO NOTHING`, op.ID, op.Actor, op.InstanceID, op.Name, op.Source, op.Target, op.Topology, op.ResourceID, op.Generation, op.Phase, op.Step, op.Action, op.Payload, previous, identity, op.Round, op.RoundData)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	if err != nil || n == 1 {
		return n == 1, err
	}
	got, err := readHA(tx.QueryRowContext(ctx, selectHA+`WHERE id=? AND previous_id IS NULLIF(?,'') AND precopy_identity=?`, op.ID, previous, identity))
	if op.isHAPreCopy() {
		op.Round, op.RoundData = got.Round, got.RoundData
	}
	if op.isHAPreCopy() || op.Action == "precopy-abort" {
		op.Step, op.Phase = got.Step, got.Phase
	}
	if err != nil || got != op {
		return false, errors.Join(errors.New("HA request ID already bound"), err)
	}
	return false, nil
}

// A standby can hold a network identity without a local instance. The unique
// constraints on ha_standbys still arbitrate races after this read-only check.
func (s *Store) CheckHAPreCopyStandby(ctx context.Context, op HAOperation, i HAStandbyIdentity) error {
	var busy bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM ha_bindings WHERE name=? OR instance_id=? OR resource_id=?)
		OR EXISTS (SELECT 1 FROM ha_standbys WHERE network_cidr=? OR guest_mac=? OR tailnet_node_id=NULLIF(?,'') OR backup_series=?)`,
		op.Name, op.InstanceID, op.ResourceID, i.CIDR, i.MAC, i.TailnetNode, i.BackupSeries).Scan(&busy)
	if err != nil {
		return err
	}
	if busy || !i.valid() {
		return errors.New("HA pre-copy standby identity unavailable")
	}
	return nil
}

// BeginHAPreCopy reserves a running source or a new enable standby. Disable
// leaves the peer's existing standby receipt available for fenced takeover.
func (s *Store) BeginHAPreCopy(ctx context.Context, op HAOperation, previous string, owner *model.Instance, standby *HAStandbyIdentity) error {
	if !op.isHAPreCopy() || op.LiveRejoin || !validHAID(op.ID) || !validHAID(op.ResourceID) || op.Actor == "" || op.InstanceID == "" || op.Name == "" ||
		op.Source == "" || op.Target == "" || op.Source == op.Target || op.Topology == "" || op.Generation < 1 ||
		op.Phase != "pending" || op.Step != "preparing" || op.Round != 0 || op.RoundData != "" || !json.Valid([]byte(op.Payload)) || (owner == nil) == (standby == nil) ||
		op.Action == "precopy-enable" && (op.Generation != 1 || previous != "") ||
		op.Action == "precopy-disable" && (owner == nil || !validHAID(previous)) {
		return errors.New("invalid HA pre-copy request")
	}
	local := haPreCopyIdentity{Version: 1, Standby: standby}
	if owner != nil {
		if owner.ID != op.InstanceID || owner.Name != op.Name || owner.StartRequestID == "" || owner.StartBootID == "" || owner.FirecrackerPID <= 1 {
			return errors.New("invalid HA pre-copy owner")
		}
		local.Request, local.Boot, local.PID = owner.StartRequestID, owner.StartBootID, owner.FirecrackerPID
		local.Series = owner.BackupSeries()
	} else if !standby.valid() {
		return errors.New("invalid HA standby identity")
	}
	identity, err := json.Marshal(local)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	fresh, err := insertHAPreCopy(ctx, tx, op, previous, string(identity))
	if err != nil || !fresh {
		return err
	}
	if owner != nil {
		if err := checkHAPreCopyStart(ctx, tx, op, false); err != nil {
			return err
		}
	}
	var bound string
	if previous != "" {
		err = tx.QueryRowContext(ctx, `UPDATE ha_bindings SET operation_id=? WHERE operation_id=? AND name=? AND instance_id=? AND resource_id=?
			AND EXISTS (SELECT 1 FROM ha_operations WHERE id=ha_bindings.operation_id AND phase='completed' AND step='owned'
			AND generation=? AND source=? AND target=? AND topology=?) RETURNING operation_id`,
			op.ID, previous, op.Name, op.InstanceID, op.ResourceID, op.Generation, op.Source, op.Target, op.Topology).Scan(&bound)
	} else {
		err = tx.QueryRowContext(ctx, `INSERT INTO ha_bindings(name,instance_id,resource_id,operation_id)
			SELECT ?,?,?,? WHERE ? OR NOT EXISTS (SELECT 1 FROM instances WHERE id=? OR name=?) RETURNING operation_id`,
			op.Name, op.InstanceID, op.ResourceID, op.ID, owner != nil, op.InstanceID, op.Name).Scan(&bound)
	}
	if err != nil {
		return fmt.Errorf("reserve HA pre-copy: %w", err)
	}
	if standby != nil {
		if err := standby.reserve(ctx, tx, op.ResourceID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func checkHAPreCopyStart(ctx context.Context, tx *sql.Tx, op HAOperation, allowStandby bool) error {
	return checkHAPreCopySource(ctx, tx, op, allowStandby, false)
}

func checkHAPreCopySource(ctx context.Context, tx *sql.Tx, op HAOperation, allowStandby, stopped bool) error {
	var ok int
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM ha_operations o WHERE o.id=? AND (
		(? AND json_extract(o.precopy_identity,'$.standby') IS NOT NULL) OR EXISTS (
		SELECT 1 FROM instances i WHERE i.id=o.instance_id AND i.name=o.name AND i.kind='vm' AND i.deleted_at IS NULL
		AND i.start_request_id=json_extract(o.precopy_identity,'$.request') AND i.start_boot_id=json_extract(o.precopy_identity,'$.boot')
		AND CASE WHEN ? THEN i.state='stopped' AND i.firecracker_pid=0
			ELSE i.state='ready' AND i.firecracker_pid=json_extract(o.precopy_identity,'$.pid') END
		AND COALESCE(NULLIF(i.backup_series_id,''),i.id)=json_extract(o.precopy_identity,'$.series')
		AND NOT EXISTS (SELECT 1 FROM cleanup_fences WHERE instance_id=i.id)
		AND NOT EXISTS (SELECT 1 FROM migrations WHERE instance_id=i.id AND phase <> 'aborted')
		AND NOT EXISTS (SELECT 1 FROM pre_copies WHERE instance_id=i.id)
		AND NOT EXISTS (SELECT 1 FROM import_receipts WHERE instance_id=i.id AND phase <> 'imported')))`, op.ID, allowStandby, stopped).Scan(&ok)
	if err != nil {
		if stopped {
			return fmt.Errorf("HA pre-copy requires the original stopped VM: %w", err)
		}
		return fmt.Errorf("HA pre-copy requires the original running VM: %w", err)
	}
	return nil
}

func currentHAPreCopy(ctx context.Context, tx *sql.Tx, op HAOperation) error {
	current, err := readHA(tx.QueryRowContext(ctx, selectHA+`WHERE id=(SELECT operation_id FROM ha_bindings WHERE name=? AND instance_id=? AND resource_id=?)`, op.Name, op.InstanceID, op.ResourceID))
	if err != nil || current != op || !op.isHAPreCopy() {
		return errors.Join(errors.New("stale HA pre-copy operation"), err)
	}
	return nil
}

func (s *Store) SetHAPreCopyPhase(ctx context.Context, op HAOperation, phase string) error {
	if op.Step != "preparing" || !(op.Phase == "pending" && phase == "running" || (op.Phase == "pending" || op.Phase == "running") && phase == "recovery_required") {
		return errors.New("invalid HA pre-copy transition")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := currentHAPreCopy(ctx, tx, op); err != nil {
		return err
	}
	if phase == "running" {
		if err := checkHAPreCopyStart(ctx, tx, op, true); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE ha_operations SET phase=? WHERE id=?`, phase, op.ID); err != nil {
		return err
	}
	return tx.Commit()
}

// The peer runner has already closed this job durably. Release only its exact
// standby binding, without consuming a client request ID on the peer.
func (s *Store) ReleaseHAPreCopyStandby(ctx context.Context, op HAOperation) error {
	if op.Action != "precopy-enable" || op.Step != "preparing" {
		return errors.New("invalid HA pre-copy standby release")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := currentHAPreCopy(ctx, tx, op); err != nil {
		return err
	}
	var released string
	if err := tx.QueryRowContext(ctx, `DELETE FROM ha_bindings WHERE operation_id=? AND EXISTS
		(SELECT 1 FROM ha_standbys WHERE resource_id=ha_bindings.resource_id) RETURNING operation_id`, op.ID).Scan(&released); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE ha_operations SET phase='aborted',step='aborted' WHERE id=?`, op.ID); err != nil {
		return err
	}
	return tx.Commit()
}

// The payload binds the requested round even when a sync receipt later
// records the next confirmed round.
func (op HAOperation) preCopyReceipt(id, actor, action string, requested int64) HAOperation {
	op.Payload = fmt.Sprintf(`{"version":1,"operation_id":%q,"round":%d}`, op.ID, requested)
	op.ID, op.Actor, op.Action = id, actor, "precopy-"+action
	return op
}

// MatchesPreCopyRequest checks the immutable binding, independent of progress.
func (r HAOperation) MatchesPreCopyRequest(job HAOperation, action string, requested int64) bool {
	want := job.preCopyReceipt(r.ID, job.Actor, action, requested)
	return r.HAEnableRequest == want.HAEnableRequest && r.ResourceID == want.ResourceID &&
		r.Generation == want.Generation && r.Action == want.Action && r.Payload == want.Payload
}

func (s *Store) CheckHAPreCopyAbort(ctx context.Context, op HAOperation, id, actor string) error {
	return s.abortHAPreCopy(ctx, op, id, actor, "check")
}

func (s *Store) BeginHAPreCopyAbort(ctx context.Context, op HAOperation, id, actor string) error {
	return s.abortHAPreCopy(ctx, op, id, actor, "begin")
}

func (s *Store) FinishHAPreCopyAbort(ctx context.Context, op HAOperation, id, actor string) error {
	return s.abortHAPreCopy(ctx, op, id, actor, "finish")
}

func (s *Store) abortHAPreCopy(ctx context.Context, op HAOperation, id, actor string, mode string) error {
	finish := mode == "finish"
	if !op.isHAPreCopy() || !validHAID(id) || actor == "" {
		return errors.New("invalid HA pre-copy action")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	job, err := readHA(tx.QueryRowContext(ctx, selectHA+`WHERE id=?`, op.ID))
	if err != nil {
		return err
	}
	requested := op
	requested.Step, requested.Phase = job.Step, job.Phase
	if requested != job {
		return errors.New("HA pre-copy request changed")
	}
	receipt := job.preCopyReceipt(id, actor, "abort", job.Round)
	receipt.Phase, receipt.Step = "running", "aborting"
	fresh, err := insertHAPreCopy(ctx, tx, receipt, job.ID, "")
	if err != nil {
		return err
	}
	if fresh {
		stopped := job.Step == "stopped" || job.Step == "finalizing" || job.Step == "verified"
		interruptedStop := job.Step == "stopping" && job.Phase == "recovery_required"
		abortCommit := (stopped || interruptedStop) && actor == job.Actor
		if finish || job != op || !(job.Step == "preparing" || job.Step == "prepared" || job.Step == "copying" || job.Step == "dirty" || abortCommit) {
			return errors.New("stale HA pre-copy action")
		}
		if stopped {
			if err := checkHAPreCopySource(ctx, tx, job, false, true); err != nil {
				return err
			}
		}
	} else if job.Step == "aborted" {
		return nil
	} else if job.Step != "aborting" || finish && job.Phase != "running" {
		return errors.New("HA pre-copy abort not active")
	}
	if err := currentHAPreCopy(ctx, tx, job); err != nil {
		return err
	}
	if mode == "check" {
		return nil
	}
	if finish {
		receipt.Phase, receipt.Step = "aborted", "aborted"
		if err := abortHAPreCopyReceipts(ctx, tx, job); err != nil {
			return err
		}
		if job.Action == "precopy-disable" {
			_, err = tx.ExecContext(ctx, `UPDATE ha_bindings SET operation_id=(SELECT previous_id FROM ha_operations WHERE id=?) WHERE operation_id=?`, job.ID, job.ID)
		} else {
			_, err = tx.ExecContext(ctx, `DELETE FROM ha_bindings WHERE operation_id=?`, job.ID)
		}
		if err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `UPDATE ha_operations SET phase=?,step=? WHERE id IN (?,?)`, receipt.Phase, receipt.Step, job.ID, id)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func abortHAPreCopyReceipts(ctx context.Context, tx *sql.Tx, job HAOperation) error {
	_, err := tx.ExecContext(ctx, `UPDATE ha_operations SET phase='aborted',step='aborted'
		WHERE previous_id=? AND round=? AND phase IN ('running','recovery_required') AND (
		(action='precopy-sync' AND step IN ('copying','dirty')) OR
		(action='precopy-commit' AND step IN ('stopping','stopped','finalizing','verified')) OR
		(action='precopy-abort' AND step='aborting'))`, job.ID, job.Round)
	return err
}
