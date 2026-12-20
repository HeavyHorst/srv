package store

import (
	"context"
	"time"

	"srv/internal/model"
)

const rootCreateEvent = "create-rootfs-move"

// This event is mandatory, unlike diagnostic events. It belongs to one
// instance ID and must commit before create exposes a stopped disk.
func (s *Store) MarkRootCreate(ctx context.Context, id string) error {
	return s.RecordEvent(ctx, model.InstanceEvent{
		InstanceID: id, CreatedAt: time.Now().UTC(), Type: rootCreateEvent,
		Message: "moving new rootfs before first boot",
	})
}

// Recording the one-use key consumes the enrollment permission before the
// runner can see a secret, even if the start response is lost.
func (s *Store) PendingRootCreate(ctx context.Context, id string) (bool, error) {
	var pending bool
	err := s.db.QueryRowContext(ctx, `SELECT
		EXISTS(SELECT 1 FROM instance_events WHERE instance_id=? AND type=?) AND
		NOT EXISTS(SELECT 1 FROM enrollment_keys WHERE instance_id=?)`, id, rootCreateEvent, id).Scan(&pending)
	return pending, err
}
