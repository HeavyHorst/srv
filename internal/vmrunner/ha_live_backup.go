package vmrunner

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
	"srv/internal/storage"
)

const haLiveBackupEndpoint = "/vm/ha-backup-live-v1"
const haUnboundEndpoint = "/vm/ha-unbound-v1/"

// A database restored from before enable knows nothing about this name's
// HA placement. Its old local images must not become a new backup source.
func (c *Client) CheckHAUnbound(ctx context.Context, name string) error {
	if !validName.MatchString(name) {
		return errors.New("invalid instance name")
	}
	return c.post(ctx, haUnboundEndpoint+name, struct{}{}, nil)
}

func (s *Server) handleHAUnbound(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !validName.MatchString(name) {
		respondError(w, 400, errors.New("invalid HA unbound check"))
		return
	}
	if err := s.checkLocalDiskLocked(name); err != nil {
		respondError(w, 409, errors.New("HA start fence present or unreadable"))
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// An empty ManifestID is a read-only probe before taking the store lock.
type HALiveBackup struct {
	Binding                                          HARequest
	Owner                                            HALiveOwner
	JobID, SeriesID, StoreID, PolicyHash, ManifestID string
	Slot                                             int64
	Window                                           *HAReadWindow   `json:",omitempty"`
	RetainReference                                  bool            `json:"-"` // Client-only request header, not part of the v1 binding.
	Delta                                            *HADeltaRequest `json:"-"`
}

func (b HALiveBackup) valid() bool {
	if w := b.Window; w != nil && (b.Binding.PreCopy != nil || b.ManifestID == "" || w.MeasuredBPS < 0 ||
		w.Duration < HAStreamTimeout || w.Duration > maxHAReadWindow || w.Duration%time.Minute != 0 ||
		w.MeasuredBPS == 0 && w.Duration != HAStreamTimeout) {
		return false
	}
	hash, err := hex.DecodeString(b.PolicyHash)
	return canonicalColdUUID(b.JobID) && canonicalColdUUID(b.SeriesID) && canonicalColdUUID(b.StoreID) &&
		(b.ManifestID == "" || canonicalColdUUID(b.ManifestID)) && b.Slot >= 0 &&
		(b.Slot == 0 && b.PolicyHash == "" || err == nil && len(hash) == 32) &&
		canonicalColdUUID(b.Binding.Set.ResourceID) && b.Binding.Generation > 0 && b.Binding.Rejoin == nil &&
		b.Owner.PID > 1 && b.Owner.Ticks != 0 && b.Owner.RequestID != "" && canonicalColdUUID(b.Owner.BootID)
}

type haBackupOrigin struct {
	VG, UUID, Snapshot, Tag string
	SnapshotUUID            string `json:",omitempty"`
}

type haBackupIntent struct {
	HALiveBackup
	Phase         string
	Expires       time.Time `json:",omitzero"`
	Origins       []haBackupOrigin
	Started       time.Time `json:",omitzero"`
	ReserveBytes  int64     `json:",omitempty"`
	Cleared       bool      `json:",omitempty"`
	ReferenceJob  string    `json:",omitempty"` // Previous receipt permitted alongside this cut.
	guard         *haDRBD
	keepReference bool
	disks         []haCaptureDisk  // verified in-memory handles; never recovered for reading
	pins          []pinnedSnapshot // transferred to the stream only after confirmed thaw
}

func (b *haBackupIntent) snapshotNameTag(i int) (string, string) {
	return fmt.Sprintf("srv-backup-%s-%d", b.JobID, i), "srv.backup." + b.JobID
}

func (b *haBackupIntent) addOrigin(i int, vg, id string) {
	name, tag := b.snapshotNameTag(i)
	b.Origins = append(b.Origins, haBackupOrigin{VG: vg, UUID: id, Snapshot: name, Tag: tag})
}

// The resource and name locks cover the entire request. A leftover reserved
// record therefore has no live holder. Only this pre-LV phase is disposable.
func (s *Server) recoverBackupIntent(dir string, probe bool) error {
	path := filepath.Join(dir, "backup-v1.json")
	data, err := readBackupFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return unmatchedHAFence(blockDir, path)
	}
	if err != nil {
		return err
	}
	if err := s.checkReservedBackup(dir, data); err != nil || probe {
		return err
	}
	if err := unmatchedHAFence(blockDir, path); err != nil {
		return err
	}
	if err := os.Remove(path); err != nil {
		return err
	}
	return syncDirectory(dir)
}

func (s *Server) checkReservedBackup(dir string, data []byte) error {
	var old haBackupIntent
	if err := s.decodeBackup(dir, data, &old); err != nil {
		return err
	}
	if old.Phase != "reserved" {
		return errors.New("HA snapshot cleanup or guest thaw not confirmed")
	}
	return nil
}

func (s *Server) decodeBackup(dir string, data []byte, old *haBackupIntent) error {
	if err := json.Unmarshal(data, old); err != nil {
		return err
	}
	// Only discard the exact format atomicColdJSON writes. This also rejects
	// duplicate keys, missing fields and unknown future extensions.
	canonical, err := json.Marshal(old)
	if err != nil || !bytes.Equal(data, canonical) {
		return errors.New("noncanonical HA backup state")
	}
	return s.validateBackup(dir, old)
}

func (s *Server) validateBackup(dir string, old *haBackupIntent) error {
	if !old.valid() || old.ReserveBytes < 0 ||
		old.ReferenceJob != "" && (!canonicalColdUUID(old.ReferenceJob) || old.ReferenceJob == old.JobID || old.Binding.PreCopy != nil) ||
		(old.Phase == "reserved") != old.Expires.IsZero() || old.Cleared && old.Phase != "cleanup_pending" ||
		old.ManifestID == "" || old.Binding.Set.ResourceID != filepath.Base(dir) || len(old.Origins) != len(old.Binding.Disks) {
		return errors.New("unknown HA backup state; manual recovery required")
	}
	switch old.Phase {
	case "reserved", "capturing", "streaming", "cleanup_pending":
	default:
		return errors.New("unknown HA backup phase")
	}
	node, err := s.haNode()
	if err != nil || node != old.Binding.Set.Source || old.Binding.validate(s.config.HA, node) != nil {
		return errors.New("invalid HA backup placement")
	}
	switch old.Binding.Action {
	case "owned", "acquire", "recover-owner", "takeover":
	default:
		return errors.New("invalid HA backup owner action")
	}
	seen := make(map[string]bool)
	for i, origin := range old.Origins {
		name, tag := old.snapshotNameTag(i)
		if origin.SnapshotUUID != "" && (old.Phase == "reserved" || !haLVMID.MatchString(origin.SnapshotUUID) || seen[origin.SnapshotUUID] || origin.SnapshotUUID == origin.UUID || i > 0 && old.Origins[i-1].SnapshotUUID == "") ||
			old.Phase == "streaming" && origin.SnapshotUUID == "" || seen[origin.UUID] || origin.VG != old.Origins[0].VG || len(origin.VG) != 32 || !haLVMID.MatchString(origin.UUID) || origin.Tag != tag || origin.Snapshot != name {
			return errors.New("invalid HA backup origin receipt")
		}
		seen[origin.UUID], seen[origin.SnapshotUUID] = true, true
	}
	return nil
}

// LVM waiters inherit the lock and can outlive the runner. Only suppress
// an in-progress cut until its durable deadline, never wait for the lock.
func (s *Server) backupBlocked(dir string, obs *HAReceipt) bool {
	path := filepath.Join(dir, "backup-v1.json")
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return unmatchedHAFence(blockDir, path) != nil
	}
	lock, err := storage.OpenNoSymlinks(dir, unix.O_RDONLY|unix.O_DIRECTORY)
	if err != nil {
		return true
	}
	defer lock.Close()
	busy := unix.Flock(int(lock.Fd()), unix.LOCK_SH|unix.LOCK_NB)
	data, err := readBackupFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return false
	}
	var intent haBackupIntent
	if err != nil || json.Unmarshal(data, &intent) != nil {
		return true
	}
	switch intent.Phase {
	case "reserved", "capturing", "streaming", "cleanup_pending":
		obs.BackupPhase, obs.BackupStarted, obs.BackupReserveBytes = intent.Phase, intent.Started, intent.ReserveBytes
	default:
		return true
	}
	if intent.Phase == "reserved" {
		return s.checkReservedBackup(dir, data) != nil
	}
	return !errors.Is(busy, unix.EWOULDBLOCK) || !time.Now().Before(intent.Expires)
}

// ProbeHALive negotiates the read window and framed ranges before capture.
// Never retry a capture on another endpoint once the guest may be frozen.
func (c *Client) ProbeHALive(ctx context.Context, b HALiveBackup) (window, framed bool, err error) {
	if !b.valid() || b.ManifestID != "" || b.Window != nil || b.Delta != nil {
		return false, false, errors.New("invalid HA live backup probe")
	}
	ctx, stop := context.WithTimeout(ctx, time.Minute)
	defer stop()
	resp, err := c.postBlock(ctx, haLiveBackupEndpoint, b)
	if err != nil {
		return false, false, err
	}
	defer resp.Body.Close()
	if err := checkBackupEcho(resp.Body, b.JobID); err != nil {
		return false, false, err
	}
	versions := resp.Header.Values("Srv-HA-Read-Window")
	frames := resp.Header.Values("Srv-HA-Capture")
	if len(versions) == 0 && len(frames) == 0 {
		return false, false, nil
	}
	if len(versions) != 1 || versions[0] != "1" {
		return false, false, errors.New("unsupported HA read window")
	}
	if len(frames) > 1 || len(frames) == 1 && frames[0] != "2" {
		return false, false, errors.New("unsupported HA capture protocol")
	}
	return true, len(frames) == 1, nil
}

// LiveBackup holds the reservation only for the lifetime of use. The reply
// is not a token for a subsequent operation, nor permission to publish.
func (c *Client) LiveBackup(ctx context.Context, b HALiveBackup, use func(context.Context) error) error {
	if use == nil {
		_, _, err := c.ProbeHALive(ctx, b)
		return err
	}
	if !b.valid() || b.ManifestID == "" || b.Window != nil {
		return errors.New("invalid HA live backup binding")
	}
	ctx, stop := context.WithTimeout(ctx, time.Minute)
	defer stop()
	resp, err := c.postBlock(ctx, haLiveBackupEndpoint, b)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	buf := make([]byte, len(b.ManifestID))
	if _, err := io.ReadFull(resp.Body, buf); err != nil || string(buf) != b.ManifestID || resp.ContentLength >= 0 {
		return errors.New("missing HA backup reservation")
	}
	// A lost runner or expired lock cancels the coordinator even if the
	// caller is still connected to srv. There is no continuation on retry.
	lease, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	go func() {
		_, _ = resp.Body.Read(make([]byte, 1))
		cancel(errors.New("lost HA backup reservation"))
	}()
	return errors.Join(use(lease), context.Cause(lease))
}

func (s *Server) handleLiveBackup(w http.ResponseWriter, r *http.Request) {
	var b HALiveBackup
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	d.DisallowUnknownFields()
	if r.Method != http.MethodPost || d.Decode(&b) != nil || d.Decode(new(any)) != io.EOF || !b.valid() || b.Window != nil {
		respondError(w, 400, errors.New("invalid live HA backup request"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), time.Minute)
	defer cancel()
	started := false
	err := s.liveBackup(ctx, b, func(ctx context.Context, _ *haBackupIntent) error {
		started = true
		if _, err := io.WriteString(w, b.ManifestID); err != nil {
			return err
		}
		if err := http.NewResponseController(w).Flush(); err != nil {
			return err
		}
		<-ctx.Done()
		return ctx.Err()
	})
	if !started {
		if err != nil {
			respondError(w, 409, err)
			return
		}
		w.Header().Set("Srv-HA-Read-Window", "1")
		w.Header().Set("Srv-HA-Capture", "2")
		_, _ = io.WriteString(w, b.JobID)
	}
}

func (s *Server) liveBackup(ctx context.Context, b HALiveBackup, use func(context.Context, *haBackupIntent) error) error {
	q := b.Binding
	if _, err := haCopyLayout(q); err != nil {
		return err
	}
	dir := filepath.Join(s.haRoot(), q.Set.ResourceID)
	lock, err := storage.OpenNoSymlinks(dir, unix.O_RDONLY|unix.O_DIRECTORY)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return fmt.Errorf("HA resource busy: %w", err)
	}
	ctx = storage.WithInheritedLock(ctx, lock)
	if b.ManifestID != "" {
		if err := s.reconcileBackup(ctx, dir, nil); err != nil {
			return err
		}
	}
	ctx, unlock, err := s.lockNameInherited(ctx, q.Name)
	if err != nil {
		return err
	}
	defer unlock()
	if err := s.checkPreCopyFence(q.Name); err != nil {
		return err
	}
	if _, err := os.Lstat(s.ramStateDir(q.Name)); !errors.Is(err, os.ErrNotExist) {
		return errors.New("HA live backup requires absent RAM state")
	}
	intent := haBackupIntent{HALiveBackup: b, Phase: "reserved", Started: time.Now().UTC()}
	req := StartRequest{Name: q.Name, InstanceID: q.InstanceID, HAResource: q.Set.ResourceID, HAGeneration: q.Generation}
	current, err := s.inspectHAOwner(ctx, req, false, &intent)
	if err != nil {
		return err
	}
	// Persist the runner's own binding, never caller-supplied local LV paths.
	intent.Binding = current
	probe := b.ManifestID == ""
	if err := s.recoverBackupIntent(dir, probe); err != nil || probe {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Only a confirmed parent on this owner may survive until comparison.
	ref := intent.guard.reference
	if intent.matchesParent(ref) && intent.Delta.fresh(time.Now()) {
		intent.ReferenceJob = ref.Backup.JobID
	} else if err := s.dropHAReference(ctx, dir, false); err != nil {
		return err
	}
	if err := atomicColdJSON(filepath.Join(dir, "backup-v1.json"), intent, 0600); err != nil {
		return err
	}
	err = use(ctx, &intent)
	if intent.Phase != "reserved" {
		return err // The capture owns all later phases, including cleanup.
	}
	return errors.Join(err, s.recoverBackupIntent(dir, false))
}
