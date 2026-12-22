package service

import (
	"context"
	"encoding/json"
	"fmt"

	"srv/internal/store"
	"srv/internal/vmrunner"
)

func (a *App) haBindingStatus(ctx context.Context, req commandRequest, op store.HAOperation, state string) (commandResult, error) {
	phase, owner := op.Phase, "unknown"
	if phase == "completed" {
		phase = op.Step
		if phase == "owned" || phase == "standby" {
			owner = op.Source
		}
	}
	reason := ""
	switch {
	case op.Action == "takeover" && phase == "owned":
		reason = "rejoin_pending"
	case op.Action == "takeover" && phase == "recovery_required":
		reason = "promotion_unconfirmed"
	case phase == "standby" || phase == "awaiting_proof":
		reason = a.standbyBlocker(ctx, op)
	}
	if req.format == outputFormatJSON {
		out := map[string]any{"name": op.Name, "configured": a.cfg.HA != nil, "phase": phase, "operation_id": op.ID, "resource_id": op.ResourceID, "generation": op.Generation, "step": op.Step, "owner": owner, "state": state}
		if reason != "" {
			out["takeover_status"] = reason
		}
		return jsonResult(out)
	}
	if reason != "" {
		reason = ", " + reason
	}
	return commandResult{stdout: fmt.Sprintf("%s: %s (%s), owner %s, generation %d, guest %s, operation %s%s\n", op.Name, phase, op.Step, owner, op.Generation, state, op.ID, reason)}, nil
}

// Local diagnostics only. These observations never grant a promotion.
func (a *App) standbyBlocker(ctx context.Context, op store.HAOperation) string {
	var b haBinding
	if a.cfg.HA == nil || op.Topology != a.cfg.HA.Digest() || json.Unmarshal([]byte(op.Payload), &b) != nil || b.Request.Set.ResourceID != op.ResourceID || len(b.Request.Set.Sizes) == 0 {
		return "history_missing"
	}
	for _, r := range a.localHAInventory(ctx, "").Resources {
		if r.Name != "srv-"+op.ResourceID || len(r.Volumes) != len(b.Request.Set.Sizes) {
			continue
		}
		if reason := standbyDiskBlocker(r.Volumes); reason != "" {
			return reason
		}
		if op.Phase == "awaiting_proof" || r.Connections[b.Request.Set.Source] != "Connected" {
			return "fresh_proof_required"
		}
		return ""
	}
	return "history_missing"
}

func standbyDiskBlocker(volumes []vmrunner.HAVolume) string {
	reason := ""
	for _, v := range volumes {
		if v.Disk == "Outdated" || v.Disk == "Inconsistent" {
			return "stale_disk"
		}
		if v.Disk != "UpToDate" || v.Quorum != "yes" {
			reason = "history_missing"
		}
	}
	return reason
}
