package store

import (
	"context"
	"database/sql"
	"net"
	"net/netip"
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
		WHERE operation_id=? AND network_cidr=? AND guest_mac=? AND tailnet_node_id IS NULLIF(?,'') AND backup_series=?`,
		operation, i.CIDR, i.MAC, i.TailnetNode, i.BackupSeries).Scan(&ok)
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
