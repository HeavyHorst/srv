package vmrunner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
)

func targetCleanupResult(req HARoundRequest, r haRecord) HAResult {
	step := map[string]string{"demote": "demoted", "down": "down", "purge": "purged"}[req.Action]
	return HAResult{Set: req.Set, Step: step, BootID: r.BootID}
}

func (d haDRBD) cleanupTarget(ctx context.Context, s *Server, req HARoundRequest, r haRecord) (HAResult, error) {
	t := r.RoundTarget
	if t.AbortID != "" && t.AbortID != req.ID {
		return HAResult{}, errors.New("conflicting HA target abort")
	}
	switch r.Step {
	case "reserved", "allocated":
	case "configured", "linked", "ready", "initialized", "synced":
		if !t.Activating {
			return HAResult{}, errors.New("missing HA target activation intent")
		}
	case "demoted", "down", "purged":
		if t.AbortID == "" || r.Step == "purged" && r.Pending != "" {
			return HAResult{}, errors.New("invalid HA target abort receipt")
		}
	default:
		return HAResult{}, errors.New("not an uncommitted HA target")
	}
	result := targetCleanupResult(req, r)
	// Replaying the whole sequence after a lost reply must not roll back
	// progress or address devices whose numbers may already be reused.
	if r.Step == "purged" || r.Step == "down" && req.Action != "purge" || r.Step == "demoted" && req.Action == "demote" {
		return result, errors.Join(syncDirectory(d.dir), syncDirectory(filepath.Dir(d.dir)))
	}
	if req.Action == "purge" && r.Step != "down" || req.Action == "down" && d.node == d.set.Source && r.Step != "demoted" {
		return HAResult{}, errors.New("out of order HA target teardown")
	}
	if t.Attempted < len(r.LVs) || t.Attempted > len(r.LVs)+1 || t.Attempted > len(d.set.Sizes) || d.node == 2 && t.Attempted != 0 || t.Activating && !t.Configuring {
		return HAResult{}, errors.New("invalid HA target allocation receipts")
	}
	if t.Configuring {
		placed := r.Request
		placed.Action = "configure"
		if placed.validate(d.h, d.node) != nil || d.node != 2 && len(r.LVs) != len(d.set.Sizes) {
			return HAResult{}, errors.New("incomplete HA target configuration")
		}
	}
	t.AbortID, r.Pending = req.ID, req.Action
	if err := r.write(d.dir); err != nil {
		return HAResult{}, err
	}
	if t.Configuring {
		if err := d.stopTarget(ctx, r); err != nil {
			return HAResult{}, err
		}
	}
	if req.Action == "purge" && d.node != 2 {
		if d.node == d.set.Source {
			// Never free a source hold while a parent or dirty cut survives.
			j, err := readHARoundJournal(d.dir, req)
			if err != nil || !j.Closed {
				return HAResult{}, errors.New("HA source snapshots not released")
			}
		}
		pool := d.h.Data[d.node].Pool
		registry := blockRegistry{blockDir, loadBlockState}
		// Check the possibly unreceipted allocation first. A failed create
		// can leave a tagged LV; tags without a UUID are never authority.
		for i := t.Attempted - 1; i >= 0; i-- {
			var lv haLV
			if i < len(r.LVs) {
				lv = r.LVs[i]
			}
			if err := registry.checkReplica(ctx, pool, d.set, i, lv, true, t); err != nil {
				return HAResult{}, err
			}
		}
		if t.Capacity {
			if err := s.changeRoundSpace(ctx, d.node, req.Job, true); err != nil {
				return HAResult{}, err
			}
		}
	}
	r.Step, r.Pending, r.Request.Action = result.Step, "", req.Action
	return result, r.write(d.dir)
}

func (d haDRBD) targetRole(ctx context.Context) (string, error) {
	inv, err := ReadHAInventory(ctx)
	if err != nil {
		return "", err
	}
	for _, resource := range inv.Resources {
		if resource.Name == d.name() {
			return resource.Role, nil
		}
	}
	return "", nil
}

func (d haDRBD) stopTarget(ctx context.Context, r haRecord) error {
	role, err := d.targetRole(ctx)
	if err != nil {
		return err
	}
	if role != "" {
		if !r.RoundTarget.Activating || r.Pending == "purge" {
			return errors.New("unexpected DRBD target still active")
		}
		if err := r.verifyLVs(ctx, d); err != nil {
			return err
		}
		if r.Pending == "demote" && role == "Primary" {
			// A cancelled initial resync need not be UpToDate yet. Check
			// identity, topology and openers without requiring its completion.
			if err := d.inspect(ctx, "recover-up"); err != nil {
				return err
			}
			if err := d.adm(ctx, "secondary"); err != nil {
				return err
			}
		}
		if err := d.inspect(ctx, "down"); err != nil {
			return err
		}
		if r.Pending == "down" {
			if err := d.adm(ctx, "down"); err != nil {
				return err
			}
			role, err = d.targetRole(ctx)
			if err != nil || role != "" {
				return errors.Join(err, errors.New("cannot confirm DRBD teardown"))
			}
		}
	}
	if r.Pending == "down" {
		if _, err := os.Lstat(d.path()); !errors.Is(err, os.ErrNotExist) {
			if err := d.checkConfig(); err != nil {
				return err
			}
			if err := os.Remove(d.path()); err != nil {
				return err
			}
		}
		return syncDirectory(d.dir)
	}
	return nil
}
