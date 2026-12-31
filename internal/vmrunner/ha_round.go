package vmrunner

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"golang.org/x/sys/unix"
	"srv/internal/storage"
)

const haRoundEndpoint = "/vm/ha-round-v1"

// Job is the unplaced reservation. Set gains one placement per reserve reply.
type HARoundRequest struct {
	Job    HARequest `json:"job"`
	Set    HASet     `json:"set"`
	Action string    `json:"action"`
	Round  int64     `json:"round"`
	ID     string    `json:"id"`
	Parent string    `json:"parent,omitempty"`
	Digest string    `json:"digest,omitempty"`
}

func (c *Client) ApplyHARound(ctx context.Context, req HARoundRequest) (HAResult, error) {
	var r HAResult
	err := c.post(ctx, haRoundEndpoint, req, &r)
	if err == nil && (r.RoundID != req.ID || r.RoundAction != req.Action) {
		return HAResult{}, errors.New("wrong HA round receipt")
	}
	return r, err
}

func (s *Server) handleHARound(w http.ResponseWriter, r *http.Request) {
	var req HARoundRequest
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	d.DisallowUnknownFields()
	if r.Method != http.MethodPost || d.Decode(&req) != nil || d.Decode(new(any)) != io.EOF {
		respondError(w, 400, errors.New("invalid HA round request"))
		return
	}
	if _, err := loadedHAVersion(); err != nil {
		respondError(w, 409, err)
		return
	}
	res, err := s.applyHARound(r.Context(), req)
	if err != nil {
		respondError(w, 409, err)
		return
	}
	res.RoundID, res.RoundAction = req.ID, req.Action
	switch req.Action {
	case "probe", "reserve", "reserve-status", "check", "commit-probe":
		res.PoolAdmission = s.config.HAHost != s.config.HA.Witness.Name
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(res)
}

func (s *Server) applyHARound(ctx context.Context, req HARoundRequest) (HAResult, error) {
	var zero HAResult
	node, err := s.haNode()
	if err != nil || s.haMaintenance {
		return zero, errors.New("HA rounds require an active host")
	}
	j := req.Job
	base := req.Set
	base.Nodes = [3]HAPlacement{}
	if !reflect.DeepEqual(base, j.Set) || j.OperationID != base.RequestID || j.Generation != 1 || j.Action != "precopy-reserve" ||
		j.Rejoin != nil || j.TakeoverBoot != "" || !canonicalColdUUID(req.ID) || req.ID == j.OperationID || req.Round < 0 {
		return zero, errors.New("invalid HA round identity")
	}
	if node == 2 {
		if j.PreCopy != nil {
			return zero, errors.New("private preparation on witness")
		}
		j.Action = "reserve"
	} else if j.PreCopy == nil || j.PreCopy.Direction != "enable" {
		return zero, errors.New("HA copy requires an enable reservation")
	}
	if err := j.validate(s.config.HA, node); err != nil {
		return zero, err
	}
	switch req.Action {
	case "probe":
		if node != 2 {
			journal, err := s.readPreCopy(j.Name)
			if err != nil || !reflect.DeepEqual(journal.Active, &j) {
				return zero, errors.New("missing HA round reservation")
			}
		}
		boot, err := hostBootID()
		return HAResult{Set: req.Set, BootID: boot, Step: "supported"}, err
	case "commit-probe", "adopt", "activate":
		return s.haHandoff(ctx, node, req)
	case "copy", "cleanup", "final":
		if node != base.Source {
			return zero, errors.New("only the source may copy")
		}
		return s.localHARound(ctx, req)
	case "reserve", "reserve-status", "allocate", "configure", "link", "ready", "bootstrap", "synced", "check", "demote", "down", "purge":
		return s.haRoundTarget(ctx, node, req)
	default:
		return zero, errors.New("unknown HA round action")
	}
}

// Persist both generations before touching a snapshot or target. A dirty
// attempt can only be cleaned up, even if SQLite rolls back to a clean round.
type haRoundJournal struct {
	Closed                    bool
	Job                       string
	Round                     int64
	Parent, Candidate, Digest string
	Sequences                 []uint64
	Origins                   []haImageIdentity `json:",omitempty"`
	Final                     *haFinalReceipt   `json:",omitempty"`
}

func (state haRoundJournal) valid(job HARequest) bool {
	if state.Job != job.OperationID || state.Round < 0 {
		return false
	}
	if state.Final != nil && (state.Round == 0 || state.Candidate != "" || state.Final.Data.Digest != state.Digest || len(state.Final.Data.Disks) != len(job.Disks) || len(state.Origins) != len(job.Disks)) {
		return false
	}
	if state.Candidate != "" && (!canonicalColdUUID(state.Candidate) || state.Candidate == state.Parent || state.Candidate == state.Job || state.Closed) {
		return false
	}
	if state.Round == 0 {
		return (state.Closed || state.Candidate != "") && state.Parent == "" && state.Digest == "" && state.Sequences == nil
	}
	if state.Closed || !canonicalColdUUID(state.Parent) || state.Parent == state.Job || len(state.Digest) != 64 || len(state.Sequences) != len(job.Disks) {
		return false
	}
	seen := make(map[uint64]bool)
	for _, seq := range state.Sequences {
		if seq == 0 || seen[seq] {
			return false
		}
		seen[seq] = true
	}
	_, err := hex.DecodeString(state.Digest)
	return err == nil
}

// SQLite can be behind even the first write. Check independent local evidence
// before treating a missing journal as pristine or releasing any generation.
func readHARoundJournal(dir string, req HARoundRequest) (haRoundJournal, error) {
	var state haRoundJournal
	data, err := readBackupFile(filepath.Join(dir, "copy-v1.json"))
	switch {
	case errors.Is(err, os.ErrNotExist):
		if req.Round != 0 || req.Parent != "" || req.Digest != "" {
			return state, errors.New("missing HA round journal")
		}
		state.Job = req.Job.OperationID
	case err != nil:
		return state, err
	default:
		if json.Unmarshal(data, &state) != nil || !state.valid(req.Job) || !state.Closed && req.Round > state.Round {
			return state, errors.New("invalid HA round journal")
		}
		// atomicColdJSON writes every field. A dropped Candidate must not
		// silently turn a dirty attempt into a confirmed parent.
		canonical, err := json.Marshal(state)
		if err != nil || !bytes.Equal(data, canonical) {
			return state, errors.New("incomplete HA round journal")
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return state, err
	}
	for _, entry := range entries {
		if name, ok := strings.CutPrefix(entry.Name(), "round-"); ok {
			id, _, _ := strings.Cut(name, ".")
			if id == "" || id != state.Candidate && id != state.Parent {
				return state, errors.New("unaccounted HA round artifact")
			}
		}
	}
	// The intent survives even the last owner removal. A crash between
	// journal and intent writes can leave the previous parent's intent.
	intent, err := readBackupFile(filepath.Join(dir, "copy-intent.json"))
	if errors.Is(err, os.ErrNotExist) {
		if req.Action != "cleanup" && state.Round > 0 {
			return state, errors.New("missing HA round intent")
		}
	} else if err != nil {
		return state, err
	} else if !state.Closed {
		var id string
		if json.Unmarshal(intent, &id) != nil || id == "" || id != state.Candidate && id != state.Parent {
			return state, errors.New("unaccounted HA round intent")
		}
	}
	return state, nil
}

func (s *Server) localHARound(ctx context.Context, req HARoundRequest) (out HAResult, err error) {
	mark := s.haTimer(req.ID, req.Action)
	j := req.Job
	dir := filepath.Join(s.haRoot(), j.Set.ResourceID)
	lock, err := lockHADir(ctx, dir)
	if req.Action == "cleanup" && req.Round == 0 && req.Parent == "" && req.Digest == "" && req.Set.Nodes[j.Set.Source].Port == 0 && errors.Is(err, os.ErrNotExist) {
		return HAResult{Set: req.Set, Step: "clean"}, nil
	}
	if err != nil {
		return out, err
	}
	defer lock.Close()
	ctx, unlock, err := s.lockNameInherited(storage.WithInheritedLock(ctx, lock), j.Name)
	if err != nil {
		return out, err
	}
	defer unlock()
	r, err := readHARecord(dir)
	if err != nil || r.RoundTarget == nil || r.Request.fence() != j.fence() {
		return out, errors.New("HA round target changed")
	}
	path := filepath.Join(dir, "copy-v1.json")
	state, err := readHARoundJournal(dir, req)
	if err != nil {
		return out, err
	}
	// Even before the first copy has opened its journal, close admission
	// under the resource lock. A delayed copy must not race demotion.
	if req.Action == "cleanup" && r.Step == "purged" && state.Parent == "" && state.Candidate == "" {
		return HAResult{Set: req.Set, Step: "clean"}, syncDirectory(dir)
	}
	p, err := s.readPreCopy(j.Name)
	if err != nil || !reflect.DeepEqual(p.Active, &j) {
		return out, errors.New("HA round reservation changed")
	}
	if _, err := os.Lstat(filepath.Join(dir, "handoff-v1.json")); !errors.Is(err, os.ErrNotExist) {
		return out, errors.New("HA handoff already decided")
	}
	if state.Final != nil {
		if req.Action == "final" && state.Final.Binding == req.handoffBinding() && r.Pending == "" {
			return s.replayHAFinal(ctx, req, r, state, dir)
		}
		return out, errors.New("HA final round sealed for handoff")
	}
	if req.Action == "cleanup" {
		for _, id := range []string{state.Candidate, state.Parent} {
			if id != "" {
				if err := s.releaseHARound(ctx, j, dir, id); err != nil {
					return out, err
				}
			}
		}
		return HAResult{Set: req.Set, Step: "clean"}, atomicColdJSON(path, haRoundJournal{Job: j.OperationID, Closed: true}, 0600)
	}
	boot, err := hostBootID()
	if err != nil || state.Closed || r.RoundTarget.AbortID != "" || boot != r.BootID || r.Step != "synced" || r.Pending != "" || !reflect.DeepEqual(req.Set, r.Request.Set) ||
		state.Round != req.Round || state.Parent != req.Parent || state.Digest != req.Digest || state.Candidate != "" || req.ID == state.Parent {
		return out, errors.New("unconfirmed or dirty HA copy base")
	}
	placed := j
	placed.PreCopy, placed.Action, placed.Set = nil, "synced", req.Set
	if err := placed.validate(s.config.HA, j.Set.Source); err != nil {
		return out, err
	}
	if !reflect.DeepEqual(placed, r.Request) || r.RetainedLocal || r.Digest != "" {
		return out, errors.New("HA round target binding mismatch")
	}
	final := req.Action == "final"
	if final && (state.Round == 0 || len(state.Origins) != len(j.Disks)) {
		return out, errors.New("missing live HA source identities")
	}
	if err := s.checkHARoundGuest(ctx, j, boot, final); err != nil {
		return out, err
	}
	if state.Origins, err = s.haRoundOrigins(j, state.Origins, final); err != nil {
		return out, err
	}
	d := haDRBD{h: s.config.HA, node: j.Set.Source, set: req.Set, lvs: r.LVs, dir: dir}
	if err := r.verifyLVs(ctx, d); err != nil {
		return out, err
	}
	if final {
		if err := d.inspect(ctx, "backup-live"); err != nil {
			return out, err
		}
	}
	if s.transfers != nil {
		ctx = s.transfers.Budget.Context(ctx, "")
	}
	minors := req.Set.Nodes[d.node].Minors
	targets := make([]haCopyFile, len(minors))
	seq := make([]uint64, len(minors))
	defer func() { err = errors.Join(err, closeHACopyFiles(targets)) }()
	if state.Round > 0 {
		for i := range targets {
			targets[i].seq = state.Sequences[i]
			if targets[i].seq == 0 {
				return out, errors.New("missing target sequence")
			}
		}
	}
	if err := d.pinCopyFiles(targets, unix.O_RDWR); err != nil {
		return out, err
	}
	for i := range targets {
		seq[i] = targets[i].seq
	}
	if err := ctx.Err(); err != nil {
		return out, err
	}
	check := func(ctx context.Context) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := d.checkCopyFiles(targets); err != nil {
			return err
		}
		return d.synced(ctx)
	}
	if err := d.synced(ctx); err != nil {
		return out, err
	}
	state.Candidate = req.ID
	key := haSpaceKey(j.Set)
	ctx = storage.WithDiskReservation(ctx, key)
	ctx = context.WithValue(ctx, haSnapshotOwner{}, key)
	if final {
		state.Final = &haFinalReceipt{Binding: req.handoffBinding()}
	}
	mark("admission")
	result, err := s.copyHARound(ctx, j, dir, state, targets, check)
	if err != nil {
		return out, err
	}
	mark("copy-total")
	if err := check(ctx); err != nil {
		return out, err
	}
	if final {
		if err := closeHACopyFiles(targets); err != nil {
			return out, err
		}
		mark("unpin")
		if err := inspectHandoff(d, ctx, r, seq, true); err != nil {
			return out, err
		}
		mark("target-verification")
	}
	if err := s.checkHARoundGuest(ctx, j, boot, final); err != nil {
		return out, err
	}
	if _, err := s.haRoundOrigins(j, state.Origins, final); err != nil {
		return out, err
	}
	mark("recheck")
	if state.Parent != "" {
		if err := s.releaseHARound(ctx, j, dir, state.Parent); err != nil {
			return out, err
		}
	}
	mark("release")
	step := "prepared"
	if final {
		state.Final.Data, step = result, "verified"
	} else {
		state.Round++
	}
	state.Parent, state.Candidate, state.Digest, state.Sequences = req.ID, "", result.Digest, seq
	if err := atomicColdJSON(path, state, 0600); err != nil {
		return out, err
	}
	return HAResult{Step: step, BootID: boot, Set: req.Set, Data: &result}, nil
}
