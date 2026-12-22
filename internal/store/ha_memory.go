package store

import "context"

// HASwitchMemoryMiB includes incoming switches and pending takeovers even
// before a local instance exists.
func (s *Store) HASwitchMemoryMiB(ctx context.Context) (map[string]int64, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT b.name, json_extract(o.payload,'$.config.memory_mib')
		FROM ha_bindings b JOIN ha_operations o ON o.id=b.operation_id
		WHERE (o.action='switch' AND o.phase='running' AND o.step IN ('prepared','acquiring','starting'))
		OR (o.action='takeover' AND o.phase IN ('awaiting_proof','running','recovery_required'))`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	reservations := make(map[string]int64)
	for rows.Next() {
		var name string
		var mib int64
		if err := rows.Scan(&name, &mib); err != nil {
			return nil, err
		}
		reservations[name] = mib
	}
	return reservations, rows.Err()
}
