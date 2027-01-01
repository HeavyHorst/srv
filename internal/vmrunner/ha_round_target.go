package vmrunner

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"srv/internal/storage"
)

// The marker keeps even the diskless witness out of ordinary HA transitions.
// Attempted includes a possible lvcreate without a durable UUID receipt.
type haTargetState struct {
	Capacity     bool   `json:",omitempty"`
	AllocationID string `json:",omitempty"`
	Attempted    int
	Pool         string
	Configuring  bool
	Activating   bool
	AbortID      string
}

func (s *Server) haRoundTarget(ctx context.Context, node int, req HARoundRequest) (HAResult, error) {
	job := req.Job
	base := req.Set
	base.Nodes = [3]HAPlacement{}
	if !reflect.DeepEqual(base, job.Set) {
		return HAResult{}, errors.New("invalid HA pre-copy target identity")
	}
	cleanup := false
	switch req.Action {
	case "reserve", "reserve-status", "allocate", "configure", "link", "ready", "bootstrap", "synced", "check":
	case "demote", "down", "purge":
		if req.Action == "demote" && node != base.Source {
			return HAResult{}, errors.New("only source may demote a pre-copy target")
		}
		cleanup = true
	default:
		return HAResult{}, errors.New("invalid HA pre-copy target action")
	}
	q := job
	q.Set, q.PreCopy, q.Action = req.Set, nil, req.Action
	if cleanup {
		q.Action = "reserve" // allow partial placement on abort only
	}
	if err := q.validate(s.config.HA, node); err != nil {
		return HAResult{}, err
	}
	dir := filepath.Join(s.haRoot(), base.ResourceID)
	// Serialize even abort-before-reserve with placement publication. A
	// witness has no name journal, so it too needs a durable tombstone.
	_, statErr := os.Lstat(dir)
	if req.Action == "reserve" || req.Action == "reserve-status" || cleanup && errors.Is(statErr, os.ErrNotExist) {
		root, err := s.lockHARoot(ctx)
		if err != nil {
			return HAResult{}, err
		}
		defer root.Close()
		if req.Action == "reserve-status" {
			return s.readHAReservation(ctx, node, q, dir, &job)
		}
		unlock, err := s.lockTargetJob(ctx, node, job, "")
		if err != nil {
			return HAResult{}, err
		}
		defer unlock()
		if req.Action == "reserve" {
			result, err := s.reserveHALocked(ctx, node, q, dir, &haTargetState{Capacity: node != 2})
			if err != nil || node == 2 || result.Step != "reserved" {
				return result, err
			}
			if err := s.changeRoundSpace(ctx, node, job, false); err != nil {
				return HAResult{}, err
			}
			return result, nil
		}
		return abortBeforeReserveLocked(node, req, q, dir)
	}
	lock, err := lockHADir(ctx, dir)
	if err != nil {
		return HAResult{}, err
	}
	defer lock.Close()
	ctx = storage.WithInheritedLock(ctx, lock)
	r, err := readHARecord(dir)
	if err != nil {
		return HAResult{}, err
	}
	if _, err := os.Lstat(filepath.Join(dir, "handoff-v1.json")); !errors.Is(err, os.ErrNotExist) {
		return HAResult{}, errors.New("HA handoff already decided")
	}
	if cleanup && node == base.Source && r.Step == "synced" {
		// Require the source's closed receipt even for demotion. A restored
		// coordinator must not tear down a verified or partly adopted set.
		state, err := readHARoundJournal(dir, req)
		if err != nil || !state.Closed {
			return HAResult{}, errors.New("HA source round not closed")
		}
	}
	var closedID string
	if cleanup && r.Step == "purged" && r.Pending == "" {
		closedID = req.ID
	}
	unlock, err := s.lockTargetJob(ctx, node, job, closedID)
	if err != nil {
		return HAResult{}, err
	}
	// An active target blocks precopy-abort until purged. Don't hold the
	// guest name across the initial resync: stop must remain possible.
	unlock()
	old := r.Request
	old.Action, old.Set.Nodes = "reserve", [3]HAPlacement{}
	want := q
	want.Action, want.Set = "reserve", base
	if r.RoundTarget == nil || !reflect.DeepEqual(old, want) || r.RetainedLocal || r.Digest != "" {
		return HAResult{}, errors.New("HA pre-copy target binding mismatch")
	}
	for i, p := range r.Request.Set.Nodes {
		if p.Port != 0 && !(cleanup && req.Set.Nodes[i].Port == 0) && !reflect.DeepEqual(p, req.Set.Nodes[i]) {
			return HAResult{}, errors.New("HA pre-copy placement changed")
		}
	}
	d := haDRBD{h: s.config.HA, node: node, dir: dir, set: q.Set, lvs: r.LVs}
	if cleanup {
		d.set = r.Request.Set // never use remote device numbers for teardown
		return d.cleanupTarget(ctx, s, req, r)
	}
	boot, err := hostBootID()
	if err != nil || r.BootID != boot || r.Pending != "" && !r.retryAllocation(q) || r.RoundTarget.AbortID != "" {
		return HAResult{}, errors.New("HA pre-copy target requires recovery")
	}
	if node != 2 {
		key := haSpaceKey(job.Set)
		holds, err := readPoolHolds(blockDir)
		if err != nil || !r.RoundTarget.Capacity || holds[key].Pool == "" || r.RoundTarget.Pool != "" && r.RoundTarget.Pool != holds[key].Pool {
			return HAResult{}, errors.Join(err, errors.New("missing or changed HA pool reservation"))
		}
		if node == base.Source {
			jobs, err := storage.ReadDiskReservations(filepath.Dir(s.config.InstancesDir))
			if err != nil || jobs[key] == nil {
				return HAResult{}, errors.Join(err, errors.New("missing HA filesystem reservation"))
			}
		}
	}
	if req.Action == "check" || req.Action == "synced" && r.Step == "synced" {
		q.Action = "synced"
		if r.Step != "synced" || !reflect.DeepEqual(q, r.Request) {
			return HAResult{}, errors.New("HA pre-copy target not synced")
		}
		if err := r.verifyLVs(ctx, d); err != nil {
			return HAResult{}, err
		}
		if req.Action == "check" {
			if err := d.checkRoundCapacity(ctx); err != nil {
				return HAResult{}, err
			}
		}
		// Require zero out-of-sync KiB per disk on each data host. The
		// diskless witness has no bitmap, but must see both current peers.
		phase := "backup-live"
		if node == 2 {
			phase = "primary-idle"
		}
		if err := d.inspect(ctx, phase); err != nil {
			return HAResult{}, err
		}
		result := r.result()
		if req.Action == "check" {
			if req.Round == 0 && req.Parent == req.ID && node != 2 && strings.Contains(r.RoundTarget.Pool, "/") {
				registry := blockRegistry{blockDir, loadBlockState}
				if err := registry.settleReplica(ctx, q.Set, r.LVs); err != nil {
					return HAResult{}, err
				}
			}
			result.Step = "checked"
		}
		return result, syncDirectory(dir)
	}
	if q.Action == "allocate" {
		// The flattened HARequest only identifies the job, not this sync.
		// Bind the sync when publishing the first allocation intent, never
		// infer it from a retry of a legacy pending or completed record.
		if req.Round != 0 || req.Parent != "" || req.Digest != "" {
			return HAResult{}, errors.New("invalid HA allocation round")
		}
		if r.Step == "reserved" && r.Pending == "" && r.Request.Action == "reserve" && r.RoundTarget.AllocationID == "" {
			r.RoundTarget.AllocationID = req.ID
		} else {
			completed := r.Step == "allocated" && r.Pending == "" && reflect.DeepEqual(q, r.Request)
			if r.RoundTarget.AllocationID != req.ID || !completed && !r.retryAllocation(q) || node == 2 && len(r.LVs) != 0 {
				return HAResult{}, errors.New("HA allocation receipt mismatch")
			}
			if node != 2 {
				if err := s.haRecoveryRegistry.recoverReplicaReceipts(ctx, d.h.Data[node].Pool, &r, dir); err != nil {
					return HAResult{}, err
				}
			}
			if completed {
				return r.result(), syncDirectory(dir)
			}
		}
	} else if reflect.DeepEqual(q, r.Request) {
		// Lost acknowledgement. Never repeat lvcreate, up or --force.
		return r.result(), syncDirectory(dir)
	}
	next, err := r.next(q, node)
	if err != nil {
		return HAResult{}, err
	}
	if q.Action != "allocate" {
		if err := r.verifyLVs(ctx, d); err != nil {
			return HAResult{}, err
		}
	}
	if q.Action == "configure" {
		r.RoundTarget.Configuring = true
		// Only after the final absence proof can an interrupted up have
		// created the resource. Especially important on the diskless node.
		d.beforeActivate = func() error {
			r.RoundTarget.Activating = true
			return r.write(dir)
		}
	}
	r.Request, r.Pending = q, q.Action
	if err := r.write(dir); err != nil {
		return HAResult{}, err
	}
	if err := s.executeHA(ctx, &r, d); err != nil {
		return HAResult{}, err
	}
	r.Step, r.Pending = next, ""
	return r.result(), r.write(dir)
}

func abortBeforeReserveLocked(node int, req HARoundRequest, q HARequest, dir string) (HAResult, error) {
	if q.Set.Nodes[node].Port != 0 {
		return HAResult{}, errors.New("missing HA pre-copy placement journal")
	}
	boot, err := hostBootID()
	if err != nil {
		return HAResult{}, err
	}
	r := haRecord{Request: q, Step: "purged", BootID: boot, RoundTarget: &haTargetState{AbortID: req.ID}}
	if err := r.publishLocked(dir); err != nil {
		return HAResult{}, err
	}
	return targetCleanupResult(req, r), nil
}

func (s *Server) lockTargetJob(ctx context.Context, node int, job HARequest, closedID string) (func(), error) {
	if node == 2 {
		return func() {}, nil
	}
	unlock, err := s.lockNameContext(ctx, job.Name)
	if err != nil {
		return nil, err
	}
	j, err := s.readPreCopy(job.Name)
	closed, aborted := j.Aborted[job.OperationID]
	// The other runner may have lost the final abort reply. Only an inert
	// purged receipt can be replayed against the exact closed job.
	if err == nil && closedID != "" && aborted && closed.AbortID == closedID {
		if b, err := json.Marshal(job); err == nil && receiptKey(string(b)) == closed.Digest {
			return unlock, nil
		}
	}
	if err != nil || aborted || !reflect.DeepEqual(j.Active, &job) {
		unlock()
		return nil, errors.New("missing or stale HA pre-copy reservation")
	}
	return unlock, nil
}
