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
	l, err := listenUnixSocket(path, group)
	if err != nil {
		return err
	}
	defer os.Remove(path)
	mux := http.NewServeMux()
	mux.HandleFunc(haApplyEndpoint, s.handleHAApply)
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
	return result, err
}

func (s *Server) handleHAApply(w http.ResponseWriter, r *http.Request) {
	var q HARequest
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	d.DisallowUnknownFields()
	if r.Method != http.MethodPost || d.Decode(&q) != nil || d.Decode(new(any)) != io.EOF {
		respondError(w, 400, errors.New("invalid HA request"))
		return
	}
	result, err := s.applyHA(r.Context(), q)
	if err != nil {
		respondError(w, 409, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(result)
}

type haRecord struct {
	Request                       HARequest
	Step, Pending, BootID, Digest string
	LVs                           []haLV
}

func (r haRecord) result() HAResult {
	return HAResult{Set: r.Request.Set, Step: r.Step, Digest: r.Digest, BootID: r.BootID}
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
	if !canonicalColdUUID(set.ResourceID) || !canonicalColdUUID(set.RequestID) || !canonicalColdUUID(q.OperationID) || q.Generation != 1 || set.Topology != h.Digest() || set.Source < 0 || set.Source > 1 || len(set.Sizes) == 0 || len(set.Sizes) > 65535 {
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
	for i, p := range set.Nodes {
		if q.Action == "reserve" && p.Port == 0 && len(p.Minors) == 0 {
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
func (s *Server) reserveHA(ctx context.Context, node int, q HARequest, dir string) (HAResult, error) {
	root := s.haRoot()
	if err := os.MkdirAll(root, 0700); err != nil {
		return HAResult{}, err
	}
	if err := checkBlockOwner(root, unix.S_IFDIR); err != nil {
		return HAResult{}, err
	}
	if err := syncDirectory(filepath.Dir(root)); err != nil {
		return HAResult{}, err
	}
	lock, err := lockHADir(ctx, root)
	if err != nil {
		return HAResult{}, err
	}
	defer lock.Close()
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
			q.Set.Nodes[node] = r.Request.Set.Nodes[node]
			if r.Step != "reserved" || r.Pending != "" || !reflect.DeepEqual(q, r.Request) {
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
	p, err := haReserve(ctx, s.config.HA, node, q.Set, others)
	if err != nil {
		return HAResult{}, err
	}
	q.Set.Nodes[node] = p
	boot, err := hostBootID()
	if err != nil {
		return HAResult{}, err
	}
	if node != 2 {
		if err := s.installHAStartFence(ctx, q.fence()); err != nil {
			return HAResult{}, err
		}
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		return HAResult{}, err
	}
	r := haRecord{Request: q, Step: "reserved", BootID: boot}
	if err := r.write(dir); err != nil {
		return HAResult{}, err
	}
	return r.result(), syncDirectory(root)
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

func (s *Server) haOwned(ctx context.Context, req StartRequest) (HARequest, error) {
	node, err := s.haNode()
	if err != nil {
		return HARequest{}, err
	}
	if !canonicalColdUUID(req.HAResource) || node == 2 {
		return HARequest{}, errors.New("invalid HA start")
	}
	dir := filepath.Join(s.haRoot(), req.HAResource)
	r, err := readHARecord(dir)
	if err != nil {
		return HARequest{}, err
	}
	q := r.Request
	boot, err := hostBootID()
	if err != nil || boot != r.BootID || r.Step != "owned" || r.Pending != "" || node != q.Set.Source || q.Name != req.Name || q.InstanceID != req.InstanceID || q.Generation != req.HAGeneration || q.validate(s.config.HA, node) != nil {
		return HARequest{}, errors.New("HA ownership not confirmed for this boot")
	}
	if err := s.matchHAFence(q); err != nil {
		return HARequest{}, err
	}
	d := haDRBD{h: s.config.HA, node: node, set: q.Set, lvs: r.LVs, dir: dir}
	if err := r.verifyLVs(ctx, d); err != nil {
		return HARequest{}, err
	}
	if err := d.synced(ctx); err != nil {
		return HARequest{}, err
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
	if len(r.LVs) != len(d.set.Sizes) {
		return errors.New("missing HA replica")
	}
	for i, lv := range r.LVs {
		if err := haVerifyLV(ctx, d.h.Data[d.node].Pool, d.set, i, lv); err != nil {
			return err
		}
	}
	return nil
}

// A new request ID is mandatory at each destructive operation boundary.
func (r haRecord) next(q HARequest, node int) (string, error) {
	old := r.Request
	if r.Pending != "" {
		return "", errors.New("unfinished HA action requires recovery")
	}
	if r.Step == "reserved" {
		for i, p := range old.Set.Nodes {
			if i != node && p.Port == 0 {
				old.Set.Nodes[i] = q.Set.Nodes[i]
			}
		}
	}
	source := node == q.Set.Source
	boundary := q.Action == "restore" || q.Action == "down" && !source || q.Action == "purge"
	if boundary {
		if q.OperationID == old.OperationID || q.OperationID == q.Set.RequestID {
			return "", errors.New("reused HA operation ID")
		}
		old.OperationID = q.OperationID
	}
	old.Action = q.Action
	if !reflect.DeepEqual(old, q) {
		return "", errors.New("HA journal binding mismatch")
	}
	switch r.Step + "/" + q.Action {
	case "reserved/allocate":
		return "allocated", nil
	case "allocated/configure":
		return "configured", nil
	case "configured/ready":
		return "ready", nil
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
	case "owned/restore":
		if source {
			return "restored", nil
		}
	case "restored/demote":
		if source {
			return "demoted", nil
		}
	case "demoted/down", "standby/down":
		return "down", nil
	case "down/retire":
		return "retired", nil
	case "retired/purge":
		return "purged", nil
	}
	return "", fmt.Errorf("invalid HA transition %s/%s", r.Step, q.Action)
}

func (s *Server) applyHA(ctx context.Context, q HARequest) (HAResult, error) {
	node, err := s.haNode()
	if err != nil {
		return HAResult{}, err
	}
	if err := q.validate(s.config.HA, node); err != nil {
		return HAResult{}, err
	}
	dir := filepath.Join(s.haRoot(), q.Set.ResourceID)
	if q.Action == "reserve" {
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
	next, err := r.next(q, node)
	if err != nil {
		return HAResult{}, err
	}
	boot, err := hostBootID()
	if err != nil || boot != r.BootID {
		return HAResult{}, errors.New("HA boot changed; recovery required")
	}
	if node != 2 {
		var unlock func()
		ctx, unlock, err = s.lockNameInherited(ctx, q.Name)
		if err != nil {
			return HAResult{}, err
		}
		defer unlock()
		if q.Action != "purge" {
			if err := s.matchHAFence(q); err != nil {
				return HAResult{}, err
			}
		}
		if err := s.storageIdleLocked(q.Name); err != nil {
			return HAResult{}, err
		}
	}
	d := haDRBD{h: s.config.HA, node: node, set: q.Set, lvs: r.LVs, dir: dir}
	if q.Action != "allocate" {
		if err := r.verifyLVs(ctx, d); err != nil {
			return HAResult{}, err
		}
	}
	r.Request, r.Pending = q, q.Action
	if err := r.write(dir); err != nil {
		return HAResult{}, err
	}
	if err := s.executeHA(ctx, &r, d); err != nil {
		return HAResult{}, fmt.Errorf("HA %s: %w", q.Action, err)
	}
	r.Pending, r.Step = "", next
	if err := r.write(dir); err != nil {
		return HAResult{}, err
	}
	return r.result(), nil
}

func (s *Server) executeHA(ctx context.Context, r *haRecord, d haDRBD) error {
	q := r.Request
	switch q.Action {
	case "allocate":
		if d.node != 2 {
			for i := range q.Set.Sizes {
				lv, err := haAllocateLV(ctx, d.h.Data[d.node].Pool, q.Set, i)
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
	case "ready":
		return haWait(ctx, 30*time.Second, d.ready)
	case "bootstrap":
		return d.bootstrap(ctx)
	case "synced":
		return haWait(ctx, 24*time.Hour, d.synced)
	case "copy", "restore":
		if err := d.synced(ctx); err != nil {
			return err
		}
		digest, err := s.haTransfer(ctx, q, d.synced, q.Action == "restore")
		if err != nil {
			return err
		}
		r.Digest = digest
		return d.synced(ctx)
	case "standby", "owned":
		return d.synced(ctx)
	case "demote":
		return d.demote(ctx)
	case "down":
		return d.down(ctx)
	case "retire":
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
		if d.node != 2 {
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
