package vmrunner

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"time"

	"srv/internal/storage"
)

func (s *Server) haTimer(id, action string) func(string) {
	if s.log == nil || action == "copy" || action == "cleanup" {
		return func(string) {}
	}
	last := time.Now()
	return func(step string) {
		now := time.Now()
		s.log.Info("HA runner timing", "operation", id, "action", action, "step", step, "duration_ms", now.Sub(last).Milliseconds())
		last = now
	}
}

func (req HARoundRequest) handoffBinding() string {
	b, _ := json.Marshal(req)
	return receiptKey("ha-handoff-v1:" + string(b))
}

var releaseHandoffSpace = (*Server).changeRoundSpace

var inspectHandoff = func(d haDRBD, ctx context.Context, r haRecord, seq []uint64, admission bool) error {
	if d.node == d.set.Source {
		if err := d.verifyHAFinal(ctx, seq); err != nil {
			return err
		}
	}
	if err := r.verifyLVs(ctx, d); err != nil {
		return err
	}
	if d.node == 2 {
		return d.inspect(ctx, "primary-idle")
	}
	if admission {
		if err := d.checkRoundCapacity(ctx); err != nil {
			return err
		}
	}
	return d.inspect(ctx, "backup-live") // includes the peer's out-of-sync count
}

// The immutable decision survives conversion to an ordinary HA record. It
// binds the commit ID separately from the enable operation (generation 1).
func (s *Server) haHandoff(ctx context.Context, node int, req HARoundRequest) (HAResult, error) {
	mark := s.haTimer(req.ID, req.Action)
	var zero HAResult
	job := req.Job
	q := job
	q.Action, q.PreCopy, q.Set = "synced", nil, req.Set
	if err := q.validate(s.config.HA, node); err != nil {
		return zero, err
	}
	source := node == q.Set.Source
	activate := req.Action == "activate"
	if activate {
		if source {
			return zero, errors.New("cannot activate HA source as standby")
		}
		// Activation must match the exact adoption, including the final digest.
		req.Action = "adopt"
	}
	adopt := req.Action == "adopt"
	if !adopt && req.Action != "commit-probe" {
		return zero, errors.New("invalid HA handoff action")
	}
	if digest, err := hex.DecodeString(req.Digest); err != nil || len(digest) != 32 || req.Round < 1 || !canonicalColdUUID(req.Parent) || req.Parent == job.OperationID || adopt != (req.ID == req.Parent) {
		return zero, errors.New("invalid HA handoff round")
	}
	dir := filepath.Join(s.haRoot(), q.Set.ResourceID)
	lock, err := lockHADir(ctx, dir)
	if err != nil {
		return zero, err
	}
	defer lock.Close()
	ctx = storage.WithInheritedLock(ctx, lock)
	r, err := readHARecord(dir)
	if err != nil {
		return zero, err
	}
	boot, err := hostBootID()
	if err != nil || r.BootID != boot || r.Pending != "" || r.RetainedLocal {
		return zero, errors.New("stale HA handoff record")
	}
	path := filepath.Join(dir, "handoff-v1.json")
	b, err := readBackupFile(path)
	decided := !errors.Is(err, os.ErrNotExist)
	if decided && (err != nil || !adopt || string(b) != `"`+req.handoffBinding()+`"`) {
		return zero, errors.New("conflicting HA handoff decision")
	}
	next := q
	next.Action = "standby"
	// No ordinary HA transition (including takeover-check) accepts adopted.
	// Only the source's post-SQLite-commit activation can publish standby.
	step := "adopted"
	digest := ""
	if source {
		next.Action, step, digest = "owned", "owned", req.Digest
	}
	done := r.RoundTarget == nil
	if done {
		matchingStep := r.Step == step || activate && r.Step == "standby"
		if !decided || !matchingStep || !reflect.DeepEqual(r.Request, next) || r.Digest != digest {
			return zero, errors.New("HA handoff no longer current")
		}
	} else if activate || r.Step != "synced" || r.RoundTarget.AbortID != "" || !reflect.DeepEqual(r.Request, q) || r.Digest != "" {
		return zero, errors.New("HA handoff target not synced")
	}
	var journal preCopyJournal
	if node != 2 {
		var unlock func()
		ctx, unlock, err = s.lockNameInherited(ctx, q.Name)
		if err != nil {
			return zero, err
		}
		defer unlock()
		journal, err = s.readPreCopy(q.Name)
		_, aborted := journal.Aborted[job.OperationID]
		reserved := !activate && reflect.DeepEqual(journal.Active, &job)
		released := done && journal.Active == nil
		if err != nil || journal.Disable != nil || aborted || !reserved && !released {
			return zero, errors.New("missing or conflicting HA handoff reservation")
		}
		if done {
			if err := s.matchHAFence(q); err != nil {
				return zero, err
			}
		} else if _, err := os.Lstat(s.haFencePath(q.Name)); !errors.Is(err, os.ErrNotExist) && (!decided || s.matchHAFence(q) != nil) {
			return zero, errors.New("conflicting HA handoff fence")
		}
		if !source {
			if err := s.storageIdleLocked(q.Name); err != nil {
				return zero, err
			}
			if err := checkPreCopyPeerClaims(haSourceRequest{Name: q.Name, Blocks: map[string]BlockVolume{}}, ctx, nil, 0); err != nil {
				return zero, err
			}
		}
	}
	d := haDRBD{h: s.config.HA, node: node, set: q.Set, lvs: r.LVs, dir: dir}
	var seq []uint64
	if source {
		state, err := readHARoundJournal(dir, req)
		if err != nil || state.Closed || state.Candidate != "" || state.Round != req.Round || state.Parent != req.Parent || state.Digest != req.Digest || (state.Final != nil) != adopt || len(state.Origins) != len(job.Disks) {
			return zero, errors.Join(err, errors.New("unverified HA handoff base"))
		}
		if err := s.checkHARoundGuest(ctx, job, boot, adopt); err != nil {
			return zero, err
		}
		if _, err := s.haRoundOrigins(job, state.Origins, adopt); err != nil {
			return zero, err
		}
		if !decided {
			if err := state.verifyProof(dir, job); err != nil {
				return zero, err
			}
		}
		seq = state.Sequences
	}
	mark("admission")
	if err := inspectHandoff(d, ctx, r, seq, !decided); err != nil {
		return zero, err
	}
	mark("inspect")
	if !adopt {
		if source {
			return HAResult{Set: q.Set, BootID: boot, Step: "gated-incremental"}, nil
		}
		// Older runners publish standby immediately on adoption.
		return HAResult{Set: q.Set, BootID: boot, Step: "gated"}, nil
	}
	if !decided {
		if err := atomicColdJSON(path, req.handoffBinding(), 0600); err != nil {
			return zero, err
		}
	} else if err := syncDirectory(dir); err != nil {
		return zero, err
	}
	if !done {
		if node != 2 {
			// The name lock and active pre-copy fence cover the installation
			// of the permanent HA fence. Neither start path is open here.
			if err := atomicColdJSON(s.haFencePath(q.Name), q.fence(), 0600); err != nil {
				return zero, err
			}
			mark("fence")
			if source {
				if err := s.releaseHARound(ctx, job, dir, req.ID); err != nil {
					return zero, err
				}
				mark("release")
			}
			if err := releaseHandoffSpace(s, ctx, node, job, true); err != nil {
				return zero, err
			}
			mark("reserved-space-release")
		}
		if err := inspectHandoff(d, ctx, r, seq, false); err != nil {
			return zero, err
		}
		mark("recheck")
		r.Request, r.Step, r.Digest, r.RoundTarget = next, step, digest, nil
		if err := r.write(dir); err != nil {
			return zero, err
		}
	}
	if node != 2 {
		if journal.Active != nil {
			journal.Active = nil
			if err := atomicColdJSON(s.preCopyPath(q.Name), journal, 0600); err != nil {
				return zero, err
			}
		} else if err := syncDirectory(s.receiptDir(q.Name)); err != nil {
			return zero, err
		}
	}
	if activate && r.Step == "adopted" {
		r.Step = "standby"
		if err := r.write(dir); err != nil {
			return zero, err
		}
	}
	mark("persist")
	return r.result(), nil
}
