package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"slices"
)

type liveRejoin struct {
	Version int `json:"version"`
	Owner   struct {
		RequestID string `json:"request_id"`
		BootID    string `json:"boot_id"`
		PID       int    `json:"pid"`
		Ticks     uint64 `json:"ticks"`
	} `json:"owner"`
	Boots   []string `json:"boots"`
	Stopped bool     `json:"stopped,omitempty"`
}

func parseLiveRejoin(payload string) (*liveRejoin, error) {
	var binding struct {
		Live json.RawMessage `json:"live_rejoin"`
	}
	if err := json.Unmarshal([]byte(payload), &binding); err != nil {
		return nil, err
	}
	if binding.Live == nil {
		return nil, nil
	}
	var live liveRejoin
	if err := json.Unmarshal(binding.Live, &live); err != nil {
		return nil, err
	}
	o := live.Owner
	if live.Version != 1 || o.RequestID == "" || o.PID <= 1 || o.Ticks == 0 ||
		len(live.Boots) != 3 || slices.Contains(live.Boots, "") || !slices.Contains(live.Boots[:2], o.BootID) {
		return nil, errors.New("invalid live HA rejoin identity")
	}
	return &live, nil
}

// The runner verifies process ticks. After a stop, the original attempt stays
// in the journal but can no longer satisfy the local runtime check.
func (live *liveRejoin) checkRuntime(ctx context.Context, tx *sql.Tx, op HAOperation, owner bool) error {
	var matches bool
	if live.Stopped {
		err := tx.QueryRowContext(ctx, `SELECT name=? AND kind='vm' AND state='stopped' AND firecracker_pid=0 AND deleted_at IS NULL
			FROM instances WHERE id=?`, op.Name, op.InstanceID).Scan(&matches)
		if !owner && errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if !matches {
			return errors.New("live HA rejoin requires a stopped VM")
		}
		return nil
	}
	if !owner {
		return nil
	}
	o := live.Owner
	err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM instances WHERE id=? AND name=?
		AND kind='vm' AND state='ready' AND deleted_at IS NULL AND start_request_id=? AND start_boot_id=? AND firecracker_pid=?)`,
		op.InstanceID, op.Name, o.RequestID, o.BootID, o.PID).Scan(&matches)
	if err != nil {
		return err
	}
	if !matches {
		return errors.New("live HA rejoin owner start changed")
	}
	return nil
}

// Only the displaced owner missed the generation change during takeover.
func (previous HAOperation) rejoinResult(owner string) (HAOperation, error) {
	if previous.Phase != "completed" || (previous.Step != "owned" && previous.Step != "standby") {
		return HAOperation{}, errors.New("invalid HA rejoin predecessor")
	}
	if owner != previous.Source {
		if owner != previous.Target || previous.Step != "owned" || previous.Generation == math.MaxInt64 {
			return HAOperation{}, errors.New("invalid HA rejoin owner")
		}
		previous.Source, previous.Target = previous.Target, previous.Source
		previous.Generation++
		previous.Step = "standby"
	}
	return previous, nil
}

// BeginHARejoin consumes the exact current binding. Resume via HAForName,
// never by reusing an operation ID.
func (s *Store) BeginHARejoin(ctx context.Context, previous HAOperation, id, actor, owner, payload string) (HAOperation, error) {
	return s.beginHARejoin(ctx, previous, nil, id, actor, owner, payload)
}

// DisplacedHAOwner resolves only the local disable preparation linked to the
// exact pre-takeover owner. Never publish that owner as current again.
func (s *Store) DisplacedHAOwner(ctx context.Context, job HAOperation, previous string) (HAOperation, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return HAOperation{}, err
	}
	defer tx.Rollback()
	if err := currentHAPreCopy(ctx, tx, job); err != nil {
		return HAOperation{}, err
	}
	return displacedHAOwner(ctx, tx, job, previous)
}

func displacedHAOwner(ctx context.Context, tx *sql.Tx, job HAOperation, previous string) (HAOperation, error) {
	if job.Action != "precopy-disable" || job.Phase != "recovery_required" || !validHAID(previous) ||
		!slices.Contains([]string{"preparing", "copying", "dirty", "prepared", "stopping", "stopped", "finalizing", "verified", "aborting"}, job.Step) {
		return HAOperation{}, errors.New("expected interrupted HA disable preparation")
	}
	return readHA(tx.QueryRowContext(ctx, selectHA+`WHERE id=? AND phase='completed' AND step='owned' AND action<>'takeover'
		AND source=? AND target=? AND name=? AND instance_id=? AND resource_id=? AND generation=? AND topology=?
		AND id=(SELECT previous_id FROM ha_operations WHERE id=?)`,
		previous, job.Source, job.Target, job.Name, job.InstanceID, job.ResourceID, job.Generation, job.Topology, job.ID))
}

func (s *Store) BeginDisplacedHARejoin(ctx context.Context, previous, job HAOperation, id, actor, owner, payload string) (HAOperation, error) {
	return s.beginHARejoin(ctx, previous, &job, id, actor, owner, payload)
}

func (s *Store) beginHARejoin(ctx context.Context, previous HAOperation, job *HAOperation, id, actor, owner, payload string) (HAOperation, error) {
	if !validHAID(id) || actor == "" || !json.Valid([]byte(payload)) || payload == previous.Payload {
		return HAOperation{}, errors.New("invalid HA rejoin request")
	}
	op, err := previous.rejoinResult(owner)
	if err != nil {
		return HAOperation{}, err
	}
	live, err := parseLiveRejoin(payload)
	if err != nil {
		return HAOperation{}, err
	}
	localOwner := op.Step == "owned"
	op.LiveRejoin = live != nil
	op.ID, op.Actor, op.Payload = id, actor, payload
	op.Action, op.Phase, op.Step = "rejoin", "running", "reserved"
	op.Round, op.RoundData = 0, ""
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return HAOperation{}, err
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, `INSERT INTO ha_operations(id,actor,instance_id,name,source,target,topology,resource_id,generation,phase,step,action,payload,previous_id)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, op.ID, op.Actor, op.InstanceID, op.Name, op.Source, op.Target, op.Topology,
		op.ResourceID, op.Generation, op.Phase, op.Step, op.Action, op.Payload, previous.ID)
	if err != nil {
		return HAOperation{}, err
	}
	current, err := readHA(tx.QueryRowContext(ctx, selectHA+`WHERE id=(SELECT operation_id FROM ha_bindings WHERE resource_id=? AND name=? AND instance_id=?)`, op.ResourceID, op.Name, op.InstanceID))
	if err != nil || job == nil && current != previous || job != nil && current != *job {
		return HAOperation{}, errors.Join(err, errors.New("stale HA rejoin predecessor"))
	}
	if job != nil {
		prior, err := displacedHAOwner(ctx, tx, *job, previous.ID)
		if err != nil || prior != previous || owner != previous.Target {
			return HAOperation{}, errors.Join(err, errors.New("wrong displaced HA owner"))
		}
		if err := abortHAPreCopyReceipts(ctx, tx, *job); err != nil {
			return HAOperation{}, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE ha_operations SET phase='aborted',step='aborted'
			WHERE id=? AND previous_id=?`, job.ID, previous.ID); err != nil {
			return HAOperation{}, err
		}
	}
	if live != nil {
		if err := live.checkRuntime(ctx, tx, op, localOwner); err != nil {
			return HAOperation{}, err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE ha_bindings SET operation_id=? WHERE operation_id=?`, id, current.ID); err != nil {
		return HAOperation{}, err
	}
	if err := tx.Commit(); err != nil {
		return HAOperation{}, err
	}
	return op, nil
}

// MarkHARejoinStopped records guest exit without changing the authorized step.
// Patch only the bit; advanceHA compares the entire old receipt in its write.
func (s *Store) MarkHARejoinStopped(ctx context.Context, op HAOperation) (HAOperation, error) {
	if op.Action != "rejoin" || !op.LiveRejoin || (op.Step != "reserved" && op.Step != "isolated" && op.Step != "connecting") ||
		(op.Phase != "running" && op.Phase != "recovery_required") {
		return HAOperation{}, errors.New("no pending live HA rejoin")
	}
	var payload string
	if err := s.db.QueryRowContext(ctx, `SELECT json_set(?, '$.live_rejoin.stopped', json('true'))`, op.Payload).Scan(&payload); err != nil {
		return HAOperation{}, err
	}
	return s.advanceHA(ctx, op, op.Step, op.Phase, payload, true)
}

// MarkHAIsolated requires fresh runner checks, including after interruption.
func (s *Store) MarkHAIsolated(ctx context.Context, op HAOperation) (HAOperation, error) {
	if op.Action != "rejoin" || op.Step != "reserved" || (op.Phase != "running" && op.Phase != "recovery_required") {
		return HAOperation{}, errors.New("no reserved HA rejoin")
	}
	return s.advanceHA(ctx, op, "isolated", "running", op.Payload, true)
}

// RestoreHAConnecting repairs a rolled-back owner journal after all three
// runners confirm the peer already consumed the connect authorization.
func (s *Store) RestoreHAConnecting(ctx context.Context, op HAOperation) (HAOperation, error) {
	if op.Action != "rejoin" || !op.LiveRejoin || op.Step != "reserved" || (op.Phase != "running" && op.Phase != "recovery_required") {
		return HAOperation{}, errors.New("no reserved live HA rejoin")
	}
	return s.advanceHA(ctx, op, "connecting", "running", op.Payload, true)
}

// MarkHAConnecting records the owner's explicit authorization to connect.
func (s *Store) MarkHAConnecting(ctx context.Context, op HAOperation) (HAOperation, error) {
	if op.Action != "rejoin" || !op.LiveRejoin || op.Step != "isolated" || (op.Phase != "running" && op.Phase != "recovery_required") {
		return HAOperation{}, errors.New("no isolated live HA rejoin")
	}
	return s.advanceHA(ctx, op, "connecting", "running", op.Payload, true)
}

// CompleteHARejoin records a verified resync without changing the owner.
func (s *Store) CompleteHARejoin(ctx context.Context, op HAOperation, step string) (HAOperation, error) {
	from := "isolated"
	if op.LiveRejoin && step == "owned" {
		from = "connecting"
	}
	if op.Action != "rejoin" || op.Step != from || (op.Phase != "running" && op.Phase != "recovery_required") {
		return HAOperation{}, errors.New("HA rejoin not ready for completion")
	}
	return s.advanceHA(ctx, op, step, "completed", op.Payload, true)
}

// Both hosts can have an owned predecessor. Derive the local role from
// the bound predecessor and the surviving owner, not from VM presence.
func checkHARejoin(ctx context.Context, tx *sql.Tx, op, next HAOperation, local bool) error {
	live, err := parseLiveRejoin(next.Payload)
	if err != nil || (live != nil) != op.LiveRejoin || next.Payload != op.Payload && (live == nil || !live.Stopped) {
		return errors.New("invalid HA rejoin mode")
	}
	// Interrupting an operation must remain possible even after runtime drift.
	// Marking a stop on an already interrupted operation still needs validation.
	if op.Phase == "running" && next.Phase == "recovery_required" || live == nil && next.Phase != "completed" {
		return nil
	}
	prior, err := readHA(tx.QueryRowContext(ctx, selectHA+`WHERE id=(SELECT previous_id FROM ha_operations WHERE id=?)`, next.ID))
	if err != nil {
		return err
	}
	want, err := prior.rejoinResult(next.Source)
	if err != nil {
		return err
	}
	if live != nil {
		if err := live.checkRuntime(ctx, tx, op, want.Step == "owned"); err != nil {
			return err
		}
	}
	if next.Phase != "completed" {
		if next.Step == "connecting" && want.Step != "owned" {
			return errors.New("only the live HA owner can authorize connection")
		}
		return nil
	}
	if next.Step != want.Step || next.Generation != want.Generation || next.Target != want.Target {
		return errors.New("invalid HA rejoin completion")
	}
	if !local {
		var claim bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM ha_standbys WHERE resource_id=?)`, next.ResourceID).Scan(&claim); err != nil {
			return err
		}
		if prior.Step != "standby" || !claim {
			return errors.New("missing HA rejoin instance or standby")
		}
	}
	return nil
}
