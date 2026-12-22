package store

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"net/netip"

	"srv/internal/model"
)

// HAStandbyIdentity contains the guest claims not covered by ha_bindings.
type HAStandbyIdentity struct {
	CIDR         string `json:"cidr"`
	MAC          string `json:"mac"`
	TailnetNode  string `json:"tailnet_node"`
	BackupSeries string `json:"backup_series"`
}

func (i HAStandbyIdentity) valid() bool {
	p, err := netip.ParsePrefix(i.CIDR)
	mac, macErr := net.ParseMAC(i.MAC)
	return err == nil && p.Addr().Is4() && p.Bits() == 30 && p == p.Masked() &&
		macErr == nil && len(mac) == 6 && mac.String() == i.MAC && i.BackupSeries != ""
}

func (i HAStandbyIdentity) reserve(ctx context.Context, tx *sql.Tx, resource string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO ha_standbys(resource_id,network_cidr,guest_mac,tailnet_node_id,backup_series)
		VALUES(?,?,?,NULLIF(?,''),?)`, resource, i.CIDR, i.MAC, i.TailnetNode, i.BackupSeries)
	return err
}

func (i HAStandbyIdentity) check(ctx context.Context, tx *sql.Tx, operation string) error {
	var ok int
	return tx.QueryRowContext(ctx, `SELECT 1 FROM ha_bindings JOIN ha_standbys USING(resource_id)
		WHERE operation_id=?1 AND network_cidr=?2 AND guest_mac=?3 AND tailnet_node_id IS NULLIF(?4,'') AND backup_series=?5
		UNION ALL SELECT 1 FROM ha_bindings b JOIN instances i ON i.id=b.instance_id AND i.name=b.name
		JOIN ha_operations o ON o.id=b.operation_id AND o.action='enable' AND o.previous_id IS NOT NULL
		WHERE b.operation_id=?1 AND i.network_cidr=?2 AND i.guest_mac=?3 AND i.tailnet_node_id=?4
		AND COALESCE(NULLIF(i.backup_series_id,''),i.id)=?5 AND i.kind='vm' AND i.state='stopped'
		AND i.firecracker_pid=0 AND i.deleted_at IS NULL`,
		operation, i.CIDR, i.MAC, i.TailnetNode, i.BackupSeries).Scan(&ok)
}

func (op HAOperation) CanMaterializeHA() bool {
	return op.Phase == "running" && (op.Action == "switch" && op.Step == "prepared" || op.Action == "takeover" && op.Step == "promoting")
}

// MaterializeHA converts the peer reservation to a stopped local VM without
// releasing ha_bindings. Paths must be local. A replay or return switch must
// never replace an existing VM's local storage or runtime configuration.
func (s *Store) MaterializeHA(ctx context.Context, op HAOperation, inst model.Instance, policy VMPolicy) error {
	if !op.CanMaterializeHA() ||
		inst.ID != op.InstanceID || inst.Name != op.Name || inst.KindName() != model.KindVM ||
		inst.State != model.StateStopped || inst.FirecrackerPID != 0 || inst.DeletedAt != nil ||
		inst.StartRequestID != "" || inst.StartBootID != "" || inst.StopSaveState {
		return errors.New("invalid HA materialization")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `DELETE FROM ha_standbys WHERE resource_id=? AND network_cidr=? AND guest_mac=?
		AND tailnet_node_id IS NULLIF(?,'') AND backup_series=?`, op.ResourceID, inst.NetworkCIDR, inst.GuestMAC, inst.TailnetNodeID, inst.BackupSeries())
	if err != nil {
		return err
	}
	current, err := readHA(tx.QueryRowContext(ctx, selectHA+`WHERE id=(SELECT operation_id FROM ha_bindings WHERE resource_id=? AND name=? AND instance_id=?)`, op.ResourceID, op.Name, op.InstanceID))
	if err != nil {
		return err
	}
	if current != op {
		return errors.New("stale HA materialization")
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		var ok int
		return tx.QueryRowContext(ctx, `SELECT 1 FROM instances WHERE id=? AND name=? AND kind='vm' AND state='stopped'
			AND firecracker_pid=0 AND deleted_at IS NULL AND network_cidr=? AND guest_mac=? AND tailnet_node_id=?
			AND COALESCE(NULLIF(backup_series_id,''),id)=?`, inst.ID, inst.Name, inst.NetworkCIDR, inst.GuestMAC, inst.TailnetNodeID, inst.BackupSeries()).Scan(&ok)
	}
	if err := insertInstance(ctx, tx, inst); err != nil {
		return err
	}
	if err := setVMPolicy(ctx, tx, inst.ID, policy); err != nil {
		return err
	}
	return tx.Commit()
}

// UsedNetworks is an allocation hint. The insert triggers still arbitrate
// reservations made between choosing a subnet and creating the instance.
func (s *Store) UsedNetworks(ctx context.Context) (map[string]struct{}, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT network_cidr FROM instances WHERE state <> 'deleted'
		UNION ALL SELECT network_cidr FROM ha_standbys`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	used := make(map[string]struct{})
	for rows.Next() {
		var cidr string
		if err := rows.Scan(&cidr); err != nil {
			return nil, err
		}
		used[cidr] = struct{}{}
	}
	return used, rows.Err()
}
