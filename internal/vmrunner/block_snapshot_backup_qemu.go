//go:build srv_qemu_lifecycle && linux

package vmrunner

import (
	"crypto/sha256"
	"fmt"
	"io"
	"time"
)

// QEMUBackupSample binds the independent full read to the streamed generation.
// Registry measures the callback under LOCK_EX, excluding acquisition, registry
// reload and unlock. Delta includes process startup, parsing and wait.
type QEMUBackupSample struct {
	Read, Discard   int64
	Registry, Delta time.Duration
	SHA256          [sha256.Size]byte
}

type backupProbe struct {
	QEMUBackupSample
	source io.ReaderAt
}

func (p *backupProbe) registryLocked() func() {
	start := time.Now()
	return func() { p.Registry = time.Since(start) }
}

func (p *backupProbe) startDelta() func() {
	start := time.Now()
	return func() { p.Delta = time.Since(start) }
}

func (p *backupProbe) reader(r io.ReaderAt) io.ReaderAt {
	p.source = r
	return p
}

func (p *backupProbe) ReadAt(b []byte, off int64) (int, error) {
	n, err := p.source.ReadAt(b, off)
	p.Read += int64(n)
	return n, err
}

func QEMUBackupSamplePath(generation, id string) string {
	return fmt.Sprintf("/run/backup-%s-%x", generation, sha256.Sum256([]byte(id)))
}

func (p *backupProbe) checkSnapshot(d *backupDisk) error {
	if d.request.Name != "demo" && d.request.Name != "root-thin" && d.request.Name != "root-fast" {
		return nil
	}
	for _, r := range d.ranges {
		if r.Length < 0 {
			p.Discard -= r.Length
		}
	}
	// Bypass both the range plan and the counter. The exclusive descriptor is
	// still pinned, even for a live VM, and final LV health checks still follow.
	h := sha256.New()
	if _, err := io.CopyN(h, d.file, d.request.Block.SizeBytes); err != nil {
		return err
	}
	copy(p.SHA256[:], h.Sum(nil))
	return atomicColdJSON(QEMUBackupSamplePath(d.generation, d.request.ID), p.QEMUBackupSample, 0600)
}
