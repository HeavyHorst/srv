package hostbackup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"

	"srv/internal/offsite"
	"srv/internal/storage"
)

type retention struct{ daily, weekly, monthly int }

// ReadDir returns IDs in chronological order. Check every link before
// deciding what can be removed, including chains outside the retention window.
func (a archive) inventory() ([]generation, error) {
	var ids []string
	if a.store != nil {
		var err error
		ids, err = a.store.IDs()
		if err != nil {
			return nil, err
		}
	} else {
		entries, err := os.ReadDir(a.dir)
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			if validID(e.Name()) {
				ids = append(ids, e.Name())
			}
		}
	}
	var all []generation
	seen := map[string]generation{}
	for _, id := range ids {
		g, err := a.load(id)
		if err != nil {
			return nil, err
		}
		if err := g.checkParent(seen[g.Parent]); err != nil {
			return nil, err
		}
		if a.store == nil {
			if err := checkFiles(filepath.Join(a.dir, g.ID), g); err != nil {
				return nil, err
			}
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

func (a archive) recoverBackup(ctx context.Context, id, receipt string, target restoreTarget) (retErr error) {
	chain, err := a.chainFor(id, receipt)
	if err != nil {
		return err
	}
	dir := a.dir
	if a.store != nil && target.path != "" {
		parent := target.path
		if !target.drill && target.vm == "" {
			parent = filepath.Dir(parent)
		}
		if err := storage.ValidatePath(parent); err != nil {
			return err
		}
		if err := storage.RequireBtrfs(parent); err != nil {
			return err
		}
		dir, err = os.MkdirTemp(parent, ".srv-streams-")
		if err != nil {
			return err
		}
		defer func() { retErr = errors.Join(retErr, os.RemoveAll(dir)) }()
	}
	for _, g := range chain {
		if a.store != nil {
			err = a.extract(ctx, g, dir)
		} else {
			err = verify(ctx, filepath.Join(dir, g.ID), g)
		}
		if err != nil {
			return err
		}
	}
	if target.path == "" {
		return nil
	}
	return restore(ctx, dir, chain, target)
}

func (a archive) maintain(ctx context.Context, scratch string, r retention, apply bool, out io.Writer) error {
	all, err := a.inventory()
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
	if err := a.recoverBackup(ctx, newest.ID, newest.receipt(), restoreTarget{path: scratch, drill: true}); err != nil {
		return fmt.Errorf("restore test failed; skipping retention: %w", err)
	}
	fmt.Fprintln(out, "restore-tested", newest.ID, newest.receipt())
	if a.store != nil {
		if err := a.prune(all, drop); err != nil {
			return err
		}
		for _, g := range drop {
			fmt.Fprintln(out, "removed", g.ID)
		}
		return nil
	}
	dir := a.dir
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

func (a archive) prune(all, drop []generation) error {
	ids := make([]string, len(all))
	receipts := make(map[string]string, len(all))
	for i, g := range all {
		ids[i] = g.ID
		receipts[g.ID] = g.receipt()
	}
	expired := make(map[string]bool, len(drop))
	for _, g := range drop {
		expired[g.ID] = true
	}
	return a.store.Prune(ids, expired, func(saved *offsite.HostGeneration) error {
		g, err := decodeGeneration(saved)
		if err != nil {
			return err
		}
		if receipts[g.ID] != g.receipt() || (g.Parent != "" && !expired[g.ID] && expired[g.Parent]) {
			return errors.New("host inventory changed during maintenance")
		}
		return nil
	})
}
