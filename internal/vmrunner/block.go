package vmrunner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"
	"srv/internal/storage"
	"srv/internal/transfer"
)

type BlockVolume struct {
	Storage   string `json:"storage"`
	Device    string `json:"device"`
	FS        string `json:"fs"`
	Token     string `json:"token"`
	SizeBytes int64  `json:"size_bytes"`
}

type BlockRequest struct {
	OperationID string       `json:"operation_id,omitempty"`
	Name        string       `json:"name"`
	ID          string       `json:"id"`
	Action      string       `json:"action"`
	Storage     string       `json:"storage"`
	Device      string       `json:"device"`
	FS          string       `json:"fs"`
	Image       bool         `json:"image,omitempty"` // Allocate for a full image write, not mkfs.
	SizeBytes   int64        `json:"size_bytes"`
	Block       BlockVolume  `json:"block"`
	Source      *BlockVolume `json:"source,omitempty"`
	Replaces    *BlockVolume `json:"replaces,omitempty"` // Offline image allocation alongside this exact claim.
}

const blockEndpoint = "/vm/block-volume-v1"

// ErrBlockRejected distinguishes an explicit runner rejection from a lost reply.
var ErrBlockRejected = errors.New("block request rejected")

var errBlockCommit = errors.New("block registry commit uncertain")

func (c *Client) BlockVolume(ctx context.Context, req BlockRequest) (BlockVolume, error) {
	var b BlockVolume
	if req.Action == "copy" {
		return b, errors.New("use CopyBlock for a block stream")
	}
	if req.Action == "snapshot" {
		return b, errors.New("use SnapshotBlock for a block stream")
	}
	resp, err := c.postBlock(ctx, blockEndpoint, req)
	if err != nil {
		return b, err
	}
	defer resp.Body.Close()
	err = json.NewDecoder(resp.Body).Decode(&b)
	return b, err
}

func (c *Client) postBlock(ctx context.Context, endpoint string, req any) (*http.Response, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	r.Header.Set("Content-Type", "application/json")
	resp, err := c.httpClient.Do(r)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusOK {
		return resp, nil
	}
	defer resp.Body.Close()
	var msg errorResponse
	if json.NewDecoder(io.LimitReader(resp.Body, 8192)).Decode(&msg) != nil || msg.Error == "" {
		msg.Error = resp.Status
	}
	if resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusConflict {
		return nil, fmt.Errorf("%w: %s", ErrBlockRejected, msg.Error)
	}
	return nil, errors.New(msg.Error)
}

func (c *Client) CopyBlock(ctx context.Context, req BlockRequest, w io.Writer) error {
	req.Action = "copy"
	return c.streamBlock(ctx, req, w)
}

// SnapshotBlock streams a temporary read-only LVM snapshot, even while the VM runs.
func (c *Client) SnapshotBlock(ctx context.Context, req BlockRequest, w io.Writer) error {
	req.Action = "snapshot"
	return c.streamBlock(ctx, req, w)
}

func (c *Client) streamBlock(ctx context.Context, req BlockRequest, w io.Writer) error {
	if req.Block.SizeBytes <= 0 || w == nil {
		return errors.New("missing block size or destination")
	}
	body, err := c.openBlockStream(ctx, blockEndpoint, req, req.Block.SizeBytes)
	if err != nil {
		return err
	}
	defer body.Close()
	_, err = io.CopyN(w, body, req.Block.SizeBytes)
	return err
}

func (c *Client) openBlockStream(ctx context.Context, endpoint string, req any, size int64) (io.ReadCloser, error) {
	resp, err := c.postBlock(ctx, endpoint, req)
	if err != nil {
		return nil, err
	}
	if resp.ContentLength != size {
		resp.Body.Close()
		return nil, fmt.Errorf("unexpected block stream size %d, want %d", resp.ContentLength, size)
	}
	return resp.Body, nil
}

func (s *Server) handleBlockVolume(w http.ResponseWriter, r *http.Request) {
	var q BlockRequest
	if r.Method != http.MethodPost || json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&q) != nil || !q.validBlockRequest() || q.Action == "target" {
		respondError(w, http.StatusBadRequest, errors.New("invalid block request"))
		return
	}
	if q.Action == "snapshot" {
		s.serveSnapshots(w, r, snapshotBlocksRequest{Name: q.Name, Requests: []BlockRequest{q}})
		return
	}
	ctx, unlock := s.lockBlock(w, r, q.Name, true)
	if unlock == nil {
		return
	}
	defer unlock()
	b, stream, err := blockLocked(ctx, q)
	if err != nil {
		respondBlockError(w, err)
		return
	}
	if stream != nil {
		defer stream.Close()
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.FormatInt(b.SizeBytes, 10))
		w.WriteHeader(http.StatusOK)
		if _, err := io.CopyN(w, stream, b.SizeBytes); err != nil {
			panic(http.ErrAbortHandler)
		}
		return
	}
	_ = json.NewEncoder(w).Encode(b)
}

func respondBlockError(w http.ResponseWriter, err error) {
	status := http.StatusConflict
	if errors.Is(err, errBlockCommit) {
		status = http.StatusInternalServerError
	}
	respondError(w, status, err)
}

// Hold admission and the VM lock through the last byte and cleanup. Only
// native snapshot streams can run while storage is in use.
func (s *Server) lockBlock(w http.ResponseWriter, r *http.Request, name string, requireIdle bool) (context.Context, func()) {
	s.startAdmission.RLock()
	if s.draining {
		s.startAdmission.RUnlock()
		respondError(w, http.StatusServiceUnavailable, errors.New("runner is draining"))
		return nil, nil
	}
	ctx, release, err := s.lockNameInherited(r.Context(), name)
	if err != nil {
		s.startAdmission.RUnlock()
		respondError(w, http.StatusConflict, err)
		return nil, nil
	}
	unlock := func() {
		release()
		s.startAdmission.RUnlock()
	}
	if err := s.checkLocalDiskLocked(name); err != nil {
		unlock()
		respondError(w, http.StatusConflict, err)
		return nil, nil
	}
	if requireIdle {
		if err := s.storageIdleLocked(name); err != nil {
			unlock()
			respondError(w, http.StatusConflict, err)
			return nil, nil
		}
	}
	return ctx, unlock
}

const (
	blockDir    = "/var/lib/srv-block"
	blockConfig = "/etc/srv/volumes.json"
)

type blockPolicy struct {
	BlockVerify string                    `json:"block_verify"`
	MaxAge      verifyInterval            `json:"max_full_verify_age,omitempty"`
	Pools       map[string]string         `json:"pools"`
	Devices     map[string]string         `json:"devices"`
	Groups      map[string]transfer.Group `json:"io_groups"`
	Options     map[string]poolOptions    `json:"pool_options"`
}

type poolOptions struct {
	MaxAge      verifyInterval `json:"max_full_verify_age,omitempty"`
	Group       string         `json:"io_group"`
	Incremental *bool          `json:"incremental_backup"`
	MinVG       minimumBytes   `json:"min_vg_bytes,omitempty"`
	MinData     minimumBytes   `json:"min_data_bytes,omitempty"`
	MinMetadata minimumBytes   `json:"min_metadata_bytes,omitempty"`
}

type minimumBytes int64

func (m *minimumBytes) UnmarshalJSON(data []byte) error {
	var n int64
	if err := json.Unmarshal(data, &n); err != nil || n <= 0 {
		return errors.New("pool minimum must be a positive int64 byte count")
	}
	*m = minimumBytes(n)
	return nil
}

// Only omission means inheritance. Explicit null, zero and empty values fail.
type verifyInterval time.Duration

func (v *verifyInterval) UnmarshalJSON(data []byte) error {
	var raw string
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return fmt.Errorf("invalid max_full_verify_age %q", raw)
	}
	*v = verifyInterval(d)
	return nil
}

// Only this registry, never the frontend-writable device.json, authorizes
// access. Target pins the configured mapping even if an alias is reassigned.
type blockClaim struct {
	Name, ID, Target   string
	OperationID, State string
	RequestedBytes     int64
	GrowFrom           int64 `json:",omitempty"`
	Image              bool  `json:",omitempty"`
	Block              BlockVolume
	Identity           string
	Partition          bool
	StartSector        uint64
	BootID             string
	Rdev               uint64
	SnapshotToken      string                  `json:",omitempty"`
	ConfirmedBackup    backupRef               `json:",omitzero"`
	PendingBackup      backupRef               `json:",omitzero"`
	Offsite            *map[string]backupSlots `json:",omitempty"` // immutable across copies of a claim
	SnapshotMigration  string                  `json:",omitempty"` // generation owning the in-flight SnapshotToken
	MigrationRefs      [2]backupRef            `json:",omitzero"`  // predecessor and candidate, in either order
}

type blockClaims map[string]blockClaim

func checkBlockOwner(path string, mode uint32) error {
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		return err
	}
	if st.Mode&unix.S_IFMT != mode || st.Uid != 0 || st.Mode&0022 != 0 {
		return fmt.Errorf("%s must be root-owned and not writable by group or others", path)
	}
	return nil
}

func readBlockState() (blockPolicy, blockClaims, error) {
	return loadBlockState(true)
}

func readBlockPolicy() (blockPolicy, error) {
	var p blockPolicy
	if err := readBlockJSON([]string{"/etc", "/etc/srv"}, blockConfig, &p); err != nil {
		return blockPolicy{}, err
	}
	if p.BlockVerify == "full" {
		p.BlockVerify = ""
	}
	if p.BlockVerify != "" && p.BlockVerify != "shadow" && p.BlockVerify != "incremental" {
		return p, errors.New("invalid block_verify")
	}
	return p, nil
}

func readBlockJSON(dirs []string, path string, dst any) error {
	for _, dir := range dirs {
		if err := checkBlockOwner(dir, unix.S_IFDIR); err != nil {
			return err
		}
	}
	if err := checkBlockOwner(path, unix.S_IFREG); err != nil {
		if path != blockConfig && errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, dst)
}

func loadBlockState(policy bool) (blockPolicy, blockClaims, error) {
	var p blockPolicy
	var err error
	if policy {
		p, err = readBlockPolicy()
		if err != nil {
			return p, nil, err
		}
	}
	claims := make(blockClaims)
	if err := readBlockJSON([]string{"/var", "/var/lib", blockDir}, blockDir+"/claims.json", &claims); err != nil {
		return p, nil, err
	}
	if claims == nil {
		return p, nil, errors.New("invalid block registry")
	}
	return p, claims, nil
}

func (p blockPolicy) target(b BlockVolume) (string, error) {
	if b.Device != "" && b.Storage == "" {
		if path := p.Devices[b.Device]; validName.MatchString(b.Device) && strings.HasPrefix(path, "/dev/") && filepath.Clean(path) == path {
			return path, nil
		}
	} else if b.Storage != "" && b.Device == "" {
		pool := p.Pools[b.Storage]
		if b.Storage != "btrfs" && validName.MatchString(b.Storage) && poolNameRE.MatchString(pool) {
			return pool, nil
		}
	}
	return "", fmt.Errorf("unknown or invalid pool/device alias in %s", blockConfig)
}

func (claims blockClaims) lookup(p blockPolicy, q BlockRequest) (blockClaim, error) {
	c, ok := claims[q.Block.Token]
	// A previous grow may have committed here before the frontend could
	// publish device.json. Only grow may reconcile an older size.
	if (q.Action == "grow" || q.Action == "inspect-grow") && q.Block.SizeBytes > 0 && q.Block.SizeBytes < c.Block.SizeBytes {
		if rootID(q.ID) && (q.Block.SizeBytes != c.GrowFrom || q.SizeBytes != c.Block.SizeBytes) {
			return blockClaim{}, errors.New("stale root grow request")
		}
		q.Block.SizeBytes = c.Block.SizeBytes
	}
	if !ok || c.Name != q.Name || c.ID != q.ID || c.Block != q.Block || c.Identity == "" || c.Block.SizeBytes <= 0 {
		return blockClaim{}, errors.New("block claim does not match VM, volume or descriptor")
	}
	if c.State != "" && !(q.Action == "release" && c.State == "releasing") {
		return blockClaim{}, errors.New("block claim not ready")
	}
	if q.Action == "release" && c.Block.Device != "" {
		return c, nil
	}
	target, err := p.target(c.Block)
	if err != nil || target != c.Target {
		return blockClaim{}, errors.New("block mapping changed or missing")
	}
	return c, nil
}

func (claims blockClaims) available(c blockClaim) error {
	move := false
	for _, other := range claims {
		if other.Name == c.Name && other.ID == c.ID {
			// Only one extra allocation for an offline root move. Aliases
			// resolving to the same underlying pool do not count.
			if move || !rootID(c.ID) || !c.Image || other.State != "" || c.RequestedBytes != other.Block.SizeBytes ||
				c.Target == other.Target || c.Block.Storage == other.Block.Storage {
				return errors.New("volume already claimed")
			}
			move = true
		}
		if c.Block.Device != "" && c.Block.Device == other.Block.Device ||
			c.Rdev != 0 && c.BootID == other.BootID && other.Rdev == c.Rdev {
			return errors.New("volume or block device already claimed")
		}
		if c.Identity != "" && c.Identity == other.Identity {
			if !c.Partition || !other.Partition ||
				c.StartSector < other.StartSector+uint64(other.Block.SizeBytes/512) && other.StartSector < c.StartSector+uint64(c.Block.SizeBytes/512) {
				return errors.New("overlapping block device already claimed")
			}
		}
	}
	return nil
}

// Caller holds the VM lifecycle lock. Serialize registry mutations across
// names and runner processes, but not filesystem tools or HTTP copies.
func blockLocked(ctx context.Context, q BlockRequest) (BlockVolume, io.ReadCloser, error) {
	if q.Action == "root-capacity" {
		var b BlockVolume
		policy, err := readBlockPolicy()
		if err != nil {
			return b, nil, err
		}
		target, err := policy.target(BlockVolume{Storage: q.Storage})
		if err != nil {
			return b, nil, err
		}
		if err := admitPoolSpace(ctx, blockDir, target, q.SizeBytes); err != nil {
			return b, nil, err
		}
		c := blockClaim{Target: target}
		return b, nil, c.rootCapacity(ctx, q.SizeBytes)
	}
	if q.Action == "copy-root" {
		return q.Block, nil, copyRoot(ctx, q)
	}
	return (blockRegistry{blockDir, loadBlockState}).apply(ctx, q)
}

type blockRegistry struct {
	dir  string
	load func(bool) (blockPolicy, blockClaims, error)
}

func (r blockRegistry) apply(ctx context.Context, q BlockRequest) (BlockVolume, io.ReadCloser, error) {
	var b BlockVolume
	var pin *os.File
	var write thinWrite
	defer write.close()
	policy := q.Action != "cancel" && !(q.Action == "release" && q.Block.Device != "" && q.OperationID == "")
	err := r.withLock(ctx, unix.LOCK_EX, policy, func(locked context.Context, p blockPolicy, claims blockClaims) error {
		var err error
		b, pin, err = claims.apply(locked, p, q, filepath.Join(r.dir, "claims.json"))
		if err == nil && pin != nil && (q.Action == "check" || q.Action == "grow") {
			// e2fsck and resize2fs can rewrite existing mappings, even on
			// a retry where lvextend is already committed.
			err = write.begin(locked, r.dir, claims[b.Token])
		}
		return err
	})
	if err != nil {
		if pin != nil {
			pin.Close()
		}
		return b, nil, err
	}
	if pin == nil {
		return b, nil, nil
	}
	if q.Action == "check" || q.Action == "grow" {
		// Keep the write lease, not the global registry, in child tools.
		defer pin.Close()
		return b, nil, rootFilesystem(storage.WithInheritedLock(ctx, write.lock), pin, q.Action == "grow")
	}
	// Both offline copies and pinned snapshots read the claimed pool.
	return b, struct {
		io.Reader
		io.Closer
	}{transfer.Reader(ctx, pin, transfer.Read, b.Storage), pin}, nil
}

func withBlockRegistry(ctx context.Context, lock int, policy bool, fn func(context.Context, blockPolicy, blockClaims) error) error {
	return (blockRegistry{blockDir, loadBlockState}).withLock(ctx, lock, policy, fn)
}

func (r blockRegistry) withLock(ctx context.Context, lock int, policy bool, fn func(context.Context, blockPolicy, blockClaims) error) error {
	if lock == unix.LOCK_EX {
		if err := os.Mkdir(r.dir, 0700); err == nil {
			if err := syncDirectory(filepath.Dir(r.dir)); err != nil {
				return err
			}
		} else if !errors.Is(err, os.ErrExist) {
			return err
		}
	}
	dir, err := storage.OpenNoSymlinks(r.dir, unix.O_RDONLY|unix.O_DIRECTORY)
	if err != nil {
		return err
	}
	defer dir.Close()
	if err := flockContext(ctx, dir, lock); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	ctx = storage.WithInheritedLock(ctx, dir)
	// Finish any previous rename whose directory sync failed before relying
	// on a replayed result or resuming destructive work.
	if err := dir.Sync(); err != nil {
		return err
	}
	p, claims, err := r.load(policy)
	if err != nil {
		return err
	}
	return fn(ctx, p, claims)
}

func (claims blockClaims) apply(ctx context.Context, p blockPolicy, q BlockRequest, registry string) (BlockVolume, *os.File, error) {
	var empty BlockVolume
	if !q.validBlockRequest() {
		return empty, nil, errors.New("invalid block request")
	}
	var c blockClaim
	var err error
	switch q.Action {
	case "claim", "create", "cancel":
		b, err := claims.provision(ctx, p, q, registry)
		return b, nil, err
	case "grow", "inspect-grow", "release", "copy", "snapshot", "check", "verify-root":
		if q.Action == "release" && q.OperationID != "" {
			// Restore may leave another claim in the very same pool. Even
			// on a lost reply, prove the successor is a different allocation.
			found := false
			for _, next := range claims {
				if next.OperationID != q.OperationID || !next.Image || next.Block.Token == q.Block.Token {
					continue
				}
				if _, err := claims.lookup(p, BlockRequest{Name: q.Name, ID: q.ID, Block: next.Block}); err != nil {
					return empty, nil, err
				}
				if _, exists := claims[q.Block.Token]; exists {
					pin, err := next.open(ctx, false)
					if err != nil {
						return empty, nil, fmt.Errorf("verify restore successor: %w", err)
					}
					defer pin.Close()
				}
				found = true
				break
			}
			if !found {
				return empty, nil, errors.New("cannot confirm restore successor")
			}
			if _, ok := claims[q.Block.Token]; !ok {
				return q.Block, nil, nil
			}
		}
		if _, ok := claims[q.Block.Token]; !ok && q.Action == "release" && q.Block.Token != "" {
			// A lost release response must not strand migration cleanup.
			if rootID(q.ID) {
				for _, other := range claims {
					if other.Name == q.Name && other.ID == q.ID && other.Block.Storage == q.Block.Storage {
						return empty, nil, errors.New("different root token in the same pool")
					}
				}
				return q.Block, nil, nil
			}
			return q.Block, nil, claims.available(blockClaim{Name: q.Name, ID: q.ID})
		}
		c, err = claims.lookup(p, q)
		if err != nil {
			return empty, nil, err
		}
		if q.Action == "verify-root" && q.OperationID != "" && (!c.Image || c.OperationID != q.OperationID) {
			return empty, nil, errors.New("cannot confirm restore successor")
		}
		if q.Action == "grow" {
			if err := checkHAPoolFence(filepath.Dir(registry), c.Target); err != nil {
				return empty, nil, err
			}
			// Match the later filesystem write lease before dropping refs or
			// extending the LV. Thin roots can be rewritten in full on retry.
			allocated := c.Block.SizeBytes
			if rootID(q.ID) && strings.Contains(c.Target, "/") {
				allocated = 0
			}
			if q.SizeBytes > allocated {
				if err := admitPoolSpace(ctx, filepath.Dir(registry), c.Target, q.SizeBytes-allocated); err != nil {
					return empty, nil, err
				}
			}
		}
		if c.SnapshotToken != "" {
			if err := claims.removeSnapshot(ctx, &c, registry, false); err != nil {
				return empty, nil, err
			}
		}
		if q.Action == "snapshot" {
			f, err := claims.createSnapshot(ctx, c, registry, true)
			return c.Block, f, err
		}
		if q.Action == "check" {
			pin, err := c.pinRoot(ctx)
			return c.Block, pin, err
		}
		if q.Action == "verify-root" {
			f, err := c.open(ctx, false)
			if err != nil {
				return empty, nil, err
			}
			return c.Block, nil, f.Close()
		}
		if q.Action == "grow" || q.Action == "inspect-grow" {
			if c.Block.Device != "" || q.SizeBytes <= q.Block.SizeBytes || q.SizeBytes%512 != 0 {
				return empty, nil, errors.New("grow requires a larger sector-aligned LV size")
			}
			if q.Action == "inspect-grow" {
				q.SizeBytes = c.Block.SizeBytes
			}
			if err := claims.dropMigrationRefs(ctx, &c, "", registry); err != nil {
				return empty, nil, err
			}
			if err := claims.dropBackups(ctx, &c, registry); err != nil {
				return empty, nil, err
			}
			if err := c.growLV(ctx, q.SizeBytes); err != nil {
				return empty, nil, err
			}
			if rootID(q.ID) {
				c.GrowFrom = q.Block.SizeBytes
			}
			break
		}
		if q.Action == "copy" {
			f, err := c.open(ctx, false)
			return c.Block, f, err
		}
		return c.Block, nil, claims.release(ctx, c, registry)
	default:
		return empty, nil, errors.New("unknown block action")
	}
	claims[c.Block.Token] = c
	// Never repeat zeroing after resize2fs may have used the new extents.
	if err := atomicColdJSON(registry, claims, 0600); err != nil {
		return c.Block, nil, err
	}
	if rootID(q.ID) {
		pin, err := c.pinRoot(ctx)
		return c.Block, pin, err
	}
	return c.Block, nil, nil
}

func (claims blockClaims) provision(ctx context.Context, p blockPolicy, q BlockRequest, registry string) (BlockVolume, error) {
	var empty BlockVolume
	if rootID(q.ID) && q.FS == "" {
		q.FS = "ext4"
	}
	op, err := uuid.Parse(q.OperationID)
	raw := validName.MatchString(q.Device) && q.Storage == "" && q.SizeBytes == 0 && q.FS == "" && !q.Image && q.Action != "create"
	validFS := q.FS == "ext4" || q.FS == "xfs" || q.Image && q.FS == "unknown"
	lv := validName.MatchString(q.Storage) && q.Device == "" && q.SizeBytes > 0 && q.SizeBytes%512 == 0 && validFS && q.Action != "claim"
	if err != nil || op == uuid.Nil || op.String() != q.OperationID || q.Block != empty || (!raw && !lv) {
		return empty, errors.New("expected operation UUID and either a device alias or pool, size and ext4 or xfs")
	}
	b := BlockVolume{Storage: q.Storage, Device: q.Device, FS: q.FS}
	var target string
	if q.Action != "cancel" {
		target, err = p.target(b)
		if err != nil {
			return empty, err
		}
	}
	for token, old := range claims {
		if old.OperationID != q.OperationID {
			continue
		}
		if old.Name != q.Name || old.ID != q.ID || old.Block.Token != token || q.Replaces != nil && q.Replaces.Token == token ||
			old.RequestedBytes != q.SizeBytes || old.Image != q.Image ||
			old.Block.Device != b.Device || old.Block.Storage != b.Storage || old.Block.FS != b.FS {
			return empty, errors.New("block operation does not match claim")
		}
		if q.Action == "cancel" {
			// The frontend may have lost the committed response. Only this
			// exact operation can substitute for its missing descriptor.
			if old.SnapshotToken != "" {
				if err := claims.removeSnapshot(ctx, &old, registry, false); err != nil {
					return empty, err
				}
			}
			return empty, claims.release(ctx, old, registry)
		}
		if old.State == "" {
			_, err := claims.lookup(p, BlockRequest{Name: q.Name, ID: q.ID, Block: old.Block})
			return old.Block, err
		}
		if old.State != "creating" || !lv || old.Target != target {
			return empty, errors.New("cannot resume block operation")
		}
		// Never format an existing LV. Retire the unpublished allocation
		// and persist a fresh runner-generated token before trying again.
		if err := old.removeOrphan(ctx, claims); err != nil {
			return empty, err
		}
		delete(claims, token)
		break
	}
	if q.Action == "cancel" {
		return empty, nil
	}
	b.Token = uuid.NewString()
	c := blockClaim{Name: q.Name, ID: q.ID, OperationID: q.OperationID, RequestedBytes: q.SizeBytes, Image: q.Image, Target: target, Block: b}
	checks := claims
	if q.Replaces != nil {
		checks, err = claims.restoreChecks(p, q)
		if err != nil {
			return empty, err
		}
	}
	if err := checks.available(c); err != nil {
		return empty, err
	}
	if lv {
		if err := checkHAPoolFence(filepath.Dir(registry), target); err != nil {
			return empty, err
		}
		if err := admitPoolSpace(ctx, filepath.Dir(registry), target, q.SizeBytes); err != nil {
			return empty, err
		}
		// A missing pool must not create an intent that needs that same
		// pool to prove no allocation took place.
		if present, err := c.lvPresent(ctx, claims); err != nil {
			return empty, err
		} else if present {
			return empty, errors.New("LV name already exists")
		}
		if err := c.checkPool(ctx, q.SizeBytes); err != nil {
			return empty, err
		}
		c.State = "creating"
		claims[b.Token] = c
		if err := atomicColdJSON(registry, claims, 0600); err != nil {
			return empty, err
		}
		delete(claims, b.Token) // exclude our own intent from overlap checks
		c.State = ""
		if err := c.createLV(ctx, q.SizeBytes, checks); err != nil {
			return empty, err
		}
	} else {
		f, err := c.open(ctx, false)
		if err != nil {
			return empty, err
		}
		defer f.Close()
		if err := claims.available(c); err != nil {
			return empty, err
		}
	}
	claims[b.Token] = c
	if err := atomicColdJSON(registry, claims, 0600); err != nil {
		return empty, errors.Join(err, c.rollbackUnpublished(context.WithoutCancel(ctx), registry))
	}
	return c.Block, nil
}

// Exempt only the logical slot from duplicate checks, never the physical
// identity. The durable registry retains both claims until SQLite decides.
func (claims blockClaims) restoreChecks(p blockPolicy, q BlockRequest) (blockClaims, error) {
	if !q.Image || q.Device != "" || q.Action != "create" {
		return nil, errors.New("restore requires an image LV")
	}
	old, err := claims.lookup(p, BlockRequest{Name: q.Name, ID: q.ID, Block: *q.Replaces})
	if err != nil {
		return nil, err
	}
	for token, other := range claims {
		if other.Name == q.Name && other.ID == q.ID && token != old.Block.Token {
			return nil, errors.New("another replacement is pending")
		}
	}
	checks := maps.Clone(claims)
	old.ID = ""
	checks[old.Block.Token] = old
	return checks, nil
}

// atomicColdJSON can fail *after* rename. Only roll back if the locked
// registry still positively identifies this allocation as unpublished.
func (c blockClaim) rollbackUnpublished(ctx context.Context, registry string) error {
	data, err := os.ReadFile(registry)
	if c.Block.Device != "" && errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return errors.Join(errBlockCommit, err)
	}
	var disk blockClaims
	if err := json.Unmarshal(data, &disk); err != nil {
		return errors.Join(errBlockCommit, err)
	}
	old, ok := disk[c.Block.Token]
	if !ok && c.Block.Device != "" {
		return nil
	}
	if old.State == "creating" && old.OperationID == c.OperationID && old.Target == c.Target && old.Block.Token == c.Block.Token {
		return c.removeLV(ctx)
	}
	return errBlockCommit
}

func (claims blockClaims) release(ctx context.Context, c blockClaim, registry string) error {
	if err := claims.dropMigrationRefs(ctx, &c, "", registry); err != nil {
		return err
	}
	if err := claims.dropBackups(ctx, &c, registry); err != nil {
		return err
	}
	if c.Block.Device == "" {
		present := true
		var err error
		switch c.State {
		case "releasing", "creating":
			present, err = c.lvPresent(ctx, claims)
			if err != nil {
				return err
			}
		case "":
			if c.Identity == "" {
				return errors.New("missing LV identity")
			}
		default:
			return errors.New("unknown block claim state")
		}
		if present {
			if c.Identity != "" {
				f, err := c.open(ctx, false)
				if err != nil {
					return err
				}
				if err := f.Close(); err != nil {
					return err
				}
			}
			c.State = "releasing"
			claims[c.Block.Token] = c
			if err := atomicColdJSON(registry, claims, 0600); err != nil {
				return err
			}
			if err := c.removeLV(ctx); err != nil {
				return err
			}
		}
	}
	delete(claims, c.Block.Token)
	return atomicColdJSON(registry, claims, 0600)
}
