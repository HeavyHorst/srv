package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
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
	Round      int64  `json:"round,omitempty"`
	RoundData  string `json:"-"`
	LiveRejoin bool   `json:"live_rejoin,omitempty"`
}

const selectHA = `SELECT id,actor,instance_id,name,source,target,topology,resource_id,generation,phase,step,action,payload,round,round_data FROM ha_operations `

func readHA(row interface{ Scan(...any) error }) (HAOperation, error) {
	var op HAOperation
	err := row.Scan(&op.ID, &op.Actor, &op.InstanceID, &op.Name, &op.Source, &op.Target, &op.Topology, &op.ResourceID, &op.Generation, &op.Phase, &op.Step, &op.Action, &op.Payload, &op.Round, &op.RoundData)
	if err == nil && op.Action == "rejoin" {
		live, parseErr := parseLiveRejoin(op.Payload)
		op.LiveRejoin, err = live != nil, parseErr
	}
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

// HABindings includes unfinished operations and standbys without a local VM.
func (s *Store) HABindings(ctx context.Context) ([]HAOperation, error) {
	rows, err := s.db.QueryContext(ctx, selectHA+`WHERE id IN (SELECT operation_id FROM ha_bindings) ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ops []HAOperation
	for rows.Next() {
		op, err := readHA(rows)
		if err != nil {
			return nil, err
		}
		ops = append(ops, op)
	}
	return ops, rows.Err()
}

// HAStates avoids loading disk descriptors or querying once per VM in list.
func (s *Store) HAStates(ctx context.Context) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT b.instance_id, CASE WHEN o.phase='completed' THEN o.step ELSE o.phase END
		FROM ha_bindings b JOIN ha_operations o ON o.id=b.operation_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	states := make(map[string]string)
	for rows.Next() {
		var id, state string
		if err := rows.Scan(&id, &state); err != nil {
			return nil, err
		}
		states[id] = state
	}
	return states, rows.Err()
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

const retainedHA = ` FROM ha_bindings b JOIN ha_operations d ON d.id=b.operation_id
	JOIN ha_operations p ON p.previous_id=d.id AND p.action='purge' AND p.phase='completed' AND p.step='purged'
	WHERE b.name=? AND d.target=? AND d.topology=? AND d.action='disable' AND d.phase='completed' AND d.step='retired'`

// RetainedHAInstance is a planning hint. BeginHAStandby rechecks the binding
// and the guest identity in the transaction that takes over the reservation.
func (s *Store) RetainedHAInstance(ctx context.Context, name, host, topology string) (string, error) {
	var id string
	err := s.db.QueryRowContext(ctx, `SELECT b.instance_id`+retainedHA, name, host, topology).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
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
		// The active-resource index excludes failures. A rejected placement
		// still consumes its runner journal, even under a different ID.
		var rejected bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM ha_operations WHERE resource_id=? AND action='enable' AND phase='failed')`, resource).Scan(&rejected); err != nil || rejected {
			return HAOperation{}, false, errors.Join(err, errors.New("HA resource already rejected"))
		}
		// A materialized standby already holds its guest claims and disks.
		// Transfer its fence without ever exposing an unbound local VM.
		var previous string
		err = tx.QueryRowContext(ctx, `SELECT d.id`+retainedHA+` AND b.instance_id=? AND b.resource_id<>? AND d.source=?`,
			q.Name, q.Target, q.Topology, q.InstanceID, resource, q.Source).Scan(&previous)
		if err == nil {
			if _, err := tx.ExecContext(ctx, `UPDATE ha_operations SET previous_id=? WHERE id=?`, previous, q.ID); err != nil {
				return HAOperation{}, false, err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE ha_bindings SET operation_id=?,resource_id=? WHERE operation_id=?`, q.ID, resource, previous); err != nil {
				return HAOperation{}, false, err
			}
			if err := identity.check(ctx, tx, q.ID); err != nil {
				return HAOperation{}, false, fmt.Errorf("retired HA standby changed: %w", err)
			}
			return op, true, tx.Commit()
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return HAOperation{}, false, err
		}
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

// BeginHATransition consumes only the current local receipt. The predecessor
// also identifies retries across multiple recoveries in the same generation.
func (s *Store) BeginHATransition(ctx context.Context, previous HAOperation, id, actor, action string) (HAOperation, bool, error) {
	if previous.Phase != "completed" || (previous.Step != "owned" && previous.Step != "standby") ||
		(action != "switch" && action != "recover") || (action == "switch" && previous.Generation == math.MaxInt64) {
		return HAOperation{}, false, errors.New("invalid HA transition")
	}
	return s.beginHAFollowup(ctx, previous.ResourceID, previous.Generation, id, actor, action, &previous)
}

func (s *Store) BeginHAFollowup(ctx context.Context, resourceID string, generation int64, id, actor, action string) (HAOperation, bool, error) {
	if action != "disable" && action != "purge" {
		return HAOperation{}, false, errors.New("invalid HA followup")
	}
	return s.beginHAFollowup(ctx, resourceID, generation, id, actor, action, nil)
}

func (s *Store) beginHAFollowup(ctx context.Context, resourceID string, generation int64, id, actor, action string, previous *HAOperation) (HAOperation, bool, error) {
	if !validHAID(id) || actor == "" {
		return HAOperation{}, false, errors.New("invalid HA followup")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return HAOperation{}, false, err
	}
	defer tx.Rollback()
	swap := action == "switch"
	phase := "pending"
	var step *string
	if action == "takeover" {
		phase, step = "awaiting_proof", new("prepared")
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO ha_operations(id,actor,instance_id,name,source,target,topology,resource_id,generation,phase,step,action,payload,previous_id)
		SELECT ?,?,instance_id,name,CASE WHEN ? THEN target ELSE source END,CASE WHEN ? THEN source ELSE target END,
		topology,resource_id,generation+?,?,COALESCE(?,step),?,payload,id FROM ha_operations
		WHERE resource_id=? AND generation=? AND phase='completed' AND (
			(?<>'purge' AND id=(SELECT operation_id FROM ha_bindings WHERE resource_id=?) AND step IN ('owned','standby')) OR
			(?='purge' AND action='disable' AND step='retired'))
		ON CONFLICT(id) DO NOTHING`, id, actor, swap, swap, swap, phase, step, action, resourceID, generation, action, resourceID, action)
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
	if swap {
		generation++
	}
	if op.Action != action || op.Actor != actor || op.ResourceID != resourceID || op.Generation != generation {
		return HAOperation{}, false, errors.New("HA request ID already bound")
	}
	if previous != nil {
		prior, err := readHA(tx.QueryRowContext(ctx, selectHA+`WHERE id=(SELECT previous_id FROM ha_operations WHERE id=?)`, id))
		if err != nil {
			return HAOperation{}, false, err
		}
		if prior != *previous {
			return HAOperation{}, false, errors.New("stale HA receipt")
		}
	}
	if n == 0 {
		return op, false, nil
	}
	if action != "purge" {
		var current string
		err = tx.QueryRowContext(ctx, `UPDATE ha_bindings SET operation_id=? WHERE resource_id=? AND name=? AND instance_id=?
			AND operation_id=(SELECT previous_id FROM ha_operations WHERE id=?) RETURNING operation_id`,
			id, resourceID, op.Name, op.InstanceID, id).Scan(&current)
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
	return s.advanceHA(ctx, op, step, phase, payload, false)
}

// ConfirmHARelease closes an interrupted, already durable release. It cannot
// resume a runner action or return ownership to the releasing host.
func (s *Store) ConfirmHARelease(ctx context.Context, op HAOperation, payload string) (HAOperation, error) {
	if op.Action != "switch" || op.Phase != "recovery_required" || op.Step != "released" {
		return HAOperation{}, errors.New("no interrupted HA release")
	}
	return s.advanceHA(ctx, op, "standby", "completed", payload, true)
}

func (s *Store) advanceHA(ctx context.Context, op HAOperation, step, phase, payload string, confirm bool) (HAOperation, error) {
	if payload != "" && !json.Valid([]byte(payload)) {
		return HAOperation{}, errors.New("invalid HA payload")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return HAOperation{}, err
	}
	defer tx.Rollback()
	var prior sql.NullString
	var local, stopped bool
	next := op
	next.Step, next.Phase, next.Payload = step, phase, payload
	if op.awaitingProof() && step == "promoting" {
		next.Source, next.Target = op.Target, op.Source
		next.Generation++
	}
	err = tx.QueryRowContext(ctx, `UPDATE ha_operations SET step=?,phase=?,payload=?,source=?,target=?,generation=?
		WHERE id=? AND action=? AND actor=? AND instance_id=? AND name=? AND source=? AND target=? AND topology=?
		AND resource_id=? AND generation=? AND step=? AND phase=? AND payload=?
		AND (action='purge' OR EXISTS (SELECT 1 FROM ha_bindings b WHERE b.operation_id=ha_operations.id
			AND b.name=ha_operations.name AND b.instance_id=ha_operations.instance_id AND b.resource_id=ha_operations.resource_id))
		RETURNING (SELECT p.step FROM ha_operations p WHERE p.id=ha_operations.previous_id),
		EXISTS (SELECT 1 FROM instances WHERE id=? AND name=?),
		EXISTS (SELECT 1 FROM instances WHERE id=? AND name=? AND kind='vm' AND state='stopped' AND firecracker_pid=0 AND deleted_at IS NULL)`, step, phase, payload,
		next.Source, next.Target, next.Generation,
		op.ID, op.Action, op.Actor, op.InstanceID, op.Name, op.Source, op.Target, op.Topology,
		op.ResourceID, op.Generation, op.Step, op.Phase, op.Payload, op.InstanceID, op.Name, op.InstanceID, op.Name).Scan(&prior, &local, &stopped)
	if err != nil {
		return HAOperation{}, fmt.Errorf("advance HA operation: %w", err)
	}
	// After the first switch both peers have an instance. Only the previous
	// receipt distinguishes their roles, even in shared steps like down.
	source := local // enable, purge and legacy disable operations
	if prior.Valid && op.Action != "purge" {
		source = prior.String == "owned"
	}
	if !confirm && !op.canAdvance(source, step, phase, payload) {
		return HAOperation{}, fmt.Errorf("invalid HA %s transition %s/%s -> %s/%s", op.Action, op.Step, op.Phase, step, phase)
	}
	if op.Action == "rejoin" {
		if err := checkHARejoin(ctx, tx, op, next, local); err != nil {
			return HAOperation{}, err
		}
	}
	if phase != "recovery_required" && !stopped && (step == "released" || step == "acquiring" ||
		step == "owned" && op.Action == "takeover" ||
		phase == "completed" && step == "standby" && (local || op.Action == "switch")) {
		return HAOperation{}, errors.New("HA transition requires a stopped VM")
	}
	if step == "retired" && phase == "completed" && !source && local {
		if !stopped {
			return HAOperation{}, errors.New("cannot retire active HA standby")
		}
		if _, err := tx.ExecContext(ctx, `UPDATE instances SET restart_due=0 WHERE id=? AND name=?`, op.InstanceID, op.Name); err != nil {
			return HAOperation{}, err
		}
	} else if step == "retired" && phase == "completed" {
		if _, err := tx.ExecContext(ctx, `DELETE FROM ha_bindings WHERE operation_id=?`, op.ID); err != nil {
			return HAOperation{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return HAOperation{}, err
	}
	return next, nil
}

func (op HAOperation) canAdvance(source bool, step, phase, payload string) bool {
	if op.isHAPreCopy() {
		return false // Pre-copy uses its own journal transitions.
	}
	if op.Action == "rejoin" {
		return op.Phase == "running" && step == op.Step && phase == "recovery_required" && payload == op.Payload
	}
	if op.Action == "takeover" {
		return !source && op.Phase == "running" && op.Step == "promoting" && payload == op.Payload &&
			(step == op.Step && phase == "recovery_required" || step == "owned" && phase == "completed")
	}
	// Only reopen the same cold allocation. The standby retains the boot
	// receipt until configure starts, in case its allocated reply was lost.
	if op.Action == "enable" && op.Phase == "recovery_required" && phase == "running" && step == op.Step && payload == op.Payload {
		var receipt struct {
			Boots   [3]string `json:"allocation_boots"`
			Request struct {
				Action string `json:"action"`
			} `json:"request"`
		}
		if json.Unmarshal([]byte(payload), &receipt) != nil {
			return false
		}
		if source {
			return step == "reserved" && receipt.Request.Action == "reserve" && receipt.Boots[0] != "" && receipt.Boots[1] != "" && receipt.Boots[2] != ""
		}
		return (receipt.Boots[0] != "" || receipt.Boots[1] != "") &&
			(step == "reserved" && receipt.Request.Action == "reserve" || (step == "reserved" || step == "allocated") && receipt.Request.Action == "allocate")
	}
	// The return peer keeps the same immutable reservation payload. Recovery
	// may advance it only with the next confirmed runner receipt.
	if !source && op.Action == "disable" && op.Phase == "recovery_required" && payload == op.Payload {
		var receipt struct {
			ReturnBinding string `json:"return_binding"`
		}
		return json.Unmarshal([]byte(payload), &receipt) == nil && len(receipt.ReturnBinding) == 64 &&
			(op.Step == "standby" && step == "down" && phase == "running" || op.Step == "down" && step == "retired" && phase == "completed")
	}
	if op.Phase != "pending" && op.Phase != "running" {
		return false
	}
	if phase == "recovery_required" {
		return step == op.Step
	}
	// Only purge can fail before touching the replicas, during its backup.
	if phase == "failed" {
		return source && op.Action == "purge" && op.Phase == "pending" && step == op.Step && step == "retired"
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
	case "switch":
		if source {
			path = []string{"owned", "releasing", "released", "standby"}
		} else if step == "starting" || op.Step == "starting" {
			path = []string{"acquiring", "starting", "owned"}
		} else {
			path = []string{"standby", "prepared", "acquiring", "owned"}
		}
	case "recover":
		if source {
			path = []string{"owned", "recovering", "owned"}
		} else {
			path = []string{"standby", "recovering", "standby"}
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
