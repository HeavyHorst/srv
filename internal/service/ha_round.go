package service

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"reflect"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"
	"srv/internal/store"
	"srv/internal/transfer"
	"srv/internal/vmrunner"
)

type haRoundState struct {
	Set                vmrunner.HASet
	Boots              [3]string
	Parent             string
	Started, Confirmed time.Time
	Result             *vmrunner.HADataResult
	Estimate           string
}

// Construct the runner request only after removing private disk information
// from the peer and all guest information from the witness binding.
func (b haBinding) applyRound(ctx context.Context, c *vmrunner.Client) (vmrunner.HAResult, error) {
	q := *b.Round
	q.Job = b.Request
	return c.ApplyHARound(ctx, q)
}

func (a *App) roundStep(ctx context.Context, b haBinding, node int, action, step string) (vmrunner.HAResult, error) {
	b.Round.Action = action
	r, err := a.callHA(ctx, node, b)
	if err != nil {
		return r, fmt.Errorf("HA round %s node %d: %w", action, node, err)
	}
	want := b.Round.Set
	if action == "reserve" {
		if !r.WitnessFirst || r.Set.Nodes[node].Port == 0 {
			return r, errors.New("missing witness-first placement")
		}
		want.Nodes[node] = r.Set.Nodes[node]
	}
	if r.RoundID != b.Round.ID || r.RoundAction != action || r.Step != step || !reflect.DeepEqual(want, r.Set) {
		return r, fmt.Errorf("invalid HA round %s receipt on node %d", action, node)
	}
	return r, nil
}

func (a *App) syncHA(ctx context.Context, job store.HAOperation, b haBinding, id string, round int64) (op store.HAOperation, err error) {
	op = job
	receipt, e := a.store.HAOperation(ctx, id)
	if e == nil {
		if receipt.Action != "precopy-sync" || receipt.Actor != job.Actor || receipt.ResourceID != job.ResourceID || receipt.Phase != "completed" || receipt.Step != "prepared" || receipt.Round != round+1 || receipt.Payload != fmt.Sprintf(`{"version":1,"operation_id":%q,"round":%d}`, job.ID, round) {
			return op, errors.New("HA sync ID already bound")
		}
		op.Phase, op.Step, op.Round, op.RoundData = "running", "prepared", receipt.Round, receipt.RoundData
		return op, nil
	}
	if !errors.Is(e, sql.ErrNoRows) {
		return op, e
	}
	if round != op.Round || op.Phase != "running" || op.Action != "precopy-enable" {
		return op, errors.New("stale HA pre-copy round or invalid job")
	}
	b.Request.Action = "precopy-reserve"
	state := haRoundState{Set: b.Request.Set}
	q := &vmrunner.HARoundRequest{ID: id, Round: round}
	b.Round = q
	if round > 0 {
		if json.Unmarshal([]byte(op.RoundData), &state) != nil || state.Result == nil || !haPreCopyID(state.Parent) {
			return op, errors.New("missing HA round parent")
		}
		q.Parent, q.Digest = state.Parent, state.Result.Digest
	}
	q.Set = state.Set
	all := []int{0, 1, 2}
	probe, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	var rejected error
	for _, node := range all {
		r, e := a.roundStep(probe, b, node, "probe", "supported")
		if e != nil {
			// A transport failure before any side effect is safe to retry.
			// A refused command or local runner rejection invalidates the job.
			var exit *ssh.ExitError
			var network net.Error
			if probe.Err() != nil || errors.As(e, &network) || node != q.Set.Source && !errors.As(e, &exit) {
				return op, e
			}
			rejected = e
			break
		}
		if r.BootID == "" || round > 0 && state.Boots[node] != r.BootID {
			rejected = errors.New("HA host restarted")
			break
		}
		state.Boots[node] = r.BootID
	}
	cancel()
	op, err = a.store.BeginHARound(ctx, op, id, job.Actor, round)
	if err != nil {
		return op, err
	}
	defer func() {
		if err != nil {
			var recovery error
			op, recovery = a.store.SaveHARound(context.WithoutCancel(ctx), op, id, "recovery_required", "")
			err = errors.Join(err, recovery)
		}
	}()
	if rejected != nil {
		return op, rejected
	}
	save := func(step string) error {
		data, e := json.Marshal(state)
		if e != nil {
			return e
		}
		op, e = a.store.SaveHARound(ctx, op, id, step, string(data))
		return e
	}
	source := b.Request.Set.Source
	var stages []haStage
	if round == 0 {
		if err = save("copying"); err != nil {
			return op, err
		}
		// Reserve locally first so the runner can find remote placements
		// even after a SQLite rollback.
		stages = haPrepareStages(source, []int{source, 1 - source, 2})
	}
	check := haStage{"check", "checked", all}
	stages = append(stages, check, haStage{"copy", "prepared", []int{source}}, check)
	previous := state.Started
	for _, stage := range stages {
		if stage.action == "copy" {
			if err = save("dirty"); err != nil {
				return op, err
			}
			state.Started = time.Now()
		}
		for _, node := range stage.nodes {
			r, e := a.roundStep(ctx, b, node, stage.action, stage.step)
			if e != nil {
				return op, e
			}
			if r.BootID != state.Boots[node] {
				return op, errors.New("HA host changed during copy")
			}
			switch stage.action {
			case "reserve":
				state.Set, q.Set = r.Set, r.Set
				if err = save("copying"); err != nil {
					return op, err
				}
			case "copy":
				if r.Data == nil || len(r.Data.Digest) != 64 || len(r.Data.Disks) != len(q.Set.Sizes) || len(r.Data.Disks) != len(b.Request.Disks) {
					return op, errors.New("missing verified disk results")
				}
				if _, e := hex.DecodeString(r.Data.Digest); e != nil {
					return op, e
				}
				for i, d := range r.Data.Disks {
					size := q.Set.Sizes[i]
					if d.ID != b.Request.Disks[i].ID || d.WrittenBytes < 0 || d.WrittenBytes > d.ReadBytes || d.ReadBytes > size || d.VerifiedBytes != d.WrittenBytes || round == 0 && d.VerifiedBytes != size {
						return op, errors.New("invalid HA disk accounting")
					}
				}
				state.Result, state.Parent = r.Data, id
				// The post-copy check can now settle the replica promise on
				// both data hosts. The pre-copy check never carries this ID.
				q.Parent = id
			}
		}
	}
	state.Confirmed = time.Now()
	state.Estimate = state.estimate(previous, b.Budget)
	err = save("prepared")
	return op, err
}

func (s haRoundState) estimate(previous time.Time, budget time.Duration) string {
	gap, elapsed := s.Started.Sub(previous), s.Confirmed.Sub(s.Started)
	if previous.IsZero() || gap <= 0 || elapsed <= 0 {
		return "unknown: sync again"
	}
	var changed, total float64
	for i, d := range s.Result.Disks {
		changed += float64(d.WrittenBytes)
		total += float64(s.Set.Sizes[i])
	}
	if changed >= total || changed > 0 && elapsed >= gap {
		return "not converging"
	}
	// One complete verified pass plus another for handoff. Include growth
	// during shutdown and the same fixed reserve as migration.
	const reserve = 15 * time.Second
	cost := float64(reserve) + float64(elapsed)*(1+1.5*max(1, float64(elapsed+reserve)/float64(gap)))
	if cost >= 1<<63 {
		return "unknown: estimate overflow"
	}
	d := time.Duration(cost)
	if budget > 0 && d > budget {
		return "over budget: " + d.String()
	}
	return d.String()
}

func (a *App) cleanupHARound(ctx context.Context, b haBinding, op store.HAOperation, id string) error {
	var state haRoundState
	if json.Unmarshal([]byte(op.RoundData), &state) != nil || state.Set.Source < 0 || state.Set.Source > 1 || state.Set.Source != b.Request.Set.Source || state.Set.ResourceID != op.ResourceID {
		return errors.New("invalid HA round placement")
	}
	b.Request.Action = "precopy-reserve"
	b.Round = &vmrunner.HARoundRequest{ID: id, Round: op.Round, Set: state.Set}
	local := []int{state.Set.Source}
	for _, st := range []haStage{{"cleanup", "clean", local}, {"demote", "demoted", local}, {"down", "down", []int{0, 1, 2}}, {"purge", "purged", []int{2, 1 - state.Set.Source, state.Set.Source}}} {
		for _, node := range st.nodes {
			if _, err := a.roundStep(ctx, b, node, st.action, st.step); err != nil {
				return err
			}
		}
	}
	return nil
}

// Only this daemon's live reservations are eligible. InterruptHA fences
// them on restart. Use the same instance lock, receipts and stop priority
// as a manual sync. Never schedule commit.
func (a *App) watchHARounds(ctx context.Context) error {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	var workers sync.WaitGroup
	defer workers.Wait()
	type attempt struct {
		job   string
		retry time.Time
	}
	done := make(chan attempt)
	// A zero deadline marks an in-flight job. A slow resync must not
	// prevent unrelated guests from starting their own rounds.
	pending := make(map[string]time.Time)
	for {
		select {
		case <-ctx.Done():
			return nil
		case result := <-done:
			if result.retry.IsZero() {
				delete(pending, result.job)
			} else {
				pending[result.job] = result.retry
			}
		case now := <-ticker.C:
			for id, until := range pending {
				if !until.IsZero() && !now.Before(until) {
					delete(pending, id)
				}
			}
			ops, err := a.store.ScheduledHARounds(ctx, a.cfg.Hostname)
			if err != nil {
				a.log.Warn("read scheduled HA rounds", "err", err)
				continue
			}
			for _, op := range ops {
				if _, busy := pending[op.ID]; busy {
					continue
				}
				var b haBinding
				var state haRoundState
				if json.Unmarshal([]byte(op.Payload), &b) != nil || b.Interval < time.Second || op.Round > 0 && (json.Unmarshal([]byte(op.RoundData), &state) != nil || now.Sub(state.Confirmed) < b.Interval) {
					continue
				}
				pending[op.ID] = time.Time{}
				workers.Go(func() {
					result := attempt{job: op.ID}
					args := []string{"ha", "sync", op.ID, "--round", strconv.FormatInt(op.Round, 10), "--request-id", uuid.NewString()}
					work := transfer.WithPriority(a.transferContext(ctx), transfer.Sync)
					if _, err := a.cmdHAPreCopy(work, op.Actor, commandRequest{args: args}); err != nil {
						result.retry = time.Now().Add(max(30*time.Second, b.Interval))
						a.log.Warn("scheduled HA sync failed", "job", op.ID, "err", err)
					}
					select {
					case done <- result:
					case <-ctx.Done():
					}
				})
			}
		}
	}
}
