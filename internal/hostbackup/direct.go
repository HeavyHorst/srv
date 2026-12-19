package hostbackup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"

	"golang.org/x/sys/unix"

	"srv/internal/offsite"
	"srv/internal/storage"
	"srv/internal/transfer"
)

// A directory is the original flat stream archive. Only a private JSON
// configuration selects an object store, even for a local directory backend.
type archive struct {
	dir   string
	store *offsite.HostArchive
}

func openArchive(path string) (*offsite.Store, error) {
	if err := storage.ValidatePath(path); err != nil {
		return nil, err
	}
	f, err := storage.OpenNoSymlinks(path, unix.O_RDONLY|unix.O_NONBLOCK)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0077 != 0 {
		return nil, errors.New("expected private host store configuration")
	}
	var c offsite.Config
	d := json.NewDecoder(f)
	d.DisallowUnknownFields()
	if d.Decode(&c) != nil || d.Decode(new(any)) != io.EOF || len(c.DumpCommand) > 0 || len(c.FreezeCommand) > 0 {
		return nil, errors.New("invalid host store configuration")
	}
	if c.Directory != "" {
		if err := storage.ValidatePath(c.Directory); err != nil {
			return nil, err
		}
		entries, err := os.ReadDir(c.Directory)
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			if validID(e.Name()) {
				return nil, errors.New("use the archive directory directly for flat Btrfs streams")
			}
		}
	}
	return offsite.Open(c)
}

func direct(ctx context.Context, path, root, hook string, g *generation, prev generation, out io.Writer) error {
	st, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if st.IsDir() {
		// Reuse the relay protocol, locking, staging and readback locally.
		ctx, cancel := context.WithCancel(context.WithValue(ctx, localRelay{}, true))
		r, w := io.Pipe()
		done := make(chan error, 1)
		go func() {
			err := send(ctx, w, root, g, prev, hook)
			w.CloseWithError(err)
			done <- err
		}()
		err := Run(ctx, []string{"store", path}, r, io.Discard)
		cancel()
		r.Close()
		return errors.Join(err, <-done)
	}
	s, err := openArchive(path)
	if err != nil {
		return err
	}
	return s.WithHost(ctx, true, func(a *offsite.HostArchive) error {
		if g.Parent != "" {
			if err := (archive{store: a}).recoverBackup(ctx, g.Parent, g.ParentReceipt, restoreTarget{}); err != nil {
				return fmt.Errorf("incomplete base %s: %w", g.Parent, err)
			}
		}
		if err := g.checkParent(prev); err != nil {
			return err
		}
		saved, err := a.Begin(g.ID)
		if err != nil {
			return err
		}
		if err := g.saveBundle(root, prev, hook, a, saved); err != nil {
			return err
		}
		if err := a.Publish(saved); err != nil {
			return err
		}
		fmt.Fprintln(out, "uploaded stream bytes:", saved.UploadedBytes)
		return nil
	})
}

func (g *generation) saveBundle(root string, prev generation, hook string, a *offsite.HostArchive, saved *offsite.HostGeneration) error {
	err := g.produce(root, prev, hook, func(name string, args ...string) error {
		return a.Save(saved, -1, func(work context.Context, w io.Writer) error {
			cmd := exec.Command(name, args...)
			cmd.Stdout, cmd.Stderr = transfer.Writer(work, w, transfer.Read, ""), os.Stderr
			return offsite.RunProducer(work, cmd)
		})
	})
	if err != nil {
		return err
	}
	for _, d := range saved.Files {
		g.Hashes = append(g.Hashes, d.Hash)
	}
	saved.Metadata, err = json.Marshal(g)
	if err != nil {
		return err
	}
	_, err = decodeGeneration(saved)
	return err
}

func decodeGeneration(saved *offsite.HostGeneration) (generation, error) {
	var g generation
	if err := json.Unmarshal(saved.Metadata, &g); err != nil {
		return g, err
	}
	if err := g.validateInventory(saved.ID); err != nil {
		return g, err
	}
	if len(saved.Files) != len(g.Hashes) {
		return g, errors.New("invalid host stream count")
	}
	for i, d := range saved.Files {
		if d.Hash != g.Hashes[i] {
			return g, errors.New("invalid host stream inventory")
		}
	}
	return g, nil
}

// Never pipe unverified network data to privileged btrfs receive. Stage the
// entire chain on the isolated recovery filesystem, or discard on verify.
func (a archive) extract(ctx context.Context, g generation, dir string) error {
	saved, err := a.store.Read(g.ID)
	if err != nil {
		return err
	}
	current, err := decodeGeneration(saved)
	if err != nil || current.receipt() != g.receipt() {
		return errors.New("host generation changed during recovery")
	}
	if dir != "" {
		dir = filepath.Join(dir, g.ID)
		if err := os.Mkdir(dir, 0700); err != nil {
			return err
		}
	}
	for i, name := range g.files() {
		if dir == "" {
			err = a.store.Extract(saved, i, io.Discard)
		} else {
			f, e := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
			if e != nil {
				return e
			}
			err = errors.Join(a.store.Extract(saved, i, transfer.Writer(ctx, f, transfer.Write, "")), f.Close())
		}
		if err != nil {
			return fmt.Errorf("extract %s: %w", name, err)
		}
	}
	return nil
}
