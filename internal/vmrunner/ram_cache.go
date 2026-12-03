package vmrunner

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"time"

	"srv/internal/orbguest"
)

type ramCacheEntry struct {
	name  string
	state ramState
	bytes int64
}

// Unreadable or vanishing entries are skipped: other names change unlocked.
func (s *Server) ramCacheEntries() ([]ramCacheEntry, error) {
	dirs, err := os.ReadDir(s.config.InstancesDir)
	if err != nil {
		return nil, err
	}
	var entries []ramCacheEntry
	for _, dir := range dirs {
		state, err := s.readRAMState(dir.Name())
		if err != nil || state == nil || !state.Cache {
			continue
		}
		entry := ramCacheEntry{name: dir.Name(), state: *state}
		for _, file := range []string{"memory", "vmstate"} {
			if info, err := os.Lstat(filepath.Join(s.ramStateDir(dir.Name()), file)); err == nil {
				entry.bytes += info.Size()
			}
		}
		entries = append(entries, entry)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].state.SavedAt.Before(entries[j].state.SavedAt) })
	return entries, nil
}

// Called with ramCacheMu and the lock of name held. Makes room for one more
// image by dropping the least recently saved ones. A busy name is skipped,
// never waited for: its holder may be waiting for ramCacheMu. dir is where the
// image will be written.
func (s *Server) admitRAMCache(ctx context.Context, need int64, dir string) error {
	entries, err := s.ramCacheEntries()
	if err != nil {
		return err
	}
	used := int64(0)
	for _, entry := range entries {
		used += entry.bytes
	}
	// Refuse before evicting when even the evictions could not make the image
	// fit on disk.
	free, err := s.diskFree(dir)
	if err != nil {
		return err
	}
	kept := used
	for _, entry := range entries {
		if kept+need <= s.config.RAMCacheBytes {
			break
		}
		kept -= entry.bytes
		free += entry.bytes
	}
	if need+ramStateHeadroom > free {
		return errInsufficientRAMStateDisk
	}
	for _, entry := range entries {
		if used+need <= s.config.RAMCacheBytes {
			return nil
		}
		evicted, err := s.evictRAMCache(ctx, entry)
		if err != nil {
			return err
		}
		if evicted {
			used -= entry.bytes
			s.log.Info("evicted cached RAM; the VM will boot from disk", "name", entry.name, "saved_at", entry.state.SavedAt, "bytes", entry.bytes)
		}
	}
	if used+need > s.config.RAMCacheBytes {
		return errors.New("RAM cache is full and no older entry can be evicted")
	}
	return nil
}

func (s *Server) evictRAMCache(ctx context.Context, entry ramCacheEntry) (bool, error) {
	lockCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	unlock, err := s.lockNameContext(lockCtx, entry.name)
	if err != nil {
		return false, nil
	}
	defer unlock()
	state, err := s.readRAMState(entry.name)
	if err != nil || state == nil || *state != entry.state {
		return false, nil
	}
	return true, s.discardRAMState(entry.name)
}

// Turns a failed cache save back into an ordinary stop of a running guest.
// Every step is safe to repeat, and a paused guest already has frozen disks.
func (s *Server) abandonRAMCache(r *startReceipt) error {
	jail, err := resolveJailerRuntimePaths(s.config.JailerBaseDir, s.config.FirecrackerBinary, r.Name)
	if err != nil {
		return err
	}
	if err := os.RemoveAll(filepath.Join(jail.RootDir, "ram-save")); err != nil {
		return err
	}
	if state, _ := s.readRAMState(r.Name); state != nil && state.Attempt == r.StartResultRequest {
		if err := s.discardRAMState(r.Name); err != nil {
			return err
		}
	}
	r.SaveState, r.RAMCache = false, false
	if err := s.writeReceipt(*r); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	dir := filepath.Join(s.config.InstancesDir, r.Name)
	_ = s.doFirecrackerAPIRequest(ctx, filepath.Join(dir, "firecracker.sock"), http.MethodPatch, "/vm", map[string]string{"state": "Resumed"}, http.StatusNoContent, nil)
	_ = orbguest.Ping(ctx, filepath.Join(dir, "orb.vsock"))
	return nil
}
