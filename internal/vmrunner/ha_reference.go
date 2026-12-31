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
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"
	"srv/internal/storage"
)

const haReferenceFile = "backup-reference-v1.json"
const haReferenceEndpoint = "/vm/ha-backup-confirm-v1"

// One slot per resource, not per store. A candidate without index hashes
// proves ownership for cleanup only. Neither state proves resync continuity.
type haReference struct {
	Backup      haBackupIntent
	Disks       []backupRef
	IndexHashes []string `json:",omitempty"`
	Removing    bool     `json:",omitempty"`
}

func validHAIndexes(hashes []string, count int) bool {
	if len(hashes) != count || count == 0 {
		return false
	}
	for _, hash := range hashes {
		if _, err := hex.DecodeString(hash); err != nil || len(hash) != 64 || strings.ToLower(hash) != hash {
			return false
		}
	}
	return true
}

func (s *Server) readHAReference(dir string, r haRecord) (*haReference, error) {
	data, err := readBackupFile(filepath.Join(dir, haReferenceFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var ref haReference
	if err := json.Unmarshal(data, &ref); err != nil {
		return nil, err
	}
	canonical, err := json.Marshal(ref)
	b := &ref.Backup
	if err != nil || !bytes.Equal(data, canonical) || b.Phase != "cleanup_pending" || b.Cleared || b.Binding.PreCopy != nil ||
		r.Step != "owned" || r.Pending != "" || r.BootID != b.Owner.BootID || !reflect.DeepEqual(r.Request, b.Binding) ||
		len(ref.Disks) == 0 || len(ref.Disks) != len(r.LVs) || len(b.Origins) != len(ref.Disks) ||
		ref.IndexHashes != nil && !validHAIndexes(ref.IndexHashes, len(ref.Disks)) {
		return nil, errors.New("invalid HA reference receipt")
	}
	if err := s.validateBackup(dir, b); err != nil {
		return nil, err
	}
	for i, id := range ref.Disks {
		o := b.Origins[i]
		if o.SnapshotUUID == "" || o.UUID != r.LVs[i].UUID || id.Size != r.LVs[i].Size || id.Generation != b.ManifestID ||
			id.Token != strings.TrimPrefix(o.Snapshot, "srv-") || id.Identity != "dm/uuid:LVM-"+o.VG+strings.ReplaceAll(o.SnapshotUUID, "-", "") ||
			id.ThinID <= 0 || id.PoolUUID == "" || id.PoolUUID != ref.Disks[0].PoolUUID {
			return nil, errors.New("invalid HA reference disk")
		}
	}
	return &ref, nil
}

func (b *haBackupIntent) retainHAReference(ctx context.Context, claims blockClaims) error {
	path := filepath.Join(b.guard.dir, haReferenceFile)
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		return errors.New("HA reference slot occupied")
	}
	ref := haReference{Backup: *b}
	for _, d := range b.disks {
		if err := claims.available(d.origin); err != nil {
			return err
		}
		id, err := d.origin.thinIdentity(ctx, b.disks[0].pool, b.ManifestID, true)
		_, status, statErr := d.status(ctx)
		if err != nil || statErr != nil || status.identity != id.Identity || status.attr[5] != '-' {
			return errors.Join(err, statErr, errors.New("unsafe HA reference candidate"))
		}
		snap := d.origin.snapshotLV()
		snap.Identity = id.Identity
		if err := claims.available(snap); err != nil {
			return err
		}
		ref.Disks = append(ref.Disks, id)
	}
	for _, d := range b.disks {
		if _, err := blockCommand(ctx, "lvchange", "-an", d.origin.snapshotLV().lv()); err != nil {
			return err
		}
	}
	if err := ref.check(ctx, b.disks, claims, ""); err != nil {
		return err
	}
	return atomicColdJSON(path, ref, 0600)
}

// Called under the registry lock. Only deletion tolerates a partially
// removed set, and only after proving the missing devices have no mappings.
func (ref *haReference) check(ctx context.Context, disks []haCaptureDisk, claims blockClaims, removalPath string) error {
	if ref.Removing && removalPath == "" {
		return errors.New("HA reference removal pending")
	}
	pool, err := disks[0].origin.readBackupPool(ctx)
	if err != nil || pool.uuid != ref.Disks[0].PoolUUID {
		return errors.Join(err, errors.New("HA reference pool changed"))
	}
	if removalPath != "" {
		if err := pool.checkHAMetadata(ctx, disks[0].registry); err != nil {
			return err
		}
	}
	disks[0].pool = pool
	return ref.Backup.inspectSnapshots(ctx, disks, claims, ref, removalPath)
}

func (pool thinPool) checkHAMetadata(ctx context.Context, registry string) error {
	if err := pool.recoverReservation(ctx, registry); err != nil {
		return err
	}
	hold, err := pool.reservation(ctx)
	if err != nil || hold.Root != "-" {
		return errors.Join(err, errors.New("HA reference metadata still held"))
	}
	return nil
}

func (s *Server) checkHAReference(ctx context.Context, dir string, r haRecord) error {
	ref, err := s.readHAReference(dir, r)
	if err != nil || ref == nil {
		return err
	}
	return s.haRecoveryRegistry.withLock(ctx, unix.LOCK_SH, true, func(ctx context.Context, p blockPolicy, claims blockClaims) error {
		disks, err := ref.Backup.bindReplicas(s.haRecoveryRegistry.dir, p, claims, s.config.HA.Data[r.Request.Set.Source].Pool, r.LVs)
		if err != nil {
			return err
		}
		return ref.check(ctx, disks, claims, "")
	})
}

// All mutations hold the resource lock before the registry lock. No store
// access is needed to discard a reference, even after a host reboot.
func (s *Server) dropHAReference(ctx context.Context, dir string, pressureOnly bool) error {
	path := filepath.Join(dir, haReferenceFile)
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	r, err := readHARecord(dir)
	if err != nil {
		return err
	}
	ref, err := s.readHAReference(dir, r)
	if err != nil || ref == nil {
		return err
	}
	if _, err := os.Lstat(filepath.Join(dir, "backup-v1.json")); !errors.Is(err, os.ErrNotExist) {
		return errors.New("active HA capture blocks reference removal")
	}
	return s.haRecoveryRegistry.withLock(ctx, unix.LOCK_EX, true, func(ctx context.Context, p blockPolicy, claims blockClaims) error {
		disks, err := ref.Backup.bindReplicas(s.haRecoveryRegistry.dir, p, claims, s.config.HA.Data[r.Request.Set.Source].Pool, r.LVs)
		if err != nil {
			return err
		}
		c := disks[0].origin
		if err := checkHAPoolFence(s.haRecoveryRegistry.dir, c.Target); err != nil {
			return err
		}
		if pressureOnly && !ref.Removing && p.trackBackup(c.Target) {
			pool, err := c.readBackupPool(ctx)
			if err != nil || !pool.pressure {
				return err
			}
		}
		return ref.drop(ctx, dir, disks, claims)
	})
}

func (ref *haReference) drop(ctx context.Context, dir string, disks []haCaptureDisk, claims blockClaims) error {
	path := filepath.Join(dir, haReferenceFile)
	if err := ref.check(ctx, disks, claims, path); err != nil {
		return err
	}
	if err := os.Remove(path); err != nil {
		return err
	}
	return syncDirectory(dir)
}

// Only the current boot's owner participates in automatic reclamation.
// The displaced host must first be isolated by the rejoin protocol.
func (s *Server) reapHAReferences(ctx context.Context) {
	node, err := s.haNode()
	if err != nil || node == 2 || s.haMaintenance {
		return
	}
	boot, err := hostBootID()
	if err != nil {
		return
	}
	entries, err := os.ReadDir(s.haRoot())
	if err != nil {
		return
	}
	for _, entry := range entries {
		dir := filepath.Join(s.haRoot(), entry.Name())
		if !canonicalColdUUID(entry.Name()) || !entry.IsDir() {
			continue
		}
		if _, err := os.Lstat(filepath.Join(dir, haReferenceFile)); err != nil {
			continue
		}
		lock, err := storage.OpenNoSymlinks(dir, unix.O_RDONLY|unix.O_DIRECTORY)
		if err != nil {
			continue
		}
		if unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB) == nil {
			if r, err := readHARecord(dir); err == nil && r.BootID == boot && r.Request.Set.Source == node {
				limited, cancel := context.WithTimeout(storage.WithInheritedLock(ctx, lock), 30*time.Second)
				if err := s.dropHAReference(limited, dir, true); err != nil {
					s.log.Warn("cannot reclaim HA reference", "resource", entry.Name(), "err", err)
				}
				cancel()
			}
		}
		lock.Close()
	}
}

type haReferenceConfirmation struct {
	Backup      HALiveBackup
	IndexHashes []string
}

func (c *Client) ConfirmHAReference(ctx context.Context, b HALiveBackup, hashes []string) error {
	return c.post(ctx, haReferenceEndpoint, haReferenceConfirmation{b, hashes}, nil)
}

func (s *Server) handleHAReference(w http.ResponseWriter, r *http.Request) {
	var q haReferenceConfirmation
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	d.DisallowUnknownFields()
	if d.Decode(&q) != nil || d.Decode(new(any)) != io.EOF || !q.Backup.valid() || q.Backup.ManifestID == "" || !validHAIndexes(q.IndexHashes, len(q.Backup.Binding.Disks)) {
		respondError(w, 400, errors.New("invalid HA reference confirmation"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), time.Minute)
	defer cancel()
	if err := s.confirmHAReference(ctx, q); err != nil {
		respondError(w, 409, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) confirmHAReference(ctx context.Context, q haReferenceConfirmation) error {
	dir := filepath.Join(s.haRoot(), q.Backup.Binding.Set.ResourceID)
	lock, err := lockHADir(ctx, dir)
	if err != nil {
		return err
	}
	defer lock.Close()
	ctx = storage.WithInheritedLock(ctx, lock)
	r, err := readHARecord(dir)
	if err != nil {
		return err
	}
	ref, err := s.readHAReference(dir, r)
	if err != nil || ref == nil {
		return err // Thick, disabled tracking or an already discarded slot.
	}
	b := q.Backup
	b.Delta, b.RetainReference = nil, false
	if b.Binding.Name != r.Request.Name || b.Binding.InstanceID != r.Request.InstanceID || b.Binding.Generation != r.Request.Generation || matchBackupDisks(r.Request, b.Binding) != nil {
		return errors.New("HA confirmation binding changed")
	}
	b.Binding = r.Request // The capture also substituted the runner's local paths.
	if !reflect.DeepEqual(b, ref.Backup.HALiveBackup) || ref.IndexHashes != nil && !slices.Equal(ref.IndexHashes, q.IndexHashes) {
		return errors.New("HA confirmation does not match candidate")
	}
	ctx, unlock, err := s.lockNameInherited(ctx, b.Binding.Name)
	if err != nil {
		return err
	}
	defer unlock()
	req := StartRequest{Name: b.Binding.Name, InstanceID: b.Binding.InstanceID, HAResource: b.Binding.Set.ResourceID, HAGeneration: b.Binding.Generation}
	if _, err := s.inspectHAOwner(ctx, req, false, &haBackupIntent{HALiveBackup: b}); err != nil {
		return err
	}
	ref.IndexHashes = q.IndexHashes
	return atomicColdJSON(filepath.Join(dir, haReferenceFile), ref, 0600)
}
