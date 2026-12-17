package offsite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"regexp"
	"slices"
)

// HostArchive is valid only during WithHost. Keep the drill and the entire
// mark/sweep in one transaction with respect to uploads and other recoveries.
type HostArchive struct {
	s   *Store
	ctx context.Context
}

func (s *Store) WithHost(ctx context.Context, create bool, fn func(*HostArchive) error) error {
	return s.lockedKind(ctx, create, "host", func() error { return fn(&HostArchive{s, ctx}) })
}

const hostIDPattern = `[0-9]{8}T[0-9]{6}\.[0-9]{9}Z`

var hostID = regexp.MustCompile(`^` + hostIDPattern + `$`)

// Stream keys are ordinals, never paths from the snapshot or SSH client.
type HostGeneration struct {
	ID            string          `json:"id"`
	Metadata      json.RawMessage `json:"metadata"`
	Files         []disk          `json:"files"`
	UploadedBytes int64           `json:"-"`
}

func (a *HostArchive) Begin(id string) (*HostGeneration, error) {
	if !hostID.MatchString(id) {
		return nil, errors.New("invalid host generation ID")
	}
	exists, err := a.s.Has(a.ctx, manifestKey(id))
	if err != nil {
		return nil, err
	}
	if exists {
		return nil, errors.New("host generation already exists")
	}
	return &HostGeneration{ID: id}, nil
}

func (a *HostArchive) Save(g *HostGeneration, size int64, stream Stream) error {
	remaining := maxHostManifest / partEntryBytes
	for _, file := range g.Files {
		remaining -= len(file.Parts)
	}
	d, n, err := a.s.saveStream(a.ctx, size, remaining, stream)
	if err != nil {
		return err
	}
	g.Files = append(g.Files, d)
	g.UploadedBytes += n
	return nil
}

func (a *HostArchive) Extract(g *HostGeneration, i int, w io.Writer) error {
	if i < 0 || i >= len(g.Files) {
		return errors.New("missing host file")
	}
	return a.s.extractStream(a.ctx, g.Files[i], w)
}

const maxHostManifest = 64 << 20

func (a *HostArchive) Publish(g *HostGeneration) error {
	if err := a.s.syncFiles(); err != nil {
		return err
	}
	for i := range g.Files {
		if err := a.Extract(g, i, io.Discard); err != nil {
			return err
		}
	}
	if err := a.s.publish(a.ctx, g.ID, maxHostManifest, g); err != nil {
		return err
	}
	saved, err := a.Read(g.ID)
	if err != nil {
		return err
	}
	if !slices.Equal(saved.Metadata, g.Metadata) || !reflect.DeepEqual(saved.Files, g.Files) {
		return errors.New("stored host manifest mismatch")
	}
	return nil
}

func (a *HostArchive) Read(id string) (*HostGeneration, error) {
	if !hostID.MatchString(id) {
		return nil, errors.New("invalid host generation ID")
	}
	var g HostGeneration
	if err := a.s.readManifest(a.ctx, id, maxHostManifest, &g); err != nil {
		return nil, err
	}
	if g.ID != id {
		return nil, errors.New("host generation ID mismatch")
	}
	for _, d := range g.Files {
		if err := d.validateParts(); err != nil {
			return nil, err
		}
	}
	return &g, nil
}

func (a *HostArchive) IDs() ([]string, error) {
	return a.s.manifestIDs(a.ctx, hostID.MatchString)
}

// Remove expired manifests before deleting anything they reference. Leaked
// stream parts from an interrupted upload are collected here too.
// Metadata is opaque here; the caller must validate it against the precise
// file inventory we mark, while still holding the archive lock.
func (a *HostArchive) Prune(expected []string, expired map[string]bool, validate func(*HostGeneration) error) error {
	if validate == nil {
		return errors.New("host inventory validation required")
	}
	ids, err := a.IDs()
	if err != nil {
		return err
	}
	// A missing retained manifest would make its parts look orphaned.
	if !slices.Equal(ids, expected) {
		return errors.New("host inventory changed during maintenance")
	}
	live := map[string]bool{}
	var r Report
	for _, id := range ids {
		g, err := a.Read(id)
		if err != nil {
			return err
		}
		if err := validate(g); err != nil {
			return fmt.Errorf("host generation %s: %w", id, err)
		}
		if expired[id] {
			r.Expired = append(r.Expired, id)
			continue
		}
		for _, d := range g.Files {
			for _, hash := range d.Parts {
				live[partKey(hash)] = true
			}
		}
	}
	if len(live) == 0 && len(ids) != 0 {
		return errors.New("refusing to remove all host backups")
	}
	// Remove children before their parents even if deletion is interrupted.
	slices.Reverse(r.Expired)
	return a.s.sweep(a.ctx, live, &r, "parts/")
}
