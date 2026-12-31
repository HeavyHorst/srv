package service

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"reflect"
	"strings"
	"sync"
	"time"

	gssh "github.com/gliderlabs/ssh"

	"srv/internal/config"
	"srv/internal/front"
	"srv/internal/vmrunner"
)

type haObservation struct {
	receipts       map[string]vmrunner.HAReceipt
	Host           string                `json:"host"`
	Maintenance    bool                  `json:"maintenance,omitempty"`
	ObservedAt     time.Time             `json:"observed_at"`
	Version        string                `json:"drbd_version"`
	WitnessFirst   bool                  `json:"witness_first,omitempty"`
	PoolAdmission  bool                  `json:"pool_admission,omitempty"`
	Pool           string                `json:"pool,omitempty"`
	FreeBytes      int64                 `json:"free_bytes"`
	AllocationUnit int64                 `json:"allocation_unit,omitempty"`
	RequiredBytes  int64                 `json:"estimated_bytes,omitempty"`
	FreePorts      int                   `json:"free_ports"`
	FreeMinors     int                   `json:"free_minors"`
	NameTaken      *bool                 `json:"name_taken,omitempty"`
	RetainedID     string                `json:"retained_instance_id,omitempty"`
	Resources      []vmrunner.HAResource `json:"resources"`
	Error          string                `json:"error,omitempty"`
}

func haTopology(h *config.HA) string {
	return h.Digest()
}

// A runner can support monitoring without enforcing pool admission.
func (a *App) requireHAPoolAdmission(ctx context.Context, node int) error {
	inv, err := vmrunner.NewClient(a.cfg.VMRunnerSocketPath).HAInventory(ctx, a.cfg.HA.Data[node].Pool)
	if err != nil || !inv.PoolAdmission {
		return errors.Join(err, errors.New("HA runner lacks pool admission"))
	}
	return nil
}

func (a *App) admitHAHandoff(ctx context.Context, node int) error {
	if err := a.requireHAPoolAdmission(ctx, node); err != nil {
		return err
	}
	return a.admitHAReplica(ctx, node)
}

// Check existing commitments against a fresh sample, never the monitor cache.
func (a *App) admitHAReplica(ctx context.Context, node int) error {
	r, err := vmrunner.NewClient(a.cfg.VMRunnerSocketPath).PoolReport(ctx)
	if err != nil {
		return err
	}
	target := r.Aliases[a.cfg.HA.Data[node].Pool]
	if target == "" || time.Since(r.Measured).Abs() > 30*time.Second {
		return errors.New("missing or stale HA replica pool observation")
	}
	vg, _, _ := strings.Cut(target, "/")
	return r.Pools[target].Admit(r.Groups[vg])
}

func (a *App) checkHAReplica(ctx context.Context, q vmrunner.HARequest) error {
	source := q.Set.Source
	if a.cfg.HA == nil || source < 0 || source > 1 || a.cfg.HA.Data[source].Name != a.cfg.Hostname {
		return errors.New("invalid HA capture source")
	}
	if q.PreCopy != nil {
		// The private return candidate does not displace the standby until commit.
		q.OperationID, q.PreCopy = q.PreCopy.Previous, nil
	}
	q.Action = "replica-check"
	probe, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	r, err := a.callHA(probe, 1-source, haBinding{Request: q})
	if err != nil || r.Step != "replica-ready" || r.Previous != q.OperationID || !reflect.DeepEqual(r.Set, q.Set) {
		return errors.Join(err, errors.New("HA peer replication capacity unconfirmed"))
	}
	return nil
}

func haFree(first, last int, used []int) int {
	busy := make(map[int]bool)
	for _, n := range used {
		if n >= first && n <= last {
			busy[n] = true
		}
	}
	return last - first + 1 - len(busy)
}

// Only the configured data nodes can ask for inventory. No forwarded actors,
// user-supplied pools or VM identifiers on the witness.
func (a *App) handleHAInventory(s gssh.Session, args []string) {
	code := 1
	defer func() {
		a.log.Info("HA inventory request", "remote", s.RemoteAddr().String(), "exit", code)
		_ = s.Exit(code)
	}()
	h := a.cfg.HA
	if h == nil || len(args) < 2 || len(args) > 3 || args[0] != "ha-inventory-v1" || args[1] != haTopology(h) || rejectPTY(s, args[0]) != nil {
		return
	}
	var name string
	if len(args) == 3 {
		if a.cfg.IsWitness() || len(args[2]) == 0 || len(args[2]) > 63 {
			return
		}
		name = args[2]
	}
	ctx, cancel := context.WithTimeout(s.Context(), 15*time.Second)
	defer cancel()
	who, err := a.localAPI.WhoIs(ctx, s.RemoteAddr().String())
	if err != nil || who == nil || who.Node == nil || who.Node.StableID == "" {
		return
	}
	for _, peer := range h.Data {
		if peer.Name != a.cfg.Hostname && peer.NodeID == string(who.Node.StableID) {
			inv := a.localHAInventory(ctx, name)
			// Older v1 peers reject unknown members. Keep local diagnostics local.
			if name == "" {
				inv.WitnessFirst = false // Only named plans need initialization capabilities.
				inv.PoolAdmission = false
			}
			for i := range inv.Resources {
				inv.Resources[i].PeerRoles = nil
			}
			if json.MarshalWrite(s, inv) == nil {
				code = 0
			}
			return
		}
	}
}

func (a *App) localHAInventory(ctx context.Context, name string) haObservation {
	h := a.cfg.HA
	o := haObservation{Host: a.cfg.Hostname, Maintenance: a.haMaintenance}
	var inv vmrunner.HAInventory
	var err error
	if a.cfg.IsWitness() {
		inv, err = vmrunner.ReadHAInventory(ctx)
	} else {
		for _, n := range h.Data {
			if n.Name == o.Host {
				o.Pool = n.Pool
			}
		}
		if name != "" {
			o.NameTaken = new(bool)
			_, *o.NameTaken, err = a.store.FindInstance(ctx, name)
			if err == nil && *o.NameTaken {
				o.RetainedID, err = a.store.RetainedHAInstance(ctx, name, o.Host, h.Digest())
			}
			if err == nil && !*o.NameTaken {
				var id string
				id, err = a.store.HAReservation(ctx, name)
				*o.NameTaken = id != ""
			}
		}
		if err == nil {
			inv, err = vmrunner.NewClient(a.cfg.VMRunnerSocketPath).HAInventory(ctx, o.Pool)
		}
	}
	if err != nil || !vmrunner.ValidHAVersion(inv.Version) {
		a.log.Warn("HA inventory unavailable")
		o.Error = "inventory_unavailable"
		return o
	}
	o.ObservedAt = time.Now().UTC()
	o.receipts = inv.Receipts
	o.WitnessFirst = inv.WitnessFirst
	o.PoolAdmission = inv.PoolAdmission
	o.Version, o.Resources, o.FreeBytes = inv.Version, inv.Resources, inv.FreeBytes
	o.AllocationUnit = inv.AllocationUnit
	o.FreePorts = haFree(h.PortMin, h.PortMax, inv.UsedPorts)
	o.FreeMinors = haFree(h.MinorMin, h.MinorMax, inv.UsedMinors)
	return o
}

type haResponse struct{ buf bytes.Buffer }

func (r *haResponse) Write(p []byte) (int, error) {
	if len(p) > 4<<20-r.buf.Len() {
		return 0, errors.New("HA inventory too large")
	}
	return r.buf.Write(p)
}

func (a *App) remoteHAInventory(ctx context.Context, n config.HANode, name string) haObservation {
	host := front.Host{Name: n.Name, Address: n.Address, HostKey: n.HostKey}
	var response haResponse
	t := front.SSHTransport{Dial: a.migrationDial}
	if err := t.HAInventory(ctx, host, haTopology(a.cfg.HA), name, &response); err != nil {
		a.log.Warn("HA peer inventory failed", "host", n.Name)
		return haObservation{Host: n.Name, Error: "peer_unavailable"}
	}
	var o haObservation
	h := a.cfg.HA
	if json.Unmarshal(response.buf.Bytes(), &o, json.RejectUnknownMembers(true)) != nil || o.Host != n.Name || o.Pool != n.Pool ||
		o.Error == "" && (time.Since(o.ObservedAt).Abs() > 30*time.Second || !vmrunner.ValidHAVersion(o.Version) || o.FreeBytes < 0 ||
			o.RequiredBytes != 0 || n.Pool != "" && o.AllocationUnit <= 0 ||
			o.Resources == nil || (name != "") != (o.NameTaken != nil) || o.FreePorts < 0 || o.FreePorts > h.PortMax-h.PortMin+1 ||
			o.FreeMinors < 0 || o.FreeMinors > h.MinorMax-h.MinorMin+1) {
		return haObservation{Host: n.Name, Error: "invalid_inventory"}
	}
	return o
}

func (a *App) haInventory(ctx context.Context, name string) [3]haObservation {
	h := a.cfg.HA
	var result [3]haObservation
	var wg sync.WaitGroup
	for i, n := range [3]config.HANode{h.Data[0], h.Data[1], h.Witness} {
		wg.Go(func() {
			if n.Name == a.cfg.Hostname {
				result[i] = a.localHAInventory(ctx, "")
			} else if n.Name == h.Witness.Name {
				result[i] = a.remoteHAInventory(ctx, n, "")
			} else {
				result[i] = a.remoteHAInventory(ctx, n, name)
			}
		})
	}
	wg.Wait()
	return result
}
