package offsite

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
)

// OpenPublicationStore resolves manual destinations too. Never guess between
// two aliases: one may point at a stale copy of the same store.
func OpenPublicationStore(path, id string) (*Store, error) {
	var stores map[string]*Config
	if err := privateJSON(path, &stores); err != nil {
		return nil, err
	}
	var match *Config
	for _, cfg := range stores {
		if cfg != nil && cfg.StoreID == id {
			if match != nil {
				return nil, errors.New("ambiguous HA backup store")
			}
			match = cfg
		}
	}
	if match == nil || !validGenerationID(id) {
		return nil, errors.New("unknown HA backup store")
	}
	return Open(*match)
}

// ResolvePublication reports a durable exact match (true) or confirmed
// absence (false). Any error leaves the publication unresolved.
func (s *Store) ResolvePublication(ctx context.Context, storeID string, want Info, digest string) (bool, error) {
	if storeID == "" || storeID != s.storeID || !validGenerationID(want.ID) || !validGenerationID(want.SeriesID) || !digestPattern.MatchString(digest) {
		return false, errors.New("invalid backup publication identity")
	}
	found := false
	err := s.locked(ctx, false, func() error {
		data, err := s.Get(ctx, manifestKey(want.ID), maxVMManifest)
		if errors.Is(err, fs.ErrNotExist) {
			return s.syncFiles()
		}
		if err != nil {
			return err
		}
		if fmt.Sprintf("%x", sha256.Sum256(data)) != digest {
			return errors.New("HA backup manifest digest mismatch")
		}
		m, err := s.parseManifest(want.ID, data)
		if err != nil || m.Info != want {
			return errors.New("HA backup manifest identity mismatch")
		}
		if err := s.checkPresence(ctx, m); err != nil {
			return err
		}
		found = true
		return s.syncFiles()
	})
	return found && err == nil, err
}
