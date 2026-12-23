package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

type VMPolicy struct {
	Restart         string `json:"restart"`
	ShutdownSeconds int    `json:"shutdown_timeout_seconds"`
	RestartDue      int64  `json:"restart_due_unix,omitempty"`
}

func (s *Store) RestartCounts(ctx context.Context) (map[string]int64, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT instance_id, count(*) FROM instance_events WHERE type = 'auto-restart' GROUP BY instance_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	counts := make(map[string]int64)
	for rows.Next() {
		var id string
		var count int64
		if err := rows.Scan(&id, &count); err != nil {
			return nil, err
		}
		counts[id] = count
	}
	return counts, rows.Err()
}

func (s *Store) VMPolicy(ctx context.Context, id string) (VMPolicy, error) {
	var p VMPolicy
	err := s.db.QueryRowContext(ctx, `SELECT restart_policy, shutdown_seconds, restart_due FROM instances WHERE id=?`, id).Scan(&p.Restart, &p.ShutdownSeconds, &p.RestartDue)
	return p, err
}

func (s *Store) SetVMPolicy(ctx context.Context, id string, p VMPolicy) error {
	return setVMPolicy(ctx, s.db, id, p)
}

func setVMPolicy(ctx context.Context, db interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, id string, p VMPolicy) error {
	if p.Restart != "" && p.Restart != "always" && p.Restart != "on-failure" && p.Restart != "no" {
		return errors.New("restart must be always, on-failure or no")
	}
	if p.ShutdownSeconds < 0 || p.ShutdownSeconds > 300 {
		return errors.New("invalid shutdown timeout")
	}
	res, err := db.ExecContext(ctx, `UPDATE instances SET restart_policy=?, shutdown_seconds=?,
		restart_due=CASE WHEN ? IN ('no','') THEN 0 ELSE restart_due END
		WHERE id=? AND kind='vm' AND deleted_at IS NULL AND (state='stopped' OR shutdown_seconds=?)`, p.Restart, p.ShutdownSeconds, p.Restart, id, p.ShutdownSeconds)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return errors.New("shutdown timeout changes require a stopped VM")
	}
	return nil
}

// QueueRestart records intent before runtime cleanup. Re-observing the same
// exit cannot postpone an existing deadline. Start attempts advance it instead.
func (s *Store) QueueRestart(ctx context.Context, id string, halted bool, now time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE instances SET restart_due=CASE
		WHEN restart_policy='on-failure' AND ? THEN 0
		WHEN restart_due<>0 THEN restart_due
		ELSE max(?, restart_last + min(300, 30 << max(0,restart_attempts-1))) END
		WHERE id=? AND kind='vm' AND restart_policy IN ('always','on-failure')`, halted, now.Unix(), id)
	return err
}

func (s *Store) CancelRestart(ctx context.Context, id string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE instances SET restart_due=0, restart_attempts=0, restart_last=0 WHERE id=? AND restart_due<>0`, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// Reserve the next retry before boot, so a control-plane crash cannot spin.
func (s *Store) BeginRestart(ctx context.Context, id string, now time.Time) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE instances SET
		restart_due=? + CASE WHEN restart_last <= ?-600 THEN 30 ELSE min(300, 30 << restart_attempts) END,
		restart_attempts=CASE WHEN restart_last <= ?-600 THEN 1 ELSE min(5, restart_attempts+1) END, restart_last=?
		WHERE id=? AND restart_due BETWEEN 1 AND ? AND state='stopped' AND firecracker_pid=0
		AND restart_policy IN ('always','on-failure') AND deleted_at IS NULL
		AND NOT EXISTS (SELECT 1 FROM ha_bindings b JOIN ha_operations o ON o.id=b.operation_id
			WHERE b.instance_id=instances.id AND (o.phase<>'completed' OR o.step<>'owned'))`, now.Unix(), now.Unix(), now.Unix(), now.Unix(), id, now.Unix())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}
