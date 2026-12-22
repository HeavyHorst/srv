package vmrunner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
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
	if !canonicalColdUUID(binding.InstanceID) || !canonicalColdUUID(binding.ResourceID) || !canonicalColdUUID(binding.RequestID) {
		return errors.New("invalid HA start fence identity")
	}
	unlock, err := s.lockNameContext(ctx, binding.Name)
	if err != nil {
		return err
	}
	defer unlock()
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
	if !bytes.Equal(got, want) {
		return errors.New("invalid or conflicting HA start fence")
	}
	// The previous attempt may have failed after rename but before fsync.
	return syncDirectory(filepath.Dir(path))
}
