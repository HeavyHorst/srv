package service

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/google/uuid"
	"srv/internal/model"
	"srv/internal/provision"
	"srv/internal/storage"
	"srv/internal/store"
	"srv/internal/vmrunner"
)

func commitBlocked(data string) error {
	var state haRoundState
	if json.Unmarshal([]byte(data), &state) != nil || state.Estimate == "" {
		return errors.New("HA commit requires a confirmed sync")
	}
	return fmt.Errorf("HA commit blocked before stop: %s", state.Estimate)
}

// A repeated request can observe completion or reconcile the same durable
// decision. It never authorizes another stop, copy round or guest start.
func (a *App) checkHACommit(ctx context.Context, job store.HAOperation, id string, requested int64) error {
	r, err := a.store.HAOperation(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		if job.Phase != "running" || requested != job.Round || job.Step != "preparing" && job.Step != "prepared" {
			return errors.New("stale HA pre-copy round or invalid job")
		}
		return nil
	}
	if err != nil {
		return err
	}
	if !r.MatchesPreCopyRequest(job, "commit", requested) {
		return errors.New("HA commit ID already bound")
	}
	if r.Phase == "blocked" {
		return commitBlocked(r.RoundData)
	}
	if r.Phase != job.Phase || r.Step != job.Step || r.Round != job.Round || r.RoundData != job.RoundData || job.Step != "finalizing" && job.Step != "verified" && job.Step != "committing" && job.Phase != "completed" {
		return errors.New("HA commit interrupted before decision; inspect preparation before abort")
	}
	return nil
}

func (a *App) commitHA(ctx context.Context, job store.HAOperation, b haBinding, id string, requested int64) (op store.HAOperation, err error) {
	op = job
	var state haRoundState
	last := time.Now()
	mark := func(step string, data *vmrunner.HADataResult) {
		now := time.Now()
		if a.log != nil {
			fields := []any{"operation", id, "step", step, "duration_ms", now.Sub(last).Milliseconds()}
			if data != nil {
				var read, written, verified int64
				for _, d := range data.Disks {
					read += d.ReadBytes
					written += d.WrittenBytes
					verified += d.VerifiedBytes
				}
				fields = append(fields, "read_bytes", read, "written_bytes", written, "verified_bytes", verified)
			}
			a.log.Info("HA handoff", fields...)
		}
		last = now
	}
	source := b.Request.Set.Source
	enable := op.Action == "precopy-enable"
	b.Request.Action = "precopy-reserve"
	if op.Step == "prepared" && requested > 0 {
		op, err = a.syncHA(ctx, job, b, uuid.NewString(), requested)
		if err != nil {
			return op, err
		}
	}
	if op.Round > 0 && (json.Unmarshal([]byte(op.RoundData), &state) != nil || state.Result == nil || state.Set.ResourceID != op.ResourceID || state.Set.Source != source || !haPreCopyID(state.Parent)) {
		return op, errors.New("invalid HA commit base")
	}
	q := &vmrunner.HARoundRequest{ID: id, Round: op.Round, Set: state.Set, Parent: state.Parent}
	if enable {
		b.Round = q
	} else {
		// Older peers reject the new field before we grant stop authority.
		b.ReturnBinding = b.Request.PreCopy.Binding
	}
	save := func(step string) error {
		data, e := json.Marshal(state)
		if e == nil {
			op, e = a.store.SaveHACommit(ctx, op, id, step, string(data))
		}
		return e
	}
	defer func() {
		if err != nil && op.Phase == "running" && op.Step != "prepared" && op.Step != "preparing" {
			_, e := a.store.SaveHACommit(context.WithoutCancel(ctx), op, id, "recovery_required", "")
			err = errors.Join(err, e)
		}
	}()
	if op.Step == "preparing" || op.Step == "prepared" {
		mark("live", state.Result)
		cost, e := time.ParseDuration(state.Estimate)
		if e != nil || cost <= 0 || b.Budget > 0 && cost > b.Budget {
			return op, errors.Join(commitBlocked(op.RoundData), a.store.RejectHACommit(ctx, op, id, requested))
		}
		q.Digest = state.Result.Digest
		if enable {
			for node, boot := range state.Boots {
				step := "gated"
				if node == source {
					// An older runner would add an unbudgeted full target scan.
					step = "gated-incremental"
				}
				r, e := a.roundStep(ctx, b, node, "commit-probe", step)
				if e != nil || boot == "" || r.BootID != boot {
					return op, errors.Join(e, errors.New("HA handoff preflight failed"))
				}
			}
		} else if err := a.preCopyPair(ctx, b, "precopy-check"); err != nil {
			return op, err
		}
		inst, e := a.store.GetInstance(ctx, op.Name)
		if e != nil {
			return op, e
		}
		config, e := a.provisioner.HAConfig(ctx, inst, false)
		if e != nil || !bytes.Equal(config, b.Config) {
			return op, errors.Join(e, errors.New("HA configuration changed"))
		}
		if e := storage.ProbePayload(ctx, a.cfg.DataDirAbs()); e != nil {
			return op, fmt.Errorf("HA commit blocked before stop: host payload lock unavailable: %w", e)
		}
		op, err = a.store.BeginHACommit(ctx, op, id, requested)
		if err != nil {
			return op, err
		}
		state.Commit = id
		mark("preflight", nil)
		inst, err = a.provisioner.StopWithOptions(ctx, op.Name, provision.StopOptions{})
		if err != nil || inst.ID != op.InstanceID || inst.State != model.StateStopped || inst.FirecrackerPID != 0 {
			return op, errors.Join(err, errors.New("HA stop not confirmed"))
		}
		if err = save("stopped"); err != nil {
			return op, err
		}
		if err = save("finalizing"); err != nil {
			return op, err
		}
		mark("stop", nil)
	}
	if state.Commit != id || op.Round < 1 || state.Result == nil {
		return op, errors.New("HA commit binding changed")
	}
	if op.Step == "finalizing" {
		// The same ID can recover a sealed runner receipt. A dirty candidate
		// cannot be reused, and neither the live sync nor the stop is repeated.
		q.Digest = state.Result.Digest
		if enable {
			r, e := a.roundStep(ctx, b, source, "final", "verified")
			if e != nil || r.BootID != state.Boots[source] {
				return op, errors.Join(e, errors.New("unconfirmed final HA round"))
			}
			state.Result = r.Data
			state.Activation = b.Request.PreCopy
		} else {
			data, e := vmrunner.NewClient(a.cfg.VMRunnerSocketPath).FinalHAReturn(ctx, b.Request, id, op.Round, q.Digest)
			if e != nil {
				return op, e
			}
			state.Result = &data
		}
		if state.Result == nil || len(state.Result.Digest) != 64 || len(state.Result.Disks) != len(b.Request.Disks) {
			return op, errors.New("missing final HA verification")
		}
		state.Parent, state.Confirmed = id, time.Now()
		if err = save("verified"); err != nil {
			return op, err
		}
		mark("final", state.Result)
	}
	if state.Parent != id || op.Step != "verified" && op.Step != "committing" {
		return op, errors.New("HA decision changed")
	}
	final := haBinding{Request: b.Request, Config: b.Config, Digest: state.Result.Digest, Previous: b.Previous}
	final.Request.Set, final.Request.PreCopy = state.Set, nil
	if !enable && state.Released == 0 {
		// Displace the standby before making the source ineligible for rejoin.
		final.Request.Action = "disable-reserve"
		final.ReturnBinding, final.ReturnCommit = b.ReturnBinding, id
		r, e := a.callHA(ctx, 1-source, final)
		if e != nil || r.Step != "reserved" || r.Previous != b.Previous || !reflect.DeepEqual(r.Set, state.Set) {
			return op, errors.Join(e, errors.New("unconfirmed HA disable reservation"))
		}
		// The peer runner must also fence takeover across a SQLite rollback.
		b.Request.Action, b.Request.PreCopy.AbortID = "precopy-release", id
		if err = a.preCopyNode(ctx, b, 1-source); err != nil {
			return op, err
		}
	}
	if op.Step == "verified" {
		if err = save("committing"); err != nil {
			return op, err
		}
	}
	if enable {
		q.Parent, q.Digest = id, final.Digest
		for _, node := range []int{1 - source, 2, source} {
			step := "adopted"
			if node == source {
				step = "owned"
			}
			r, e := a.roundStep(ctx, b, node, "adopt", step)
			if e != nil || r.BootID != state.Boots[node] || node == source && r.Digest != final.Digest {
				return op, errors.Join(e, errors.New("unconfirmed HA adoption"))
			}
			mark([3]string{"adopt-a", "adopt-b", "adopt-witness"}[node], nil)
		}
		final.Request.Action = "owned"
	} else {
		if err = a.retireHACommit(ctx, b, &final, &state, save); err != nil {
			return op, err
		}
		mark("retire", nil)
	}
	payload, err := json.Marshal(final)
	if err != nil {
		return op, err
	}
	op, err = a.store.FinishHACommit(ctx, op, id, string(payload))
	if err != nil {
		return op, err
	}
	if enable {
		if err := a.activateHAStandby(ctx, op, id); err != nil {
			return op, err
		}
	}
	mark("publish", nil)
	if _, err := a.provisioner.StartHACommit(ctx, op.Name, id); err != nil {
		return op, fmt.Errorf("HA handoff completed; inspect guest before starting manually: %w", err)
	}
	mark("start", nil)
	return op, nil
}

// Neither survivor may allow takeover before the source can rejoin as owner.
// Replaying a completed decision can finish activation but never start a VM.
func (a *App) activateHAStandby(ctx context.Context, op store.HAOperation, id string) error {
	var state haRoundState
	var b haBinding
	if json.Unmarshal([]byte(op.RoundData), &state) != nil || state.Commit != id || state.Parent != id || state.Result == nil {
		return errors.New("invalid HA activation receipt")
	}
	if state.Activation == nil {
		return nil
	}
	current, err := a.store.HAForName(ctx, op.Name)
	if err != nil || current != op || json.Unmarshal([]byte(op.Payload), &b) != nil || !reflect.DeepEqual(b.Request.Set, state.Set) || b.Digest != state.Result.Digest {
		return errors.New("stale HA activation")
	}
	b.Request.Action, b.Request.PreCopy, b.Request.Set.Nodes = "precopy-reserve", state.Activation, [3]vmrunner.HAPlacement{}
	b.Round = &vmrunner.HARoundRequest{ID: id, Parent: id, Set: state.Set, Round: op.Round, Digest: b.Digest}
	b.Digest = ""
	for _, node := range []int{2, 1 - state.Set.Source} {
		r, err := a.roundStep(ctx, b, node, "activate", "standby")
		if err != nil || r.BootID != state.Boots[node] {
			return errors.Join(err, errors.New("HA activation incomplete; replay commit before starting"))
		}
	}
	state.Activation = nil
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return a.store.ConfirmHAActivation(ctx, op, id, string(data))
}

func (a *App) adoptHAStandby(ctx context.Context, b haBinding, expected, old store.HAOperation) (vmrunner.HAResult, error) {
	var zero vmrunner.HAResult
	step := "adopted"
	if b.Round.Action == "activate" {
		if old.Action != "enable" {
			return zero, errors.New("HA standby adoption incomplete")
		}
		step = "standby"
	}
	final := haBinding{Config: b.Config, Request: b.Request, Digest: b.Round.Digest}
	final.Request.Set, final.Request.Action, final.Request.PreCopy = b.Round.Set, "standby", nil
	disks, err := a.provisioner.HAStandbyDisks(ctx, b.Config, final.Request)
	if err != nil {
		return zero, err
	}
	final.Request.Disks = disks
	data, err := json.Marshal(final)
	if err != nil {
		return zero, err
	}
	if old.Action == "enable" {
		expected.Action, expected.Step, expected.Phase, expected.Payload = "enable", "standby", "completed", string(data)
	} else if old.Phase == "running" || old.Phase == "recovery_required" {
		expected.Phase = old.Phase
	} else {
		return zero, errors.New("inactive HA standby")
	}
	current, err := a.store.HAForName(ctx, old.Name)
	if err != nil || old != expected || current != old {
		return zero, errors.New("stale HA standby adoption")
	}
	r, err := b.applyRound(ctx, vmrunner.NewClient(a.cfg.VMRunnerSocketPath))
	if err != nil || r.Step != step || !reflect.DeepEqual(r.Set, b.Round.Set) || r.BootID == "" {
		return zero, errors.Join(err, errors.New("missing standby receipt"))
	}
	if old.Action != "enable" {
		err = a.store.AdoptHAStandby(ctx, old, string(data))
	}
	return r, err
}

func (a *App) retireHACommit(ctx context.Context, b haBinding, final *haBinding, state *haRoundState, save func(string) error) error {
	source := final.Request.Set.Source
	final.ReturnBinding, final.ReturnCommit = b.ReturnBinding, state.Commit
	defer func() { final.ReturnBinding, final.ReturnCommit = "", "" }()
	if state.Released == 0 {
		if err := a.preCopyNode(ctx, b, source); err != nil {
			return err
		}
		state.Released++
		if err := save("committing"); err != nil {
			return err
		}
	}
	index := 0
	for _, stage := range haStages("disable", source) {
		final.Request.Action = stage.action
		for _, node := range stage.nodes {
			index++
			// A crash after the last checkpoint still requires a fresh local
			// disk and retirement check before SQLite grants start authority.
			last := stage.action == "retire" && node == source
			if index < state.Released && !last {
				continue
			}
			request := *final
			if stage.action == "restore" {
				request.Request.ReturnProof = &vmrunner.HAReturnProof{Commit: state.Commit, Digest: final.Digest}
			}
			r, err := a.callHA(ctx, node, request)
			if err != nil || r.Step != stage.step || r.BootID == "" || !reflect.DeepEqual(r.Set, state.Set) || (last || stage.action == "restore") && r.Digest != final.Digest {
				return errors.Join(err, fmt.Errorf("unconfirmed HA %s node %d", stage.action, node))
			}
			if index < state.Released {
				continue
			}
			state.Released++
			if err := save("committing"); err != nil {
				return err
			}
		}
	}
	if state.Released != index+1 {
		return errors.New("invalid HA retirement progress")
	}
	return nil
}
