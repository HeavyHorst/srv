package provision

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"hash"
	"io"
	"os"

	"github.com/folbricht/desync"

	"srv/internal/transfer"
)

// Native block payloads use fixed-offset desync IDs interleaved with the
// first occurrence of each chunk. Both peers reset the index at the same
// bound. The manifest size determines every length, including the tail.
const (
	blockChunkSize  = 1 << 20
	blockIndexLimit = 65536
)

type migrationBlockWriter struct {
	out       io.Writer
	index     hash.Hash
	seen      map[desync.ChunkID]bool
	buf       []byte
	remaining int64
}

func sendMigrationBlock(out io.Writer, v VolumeInfo, copyBlock func(VolumeInfo, io.Writer) error) error {
	w := &migrationBlockWriter{out: out, index: sha256.New(), seen: make(map[desync.ChunkID]bool), buf: make([]byte, 0, blockChunkSize), remaining: v.SizeBytes}
	if err := copyBlock(v, w); err != nil {
		return err
	}
	if w.remaining != 0 {
		return io.ErrUnexpectedEOF
	}
	// Commit the ordered index only after the producer reports success.
	_, err := out.Write(w.index.Sum(nil))
	return err
}

func (w *migrationBlockWriter) Write(p []byte) (int, error) {
	if int64(len(p)) > w.remaining {
		return 0, errors.New("migration block exceeds declared size")
	}
	written := 0
	for len(p) > 0 {
		n := min(len(p), cap(w.buf)-len(w.buf))
		w.buf = append(w.buf, p[:n]...)
		p = p[n:]
		written += n
		w.remaining -= int64(n)
		if len(w.buf) < cap(w.buf) && w.remaining > 0 {
			break
		}
		id := desync.Digest.Sum(w.buf)
		w.index.Write(id[:])
		if _, err := w.out.Write(id[:]); err != nil {
			return written, err
		}
		if len(w.seen) == blockIndexLimit {
			clear(w.seen)
		}
		if !w.seen[id] {
			if _, err := w.out.Write(w.buf); err != nil {
				return written, err
			}
			w.seen[id] = true
		}
		w.buf = w.buf[:0]
	}
	return written, nil
}

func receiveMigrationBlock(ctx context.Context, in io.Reader, tmp *os.File, size int64, name string, progress func(ImportProgress)) error {
	// A duplicate can refer to a hole before the first nonzero write.
	if err := tmp.Truncate(size); err != nil {
		return err
	}
	seen := make(map[desync.ChunkID]int64)
	index := sha256.New()
	buf := make([]byte, blockChunkSize)
	image := sparseImage{file: tmp}
	out := transfer.Writer(ctx, &image, transfer.Write, "")
	previous := io.NewSectionReader(tmp, 0, size)
	duplicates := transfer.Reader(ctx, previous, transfer.Read, "")
	for image.size < size {
		if err := ctx.Err(); err != nil {
			return err
		}
		var id desync.ChunkID
		if _, err := io.ReadFull(in, id[:]); err != nil {
			return err
		}
		index.Write(id[:])
		if len(seen) == blockIndexLimit {
			clear(seen)
		}
		chunk := buf[:min(size-image.size, blockChunkSize)]
		if pos, ok := seen[id]; ok {
			if _, err := previous.Seek(pos, io.SeekStart); err != nil {
				return err
			}
			if _, err := io.ReadFull(duplicates, chunk); err != nil {
				return err
			}
		} else {
			if _, err := io.ReadFull(in, chunk); err != nil {
				return err
			}
			seen[id] = image.size
		}
		if desync.Digest.Sum(chunk) != id {
			return errors.New("migration block chunk checksum mismatch")
		}
		if _, err := out.Write(chunk); err != nil {
			return err
		}
		if progress != nil {
			progress(ImportProgress{Name: name, CompletedBytes: image.size, TotalBytes: size})
		}
	}
	var digest [sha256.Size]byte
	if _, err := io.ReadFull(in, digest[:]); err != nil {
		return err
	}
	if !bytes.Equal(index.Sum(nil), digest[:]) {
		return errors.New("migration block index checksum mismatch")
	}
	return nil
}
