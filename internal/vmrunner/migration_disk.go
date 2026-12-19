package vmrunner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"time"

	"srv/internal/coldstore"
	"srv/internal/model"
	"srv/internal/storage"
)

// MigrationDisk describes immutable transfer objects, not a space reservation.
// Base is retained at the destination; Disk is discarded after publication.
type MigrationDisk struct {
	Disk coldstore.Object  `json:"disk"`
	Base *coldstore.Object `json:"base,omitempty"`
}

type MigrationDiskRequest struct {
	Sample        *model.PreCopySample      `json:"sample,omitempty"`
	Job           *model.PreCopy            `json:"job,omitempty"`
	Action        string                    `json:"action"`
	DirectBtrfs   bool                      `json:"direct_btrfs,omitempty"`
	BoundReceipts bool                      `json:"bound_receipts,omitempty"`
	PreCopy       bool                      `json:"pre_copy,omitempty"`
	Scheduled     bool                      `json:"scheduled,omitempty"`
	Bandwidth     int64                     `json:"bandwidth,omitempty"`
	Previous      string                    `json:"previous,omitempty"`
	ReceiverLogin string                    `json:"receiver_login,omitempty"`
	ReceiverPeer  string                    `json:"receiver_peer,omitempty"`
	ReceiverAdmin bool                      `json:"receiver_admin,omitempty"`
	SourceID      string                    `json:"source_id,omitempty"`
	Name          string                    `json:"name"`
	InstanceID    string                    `json:"instance_id"`
	Token         string                    `json:"token"`
	ExpectedDisk  storage.SubvolumeIdentity `json:"expected_disk"`
	Transfer      MigrationDisk             `json:"transfer"`
}

type MigrationDiskResult struct {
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
		err = json.NewDecoder(io.LimitReader(resp.Body, 8192)).Decode(&result)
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
	if q.Previous != "" && (!canonicalColdUUID(q.Previous) || q.Previous == q.Token) {
		return false
	}
	if q.PreCopy {
		switch q.Action {
		case "prepare", "send-base", "send-disk", "base-present", "receive-base", "receive-disk":
			return true
		case "cleanup", "drop-precopy":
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
	if s.config.JailerBaseDir == "" {
		return ctx, nil, errors.New("jailer base directory required for migration locking")
	}
	dir := s.receiptDir(name)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return ctx, nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, "migration-source.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return ctx, nil, err
	}
	if err := flockContext(ctx, f, syscall.LOCK_EX); err != nil {
		f.Close()
		return ctx, nil, err
	}
	return storage.WithInheritedLock(ctx, f), func() { _ = f.Close() }, nil
}

// Receive and base-present use InstanceID for the source incarnation. Only
// publish uses SourceID. The forwarding peer is common to all three RPCs;
// ReceiverLogin is set only on streams, not the reservation or base probe.
func (q MigrationDiskRequest) Cutover() storage.Cutover {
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
	if len(metadata) > 8192 || json.Unmarshal([]byte(metadata), &q) != nil || r.Method != q.method() ||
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
	if q.Action == "reserve-cutover" {
		if q.ReceiverPeer == "" {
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
	case "prepare", "send-base", "send-disk", "cleanup":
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
	if receiving || q.Action == "base-present" {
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
	s.withDiskAdmission(ctx, w, q.Name, receiving, func(ctx context.Context, releaseName func() context.Context) {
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
			_ = json.NewEncoder(w).Encode(MigrationDiskResult{SerializedPayload: true, DirectBtrfs: true, PreCopy: true, Generations: true, BoundReceipts: true, CutoverAdmission: true})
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
	InstanceID, Token string
	Disk              storage.SubvolumeIdentity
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
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		snap, err := storage.InspectSubvolume(ctx, path)
		if err != nil || snap.ParentUUID != intent.Disk.UUID {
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
		if q.PreCopy {
			if err := s.coldDeletionFence(ColdRequest{Name: q.Name, InstanceID: q.InstanceID}); err != nil {
				return result, nil, err
			}
			if _, err := os.Lstat(s.preCopyDeletedPath(q)); !errors.Is(err, os.ErrNotExist) {
				return result, nil, errors.New("pre-copy generation already cleaned up or inaccessible")
			}
		}
		id, err := storage.ValidateDiskSubvolume(ctx, disk)
		if err != nil || id != q.ExpectedDisk {
			return result, nil, errors.New("source disk identity changed")
		}
		cold, err := s.readCold(ColdRequest{Name: q.Name, InstanceID: q.InstanceID})
		if err != nil {
			return result, nil, err
		}
		if cold != nil && cold.Phase != "hot" {
			return result, nil, errors.New("hydrate cold disk before migration")
		}
		if b, err := os.ReadFile(filepath.Join(source, "manifest.json")); err == nil {
			var receipt migrationDiskReceipt
			if json.Unmarshal(b, &receipt) != nil || receipt.InstanceID != q.InstanceID || receipt.LocalDisk != id || receipt.Transfer.Disk.ID != q.Token {
				return result, nil, errors.New("migration snapshot belongs to a different incarnation")
			}
			result.Transfer = receipt.Transfer
			return result, nil, nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return result, nil, err
		}
		path := filepath.Join(source, "disk")
		if q.PreCopy {
			// A new snapshot pins extents as the guest writes, but doesn't
			// copy the logical disk. Manifest retries need no new snapshot.
			if err := checkPreCopySpace(disk, 0); err != nil {
				return result, nil, err
			}
			if err := os.MkdirAll(filepath.Dir(source), 0700); err != nil {
				return result, nil, err
			}
			if err := resetPreCopy(ctx, source, q); err != nil {
				return result, nil, err
			}
			if err := os.Mkdir(source, 0700); err != nil {
				return result, nil, err
			}
			if err := atomicColdJSON(filepath.Join(source, "intent"), preCopyIntent{q.InstanceID, q.Token, id}, 0600); err != nil {
				return result, nil, err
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
		if err := storage.SnapshotSubvolume(ctx, disk, path, true); err != nil {
			return result, nil, err
		}
		if q.PreCopy {
			ctx = releaseName()
		}
		object, err := coldObject(ctx, q.Token, path)
		if err != nil {
			return result, nil, err
		}
		result.Transfer.Disk = object
		result.ScannedBytes = object.Size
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
	if q.Action == "send-base" || q.Action == "send-disk" || q.Action == "cleanup" {
		var receipt migrationDiskReceipt
		b, err := os.ReadFile(filepath.Join(source, "manifest.json"))
		if q.Action == "cleanup" && errors.Is(err, os.ErrNotExist) {
			if q.PreCopy {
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
		object, path := receipt.Transfer.Disk, filepath.Join(source, "disk")
		if q.Action == "send-disk" && q.Previous != "" {
			previous := q
			previous.PreCopy, previous.Token = true, q.Previous
			stage := s.migrationSource(previous)
			var prior migrationDiskReceipt
			data, err := os.ReadFile(filepath.Join(stage, "manifest.json"))
			if err != nil || json.Unmarshal(data, &prior) != nil || prior.InstanceID != q.InstanceID || prior.LocalDisk != receipt.LocalDisk || prior.Transfer.Disk.ID != q.Previous {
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
		return result, func(out io.Writer) error { return coldstore.Send(ctx, object, path, parent, out) }, nil
	}
	transfer := q.Transfer
	// The immutable Btrfs object proves content, not the authorizing source
	// incarnation. Bind the two under the receive/import payload lock.
	incoming := filepath.Join(root, ".incoming-"+q.Token)
	other := filepath.Join(root, ".precopy-"+q.Token)
	if q.PreCopy {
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
	if q.Action == "publish" || q.Action == "discard" {
		var receipt migrationDiskReceipt
		b, err := os.ReadFile(incoming)
		if err != nil || json.Unmarshal(b, &receipt) != nil || !receipt.permitsReceiver(q) || receipt.Name != q.Name || receipt.InstanceID != q.SourceID || !reflect.DeepEqual(receipt.Transfer, transfer) {
			return result, nil, errors.New("migration stage receipt mismatch")
		}
	}
	switch q.Action {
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
			if err != nil || json.Unmarshal(data, &prior) != nil || !prior.permitsReceiver(q) || prior.Name != q.Name || prior.InstanceID != q.InstanceID || prior.Transfer.Disk.ID != q.Previous {
				return result, nil, errors.New("pre-copy receive receipt mismatch")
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
			if err := storage.CheckDiskSpace(root, object.Size); err != nil {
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
		if err := coldstore.Receive(ctx, root, object, in); err != nil || complete {
			return result, nil, err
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
		if err := coldstore.Clone(ctx, root, transfer.Disk, disk); err != nil {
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
