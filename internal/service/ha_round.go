package service

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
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
	AllocationID       string `json:",omitempty"`
	Parent             string
	Started, Confirmed time.Time
	FullPass           time.Duration `json:",omitempty"`
	Result             *vmrunner.HADataResult
	Estimate           string
	Commit             string              `json:",omitempty"`
	Released           int                 `json:",omitempty"`
	Activation         *vmrunner.HAPreCopy `json:",omitempty"`
}

// Construct the runner request only after removing private disk information
// from the peer and all guest information from the witness binding.
func (b haBinding) applyRound(ctx context.Context, c *vmrunner.Client) (vmrunner.HAResult, error) {
	q := *b.Round
	q.Job = b.Request
	return c.ApplyHARound(ctx, q)
}

var errHAPlacementRejected = errors.New("HA peer rejected placement")

func (a *App) roundStep(ctx context.Context, b haBinding, node int, action, step string) (vmrunner.HAResult, error) {
	b.Round.Action = action
	r, err := a.callHA(ctx, node, b)
	if err != nil && action == "reserve" {
		b.Round.Action = "reserve-status"
		r, err = a.callHA(ctx, node, b)
	}
	if err != nil {
		return r, fmt.Errorf("HA round %s node %d: %w", action, node, err)
	}
	want := b.Round.Set
	if node != 2 && (action == "probe" || action == "reserve" || action == "check" || action == "commit-probe") && !r.PoolAdmission {
		return r, errors.New("HA runner lacks pool admission")
	}
	if action == "reserve" {
		if node == 1-want.Source && r.Step == "reserve-rejected" && r.Rejection != "" && r.RoundID == b.Round.ID && r.RoundAction == "reserve" && reflect.DeepEqual(want, r.Set) {
			return r, errHAPlacementRejected
		}
		if !r.WitnessFirst || r.Set.Nodes[node].Port == 0 {
			return r, errors.New("missing witness-first placement")
		}
		want.Nodes[node] = r.Set.Nodes[node]
	}
	if r.RoundID != b.Round.ID || r.RoundAction != b.Round.Action || r.Step != step || !reflect.DeepEqual(want, r.Set) {
		return r, fmt.Errorf("invalid HA round %s receipt on node %d", action, node)
	}
	return r, nil
}

func (a *App) syncHA(ctx context.Context, job store.HAOperation, b haBinding, id string, round int64) (op store.HAOperation, err error) {
	op = job
	state := haRoundState{Set: b.Request.Set}
	receipt, e := a.store.HAOperation(ctx, id)
	resume := e == nil
	if resume {
		if !receipt.MatchesPreCopyRequest(job, "sync", round) {
			return op, errors.New("HA sync ID already bound")
		}
		if receipt.Phase == "completed" && receipt.Step == "prepared" && receipt.Round == round+1 {
			op.Phase, op.Step, op.Round, op.RoundData = "running", "prepared", receipt.Round, receipt.RoundData
			return op, nil
		}
		var saved haRoundState
		if round != 0 || job.Round != 0 || job.Action != "precopy-enable" || job.Step != "copying" || job.Phase != "recovery_required" ||
			receipt.Step != job.Step || receipt.Phase != job.Phase || receipt.Round != round || receipt.RoundData != job.RoundData || json.Unmarshal([]byte(job.RoundData), &saved) != nil {
			return op, errors.New("HA sync ID already bound")
		}
		state.AllocationID, state.Boots, state.Set.Nodes = id, saved.Boots, saved.Set.Nodes
		if !reflect.DeepEqual(saved, state) {
			return op, errors.New("invalid HA allocation checkpoint")
		}
		for _, p := range state.Set.Nodes {
			if p.Port == 0 || len(p.Minors) != len(state.Set.Sizes) {
				return op, errors.New("incomplete HA allocation placement")
			}
		}
	} else if !errors.Is(e, sql.ErrNoRows) {
		return op, e
	} else if round != op.Round || op.Phase != "running" || (op.Action != "precopy-enable" && op.Action != "precopy-disable") {
		return op, errors.New("stale HA pre-copy round or invalid job")
	}
	b.Request.Action = "precopy-reserve"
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
	reverse := op.Action == "precopy-disable"
	if reverse {
		all = nil // The live capture validates the existing Primary, not a round target.
	}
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
		if r.BootID == "" || (round > 0 || resume) && state.Boots[node] != r.BootID {
			rejected = errors.New("HA host restarted")
			break
		}
		state.Boots[node] = r.BootID
	}
	cancel()
	if resume {
		if rejected != nil {
			return op, rejected
		}
		op, err = a.store.SaveHARound(ctx, op, id, "resume-allocation", "")
	} else {
		op, err = a.store.BeginHARound(ctx, op, id, job.Actor, round)
	}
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
		if !resume {
			if err = save("copying"); err != nil {
				return op, err
			}
		}
		if !reverse {
			// Reserve locally first so the runner can find remote placements
			// even after a SQLite rollback.
			stages = haPrepareStages(source)
		}
	}
	check := haStage{"check", "checked", all}
	stages = append(stages, check, haStage{"copy", "prepared", []int{source}}, check)
	previous := state.Started
	for _, stage := range stages {
		if resume && stage.action == "reserve" {
			continue
		}
		if stage.action == "allocate" && !resume {
			// The witness placed last. Pin its placement on the standby too,
			// before even the first allocation can lose its acknowledgement.
			peer := 1 - source
			r, e := a.roundStep(ctx, b, peer, "probe", "supported")
			if e != nil || r.BootID != state.Boots[peer] {
				return op, errors.Join(e, errors.New("unconfirmed HA standby placement"))
			}
			state.AllocationID = id
			if err = save("copying"); err != nil {
				return op, err
			}
		}
		if stage.action == "copy" {
			if err = save("dirty"); err != nil {
				return op, err
			}
			state.Started = time.Now()
		}
		for _, node := range stage.nodes {
			var r vmrunner.HAResult
			var e error
			if reverse {
				inst, lookup := a.store.GetInstance(ctx, job.Name)
				if lookup != nil {
					return op, lookup
				}
				work := vmrunner.WithHAPeerCheck(ctx, a.checkHAReplica)
				data, copyErr := a.provisioner.SyncHAReturn(work, inst, b.Request, id, round)
				r.Data, e = &data, copyErr
			} else {
				r, e = a.roundStep(ctx, b, node, stage.action, stage.step)
			}
			if errors.Is(e, errHAPlacementRejected) {
				abortID := uuid.NewSHA1(uuid.NameSpaceOID, []byte("ha-abort:"+op.ID)).String()
				return op, errors.Join(e, a.cleanupHARound(ctx, b, op, abortID))
			}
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
					verified := d.WrittenBytes
					if reverse {
						verified = size
					}
					if d.ID != b.Request.Disks[i].ID || d.WrittenBytes < 0 || d.WrittenBytes > d.ReadBytes || d.ReadBytes > size || d.VerifiedBytes != verified || round == 0 && d.WrittenBytes != size {
						return op, errors.New("invalid HA disk accounting")
					}
				}
				state.Result, state.Parent = r.Data, id
				// The post-copy check can now settle the replica promise on
				// both data hosts. The pre-copy check never carries this ID.
				q.Parent = id
			}
		}
		// Close the retry window durably before configure or any later step.
		if stage.action == "allocate" {
			state.AllocationID = ""
			if err = save("copying"); err != nil {
				return op, err
			}
		}
	}
	state.Confirmed = time.Now()
	if round == 0 {
		// Only this round is guaranteed to read, write and verify every byte.
		state.FullPass = state.Confirmed.Sub(state.Started)
	}
	state.Estimate = state.estimate(previous, b, a.cfg.HA.Data[source].Pool, a.transfers)
	err = save("prepared")
	return op, err
}

func (s haRoundState) estimate(previous time.Time, b haBinding, pool string, limits transfer.Budget) string {
	gap, elapsed := s.Started.Sub(previous), s.Confirmed.Sub(s.Started)
	if previous.IsZero() || gap <= 0 || elapsed <= 0 {
		return "unknown: sync again"
	}
	// Rates already combine host and pool caps. Unlimited and concurrency-only
	// limits add no floor to the measured duration.
	rates := func(pool string) [4]int64 {
		r, ok := limits.Rates[pool]
		if !ok {
			r = limits.Rates[""]
		}
		return r
	}
	ioTime := func(bytes, rate int64) float64 {
		if rate <= 0 {
			return 0
		}
		return float64(bytes) * float64(time.Second) / float64(rate)
	}
	drbd, candidate := rates(pool), rates("")
	reverse := b.Request.PreCopy.Direction == "disable"
	var changed, total, copyIO, scanIO, restoreIO float64
	for i, d := range s.Result.Disks {
		size := s.Set.Sizes[i]
		local := rates(b.Request.Disks[i].Block.Storage)
		changed += float64(d.WrittenBytes)
		total += float64(size)
		if reverse {
			read := ioTime(size, drbd[transfer.Read])
			// Live rounds exercise the private candidate, not the fenced LVs.
			if b.Budget > 0 && b.Request.Disks[i].Block.Token != "" && (local[transfer.Read] <= 0 || local[transfer.Write] <= 0) {
				return "unknown: missing original disk I/O limits"
			}
			copyIO += read + 2*ioTime(size, candidate[transfer.Read]) + ioTime(d.WrittenBytes, candidate[transfer.Write])
			scanIO += 2*read + 3*ioTime(size, local[transfer.Read])
			restoreIO += ioTime(size, local[transfer.Write])
		} else {
			copyIO += ioTime(d.ReadBytes, local[transfer.Read]) + ioTime(d.WrittenBytes, drbd[transfer.Write]) + ioTime(d.VerifiedBytes, drbd[transfer.Read])
		}
	}
	if changed >= total || changed > 0 && elapsed >= gap {
		return "not converging"
	}
	if b.Budget > 0 && s.FullPass <= 0 {
		return "unknown: missing full copy measurement"
	}
	// Enable uses the same source scan and changed-block readback as the
	// fresh round. Keep one round of margin, independent of target size.
	fresh := max(float64(elapsed), copyIO)
	handoff := fresh
	if reverse {
		// Beyond the three reads in the final candidate round, restore reads
		// the Primary twice and originals twice; retire reads originals again.
		// All originals may need rewriting, independent of candidate churn.
		handoff = max(5*fresh/3, scanIO) + max(float64(s.FullPass), restoreIO)
	}
	const reserve = 15 * time.Second
	cost := float64(reserve) + handoff + 1.5*fresh*max(1, (fresh+float64(reserve))/float64(gap))
	if cost >= 1<<63 {
		return "unknown: estimate overflow"
	}
	d := time.Duration(math.Ceil(cost))
	if b.Budget > 0 && d > b.Budget {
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
					// The first job is visible while enable still holds the VM
					// lock for peer admission. No round has started in that case.
					if _, err := a.cmdHAPreCopy(work, op.Actor, commandRequest{args: args}); err != nil && !(op.Round == 0 && errors.Is(err, errPreCopyBusy)) {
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
