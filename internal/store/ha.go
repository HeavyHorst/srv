package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"
)

type HAEnableRequest struct {
	ID         string `json:"operation_id"`
	Actor      string `json:"-"`
	InstanceID string `json:"instance_id"`
	Name       string `json:"name"`
	Source     string `json:"source"`
	Target     string `json:"target"`
	Topology   string `json:"-"`
}

type HAOperation struct {
	HAEnableRequest
	ResourceID string `json:"resource_id"`
	Generation int64  `json:"generation"`
	Phase      string `json:"phase"`
	Step       string `json:"step"`
	Action     string `json:"action"`
	Payload    string `json:"-"`
}

const selectHA = `SELECT id,actor,instance_id,name,source,target,topology,resource_id,generation,phase,step,action,payload FROM ha_operations `

func readHA(row *sql.Row) (HAOperation, error) {
	var op HAOperation
	err := row.Scan(&op.ID, &op.Actor, &op.InstanceID, &op.Name, &op.Source, &op.Target, &op.Topology, &op.ResourceID, &op.Generation, &op.Phase, &op.Step, &op.Action, &op.Payload)
	return op, err
}

// Only the accepting daemon owns a running operation. Never resume a write
// after restart based on SQLite alone, even when it still says pending.
func (s *Store) InterruptHA(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `UPDATE ha_operations SET phase='recovery_required' WHERE phase IN ('pending','running')`)
	return err
}

func (s *Store) HAOperation(ctx context.Context, id string) (HAOperation, error) {
	return readHA(s.db.QueryRowContext(ctx, selectHA+`WHERE id=?`, id))
}

func (s *Store) HARetired(ctx context.Context, resource string) (HAOperation, error) {
	return readHA(s.db.QueryRowContext(ctx, selectHA+`WHERE resource_id=? AND action='disable' AND phase='completed' AND step='retired'`, resource))
}

func (s *Store) HAForName(ctx context.Context, name string) (HAOperation, error) {
	return readHA(s.db.QueryRowContext(ctx, selectHA+`WHERE id=(SELECT operation_id FROM ha_bindings WHERE name=?)`, name))
}

func validHAID(value string) bool {
	id, err := uuid.Parse(value)
	return err == nil && id != uuid.Nil && id.String() == value
}

// BeginHAEnable records the source intent before contacting any peer. Only
// the caller that created it may proceed. A retry reads the original receipt.
func (s *Store) BeginHAEnable(ctx context.Context, q HAEnableRequest) (HAOperation, bool, error) {
	return s.beginHA(ctx, q, uuid.NewString(), nil)
}

// BeginHAStandby reserves the peer identity, never its progress or local payload.
func (s *Store) BeginHAStandby(ctx context.Context, op HAOperation, identity HAStandbyIdentity) error {
	if op.Action != "enable" || op.Generation != 1 || !validHAID(op.ResourceID) {
		return errors.New("invalid HA standby request")
	}
	_, _, err := s.beginHA(ctx, op.HAEnableRequest, op.ResourceID, &identity)
	return err
}

func (s *Store) beginHA(ctx context.Context, q HAEnableRequest, resource string, identity *HAStandbyIdentity) (HAOperation, bool, error) {
	standby := identity != nil
	if standby && !identity.valid() {
		return HAOperation{}, false, errors.New("invalid HA standby identity")
	}
	if !validHAID(q.ID) || q.Actor == "" || q.Name == "" || q.InstanceID == "" || q.Topology == "" || q.Source == "" || q.Target == "" || q.Source == q.Target {
		return HAOperation{}, false, errors.New("invalid HA request")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return HAOperation{}, false, err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `INSERT INTO ha_operations(id,actor,instance_id,name,source,target,topology,resource_id,generation,phase,step)
		VALUES(?,?,?,?,?,?,?,?,1,'pending','staging') ON CONFLICT(id) DO NOTHING`, q.ID, q.Actor, q.InstanceID, q.Name, q.Source, q.Target, q.Topology, resource)
	if err != nil {
		return HAOperation{}, false, err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return HAOperation{}, false, err
	}
	op, err := readHA(tx.QueryRowContext(ctx, selectHA+`WHERE id=?`, q.ID))
	if err != nil {
		return HAOperation{}, false, err
	}
	if op.HAEnableRequest != q || op.Action != "enable" || standby && op.ResourceID != resource {
		return HAOperation{}, false, errors.New("HA request ID already bound")
	}
	if n == 0 {
		if standby {
			if err := identity.check(ctx, tx, q.ID); err != nil {
				return HAOperation{}, false, fmt.Errorf("HA standby reservation no longer current: %w", err)
			}
		}
		return op, false, nil
	}
	if standby {
		result, err = tx.ExecContext(ctx, `INSERT INTO ha_bindings(name,instance_id,resource_id,operation_id)
			SELECT ?,?,?,? WHERE NOT EXISTS (SELECT 1 FROM instances WHERE id=? OR name=?)`, q.Name, q.InstanceID, resource, q.ID, q.InstanceID, q.Name)
	} else {
		result, err = tx.ExecContext(ctx, `INSERT INTO ha_bindings(name,instance_id,resource_id,operation_id)
		SELECT name,id,?,? FROM instances WHERE id=? AND name=? AND kind='vm' AND state='stopped' AND firecracker_pid=0
		AND NOT EXISTS (SELECT 1 FROM cleanup_fences WHERE instance_id=instances.id)
		AND NOT EXISTS (SELECT 1 FROM migrations WHERE instance_id=instances.id AND phase <> 'aborted')
		AND NOT EXISTS (SELECT 1 FROM pre_copies WHERE instance_id=instances.id)
		AND NOT EXISTS (SELECT 1 FROM import_receipts WHERE instance_id=instances.id AND phase <> 'imported')`, op.ResourceID, q.ID, q.InstanceID, q.Name)
	}
	if err != nil {
		return HAOperation{}, false, err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		if standby {
			return HAOperation{}, false, errors.New("HA standby conflicts with local instance")
		}
		return HAOperation{}, false, errors.New("HA requires an idle stopped VM of the expected incarnation")
	}
	if standby {
		if err := identity.reserve(ctx, tx, resource); err != nil {
			return HAOperation{}, false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return HAOperation{}, false, err
	}
	return op, true, nil
}

// BeginHAFollowup keeps the previous receipt immutable. The unique resource/action
// pair serializes even purge, which must never take a new name reservation.
func (s *Store) BeginHAFollowup(ctx context.Context, resourceID string, generation int64, id, actor, action string) (HAOperation, bool, error) {
	if !validHAID(id) || actor == "" || (action != "disable" && action != "purge") {
		return HAOperation{}, false, errors.New("invalid HA followup")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return HAOperation{}, false, err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `INSERT INTO ha_operations(id,actor,instance_id,name,source,target,topology,resource_id,generation,phase,step,action,payload)
		SELECT ?,?,instance_id,name,source,target,topology,resource_id,generation,'pending',step,?,payload FROM ha_operations
		WHERE resource_id=? AND generation=? AND phase='completed' AND (
			(?='disable' AND action='enable' AND step IN ('owned','standby')) OR
			(?='purge' AND action='disable' AND step='retired'))
		ON CONFLICT(id) DO NOTHING`, id, actor, action, resourceID, generation, action, action)
	if err != nil {
		return HAOperation{}, false, err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return HAOperation{}, false, err
	}
	op, err := readHA(tx.QueryRowContext(ctx, selectHA+`WHERE id=?`, id))
	if err != nil {
		return HAOperation{}, false, err
	}
	if op.Action != action || op.Actor != actor || op.ResourceID != resourceID || op.Generation != generation {
		return HAOperation{}, false, errors.New("HA request ID already bound")
	}
	if n == 0 {
		return op, false, nil
	}
	if action == "disable" {
		var current string
		err = tx.QueryRowContext(ctx, `UPDATE ha_bindings SET operation_id=? WHERE resource_id=? AND name=? AND instance_id=?
			AND operation_id=(SELECT id FROM ha_operations WHERE resource_id=? AND action='enable') RETURNING operation_id`,
			id, resourceID, op.Name, op.InstanceID, resourceID).Scan(&current)
		if err != nil {
			return HAOperation{}, false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return HAOperation{}, false, err
	}
	return op, true, nil
}

// AdvanceHA consumes the exact local receipt. Only the winner of the transition
// into bootstrap may force initialization; neither a retry nor recovery may do it.
func (s *Store) AdvanceHA(ctx context.Context, op HAOperation, step, phase, payload string) (HAOperation, error) {
	if payload != "" && !json.Valid([]byte(payload)) {
		return HAOperation{}, errors.New("invalid HA payload")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return HAOperation{}, err
	}
	defer tx.Rollback()
	var source bool
	err = tx.QueryRowContext(ctx, `UPDATE ha_operations SET step=?,phase=?,payload=?
		WHERE id=? AND action=? AND actor=? AND instance_id=? AND name=? AND source=? AND target=? AND topology=?
		AND resource_id=? AND generation=? AND step=? AND phase=? AND payload=?
		AND (action='purge' OR EXISTS (SELECT 1 FROM ha_bindings b WHERE b.operation_id=ha_operations.id
			AND b.name=ha_operations.name AND b.instance_id=ha_operations.instance_id AND b.resource_id=ha_operations.resource_id))
		RETURNING EXISTS (SELECT 1 FROM instances WHERE id=? AND name=?)`, step, phase, payload,
		op.ID, op.Action, op.Actor, op.InstanceID, op.Name, op.Source, op.Target, op.Topology,
		op.ResourceID, op.Generation, op.Step, op.Phase, op.Payload, op.InstanceID, op.Name).Scan(&source)
	if err != nil {
		return HAOperation{}, fmt.Errorf("advance HA operation: %w", err)
	}
	if !op.canAdvance(source, step, phase, payload) {
		return HAOperation{}, fmt.Errorf("invalid HA %s transition %s/%s -> %s/%s", op.Action, op.Step, op.Phase, step, phase)
	}
	if step == "retired" && phase == "completed" || phase == "failed" && op.Action == "enable" {
		if _, err := tx.ExecContext(ctx, `DELETE FROM ha_bindings WHERE operation_id=?`, op.ID); err != nil {
			return HAOperation{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return HAOperation{}, err
	}
	op.Step, op.Phase, op.Payload = step, phase, payload
	return op, nil
}

func (op HAOperation) canAdvance(source bool, step, phase, payload string) bool {
	if op.Phase != "pending" && op.Phase != "running" {
		return false
	}
	if phase == "recovery_required" {
		return step == op.Step
	}
	// Only the source can reject a local backup before the first runner action.
	if phase == "failed" {
		return source && op.Phase == "pending" && step == op.Step &&
			(op.Action == "enable" && step == "staging" || op.Action == "purge" && step == "retired")
	}
	if step == op.Step {
		return step != "bootstrap" && (phase == "running" || phase == op.Phase) && (phase != op.Phase || payload != op.Payload)
	}
	var path []string
	switch op.Action {
	case "enable":
		path = []string{"staging", "reserved", "allocated", "configured", "ready"}
		if source {
			path = append(path, "bootstrap", "synced", "copied", "owned")
		} else {
			path = append(path, "standby")
		}
	case "disable":
		if source {
			path = []string{"owned", "returning", "restored", "demoted", "down", "retired"}
		} else {
			path = []string{"standby", "down", "retired"}
		}
	case "purge":
		path = []string{"retired", "purged"}
	}
	next := slices.Index(path, op.Step) + 1
	if next == 0 || next >= len(path) || path[next] != step {
		return false
	}
	if next == len(path)-1 {
		return phase == "completed"
	}
	return phase == "running"
}

func (s *Store) HAReservation(ctx context.Context, name string) (string, error) {
	var id string
	err := s.db.QueryRowContext(ctx, `SELECT operation_id FROM ha_bindings WHERE name=?`, name).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

func (s *Store) CheckHAFence(ctx context.Context, name string) error {
	id, err := s.HAReservation(ctx, name)
	if err != nil {
		return err
	}
	if id != "" {
		return fmt.Errorf("instance %q is fenced by HA operation %s", name, id)
	}
	return nil
}
