package vmrunner

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	"golang.org/x/sys/unix"
	"srv/internal/config"
	"srv/internal/storage"
)

const haApplyEndpoint = "/vm/ha-apply-v1"

// A witness never exposes the VM runner mux, even to local clients.
func (s *Server) ServeHAWitness(ctx context.Context, path, group string) error {
	if s.config.HA == nil || s.config.HAHost != s.config.HA.Witness.Name {
		return errors.New("not a witness")
	}
	maintenance, err := config.HAMaintenance()
	if err != nil {
		return err
	}
	s.haMaintenance = maintenance
	l, err := listenUnixSocket(path, group)
	if err != nil {
		return err
	}
	defer os.Remove(path)
	mux := http.NewServeMux()
	mux.HandleFunc(haApplyEndpoint, s.handleHAApply)
	mux.HandleFunc(haRoundEndpoint, s.handleHARound)
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	stop := context.AfterFunc(ctx, func() { _ = server.Close() })
	defer stop()
	if err := server.Serve(l); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func (c *Client) ApplyHA(ctx context.Context, q HARequest) (HAResult, error) {
	var result HAResult
	err := c.post(ctx, haApplyEndpoint, q, &result)
	if err == nil && q.PreCopy != nil && !q.MatchesPreCopy(result) {
		return HAResult{}, errors.New("missing or mismatched HA pre-copy receipt")
	}
	return result, err
}

func (s *Server) handleHAApply(w http.ResponseWriter, r *http.Request) {
	var q haApplyRequest
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	d.DisallowUnknownFields()
	if r.Method != http.MethodPost || d.Decode(&q) != nil || d.Decode(new(any)) != io.EOF {
		respondError(w, 400, errors.New("invalid HA request"))
		return
	}
	if _, err := loadedHAVersion(); err != nil {
		respondError(w, 409, err)
		return
	}
	result, err := s.applyHARequest(r.Context(), q.HARequest, q.Displaced)
	if err != nil {
		respondError(w, 409, err)
		return
	}
	if q.Action == "reserve" || q.Action == "reserve-status" || q.Action == "precopy-check" || q.Action == "precopy-reserve" || q.Action == "precopy-status" {
		result.PoolAdmission = s.config.HAHost != s.config.HA.Witness.Name
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(result)
}

type haRecord struct {
	Request                       HARequest
	Step, Pending, BootID, Digest string
	LVs                           []haLV
	RetainedLocal                 bool
	StandbyOperation              string             `json:",omitempty"`
	TakeoverRechecked             bool               `json:",omitempty"`
	LiveOwner                     *HALiveOwner       `json:",omitempty"`
	LivePrevious                  string             `json:",omitempty"`
	LiveReservation               *HALiveReservation `json:",omitempty"`
	LiveStopped                   bool               `json:",omitempty"`
	RoundTarget                   *haTargetState     `json:",omitempty"`
	Disable                       *preCopyAbort      `json:",omitempty"`
}

func (r haRecord) result() HAResult {
	return HAResult{Set: r.Request.Set, Step: r.Step, Digest: r.Digest, BootID: r.BootID, WitnessFirst: r.Step == "reserved"}
}

func (s *Server) haNode() (int, error) {
	if h := s.config.HA; h != nil && s.config.HAHost != "" && filepath.IsAbs(s.config.JailerBaseDir) {
		for i, n := range [...]config.HANode{h.Data[0], h.Data[1], h.Witness} {
			if s.config.HAHost == n.Name {
				return i, nil
			}
		}
	}
	return 0, errors.New("HA helper not configured")
}

func (q HARequest) validate(h *config.HA, node int) error {
	set := q.Set
	if q.Action == "takeover" || q.Action == "takeover-status" {
		if node != set.Source || node == 2 || h.ManagementNodeID == "" || !canonicalColdUUID(q.TakeoverBoot) || q.Generation < 2 || q.OperationID == set.RequestID {
			return errors.New("invalid local HA takeover")
		}
	} else if q.TakeoverBoot != "" {
		return errors.New("unexpected HA takeover boot")
	}
	placement := q.Action == "reserve" || q.Action == "reserve-status" || q.Action == "reserve-cancel"
	if q.Generation <= 0 || placement && q.Generation != 1 {
		return errors.New("invalid HA generation")
	}
	if !canonicalColdUUID(set.ResourceID) || !canonicalColdUUID(set.RequestID) || !canonicalColdUUID(q.OperationID) || set.Topology != h.Digest() || set.Source < 0 || set.Source > 1 || len(set.Sizes) == 0 || len(set.Sizes) > 65535 {
		return errors.New("invalid HA identity or topology")
	}
	if hash, err := hex.DecodeString(set.ConfigHash); err != nil || len(hash) != 32 {
		return errors.New("invalid HA configuration digest")
	}
	for _, size := range set.Sizes {
		if size <= 0 || size%512 != 0 {
			return errors.New("invalid HA volume size")
		}
	}
	if node == 2 {
		if q.Name != "" || q.InstanceID != "" || len(q.Disks) != 0 {
			return errors.New("unexpected guest data on witness")
		}
	} else {
		if _, err := haCopyLayout(q); err != nil {
			return err
		}
		if !q.Disks[0].Attached {
			return errors.New("detached HA root")
		}
	}
	if q.PreCopy != nil || strings.HasPrefix(q.Action, "precopy-") {
		if err := q.validatePreCopy(node); err != nil {
			return err
		}
		if q.PreCopy.Direction == "enable" {
			return nil
		}
	}
	for i, p := range set.Nodes {
		if placement && p.Port == 0 && len(p.Minors) == 0 {
			continue
		}
		if p.Port < h.PortMin || p.Port > h.PortMax || len(p.Minors) != len(set.Sizes) {
			return fmt.Errorf("invalid HA placement on node %d", i)
		}
		seen := map[int]bool{}
		for _, minor := range p.Minors {
			if minor < h.MinorMin || minor > h.MinorMax || seen[minor] {
				return errors.New("invalid HA minor")
			}
			seen[minor] = true
		}
	}
	return nil
}

func (s *Server) haRoot() string { return filepath.Join(s.config.JailerBaseDir, ".ha-v1") }

func readHARecord(dir string) (haRecord, error) {
	var r haRecord
	b, err := os.ReadFile(filepath.Join(dir, "record.json"))
	if err != nil {
		return r, err
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return r, err
	}
	if r.Request.Set.ResourceID != filepath.Base(dir) || r.Step == "" {
		return r, errors.New("invalid HA journal")
	}
	return r, nil
}

func (r haRecord) write(dir string) error {
	return atomicColdJSON(filepath.Join(dir, "record.json"), r, 0600)
}

// publishLocked installs the first record under the HA root lock. Every entry
// in the root must be readable, so even abandoned staging dirs belong outside it.
func (r haRecord) publishLocked(dir string) error {
	root := filepath.Dir(dir)
	parent := filepath.Dir(root)
	stage, err := os.MkdirTemp(parent, ".ha-stage-*")
	if err != nil {
		return err
	}
	// write syncs both record.json and its containing directory.
	if err := r.write(stage); err != nil {
		os.RemoveAll(stage)
		return err
	}
	if err := unix.Renameat2(unix.AT_FDCWD, stage, unix.AT_FDCWD, dir, unix.RENAME_NOREPLACE); err != nil {
		os.RemoveAll(stage)
		return err
	}
	return errors.Join(syncDirectory(root), syncDirectory(parent))
}

func lockHADir(ctx context.Context, dir string) (*os.File, error) {
	f, err := storage.OpenNoSymlinks(dir, unix.O_RDONLY|unix.O_DIRECTORY)
	if err != nil {
		return nil, err
	}
	if err := flockContext(ctx, f, unix.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// Only assignment of shared numbers is serialized across VMs. The resource
// lock stays with commands so a helper restart cannot overtake an old child.
func (s *Server) lockHARoot(ctx context.Context) (*os.File, error) {
	root := s.haRoot()
	if err := os.MkdirAll(root, 0700); err != nil {
		return nil, err
	}
	if err := checkBlockOwner(root, unix.S_IFDIR); err != nil {
		return nil, err
	}
	if err := syncDirectory(filepath.Dir(root)); err != nil {
		return nil, err
	}
	return lockHADir(ctx, root)
}

func (s *Server) reserveHA(ctx context.Context, node int, q HARequest, dir string) (HAResult, error) {
	lock, err := s.lockHARoot(ctx)
	if err != nil {
		return HAResult{}, err
	}
	defer lock.Close()
	if q.Action != "reserve" {
		return s.readHAReservation(ctx, node, q, dir, nil)
	}
	result, err := s.reserveHALocked(ctx, node, q, dir, nil)
	if err == nil && result.Step == "reserved" && node != 2 {
		err = s.changeRoundSpace(ctx, node, q, false)
	}
	return result, err
}

// The HA root lock serializes this read with publication of both the
// placement and the hold. A placement alone cannot attest to admission.
func (s *Server) readHAReservation(ctx context.Context, node int, q HARequest, dir string, job *HARequest) (HAResult, error) {
	lock, err := lockHADir(ctx, dir)
	if err != nil {
		return HAResult{}, err
	}
	defer lock.Close()
	var target *haTargetState
	if job != nil {
		unlock, err := s.lockTargetJob(ctx, node, *job, "")
		if err != nil {
			return HAResult{}, err
		}
		defer unlock()
		target = &haTargetState{Capacity: node != 2}
	}
	r, err := readHARecord(dir)
	if err != nil {
		return HAResult{}, err
	}
	cancel := q.Action == "reserve-cancel"
	q.Action = "reserve"
	if !cancel && q.Set.Nodes[node].Port == 0 {
		q.Set.Nodes[node] = r.Request.Set.Nodes[node]
	}
	if q.OperationID != q.Set.RequestID || !reflect.DeepEqual(q, r.Request) || !reflect.DeepEqual(target, r.RoundTarget) || r.Step != "reserved" || r.Pending != "" || len(r.LVs) != 0 {
		return HAResult{}, errors.New("unconfirmed HA reservation")
	}
	if node != 2 && target == nil {
		if err := s.matchHAFence(q); err != nil {
			return HAResult{}, err
		}
	}
	if cancel {
		boot, err := hostBootID()
		if err != nil || boot != r.BootID || node != q.Set.Source || target != nil || r.RetainedLocal ||
			q.Set.Nodes[node].Port == 0 || q.Set.Nodes[1-node].Port != 0 || q.Set.Nodes[2].Port != 0 {
			return HAResult{}, errors.New("not a local HA placement")
		}
		unlock, err := s.lockNameContext(ctx, q.Name)
		if err != nil {
			return HAResult{}, err
		}
		defer unlock()
		if err := s.checkPreCopyFence(q.Name); err != nil {
			return HAResult{}, err
		}
		if err := s.storageIdleLocked(q.Name); err != nil {
			return HAResult{}, err
		}
		path := s.haFencePath(q.Name)
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || s.matchHAFence(q) != nil {
			return HAResult{}, errors.New("unconfirmed HA placement fence")
		}
		// Reject delayed allocation before releasing capacity or local starts.
		r.Step = "purged"
		if err := r.write(dir); err != nil {
			return HAResult{}, err
		}
		if err := s.updateRoundSpace(ctx, s.haRecoveryRegistry, node, q, true); err != nil {
			return HAResult{}, err
		}
		if err := os.Remove(path); err != nil {
			return HAResult{}, err
		}
		if err := syncDirectory(filepath.Dir(path)); err != nil {
			return HAResult{}, err
		}
		// Older runners returned purged without releasing the start fence.
		return HAResult{Set: q.Set, Step: "reserve-cancelled", BootID: r.BootID}, nil
	}
	// A failed directory sync after rename leaves a visible but uncertain
	// receipt. Finish publication even on the diskless witness.
	boot, err := hostBootID()
	if err != nil || r.BootID != boot || q.Set.Nodes[node].Port == 0 || q.validate(s.config.HA, node) != nil {
		return HAResult{}, errors.Join(err, errors.New("invalid or stale HA placement"))
	}
	if err := errors.Join(syncColdStateDir(dir), syncColdStateDir(s.haRoot())); err != nil {
		return HAResult{}, err
	}
	if node != 2 {
		if err := syncColdStateDir(s.receiptDir(q.Name)); err != nil {
			return HAResult{}, err
		}
		if job != nil {
			q.PreCopy = job.PreCopy
		}
		q.Action = "reserve-status"
		if err := s.updateRoundSpace(ctx, s.haRecoveryRegistry, node, q, false); err != nil {
			return HAResult{}, err
		}
	}
	return r.result(), nil
}

var reserveHAPlacement = haReserve

func (s *Server) reserveHALocked(ctx context.Context, node int, q HARequest, dir string, target *haTargetState) (HAResult, error) {
	root := s.haRoot()
	if q.OperationID != q.Set.RequestID {
		return HAResult{}, errors.New("wrong reservation request")
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return HAResult{}, err
	}
	var others []HASet
	for _, e := range entries {
		r, err := readHARecord(filepath.Join(root, e.Name()))
		if err != nil {
			return HAResult{}, err
		}
		if e.Name() == q.Set.ResourceID {
			if target != nil && q.Set.Nodes[node].Port != 0 && !reflect.DeepEqual(q.Set.Nodes[node], r.Request.Set.Nodes[node]) {
				return HAResult{}, errors.New("conflicting HA target placement")
			}
			q.Set.Nodes[node] = r.Request.Set.Nodes[node]
			if r.Step != "reserved" || r.Pending != "" || !reflect.DeepEqual(target, r.RoundTarget) || !reflect.DeepEqual(q, r.Request) {
				return HAResult{}, errors.New("HA reservation conflict")
			}
			if err := syncDirectory(dir); err != nil {
				return HAResult{}, err
			}
			return r.result(), syncDirectory(root)
		}
		if r.Step != "retired" && r.Step != "purged" {
			if r.Request.Set.Topology != q.Set.Topology || node != 2 && (r.Request.Name == q.Name || r.Request.InstanceID == q.InstanceID) {
				return HAResult{}, errors.New("HA name or topology conflict")
			}
			others = append(others, r.Request.Set)
		}
	}
	if target != nil && q.Set.Nodes[node].Port != 0 {
		return HAResult{}, errors.New("missing HA target placement journal")
	}
	p, err := reserveHAPlacement(ctx, s.config.HA, node, q.Set, others)
	if err != nil {
		if node == 1-q.Set.Source {
			result := HAResult{Set: q.Set, Step: "reserve-rejected", Rejection: err.Error()}
			if target == nil {
				if q.Set.Nodes[q.Set.Source].Port == 0 || q.Set.Nodes[node].Port != 0 || q.Set.Nodes[2].Port != 0 {
					return HAResult{}, errors.New("not a fresh HA standby placement")
				}
				// Cold enable has no later abort round. Persist the refusal
				// before acknowledging it so a delayed reserve cannot win.
				boot, err := hostBootID()
				if err != nil {
					return HAResult{}, err
				}
				r := haRecord{Request: q, Step: "purged", BootID: boot}
				if err := s.rejectHAPlacement(ctx, r, dir); err != nil {
					return HAResult{}, err
				}
				result.BootID = boot
			}
			return result, nil
		}
		return HAResult{}, err
	}
	q.Set.Nodes[node] = p
	boot, err := hostBootID()
	if err != nil {
		return HAResult{}, err
	}
	r := haRecord{Request: q, Step: "reserved", BootID: boot, RoundTarget: target}
	if node != 2 && target == nil {
		if err := s.bindHAFence(ctx, q.fence(), &r); err != nil {
			return HAResult{}, err
		}
	}
	if err := r.publishLocked(dir); err != nil {
		return HAResult{}, err
	}
	return r.result(), nil
}

func (q HARequest) fence() haStartFence {
	return haStartFence{Name: q.Name, InstanceID: q.InstanceID, ResourceID: q.Set.ResourceID, RequestID: q.Set.RequestID}
}

func (s *Server) matchHAFence(q HARequest) error {
	b, err := os.ReadFile(s.haFencePath(q.Name))
	if err != nil {
		return err
	}
	var fence haStartFence
	if json.Unmarshal(b, &fence) != nil || fence != q.fence() {
		return errors.New("HA start binding mismatch")
	}
	return nil
}

func (s *Server) haOwned(ctx context.Context, req StartRequest, pinned bool) (HARequest, error) {
	return s.inspectHAOwner(ctx, req, pinned, nil)
}

func (s *Server) inspectHAOwner(ctx context.Context, req StartRequest, pinned bool, live *haBackupIntent) (HARequest, error) {
	node, err := s.haNode()
	if err != nil {
		return HARequest{}, err
	}
	if !canonicalColdUUID(req.HAResource) || node == 2 {
		return HARequest{}, errors.New("invalid HA start")
	}
	// Live and final return reads use the active reservation themselves.
	// Neither can treat the superseded owner as current after commit.
	if j, err := s.readPreCopy(req.Name); err != nil || j.Disable != nil {
		return HARequest{}, errors.Join(err, errors.New("cannot confirm HA owner during disable"))
	}
	dir := filepath.Join(s.haRoot(), req.HAResource)
	if err := s.recoverBackupIntent(dir, true); err != nil {
		return HARequest{}, fmt.Errorf("HA backup recovery required: %w", err)
	}
	r, err := readHARecord(dir)
	if err != nil {
		return HARequest{}, err
	}
	q := r.Request
	boot, err := hostBootID()
	if err != nil || boot != r.BootID || r.Step != "owned" || r.Pending != "" || r.Disable != nil || node != q.Set.Source || q.Name != req.Name || q.InstanceID != req.InstanceID || q.Generation != req.HAGeneration || q.validate(s.config.HA, node) != nil {
		return HARequest{}, errors.New("HA ownership not confirmed for this boot")
	}
	if _, err := loadedHAVersion(); err != nil {
		return HARequest{}, err
	}
	if err := s.matchHAFence(q); err != nil {
		return HARequest{}, err
	}
	d := haDRBD{h: s.config.HA, node: node, set: q.Set, lvs: r.LVs, dir: dir}
	d.reference, err = s.readHAReference(dir, r)
	if err != nil {
		return HARequest{}, err
	}
	if err := r.verifyLVs(ctx, d); err != nil {
		return HARequest{}, err
	}
	phase := "synced"
	switch q.Action {
	case "owned", "acquire", "recover-owner":
	case "takeover":
		if !r.takeoverReceipt(node) {
			return HARequest{}, errors.New("invalid HA takeover receipt")
		}
		phase = "takeover-primary"
		if pinned { // haCheckDRBD checks openers against each held descriptor.
			phase = "takeover-pinned"
		}
	default:
		return HARequest{}, errors.New("unexpected HA owner action")
	}
	if live != nil {
		if err := matchBackupDisks(q, live.Binding); err != nil {
			return HARequest{}, err
		}
		if err := s.bindLiveOwner(&d, live.Owner, q, boot); err != nil {
			return HARequest{}, err
		}
		// Even after a takeover require two current copies and the witness.
		d.live, phase = true, "backup-live"
		d.backup = live
	}
	if err := d.inspect(ctx, phase); err != nil {
		return HARequest{}, err
	}
	if live != nil {
		// Repeat the kernel and process checks under the capacity lock,
		// without acquiring the block registry twice or appending origins.
		d.backup = nil
		live.guard = &d
	}
	return q, nil
}

func (r haRecord) verifyLVs(ctx context.Context, d haDRBD) error {
	if d.node == 2 {
		if len(r.LVs) != 0 {
			return errors.New("unexpected witness storage")
		}
		return nil
	}
	return verifyHAReplicas(ctx, d.h.Data[d.node].Pool, d.set, r.LVs, d.reference)
}

func (r haRecord) takeoverReceipt(node int) bool {
	q := r.Request
	return q.Action == "takeover" && node != 2 && node == q.Set.Source && q.Generation > 1 &&
		canonicalColdUUID(q.TakeoverBoot) && q.TakeoverBoot == r.BootID && canonicalColdUUID(r.StandbyOperation) &&
		canonicalColdUUID(q.OperationID) && q.OperationID != q.Set.RequestID &&
		r.StandbyOperation != q.OperationID && (r.Step == "standby" && r.Pending == "takeover" ||
		r.Step == "owned" && r.Pending == "" && !r.TakeoverRechecked)
}

func (r haRecord) retryAllocation(q HARequest) bool {
	return r.Step == "reserved" && r.Pending == "allocate" && q.Action == "allocate" && reflect.DeepEqual(r.Request, q)
}

// A new operation ID is mandatory at each destructive operation boundary.
// The allocation's request ID and local disk descriptors never change.
func (r haRecord) next(q HARequest, node int) (string, error) {
	old := r.Request
	if r.takeoverReceipt(node) {
		switch q.Action {
		case "takeover-status":
			old.Action = q.Action
			if reflect.DeepEqual(old, q) {
				return "owned", nil
			}
		case "takeover-check":
			// Only the original standby binding may request a fresh proof.
			old.Action, old.OperationID, old.TakeoverBoot = q.Action, r.StandbyOperation, ""
			old.Generation--
			old.Set.Source = 1 - node
			if r.Pending == "takeover" && reflect.DeepEqual(old, q) {
				return "standby", nil
			}
		case "takeover":
			if r.Pending == "takeover" && r.TakeoverRechecked && reflect.DeepEqual(old, q) {
				return "owned", nil
			}
		}
		return "", errors.New("HA takeover requires exact reconciliation")
	}
	if r.Pending != "" && !r.retryAllocation(q) {
		return "", errors.New("unfinished HA action requires recovery")
	}
	if q.Action == "allocate" && (r.Pending == "" || node == 2) && len(r.LVs) != 0 {
		return "", errors.New("unexpected HA allocation receipts")
	}
	switch r.Step {
	case "owned":
		if node != old.Set.Source || old.Action != "owned" && old.Action != "acquire" && old.Action != "recover-owner" {
			return "", errors.New("conflicting HA ownership record")
		}
	case "standby":
		if node == old.Set.Source || old.Action != "standby" && old.Action != "switch-standby" && old.Action != "recover-standby" {
			return "", errors.New("conflicting HA standby record")
		}
	case "recover-up", "recover-check":
		if old.Action != r.Step {
			return "", errors.New("conflicting HA recovery record")
		}
	}
	if r.Step == "reserved" {
		for i, p := range old.Set.Nodes {
			if i != node && p.Port == 0 {
				old.Set.Nodes[i] = q.Set.Nodes[i]
			}
		}
	}
	source := node == q.Set.Source
	boundary := q.Action == "restore" || q.Action == "down" && !source || q.Action == "purge" ||
		q.Action == "switch-check" || q.Action == "release" || q.Action == "recover-up" ||
		q.Action == "acquire" || q.Action == "takeover" || q.Action == "switch-standby" && node == 2
	if q.Action == "takeover" {
		if !source || node == 2 || r.BootID == "" || old.TakeoverBoot != "" || r.StandbyOperation != "" || r.TakeoverRechecked {
			return "", errors.New("invalid HA standby for takeover")
		}
		old.TakeoverBoot = r.BootID
	}
	if q.Action == "acquire" || q.Action == "switch-standby" || q.Action == "takeover" {
		if old.Generation <= 0 || q.Generation <= old.Generation {
			return "", errors.New("invalid HA generation change")
		}
		old.Set.Source = 1 - old.Set.Source
		old.Generation++
	}
	if boundary {
		if !canonicalColdUUID(old.OperationID) || q.OperationID == old.OperationID || q.OperationID == q.Set.RequestID {
			return "", errors.New("reused HA operation ID")
		}
		old.OperationID = q.OperationID
	}
	old.Action = q.Action
	if !reflect.DeepEqual(old, q) {
		return "", errors.New("HA journal binding mismatch")
	}
	if q.disableStep() {
		return r.nextDisable(q, node)
	}
	switch r.Step + "/" + q.Action {
	case "reserved/allocate":
		return "allocated", nil
	case "allocated/configure":
		return "configured", nil
	case "configured/link":
		if node != 2 {
			return "linked", nil
		}
	case "configured/ready":
		if node == 2 {
			return "ready", nil
		}
	case "linked/ready":
		if node != 2 {
			return "ready", nil
		}
	case "ready/bootstrap":
		if source {
			return "initialized", nil
		}
	case "initialized/synced":
		if source {
			return "synced", nil
		}
	case "ready/synced":
		if !source {
			return "synced", nil
		}
	case "synced/copy":
		if source {
			return "copied", nil
		}
	case "synced/standby":
		if !source {
			return "standby", nil
		}
	case "copied/owned":
		if source && r.Digest != "" {
			return "owned", nil
		}
	case "standby/switch-check", "standby/takeover-check":
		if !source {
			return "standby", nil
		}
	case "owned/release":
		if source {
			return "released", nil
		}
	case "released/switch-standby":
		if !source && node != 2 && r.Request.Action == "release" {
			return "standby", nil
		}
	case "standby/switch-standby":
		if node == 2 {
			return "standby", nil
		}
	case "standby/acquire", "standby/takeover":
		if source {
			return "owned", nil
		}
	case "owned/recover-up", "standby/recover-up":
		return "recover-up", nil
	case "recover-up/recover-check":
		return "recover-check", nil
	case "recover-check/recover-owner":
		if source {
			return "owned", nil
		}
	case "recover-check/recover-standby":
		if !source {
			return "standby", nil
		}
	case "retired/purge":
		return "purged", nil
	}
	return "", fmt.Errorf("invalid HA transition %s/%s", r.Step, q.Action)
}

func (q HARequest) disableStep() bool {
	return q.Action == "restore" || q.Action == "demote" || q.Action == "down" || q.Action == "retire"
}

func (r haRecord) nextDisable(q HARequest, node int) (string, error) {
	source := node == q.Set.Source
	switch {
	case r.Step == "owned" && q.Action == "restore" && source:
		return "restored", nil
	case r.Step == "restored" && q.Action == "demote" && source:
		return "demoted", nil
	case q.Action == "down" && (r.Step == "demoted" && source || r.Step == "standby" && !source):
		return "down", nil
	case r.Step == "down" && q.Action == "retire":
		return "retired", nil
	}
	return "", fmt.Errorf("invalid HA transition %s/%s", r.Step, q.Action)
}

// Once both hosts have held the guest, keep the standby's local disks
// fenced through purge and later enable cycles, including on replay.
func (r *haRecord) retireLocal(q HARequest, node int) {
	if node != 2 {
		r.RetainedLocal = node != q.Set.Source && (q.Generation > 1 || r.RetainedLocal)
	}
}

// Only the last confirmed operation is replayable. Never dispatch a command
// on replay, even if the observed role no longer matches the receipt.
func (r haRecord) replayPhase(q HARequest, node int) string {
	if r.Pending != "" || !reflect.DeepEqual(r.Request, q) {
		return ""
	}
	source := node == q.Set.Source
	switch r.Step + "/" + q.Action {
	case "allocated/allocate":
		return "allocated"
	case "restored/restore":
		if source {
			return "primary-idle"
		}
	case "demoted/demote":
		if source {
			return "secondary"
		}
	case "down/down", "retired/retire":
		return "absent"
	case "released/release":
		if source {
			return "secondary"
		}
	case "standby/switch-standby", "recover-check/recover-check":
		if !source || r.Step == "recover-check" {
			// The new owner may already have promoted.
			return "recover"
		}
	case "owned/acquire", "owned/recover-owner":
		if source {
			return "synced"
		}
	case "standby/recover-standby":
		if !source {
			return "synced"
		}
	case "recover-up/recover-up":
		return "recover-up"
	}
	return ""
}

func (s *Server) applyHA(ctx context.Context, q HARequest) (HAResult, error) {
	return s.applyHARequest(ctx, q, nil)
}

func (s *Server) applyHARequest(ctx context.Context, q HARequest, displaced *HARequest) (HAResult, error) {
	node, err := s.haNode()
	if err != nil {
		return HAResult{}, err
	}
	proof := q.ReturnProof
	peerRelease := q.Action == "precopy-release" && node != q.Set.Source
	if proof != nil && (!peerRelease && (q.Action != "restore" || node != q.Set.Source) || !canonicalColdUUID(proof.Commit) || len(proof.Digest) != 64) {
		return HAResult{}, errors.New("invalid HA return proof")
	}
	if !peerRelease {
		q.ReturnProof = nil
	}
	rejoin := strings.HasPrefix(q.Action, "rejoin-")
	if rejoin != (q.Rejoin != nil) || s.haMaintenance && !rejoin {
		return HAResult{}, errors.New("invalid maintenance action")
	}
	if displaced != nil {
		if !rejoin || !s.haMaintenance || node != 1-q.Set.Source || !canonicalColdUUID(q.TakeoverBoot) ||
			q.Rejoin.Live != nil && q.Rejoin.Live.BootID != q.TakeoverBoot || q.Rejoin.Owner != nil || q.Rejoin.Returning != nil || q.Rejoin.Reservation != nil || q.Rejoin.Grant != nil ||
			q.Action != "rejoin-preflight" && q.Action != "rejoin-probe" && q.Action != "rejoin-isolate" {
			return HAResult{}, errors.New("unexpected displaced preparation")
		}
		q.TakeoverBoot = ""
	}
	if err := q.validate(s.config.HA, node); err != nil {
		return HAResult{}, err
	}
	if q.PreCopy != nil {
		return s.applyPreCopy(ctx, node, q)
	}
	dir := filepath.Join(s.haRoot(), q.Set.ResourceID)
	if q.Action == "reserve" || q.Action == "reserve-status" || q.Action == "reserve-cancel" {
		return s.reserveHA(ctx, node, q, dir)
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
	if r.RoundTarget != nil {
		return HAResult{}, errors.New("HA pre-copy target is not a committed replica")
	}
	replay := r.replayPhase(q, node)
	completePending := false
	var journal preCopyJournal
	if node != 2 {
		journal, err = s.readPreCopy(q.Name)
		if err != nil {
			return HAResult{}, err
		}
		if err := journal.admitDisable(q, r, node); err != nil {
			return HAResult{}, err
		}
		if q.Action == "restore" {
			closed := journal.Aborted[q.OperationID]
			if proof != nil && (journal.Disable == nil || closed.AbortID != proof.Commit || closed.Verified != proof.Digest) || proof == nil && journal.Disable != nil {
				return HAResult{}, errors.New("missing or mismatched HA return proof")
			}
		}
	} else if r.Disable != nil {
		return HAResult{}, errors.New("unexpected witness disable binding")
	}
	// The witness has only the resource journal. Reconcile an exact intent
	// only if the resource and its configuration are already absent.
	witnessTeardown := node == 2 && (q.Action == "down" || q.Action == "retire")
	if (journal.Disable != nil || witnessTeardown) && r.Pending == q.Action && q.Action != "restore" {
		// Propose a receipt only. Verify its postcondition before writing it,
		// never dispatch the pending command a second time.
		r.Step, err = r.nextDisable(q, node)
		if err != nil {
			return HAResult{}, err
		}
		if r.Step == "retired" {
			r.retireLocal(q, node)
		}
		r.Pending = ""
		replay = r.replayPhase(q, node)
		if replay == "" {
			return HAResult{}, errors.New("missing disable recovery phase")
		}
		completePending = true
	}
	// Inspect the durable intent under the same resource lock as capture,
	// before replay, journal writes or device commands. Fenced takeover
	// does not depend on backup recovery.
	if node != 2 && !strings.HasPrefix(q.Action, "takeover") {
		if displaced != nil {
			if err := s.checkDisplacedPreCopy(ctx, node, q, r, *displaced); err != nil {
				return HAResult{}, err
			}
		} else if journal.Active != nil {
			return HAResult{}, errors.New("HA pre-copy reservation blocks operation")
		}
		if q.Action == "backup-check" || replay != "" && q.disableStep() {
			err = s.recoverBackupIntent(dir, true)
		} else {
			err = s.reconcileBackup(ctx, dir, nil)
		}
		if err != nil {
			return HAResult{}, fmt.Errorf("HA backup recovery required: %w", err)
		}
	}
	if q.Action == "backup-check" {
		// A running owner cannot pass storageIdleLocked. This read only
		// attests backup clearance, never ownership or permission to start.
		if node != q.Set.Source || r.Request.fence() != q.fence() || r.Request.Generation != q.Generation ||
			!reflect.DeepEqual(r.Request.Set, q.Set) || !reflect.DeepEqual(r.Request.Disks, q.Disks) || r.BootID == "" {
			return HAResult{}, errors.New("HA backup check binding mismatch")
		}
		if err := s.checkHAReference(ctx, dir, r); err != nil {
			return HAResult{}, err
		}
		return HAResult{Set: q.Set, Step: "backup-clear", BootID: r.BootID}, nil
	}
	if rejoin {
		result, err := s.rejoinHA(ctx, node, q, r, dir, displaced)
		if err == nil {
			result.RejoinVersion = q.Rejoin.Version
		}
		return result, err
	}
	if r.LiveOwner != nil && (r.Step == "isolated" || r.Step == "connecting") {
		return HAResult{}, errors.New("live rejoin in progress")
	}
	r.LiveOwner, r.LivePrevious, r.LiveReservation, r.LiveStopped = nil, "", nil, false
	var next string
	if replay == "" {
		switch {
		case journal.Disable != nil && r.Pending == "precopy-release":
			// admitDisable already matched both receipts and the first action.
			previous := r
			previous.Pending = ""
			next, err = previous.next(q, node)
		case journal.Disable != nil && r.Pending == "restore" && q.Action == "restore" && reflect.DeepEqual(r.Request, q):
			// Repeat the full comparison, never trust partially written locals.
			next, err = r.nextDisable(q, node)
		default:
			next, err = r.next(q, node)
		}
		if err != nil {
			return HAResult{}, err
		}
	}
	boot, err := hostBootID()
	if err != nil || r.BootID == "" || boot != r.BootID && (q.Action != "recover-up" || replay != "") {
		return HAResult{}, errors.New("HA boot changed; recovery required")
	}
	if node != 2 {
		var unlock func()
		ctx, unlock, err = s.lockNameInherited(ctx, q.Name)
		if err != nil {
			return HAResult{}, err
		}
		defer unlock()
		if replay != "" && q.Action == "retire" && !r.RetainedLocal {
			if node != q.Set.Source && q.Generation > 1 {
				return HAResult{}, errors.New("missing retained HA standby disks")
			}
			if info, err := os.Lstat(s.haFencePath(q.Name)); !errors.Is(err, os.ErrNotExist) &&
				(err != nil || !info.Mode().IsRegular() || journal.Disable == nil || s.matchHAFence(q) != nil) {
				return HAResult{}, errors.New("unexpected HA start fence after retirement")
			}
		} else if q.Action != "purge" || r.RetainedLocal {
			if err := s.matchHAFence(q); err != nil {
				return HAResult{}, err
			}
		}
		if err := s.storageIdleLocked(q.Name); err != nil {
			return HAResult{}, err
		}
		if !strings.HasPrefix(q.Action, "takeover") && replay == "" {
			if err := s.dropHAReference(ctx, dir, false); err != nil {
				return HAResult{}, err
			}
		}
	}
	d := haDRBD{h: s.config.HA, node: node, set: q.Set, lvs: r.LVs, dir: dir}
	if replay != "" {
		if err := s.verifyHAReplay(ctx, r, d, replay, journal); err != nil {
			return HAResult{}, err
		}
		if completePending {
			if err := r.write(dir); err != nil {
				return HAResult{}, err
			}
		} else if err := syncDirectory(dir); err != nil {
			return HAResult{}, err
		}
		return r.result(), s.finishDisable(r, journal)
	}
	if r.retryAllocation(q) && node != 2 {
		if err := s.haRecoveryRegistry.recoverReplicaReceipts(ctx, d.h.Data[node].Pool, &r, dir); err != nil {
			return HAResult{}, err
		}
	}
	// A sealed restore verifies the replica LVs together with the Primary
	// before and after the copy, including under the exclusive pins.
	if q.Action != "allocate" && proof == nil {
		if err := r.verifyLVs(ctx, d); err != nil {
			return HAResult{}, err
		}
	}
	// A pending handoff may already have released the staging hold.
	if q.Action == "copy" || r.Pending == "" && (q.Action == "owned" || q.Action == "standby") {
		if err := d.checkRoundCapacity(ctx); err != nil {
			return HAResult{}, err
		}
	}
	if q.Action == "takeover-check" {
		result := r.result()
		err := d.inspect(ctx, q.Action)
		if err == errOwnerAbsent {
			if r.Pending == "takeover" {
				result.Set = q.Set
				r.TakeoverRechecked = true
				if err := r.write(dir); err != nil {
					return HAResult{}, err
				}
			}
			result.OwnerAbsent = true
			return result, nil
		}
		if r.Pending != "" && err == nil {
			return HAResult{}, errors.New("previous HA owner reconnected")
		}
		return result, err
	}
	if q.Action == "takeover-status" {
		if err := d.inspect(ctx, "takeover-primary"); err != nil {
			return HAResult{}, err
		}
		if r.Pending == "" {
			return r.result(), syncDirectory(dir)
		}
		r.Pending, r.Step, r.TakeoverRechecked = "", next, false
		return r.result(), r.write(dir)
	}
	if q.Action == "switch-check" || q.Action == "recover-check" {
		if err := d.checkConfig(); err != nil {
			return HAResult{}, err
		}
		if q.Action == "switch-check" {
			return r.result(), haWait(ctx, 30*time.Second, d.synced)
		}
		// Peers may still be connecting after up. A failed read must not
		// leave a pending command that blocks another check.
		if err := haWait(ctx, 2*time.Minute, func(ctx context.Context) error { return d.inspect(ctx, "recover") }); err != nil {
			return HAResult{}, err
		}
		r.Request, r.Step = q, next
		return r.result(), r.write(dir)
	}
	if q.Action == "takeover" {
		// Never turn a pre-existing Primary into a reconcilable promotion
		// intent. Check again after the durable write, before drbdadm.
		if err := d.inspect(ctx, "takeover-secondary"); err != nil {
			return HAResult{}, err
		}
		if err := s.invalidatePreCopy(q); err != nil {
			return HAResult{}, err
		}
		if r.Pending == "" {
			r.StandbyOperation = r.Request.OperationID
		}
		r.TakeoverRechecked = false
	}
	begin := func() error {
		r.Request, r.Pending, r.BootID = q, q.Action, boot
		if proof != nil {
			r.Digest = proof.Digest
		}
		return r.write(dir)
	}
	if q.Action == "restore" {
		check, pinned := d.synced, d.synced
		if proof != nil {
			check = func(ctx context.Context) error { return inspectHAReplay(ctx, r, d, "primary-idle") }
			pinned = func(ctx context.Context) error { return inspectHAReplay(ctx, r, d, "synced") }
		}
		if err := check(ctx); err != nil {
			return HAResult{}, err
		}
		digest, e := s.restoreHAReturn(ctx, q, journal, pinned, begin)
		// Even a failed journal write is ambiguous. Only attest rejection
		// while the original owner receipt is still untouched.
		if e != nil && r.Pending == "" {
			return HAResult{Set: q.Set, Step: "restore-rejected", BootID: boot, Previous: r.Request.OperationID, RestoreID: q.OperationID, Rejection: e.Error()}, nil
		}
		if e != nil {
			return HAResult{}, fmt.Errorf("HA restore: %w", e)
		}
		if r.Pending != "restore" || proof != nil && digest != proof.Digest {
			return HAResult{}, errors.New("unconfirmed HA restore intent or digest")
		}
		r.Digest = digest
		err = check(ctx)
	} else {
		if err := begin(); err != nil {
			return HAResult{}, err
		}
		err = s.executeHA(ctx, &r, d)
	}
	if err != nil {
		return HAResult{}, fmt.Errorf("HA %s: %w", q.Action, err)
	}
	r.Pending, r.Step = "", next
	if err := r.write(dir); err != nil {
		return HAResult{}, err
	}
	return r.result(), s.finishDisable(r, journal)
}

// Keep the name fenced through the durable retirement receipt. A crash
// between the two writes can only be completed by exact retirement replay.
func (s *Server) finishDisable(r haRecord, j preCopyJournal) error {
	if r.Step != "retired" || j.Disable == nil {
		return nil
	}
	if !r.RetainedLocal {
		// The resource receipt is durable. A replay may already have
		// unlinked the matching fence but not yet synced its directory.
		path := s.haFencePath(j.Name)
		if info, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			if err != nil || !info.Mode().IsRegular() || s.matchHAFence(r.Request) != nil {
				return errors.New("HA start fence changed during retirement")
			}
			if err := os.Remove(path); err != nil {
				return err
			}
		}
		if err := syncDirectory(s.receiptDir(j.Name)); err != nil {
			return err
		}
	}
	j.Disable, j.Version = nil, 1
	return atomicColdJSON(s.preCopyPath(j.Name), j, 0600)
}

var inspectHAReplay = func(ctx context.Context, r haRecord, d haDRBD, phase string) error {
	if err := r.verifyLVs(ctx, d); err != nil {
		return err
	}
	if phase == "absent" {
		if _, err := os.Lstat(d.path()); !errors.Is(err, os.ErrNotExist) {
			return errors.New("unexpected DRBD configuration after teardown")
		}
		role, err := d.targetRole(ctx)
		if err != nil || role != "" {
			return errors.Join(err, errors.New("cannot confirm DRBD teardown"))
		}
		return nil
	}
	return d.inspect(ctx, phase)
}

var replayLocalDigest = (*Server).haLocalDigest

func (s *Server) verifyHAReplay(ctx context.Context, r haRecord, d haDRBD, phase string, j preCopyJournal) error {
	if phase == "allocated" {
		// DRBD is not configured yet. Check the allocation receipts instead.
		if d.node == 2 {
			if len(r.LVs) != 0 {
				return errors.New("unexpected witness allocation")
			}
			return nil
		}
		return s.haRecoveryRegistry.recoverReplicaReceipts(ctx, d.h.Data[d.node].Pool, &r, d.dir)
	}
	if r.Step == "owned" && d.node == r.Request.Set.Source {
		ref, err := s.readHAReference(d.dir, r)
		if err != nil {
			return err
		}
		d.reference = ref
	}
	if err := inspectHAReplay(ctx, r, d, phase); err != nil {
		return err
	}
	q := r.Request
	if q.disableStep() {
		if q.OperationID == q.Set.RequestID {
			return errors.New("reused HA disable operation ID")
		}
		if d.node == 2 && (r.RetainedLocal || r.Digest != "") || d.node == q.Set.Source && r.Step == "retired" && r.RetainedLocal {
			return errors.New("invalid HA retirement receipt")
		}
		if d.node == q.Set.Source {
			if closed, ok := j.Aborted[q.OperationID]; ok && (closed.Verified == "" || closed.Verified != r.Digest) {
				return errors.New("HA return receipt mismatch")
			}
			digest, err := replayLocalDigest(s, ctx, q)
			if err != nil || digest == "" || digest != r.Digest {
				return errors.Join(err, errors.New("local disks changed after HA restore"))
			}
		}
	}
	return nil
}

func (s *Server) executeHA(ctx context.Context, r *haRecord, d haDRBD) error {
	q := r.Request
	switch q.Action {
	case "allocate":
		if d.node != 2 {
			registry := blockRegistry{blockDir, loadBlockState}
			for i := len(r.LVs); i < len(q.Set.Sizes); i++ {
				var beforeCreate func(string) error
				if t := r.RoundTarget; t != nil {
					beforeCreate = func(target string) error {
						if t.Pool != "" && t.Pool != target {
							return errors.New("HA target pool changed")
						}
						t.Pool, t.Attempted = target, i+1
						return r.write(d.dir)
					}
				}
				lv, err := registry.allocateReplicaWithIntent(ctx, d.h.Data[d.node].Pool, q.Set, i, beforeCreate)
				if err != nil {
					return err
				}
				r.LVs = append(r.LVs, lv)
				if err := r.write(d.dir); err != nil {
					return err
				}
			}
		}
	case "configure":
		return d.configure(ctx)
	case "link":
		return d.link(ctx)
	case "ready":
		return haWait(ctx, 30*time.Second, d.ready)
	case "bootstrap":
		return d.bootstrap(ctx)
	case "synced":
		return haWait(ctx, 24*time.Hour, d.synced)
	case "copy":
		if err := d.synced(ctx); err != nil {
			return err
		}
		digest, err := s.haTransfer(ctx, q, d.synced, nil)
		if err != nil {
			return err
		}
		r.Digest = digest
		return d.synced(ctx)
	case "standby", "owned":
		if err := d.synced(ctx); err != nil || d.node == 2 {
			return err
		}
		// The verified full write has reached both replicas.
		return s.changeRoundSpace(ctx, d.node, q, true)
	case "recover-standby":
		return d.synced(ctx)
	case "release":
		if err := d.demote(ctx); err != nil {
			return err
		}
		return d.inspect(ctx, "secondary")
	case "switch-standby":
		return d.inspect(ctx, "secondary")
	case "acquire", "recover-owner":
		return d.promote(ctx, q.Action == "recover-owner")
	case "takeover":
		if err := d.inspect(ctx, "takeover-secondary"); err != nil {
			return err
		}
		if err := d.adm(ctx, "primary"); err != nil {
			return err
		}
		return d.inspect(ctx, "takeover-primary")
	case "recover-up":
		return d.recoverUp(ctx)
	case "demote":
		return d.demote(ctx)
	case "down":
		return d.down(ctx)
	case "retire":
		r.retireLocal(q, d.node)
		if r.RetainedLocal {
			return nil
		}
		// Reopen the actual local paths before lifting the start fence. A
		// replaced file must not make an earlier readback authorize a boot.
		if d.node == q.Set.Source {
			digest, err := s.haLocalDigest(ctx, q)
			if err != nil {
				return err
			}
			if digest == "" || digest != r.Digest {
				return errors.New("local disks changed after HA restore")
			}
		}
		if d.node != 2 && r.Disable == nil {
			path := s.haFencePath(q.Name)
			if err := os.Remove(path); err != nil {
				return err
			}
			return syncDirectory(filepath.Dir(path))
		}
	case "purge":
		for i, lv := range r.LVs {
			if err := haPurgeLV(ctx, d.h.Data[d.node].Pool, q.Set, i, lv); err != nil {
				return err
			}
		}
	default:
		return errors.New("unknown HA action")
	}
	return nil
}

func haWait(ctx context.Context, limit time.Duration, check func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	for {
		err := check(ctx)
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return errors.Join(ctx.Err(), err)
		case <-time.After(time.Second):
		}
	}
}
