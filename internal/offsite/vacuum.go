package offsite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"strings"
	"time"
)

type Report struct {
	DryRun  bool     `json:"dry_run"`
	Expired []string `json:"expired"`
	Indexes int      `json:"indexes"`
	Chunks  int      `json:"chunks"`
}

var indexPath = regexp.MustCompile(`^indexes/[0-9a-f-]{36}/` + diskPattern + `\.caibx$`)
var chunkPath = regexp.MustCompile(`^chunks/[0-9a-f]{4}/[0-9a-f]{64}$`)
var uploadScratch = regexp.MustCompile(`^` + regexp.QuoteMeta(tempPrefix) + `[A-Z2-7]{26}$`)

// Purge retires every generation of one VM, even after name reuse. Unlike
// retention, this explicit operation may remove the last recoverable copy.
func (s *Store) Purge(ctx context.Context, instanceID string, dryRun bool) (Report, error) {
	r := Report{DryRun: dryRun, Expired: []string{}}
	if !validGenerationID(instanceID) {
		return r, errors.New("invalid VM UUID")
	}
	err := s.locked(ctx, false, func() error {
		all, err := s.inventory(ctx)
		if err != nil {
			return err
		}
		live := map[string]bool{}
		for _, m := range all {
			if m.InstanceID == instanceID {
				r.Expired = append(r.Expired, m.ID)
				continue
			}
			if err := s.mark(ctx, m, live); err != nil {
				return err
			}
		}
		// A previous purge may have stopped after unpublishing the last
		// manifest. Finish collecting its objects even on an empty retry.
		return s.sweep(ctx, live, &r, nil, nil)
	})
	return r, err
}

// Mark every retained reference under the same lock as create and restore.
// Delete manifests first: interruption can leak objects but never leaves a
// visible generation pointing at data that this vacuum has removed.
func (s *Store) Vacuum(ctx context.Context, days int, dryRun bool, validate func(json.RawMessage) error) (Report, error) {
	r := Report{DryRun: dryRun, Expired: []string{}}
	if days < 7 || days > 365000 {
		return r, errors.New("keep-days must be between 7 and 365000")
	}
	err := s.locked(ctx, false, func() error {
		all, err := s.inventory(ctx)
		if err != nil {
			return err
		}
		cutoff := time.Now().UTC().AddDate(0, 0, -days)
		// On an initialized store even a v1-only series may already have a
		// policy, before the first scheduled upload. A legacy caller need not
		// have configured the store ID, so check the shared marker directly.
		initialized, err := s.Has(ctx, identityKey)
		if err != nil {
			return err
		}
		// A migration can leave untagged history under the original UUID.
		// Discover all managed series before considering even the first v1
		// manifest: publication order need not match creation time.
		managed := map[string]bool{}
		for _, m := range all {
			if m.SeriesID != "" || m.PolicyHash != "" {
				managed[m.Series()] = true
				managed[m.InstanceID] = true
			}
		}
		newest := map[string]manifest{}
		checked := map[string]bool{}
		live := map[string]bool{}
		for _, m := range all {
			if initialized || managed[m.Series()] {
				if err := s.mark(ctx, m, live); err != nil {
					return err
				}
				continue
			}
			if replacement, ok := newest[m.InstanceID]; !ok {
				if err := validate(m.VM); err != nil {
					return fmt.Errorf("invalid replacement %s: %w", m.ID, err)
				}
				newest[m.InstanceID] = m
			} else if m.CreatedAt.Before(cutoff) {
				// A present chunk may still be corrupt. Never retire the old
				// copy until its replacement has passed a full read under lock.
				if !checked[m.InstanceID] {
					if err := s.verifyDisks(ctx, replacement); err != nil {
						return fmt.Errorf("verify replacement %s: %w", replacement.ID, err)
					}
					checked[m.InstanceID] = true
				}
				r.Expired = append(r.Expired, m.ID)
				continue
			}
			if err := s.mark(ctx, m, live); err != nil {
				return err
			}
		}
		return s.sweep(ctx, live, &r, nil, nil)
	})
	return r, err
}

func (s *Store) sweepBatch(ctx context.Context, all []manifest, r *Report, recheck, beforeDelete func() error) error {
	expired := make(map[string]bool, len(r.Expired))
	for _, id := range r.Expired {
		expired[id] = true
	}
	live := map[string]bool{}
	for _, m := range all {
		if !expired[m.ID] {
			if err := s.mark(ctx, m, live); err != nil {
				return err
			}
		}
	}
	return s.sweep(ctx, live, r, recheck, beforeDelete)
}

func (s *Store) mark(ctx context.Context, m manifest, live map[string]bool) error {
	for key, d := range m.Disks {
		if len(d.Parts) > 0 {
			if err := d.validateParts(); err != nil {
				return err
			}
			for _, hash := range d.Parts {
				live[partKey(hash)] = true
			}
			continue
		}
		idx, err := s.index(ctx, m, key)
		if err != nil {
			return err
		}
		live[indexKey(m.ID, key)] = true
		for _, chunk := range idx.Chunks {
			live[s.chunkKey(chunk.ID)] = true
		}
	}
	return nil
}

// Local and SSH directories share the same filesystem durability barriers.
type fileStore interface {
	cleanUploads() error
	fenceManifests() error
	syncFiles() error
}

func (s *Store) syncFiles() error {
	if d, ok := s.objects.(fileStore); ok {
		return d.syncFiles()
	}
	return nil
}

func (d *directoryObjects) fenceManifests() error {
	err := d.syncDir("manifests")
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// Validate the entire retained set before deleting even the first manifest.
func (s *Store) sweep(ctx context.Context, live map[string]bool, r *Report, recheck, beforeDelete func() error) error {
	var remove []string
	for _, prefix := range []string{"indexes/", "chunks/", "parts/"} {
		keys, err := s.objects.List(ctx, prefix)
		if err != nil {
			return err
		}
		for _, k := range keys {
			if _, retained := live[k]; retained {
				// Keep membership even if a later page repeats this key.
				live[k] = false
				continue
			}
			base, ok := strings.CutSuffix(k, s.converters.StorageExtension())
			switch {
			case indexPath.MatchString(k):
				r.Indexes++
			case partPath.MatchString(k), ok && chunkPath.MatchString(base):
				r.Chunks++
			default:
				return fmt.Errorf("unexpected backup object %q", k)
			}
			remove = append(remove, k)
		}
	}
	for _, missing := range live {
		if missing {
			return errors.New("missing objects in retained backups; refusing vacuum")
		}
	}
	// The mark omitted every planned expiration. If any authorization has
	// changed, none of this sweep's deletion decisions are safe to reuse.
	if recheck != nil {
		if err := recheck(); err != nil {
			return err
		}
	}
	if r.DryRun {
		return nil
	}
	if d, ok := s.objects.(fileStore); ok {
		if err := d.cleanUploads(); err != nil {
			return err
		}
	}
	removeOne := func(key string) error {
		if beforeDelete != nil {
			if err := beforeDelete(); err != nil {
				return err
			}
		}
		return s.Delete(ctx, key)
	}
	for _, id := range r.Expired {
		if err := removeOne(manifestKey(id)); err != nil {
			return err
		}
	}
	// Fence even a previous interrupted prune. A first upload can fail
	// before the manifests directory has ever been created.
	if d, ok := s.objects.(fileStore); ok && len(remove) > 0 {
		if err := d.fenceManifests(); err != nil {
			return err
		}
	}
	for _, k := range remove {
		if err := removeOne(k); err != nil {
			return err
		}
	}
	// A failed directory sync can leave an unlink visible but not durable.
	// Even an empty retry must fence those earlier deletions before success.
	return s.syncFiles()
}

// An SSH session can issue clean after put while still holding the lock.
func (d *directoryObjects) cleanUploads() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.flushChunks(); err != nil {
		return err
	}
	entries, err := fs.ReadDir(d.root.FS(), ".")
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.Type().IsRegular() && uploadScratch.MatchString(e.Name()) {
			if err := d.root.Remove(e.Name()); err != nil {
				return err
			}
		}
	}
	return d.syncDir(".")
}
