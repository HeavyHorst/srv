package vmrunner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
)

type haStartFence struct {
	Name       string `json:"name"`
	InstanceID string `json:"instance_id"`
	ResourceID string `json:"resource_id"`
	RequestID  string `json:"request_id"`
}

func (s *Server) haFencePath(name string) string {
	// Only start receipts use the .json suffix in this directory.
	return filepath.Join(s.receiptDir(name), "ha-start-fence-v1")
}

// Provisioning must wait for success before making any external changes.
// A retry can confirm the exact binding, never replace or expire it.
func (s *Server) installHAStartFence(ctx context.Context, binding haStartFence) error {
	return s.bindHAFence(ctx, binding, nil)
}

func (s *Server) bindHAFence(ctx context.Context, binding haStartFence, standby *haRecord) error {
	if !canonicalColdUUID(binding.InstanceID) || !canonicalColdUUID(binding.ResourceID) || !canonicalColdUUID(binding.RequestID) {
		return errors.New("invalid HA start fence identity")
	}
	unlock, err := s.lockNameContext(ctx, binding.Name)
	if err != nil {
		return err
	}
	defer unlock()
	if err := s.checkPreCopyFence(binding.Name); err != nil {
		return err
	}
	if err := s.storageIdleLocked(binding.Name); err != nil {
		return err
	}
	path := s.haFencePath(binding.Name)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return atomicColdJSON(path, binding, 0600)
	}
	if err != nil {
		return err
	}
	want, err := json.Marshal(binding)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() != int64(len(want)) {
		return errors.New("invalid or conflicting HA start fence")
	}
	got, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if standby != nil {
		// Only a new standby can inherit a fence. A reservation replay
		// needs its own journal; a fence alone cannot prove its history.
		var prev haStartFence
		if json.Unmarshal(got, &prev) != nil || !canonicalColdUUID(prev.ResourceID) || prev.Name != binding.Name || prev.InstanceID != binding.InstanceID || prev.ResourceID == binding.ResourceID || prev.RequestID == binding.RequestID {
			return errors.New("conflicting HA standby fence")
		}
		old, err := readHARecord(filepath.Join(s.haRoot(), prev.ResourceID))
		q := standby.Request
		if err != nil || old.Step != "purged" || old.Pending != "" || !old.RetainedLocal || old.Request.Action != "purge" || old.Request.fence() != prev ||
			old.Request.Set.Topology != q.Set.Topology || old.Request.Set.Source != q.Set.Source || !slices.Equal(old.Request.Disks, q.Disks) {
			return errors.New("HA standby does not match purged local disks")
		}
		standby.RetainedLocal = true
		return atomicColdJSON(path, binding, 0600)
	}
	if !bytes.Equal(got, want) {
		return errors.New("invalid or conflicting HA start fence")
	}
	// The previous attempt may have failed after rename but before fsync.
	return syncDirectory(filepath.Dir(path))
}
