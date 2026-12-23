package vmrunner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"time"
)

// Removing the admin marker alone must not restore the guest API. Keep the
// original resource list outside SQLite until every standby is synchronized.
func (s *Server) checkMaintenanceExit(ctx context.Context) error {
	path := filepath.Join(s.config.JailerBaseDir, ".ha-returning-v1")
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		if !s.haMaintenance {
			return nil
		}
		if s.config.HA == nil {
			return errors.New("missing HA configuration")
		}
		ids, err := s.activeHAResources(s.config.HA.Digest())
		if err != nil {
			return err
		}
		if len(ids) == 0 {
			return errors.New("no returning HA resources")
		}
		return atomicColdJSON(path, ids, 0600)
	}
	if err != nil || s.haMaintenance {
		return err
	}
	var ids []string
	if json.Unmarshal(data, &ids) != nil || len(ids) == 0 {
		return errors.New("invalid returning HA inventory")
	}
	node, err := s.haNode()
	if err != nil || node == 2 {
		return errors.New("missing returning host configuration")
	}
	if err := s.rejoinInventory(ids, s.config.HA.Digest()); err != nil {
		return err
	}
	boot, err := hostBootID()
	if err != nil {
		return err
	}
	for _, id := range ids {
		dir := filepath.Join(s.haRoot(), id)
		r, err := readHARecord(dir)
		if err != nil || r.BootID != boot || r.Step != "standby" || r.Request.Action != "recover-standby" || r.Request.Set.Source != 1-node || r.Request.validate(s.config.HA, node) != nil {
			return fmt.Errorf("standby %s not confirmed for this boot", id)
		}
		d := haDRBD{h: s.config.HA, node: node, set: r.Request.Set, lvs: r.LVs, dir: dir}
		if err := r.verifyLVs(ctx, d); err != nil {
			return err
		}
		if err := d.synced(ctx); err != nil {
			return err
		}
	}
	if err := os.Remove(path); err != nil {
		return err
	}
	return syncDirectory(s.config.JailerBaseDir)
}

// Compare the durable runner inventory too: a restored database may omit a
// resource whose old boot still has an ownership receipt on disk.
func (s *Server) rejoinInventory(resources []string, topology string) error {
	active, err := s.activeHAResources(topology)
	if err != nil {
		return err
	}
	if !slices.Equal(active, resources) {
		return errors.New("HA resource inventory changed")
	}
	return nil
}

func (s *Server) activeHAResources(topology string) ([]string, error) {
	entries, err := os.ReadDir(s.haRoot())
	if err != nil {
		return nil, err
	}
	var active []string
	for _, e := range entries {
		r, err := readHARecord(filepath.Join(s.haRoot(), e.Name()))
		if err != nil {
			return nil, err
		}
		if r.Step == "retired" || r.Step == "purged" {
			continue
		}
		if r.Request.Set.Topology != topology || r.Pending != "" {
			return nil, errors.New("unresolved HA runner operation")
		}
		switch r.Step {
		case "owned", "standby", "isolated", "connecting":
		default:
			return nil, errors.New("unfinished HA resource")
		}
		active = append(active, e.Name())
	}
	return active, nil
}

// Only the returning data host may change boots. Its old owner receipt and
// the witness's standby receipt still describe the pre-takeover generation.
func (r haRecord) acceptsRejoin(q HARequest, node int, boot, previous string) bool {
	old := r.Request
	returning := node == 1-q.Set.Source
	if boot == "" || r.BootID == "" || (r.BootID != boot) != returning || r.Pending != "" ||
		old.OperationID != previous || !canonicalColdUUID(previous) || q.OperationID == previous || q.OperationID == q.Set.RequestID {
		return false
	}
	if node == q.Set.Source {
		if r.Step != "owned" || old.Set.Source != node {
			return false
		}
		if old.Action == "takeover" {
			if !r.takeoverReceipt(node) {
				return false
			}
			old.TakeoverBoot = ""
		} else if old.Action != "owned" && old.Action != "acquire" && old.Action != "recover-owner" {
			return false
		}
	} else {
		if node == old.Set.Source {
			if r.Step != "owned" || old.Action != "owned" && old.Action != "acquire" && old.Action != "recover-owner" {
				return false
			}
		} else if r.Step != "standby" || old.Action != "standby" && old.Action != "recover-standby" && old.Action != "switch-standby" {
			return false
		}
		if old.Set.Source != q.Set.Source {
			old.Set.Source = 1 - old.Set.Source
			old.Generation++
		}
	}
	old.Action, old.OperationID = q.Action, q.OperationID
	return reflect.DeepEqual(old, q)
}

func (s *Server) rejoinHA(ctx context.Context, node int, q HARequest, r haRecord, dir string) (HAResult, error) {
	var zero HAResult
	proof, action := q.Rejoin, q.Action
	returning := node == 1-q.Set.Source
	if returning != s.haMaintenance || s.config.HA.ManagementNodeID == "" {
		return zero, errors.New("rejoin requires an isolated maintenance boot on the returning peer")
	}
	if err := s.rejoinInventory(proof.Resources, q.Set.Topology); err != nil {
		return zero, err
	}
	boot, err := hostBootID()
	if err != nil {
		return zero, err
	}
	q.Rejoin, q.Action = nil, "recover-standby"
	final := "standby"
	if node == q.Set.Source {
		q.Action, final = "recover-owner", "owned"
	}
	if action == "rejoin-preflight" {
		if !returning || !r.acceptsRejoin(q, node, boot, proof.Previous) {
			return zero, errors.New("wrong rejoin predecessor or boot")
		}
		return HAResult{Set: q.Set, Step: "eligible", BootID: boot}, nil
	}
	if node != 2 {
		var unlock func()
		ctx, unlock, err = s.lockNameInherited(ctx, q.Name)
		if err != nil {
			return zero, err
		}
		defer unlock()
		if err := s.matchHAFence(q); err != nil {
			return zero, err
		}
		if err := s.storageIdleLocked(q.Name); err != nil {
			return zero, err
		}
	}
	d := haDRBD{h: s.config.HA, node: node, set: q.Set, lvs: r.LVs, dir: dir}
	if err := r.verifyLVs(ctx, d); err != nil {
		return zero, err
	}
	if err := d.checkConfig(); err != nil {
		return zero, err
	}
	if r.Request.OperationID != q.OperationID {
		if action != "rejoin-isolate" || !r.acceptsRejoin(q, node, boot, proof.Previous) {
			return zero, errors.New("wrong rejoin predecessor or boot")
		}
		// Revoke the old grant before attaching any devices, even if srv's
		// SQLite database is later rolled back to the previous generation.
		r.Request, r.Step, r.BootID, r.StandbyOperation, r.TakeoverRechecked = q, "isolated", boot, "", false
		if err := r.write(dir); err != nil {
			return zero, err
		}
	} else if !reflect.DeepEqual(q, r.Request) || boot != r.BootID || r.Pending != "" {
		return zero, errors.New("changed rejoin request")
	}
	if err := syncDirectory(dir); err != nil {
		return zero, err
	}
	if r.Step == final {
		return r.result(), d.inspect(ctx, "rejoin")
	}
	if r.Step != "isolated" && !(returning && r.Step == "connecting") {
		return zero, errors.New("invalid rejoin receipt")
	}
	switch action {
	case "rejoin-resume":
		// A may already have connected one path. Check the same isolated
		// receipt and boot above without requiring disconnected peers.
		if returning {
			return zero, errors.New("expected owner or witness rejoin receipt")
		}
		return r.result(), nil
	case "rejoin-isolate":
		if r.Step == "connecting" {
			return r.result(), nil
		}
		if node == 2 {
			return r.result(), d.inspect(ctx, "recover-up")
		}
		if returning {
			if err := d.attachIsolated(ctx); err != nil {
				return zero, err
			}
		}
		out := r.result()
		out.Lineage, err = d.lineage(ctx)
		return out, err
	case "rejoin-connect":
		if !returning {
			return zero, errors.New("only returning peer may connect")
		}
		if r.Step == "isolated" {
			local, err := d.lineage(ctx)
			if err != nil {
				return zero, err
			}
			if err := CheckHALineage(proof.Owner, local); err != nil {
				return zero, err
			}
			r.Step = "connecting"
			if err := r.write(dir); err != nil {
				return zero, err
			}
		}
		return r.result(), d.connectRejoin(ctx)
	case "rejoin-finish":
		if returning && r.Step != "connecting" {
			return zero, errors.New("missing rejoin direction proof")
		}
		if err := haWait(ctx, 30*time.Second, func(ctx context.Context) error { return d.inspect(ctx, "rejoin") }); err != nil {
			return zero, fmt.Errorf("resync not confirmed: %w", err)
		}
		r.Step = final
		return r.result(), r.write(dir)
	default:
		return zero, errors.New("unknown rejoin stage")
	}
}
