// Package hostbackup replicates complete srv snapshot bundles. The vault stores
// opaque streams; only a trusted recovery host runs privileged btrfs receive.
package hostbackup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"time"

	"github.com/google/uuid"

	"srv/internal/storage"
	"srv/internal/transfer"
)

const layout = "20060102T150405.000000000Z"
const maxManifest = 16 << 20

type Component struct {
	Source       string `json:"source"`
	Path         string `json:"path"`
	SourceUUID   string `json:"source_uuid"`
	SnapshotUUID string `json:"snapshot_uuid"`
}

type Manifest struct {
	Version    int         `json:"version"`
	ID         string      `json:"id"`
	CreatedAt  time.Time   `json:"created_at"`
	Components []Component `json:"components"`
	Jailer     string      `json:"jailer,omitempty"`
}

type generation struct {
	Manifest
	Parent        string   `json:"parent,omitempty"`
	ParentReceipt string   `json:"parent_receipt,omitempty"`
	Depth         int      `json:"depth"`
	Dump          bool     `json:"dump,omitempty"`
	Hashes        []string `json:"sha256,omitempty"`
}

var diskSource = regexp.MustCompile(`^((instances/[^/]+|templates/[^/]+/[^/]+|image-bases/[0-9a-f]{64})/disk|backups/[^/]+/[^/]+/(disk|volumes))$`)
var digest = regexp.MustCompile(`^[0-9a-f]{64}$`)

func validID(id string) bool {
	t, err := time.Parse(layout, id)
	return err == nil && t.Format(layout) == id
}

func (m Manifest) validate() error {
	if m.Version != 1 || !validID(m.ID) || m.CreatedAt.UTC().Format(layout) != m.ID || len(m.Components) == 0 {
		return errors.New("invalid snapshot manifest")
	}
	seen := map[string]bool{}
	for i, c := range m.Components {
		if i == 0 {
			if c.Source != "." || c.Path != "root" {
				return errors.New("missing root component")
			}
		} else if c.Path != fmt.Sprintf("disk-%06d", i-1) || !diskSource.MatchString(c.Source) || !filepath.IsLocal(c.Source) || filepath.Clean(c.Source) != c.Source {
			return fmt.Errorf("invalid disk %q", c.Source)
		}
		if seen[c.Source] {
			return errors.New("duplicate source")
		}
		seen[c.Source] = true
		for _, v := range []string{c.SourceUUID, c.SnapshotUUID} {
			u, err := uuid.Parse(v)
			if err != nil || u == uuid.Nil || u.String() != v || seen[v] {
				return fmt.Errorf("invalid or duplicate UUID %q", v)
			}
			seen[v] = true
		}
	}
	return nil
}

func (g generation) files() []string {
	var names []string
	if g.Dump {
		names = append(names, "database.dump")
	}
	for _, c := range g.Components {
		names = append(names, c.Path+".send")
	}
	return names
}

func (g generation) receipt() string {
	b, _ := json.Marshal(g)
	return fmt.Sprintf("%x", sha256.Sum256(b))
}

func (g generation) checkParent(p generation) error {
	if g.Parent == "" {
		if g.Depth != 0 || g.ParentReceipt != "" {
			return errors.New("invalid full backup")
		}
	} else if !validID(g.Parent) || g.Parent >= g.ID || p.ID != g.Parent || g.ParentReceipt != p.receipt() || g.Depth != p.Depth+1 || g.Depth <= 0 || g.Components[0].SourceUUID != p.Components[0].SourceUUID {
		return fmt.Errorf("missing or mismatched parent %q for %s", g.Parent, g.ID)
	}
	return nil
}

func readJSON(path string, v any) error {
	if err := storage.ValidatePath(path); err != nil {
		return err
	}
	st, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() || st.Size() > maxManifest {
		return fmt.Errorf("invalid metadata: %s", path)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

func (a archive) load(id string) (generation, error) {
	var g generation
	if !validID(id) {
		return g, errors.New("invalid backup ID")
	}
	if a.store != nil {
		saved, err := a.store.Read(id)
		if err != nil {
			return g, err
		}
		return decodeGeneration(saved)
	}
	if err := readJSON(filepath.Join(a.dir, id, "backup.json"), &g); err != nil {
		return g, err
	}
	return g, g.validateInventory(id)
}

func (g generation) validateInventory(id string) error {
	if err := g.validate(); err != nil {
		return err
	}
	if g.ID != id || len(g.Hashes) != len(g.files()) {
		return errors.New("invalid archive inventory")
	}
	for _, h := range g.Hashes {
		if !digest.MatchString(h) {
			return errors.New("invalid digest")
		}
	}
	return nil
}

func (a archive) chainFor(id, receipt string) ([]generation, error) {
	var chain []generation
	for id != "" {
		g, err := a.load(id)
		if err != nil {
			return nil, err
		}
		if g.receipt() != receipt || g.Parent >= id {
			return nil, fmt.Errorf("bad receipt or parent for %s", id)
		}
		chain = append(chain, g)
		id, receipt = g.Parent, g.ParentReceipt
	}
	if len(chain) == 0 {
		return nil, errors.New("empty chain")
	}
	slices.Reverse(chain)
	var prev generation
	for _, g := range chain {
		if err := g.checkParent(prev); err != nil {
			return nil, err
		}
		prev = g
	}
	return chain, nil
}

func checkFiles(dir string, g generation) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	if len(entries) != len(g.Hashes)+1 {
		return fmt.Errorf("unexpected file inventory in %s", dir)
	}
	for _, name := range g.files() {
		path := filepath.Join(dir, name)
		st, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if !st.Mode().IsRegular() || st.Size() == 0 {
			return fmt.Errorf("invalid file %s", path)
		}
	}
	return nil
}

func verify(ctx context.Context, dir string, g generation) error {
	if err := checkFiles(dir, g); err != nil {
		return err
	}
	for i, name := range g.files() {
		if err := ctx.Err(); err != nil {
			return err
		}
		path := filepath.Join(dir, name)
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		h := sha256.New()
		_, err = io.Copy(h, transfer.Reader(ctx, f, transfer.Read, ""))
		f.Close()
		if err != nil {
			return err
		}
		if hex.EncodeToString(h.Sum(nil)) != g.Hashes[i] {
			return fmt.Errorf("checksum mismatch: %s", path)
		}
	}
	return nil
}
