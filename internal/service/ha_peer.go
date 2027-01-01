package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"time"

	gssh "github.com/gliderlabs/ssh"
	"srv/internal/front"
	"srv/internal/store"
	"srv/internal/vmrunner"
)

func (a *App) callHA(ctx context.Context, node int, b haBinding) (vmrunner.HAResult, error) {
	h := a.cfg.HA
	if node != 2 && h.Data[node].Name == a.cfg.Hostname {
		if b.Round != nil {
			return b.applyRound(ctx, vmrunner.NewClient(a.cfg.VMRunnerSocketPath))
		}
		return vmrunner.NewClient(a.cfg.VMRunnerSocketPath).ApplyHA(ctx, b.Request)
	}
	peer := h.Witness
	b.Backup = ""
	b.AllocationBoots = nil
	if node == 2 {
		b = haBinding{Round: b.Round, LiveRejoin: b.LiveRejoin, Request: vmrunner.HARequest{Action: b.Request.Action, Set: b.Request.Set, OperationID: b.Request.OperationID, Generation: b.Request.Generation, Rejoin: b.Request.Rejoin}}
	} else {
		peer = h.Data[node]
		if len(b.Request.Disks) != len(b.Request.Set.Sizes) {
			return vmrunner.HAResult{}, errors.New("invalid HA disk count")
		}
		b.Request.Disks = append([]vmrunner.HADisk(nil), b.Request.Disks...)
		for i := range b.Request.Disks {
			b.Request.Disks[i].Block = vmrunner.BlockVolume{SizeBytes: b.Request.Set.Sizes[i]}
		}
	}
	var res vmrunner.HAResult
	data, err := json.Marshal(b)
	if err != nil {
		return res, err
	}
	t := front.SSHTransport{Dial: a.migrationDial}
	var response haResponse
	if err := t.HAApply(ctx, front.Host{Name: peer.Name, Address: peer.Address, HostKey: peer.HostKey}, bytes.NewReader(data), &response); err != nil {
		return res, err
	}
	err = json.Unmarshal(response.buf.Bytes(), &res)
	return res, err
}

func (a *App) handleHAApply(s gssh.Session, args []string) {
	code := 1
	defer func() { _ = s.Exit(code) }()
	h := a.cfg.HA
	if h == nil || len(args) != 1 || rejectPTY(s, args[0]) != nil {
		return
	}
	ctx, cancel := context.WithTimeout(s.Context(), 24*time.Hour)
	defer cancel()
	who, err := a.localAPI.WhoIs(ctx, s.RemoteAddr().String())
	if err != nil || who == nil || who.Node == nil || who.Node.StableID == "" {
		return
	}
	for source, n := range h.Data {
		if n.Name == a.cfg.Hostname || n.NodeID != string(who.Node.StableID) {
			continue
		}
		audit := haAudit{origin: "peer", actor: "node:" + n.NodeID, action: "unknown", reason: "invalid_request"}
		defer func() { a.logHA(audit) }()
		data, err := io.ReadAll(io.LimitReader(s, (1<<20)+1))
		if err != nil || len(data) > 1<<20 {
			return
		}
		var b haBinding
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.DisallowUnknownFields()
		if dec.Decode(&b) != nil || dec.Decode(new(any)) != io.EOF || b.Request.Set.Source < 0 || b.Request.Set.Source > 1 || haSender(b.Request) != source || b.Request.Set.Topology != h.Digest() {
			return
		}
		q := b.Request
		audit.name, audit.id, audit.generation = q.Name, q.OperationID, q.Generation
		switch q.Action {
		case "rejoin-preflight", "rejoin-probe", "rejoin-isolate", "rejoin-resume", "rejoin-connect", "rejoin-link", "rejoin-finish",
			"takeover-check", "reserve", "reserve-status", "prepare-status", "allocate", "configure", "ready", "synced", "standby", "down", "retire", "purge",
			"switch-check", "switch-standby", "recover-up", "recover-check", "recover-standby", "link", "acquire",
			"confirm-owner", "confirm-release", "standby-preflight", "switch-preflight", "disable-reserve", "disable-cancel", "recover-reserve",
			"replica-check", "precopy-check", "precopy-reserve", "precopy-status", "precopy-abort", "precopy-release":
			audit.action = q.Action
		}
		res, err := a.applyPeerHA(ctx, b)
		if err != nil {
			audit.reason = haErrorReason(err)
			return
		}
		audit.reason = "reply_failed"
		if json.NewEncoder(s).Encode(res) == nil {
			audit.reason = "ok"
			code = 0
		}
		return
	}
}

func haSender(q vmrunner.HARequest) int {
	switch q.Action {
	case "switch-standby", "acquire", "confirm-owner", "takeover-check":
		return 1 - q.Set.Source
	}
	return q.Set.Source
}

func (a *App) applyPeerHA(ctx context.Context, b haBinding) (res vmrunner.HAResult, err error) {
	if b.AllocationBoots != nil {
		return res, errors.New("unexpected local HA allocation evidence")
	}
	q := b.Request
	h := a.cfg.HA
	source := h.Data[q.Set.Source]
	runner := vmrunner.NewClient(a.cfg.VMRunnerSocketPath)
	if b.Round != nil {
		if q.Action != "precopy-reserve" || a.haMaintenance || q.Rejoin != nil {
			return res, errors.New("invalid remote HA round")
		}
		switch b.Round.Action {
		case "probe", "commit-probe", "adopt", "activate", "reserve", "reserve-status", "allocate", "configure", "link", "ready", "synced", "check", "down", "purge":
		default:
			return res, errors.New("source-only HA round action")
		}
		if a.cfg.IsWitness() {
			return b.applyRound(ctx, runner)
		}
		if q.PreCopy == nil || q.PreCopy.AbortID != "" {
			return res, errors.New("missing HA round reservation")
		}
	}
	rejoin := strings.HasPrefix(q.Action, "rejoin-")
	if strings.HasPrefix(q.Action, "precopy-") != (q.PreCopy != nil) {
		return res, errors.New("missing or unexpected HA pre-copy binding")
	}
	if q.Rejoin != nil && !b.validPeerRejoin(a.cfg.IsWitness()) {
		return res, errors.New("invalid peer rejoin proof")
	}
	if rejoin != (q.Rejoin != nil) || !a.cfg.IsWitness() && a.haMaintenance != rejoin {
		return res, errors.New("HA peer maintenance mode mismatch")
	}
	switch q.Action {
	case "rejoin-preflight", "rejoin-probe", "rejoin-isolate", "rejoin-resume", "rejoin-connect", "rejoin-link", "rejoin-finish":
		if h.ManagementNodeID == "" {
			return res, errors.New("rejoin requires fencing")
		}
	case "takeover-check":
		if !a.cfg.IsWitness() || h.ManagementNodeID == "" {
			return res, errors.New("takeover requires a configured witness")
		}
	case "reserve", "reserve-status", "allocate", "configure", "ready", "synced", "standby", "down", "retire", "purge":
	case "switch-check", "switch-standby", "recover-up", "recover-check", "recover-standby":
	case "link", "acquire", "confirm-owner", "confirm-release", "standby-preflight", "switch-preflight", "disable-reserve", "disable-cancel", "recover-reserve",
		"prepare-status", "replica-check", "precopy-check", "precopy-reserve", "precopy-status", "precopy-abort", "precopy-release":
		if a.cfg.IsWitness() {
			return res, errors.New("data host required")
		}
	default:
		return res, errors.New("source-only HA action")
	}
	if a.cfg.IsWitness() {
		if len(b.Config) != 0 || b.Digest != "" || b.Backup != "" {
			return res, errors.New("unexpected witness payload")
		}
		return runner.ApplyHA(ctx, q)
	}
	if q.Action == "replica-check" {
		op, err := a.store.HAForName(ctx, q.Name)
		var local haBinding
		if err != nil || op.Source != source.Name || op.Target != a.cfg.Hostname || op.InstanceID != q.InstanceID || op.ID != q.OperationID || op.Generation != q.Generation || op.ResourceID != q.Set.ResourceID || op.Topology != q.Set.Topology || op.Phase != "completed" || op.Step != "standby" || json.Unmarshal([]byte(op.Payload), &local) != nil || !reflect.DeepEqual(local.Request.Set, q.Set) {
			return res, errors.New("HA replica binding changed")
		}
		if err := a.admitHAReplica(ctx, 1-q.Set.Source); err != nil {
			return res, err
		}
		return vmrunner.HAResult{Step: "replica-ready", Set: q.Set, Previous: op.ID}, nil
	}
	var identity struct {
		store.HAStandbyIdentity
		Name string `json:"name"`
		ID   string `json:"instance_id"`
		Root int64  `json:"root_bytes"`
	}
	if q.Generation < 1 || len(q.Set.Sizes) == 0 || json.Unmarshal(b.Config, &identity) != nil || identity.Name != q.Name || identity.ID != q.InstanceID || identity.Root != q.Set.Sizes[0] || fmt.Sprintf("%x", sha256.Sum256(b.Config)) != q.Set.ConfigHash {
		return res, errors.New("standby identity mismatch")
	}
	if q.Action == "confirm-release" || q.Action == "confirm-owner" {
		return a.switchReceipt(ctx, b)
	}
	// A concurrent takeover may hold the VM lock while checking the witness.
	// Serialize reservations and their continuations instead of treating that
	// brief contention as an ambiguous remote write. Preflights never wait.
	wait := b.teardownRound() || isHAReservation(q.Action) || q.Action == "precopy-release" || q.Action == "disable-cancel" || q.Action == "acquire" || q.Action == "down" || q.Action == "retire" ||
		q.Action == "recover-up" || q.Action == "recover-check" || q.Action == "recover-standby"
	unlock := a.acquireInstance(q.Name, wait)
	if unlock == nil {
		return res, errors.New("instance_busy")
	}
	defer unlock()
	actor := "node:" + source.NodeID
	// Acquire follows release. Only the runner knows whether adoption
	// has already been decided and must be allowed to finish.
	if q.Action == "synced" || q.Action == "standby" {
		if err := a.admitHAReplica(ctx, 1-haSender(q)); err != nil {
			return res, err
		}
	}
	if q.PreCopy != nil && q.Action != "precopy-release" {
		return a.peerPreCopy(ctx, b, actor, identity.HAStandbyIdentity)
	}
	if b.ReturnBinding != "" || q.Action == "precopy-release" {
		return a.peerHAReturn(ctx, b, actor, runner)
	}
	if rejoin {
		return a.peerRejoin(ctx, b, actor)
	}
	var op store.HAOperation
	var reserved haBinding
	switch q.Action {
	case "prepare-status", "standby-preflight", "switch-preflight", "switch-check", "disable-reserve", "recover-reserve", "acquire", "recover-up", "recover-check", "recover-standby":
		return a.peerTransition(ctx, b, "node:"+h.Data[haSender(q)].NodeID)
	case "reserve", "reserve-status", "allocate", "configure", "link", "ready", "synced", "standby":
		if q.Generation != 1 || q.Set.RequestID != q.OperationID {
			return res, errors.New("wrong enable operation")
		}
		if q.Action == "reserve" {
			q.Disks, err = a.provisioner.HAStandbyDisks(ctx, b.Config, q)
			if err != nil {
				return res, err
			}
			op = store.HAOperation{HAEnableRequest: store.HAEnableRequest{ID: q.OperationID, Actor: actor, InstanceID: q.InstanceID, Name: q.Name, Source: source.Name, Target: a.cfg.Hostname, Topology: q.Set.Topology}, ResourceID: q.Set.ResourceID, Generation: q.Generation, Action: "enable"}
			if err = a.store.BeginHAStandby(ctx, op, identity.HAStandbyIdentity); err != nil {
				return res, err
			}
		}
		op, err = a.store.HAOperation(ctx, q.OperationID)
		if err == nil && q.Action != "reserve" {
			if json.Unmarshal([]byte(op.Payload), &reserved) != nil || len(reserved.Request.Disks) != len(q.Disks) {
				return res, errors.New("missing reserved HA disks")
			}
			for i, d := range reserved.Request.Disks {
				d.Block = vmrunner.BlockVolume{SizeBytes: d.Block.SizeBytes}
				if d != q.Disks[i] {
					return res, errors.New("reserved HA disk changed")
				}
			}
			q.Disks = reserved.Request.Disks
		}
		b.Request = q
	case "down", "disable-cancel":
		op, err = a.store.HAForName(ctx, q.Name)
		var local haBinding
		if err != nil || op.Source != source.Name || op.Target != a.cfg.Hostname || op.InstanceID != q.InstanceID || op.ResourceID != q.Set.ResourceID || op.Topology != q.Set.Topology || json.Unmarshal([]byte(op.Payload), &local) != nil || !matchesHAReservation(op, b, local, actor, "disable") {
			return res, errors.New("missing HA disable reservation")
		}
		if q.Action == "disable-cancel" {
			if err := a.store.RejectHARestore(ctx, op, b.Previous); err != nil {
				return res, err
			}
			return vmrunner.HAResult{Set: q.Set, Step: "disable-cancelled", Previous: b.Previous, RestoreID: op.ID}, nil
		}
	case "purge":
		previous, err := a.store.HARetired(ctx, q.Set.ResourceID)
		if err != nil || previous.Source != source.Name || previous.Target != a.cfg.Hostname || previous.Generation != q.Generation || previous.ResourceID != q.Set.ResourceID || previous.InstanceID != q.InstanceID || previous.Name != q.Name || previous.Topology != q.Set.Topology {
			return res, errors.New("wrong standby binding")
		}
		op, _, err = a.store.BeginHAFollowup(ctx, q.Set.ResourceID, q.Generation, q.OperationID, actor, "purge")
		if err != nil {
			return res, err
		}
	default:
		op, err = a.store.HAOperation(ctx, q.OperationID)
	}
	if err != nil {
		return res, err
	}
	if op.Actor != actor || op.Generation != q.Generation || op.Topology != q.Set.Topology || op.ResourceID != q.Set.ResourceID || op.InstanceID != q.InstanceID || op.Name != q.Name || op.Phase == "completed" || op.Phase == "recovery_required" && q.Action != "allocate" {
		return res, errors.New("stale standby operation")
	}
	if q.Action == "allocate" {
		if op.Action != "enable" || op.Source != source.Name || op.Target != a.cfg.Hostname || op.Step != "reserved" && op.Step != "allocated" ||
			reserved.AllocationBoots == nil || reserved.AllocationBoots[1-q.Set.Source] == "" {
			return res, errors.New("missing standby allocation reservation")
		}
		// Only the first allocation may supply the witness placement. Bind
		// the complete request before the runner can create any replica.
		want := reserved
		if op.Step == "reserved" && want.Request.Action == "reserve" {
			want.Request.Action = "allocate"
			want.Request.Set.Nodes[2] = q.Set.Nodes[2]
		}
		b.AllocationBoots = reserved.AllocationBoots
		if !reflect.DeepEqual(b, want) {
			return res, errors.New("standby allocation binding changed")
		}
		if op.Phase == "recovery_required" {
			if err = a.advanceHA(ctx, &op, reserved, op.Step, "running"); err != nil {
				return res, err
			}
		}
		if reserved.Request.Action == "reserve" {
			if err = a.advanceHA(ctx, &op, b, op.Step, "running"); err != nil {
				return res, err
			}
		}
	}
	if q.Action == "down" || q.Action == "retire" || q.Action == "purge" {
		var local haBinding
		if json.Unmarshal([]byte(op.Payload), &local) != nil || q.Action != "purge" && local.ReturnBinding != "" {
			return res, errors.New("missing local HA disks")
		}
		q.Disks = local.Request.Disks
		b.Request = q
	}
	if q.Action == "reserve-status" {
		if op.Action != "enable" || op.Step != "reserved" || op.Phase != "running" {
			return res, errors.New("missing standby placement")
		}
		return runner.ApplyHA(ctx, q)
	}
	if op.Phase == "pending" {
		if err = a.advanceHA(ctx, &op, b, op.Step, "running"); err != nil {
			return res, err
		}
	}
	defer func() {
		if err != nil {
			err = a.recoveryHA(op, err)
		}
	}()
	if q.Action == "configure" && op.Step == "allocated" && reserved.AllocationBoots != nil {
		// Close the retry window before the first destructive configuration call.
		reserved.AllocationBoots = nil
		if err = a.advanceHA(ctx, &op, reserved, op.Step, "running"); err != nil {
			return res, err
		}
	}
	if q.Action == "standby" {
		if err = a.provisioner.CheckHAConfig(ctx, b.Config); err != nil {
			return res, err
		}
	}
	res, err = runner.ApplyHA(ctx, q)
	if q.Action == "reserve" && err != nil {
		q.Action = "reserve-status"
		res, err = runner.ApplyHA(ctx, q)
	}
	if err != nil {
		return res, err
	}
	if res.Step == "reserve-rejected" {
		if q.Action != "reserve" || res.BootID == "" || res.Rejection == "" || res.Digest != "" || !reflect.DeepEqual(res.Set, q.Set) {
			return res, errors.New("unconfirmed HA placement rejection")
		}
		if err := a.store.RejectHAEnable(ctx, op, &identity.HAStandbyIdentity); err != nil {
			return res, err
		}
		// Distinguish a released binding from a legacy peer forwarding the
		// runner's rejection while keeping the standby in recovery.
		res.Step = "reserve-refused"
		return res, nil
	}
	if b.Request.Action == "reserve" {
		b.AllocationBoots = new([3]string)
		b.AllocationBoots[1-q.Set.Source] = res.BootID
	}
	if q.Action == "allocate" {
		if res.Step != "allocated" || res.Rejection != "" || res.BootID != b.AllocationBoots[1-q.Set.Source] || !reflect.DeepEqual(res.Set, q.Set) {
			return res, errors.New("inconsistent standby allocation receipt")
		}
		if op.Step == "allocated" {
			return res, nil
		}
	}
	b.Request.Set = res.Set
	if q.Action == "link" || q.Action == "synced" {
		return res, nil
	}
	phase := "running"
	if q.Action == "standby" || q.Action == "retire" || q.Action == "purge" {
		phase = "completed"
	}
	return res, a.advanceHA(ctx, &op, b, res.Step, phase)
}
