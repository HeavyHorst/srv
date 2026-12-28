package vmrunner

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
	"srv/internal/coldstore"
	"srv/internal/diskhash"
	"srv/internal/model"
	"srv/internal/storage"
)

// MigrationDisk describes immutable transfer objects, not a space reservation.
// Base is retained at the destination; Disk is discarded after publication.
type MigrationDisk struct {
	ReleaseHash string               `json:"release_hash,omitempty"`
	Index       *coldstore.IndexSpec `json:"index,omitempty"`
	Disk        coldstore.Object     `json:"disk"`
	Base        *coldstore.Object    `json:"base,omitempty"`
	Layout      string               `json:"layout,omitempty"`
	SetID       string               `json:"set_id,omitempty"`
	Storage     string               `json:"storage,omitempty"`
	Previous    string               `json:"previous,omitempty"`
}

// The source keeps the key in its private receipt until the journal forbids
// return. It travels only in the authenticated metadata stream, never in argv.
func releaseHash(key string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(key))) }

func (d MigrationDisk) AllowsRelease(key string) bool {
	if d.ReleaseHash == "" {
		return key == ""
	}
	return d.Layout != "" && canonicalColdUUID(key) && d.ReleaseHash == releaseHash(key)
}

type MigrationDiskRequest struct {
	CheckVolumes   bool                      `json:"check_volumes,omitempty"`
	OfflineBytes   int64                     `json:"offline_bytes,omitempty"`
	SparseLive     bool                      `json:"sparse_live,omitempty"`
	SparseCutover  bool                      `json:"sparse_cutover,omitempty"`
	EstimatedBytes int64                     `json:"estimated_bytes,omitempty"`
	ReleaseKey     string                    `json:"release_key,omitempty"`
	Binding        string                    `json:"binding,omitempty"`
	TargetIndex    bool                      `json:"target_index,omitempty"`
	VerifyReserve  time.Duration             `json:"verify_reserve,omitempty"`
	Sample         *model.PreCopySample      `json:"sample,omitempty"`
	Job            *model.PreCopy            `json:"job,omitempty"`
	Action         string                    `json:"action"`
	DirectBtrfs    bool                      `json:"direct_btrfs,omitempty"`
	BoundReceipts  bool                      `json:"bound_receipts,omitempty"`
	PreCopy        bool                      `json:"pre_copy,omitempty"`
	Scheduled      bool                      `json:"scheduled,omitempty"`
	Bandwidth      int64                     `json:"bandwidth,omitempty"`
	Previous       string                    `json:"previous,omitempty"`
	ReceiverLogin  string                    `json:"receiver_login,omitempty"`
	ReceiverPeer   string                    `json:"receiver_peer,omitempty"`
	ReceiverAdmin  bool                      `json:"receiver_admin,omitempty"`
	SourceID       string                    `json:"source_id,omitempty"`
	Name           string                    `json:"name"`
	InstanceID     string                    `json:"instance_id"`
	Token          string                    `json:"token"`
	ExpectedDisk   storage.SubvolumeIdentity `json:"expected_disk"`
	Plan           *MigrationPlan            `json:"plan,omitempty"`
	PackedCleanup  bool                      `json:"packed_cleanup,omitempty"`
	Transfer       MigrationDisk             `json:"transfer"`
}

type MigrationDiskResult struct {
	PackSpace         string `json:"pack_space,omitempty"`
	SparsePacks       bool   `json:"sparse_packs,omitempty"`
	ReleaseKey        string `json:"release_key,omitempty"`
	changes           []diskhash.Range
	parentDir         string
	BlockVerify       string              `json:"block_verify,omitempty"`
	Verification      string              `json:"verification,omitempty"`
	IndexWork         model.IndexWork     `json:"index_work,omitzero"`
	DiskSets          bool                `json:"disk_sets,omitempty"`
	Disks             []MigrationDiskStat `json:"disks,omitempty"`
	Sample            model.PreCopySample `json:"-"`
	ScannedBytes      int64               `json:"scanned_bytes,omitempty"`
	BudgetSupport     bool                `json:"budget_support,omitempty"`
	BandwidthSupport  bool                `json:"bandwidth_support,omitempty"`
	CutoverAdmission  bool                `json:"cutover_admission,omitempty"`
	PeerMigration     bool                `json:"peer_migration,omitempty"`
	BoundReceipts     bool                `json:"bound_receipts,omitempty"`
	Generations       bool                `json:"generations,omitempty"`
	Transfer          MigrationDisk       `json:"transfer"`
	PreCopy           bool                `json:"pre_copy,omitempty"`
	StartRequestID    string              `json:"start_request_id,omitempty"`
	BasePresent       bool                `json:"base_present"`
	SerializedPayload bool                `json:"serialized_payload"`
	DirectBtrfs       bool                `json:"direct_btrfs"`
}

type migrationDiskReceipt struct {
	Receive       *coldstore.ReceiveStats   `json:"receive,omitempty"`
	ReleaseKey    string                    `json:"release_key,omitempty"`
	Confirmed     bool                      `json:"confirmed,omitempty"`
	Job           string                    `json:"job,omitempty"`
	ReceivedAt    time.Time                 `json:"received_at,omitzero"`
	Disks         []MigrationDiskStat       `json:"disks,omitempty"`
	Pools         []string                  `json:"pools,omitempty"`
	ReceiverLogin string                    `json:"receiver_login,omitempty"`
	ReceiverPeer  string                    `json:"receiver_peer,omitempty"`
	Name          string                    `json:"name,omitempty"`
	InstanceID    string                    `json:"instance_id"`
	Transfer      MigrationDisk             `json:"transfer"`
	LocalDisk     storage.SubvolumeIdentity `json:"local_disk"`
}

// Admin status is checked afresh by the backend, never persisted. Even an
// admin forwarded by one migration source cannot dispose of a different
// peer's generation. Unbound legacy receipts require operator inspection.
func (r migrationDiskReceipt) permitsReceiver(q MigrationDiskRequest) bool {
	return r.ReceiverPeer != "" && r.ReceiverPeer == q.ReceiverPeer && r.ReceiverLogin != "" && strings.TrimSpace(q.ReceiverLogin) != "" &&
		(q.ReceiverAdmin || strings.EqualFold(r.ReceiverLogin, q.ReceiverLogin))
}

// Older runners accept only POST and ignore receiver identity. Do not let
// them silently stage or delete generations without authorization.
func (q MigrationDiskRequest) method() string {
	if q.SparseLive || q.SparseCutover || q.Transfer.ReleaseHash != "" || q.Plan != nil && q.Plan.Sparse {
		return "SPARSE" // A legacy runner must reject rather than ignore the release fence.
	}
	if q.Plan != nil || q.Transfer.Layout != "" || q.PackedCleanup {
		return http.MethodPatch // Legacy runners must never silently omit a disk.
	}
	if q.Action == "drop-precopy" {
		return http.MethodDelete
	}
	if q.PreCopy && q.Action == "receive-disk" {
		return http.MethodPut
	}
	return http.MethodPost
}

// MigrationDisk is an internal streaming RPC. Only the trusted frontend's
// migration path may supply its input through srv; public import never does.
func (c *Client) MigrationDisk(ctx context.Context, q MigrationDiskRequest, in io.Reader, out io.Writer) (MigrationDiskResult, error) {
	var result MigrationDiskResult
	if q.Action == "check" {
		q.BoundReceipts = true
	}
	metadata, err := json.Marshal(q)
	if err != nil {
		return result, err
	}
	if in != nil {
		// HTTP owns its request body, not the enclosing SSH session. Closing
		// that session here would discard the command's exit status.
		in = io.NopCloser(in)
	}
	req, err := http.NewRequestWithContext(ctx, q.method(), c.baseURL+"/vm/migration-disk-v1", in)
	if err != nil {
		return result, err
	}
	req.Header.Set("X-Srv-Migration", string(metadata))
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return result, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return result, fmt.Errorf("native migration runner: %s: %s", resp.Status, body)
	}
	if out != nil {
		_, err = io.Copy(out, resp.Body)
	} else {
		err = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&result)
	}
	if err == nil && q.Action == "check" && (!result.SerializedPayload || !result.DirectBtrfs) {
		err = errors.New("upgrade runner: migration requires direct Btrfs and serialized payload admission")
	}
	if err == nil && q.Action == "check" && !result.BoundReceipts {
		err = errors.New("upgrade runner: migration requires authenticated disk receipts")
	}
	return result, err
}

func (s *Server) migrationSource(q MigrationDiskRequest) string {
	token := q.Token
	if q.PreCopy {
		token = "pre-" + token
	}
	return filepath.Join(s.config.MigrationStoreDir, "sources", receiptKey(q.Name), token)
}

// Live generations have separate source and receive receipts. Only the
// stopped transfer can publish a disk, even if a token is reused.
func (q MigrationDiskRequest) validGeneration() bool {
	if q.OfflineBytes < 0 || q.EstimatedBytes < 0 || q.SparseCutover && q.PreCopy || q.SparseLive && !q.PreCopy {
		return false
	}
	if q.Transfer.ValidateIndex() != nil {
		return false
	}
	if q.Previous != "" && (!canonicalColdUUID(q.Previous) || q.Previous == q.Token) {
		return false
	}
	if d := q.Transfer; d.Layout != "" {
		if len(d.Layout) != 64 || len(d.SetID) != 64 || d.Base != nil || d.Disk.ID != q.Token || d.Disk.Parent != "" {
			return false
		}
		if (q.Action == "receive-disk" || q.Action == "send-disk") && q.Previous != d.Previous {
			return false
		}
	}
	if q.PreCopy {
		switch q.Action {
		case "prepare", "send-base", "send-disk", "base-present", "receive-base", "receive-disk":
			return true
		case "cleanup", "drop-precopy", "index-refresh", "index-check", "index-status", "index-confirmed":
			return q.Previous == ""
		}
		return false
	}
	return q.Action != "drop-precopy"
}

func (s *Server) migrationImportPath(name string) string {
	// Flat *.json files in receiptDir are exclusively lifecycle start receipts.
	return filepath.Join(s.receiptDir(name), "migration-import")
}

// The payload lock serializes disk receives across names. Keep intent out of
// the receipt path so even older publish/discard handlers require completion.
func beginMigrationReceive(root, incoming string, receipt migrationDiskReceipt) (complete bool, err error) {
	for _, path := range []string{incoming, incoming + ".intent"} {
		b, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return false, err
		}
		var existing migrationDiskReceipt
		if json.Unmarshal(b, &existing) != nil || !strings.EqualFold(existing.ReceiverLogin, receipt.ReceiverLogin) {
			return false, errors.New("migration stage receiver mismatch")
		}
		// Login comparison follows service ownership semantics. Preserve the
		// originally recorded spelling on disk even on an exact retry.
		existing.ReceiverLogin = receipt.ReceiverLogin
		existing.Receive = nil
		existing.Confirmed = false
		existing.ReceivedAt = time.Time{}
		if !reflect.DeepEqual(existing, receipt) {
			return false, errors.New("migration stage already belongs to another transfer")
		}
		// Retry a possibly failed directory sync before receiving more data.
		return path == incoming, storage.SyncPath(root)
	}
	// An older runner may have published the object before recording its
	// source. Never let a retry claim such an orphan, even with exact bytes.
	if _, err := os.Lstat(filepath.Join(root, "objects", receipt.Transfer.Disk.ID)); !errors.Is(err, os.ErrNotExist) {
		return false, errors.New("migration object exists or cannot be inspected without a source binding")
	}
	return false, atomicColdJSON(incoming+".intent", receipt, 0600)
}

// Serialize source generations (including incremental parents) independently
// of VM lifecycle. Wait before taking the name lock, never behind a stream
// while holding it. Storage children retain this flock across runner crashes.
func (s *Server) lockMigrationSource(ctx context.Context, name string) (context.Context, func(), error) {
	return s.lockMigrationSide(ctx, name, "migration-source.lock")
}

func (s *Server) lockMigrationSide(ctx context.Context, name, file string) (context.Context, func(), error) {
	if s.config.JailerBaseDir == "" {
		return ctx, nil, errors.New("jailer base directory required for migration locking")
	}
	dir := s.receiptDir(name)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return ctx, nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, file), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return ctx, nil, err
	}
	if err := flockContext(ctx, f, syscall.LOCK_EX); err != nil {
		f.Close()
		return ctx, nil, err
	}
	return storage.WithInheritedLock(ctx, f), func() { _ = f.Close() }, nil
}

// SourceCutover binds source reservation, cold hydration and disk preparation
// to the same authenticated peer and incarnation.
func SourceCutover(name, instanceID, token, peer string) storage.Cutover {
	return storage.Cutover{Name: name, SourceID: instanceID, Token: token, Peer: peer, Source: true}
}

// Receive and base-present use InstanceID for the source incarnation. Only
// publish uses SourceID. The forwarding peer is common to all three RPCs;
// ReceiverLogin is set only on streams, not the reservation or base probe.
func (q MigrationDiskRequest) Cutover() storage.Cutover {
	if q.Action == "reserve-source" || q.Action == "prepare" {
		return SourceCutover(q.Name, q.InstanceID, q.Token, q.ReceiverPeer)
	}
	return storage.Cutover{Name: q.Name, SourceID: q.InstanceID, Token: q.Token, Peer: q.ReceiverPeer}
}

func (q MigrationDiskRequest) admitReceive(ctx context.Context, a *storage.PayloadAdmission, cancel context.CancelFunc) (func(), error) {
	if q.Action == "drop-precopy" {
		return a.Enter(nil)
	}
	if q.PreCopy {
		return a.Live(ctx, cancel)
	}
	key := q.Cutover()
	return a.Enter(&key)
}

// Reconstruct geometry locally. A preview never grants permission to stop.
func (s *Server) checkPack(ctx context.Context, q MigrationDiskRequest) (string, error) {
	root := s.config.MigrationStoreDir
	path := filepath.Join(root, ".precopy-"+q.Previous)
	if !q.TargetIndex {
		parent := q
		parent.PreCopy, parent.Token = true, q.Previous
		path = filepath.Join(s.migrationSource(parent), "manifest.json")
	}
	var prior migrationDiskReceipt
	b, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(b, &prior) != nil || q.TargetIndex && !prior.permitsReceiver(q) || prior.Name != q.Name || prior.InstanceID != q.InstanceID || prior.Transfer.Disk.ID != q.Previous || prior.Transfer.SetID != q.Binding || q.Binding == "" {
		return "", errors.New("missing or changed pack receipt")
	}
	d := prior.Transfer
	if q.TargetIndex {
		stored, err := coldstore.LocalStat(ctx, root, q.Previous)
		if err != nil || stored != d.Disk {
			return "", errors.New("target pack parent changed")
		}
	}
	var disks []diskhash.Disk
	if d.Index != nil {
		disks = d.Index.Disks
	}
	size := d.Disk.Size
	if q.SparseCutover {
		if q.EstimatedBytes <= 0 || q.EstimatedBytes > math.MaxInt64-storage.PackMetadataBytes {
			return "", errors.New("invalid sparse estimate")
		}
		size = q.EstimatedBytes + storage.PackMetadataBytes
	}
	payload, err := packSpace(size, disks, false)
	if err != nil || payload > math.MaxInt64-q.OfflineBytes {
		return "", errors.New("pack space overflow")
	}
	free, err := storage.AvailableDiskSpace(root)
	if err != nil {
		return "", err
	}
	payload += q.OfflineBytes
	if err := storage.CheckAvailableSpace(free, payload); err != nil {
		return "", err
	}
	report := fmt.Sprintf("logical=%d available=%d required=%d reserve=%d", d.Disk.Size, free, payload, storage.DiskRuntimeFloorBytes)
	if prior.Receive != nil {
		report += fmt.Sprintf(" charged=%d min-free=%d", prior.Receive.Charged, prior.Receive.MinFree)
	}
	return report, nil
}

type migrationStream struct {
	io.Reader
	io.Writer
	cancel context.CancelFunc
}

func (b migrationStream) CancelRead()  { b.cancel() }
func (b migrationStream) CancelWrite() { b.cancel() }

func (s *Server) handleMigrationDisk(w http.ResponseWriter, r *http.Request) {
	var q MigrationDiskRequest
	metadata := r.Header.Get("X-Srv-Migration")
	if len(metadata) > 512<<10 || json.Unmarshal([]byte(metadata), &q) != nil || r.Method != q.method() ||
		!validName.MatchString(q.Name) || !canonicalColdUUID(q.InstanceID) || !canonicalColdUUID(q.Token) || !q.validGeneration() {
		respondError(w, http.StatusBadRequest, errors.New("invalid native migration request"))
		return
	}
	// Direct Btrfs predates receiver binding. Reject either legacy backend
	// before it stops the guest and tries to receive an unbound disk.
	if q.Action == "check" && (!q.DirectBtrfs || !q.BoundReceipts) {
		respondError(w, http.StatusConflict, errors.New("upgrade backend for direct Btrfs migration with authenticated disk receipts"))
		return
	}
	if s.config.MigrationStoreDir == "" {
		respondError(w, http.StatusConflict, errors.New("configure SRV_MIGRATION_STORE on both hosts before native migration"))
		return
	}
	// Admission spans multiple individually bounded disk transfers. Its
	// lifetime is the coordinator's control connection.
	if q.Action == "reserve-cutover" || q.Action == "reserve-source" {
		// The source coordinator may run locally without a forwarding peer.
		if q.Action == "reserve-cutover" && q.ReceiverPeer == "" {
			respondError(w, http.StatusBadRequest, errors.New("cutover requires a forwarding peer"))
			return
		}
		ctx := r.Context()
		leave, err := s.receives.Reserve(q.Cutover())
		if err != nil {
			respondError(w, http.StatusConflict, err)
			return
		}
		defer leave()
		if err := s.checkPreCopyFence(q.Name); err != nil {
			respondError(w, http.StatusConflict, err)
			return
		}
		// Drain interrupted writers, including inherited child descriptors.
		// Only admission, never the payload flock, spans the next host RPC.
		_, release, err := storage.AcquirePayload(ctx, filepath.Dir(s.config.InstancesDir))
		if err != nil {
			respondError(w, http.StatusConflict, err)
			return
		}
		release()
		if _, err := io.WriteString(w, "ready\n"); err == nil && http.NewResponseController(w).Flush() == nil {
			<-ctx.Done()
		}
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), coldstore.DefaultTimeout)
	defer cancel()
	switch q.Action {
	case "index-status", "index-check", "index-refresh", "index-confirmed":
		result, err := s.verifyGeneration(ctx, q)
		if err != nil {
			respondError(w, http.StatusConflict, err)
			return
		}
		_ = json.NewEncoder(w).Encode(result)
		return
	case "drop-precopy", "receive-disk", "publish", "discard", "stage-ready":
		if q.Transfer.Index != nil || q.Action == "drop-precopy" {
			locked, release, err := s.lockMigrationTarget(ctx, q.Name)
			if err != nil {
				respondError(w, http.StatusConflict, err)
				return
			}
			defer release()
			ctx = locked
		}
	}
	switch q.Action {
	case "prepare", "send-base", "send-disk", "cleanup", "index-final", "release-key":
		locked, release, err := s.lockMigrationSource(ctx, q.Name)
		if err != nil {
			respondError(w, http.StatusConflict, err)
			return
		}
		defer release()
		ctx = locked
	}
	streaming := q.Action == "receive-base" || q.Action == "receive-disk"
	receiving := streaming || q.Action == "drop-precopy"
	writesPayload := receiving || q.Action == "prepare" && q.Plan != nil
	if writesPayload || q.Action == "base-present" {
		leave, err := q.admitReceive(ctx, &s.receives, cancel)
		if err != nil {
			respondError(w, http.StatusConflict, err)
			return
		}
		defer leave()
	}
	if streaming || q.Action == "send-base" || q.Action == "send-disk" {
		controller := http.NewResponseController(w)
		interrupt := controller.SetWriteDeadline
		if streaming {
			// A read deadline after EOF can cancel net/http's next RPC.
			w.Header().Set("Connection", "close")
			interrupt = controller.SetReadDeadline
		}
		done := make(chan struct{})
		stop := context.AfterFunc(ctx, func() {
			_ = interrupt(time.Now())
			close(done)
		})
		defer func() {
			if !stop() {
				<-done
			}
		}()
	}
	checkSpace := q.Action == "stage-ready" || q.Action == "check" && (q.Plan != nil || q.Binding != "")
	s.withDiskAdmission(ctx, w, q.Name, writesPayload || checkSpace, func(ctx context.Context, releaseName func() context.Context) {
		if err := coldstore.ValidateRoot(s.config.MigrationStoreDir); err != nil {
			respondError(w, http.StatusConflict, err)
			return
		}
		storeFS, err := storage.FilesystemUUID(s.config.MigrationStoreDir)
		if err != nil {
			respondError(w, http.StatusConflict, err)
			return
		}
		instancesFS, err := storage.FilesystemUUID(s.config.InstancesDir)
		if err != nil {
			respondError(w, http.StatusConflict, err)
			return
		}
		if storeFS != instancesFS {
			respondError(w, http.StatusConflict, errors.New("migration store and instances must be on the same btrfs filesystem"))
			return
		}
		if q.Action == "check" {
			var capacity string
			if q.Plan == nil && (q.SparseCutover || q.Binding != "") {
				capacity, err = s.checkPack(ctx, q)
				if err != nil {
					respondError(w, http.StatusConflict, err)
					return
				}
			}
			if q.Plan != nil {
				if err := q.Plan.checkCutover(ctx, q, s.config.MigrationStoreDir); err != nil {
					respondError(w, http.StatusConflict, err)
					return
				}
			}
			p, err := verificationPolicy()
			if err != nil {
				respondError(w, http.StatusConflict, err)
				return
			}
			_ = json.NewEncoder(w).Encode(MigrationDiskResult{PackSpace: capacity, SparsePacks: true, BlockVerify: p.BlockVerify, SerializedPayload: true, DirectBtrfs: true, PreCopy: true, Generations: true, BoundReceipts: true, CutoverAdmission: true, DiskSets: true})
			return
		}
		// Live sends only read snapshots. After the destination starts, its
		// private pre-copy parent can be dropped without touching the VM.
		if q.Action != "cleanup" && (!q.PreCopy || receiving && q.Action != "drop-precopy" || q.Action == "base-present") {
			if err = s.storageIdleLocked(q.Name); err != nil {
				respondError(w, http.StatusConflict, err)
				return
			}
		}
		if q.PreCopy && q.Action != "prepare" {
			ctx = releaseName()
		}
		body := migrationStream{r.Body, w, cancel}
		result, stream, err := s.migrationDiskLocked(ctx, q, body, releaseName)
		if err == nil && q.PreCopy && q.Action == "cleanup" {
			// An already authorized prepare may still be queued behind cleanup.
			err = atomicColdJSON(s.preCopyDeletedPath(q), q.InstanceID, 0600)
		}
		if err != nil {
			respondError(w, http.StatusConflict, err)
			return
		}
		if stream != nil {
			// Announce success only when the producer has started. A later failure
			// aborts HTTP rather than turning an incomplete stream into success.
			if err := stream(body); err != nil {
				panic(http.ErrAbortHandler)
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(result)
	})
}

type preCopyIntent struct {
	InstanceID, Token     string
	Disk                  storage.SubvolumeIdentity
	Scratch, Parent, Pack string `json:",omitempty"`
}

// Called under runner admission only after proving the manifest absent. Never
// adopt a partially hashed snapshot or delete an unbound subvolume.
func resetPreCopy(ctx context.Context, source string, q MigrationDiskRequest) error {
	b, err := os.ReadFile(filepath.Join(source, "intent"))
	if errors.Is(err, os.ErrNotExist) {
		entries, err := os.ReadDir(source)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if !entry.Type().IsRegular() || !strings.HasPrefix(entry.Name(), ".cold-state-") {
				return errors.New("unbound pre-copy snapshot")
			}
			if err := os.Remove(filepath.Join(source, entry.Name())); err != nil {
				return err
			}
		}
		if err := os.Remove(source); !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	var intent preCopyIntent
	if err != nil || json.Unmarshal(b, &intent) != nil || intent.InstanceID != q.InstanceID || intent.Token != q.Token || intent.Disk.UUID == "" || (q.Action == "prepare" && intent.Disk != q.ExpectedDisk) {
		return errors.New("pre-copy snapshot intent mismatch")
	}
	path := filepath.Join(source, "disk")
	if intent.Scratch != "" {
		if !canonicalColdUUID(intent.Scratch) {
			return errors.New("invalid pre-copy scratch identity")
		}
		if err := releaseMigrationLVs(ctx, q.Name, q.Token); err != nil {
			return err
		}
		if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
			path = filepath.Join(source, intent.Scratch)
		} else if intent.Pack == "" {
			return errors.New("unbound pre-copy disk set")
		}
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		snap, err := storage.InspectSubvolume(ctx, path)
		if intent.Scratch != "" {
			if err != nil || snap.ParentUUID != intent.Parent || intent.Pack != "" && snap.UUID != intent.Pack {
				return errors.New("unrecognized pre-copy disk set")
			}
		} else if err != nil || snap.ParentUUID != intent.Disk.UUID {
			return errors.New("unrecognized pre-copy snapshot")
		}
		if err := storage.DeleteSubvolume(ctx, path, snap); err != nil {
			return err
		}
	}
	return os.RemoveAll(source)
}

func (s *Server) preCopyDeletedPath(q MigrationDiskRequest) string {
	return filepath.Join(s.receiptDir(q.Name), "precopy-deleted-"+q.Token)
}

var checkPreCopySpace = storage.CheckDiskSpace

func (s *Server) migrationDiskLocked(ctx context.Context, q MigrationDiskRequest, in io.Reader, releaseName func() context.Context) (MigrationDiskResult, func(io.Writer) error, error) {
	var result MigrationDiskResult
	root := s.config.MigrationStoreDir
	disk := filepath.Join(s.config.InstancesDir, q.Name, "disk")
	source := s.migrationSource(q)
	if q.Action == "prepare" {
		if q.SparseCutover && (q.Plan == nil || !q.Plan.Sparse || q.Previous == "") {
			return result, nil, errors.New("sparse cutover requires a packed parent")
		}
		if q.PreCopy {
			if err := s.coldDeletionFence(ColdRequest{Name: q.Name, InstanceID: q.InstanceID}); err != nil {
				return result, nil, err
			}
			if _, err := os.Lstat(s.preCopyDeletedPath(q)); !errors.Is(err, os.ErrNotExist) {
				return result, nil, errors.New("pre-copy generation already cleaned up or inaccessible")
			}
		}
		if q.Plan != nil {
			if err := q.Plan.validate(); err != nil {
				return result, nil, err
			}
		}
		if q.Plan != nil && q.Plan.Parts[0].Block.Token != "" {
			// Managed roots have no disk subvolume. The runner checks the
			// root claim and actual device identity when pinning its snapshot.
			q.ExpectedDisk = storage.SubvolumeIdentity{UUID: q.InstanceID, ID: q.Plan.Identity()}
		} else if actual, err := storage.ValidateDiskSubvolume(ctx, disk); err != nil || actual != q.ExpectedDisk {
			return result, nil, errors.New("source disk identity changed")
		}
		id := q.ExpectedDisk
		cold, err := s.readCold(ColdRequest{Name: q.Name, InstanceID: q.InstanceID})
		if err != nil {
			return result, nil, err
		}
		if cold != nil && cold.Phase != coldHot && cold.Phase != coldPurged {
			return result, nil, errors.New("hydrate cold disk before migration")
		}
		if b, err := os.ReadFile(filepath.Join(source, "manifest.json")); err == nil {
			var receipt migrationDiskReceipt
			if json.Unmarshal(b, &receipt) != nil || receipt.InstanceID != q.InstanceID || receipt.LocalDisk != id || receipt.Transfer.Disk.ID != q.Token {
				return result, nil, errors.New("migration snapshot belongs to a different incarnation")
			}
			if q.SparseCutover != (receipt.Transfer.ReleaseHash != "") || (q.Plan != nil) != (receipt.Transfer.Layout != "") || q.Plan != nil && (receipt.Transfer.SetID != q.Plan.Identity() || receipt.Transfer.Previous != q.Previous) {
				return result, nil, errors.New("migration snapshot inventory changed")
			}
			if err := receipt.checkSourceIndex(ctx, source); err != nil {
				return result, nil, err
			}
			if q.Plan != nil {
				if err := errors.Join(storage.SyncPath(source), storage.SyncPath(filepath.Dir(source))); err != nil {
					return result, nil, err
				}
			}
			result.Transfer, result.Disks = receipt.Transfer, receipt.Disks
			return result, nil, nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return result, nil, err
		}
		path := filepath.Join(source, "disk")
		if q.PreCopy || q.Plan != nil {
			// A partial candidate consumes the space needed for its replacement.
			if err := resetPreCopy(ctx, source, q); err != nil {
				return result, nil, err
			}
			space, payload := disk, int64(0)
			if q.Plan != nil {
				space = root
				payload, err = packSpace(q.Plan.Size, q.Plan.indexDisks(), q.Previous == "")
				if err != nil {
					return result, nil, err
				}
				if q.Plan.Sparse && (q.PreCopy || q.SparseCutover) {
					payload -= q.Plan.Size
					if q.Previous == "" {
						payload -= q.Plan.Size
					}
					payload += storage.PackMetadataBytes
				}
			}
			if err := checkPreCopySpace(space, payload); err != nil {
				return result, nil, err
			}
			if err := os.MkdirAll(filepath.Dir(source), 0700); err != nil {
				return result, nil, err
			}
			if err := os.Mkdir(source, 0700); err != nil {
				return result, nil, err
			}
			if q.Plan == nil {
				if err := atomicColdJSON(filepath.Join(source, "intent"), preCopyIntent{InstanceID: q.InstanceID, Token: q.Token, Disk: id}, 0600); err != nil {
					return result, nil, err
				}
			}
			// Only roll back our fresh generation. A manifest may already be
			// visible even when the final directory sync failed.
			defer func() {
				if _, err := os.Lstat(filepath.Join(source, "manifest.json")); !errors.Is(err, os.ErrNotExist) {
					return
				}
				cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
				defer cancel()
				_ = resetPreCopy(cleanup, source, q)
			}()
		} else if err := os.MkdirAll(source, 0700); err != nil {
			return result, nil, err
		}
		// An interrupted snapshot without its manifest has no incarnation proof.
		// Never silently adopt it; retain it for explicit recovery.
		if q.Plan != nil {
			if err := s.packMigration(ctx, q, path, &result); err != nil {
				return result, nil, err
			}
		} else if err := storage.SnapshotSubvolume(ctx, disk, path, true); err != nil {
			return result, nil, err
		}
		if q.PreCopy {
			ctx = releaseName()
		}
		if spec := result.Transfer.Index; spec != nil {
			age, e := FullVerifyAge(q.Plan.pools()...)
			if e != nil {
				return result, nil, e
			}
			result.Transfer.Disk, err = coldstore.BuildIndex(ctx, source, result.Transfer.Disk, *spec, result.parentDir, result.changes, age)
			if q.Previous == "" || spec.Mode == "shadow" {
				result.ScannedBytes = q.Plan.Size
			}
		} else {
			result.Transfer.Disk, err = coldObject(ctx, q.Token, path)
			result.ScannedBytes = result.Transfer.Disk.Size
		}
		if err != nil {
			return result, nil, err
		}
		if q.Plan != nil {
			if q.Plan.Sparse {
				if err := checkPreCopySpace(root, storage.PackMetadataBytes); err != nil {
					return result, nil, err
				}
			}
			var key string
			if q.SparseCutover {
				key = uuid.NewString()
				result.Transfer.ReleaseHash = releaseHash(key)
			}
			err := atomicColdJSON(filepath.Join(source, "manifest.json"), migrationDiskReceipt{ReleaseKey: key, Name: q.Name, Job: q.Plan.Job, Disks: result.Disks, Pools: q.Plan.pools(), InstanceID: q.InstanceID, Transfer: result.Transfer, LocalDisk: id}, 0600)
			if err == nil {
				err = storage.SyncPath(filepath.Dir(source))
			}
			return result, nil, err
		}
		baseName, baseID, err := s.findColdBase(ctx, id.ParentUUID)
		if err != nil {
			return result, nil, err
		}
		if baseName != "" {
			base, err := coldObject(ctx, baseID.UUID, filepath.Join(filepath.Dir(s.config.InstancesDir), "image-bases", baseName, "disk"))
			if err != nil {
				return result, nil, err
			}
			result.Transfer.Base = &base
		} else {
			// A VM already migrated here records its original common base,
			// whose UUID is no longer its immediate writable snapshot parent.
			b, err := os.ReadFile(s.migrationImportPath(q.Name))
			if err == nil {
				var receipt migrationDiskReceipt
				if json.Unmarshal(b, &receipt) != nil {
					return result, nil, errors.New("invalid migration provenance")
				}
				if receipt.InstanceID == q.InstanceID && receipt.LocalDisk == id && receipt.Transfer.Base != nil {
					base, err := coldstore.LocalStat(ctx, root, receipt.Transfer.Base.ID)
					if err != nil || base != *receipt.Transfer.Base {
						return result, nil, errors.New("migration base is missing or changed")
					}
					result.Transfer.Base = &base
				}
			} else if !errors.Is(err, os.ErrNotExist) {
				return result, nil, err
			}
		}
		if result.Transfer.Base != nil {
			result.Transfer.Disk.Parent = result.Transfer.Base.ID
		}
		if err := atomicColdJSON(filepath.Join(source, "manifest.json"), migrationDiskReceipt{InstanceID: q.InstanceID, Transfer: result.Transfer, LocalDisk: id}, 0600); err != nil {
			return result, nil, err
		}
		return result, nil, nil
	}
	if q.Action == "send-base" || q.Action == "send-disk" || q.Action == "cleanup" || q.Action == "index-final" || q.Action == "release-key" {
		var receipt migrationDiskReceipt
		b, err := os.ReadFile(filepath.Join(source, "manifest.json"))
		if q.Action == "cleanup" && errors.Is(err, os.ErrNotExist) {
			if q.PreCopy || q.PackedCleanup {
				return result, nil, resetPreCopy(ctx, source, q)
			}
			if _, statErr := os.Lstat(source); errors.Is(statErr, os.ErrNotExist) {
				return result, nil, nil
			}
		}
		if err != nil {
			return result, nil, err
		}
		if json.Unmarshal(b, &receipt) != nil || receipt.InstanceID != q.InstanceID || receipt.Transfer.Disk.ID != q.Token ||
			(q.Action != "cleanup" && !reflect.DeepEqual(receipt.Transfer, q.Transfer)) {
			return result, nil, errors.New("migration source receipt mismatch")
		}
		if q.Action == "cleanup" {
			if receipt.Transfer.Layout != "" {
				if err := releaseMigrationLVs(ctx, q.Name, q.Token); err != nil {
					return result, nil, err
				}
			}
			path := filepath.Join(source, "disk")
			if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
				return result, nil, os.RemoveAll(source)
			}
			id, err := storage.InspectSubvolume(ctx, path)
			if err != nil {
				return result, nil, err
			}
			if id.UUID != receipt.Transfer.Disk.UUID {
				return result, nil, errors.New("migration snapshot identity changed")
			}
			if err := storage.DeleteSubvolume(ctx, path, id); err != nil {
				return result, nil, err
			}
			return result, nil, os.RemoveAll(source)
		}
		parent := ""
		if receipt.Transfer.Base != nil {
			base := *receipt.Transfer.Base
			name, _, err := s.findColdBase(ctx, base.UUID)
			if err != nil {
				return result, nil, err
			}
			if name != "" {
				parent = filepath.Join(filepath.Dir(s.config.InstancesDir), "image-bases", name, "disk")
			} else {
				parent = filepath.Join(root, "objects", base.ID, "disk")
			}
		}
		if q.Action == "release-key" {
			if q.PreCopy || receipt.Job != q.Token || !q.Transfer.AllowsRelease(receipt.ReleaseKey) || receipt.ReleaseKey == "" {
				return result, nil, errors.New("invalid sparse release receipt")
			}
			result.ReleaseKey = receipt.ReleaseKey
			return result, nil, receipt.checkSourceIndex(ctx, source)
		}
		if q.Action == "index-final" {
			if q.PreCopy || receipt.Job != q.Token || receipt.Transfer.Index == nil {
				return result, nil, errors.New("invalid final verification request")
			}
			age, err := FullVerifyAge(receipt.Pools...)
			if err != nil {
				return result, nil, err
			}
			return result, nil, coldstore.CheckIndex(ctx, source, receipt.Transfer.Disk, *receipt.Transfer.Index, age-model.PublicationWindow)
		}
		if err := receipt.checkSourceIndex(ctx, source); err != nil {
			return result, nil, err
		}
		object, path := receipt.Transfer.Disk, filepath.Join(source, "disk")
		if q.Action == "send-disk" && q.Previous != "" {
			previous := q
			previous.PreCopy, previous.Token = true, q.Previous
			stage := s.migrationSource(previous)
			var prior migrationDiskReceipt
			data, err := os.ReadFile(filepath.Join(stage, "manifest.json"))
			if err != nil || json.Unmarshal(data, &prior) != nil || prior.InstanceID != q.InstanceID || prior.LocalDisk != receipt.LocalDisk || prior.Transfer.Disk.ID != q.Previous || prior.Transfer.SetID != receipt.Transfer.SetID {
				return result, nil, errors.New("pre-copy parent belongs to a different source disk")
			}
			parent = filepath.Join(stage, "disk")
			id, err := storage.ValidateDiskSubvolume(ctx, parent)
			if err != nil || id.UUID != prior.Transfer.Disk.UUID {
				return result, nil, errors.New("pre-copy parent identity changed")
			}
			// Only the send stream depends on this temporary parent. The
			// published object's provenance still names the shared image base.
			object.Parent = q.Previous
		}
		if q.Action == "send-base" {
			if receipt.Transfer.Base == nil {
				return result, nil, errors.New("migration has no base")
			}
			object, path, parent = *receipt.Transfer.Base, parent, ""
		}
		return result, func(out io.Writer) error {
			if err := coldstore.Send(ctx, object, path, parent, out); err != nil {
				return err
			}
			return receipt.checkSourceIndex(ctx, source)
		}, nil
	}
	transfer := q.Transfer
	// The immutable Btrfs object proves content, not the authorizing source
	// incarnation. Bind the two under the receive/import payload lock.
	incoming := filepath.Join(root, ".incoming-"+q.Token)
	other := filepath.Join(root, ".precopy-"+q.Token)
	// Never expose a sealed pack through the legacy import namespace.
	if q.PreCopy || transfer.ReleaseHash != "" {
		incoming, other = other, incoming
	}
	if (q.Action == "drop-precopy" || q.Action == "receive-disk") && (strings.TrimSpace(q.ReceiverLogin) == "" || q.ReceiverPeer == "") {
		return result, nil, errors.New("migration requires an authenticated receiver")
	}
	// Both disk stages and shared bases use one object ID space. A pending
	// intent must never grant deletion rights over a different transfer.
	reserved := func(path string) bool {
		_, err := os.Lstat(path)
		_, intentErr := os.Lstat(path + ".intent")
		return !errors.Is(err, os.ErrNotExist) || !errors.Is(intentErr, os.ErrNotExist)
	}
	if (q.Action == "receive-disk" || q.Action == "drop-precopy") && reserved(other) {
		return result, nil, errors.New("migration token reserved by another stage")
	}
	if q.Action == "drop-precopy" && q.PreCopy {
		path := incoming
		b, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			path += ".intent"
			b, err = os.ReadFile(path)
			if errors.Is(err, os.ErrNotExist) {
				return result, nil, coldstore.CancelReceive(ctx, root, q.Token)
			}
		}
		var receipt migrationDiskReceipt
		if err != nil || json.Unmarshal(b, &receipt) != nil || !receipt.permitsReceiver(q) || receipt.Name != q.Name || receipt.InstanceID != q.InstanceID || receipt.Transfer.Disk.ID != q.Token || (transfer.Disk.ID != "" && !reflect.DeepEqual(receipt.Transfer, transfer)) {
			return result, nil, errors.New("pre-copy cleanup receipt mismatch")
		}
		if err := coldstore.Remove(ctx, root, q.Token); err != nil {
			return result, nil, err
		}
		if err := os.Remove(path); err != nil {
			return result, nil, err
		}
		return result, nil, storage.SyncPath(root)
	}
	if transfer.Disk.ID != q.Token || (transfer.Disk.Parent == "") != (transfer.Base == nil) || transfer.Base != nil && transfer.Disk.Parent != transfer.Base.ID {
		return result, nil, errors.New("invalid migration objects")
	}
	if q.Action == "publish" || q.Action == "discard" || q.Action == "stage-ready" {
		if q.Action != "stage-ready" && !transfer.AllowsRelease(q.ReleaseKey) {
			return result, nil, errors.New("migration import is not released")
		}
		var receipt migrationDiskReceipt
		b, err := os.ReadFile(incoming)
		if err != nil || json.Unmarshal(b, &receipt) != nil || !receipt.permitsReceiver(q) || receipt.Name != q.Name || receipt.InstanceID != q.SourceID || !reflect.DeepEqual(receipt.Transfer, transfer) {
			return result, nil, errors.New("migration stage receipt mismatch")
		}
		if transfer.Index != nil && q.Action != "discard" {
			// The source grants at least PublicationWindow after this receive
			// finished. Start the local clock earlier, without comparing host clocks.
			elapsed := time.Since(receipt.ReceivedAt)
			if elapsed < 0 || elapsed >= model.PublicationWindow {
				return result, nil, errors.New("source verification grant expired")
			}
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, model.PublicationWindow-elapsed)
			defer cancel()
		}
	}
	switch q.Action {
	case "stage-ready":
		if transfer.ReleaseHash == "" || !q.SparseCutover {
			return result, nil, errors.New("not a sealed migration")
		}
		stored, err := coldstore.LocalStat(ctx, root, q.Token)
		if err != nil || stored != transfer.Disk {
			return result, nil, errors.New("sealed migration object changed")
		}
		if spec := transfer.Index; spec != nil {
			age, err := FullVerifyAge(transfer.Storage)
			if err != nil {
				return result, nil, err
			}
			if err := coldstore.CheckIndex(ctx, filepath.Join(root, "objects", q.Token), stored, *spec, age); err != nil {
				return result, nil, err
			}
		}
		result.Transfer = transfer
		return result, nil, storage.CheckDiskSpace(root, q.EstimatedBytes)
	case "base-present":
		if transfer.Base == nil {
			result.BasePresent = true
			return result, nil, nil
		}
		base, err := coldstore.LocalStat(ctx, root, transfer.Base.ID)
		if errors.Is(err, os.ErrNotExist) {
			return result, nil, nil
		}
		if err != nil {
			return result, nil, err
		}
		if base != *transfer.Base {
			return result, nil, errors.New("existing base differs from source")
		}
		result.BasePresent = true
	case "receive-base", "receive-disk":
		object := transfer.Disk
		if q.Action == "receive-disk" && q.Previous != "" {
			var prior migrationDiskReceipt
			data, err := os.ReadFile(filepath.Join(root, ".precopy-"+q.Previous))
			if err != nil || json.Unmarshal(data, &prior) != nil || !prior.permitsReceiver(q) || prior.Name != q.Name || prior.InstanceID != q.InstanceID || prior.Transfer.Disk.ID != q.Previous || prior.Transfer.SetID != transfer.SetID || prior.Transfer.Layout != transfer.Layout {
				return result, nil, errors.New("pre-copy receive receipt mismatch")
			}
			if (transfer.Index != nil) != (prior.Transfer.Index != nil) || transfer.Index != nil && (transfer.Index.ParentHash != prior.Transfer.Disk.BlockHash || transfer.Index.Mode != prior.Transfer.Index.Mode || transfer.Storage != prior.Transfer.Storage || !reflect.DeepEqual(transfer.Index.Disks, prior.Transfer.Index.Disks)) {
				return result, nil, errors.New("pre-copy index parent mismatch")
			}
			stored, err := coldstore.LocalStat(ctx, root, q.Previous)
			if err != nil || stored != prior.Transfer.Disk {
				return result, nil, errors.New("pre-copy receive parent missing or changed")
			}
		}
		if q.Action == "receive-base" {
			if transfer.Base == nil {
				return result, nil, errors.New("migration has no base")
			}
			object = *transfer.Base
		}
		// Under payload admission, an exact published object only needs its
		// redundant stream drained. A pending intent alone proves no allocation.
		stored, err := coldstore.LocalStat(ctx, root, object.ID)
		switch {
		case errors.Is(err, os.ErrNotExist):
			payload := object.Size
			if transfer.Index != nil {
				payload, err = packSpace(payload, transfer.Index.Disks, false)
				if err != nil {
					return result, nil, err
				}
			}
			if payload > math.MaxInt64-q.OfflineBytes {
				return result, nil, errors.New("migration receive space overflow")
			}
			payload += q.OfflineBytes
			if q.Action == "receive-disk" && transfer.Layout != "" && (q.SparseLive || q.SparseCutover) {
				if q.SparseCutover != (transfer.ReleaseHash != "") {
					return result, nil, errors.New("missing sparse import fence")
				}
				ctx, err = coldstore.WithReceiveBudget(ctx, root, object.Size, payload-object.Size)
				if err != nil {
					return result, nil, err
				}
				ctx = coldstore.WithReceiveParent(ctx, q.Previous)
			} else if err := storage.CheckDiskSpace(root, payload); err != nil {
				return result, nil, err
			}
		case err != nil:
			return result, nil, err
		case stored != object:
			return result, nil, errors.New("existing migration object differs from source")
		}
		if q.Action == "receive-base" {
			if reserved(filepath.Join(root, ".precopy-"+object.ID)) || reserved(filepath.Join(root, ".incoming-"+object.ID)) {
				return result, nil, errors.New("migration base reserved by a disk stage")
			}
			return result, nil, coldstore.Receive(ctx, root, object, in)
		}
		receipt := migrationDiskReceipt{Name: q.Name, InstanceID: q.InstanceID, Transfer: transfer, ReceiverLogin: q.ReceiverLogin, ReceiverPeer: q.ReceiverPeer}
		complete, err := beginMigrationReceive(root, incoming, receipt)
		if err != nil {
			return result, nil, err
		}
		if spec := transfer.Index; spec != nil {
			age, e := FullVerifyAge(transfer.Storage)
			if e != nil {
				return result, nil, e
			}
			err = coldstore.ReceiveIndexed(ctx, root, object, in, *spec, age)
		} else {
			err = coldstore.Receive(ctx, root, object, in)
		}
		if err != nil || complete {
			return result, nil, err
		}
		if !q.PreCopy && transfer.Index != nil {
			receipt.ReceivedAt = time.Now().UTC()
		}
		receipt.Receive = coldstore.PackReceiveStats(ctx)
		if receipt.Receive != nil || !receipt.ReceivedAt.IsZero() {
			if err := atomicColdJSON(incoming+".intent", receipt, 0600); err != nil {
				return result, nil, err
			}
		}
		if err := os.Rename(incoming+".intent", incoming); err != nil {
			return result, nil, err
		}
		return result, nil, storage.SyncPath(root)
	case "publish":
		if err := s.coldDeletionFence(ColdRequest{Name: q.Name, InstanceID: q.InstanceID}); err != nil {
			return result, nil, err
		}
		if err := storage.ValidatePath(disk); err != nil {
			return result, nil, err
		}
		info, err := os.Stat(filepath.Dir(disk))
		if err != nil {
			return result, nil, err
		}
		if spec := transfer.Index; spec != nil {
			age, e := FullVerifyAge(transfer.Storage)
			if e != nil {
				return result, nil, e
			}
			err = coldstore.CloneIndexed(ctx, root, transfer.Disk, disk, *spec, age)
		} else {
			err = coldstore.Clone(ctx, root, transfer.Disk, disk)
		}
		if err != nil {
			return result, nil, err
		}
		owner := info.Sys().(*syscall.Stat_t)
		for _, path := range []string{disk, filepath.Join(disk, "rootfs.img")} {
			if err := os.Chown(path, int(owner.Uid), int(owner.Gid)); err != nil {
				return result, nil, err
			}
		}
		id, err := storage.ValidateDiskSubvolume(ctx, disk)
		if err != nil {
			return result, nil, err
		}
		if err := atomicColdJSON(s.migrationImportPath(q.Name), migrationDiskReceipt{InstanceID: q.InstanceID, Transfer: transfer, LocalDisk: id}, 0600); err != nil {
			return result, nil, err
		}
		return result, nil, storage.SyncPath(filepath.Dir(disk))
	case "discard":
		if err := coldstore.Remove(ctx, root, transfer.Disk.ID); err != nil {
			return result, nil, err
		}
		return result, nil, os.Remove(incoming)
	default:
		return result, nil, errors.New("unknown migration disk action")
	}
	return result, nil, nil
}
