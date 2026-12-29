package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"

	"srv/internal/model"
)

type Store struct {
	db *sql.DB
}

func Open(path string) (*Store, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("create db directory: %w", err)
	}

	// Rollback-journal commits briefly exclude readers in other processes.
	// Bound the wait both at startup and on replacement connections.
	dsn := (&url.URL{Scheme: "file", Path: path}).String() + "?_pragma=busy_timeout(1000)"
	if err := useRollbackJournal(dsn); err != nil {
		return nil, fmt.Errorf("switch sqlite to rollback journal: %w", err)
	}
	// EXTRA also syncs the directory after deleting a committed rollback
	// journal. Apply it to every connection database/sql opens.
	db, err := sql.Open("sqlite", dsn+"&_pragma=synchronous(EXTRA)")
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}

	db.SetMaxOpenConns(1)

	s := &Store{db: db}
	if err := s.migrate(context.Background()); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// Even a WAL read mark can SIGBUS on a full CoW filesystem. Request exclusive
// locking before SQLite reads the schema so it recovers legacy WAL records
// with a heap index. Close this connection before resuming normal locking.
func useRollbackJournal(dsn string) error {
	db, err := sql.Open("sqlite", dsn+"&_pragma=locking_mode(EXCLUSIVE)")
	if err != nil {
		return err
	}
	defer db.Close()
	var mode string
	if err := db.QueryRow(`PRAGMA journal_mode = DELETE`).Scan(&mode); err != nil {
		return err
	}
	if mode != "delete" {
		return fmt.Errorf("expected sqlite rollback journal, got %q", mode)
	}
	return nil
}

func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

func (s *Store) CreateInstance(ctx context.Context, inst model.Instance) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := insertInstance(ctx, tx, inst); err != nil {
		return err
	}
	return tx.Commit()
}

func insertInstance(ctx context.Context, tx *sql.Tx, inst model.Instance) error {
	if inst.RootFSBinding != (model.RootFSBinding{}) || inst.RootFSMove != "" {
		return errors.New("new instances must start with a rootfs image")
	}
	if !model.ValidGuestNetwork(inst.GuestNetwork) {
		return fmt.Errorf("invalid guest network %q", inst.GuestNetwork)
	}
	normalizeInstanceMemory(&inst)
	_, err := tx.ExecContext(ctx, `
		INSERT INTO instances (
			id, backup_series_id, name, state, created_at, updated_at, created_by_user, created_by_node,
			vcpu_count, memory_mib, memory_mode, memory_pool_id, rootfs_size_bytes,
			rootfs_path, kernel_path, initrd_path, socket_path, log_path, serial_log_path,
			tap_device, guest_mac, network_cidr, host_addr, guest_addr, gateway_addr,
			firecracker_pid, tailscale_name, tailscale_ip, last_error, deleted_at, start_request_id, start_boot_id, tailnet_node_id, image, kind, guest_network, stop_save_state
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		inst.ID,
		inst.BackupSeriesID,
		inst.Name,
		inst.State,
		timeString(inst.CreatedAt),
		timeString(inst.UpdatedAt),
		inst.CreatedByUser,
		inst.CreatedByNode,
		inst.VCPUCount,
		inst.MemoryMiB,
		inst.MemoryMode,
		inst.MemoryPoolID,
		inst.RootFSSizeBytes,
		inst.RootFSPath,
		inst.KernelPath,
		inst.InitrdPath,
		inst.SocketPath,
		inst.LogPath,
		inst.SerialLogPath,
		inst.TapDevice,
		inst.GuestMAC,
		inst.NetworkCIDR,
		inst.HostAddr,
		inst.GuestAddr,
		inst.GatewayAddr,
		inst.FirecrackerPID,
		inst.TailscaleName,
		inst.TailscaleIP,
		inst.LastError,
		nullableTime(inst.DeletedAt),
		inst.StartRequestID, inst.StartBootID, inst.TailnetNodeID, inst.Image, inst.KindName(), inst.GuestNetwork, inst.StopSaveState,
	)
	if err != nil {
		return fmt.Errorf("insert instance: %w", err)
	}
	if inst.KindName() == model.KindOrb {
		// Import can retain a UUID. Never reset its retained high-water mark;
		// managed operations separately refuse import/migration history.
		if _, err := tx.ExecContext(ctx, `INSERT INTO orb_bootstrap(instance_id,created_at,generation) VALUES(?,?,0) ON CONFLICT(instance_id) DO NOTHING`, inst.ID, timeString(inst.CreatedAt)); err != nil {
			return err
		}
	}
	return nil
}

// UpdateRootFS advances the caller's checkpoint only if the stopped VM still
// matches it. RETURNING supplies the exact version for the next compare-and-swap.
func (s *Store) UpdateRootFS(ctx context.Context, prev *model.Instance, next model.RootFSBinding, journal string, size int64) error {
	if !next.Valid() || size <= 0 || size%512 != 0 {
		return errors.New("invalid rootfs switch")
	}
	if size != prev.RootFSSizeBytes {
		legacy := !prev.RootFSBinding.Managed() && prev.RootFSSizeBytes == 0 && prev.RootFSMove == "" && journal != ""
		grown := prev.RootFSBinding.Managed() && size > prev.RootFSSizeBytes && prev.RootFSMove == fmt.Sprintf("grow:%d", size) && journal == ""
		if next != prev.RootFSBinding || !(legacy || grown) {
			return errors.New("unexpected rootfs size change")
		}
	}
	row := s.db.QueryRowContext(ctx, `UPDATE instances SET rootfs_pool=?, rootfs_token=?, rootfs_move=?, rootfs_size_bytes=?, updated_at=?
		WHERE id=? AND name=? AND kind='vm' AND state='stopped' AND firecracker_pid=0
		AND rootfs_path=? AND rootfs_size_bytes=? AND rootfs_pool=? AND rootfs_token=? AND rootfs_move=? AND updated_at=? RETURNING `+instanceColumns,
		next.Pool, next.Token, journal, size, timeString(time.Now().UTC()), prev.ID, prev.Name, prev.RootFSPath, prev.RootFSSizeBytes,
		prev.RootFSBinding.Pool, prev.RootFSBinding.Token, prev.RootFSMove, timeString(prev.UpdatedAt))
	current, err := scanInstance(row.Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("instance %q changed or is not a stopped VM", prev.Name)
	}
	if err != nil {
		return err
	}
	// Cancellation can close RETURNING rows asynchronously during commit.
	// On an uncertain result, recovery must reload the binding from disk.
	if err := ctx.Err(); err != nil {
		return err
	}
	*prev = current
	return nil
}

func (s *Store) UpdateInstance(ctx context.Context, inst model.Instance) error {
	return s.updateInstance(ctx, inst, nil, inst)
}

// CommitRestore records the operation with the restored metadata in one SQLite
// statement. Ordinary lifecycle updates must preserve this recovery evidence.
func (s *Store) CommitRestore(ctx context.Context, inst model.Instance, operation string) error {
	return s.updateInstance(ctx, inst, &operation, inst)
}

// CommitRootRestore switches drive zero and the restore decision together.
// Only this path may replace an existing binding during a metadata update.
func (s *Store) CommitRootRestore(ctx context.Context, prev, inst model.Instance, operation string) error {
	if operation == "" || prev.ID != inst.ID || prev.Name != inst.Name || prev.RootFSPath != inst.RootFSPath ||
		inst.KindName() != model.KindVM || inst.RootFSMove != "" || !prev.RootFSBinding.Valid() ||
		!inst.RootFSBinding.Valid() || inst.RootFSSizeBytes <= 0 || inst.RootFSSizeBytes%512 != 0 ||
		prev.RootFSBinding.Token == inst.RootFSBinding.Token || inst.State != model.StateStopped || inst.FirecrackerPID != 0 {
		return errors.New("invalid restore rootfs switch")
	}
	return s.updateInstance(ctx, inst, &operation, prev)
}

func (s *Store) RestoreCommitted(ctx context.Context, name, operation string) (bool, error) {
	var committed bool
	err := s.db.QueryRowContext(ctx, `SELECT restore_operation = ? AND restore_operation <> '' FROM instances WHERE name = ?`, operation, name).Scan(&committed)
	return committed, err
}

func (s *Store) updateInstance(ctx context.Context, inst model.Instance, restore *string, prev model.Instance) error {
	normalizeInstanceMemory(&inst)
	result, err := s.db.ExecContext(ctx, `
		UPDATE instances
		SET state = ?, updated_at = ?, vcpu_count = ?, memory_mib = ?, memory_mode = ?, memory_pool_id = ?, rootfs_size_bytes = ?,
			rootfs_path = ?, kernel_path = ?, initrd_path = ?, socket_path = ?, log_path = ?,
			serial_log_path = ?, tap_device = ?, guest_mac = ?, network_cidr = ?, host_addr = ?,
			guest_addr = ?, gateway_addr = ?, firecracker_pid = ?, tailscale_name = ?,
			tailscale_ip = ?, last_error = ?, deleted_at = ?, start_request_id = ?, start_boot_id = ?, tailnet_node_id = ?, image = ?, kind = ?,
			stop_save_state = ?, restore_operation = COALESCE(?, restore_operation), rootfs_pool = ?, rootfs_token = ?
		WHERE name = ? AND (? IS NULL OR id = ?) AND rootfs_pool = ? AND rootfs_token = ? AND rootfs_move = ''
		AND (rootfs_token = '' OR rootfs_size_bytes = ?)
		AND (? OR (state='stopped' AND firecracker_pid=0 AND kind='vm' AND rootfs_size_bytes=? AND rootfs_path=? AND updated_at=?))
	`,
		inst.State,
		timeString(inst.UpdatedAt),
		inst.VCPUCount,
		inst.MemoryMiB,
		inst.MemoryMode,
		inst.MemoryPoolID,
		inst.RootFSSizeBytes,
		inst.RootFSPath,
		inst.KernelPath,
		inst.InitrdPath,
		inst.SocketPath,
		inst.LogPath,
		inst.SerialLogPath,
		inst.TapDevice,
		inst.GuestMAC,
		inst.NetworkCIDR,
		inst.HostAddr,
		inst.GuestAddr,
		inst.GatewayAddr,
		inst.FirecrackerPID,
		inst.TailscaleName,
		inst.TailscaleIP,
		inst.LastError,
		nullableTime(inst.DeletedAt),
		inst.StartRequestID, inst.StartBootID, inst.TailnetNodeID, inst.Image, inst.KindName(), inst.StopSaveState,
		restore, inst.RootFSBinding.Pool, inst.RootFSBinding.Token, inst.Name, restore, inst.ID, prev.RootFSBinding.Pool, prev.RootFSBinding.Token, prev.RootFSSizeBytes,
		prev.RootFSBinding == inst.RootFSBinding, prev.RootFSSizeBytes, prev.RootFSPath, timeString(prev.UpdatedAt),
	)
	if err != nil {
		return fmt.Errorf("update instance %s: %w", inst.Name, err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("instance %q changed during update", inst.Name)
	}
	return nil
}

// UpdateInstanceRuntime changes only runtime fields, provided no lifecycle
// writer has changed the observed instance. Callers must serialize all lifecycle
// operations, including runtime reconciliation, for the entire observation.
func (s *Store) UpdateInstanceRuntime(ctx context.Context, observed, updated model.Instance) error {
	result, err := s.db.ExecContext(ctx, `
		UPDATE instances SET state = ?, tailscale_name = ?, tailscale_ip = ?, last_error = ?, updated_at = ?, tailnet_node_id = ?, firecracker_pid = ?
		WHERE id = ? AND name = ? AND state = ? AND firecracker_pid = ?
		AND updated_at = ? AND tailscale_name = ? AND tailscale_ip = ? AND start_request_id = ?
		AND start_boot_id = ? AND stop_save_state = ? AND deleted_at IS NULL
	`, updated.State, updated.TailscaleName, updated.TailscaleIP, updated.LastError, timeString(updated.UpdatedAt), updated.TailnetNodeID, updated.FirecrackerPID, observed.ID, observed.Name,
		observed.State, observed.FirecrackerPID, timeString(observed.UpdatedAt), observed.TailscaleName, observed.TailscaleIP, observed.StartRequestID, observed.StartBootID, observed.StopSaveState)
	if err != nil {
		return fmt.Errorf("complete tailnet readiness: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("instance %q changed during readiness verification; retry", observed.Name)
	}
	return nil
}

const instanceColumns = `id, backup_series_id, name, state, created_at, updated_at, created_by_user, created_by_node,
			vcpu_count, memory_mib, memory_mode, memory_pool_id, rootfs_size_bytes, rootfs_pool, rootfs_token, rootfs_move,
			rootfs_path, kernel_path, initrd_path, socket_path, log_path, serial_log_path,
			tap_device, guest_mac, network_cidr, host_addr, guest_addr, gateway_addr,
			firecracker_pid, tailscale_name, tailscale_ip, last_error, deleted_at, start_request_id, start_boot_id, tailnet_node_id, image, kind, guest_network, stop_save_state`

const selectInstances = `SELECT ` + instanceColumns + ` FROM instances`

func (s *Store) GetInstance(ctx context.Context, name string) (model.Instance, error) {
	return scanInstance(s.db.QueryRowContext(ctx, selectInstances+` WHERE name = ?`, name).Scan)
}

func (s *Store) FindInstance(ctx context.Context, name string) (model.Instance, bool, error) {
	inst, err := s.GetInstance(ctx, name)
	if err == nil {
		return inst, true, nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return model.Instance{}, false, nil
	}
	return model.Instance{}, false, err
}

// WazuhOptIn reports whether an admin opted the instance in to Wazuh
// enrollment. The opt-in belongs to one incarnation: a clean rebuild is a new
// instance ID and starts opted out. It is stored in wazuh_in_place, the
// column of the in-place mark it grew out of, so those marks stay opted in.
func (s *Store) WazuhOptIn(ctx context.Context, instanceID string) (bool, error) {
	var on bool
	err := s.db.QueryRowContext(ctx, `SELECT wazuh_in_place FROM instances WHERE id = ? AND deleted_at IS NULL`, instanceID).Scan(&on)
	return on, err
}

// SetWazuhOptIn sets or clears the Wazuh enrollment opt-in.
func (s *Store) SetWazuhOptIn(ctx context.Context, instanceID string, on bool) error {
	res, err := s.db.ExecContext(ctx, `UPDATE instances SET wazuh_in_place = ? WHERE id = ? AND deleted_at IS NULL`, on, instanceID)
	if err != nil {
		return fmt.Errorf("set wazuh_in_place: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return sql.ErrNoRows
	}
	return nil
}

func (s *Store) DeleteInstance(ctx context.Context, name string) error {
	inst, found, err := s.FindInstance(ctx, name)
	if err != nil {
		return err
	}
	if !found {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM instance_integrations WHERE instance_id = ?`, inst.ID); err != nil {
		return fmt.Errorf("delete instance integrations for %s: %w", name, err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM instance_events WHERE instance_id = ?`, inst.ID); err != nil {
		return fmt.Errorf("delete instance events for %s: %w", name, err)
	}
	for _, table := range []string{"migrations", "import_receipts", "migration_starts"} {
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE instance_id = ?", inst.ID); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM instances WHERE name = ?`, name); err != nil {
		return fmt.Errorf("delete instance %s: %w", name, err)
	}
	return tx.Commit()
}

func (s *Store) ListInstances(ctx context.Context, includeDeleted bool) ([]model.Instance, error) {
	query := selectInstances
	if !includeDeleted {
		query += ` WHERE state <> 'deleted'`
	}
	query += ` ORDER BY created_at ASC`

	rows, err := s.db.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("list instances: %w", err)
	}
	defer rows.Close()

	var out []model.Instance
	for rows.Next() {
		inst, err := scanInstance(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, inst)
	}
	return out, rows.Err()
}

func (s *Store) CreateMemoryPool(ctx context.Context, pool model.MemoryPool) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO memory_pools (
			id, name, reserved_bytes, created_at, updated_at, created_by_user, created_by_node
		) VALUES (?, ?, ?, ?, ?, ?, ?)
	`,
		pool.ID,
		pool.Name,
		pool.ReservedBytes,
		timeString(pool.CreatedAt),
		timeString(pool.UpdatedAt),
		pool.CreatedByUser,
		pool.CreatedByNode,
	)
	if err != nil {
		return fmt.Errorf("insert memory pool: %w", err)
	}
	return nil
}

func (s *Store) GetMemoryPoolByName(ctx context.Context, name string) (model.MemoryPool, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, name, reserved_bytes, created_at, updated_at, created_by_user, created_by_node
		FROM memory_pools
		WHERE name = ?
	`, name)
	pool, err := scanMemoryPool(row.Scan)
	if err != nil {
		return model.MemoryPool{}, err
	}
	return pool, nil
}

func (s *Store) FindMemoryPoolByName(ctx context.Context, name string) (model.MemoryPool, bool, error) {
	pool, err := s.GetMemoryPoolByName(ctx, name)
	if err == nil {
		return pool, true, nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return model.MemoryPool{}, false, nil
	}
	return model.MemoryPool{}, false, err
}

func (s *Store) GetMemoryPoolByID(ctx context.Context, id string) (model.MemoryPool, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, name, reserved_bytes, created_at, updated_at, created_by_user, created_by_node
		FROM memory_pools
		WHERE id = ?
	`, id)
	pool, err := scanMemoryPool(row.Scan)
	if err != nil {
		return model.MemoryPool{}, err
	}
	return pool, nil
}

func (s *Store) ListMemoryPools(ctx context.Context) ([]model.MemoryPool, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, name, reserved_bytes, created_at, updated_at, created_by_user, created_by_node
		FROM memory_pools
		ORDER BY created_at ASC
	`)
	if err != nil {
		return nil, fmt.Errorf("list memory pools: %w", err)
	}
	defer rows.Close()

	var out []model.MemoryPool
	for rows.Next() {
		pool, err := scanMemoryPool(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, pool)
	}
	return out, rows.Err()
}

func (s *Store) CountMemoryPoolMembers(ctx context.Context, poolID string) (int, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM instances
		WHERE memory_pool_id = ? AND state <> ?
	`, poolID, model.StateDeleted)
	var count int
	if err := row.Scan(&count); err != nil {
		return 0, fmt.Errorf("count memory pool members: %w", err)
	}
	return count, nil
}

type MemoryPoolResize struct {
	RequestID string
	SizeBytes int64
	Running   bool
}

func (s *Store) PendingMemoryPoolResize(ctx context.Context, poolID string) (MemoryPoolResize, error) {
	var op MemoryPoolResize
	err := s.db.QueryRowContext(ctx, `SELECT request_id, size_bytes, running FROM memory_pool_resizes WHERE pool_id = ?`, poolID).Scan(&op.RequestID, &op.SizeBytes, &op.Running)
	if errors.Is(err, sql.ErrNoRows) {
		return op, nil
	}
	return op, err
}

func (s *Store) CheckMemoryPoolResize(ctx context.Context, poolID string) error {
	op, err := s.PendingMemoryPoolResize(ctx, poolID)
	if err != nil {
		return err
	}
	if op.RequestID != "" {
		return fmt.Errorf("memory pool resize pending; retry pool resize with --size %dB", op.SizeBytes)
	}
	return nil
}

func (s *Store) BeginMemoryPoolResize(ctx context.Context, pool model.MemoryPool, op MemoryPoolResize) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO memory_pool_resizes (pool_id, request_id, size_bytes, running) VALUES (?, ?, ?, ?)`, pool.ID, op.RequestID, op.SizeBytes, op.Running); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE memory_pools SET reserved_bytes = ?, updated_at = ? WHERE id = ?`, pool.ReservedBytes, timeString(pool.UpdatedAt), pool.ID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) FinishMemoryPoolResize(ctx context.Context, pool model.MemoryPool, requestID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `DELETE FROM memory_pool_resizes WHERE pool_id = ? AND request_id = ?`, pool.ID, requestID)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("memory pool resize %q is not pending for pool %q", requestID, pool.ID)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE memory_pools SET reserved_bytes = ?, updated_at = ? WHERE id = ?`, pool.ReservedBytes, timeString(pool.UpdatedAt), pool.ID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) DeleteMemoryPool(ctx context.Context, id string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM memory_pools WHERE id = ?`, id); err != nil {
		return fmt.Errorf("delete memory pool %s: %w", id, err)
	}
	return nil
}

func (s *Store) RecordEvent(ctx context.Context, event model.InstanceEvent) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO instance_events (instance_id, created_at, type, message, payload)
		VALUES (?, ?, ?, ?, ?)
	`, event.InstanceID, timeString(event.CreatedAt), event.Type, event.Message, event.Payload)
	if err != nil {
		return fmt.Errorf("insert instance event: %w", err)
	}
	return nil
}

func (s *Store) ListEvents(ctx context.Context, instanceID string, limit int) ([]model.InstanceEvent, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, instance_id, created_at, type, message, payload
		FROM instance_events
		WHERE instance_id = ?
		ORDER BY created_at DESC
		LIMIT ?
	`, instanceID, limit)
	if err != nil {
		return nil, fmt.Errorf("list events: %w", err)
	}
	defer rows.Close()

	var out []model.InstanceEvent
	for rows.Next() {
		var evt model.InstanceEvent
		var createdAt string
		if err := rows.Scan(&evt.ID, &evt.InstanceID, &createdAt, &evt.Type, &evt.Message, &evt.Payload); err != nil {
			return nil, fmt.Errorf("scan event: %w", err)
		}
		evt.CreatedAt, err = parseTime(createdAt)
		if err != nil {
			return nil, err
		}
		out = append(out, evt)
	}
	return out, rows.Err()
}

func (s *Store) RecordCommand(ctx context.Context, audit model.CommandAudit) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO commands (
			created_at, actor_user, actor_display_name, actor_node, remote_addr, ssh_user,
			command, args_json, allowed, reason, duration_ms, error_text
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		timeString(audit.CreatedAt),
		audit.ActorUser,
		audit.ActorDisplayName,
		audit.ActorNode,
		audit.RemoteAddr,
		audit.SSHUser,
		audit.Command,
		audit.ArgsJSON,
		boolToInt(audit.Allowed),
		audit.Reason,
		audit.DurationMS,
		audit.ErrorText,
	)
	if err != nil {
		return fmt.Errorf("insert command audit: %w", err)
	}
	return nil
}

func (s *Store) RecordAuthz(ctx context.Context, decision model.AuthzDecision) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO authz_decisions (created_at, actor_user, actor_node, remote_addr, action, allowed, reason)
		VALUES (?, ?, ?, ?, ?, ?, ?)
	`,
		timeString(decision.CreatedAt),
		decision.ActorUser,
		decision.ActorNode,
		decision.RemoteAddr,
		decision.Action,
		boolToInt(decision.Allowed),
		decision.Reason,
	)
	if err != nil {
		return fmt.Errorf("insert authz audit: %w", err)
	}
	return nil
}

func (s *Store) CreateIntegration(ctx context.Context, integration model.Integration) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO integrations (
			id, name, kind, target_url, auth_mode, bearer_env, basic_user,
			basic_password_env, headers_json, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		integration.ID,
		integration.Name,
		integration.Kind,
		integration.TargetURL,
		integration.AuthMode,
		integration.BearerEnv,
		integration.BasicUser,
		integration.BasicPasswordEnv,
		integration.HeadersJSON,
		timeString(integration.CreatedAt),
		timeString(integration.UpdatedAt),
	)
	if err != nil {
		return fmt.Errorf("insert integration %s: %w", integration.Name, err)
	}
	return nil
}

func (s *Store) GetIntegrationByName(ctx context.Context, name string) (model.Integration, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, name, kind, target_url, auth_mode, bearer_env, basic_user,
			basic_password_env, headers_json, created_at, updated_at
		FROM integrations
		WHERE name = ?
	`, name)
	return scanIntegration(row.Scan)
}

func (s *Store) ListIntegrations(ctx context.Context) ([]model.Integration, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, name, kind, target_url, auth_mode, bearer_env, basic_user,
			basic_password_env, headers_json, created_at, updated_at
		FROM integrations
		ORDER BY name ASC
	`)
	if err != nil {
		return nil, fmt.Errorf("list integrations: %w", err)
	}
	defer rows.Close()

	var out []model.Integration
	for rows.Next() {
		integration, err := scanIntegration(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, integration)
	}
	return out, rows.Err()
}

func (s *Store) DeleteIntegration(ctx context.Context, name string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM integrations WHERE name = ?`, name); err != nil {
		return fmt.Errorf("delete integration %s: %w", name, err)
	}
	return nil
}

func (s *Store) CountIntegrationBindings(ctx context.Context, integrationID string) (int, error) {
	row := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM instance_integrations WHERE integration_id = ?`, integrationID)
	var count int
	if err := row.Scan(&count); err != nil {
		return 0, fmt.Errorf("count integration bindings: %w", err)
	}
	return count, nil
}

func (s *Store) BindIntegrationToInstance(ctx context.Context, binding model.InstanceIntegrationBinding) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT OR IGNORE INTO instance_integrations (
			instance_id, integration_id, created_at, created_by_user, created_by_node
		) VALUES (?, ?, ?, ?, ?)
	`,
		binding.InstanceID,
		binding.IntegrationID,
		timeString(binding.CreatedAt),
		binding.CreatedByUser,
		binding.CreatedByNode,
	)
	if err != nil {
		return fmt.Errorf("bind integration to instance: %w", err)
	}
	return nil
}

func (s *Store) UnbindIntegrationFromInstance(ctx context.Context, instanceID, integrationID string) error {
	if _, err := s.db.ExecContext(ctx, `
		DELETE FROM instance_integrations
		WHERE instance_id = ? AND integration_id = ?
	`, instanceID, integrationID); err != nil {
		return fmt.Errorf("unbind integration from instance: %w", err)
	}
	return nil
}

func (s *Store) ListInstanceIntegrations(ctx context.Context, instanceID string) ([]model.Integration, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT i.id, i.name, i.kind, i.target_url, i.auth_mode, i.bearer_env, i.basic_user,
			i.basic_password_env, i.headers_json, i.created_at, i.updated_at
		FROM integrations i
		JOIN instance_integrations ii ON ii.integration_id = i.id
		WHERE ii.instance_id = ?
		ORDER BY i.name ASC
	`, instanceID)
	if err != nil {
		return nil, fmt.Errorf("list instance integrations: %w", err)
	}
	defer rows.Close()

	var out []model.Integration
	for rows.Next() {
		integration, err := scanIntegration(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, integration)
	}
	return out, rows.Err()
}

func (s *Store) migrate(ctx context.Context) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS lifecycle_requests (id TEXT PRIMARY KEY, actor TEXT NOT NULL, command TEXT NOT NULL, name TEXT NOT NULL, arguments TEXT NOT NULL, phase TEXT NOT NULL, exit_code INTEGER NOT NULL DEFAULT 0, created_at TEXT NOT NULL);`,
		`CREATE TABLE IF NOT EXISTS orb_cache_stops (request_id TEXT PRIMARY KEY REFERENCES lifecycle_requests(id), start_request_id TEXT NOT NULL, host_boot_id TEXT NOT NULL);`,
		`CREATE TABLE IF NOT EXISTS enrollment_keys (instance_id TEXT PRIMARY KEY, key_id TEXT NOT NULL);`,
		`CREATE TABLE IF NOT EXISTS cleanup_receipts (request_id TEXT PRIMARY KEY REFERENCES lifecycle_requests(id), actor TEXT NOT NULL, receipt TEXT NOT NULL);`,
		`CREATE TABLE IF NOT EXISTS cleanup_fences (instance_id TEXT PRIMARY KEY, request_id TEXT NOT NULL UNIQUE REFERENCES lifecycle_requests(id));`,
		`CREATE TABLE IF NOT EXISTS orb_bootstrap (instance_id TEXT PRIMARY KEY, created_at TEXT NOT NULL, generation INTEGER NOT NULL);`,
		`CREATE TABLE IF NOT EXISTS migrations (instance_id TEXT PRIMARY KEY, token TEXT NOT NULL, target TEXT NOT NULL, was_running INTEGER NOT NULL, phase TEXT NOT NULL);`,
		`CREATE TABLE IF NOT EXISTS pre_copies (job_id TEXT PRIMARY KEY, instance_id TEXT NOT NULL, journal TEXT NOT NULL);`,
		`CREATE UNIQUE INDEX IF NOT EXISTS active_pre_copy ON pre_copies(instance_id) WHERE json_extract(journal,'$.aborting')=0;`,
		// Terminal cutovers release the live fence atomically. Retain the
		// generation tokens for cleanup even if the reply is lost.
		`CREATE TRIGGER IF NOT EXISTS pre_copy_terminal AFTER UPDATE OF phase ON migrations
		WHEN NEW.phase IN ('completed','aborted') BEGIN
			UPDATE pre_copies SET journal=json_set(journal,'$.aborting',json('true'),'$.interval',0,
				'$.completed',json(CASE NEW.phase WHEN 'completed' THEN 'true' ELSE 'false' END))
			WHERE instance_id=NEW.instance_id AND job_id=NEW.token;
		END;`,
		`CREATE TABLE IF NOT EXISTS migration_starts (instance_id TEXT PRIMARY KEY, token TEXT NOT NULL, peer TEXT NOT NULL, login TEXT NOT NULL, imported_at TEXT NOT NULL, expires INTEGER NOT NULL);`,
		`DELETE FROM migration_starts WHERE expires <= unixepoch();`,
		`CREATE TABLE IF NOT EXISTS import_receipts (instance_id TEXT PRIMARY KEY, token TEXT NOT NULL DEFAULT '', source_instance_id TEXT NOT NULL, exported_at TEXT NOT NULL, phase TEXT NOT NULL);`,
		`CREATE TABLE IF NOT EXISTS instances (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL UNIQUE,
			state TEXT NOT NULL,
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL,
			created_by_user TEXT NOT NULL,
			created_by_node TEXT NOT NULL,
			vcpu_count INTEGER NOT NULL DEFAULT 0,
			memory_mib INTEGER NOT NULL DEFAULT 0,
			memory_mode TEXT NOT NULL DEFAULT 'fixed',
			memory_pool_id TEXT NOT NULL DEFAULT '',
			rootfs_size_bytes INTEGER NOT NULL DEFAULT 0,
			rootfs_path TEXT NOT NULL,
			kernel_path TEXT NOT NULL,
			initrd_path TEXT NOT NULL,
			socket_path TEXT NOT NULL,
			log_path TEXT NOT NULL,
			serial_log_path TEXT NOT NULL,
			tap_device TEXT NOT NULL,
			guest_mac TEXT NOT NULL,
			network_cidr TEXT NOT NULL,
			host_addr TEXT NOT NULL,
			guest_addr TEXT NOT NULL,
			gateway_addr TEXT NOT NULL,
			firecracker_pid INTEGER NOT NULL DEFAULT 0,
			tailscale_name TEXT NOT NULL DEFAULT '',
			tailscale_ip TEXT NOT NULL DEFAULT '',
			last_error TEXT NOT NULL DEFAULT '',
			deleted_at TEXT
		);`,
		`CREATE TABLE IF NOT EXISTS ha_operations (
			id TEXT PRIMARY KEY, actor TEXT NOT NULL, resource_id TEXT NOT NULL,
			instance_id TEXT NOT NULL, name TEXT NOT NULL, source TEXT NOT NULL, target TEXT NOT NULL,
			topology TEXT NOT NULL, generation INTEGER NOT NULL, phase TEXT NOT NULL, step TEXT NOT NULL
		);`,
		`CREATE TABLE IF NOT EXISTS ha_bindings (
			name TEXT PRIMARY KEY, instance_id TEXT NOT NULL UNIQUE,
			resource_id TEXT NOT NULL UNIQUE,
			operation_id TEXT NOT NULL UNIQUE REFERENCES ha_operations(id)
		);`,
		`CREATE TRIGGER IF NOT EXISTS ha_bound_instance BEFORE DELETE ON instances
		WHEN EXISTS (SELECT 1 FROM ha_bindings WHERE name=OLD.name OR instance_id=OLD.id)
		BEGIN SELECT RAISE(ABORT, 'HA binding excludes instance deletion'); END;`,
		`CREATE TABLE IF NOT EXISTS memory_pools (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL UNIQUE,
			reserved_bytes INTEGER NOT NULL,
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL,
			created_by_user TEXT NOT NULL,
			created_by_node TEXT NOT NULL
		);`,
		`CREATE TABLE IF NOT EXISTS memory_pool_resizes (
			pool_id TEXT PRIMARY KEY REFERENCES memory_pools(id),
			request_id TEXT NOT NULL UNIQUE,
			size_bytes INTEGER NOT NULL,
			running INTEGER NOT NULL
		);`,
		`CREATE TABLE IF NOT EXISTS instance_events (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			instance_id TEXT NOT NULL,
			created_at TEXT NOT NULL,
			type TEXT NOT NULL,
			message TEXT NOT NULL,
			payload TEXT NOT NULL DEFAULT '',
			FOREIGN KEY(instance_id) REFERENCES instances(id)
		);`,
		`CREATE TABLE IF NOT EXISTS commands (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			created_at TEXT NOT NULL,
			actor_user TEXT NOT NULL,
			actor_display_name TEXT NOT NULL,
			actor_node TEXT NOT NULL,
			remote_addr TEXT NOT NULL,
			ssh_user TEXT NOT NULL,
			command TEXT NOT NULL,
			args_json TEXT NOT NULL,
			allowed INTEGER NOT NULL,
			reason TEXT NOT NULL,
			duration_ms INTEGER NOT NULL,
			error_text TEXT NOT NULL DEFAULT ''
		);`,
		`CREATE TABLE IF NOT EXISTS authz_decisions (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			created_at TEXT NOT NULL,
			actor_user TEXT NOT NULL,
			actor_node TEXT NOT NULL,
			remote_addr TEXT NOT NULL,
			action TEXT NOT NULL,
			allowed INTEGER NOT NULL,
			reason TEXT NOT NULL
		);`,
		`CREATE TABLE IF NOT EXISTS integrations (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL UNIQUE,
			kind TEXT NOT NULL,
			target_url TEXT NOT NULL,
			auth_mode TEXT NOT NULL,
			bearer_env TEXT NOT NULL DEFAULT '',
			basic_user TEXT NOT NULL DEFAULT '',
			basic_password_env TEXT NOT NULL DEFAULT '',
			headers_json TEXT NOT NULL DEFAULT '[]',
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL
		);`,
		`CREATE TABLE IF NOT EXISTS instance_integrations (
			instance_id TEXT NOT NULL,
			integration_id TEXT NOT NULL,
			created_at TEXT NOT NULL,
			created_by_user TEXT NOT NULL,
			created_by_node TEXT NOT NULL,
			PRIMARY KEY (instance_id, integration_id),
			FOREIGN KEY(instance_id) REFERENCES instances(id),
			FOREIGN KEY(integration_id) REFERENCES integrations(id)
		);`,
	}

	for _, stmt := range stmts {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("run migration %q: %w", stmt, err)
		}
	}
	if err := s.ensureColumn(ctx, "ha_operations", "action", "TEXT NOT NULL DEFAULT 'enable'"); err != nil {
		return err
	}
	if err := s.ensureColumn(ctx, "ha_operations", "payload", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return err
	}
	if err := s.ensureColumn(ctx, "ha_operations", "previous_id", "TEXT REFERENCES ha_operations(id)"); err != nil {
		return err
	}
	if err := s.ensureColumn(ctx, "ha_operations", "precopy_identity", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return err
	}
	if err := s.ensureColumn(ctx, "ha_operations", "round", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		return err
	}
	if err := s.ensureColumn(ctx, "ha_operations", "round_data", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return err
	}
	for _, name := range []string{"backup_series_id", "migration_peer", "offsite_binding"} {
		if err := s.ensureColumn(ctx, "import_receipts", name, "TEXT NOT NULL DEFAULT ''"); err != nil {
			return err
		}
	}
	for name, decl := range map[string]string{"offsite_binding": "TEXT NOT NULL DEFAULT ''", "storage": "TEXT NOT NULL DEFAULT ''", "memory_pool_name": "TEXT NOT NULL DEFAULT ''", "fixed_memory": "INTEGER NOT NULL DEFAULT 0", "snapshot_token": "TEXT NOT NULL DEFAULT ''", "return_outcome": "TEXT NOT NULL DEFAULT ''"} {
		if err := s.ensureColumn(ctx, "migrations", name, decl); err != nil {
			return err
		}
	}
	for _, column := range []struct {
		name string
		decl string
	}{
		{name: "vcpu_count", decl: "INTEGER NOT NULL DEFAULT 0"},
		{name: "backup_series_id", decl: "TEXT NOT NULL DEFAULT ''"},
		{name: "memory_mib", decl: "INTEGER NOT NULL DEFAULT 0"},
		{name: "memory_mode", decl: "TEXT NOT NULL DEFAULT 'fixed'"},
		{name: "memory_pool_id", decl: "TEXT NOT NULL DEFAULT ''"},
		{name: "rootfs_size_bytes", decl: "INTEGER NOT NULL DEFAULT 0"},
		{name: "rootfs_pool", decl: "TEXT NOT NULL DEFAULT ''"},
		{name: "rootfs_token", decl: "TEXT NOT NULL DEFAULT ''"},
		{name: "rootfs_move", decl: "TEXT NOT NULL DEFAULT ''"},
		{name: "start_request_id", decl: "TEXT NOT NULL DEFAULT ''"},
		{name: "start_boot_id", decl: "TEXT NOT NULL DEFAULT ''"},
		{name: "stop_save_state", decl: "INTEGER NOT NULL DEFAULT 0"},
		{name: "restore_operation", decl: "TEXT NOT NULL DEFAULT ''"},
		{name: "tailnet_node_id", decl: "TEXT NOT NULL DEFAULT ''"},
		{name: "image", decl: "TEXT NOT NULL DEFAULT ''"},
		{name: "kind", decl: "TEXT NOT NULL DEFAULT 'vm' CHECK (kind IN ('vm', 'orb'))"},
		{name: "guest_network", decl: "TEXT NOT NULL DEFAULT ''"},
		{name: "wazuh_in_place", decl: "INTEGER NOT NULL DEFAULT 0"},
		{name: "stopped_since", decl: "TEXT"},
		{name: "restart_policy", decl: "TEXT NOT NULL DEFAULT ''"},
		{name: "shutdown_seconds", decl: "INTEGER NOT NULL DEFAULT 0"},
		{name: "restart_due", decl: "INTEGER NOT NULL DEFAULT 0"},
		{name: "restart_attempts", decl: "INTEGER NOT NULL DEFAULT 0"},
		{name: "restart_last", decl: "INTEGER NOT NULL DEFAULT 0"},
	} {
		if err := s.ensureColumn(ctx, "instances", column.name, column.decl); err != nil {
			return err
		}
	}
	for _, stmt := range []string{
		`CREATE UNIQUE INDEX IF NOT EXISTS ha_once_per_resource ON ha_operations(resource_id, action)
		WHERE phase <> 'failed' AND action IN ('enable','disable','purge');`,
		`DROP INDEX IF EXISTS ha_active_resource_action;`,
		`DROP INDEX IF EXISTS ha_resource_action;`,
		`CREATE TABLE IF NOT EXISTS ha_standbys (
			resource_id TEXT PRIMARY KEY REFERENCES ha_bindings(resource_id),
			network_cidr TEXT NOT NULL UNIQUE, guest_mac TEXT NOT NULL COLLATE NOCASE UNIQUE,
			tailnet_node_id TEXT UNIQUE, backup_series TEXT NOT NULL UNIQUE
		);`,
		// Only MaterializeHA can consume the standby claim before inserting
		// the row. Other writers see either the claim or the instance.
		`CREATE TRIGGER IF NOT EXISTS ha_reserved_instance_v2 BEFORE INSERT ON instances
		WHEN EXISTS (SELECT 1 FROM ha_bindings b WHERE (b.name=NEW.name OR b.instance_id=NEW.id)
			AND NOT (b.name=NEW.name AND b.instance_id=NEW.id AND NEW.state='stopped' AND NEW.kind='vm'
			AND EXISTS (SELECT 1 FROM ha_operations WHERE id=b.operation_id AND phase='running'
				AND ((action='switch' AND step='prepared') OR (action='takeover' AND step='promoting')))
			AND NOT EXISTS (SELECT 1 FROM ha_standbys WHERE resource_id=b.resource_id)))
		BEGIN SELECT RAISE(ABORT, 'HA reservation excludes instance creation'); END;`,
		`DROP TRIGGER IF EXISTS ha_reserved_instance;`,
		`DROP TRIGGER IF EXISTS ha_reserved_name;`,
		`CREATE TRIGGER IF NOT EXISTS ha_retired_standby BEFORE UPDATE OF state ON instances
		WHEN OLD.state='deleted' AND NEW.state<>'deleted' AND EXISTS (
			SELECT 1 FROM ha_operations d JOIN ha_operations p ON p.id=d.previous_id
			WHERE d.instance_id=OLD.id AND d.name=OLD.name AND d.action='disable'
			AND d.phase='completed' AND d.step='retired' AND p.step='standby')
		BEGIN SELECT RAISE(ABORT, 'cannot revive retired HA standby'); END;`,
		`CREATE TRIGGER IF NOT EXISTS ha_release_standby AFTER DELETE ON ha_bindings
		BEGIN DELETE FROM ha_standbys WHERE resource_id=OLD.resource_id; END;`,
		`CREATE TRIGGER IF NOT EXISTS ha_standby_conflict BEFORE INSERT ON ha_standbys
		WHEN EXISTS (SELECT 1 FROM instances WHERE state <> 'deleted' AND (
			network_cidr=NEW.network_cidr OR guest_mac=NEW.guest_mac COLLATE NOCASE OR
			tailnet_node_id=NEW.tailnet_node_id OR COALESCE(NULLIF(backup_series_id,''),id)=NEW.backup_series))
		BEGIN SELECT RAISE(ABORT, 'HA standby conflicts with local instance'); END;`,
		`CREATE TRIGGER IF NOT EXISTS ha_reserved_identity BEFORE INSERT ON instances
		WHEN EXISTS (SELECT 1 FROM ha_standbys WHERE network_cidr=NEW.network_cidr OR guest_mac=NEW.guest_mac OR
			tailnet_node_id=NEW.tailnet_node_id OR backup_series=COALESCE(NULLIF(NEW.backup_series_id,''),NEW.id))
		BEGIN SELECT RAISE(ABORT, 'HA standby excludes instance creation'); END;`,
		`CREATE TRIGGER IF NOT EXISTS ha_reserved_identity_update BEFORE UPDATE OF network_cidr,guest_mac,tailnet_node_id,backup_series_id ON instances
		WHEN EXISTS (SELECT 1 FROM ha_standbys WHERE network_cidr=NEW.network_cidr OR guest_mac=NEW.guest_mac OR
			tailnet_node_id=NEW.tailnet_node_id OR backup_series=COALESCE(NULLIF(NEW.backup_series_id,''),NEW.id))
		BEGIN SELECT RAISE(ABORT, 'HA standby excludes instance update'); END;`,
		// Track state transitions centrally, including runtime reconciliation and
		// imports. Metadata-only updates must not extend the retention period.
		`CREATE TRIGGER IF NOT EXISTS instances_stopped_insert AFTER INSERT ON instances
		WHEN NEW.state = 'stopped' BEGIN
			UPDATE instances SET stopped_since = NEW.updated_at WHERE id = NEW.id;
		END;`,
		`CREATE TRIGGER IF NOT EXISTS instances_stopped_update AFTER UPDATE OF state ON instances
		WHEN OLD.state != NEW.state BEGIN
			UPDATE instances SET stopped_since = CASE WHEN NEW.state = 'stopped' THEN NEW.updated_at ELSE NULL END
			WHERE id = NEW.id;
		END;`,
		`CREATE TRIGGER IF NOT EXISTS instances_restart_ready AFTER UPDATE OF state ON instances
		WHEN NEW.state='ready' AND NEW.restart_due<>0 BEGIN
			UPDATE instances SET restart_due=0 WHERE id=NEW.id;
		END;`,
		`CREATE INDEX IF NOT EXISTS idx_instance_integrations_integration_id
			ON instance_integrations (integration_id)
		;`,
		`CREATE INDEX IF NOT EXISTS idx_instances_memory_pool_id
			ON instances (memory_pool_id)
		;`,
	} {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("run migration %q: %w", stmt, err)
		}
	}
	// Legacy records have no reliable stop timestamp. Give them a full retention
	// period from the upgrade rather than guessing from mutable metadata.
	if _, err := s.db.ExecContext(ctx, `UPDATE instances SET stopped_since = ? WHERE state = 'stopped' AND stopped_since IS NULL`, timeString(time.Now().UTC())); err != nil {
		return err
	}
	return nil
}

// StoppedSince returns zero unless this incarnation is still stopped.
// Callers performing lifecycle work must hold the instance lock when checking.
func (s *Store) StoppedSince(ctx context.Context, id string) (time.Time, error) {
	var value sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT stopped_since FROM instances WHERE id = ? AND state = 'stopped' AND firecracker_pid = 0 AND deleted_at IS NULL`, id).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !value.Valid) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	return parseTime(value.String)
}

func (s *Store) ensureColumn(ctx context.Context, table, column, decl string) error {
	exists, err := s.hasColumn(ctx, table, column)
	if err != nil {
		return err
	}
	if exists {
		return nil
	}
	stmt := fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", table, column, decl)
	if _, err := s.db.ExecContext(ctx, stmt); err != nil {
		return fmt.Errorf("add %s.%s: %w", table, column, err)
	}
	return nil
}

func (s *Store) hasColumn(ctx context.Context, table, column string) (bool, error) {
	rows, err := s.db.QueryContext(ctx, fmt.Sprintf("PRAGMA table_info(%s)", table))
	if err != nil {
		return false, fmt.Errorf("inspect %s columns: %w", table, err)
	}
	defer rows.Close()

	for rows.Next() {
		var (
			cid      int
			name     string
			declType string
			notNull  int
			defaultV sql.NullString
			pk       int
		)
		if err := rows.Scan(&cid, &name, &declType, &notNull, &defaultV, &pk); err != nil {
			return false, fmt.Errorf("scan %s columns: %w", table, err)
		}
		if name == column {
			return true, nil
		}
	}
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("iterate %s columns: %w", table, err)
	}
	return false, nil
}

func scanInstance(scan func(dest ...any) error) (model.Instance, error) {
	var inst model.Instance
	var createdAt string
	var updatedAt string
	var deletedAt sql.NullString
	if err := scan(
		&inst.ID,
		&inst.BackupSeriesID,
		&inst.Name,
		&inst.State,
		&createdAt,
		&updatedAt,
		&inst.CreatedByUser,
		&inst.CreatedByNode,
		&inst.VCPUCount,
		&inst.MemoryMiB,
		&inst.MemoryMode,
		&inst.MemoryPoolID,
		&inst.RootFSSizeBytes,
		&inst.RootFSBinding.Pool, &inst.RootFSBinding.Token, &inst.RootFSMove,
		&inst.RootFSPath,
		&inst.KernelPath,
		&inst.InitrdPath,
		&inst.SocketPath,
		&inst.LogPath,
		&inst.SerialLogPath,
		&inst.TapDevice,
		&inst.GuestMAC,
		&inst.NetworkCIDR,
		&inst.HostAddr,
		&inst.GuestAddr,
		&inst.GatewayAddr,
		&inst.FirecrackerPID,
		&inst.TailscaleName,
		&inst.TailscaleIP,
		&inst.LastError,
		&deletedAt,
		&inst.StartRequestID, &inst.StartBootID, &inst.TailnetNodeID, &inst.Image, &inst.Kind, &inst.GuestNetwork, &inst.StopSaveState,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.Instance{}, err
		}
		return model.Instance{}, fmt.Errorf("scan instance: %w", err)
	}
	if !inst.RootFSBinding.Valid() || inst.RootFSBinding.Managed() && inst.KindName() != model.KindVM {
		return model.Instance{}, fmt.Errorf("invalid rootfs binding for %q", inst.Name)
	}
	var err error
	inst.CreatedAt, err = parseTime(createdAt)
	if err != nil {
		return model.Instance{}, err
	}
	inst.UpdatedAt, err = parseTime(updatedAt)
	if err != nil {
		return model.Instance{}, err
	}
	if deletedAt.Valid {
		t, err := parseTime(deletedAt.String)
		if err != nil {
			return model.Instance{}, err
		}
		inst.DeletedAt = &t
	}
	normalizeInstanceMemory(&inst)
	return inst, nil
}

func scanMemoryPool(scan func(dest ...any) error) (model.MemoryPool, error) {
	var pool model.MemoryPool
	var createdAt string
	var updatedAt string
	if err := scan(
		&pool.ID,
		&pool.Name,
		&pool.ReservedBytes,
		&createdAt,
		&updatedAt,
		&pool.CreatedByUser,
		&pool.CreatedByNode,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.MemoryPool{}, err
		}
		return model.MemoryPool{}, fmt.Errorf("scan memory pool: %w", err)
	}
	var err error
	pool.CreatedAt, err = parseTime(createdAt)
	if err != nil {
		return model.MemoryPool{}, err
	}
	pool.UpdatedAt, err = parseTime(updatedAt)
	if err != nil {
		return model.MemoryPool{}, err
	}
	return pool, nil
}

func normalizeInstanceMemory(inst *model.Instance) {
	if inst == nil {
		return
	}
	inst.MemoryMode = model.NormalizeMemoryMode(inst.MemoryMode)
	if inst.MemoryMode != model.MemoryModePool {
		inst.MemoryPoolID = ""
	}
}

func scanIntegration(scan func(dest ...any) error) (model.Integration, error) {
	var integration model.Integration
	var createdAt string
	var updatedAt string
	if err := scan(
		&integration.ID,
		&integration.Name,
		&integration.Kind,
		&integration.TargetURL,
		&integration.AuthMode,
		&integration.BearerEnv,
		&integration.BasicUser,
		&integration.BasicPasswordEnv,
		&integration.HeadersJSON,
		&createdAt,
		&updatedAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.Integration{}, err
		}
		return model.Integration{}, fmt.Errorf("scan integration: %w", err)
	}
	var err error
	integration.CreatedAt, err = parseTime(createdAt)
	if err != nil {
		return model.Integration{}, err
	}
	integration.UpdatedAt, err = parseTime(updatedAt)
	if err != nil {
		return model.Integration{}, err
	}
	return integration, nil
}

func parseTime(v string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339Nano, v)
	if err != nil {
		return time.Time{}, fmt.Errorf("parse timestamp %q: %w", v, err)
	}
	return t, nil
}

func timeString(t time.Time) string {
	if t.IsZero() {
		t = time.Now().UTC()
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func nullableTime(t *time.Time) any {
	if t == nil || t.IsZero() {
		return nil
	}
	return timeString(*t)
}

func boolToInt(v bool) int {
	if v {
		return 1
	}
	return 0
}
