package hostbackup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"

	"srv/internal/storage"
)

type retention struct{ daily, weekly, monthly int }

// ReadDir returns IDs in chronological order. Check every link before
// deciding what can be removed, including chains outside the retention window.
func inventory(dir string) ([]generation, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var all []generation
	seen := map[string]generation{}
	for _, e := range entries {
		if !validID(e.Name()) {
			continue
		}
		g, err := load(dir, e.Name())
		if err != nil {
			return nil, err
		}
		if err := g.checkParent(seen[g.Parent]); err != nil {
			return nil, err
		}
		if err := checkFiles(filepath.Join(dir, g.ID), g); err != nil {
			return nil, err
		}
		seen[g.ID] = g
		all = append(all, g)
	}
	return all, nil
}

func (r retention) expired(all []generation) ([]generation, error) {
	if r.daily < 0 || r.weekly < 0 || r.monthly < 0 || r == (retention{}) {
		return nil, errors.New("retention requires nonnegative counts and at least one restore point")
	}
	limits := [3]int{r.daily, r.weekly, r.monthly}
	var last [3]string
	keep := map[string]bool{}
	var drop []generation
	for _, g := range slices.Backward(all) {
		t := g.CreatedAt.UTC()
		y, w := t.ISOWeek()
		for i, key := range []string{t.Format("2006-01-02"), fmt.Sprintf("%d-%d", y, w), t.Format("2006-01")} {
			if limits[i] > 0 && last[i] != key {
				keep[g.ID] = true
				last[i] = key
				limits[i]--
			}
		}
		if keep[g.ID] {
			keep[g.Parent] = true
		} else {
			drop = append(drop, g)
		}
	}
	return drop, nil
}

func recoverBackup(ctx context.Context, dir, id, receipt string, target restoreTarget) error {
	chain, err := chainFor(dir, id, receipt)
	if err != nil {
		return err
	}
	for _, g := range chain {
		if err := verify(ctx, filepath.Join(dir, g.ID), g); err != nil {
			return err
		}
	}
	if target.path == "" {
		return nil
	}
	return restore(ctx, dir, chain, target)
}

func maintain(ctx context.Context, dir, scratch string, r retention, apply bool, out io.Writer) error {
	all, err := inventory(dir)
	if err != nil {
		return err
	}
	if len(all) == 0 {
		return errors.New("no backups to test")
	}
	drop, err := r.expired(all)
	if err != nil {
		return err
	}
	for _, g := range drop {
		fmt.Fprintln(out, "expired", g.ID)
	}
	if !apply {
		return nil
	}
	newest := all[len(all)-1]
	if err := recoverBackup(ctx, dir, newest.ID, newest.receipt(), restoreTarget{path: scratch, drill: true}); err != nil {
		return fmt.Errorf("restore test failed; skipping retention: %w", err)
	}
	fmt.Fprintln(out, "restore-tested", newest.ID, newest.receipt())
	// Only remove known files from complete generations. Rename first so
	// interruption never leaves a partially deleted published generation.
	for _, g := range drop {
		if err := ctx.Err(); err != nil {
			return err
		}
		path := filepath.Join(dir, g.ID)
		trash := filepath.Join(dir, ".expired-"+g.ID)
		if err := os.Rename(path, trash); err != nil {
			return err
		}
		if err := storage.SyncPath(dir); err != nil {
			return err
		}
		for _, name := range append(g.files(), "backup.json") {
			if err := os.Remove(filepath.Join(trash, name)); err != nil {
				return err
			}
		}
		if err := os.Remove(trash); err != nil {
			return err
		}
		fmt.Fprintln(out, "removed", g.ID)
	}
	return storage.SyncPath(dir)
}
