package offsite

import (
	"errors"
	"io/fs"
	"regexp"
)

var uploadScratch = regexp.MustCompile(`^` + regexp.QuoteMeta(tempPrefix) + `[A-Z2-7]{26}$`)

func (d *directoryObjects) fenceManifests() error {
	err := d.syncDir("manifests")
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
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
