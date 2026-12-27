// Package hacopy compares immutable disk sets in the disposable HA pilots.
package hacopy

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"

	"srv/internal/diskhash"
)

// Round scans both sides, writes changed blocks (including zeros), then
// independently reads back the flushed targets. No index survives a crash.
func Round(src io.Reader, dst []*os.File, sizes []int64, afterWrite func()) (int64, error) {
	if len(dst) == 0 || len(dst) != len(sizes) {
		return 0, errors.New("invalid candidate set")
	}
	buf, old := make([]byte, diskhash.BlockSize), make([]byte, diskhash.BlockSize)
	want := sha256.New()
	var written int64
	for i, f := range dst {
		if sizes[i] <= 0 {
			return 0, errors.New("invalid disk size")
		}
		for off := int64(0); off < sizes[i]; off += diskhash.BlockSize {
			n := min(sizes[i]-off, diskhash.BlockSize)
			if _, err := io.ReadFull(src, buf[:n]); err != nil {
				return 0, err
			}
			want.Write(buf[:n])
			if _, err := f.ReadAt(old[:n], off); err != nil {
				return 0, err
			}
			if !bytes.Equal(buf[:n], old[:n]) {
				if _, err := f.WriteAt(buf[:n], off); err != nil {
					return 0, err
				}
				written += n
				if afterWrite != nil {
					afterWrite()
					afterWrite = nil
				}
			}
		}
		if err := f.Sync(); err != nil {
			return 0, err
		}
	}
	got := sha256.New()
	for i, f := range dst {
		if _, err := io.CopyN(got, io.NewSectionReader(f, 0, sizes[i]), sizes[i]); err != nil {
			return 0, fmt.Errorf("readback disk %d: %w", i, err)
		}
	}
	if !bytes.Equal(want.Sum(nil), got.Sum(nil)) {
		return 0, errors.New("candidate digest differs from source")
	}
	return written, nil
}
