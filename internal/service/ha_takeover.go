package service

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"math"
	"reflect"
	"strconv"
	"time"

	gssh "github.com/gliderlabs/ssh"
	"github.com/google/uuid"
	"srv/internal/fence"
	"srv/internal/store"
)

func (a *App) cmdHATakeover(ctx context.Context, actor string, req commandRequest) (result commandResult, err error) {
	h, args := a.cfg.HA, req.args
	if h == nil || h.ManagementNodeID == "" || a.cfg.IsWitness() || actor == "" {
		return commandFailure(1, errors.New("HA takeover requires a data host with independent fencing configured"))
	}
	cancel := len(args) == 5 && args[3] == "--cancel"
	reconcile := len(args) == 5 && args[3] == "--reconcile"
	if !cancel && !reconcile && !(len(args) == 8 && args[3] == "--prepare" && args[4] == "--generation" && args[6] == "--request-id") {
		return commandFailure(2, errors.New("use ha takeover NAME --prepare --generation N --request-id ID, --cancel ID or --reconcile ID"))
	}
	name, id := args[2], args[len(args)-1]
	if u, err := uuid.Parse(id); err != nil || u == uuid.Nil || u.String() != id {
		return commandFailure(2, errors.New("expected a canonical operation UUID"))
	}
	audit := haAudit{actor: actor, action: "takeover-" + args[3][2:], name: name, id: id}
	if !cancel && !reconcile {
		audit.generation, _ = strconv.ParseInt(args[5], 10, 64)
	}
	var op store.HAOperation
	defer func() { a.logLocalHA(audit, op, err) }()
	unlock := a.acquireInstance(name, false)
	if unlock == nil {
		return commandFailure(1, errors.New("instance_busy"))
	}
	defer unlock()
	op, err = a.store.HAForName(ctx, name)
	if reconcile && err == nil && op.ID == id && op.Action == "takeover" && op.Source == a.cfg.Hostname && op.Topology == h.Digest() {
		if op.Phase != "completed" {
			op, err = a.reconcileTakeover(ctx, op)
			if err != nil {
				return commandFailure(1, err)
			}
		}
		return haOperationResult(req, op)
	}
	if reconcile || err != nil || op.Target != a.cfg.Hostname || op.Topology != h.Digest() {
		return commandFailure(1, errors.New("local HA standby required"))
	}
	reserved := op.Action == "takeover" && op.Phase == "awaiting_proof" && op.ID == id
	if cancel {
		if !reserved {
			return commandFailure(1, errors.New("no matching local takeover preparation"))
		}
		if err := a.store.CancelHATakeover(ctx, op); err != nil {
			return commandFailure(1, err)
		}
		a.haChallenges.Delete(id)
		op, err = a.store.HAOperation(ctx, id)
		if err != nil {
			return commandFailure(1, err)
		}
		return haOperationResult(req, op)
	}
	if args[5] != strconv.FormatInt(op.Generation, 10) || op.Generation < 1 || op.Generation == math.MaxInt64 {
		return commandFailure(1, errors.New("stale_generation"))
	}
	if reserved && op.Actor != actor || !reserved && (op.Phase != "completed" || op.Step != "standby") {
		return commandFailure(1, errors.New("conflicting HA operation"))
	}
	b, challenge, err := a.checkTakeover(ctx, op, false)
	if err != nil {
		return commandFailure(1, err)
	}
	guests, err := a.store.HAAffected(ctx, op.Source)
	if err != nil {
		return commandFailure(1, err)
	}
	if !reserved {
		err = a.provisioner.PrepareHASwitch(ctx, b.Config, b.Request.Disks, func() error {
			op, err = a.store.BeginHATakeover(ctx, op, id, actor)
			return err
		})
		if err != nil {
			return commandFailure(1, err)
		}
	}
	// Local bindings can never account for non-HA guests on the owner.
	if req.format == outputFormatJSON {
		return jsonResult(struct {
			store.HAOperation
			Asset    string   `json:"asset"`
			Guests   []string `json:"known_guests"`
			Complete bool     `json:"inventory_complete"`
			Impact   string   `json:"impact"`
		}{op, challenge.Asset, guests, false, "entire_host"})
	}
	return commandResult{stdout: fmt.Sprintf("%s: %s %s, %s. Fencing %s (%s) affects the entire host. Known guests: %v. Inventory incomplete. No power or role change.\n", id, op.Action, name, op.Step, op.Source, challenge.Asset, guests)}, nil
}

// Both survivors must independently recognize the same standby generation.
// The original runner operation remains in effect throughout preparation.
func (a *App) checkTakeover(ctx context.Context, op store.HAOperation, requireAbsent bool) (haBinding, fence.Challenge, error) {
	var b haBinding
	var c fence.Challenge
	h := a.cfg.HA
	if err := json.Unmarshal([]byte(op.Payload), &b); err != nil {
		return b, c, errors.New("invalid standby payload")
	}
	b.LiveRejoin = nil
	q := b.Request
	intent := op
	if op.Phase == "recovery_required" {
		// Recheck the original standby on both survivors. A runner that has
		// already promoted cannot attest this predecessor again.
		if !a.validTakeoverIntent(op, b) {
			return b, c, errors.New("invalid takeover intent")
		}
		op.Source, op.Target = op.Target, op.Source
		op.Generation--
		q.Set.Source, q.Generation, q.OperationID, q.TakeoverBoot = 1-q.Set.Source, op.Generation, b.Previous, ""
		b.Request = q
	}
	src := q.Set.Source
	if src < 0 || src > 1 || h.Data[src].Name != op.Source || h.Data[src].Asset == "" || h.Data[1-src].Name != op.Target || op.Target != a.cfg.Hostname ||
		op.Topology != h.Digest() || q.Set.Topology != op.Topology || q.Set.ResourceID != op.ResourceID || q.InstanceID != op.InstanceID || q.Name != op.Name ||
		q.Generation != op.Generation || q.Set.ConfigHash != fmt.Sprintf("%x", sha256.Sum256(b.Config)) || op.Action != "takeover" && q.OperationID != op.ID {
		return b, c, errors.New("standby binding changed")
	}
	var err error
	if intent.Phase == "recovery_required" {
		err = a.provisioner.CheckHATakeover(ctx, intent, b.Config, q.Disks)
	} else {
		err = a.provisioner.CheckHASwitch(ctx, b.Config, q.Disks)
	}
	if err != nil {
		return b, c, err
	}
	b.Request.Action = "takeover-check"
	for _, node := range []int{2, 1 - src} {
		r, err := a.callHA(ctx, node, b)
		if err != nil || r.Step != "standby" || r.BootID == "" || !reflect.DeepEqual(r.Set, q.Set) || requireAbsent && !r.OwnerAbsent {
			return b, c, fmt.Errorf("node %d cannot confirm takeover prerequisites", node)
		}
		c.BootID = r.BootID
	}
	c.Asset, c.Name, c.OperationID = h.Data[src].Asset, op.Name, op.ID
	c.Source, c.Target, c.InstanceID, c.ResourceID = op.Source, op.Target, op.InstanceID, op.ResourceID
	c.Generation, c.NextGeneration = op.Generation, op.Generation+1
	c.Topology, c.ConfigHash = op.Topology, q.Set.ConfigHash
	return b, c, nil
}

type pendingFence struct {
	challenge fence.Challenge
	issued    time.Time
}

// A delayed reply to an earlier probe must not invalidate its replacement.
func (a *App) consumeFence(c fence.Challenge) (pendingFence, bool) {
	v, ok := a.haChallenges.Load(c.OperationID)
	if !ok || v.(pendingFence).challenge != c || !a.haChallenges.CompareAndDelete(c.OperationID, v) {
		return pendingFence{}, false
	}
	return v.(pendingFence), true
}

func (p pendingFence) valid(c fence.Challenge, proof fence.Proof, now time.Time) bool {
	c.Nonce, c.IssuedUnix = p.challenge.Nonce, p.challenge.IssuedUnix
	o := proof.Observation
	end := float64(now.UnixNano()) / 1e9
	return p.challenge == c && proof.Challenge == c && now.Sub(p.issued) < 30*time.Second && end-c.IssuedUnix < 30 &&
		o.Asset == c.Asset && o.Power == "off" && o.Inhibited && o.Observed >= c.IssuedUnix && o.Observed <= end
}

// This exchange never goes through forwarded user identities or command logs.
// A receipt records a successful check only. It cannot authorize a later boot.
func (a *App) handleHAFence(s gssh.Session, args []string) {
	code := 1
	defer func() { _ = s.Exit(code) }()
	h := a.cfg.HA
	if h == nil || h.ManagementNodeID == "" || rejectPTY(s, "ha takeover") != nil {
		return
	}
	ctx, cancel := context.WithTimeout(s.Context(), 30*time.Second)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { _ = s.Close() })
	defer stop()
	who, err := a.localAPI.WhoIs(ctx, s.RemoteAddr().String())
	if err != nil || who == nil || who.Node == nil || string(who.Node.StableID) != h.ManagementNodeID {
		return
	}
	name, action, id := args[2], args[3], args[4]
	audit := haAudit{origin: "fence", actor: "node:" + h.ManagementNodeID, action: action[2:], name: name, id: id, reason: "invalid_proof"}
	defer func() { a.logHA(audit) }()
	var proof fence.Proof
	promote := action == "--takeover-challenge" || action == "--takeover-confirm"
	confirm := action == "--confirm" || action == "--takeover-confirm"
	if confirm {
		data, err := io.ReadAll(io.LimitReader(s, 8193))
		if err != nil || len(data) > 8192 || jsonv2.Unmarshal(data, &proof, jsonv2.RejectUnknownMembers(true)) != nil || proof.Challenge.OperationID != id || proof.Challenge.Promote != promote {
			return
		}
	}
	unlock := a.acquireInstance(name, false)
	if unlock == nil {
		audit.reason = "instance_busy"
		return
	}
	defer unlock()
	op, err := a.store.HAForName(ctx, name)
	if err != nil || op.Action != "takeover" || op.ID != id || op.Phase != "awaiting_proof" && !(promote && op.Phase == "recovery_required") {
		audit.reason = "binding_mismatch"
		return
	}
	audit.generation = op.Generation
	var pending pendingFence
	if confirm {
		var ok bool
		pending, ok = a.consumeFence(proof.Challenge)
		if !ok {
			return
		}
	}
	b, c, err := a.checkTakeover(ctx, op, true)
	if err != nil {
		audit.reason = "precondition_failed"
		return
	}
	now := time.Now()
	c.Promote = promote
	if !confirm {
		c.Nonce, c.IssuedUnix = rand.Text(), float64(now.UnixNano())/1e9
		a.haChallenges.Store(id, pendingFence{c, now})
		audit.reason = "reply_failed"
		if jsonv2.MarshalWrite(s, c) == nil {
			audit.reason = "ok"
			code = 0
		}
		return
	}
	if !pending.valid(c, proof, now) {
		return
	}
	step := "proof_checked"
	if promote {
		ctx, cancel := context.WithDeadline(ctx, pending.issued.Add(30*time.Second))
		defer cancel()
		audit.generation, err = a.promoteTakeover(ctx, op, b, c.BootID)
		step = "owned"
	} else {
		err = a.store.ConfirmHATakeover(ctx, op)
	}
	if err != nil {
		audit.reason = haErrorReason(err)
		return
	}
	audit.reason = "reply_failed"
	if jsonv2.MarshalWrite(s, map[string]string{"step": step}) == nil {
		audit.reason = "ok"
		code = 0
	}
}
