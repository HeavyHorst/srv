package service

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"srv/internal/model"
	"srv/internal/provision"
	"srv/internal/store"
	"srv/internal/vmrunner"
)

type haBinding struct {
	AllocationBoots *[3]string `json:"allocation_boots,omitempty"` // local journal only

	PoolPreflight  bool                     `json:"pool_preflight,omitempty"`
	SealBeforeBind bool                     `json:"seal_before_bind,omitempty"`
	ReturnCommit   string                   `json:"return_commit,omitempty"`
	ReturnBinding  string                   `json:"return_binding,omitempty"`
	Round          *vmrunner.HARoundRequest `json:"round_request,omitempty"`
	Interval       time.Duration            `json:"sync_interval,omitempty"`
	Budget         time.Duration            `json:"max_downtime,omitempty"`
	LiveRejoin     *liveRejoin              `json:"live_rejoin,omitempty"`
	Request        vmrunner.HARequest       `json:"request"`
	Config         json.RawMessage          `json:"config,omitempty"`
	Backup         string                   `json:"backup,omitempty"`
	Digest         string                   `json:"digest,omitempty"`
	Running        bool                     `json:"running,omitempty"`
	Release        string                   `json:"release_boot,omitempty"`
	Previous       string                   `json:"previous_operation,omitempty"`
}

func haOperationResult(req commandRequest, op store.HAOperation) (commandResult, error) {
	preCopy := strings.HasPrefix(op.Action, "precopy-")
	var state haRoundState
	if preCopy && op.RoundData != "" && json.Unmarshal([]byte(op.RoundData), &state) != nil {
		return commandFailure(1, errors.New("invalid HA round receipt"))
	}
	if req.format == outputFormatJSON {
		if preCopy {
			return jsonResult(struct {
				store.HAOperation
				Round int64 `json:"round"`
				*vmrunner.HADataResult
				Estimate  string    `json:"downtime,omitempty"`
				Confirmed time.Time `json:"round_confirmed_at,omitzero"`
			}{op, op.Round, state.Result, state.Estimate, state.Confirmed})
		}
		return jsonResult(op)
	}
	from, to := op.Source, op.Target
	if op.Action == "switch" || op.Action == "takeover" && (op.Step == "promoting" || op.Step == "owned") {
		from, to = to, from
	}
	action := op.Action
	if preCopy {
		action += fmt.Sprintf(" round %d", op.Round)
	}
	if op.LiveRejoin {
		action = "live rejoin"
	}
	var out strings.Builder
	fmt.Fprintf(&out, "%s: %s %s %s -> %s, resource %s generation %d: %s (%s)\n", op.ID, action, op.Name, from, to, op.ResourceID, op.Generation, op.Phase, op.Step)
	if state.Result != nil {
		fmt.Fprintf(&out, "Last confirmed round at %s: %s, estimated downtime %s\n", state.Confirmed.Format(time.RFC3339), state.Result.Digest, state.Estimate)
		for _, d := range state.Result.Disks {
			fmt.Fprintf(&out, "  %s: read %d, written %d, verified %d bytes\n", d.ID, d.ReadBytes, d.WrittenBytes, d.VerifiedBytes)
		}
	}
	return commandResult{stdout: out.String()}, nil
}

func (a *App) changeHA(ctx context.Context, actor string, args []string) (op store.HAOperation, err error) {
	h := a.cfg.HA
	if h == nil || a.cfg.IsWitness() || actor == "" {
		return op, errors.New("HA data host and administrator required")
	}
	source := 0
	if a.cfg.Hostname == h.Data[1].Name {
		source = 1
	}
	target := h.Data[1-source].Name
	action := args[1]
	var gen int64 = 1
	switch {
	case action == "enable" && len(args) == 7 && args[3] == "--to" && args[4] == target:
	case action == "switch" && len(args) == 9 && args[3] == "--to" && args[4] == target && args[5] == "--generation",
		action == "disable" && len(args) == 9 && args[3] == "--pool" && args[4] == "local" && args[5] == "--generation",
		(action == "purge" || action == "recover") && len(args) == 7 && args[3] == "--generation":
		gen, err = strconv.ParseInt(args[len(args)-3], 10, 64)
		if err != nil || gen < 1 {
			return op, errors.New("stale_generation")
		}
	default:
		return op, errors.New("invalid HA command or destination; see help ha")
	}
	id, name := args[len(args)-1], args[2]
	if u, e := uuid.Parse(id); e != nil || u == uuid.Nil || u.String() != id || args[len(args)-2] != "--request-id" {
		return op, errors.New("--request-id requires a canonical UUID")
	}
	audit := haAudit{actor: actor, action: action, id: id, name: name, generation: gen}
	defer func() { a.logLocalHA(audit, op, err) }()
	var previous store.HAOperation
	if action == "purge" {
		previous, err = a.store.HARetired(ctx, name)
		audit.name = previous.Name
		if err != nil {
			return op, err
		}
		name = previous.Name
	}
	unlock := a.acquireInstance(name, false)
	if unlock == nil {
		return op, errors.New("instance_busy")
	}
	defer unlock()
	inst, err := a.store.GetInstance(ctx, name)
	if err != nil {
		return op, err
	}
	old, err := a.store.HAOperation(ctx, id)
	if err == nil {
		from, to := a.cfg.Hostname, target
		if action == "switch" {
			from, to, gen = to, from, gen+1
		}
		if old.Actor != actor || old.Action != action || old.InstanceID != inst.ID || old.Name != name || old.Source != from || old.Target != to || old.Generation != gen || old.Topology != h.Digest() || action == "purge" && old.ResourceID != args[2] {
			return op, errors.New("HA request ID already bound")
		}
		if action == "switch" && old.Phase == "recovery_required" && old.Step == "released" {
			return a.confirmSwitch(ctx, old)
		}
		if action == "enable" && old.Phase == "recovery_required" && old.Step == "reserved" {
			var b haBinding
			if inst.State != model.StateStopped || inst.FirecrackerPID != 0 || json.Unmarshal([]byte(old.Payload), &b) != nil || b.AllocationBoots == nil {
				return old, errors.New("missing stopped HA allocation reservation")
			}
			q := b.Request
			config, err := a.provisioner.HAConfig(ctx, inst, true)
			want := haBinding{AllocationBoots: b.AllocationBoots, Config: config, Request: vmrunner.HARequest{
				Action: "reserve", OperationID: id, Name: name, InstanceID: inst.ID, Generation: gen, Disks: q.Disks,
				Set: vmrunner.HASet{RequestID: id, ResourceID: old.ResourceID, Source: source, Topology: old.Topology,
					ConfigHash: fmt.Sprintf("%x", sha256.Sum256(config)), Nodes: q.Set.Nodes, Sizes: q.Set.Sizes},
			}}
			if err != nil || !reflect.DeepEqual(b, want) || len(q.Disks) == 0 || len(q.Disks) != len(q.Set.Sizes) {
				return old, errors.Join(err, errors.New("HA allocation binding changed"))
			}
			for i, p := range q.Set.Nodes {
				if b.AllocationBoots[i] == "" || p.Port == 0 || len(p.Minors) != len(q.Disks) {
					return old, errors.New("incomplete HA allocation reservation")
				}
			}
			return a.coordinateHA(ctx, old, b)
		}
		if action == "disable" && (old.Phase != "completed" || old.Step != "retired") {
			return old, fmt.Errorf("HA disable %s not completed (%s); inspect ha operation %s", old.ID, old.Phase, old.ID)
		}
		return old, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return op, err
	}
	running := action == "switch" && inst.State == model.StateReady && inst.FirecrackerPID > 1
	stopped := inst.State == model.StateStopped && inst.FirecrackerPID == 0
	if inst.KindName() != model.KindVM || !running && !stopped && !(action == "recover" && previousBootRuntime(inst)) {
		return op, errors.New("stopped VM required")
	}
	var b haBinding
	if action == "disable" || action == "switch" || action == "recover" {
		previous, err = a.store.HAForName(ctx, name)
		if err != nil {
			return op, err
		}
	}
	if action != "enable" {
		if previous.Action == "takeover" && previous.Step == "owned" {
			return op, errors.New("HA rejoin pending; keep the former owner fenced")
		}
		if previous.Source != a.cfg.Hostname || previous.InstanceID != inst.ID || previous.Generation != gen || previous.Topology != h.Digest() || previous.Phase != "completed" || json.Unmarshal([]byte(previous.Payload), &b) != nil || b.Request.Set.ResourceID != previous.ResourceID || b.Request.Set.Source != source || b.Digest == "" {
			return op, errors.New("HA binding unavailable or changed")
		}
	}
	b.LiveRejoin = nil
	if action == "switch" || action == "recover" {
		return a.transitionHA(ctx, inst, previous, b, id, actor, action)
	}
	if action == "disable" || action == "purge" {
		if _, err := a.haReceipt(ctx, source, b, "backup-check", "backup-clear"); err != nil {
			return op, err
		}
	}
	if action == "disable" {
		b.Previous = previous.ID
		if err := a.preflightHAHandoff(ctx, b, action); err != nil {
			return op, err
		}
	}
	if action != "disable" {
		volumes, blockers := a.provisioner.HAPlanDisks(ctx, inst)
		if len(blockers) != 0 || len(volumes) == 0 {
			return op, fmt.Errorf("HA blocked: %v", blockers)
		}
		if action == "enable" {
			b.Config, err = a.provisioner.HAConfig(ctx, inst, true)
			if err != nil {
				return op, err
			}
			b.bindEnable(inst, id, source, h.Digest(), volumes)
		} else if err := checkHADisks(b.Request, volumes); err != nil {
			return op, err
		}
	}
	var fresh bool
	if action == "enable" {
		// Check both runners before binding the request.
		// Reserve checks again in case a runner changed after inventory.
		preflight, cancel := context.WithTimeout(ctx, 20*time.Second)
		local := a.localHAInventory(preflight, "")
		peer := a.remoteHAInventory(preflight, h.Data[1-source], name)
		cancel()
		for _, n := range []haObservation{local, peer} {
			if n.Error != "" {
				return op, fmt.Errorf("HA blocked: %s:%s", n.Host, n.Error)
			}
			if !n.WitnessFirst {
				return op, fmt.Errorf("%s: HA runner lacks witness-first initialization", n.Host)
			}
			if !n.PoolAdmission {
				return op, fmt.Errorf("%s: HA runner lacks pool admission", n.Host)
			}
		}
		op, fresh, err = a.store.BeginHAEnable(ctx, store.HAEnableRequest{ID: id, Actor: actor, InstanceID: inst.ID, Name: name, Source: a.cfg.Hostname, Target: target, Topology: h.Digest()})
		b.Request.Set.ResourceID = op.ResourceID
	} else {
		op, fresh, err = a.store.BeginHAFollowup(ctx, previous.ResourceID, gen, id, actor, action)
	}
	if err != nil || !fresh {
		return op, err
	}
	b.Request.OperationID = id
	if action == "disable" {
		if err = a.reserveHAPeer(ctx, &op, previous, b); err != nil {
			if op.Phase != "failed" {
				err = a.recoveryHA(op, err)
			}
			return op, err
		}
	} else if action == "purge" {
		backup, err := a.provisioner.CreateHABackup(ctx, op)
		if err != nil {
			return op, a.stopHA(op, "failed", err)
		}
		b.Backup = backup.ID
		if err := a.advanceHA(ctx, &op, b, op.Step, "pending"); err != nil {
			return op, a.recoveryHA(op, err)
		}
		if err := a.provisioner.VerifyHABackup(ctx, op, backup.ID, b.Request.Disks); err != nil {
			return op, a.stopHA(op, "failed", err)
		}
	}
	return a.coordinateHA(ctx, op, b)
}

func (b *haBinding) bindEnable(inst model.Instance, id string, source int, topology string, volumes []provision.VolumeInfo) {
	b.Request = vmrunner.HARequest{Name: inst.Name, InstanceID: inst.ID, Generation: 1, OperationID: id, Set: vmrunner.HASet{Source: source, RequestID: id, Topology: topology, ConfigHash: fmt.Sprintf("%x", sha256.Sum256(b.Config))}}
	for i, v := range volumes {
		v.Block.SizeBytes = v.SizeBytes
		b.Request.Disks = append(b.Request.Disks, vmrunner.HADisk{ID: v.ID, Attached: i == 0 || v.Attached, Block: v.Block})
		b.Request.Set.Sizes = append(b.Request.Set.Sizes, v.SizeBytes)
	}
}

// A reboot can leave a stale runtime in SQLite. Never reserve both peers
// for a potentially live guest or ask the runner to clean it up in preflight.
func previousBootRuntime(inst model.Instance) bool {
	switch inst.State {
	case model.StateProvisioning, model.StateAwaitingGuest, model.StateAwaitingTailnet, model.StateReady:
	default:
		return false
	}
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	return err == nil && inst.StartRequestID != "" && inst.StartBootID != "" && inst.StartBootID != strings.TrimSpace(string(boot))
}

// Inventory order is root first, then all data disks sorted by ID, including detached disks.
func checkHADisks(q vmrunner.HARequest, volumes []provision.VolumeInfo) error {
	if len(q.Disks) != len(volumes) || len(q.Set.Sizes) != len(volumes) {
		return errors.New("HA disk set changed")
	}
	for i, v := range volumes {
		if v.ID != q.Disks[i].ID || v.SizeBytes != q.Set.Sizes[i] || v.SizeBytes != q.Disks[i].Block.SizeBytes {
			return fmt.Errorf("HA disk %q changed", q.Disks[i].ID)
		}
	}
	return nil
}

func (a *App) advanceHA(ctx context.Context, op *store.HAOperation, b haBinding, step, phase string) error {
	payload, err := json.Marshal(b)
	if err != nil {
		return err
	}
	updated, err := a.store.AdvanceHA(ctx, *op, step, phase, string(payload))
	if err == nil {
		*op = updated
	}
	return err
}

func (a *App) recoveryHA(op store.HAOperation, cause error) error {
	return a.stopHA(op, "recovery_required", cause)
}

func (a *App) stopHA(op store.HAOperation, phase string, cause error) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := a.store.AdvanceHA(ctx, op, op.Step, phase, op.Payload)
	return fmt.Errorf("HA operation %s stopped at %s; inspect ha operation %s: %w", op.ID, op.Step, op.ID, errors.Join(cause, err))
}

type haStage struct {
	action, step string
	nodes        []int
}

// Both enable paths stop provisioning at the same synchronized target.
func haPrepareStages(source int) []haStage {
	all := []int{0, 1, 2}
	return []haStage{
		{"reserve", "reserved", []int{source, 1 - source, 2}}, {"allocate", "allocated", all},
		{"configure", "configured", []int{2, 0, 1}},
		{"link", "linked", []int{0, 1}}, {"ready", "ready", all},
		{"bootstrap", "initialized", []int{source}}, {"synced", "synced", all},
	}
}

func haStages(action string, source int) []haStage {
	all, local, peers := []int{0, 1, 2}, []int{source}, []int{1 - source, 2}
	release := []int{2, 1 - source, source}
	switch action {
	case "enable":
		return append(haPrepareStages(source),
			haStage{"copy", "copied", local}, haStage{"standby", "standby", peers}, haStage{"owned", "owned", local})
	case "disable":
		return []haStage{{"restore", "restored", local}, {"demote", "demoted", local}, {"down", "down", all}, {"retire", "retired", release}}
	case "purge":
		return []haStage{{"purge", "purged", release}}
	}
	return nil
}

func (a *App) coordinateHA(ctx context.Context, op store.HAOperation, b haBinding) (result store.HAOperation, err error) {
	defer func() {
		if err != nil && op.Phase != "failed" {
			err = a.recoveryHA(op, err)
		}
	}()
	if err = a.advanceHA(ctx, &op, b, op.Step, "running"); err != nil {
		return op, err
	}
	stages := haStages(op.Action, b.Request.Set.Source)
	for i, stage := range stages {
		if stage.action == "reserve" {
			if op.Step == "reserved" {
				continue // Resume only allocation, never negotiate placements again.
			}
			b.AllocationBoots = new([3]string)
		}
		b.Request.Action = stage.action
		if stage.action == "bootstrap" || stage.action == "restore" {
			step := "bootstrap"
			if stage.action == "restore" {
				step = "returning"
			}
			if err = a.advanceHA(ctx, &op, b, step, "running"); err != nil {
				return op, err
			}
		}
		for _, node := range stage.nodes {
			res, e := a.callHA(ctx, node, b)
			if e != nil && stage.action == "reserve" {
				read := b
				read.Request.Action = "reserve-status"
				res, e = a.callHA(ctx, node, read)
			}
			if e != nil {
				return op, fmt.Errorf("%s node %d: %w", stage.action, node, e)
			}
			if stage.action == "reserve" {
				if node == 1-b.Request.Set.Source && res.Step == "reserve-refused" && res.BootID != "" && res.Rejection != "" && res.Digest == "" && reflect.DeepEqual(res.Set, b.Request.Set) {
					b.Request.Action = "reserve-cancel"
					cancelled, e := a.callHA(ctx, b.Request.Set.Source, b)
					if e != nil || cancelled.Step != "reserve-cancelled" || cancelled.BootID == "" || cancelled.Rejection != "" || cancelled.Digest != "" || !reflect.DeepEqual(cancelled.Set, b.Request.Set) {
						return op, errors.Join(e, errors.New("unconfirmed HA placement cancellation"))
					}
					if err := a.store.RejectHAEnable(ctx, op, nil); err != nil {
						return op, err
					}
					op.Phase = "failed"
					return op, fmt.Errorf("HA peer rejected placement; retry with a new request ID: %s", res.Rejection)
				}
				if node != 2 && !res.WitnessFirst {
					return op, fmt.Errorf("node %d: HA runner lacks witness-first initialization", node)
				}
				if node != 2 && !res.PoolAdmission {
					return op, fmt.Errorf("node %d: HA runner lacks pool admission", node)
				}
				b.Request.Set.Nodes[node] = res.Set.Nodes[node]
				b.AllocationBoots[node] = res.BootID
			}
			if res.BootID == "" || stage.action == "allocate" && res.BootID != b.AllocationBoots[node] || !reflect.DeepEqual(res.Set, b.Request.Set) {
				return op, errors.New("inconsistent HA receipt")
			}
			if stage.action == "restore" && res.Step == "restore-rejected" && res.RestoreID == op.ID && res.Previous == b.Previous && res.Rejection != "" && res.Digest == "" {
				// Never release the owner on a lost reply, including a lost
				// acknowledgement of the peer's reservation cancellation.
				b.Request.Action = "disable-cancel"
				cancelled, e := a.callHA(ctx, 1-node, b)
				if e != nil || cancelled.Step != "disable-cancelled" || cancelled.RestoreID != op.ID || cancelled.Previous != b.Previous || !reflect.DeepEqual(cancelled.Set, b.Request.Set) {
					return op, errors.Join(e, errors.New("unconfirmed HA disable cancellation"))
				}
				if err := a.store.RejectHARestore(ctx, op, b.Previous); err != nil {
					return op, err
				}
				op.Phase = "failed"
				return op, fmt.Errorf("HA restore rejected; retry with a new request ID: %s", res.Rejection)
			}
			if res.Step != stage.step || res.Rejection != "" {
				return op, errors.New("inconsistent HA receipt")
			}
			if stage.action == "copy" || stage.action == "restore" {
				if res.Digest == "" {
					return op, errors.New("missing copy digest")
				}
				b.Digest = res.Digest
			}
		}
		if stage.action == "link" || stage.action == "bootstrap" || stage.action == "standby" {
			continue
		}
		if stage.action == "allocate" {
			b.AllocationBoots = nil
		}
		phase := "running"
		if i == len(stages)-1 {
			phase = "completed"
		}
		if err = a.advanceHA(ctx, &op, b, stage.step, phase); err != nil {
			return op, err
		}
	}
	return op, nil
}
