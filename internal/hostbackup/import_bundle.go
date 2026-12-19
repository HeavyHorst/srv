package hostbackup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"

	"golang.org/x/sys/unix"

	"srv/internal/offsite"
	"srv/internal/storage"
	"srv/internal/transfer"
)

// Import only sealed components, never the writable data/ clone of a recovery.
func importBundle(ctx context.Context, archive, bundle, metadata string, out io.Writer) error {
	var source generation
	if err := readJSON(metadata, &source); err != nil {
		return err
	}
	if err := source.validate(); err != nil {
		return err
	}
	if filepath.Base(bundle) != source.ID || !filepath.IsAbs(bundle) {
		return errors.New("expected absolute completed bundle path ending in its snapshot ID")
	}
	if err := storage.ValidatePath(bundle); err != nil {
		return err
	}
	if err := checkComponents(ctx, bundle, source.Manifest, true); err != nil {
		return err
	}
	if err := checkBundleLayout(ctx, bundle, source.Manifest); err != nil {
		return err
	}
	g := generation{Manifest: source.Manifest, Dump: source.Dump}
	s, err := openArchive(archive)
	if err != nil {
		return err
	}
	return s.WithHost(ctx, true, func(a *offsite.HostArchive) error {
		saved, err := a.Begin(g.ID)
		if err != nil {
			return err
		}
		if g.Dump {
			f, err := storage.OpenNoSymlinks(filepath.Join(filepath.Dir(metadata), "database.dump"), unix.O_RDONLY|unix.O_NONBLOCK)
			if err != nil {
				return err
			}
			defer f.Close()
			if err := a.Save(saved, -1, func(work context.Context, w io.Writer) error {
				_, err := io.Copy(w, transfer.Reader(work, f, transfer.Read, ""))
				return err
			}); err != nil {
				return err
			}
			if len(source.Hashes) == 0 || saved.Files[0].Hash != source.Hashes[0] {
				return errors.New("database dump checksum mismatch")
			}
		}
		if err := g.saveBundle(filepath.Dir(bundle), generation{}, "", a, saved); err != nil {
			return err
		}
		if err := a.Publish(saved); err != nil {
			return err
		}
		_, err = fmt.Fprintln(out, "stored", g.ID, g.receipt())
		return err
	})
}
