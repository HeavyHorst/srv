package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/netip"
	"slices"
	"strings"
	"time"

	"srv/internal/config"
	"srv/internal/model"
	"srv/internal/provision"
)

type haDisk struct {
	SourceRead  int64  `json:"source_read_bytes,omitempty"`
	TargetWrite int64  `json:"max_target_write_bytes,omitempty"`
	TargetRead  int64  `json:"target_readback_bytes,omitempty"`
	ID          string `json:"id"`
	Storage     string `json:"storage"`
	SizeBytes   int64  `json:"size_bytes"`
}

type haReport struct {
	PreCopy     bool   `json:"pre_copy,omitempty"`
	LocalIO     string `json:"local_io_limit,omitempty"`
	Replication string `json:"drbd_sync_limit,omitempty"`
	instanceID  string
	Name        string           `json:"name,omitempty"`
	Source      string           `json:"source"`
	Target      string           `json:"target,omitempty"`
	Witness     string           `json:"witness"`
	Volumes     []haDisk         `json:"volumes,omitempty"`
	Downtime    string           `json:"downtime,omitempty"`
	Nodes       [3]haObservation `json:"nodes"`
	Blockers    []string         `json:"blockers"`
	Warnings    []string         `json:"warnings,omitempty"`
}

func haAdminOnly(args []string) bool { return len(args) != 3 || args[1] != "status" }

// Keep the operator's stderr, but do not persist arbitrary runner or peer
// diagnostics in the generic SSH command audit's ErrorText.
func haCommandResult(result commandResult, err error) (commandResult, error) {
	if err != nil {
		err = errors.New(haErrorReason(err))
	}
	return result, err
}

func (a *App) cmdHA(ctx context.Context, actor model.Actor, req commandRequest) (commandResult, error) {
	args := req.args
	if len(args) > 1 && (args[1] == "sync" || args[1] == "commit" || args[1] == "abort" ||
		(args[1] == "plan" || args[1] == "enable" || args[1] == "disable") && slices.Contains(args, "--pre-copy")) {
		if !a.isAdmin(actor) || actor.UserLogin == "" || req.via != "" || a.cfg.HA == nil || a.cfg.IsWitness() || a.haMaintenance {
			return commandFailure(1, errors.New("HA pre-copy requires direct administrator access on a data host"))
		}
		return haCommandResult(a.cmdHAPreCopy(ctx, actor.UserLogin, req))
	}
	if len(args) > 1 && args[1] == "rejoin" {
		if !a.isAdmin(actor) || req.via != "" || a.cfg.HA == nil || a.cfg.IsWitness() || a.haMaintenance || a.cfg.HA.ManagementNodeID == "" {
			return commandFailure(1, errors.New("HA rejoin requires direct administrator access on the surviving data host with fencing configured"))
		}
		return haCommandResult(a.cmdHARejoin(ctx, actor.UserLogin, req))
	}
	if len(args) > 1 && args[1] == "takeover" {
		if !a.isAdmin(actor) || req.via != "" {
			return commandFailure(1, errors.New("HA takeover requires direct administrator access"))
		}
		return haCommandResult(a.cmdHATakeover(ctx, actor.UserLogin, req))
	}
	if len(args) > 1 && (args[1] == "enable" || args[1] == "disable" || args[1] == "purge" || args[1] == "switch" || args[1] == "recover") {
		if !a.isAdmin(actor) {
			return commandFailure(1, errors.New("HA changes require admin access"))
		}
		op, err := a.changeHA(ctx, actor.UserLogin, args)
		if err != nil {
			return haCommandResult(commandFailure(1, err))
		}
		return haOperationResult(req, op)
	}
	plan := len(args) == 5 && args[1] == "plan" && args[3] == "--to"
	operation := len(args) == 3 && args[1] == "operation"
	if !plan && !operation && !((len(args) == 2 || len(args) == 3) && args[1] == "status") {
		return commandFailure(2, errors.New("usage: ha status [NAME] | ha plan NAME --to HOST | ha operation ID"))
	}
	if haAdminOnly(args) && !a.isAdmin(actor) {
		return commandFailure(1, errors.New("HA planning and host inventory require admin access"))
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if operation {
		op, err := a.store.HAOperation(ctx, args[2])
		if err != nil {
			return commandFailure(1, err)
		}
		return haOperationResult(req, op)
	}
	r := haReport{Source: a.cfg.Hostname, Blockers: []string{}}
	h := a.cfg.HA
	if !plan && len(args) == 3 {
		inst, err := a.lookupVisibleInstance(ctx, actor, args[2])
		if errors.Is(err, sql.ErrNoRows) && a.isAdmin(actor) {
			// A new standby has a binding before its first local VM record.
			if op, lookupErr := a.store.HAForName(ctx, args[2]); lookupErr == nil {
				return a.haBindingStatus(ctx, req, op, "not_materialized")
			}
		}
		if err != nil {
			return commandFailure(1, err)
		}
		if inst.KindName() != model.KindVM {
			return commandFailure(1, errors.New("HA requires a VM"))
		}
		id, err := a.store.HAReservation(ctx, inst.Name)
		if err != nil {
			return commandFailure(1, err)
		}
		phase := "unbound"
		if id != "" {
			op, err := a.store.HAOperation(ctx, id)
			if err != nil {
				return commandFailure(1, err)
			}
			return a.haBindingStatus(ctx, req, op, string(inst.State))
		}
		if req.format == outputFormatJSON {
			return jsonResult(map[string]any{"name": inst.Name, "configured": h != nil, "phase": phase})
		}
		return commandResult{stdout: fmt.Sprintf("%s: %s (HA configured: %t)\n", inst.Name, phase, h != nil)}, nil
	}
	if h == nil {
		return commandFailure(1, errors.New("HA is not configured; set SRV_HA_FILE"))
	}
	r.Witness = h.Witness.Name
	if plan {
		r.Name, r.Target, r.Downtime = args[2], args[4], "unknown"
		if r.Target == r.Source || r.Target != h.Data[0].Name && r.Target != h.Data[1].Name {
			return commandFailure(2, errors.New("--to must name the other HA data host"))
		}
		if err := a.planHASource(ctx, &r); err != nil {
			return commandFailure(1, err)
		}
	}
	r.Nodes = a.haInventory(ctx, r.Name)
	r.checkNodes()
	r.checkResources(h)
	if req.format == outputFormatJSON {
		return jsonResult(r)
	}
	return commandResult{stdout: r.text()}, nil
}

func (a *App) planHASource(ctx context.Context, r *haReport) error {
	unlock := a.acquireInstance(r.Name, false)
	if unlock == nil {
		r.Blockers = append(r.Blockers, "instance_busy")
		return nil
	}
	defer unlock()
	inst, err := a.store.GetInstance(ctx, r.Name)
	if err != nil {
		return err
	}
	if inst.KindName() != model.KindVM {
		return errors.New("HA requires a VM")
	}
	r.instanceID = inst.ID
	volumes, blockers := a.provisioner.HAPlanDisks(ctx, inst)
	r.Blockers = append(r.Blockers, blockers...)
	return r.sizeDisks(volumes)
}

func (r *haReport) sizeDisks(volumes []provision.VolumeInfo) error {
	for i, v := range volumes {
		if v.SizeBytes <= 0 || v.SizeBytes%512 != 0 {
			return errors.New("invalid HA disk size")
		}
		d := haDisk{ID: v.ID, SizeBytes: v.SizeBytes, Storage: v.Block.Storage}
		if r.PreCopy {
			d.SourceRead, d.TargetWrite, d.TargetRead = v.SizeBytes, v.SizeBytes, v.SizeBytes
		}
		if i == 0 {
			d.ID = "@rootfs"
		}
		if v.Block.Device != "" {
			d.Storage = "raw"
		} else if d.Storage == "" {
			d.Storage = "btrfs"
		}
		r.Volumes = append(r.Volumes, d)
	}
	return nil
}

// LVM rounds each LV separately. The two hosts need not have the same geometry.
func (r *haReport) estimate(unit int64) (int64, bool) {
	if unit <= 0 {
		return 0, false
	}
	var total int64
	for _, disk := range r.Volumes {
		reserve := (16 << 20) + disk.SizeBytes/1024
		if math.MaxInt64-reserve < disk.SizeBytes {
			return 0, false
		}
		units := (disk.SizeBytes+reserve-1)/unit + 1
		if units > (math.MaxInt64-total)/unit {
			return 0, false
		}
		total += units * unit
	}
	return total, true
}

func (r *haReport) checkNodes() {
	for i := range r.Nodes {
		n := &r.Nodes[i]
		if n.Error != "" {
			r.Blockers = append(r.Blockers, n.Host+":"+n.Error)
			continue
		}
		if r.Target == "" {
			continue
		}
		if n.NameTaken != nil && *n.NameTaken && (n.RetainedID == "" || n.RetainedID != r.instanceID) {
			r.Blockers = append(r.Blockers, n.Host+":name_taken")
		}
		if n.Host != r.Witness {
			if !n.WitnessFirst {
				r.Blockers = append(r.Blockers, n.Host+":missing_witness_first")
			}
			if !n.PoolAdmission {
				r.Blockers = append(r.Blockers, n.Host+":missing_pool_admission")
			}
			var ok bool
			n.RequiredBytes, ok = r.estimate(n.AllocationUnit)
			if !ok {
				r.Blockers = append(r.Blockers, n.Host+":invalid_capacity")
			} else if n.FreeBytes < n.RequiredBytes {
				r.Blockers = append(r.Blockers, n.Host+":insufficient_space")
			}
		}
		if n.FreePorts < 1 {
			r.Blockers = append(r.Blockers, n.Host+":no_free_port")
		}
		if n.FreeMinors < len(r.Volumes) {
			r.Blockers = append(r.Blockers, n.Host+":insufficient_minors")
		}
	}
}

// Compare observed resources with the configured three-node layout. These
// may be unrelated resources, so discrepancies never establish VM ownership.
func (r *haReport) checkResources(h *config.HA) {
	ips := [3]string{h.Data[0].ReplicationIP, h.Data[1].ReplicationIP, h.Witness.ReplicationIP}
	for i, ip := range ips {
		ips[i] = netip.MustParseAddr(ip).String()
	}
	disks := [3]string{"UpToDate", "UpToDate", "Diskless"}
	seen := make(map[string]map[int]uint8)
	for id, n := range r.Nodes {
		for _, res := range n.Resources {
			prefix := n.Host + ":" + res.Name + ":"
			if seen[res.Name] == nil {
				seen[res.Name] = make(map[int]uint8)
			}
			if len(res.Volumes) == 0 {
				r.Warnings = append(r.Warnings, prefix+"no_volumes")
			}
			if res.Suspended != "no" {
				r.Warnings = append(r.Warnings, prefix+"suspended")
			}
			wrong := len(res.Connections) != 2 || len(res.Paths) != 2
			disconnected := false
			for peer, ip := range ips {
				if peer == id {
					continue
				}
				wrong = wrong || res.Connections[peer] == "" || len(res.Paths[peer]) == 0
				for _, path := range res.Paths[peer] {
					wrong = wrong || path.Local != ips[id] || path.Peer != ip
				}
				disconnected = disconnected || res.Connections[peer] != "Connected"
			}
			if wrong {
				r.Warnings = append(r.Warnings, prefix+"wrong_peers")
			} else if disconnected {
				r.Warnings = append(r.Warnings, prefix+"disconnected")
			}
			for _, v := range res.Volumes {
				seen[res.Name][v.Number] |= 1 << id
				if v.Quorum != "yes" || v.Disk != disks[id] {
					r.Warnings = append(r.Warnings, fmt.Sprintf("%s%d:disk_or_quorum", prefix, v.Number))
				}
				for peer, disk := range disks {
					if peer != id && (v.Peers[peer].Disk != disk || v.Peers[peer].Replication != "Established") {
						r.Warnings = append(r.Warnings, fmt.Sprintf("%s%d:peer_%d_not_synced", prefix, v.Number, peer))
					}
				}
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(seen)) {
		for _, number := range slices.Sorted(maps.Keys(seen[name])) {
			if seen[name][number] != 0b111 {
				r.Warnings = append(r.Warnings, fmt.Sprintf("%s:%d:incomplete_volume_set", name, number))
			}
		}
	}
}

func (r haReport) text() string {
	var b strings.Builder
	if r.Target != "" {
		fmt.Fprintf(&b, "%s: %s -> %s (downtime %s)\n", r.Name, r.Source, r.Target, r.Downtime)
		for _, d := range r.Volumes {
			fmt.Fprintf(&b, "  %s: %s, %d bytes\n", d.ID, d.Storage, d.SizeBytes)
			if r.PreCopy {
				fmt.Fprintf(&b, "    source read %d, target write up to %d, readback %d bytes\n", d.SourceRead, d.TargetWrite, d.TargetRead)
			}
		}
		if r.PreCopy {
			fmt.Fprintf(&b, "Pre-copy plan. Local I/O limit: %s. DRBD sync limit: %s.\n", r.LocalIO, r.Replication)
		}
	}
	fmt.Fprintf(&b, "Witness: %s\n", r.Witness)
	fmt.Fprintln(&b, "Port and minor counts reflect active use only; inactive configurations are not checked.")
	for _, n := range r.Nodes {
		if n.Error != "" {
			fmt.Fprintf(&b, "%s: unknown (%s)\n", n.Host, n.Error)
			continue
		}
		fmt.Fprintf(&b, "%s: DRBD %s, %d free ports, %d free minors", n.Host, n.Version, n.FreePorts, n.FreeMinors)
		if n.Pool != "" {
			fmt.Fprintf(&b, ", pool %s: %d bytes free", n.Pool, n.FreeBytes)
			if n.RequiredBytes > 0 {
				fmt.Fprintf(&b, ", estimated %d bytes required", n.RequiredBytes)
			}
		}
		fmt.Fprintf(&b, ", observed %s\n", n.ObservedAt.Format(time.RFC3339))
		for _, resource := range n.Resources {
			fmt.Fprintf(&b, "  %s: %s suspended=%s links=%v\n", resource.Name, resource.Role, resource.Suspended, resource.Connections)
			for _, v := range resource.Volumes {
				fmt.Fprintf(&b, "    volume %d minor=%d disk=%s quorum=%s peers=%v\n", v.Number, v.Minor, v.Disk, v.Quorum, v.Peers)
			}
		}
	}
	if len(r.Warnings) > 0 {
		fmt.Fprintln(&b, "Inventory warnings:", strings.Join(r.Warnings, ", "))
	}
	if len(r.Blockers) > 0 {
		fmt.Fprintln(&b, "Blockers:", strings.Join(r.Blockers, ", "))
	} else if r.Target != "" {
		fmt.Fprintln(&b, "No planning blockers found. No resources reserved.")
	}
	return b.String()
}
