package service

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"time"

	"github.com/google/uuid"
	"srv/internal/store"
)

// Only correlation fields cross this boundary. Never log bindings, receipts,
// runner diagnostics or raw protocol input (including unknown action names).
type haAudit struct {
	actor, origin, action, name, id string
	generation                      int64
	reason                          string
	duration                        time.Duration
}

var haAuditName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,62}$`)

func (a *App) logHA(e haAudit) {
	if a.log == nil {
		return
	}
	if id, err := uuid.Parse(e.id); err != nil || id == uuid.Nil || id.String() != e.id {
		e.id = ""
	}
	if !haAuditName.MatchString(e.name) {
		e.name = ""
	}
	log := a.log.Info
	if e.reason != "ok" {
		log = a.log.Warn
	}
	fields := []any{"origin", e.origin, "actor", e.actor, "action", e.action,
		"name", e.name, "operation", e.id, "generation", e.generation, "reason", e.reason}
	if e.duration > 0 {
		fields = append(fields, "duration_ms", e.duration.Milliseconds())
	}
	log("HA audit", fields...)
}

func haErrorReason(err error) string {
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, sql.ErrNoRows):
		return "not_found"
	}
	switch err.Error() {
	case "instance_busy":
		return "instance_busy"
	case "stale_generation", "stale HA rejoin binding":
		return "stale_generation"
	case "conflicting HA operation", "HA request ID already bound", "rejoin request ID already bound":
		return "conflict"
	}
	return "operation_failed"
}

func (a *App) logLocalHA(e haAudit, op store.HAOperation, err error) {
	e.origin, e.reason = "local", haErrorReason(err)
	// A preflight may return the predecessor, not the requested operation.
	if op.ID == e.id && op.Generation > 0 {
		e.generation = op.Generation
		switch {
		case err == nil && e.action == "takeover-cancel":
			// The store retires the canceled request with phase failed.
			e.reason = "canceled"
		case err == nil && (op.Phase == "recovery_required" || op.Phase == "failed"):
			e.reason = op.Phase
		}
	}
	a.logHA(e)
}
