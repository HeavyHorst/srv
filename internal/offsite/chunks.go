package offsite

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"sync/atomic"

	"github.com/folbricht/desync"
	"github.com/klauspost/compress/zstd"
	"golang.org/x/sync/errgroup"
)

const chunkSize = 1 << 20
const maxIndex = 256 << 20
const maxIndexChunks = (maxIndex - 128) / 40

func (s *Store) chunkKey(id desync.ChunkID) string {
	h := id.String()
	return "chunks/" + h[:4] + "/" + h + s.converters.StorageExtension()
}

// Keep fixed disk offsets stable across writes. The producer may be a live
// snapshot RPC, so close its pipe on failure and join it before unlocking.
func (s *Store) upload(ctx context.Context, key string, size int64, stream Stream) (disk, int64, error) {
	if size > maxIndexChunks*chunkSize {
		return disk{}, 0, errors.New("disk exceeds backup index limit")
	}
	g, work := errgroup.WithContext(ctx)
	g.SetLimit(4)
	r, wait := startStream(work, stream)
	defer wait()
	idx := desync.Index{Index: desync.FormatIndex{FeatureFlags: desync.CaFormatSHA512256, ChunkSizeMin: chunkSize, ChunkSizeAvg: chunkSize, ChunkSizeMax: chunkSize}}
	h := sha256.New()
	seen := make(map[desync.ChunkID]bool)
	var uploaded atomic.Int64
	remote, ssh := s.objects.(*sshObjects)
	queue := func(k string, c *desync.Chunk) {
		g.Go(func() error {
			if !ssh {
				if ok, err := s.Has(work, k); err != nil || ok {
					return err
				}
			}
			data, err := c.Storage(s.converters)
			if err != nil {
				return err
			}
			if err := s.Put(work, k, data); err != nil {
				return err
			}
			uploaded.Add(int64(len(data)))
			return nil
		})
	}
	var pending []*desync.Chunk
	flushSSH := func() error {
		keys := make([]string, len(pending))
		for i, c := range pending {
			keys[i] = s.chunkKey(c.ID())
		}
		present, err := remote.hasMany(work, keys)
		if err != nil {
			return err
		}
		for i, c := range pending {
			if present[i] == '0' {
				queue(keys[i], c)
			}
		}
		clear(pending)
		pending = pending[:0]
		return nil
	}
	var total int64
	var readErr error
	for work.Err() == nil {
		// A stalled producer can otherwise hold the lock indefinitely with
		// a partial batch whose writeback errors have not surfaced yet.
		b, err := readBlock(r, make([]byte, chunkSize))
		if err != nil || b == nil {
			readErr = err
			break
		}
		n := len(b)
		if n == 0 || size >= 0 && total+int64(n) > size || len(idx.Chunks) >= maxIndexChunks {
			readErr = errors.New("invalid disk or index size")
			break
		}
		h.Write(b)
		c := desync.NewChunk(b)
		id := c.ID()
		idx.Chunks = append(idx.Chunks, desync.IndexChunk{ID: id, Start: uint64(total), Size: uint64(n)})
		total += int64(n)
		if seen[id] {
			continue
		}
		seen[id] = true
		if !ssh {
			queue(s.chunkKey(id), c)
			continue
		}
		pending = append(pending, c)
		if len(pending) == sshBatch {
			if readErr = flushSSH(); readErr != nil {
				break
			}
		}
	}
	if readErr == nil && work.Err() == nil && len(pending) > 0 {
		readErr = flushSSH()
	}
	if err := errors.Join(readErr, g.Wait(), ctx.Err()); err != nil {
		return disk{}, 0, err
	}
	if err := wait(); err != nil {
		// Keep complete chunks for retry, but never publish a failed stream.
		return disk{}, 0, errors.Join(err, s.syncFiles())
	}
	if total == 0 || size >= 0 && total != size {
		return disk{}, 0, io.ErrUnexpectedEOF
	}
	var buf bytes.Buffer
	if _, err := idx.WriteTo(&buf); err != nil {
		return disk{}, 0, err
	}
	if err := s.Put(ctx, key, buf.Bytes()); err != nil {
		return disk{}, 0, err
	}
	return disk{Size: total, Hash: fmt.Sprintf("%x", h.Sum(nil)), IndexHash: fmt.Sprintf("%x", sha256.Sum256(buf.Bytes()))}, uploaded.Load(), nil
}

func (s *Store) index(ctx context.Context, m manifest, key string) (desync.Index, error) {
	d := m.Disks[key]
	b, err := s.Get(ctx, indexKey(m.ID, key), maxIndex)
	if err != nil {
		return desync.Index{}, err
	}
	if fmt.Sprintf("%x", sha256.Sum256(b)) != d.IndexHash {
		return desync.Index{}, fmt.Errorf("index checksum mismatch: %s", key)
	}
	idx, err := desync.IndexFromReader(bytes.NewReader(b))
	if err != nil {
		return desync.Index{}, err
	}
	remaining := d.Size
	for _, c := range idx.Chunks {
		if remaining <= 0 || c.Size != uint64(min(remaining, chunkSize)) {
			return desync.Index{}, errors.New("invalid chunk length")
		}
		remaining -= int64(c.Size)
	}
	if remaining != 0 {
		return desync.Index{}, io.ErrUnexpectedEOF
	}
	return idx, nil
}

func (s *Store) readChunk(ctx context.Context, dec *zstd.Decoder, c desync.IndexChunk) ([]byte, error) {
	data, err := s.Get(ctx, s.chunkKey(c.ID), 2*chunkSize)
	if err != nil {
		return nil, err
	}
	// desync uses a prepended XChaCha nonce with empty AAD.
	data, err = s.decode("", data)
	if err != nil {
		return nil, err
	}
	b, err := dec.DecodeAll(data, make([]byte, 0, c.Size))
	if err != nil {
		return nil, err
	}
	if uint64(len(b)) != c.Size || desync.Digest.Sum(b) != c.ID {
		return nil, errors.New("chunk digest mismatch")
	}
	return b, nil
}

func (s *Store) extract(ctx context.Context, m manifest, key string, w io.Writer) error {
	if d := m.Disks[key]; len(d.Parts) > 0 {
		return s.extractStream(ctx, d, w)
	}
	idx, err := s.index(ctx, m, key)
	if err != nil {
		return err
	}
	dec, err := zstd.NewReader(nil, zstd.WithDecoderMaxMemory(8<<20), zstd.WithDecodeAllCapLimit(true))
	if err != nil {
		return err
	}
	defer dec.Close()
	h := sha256.New()
	dst := io.MultiWriter(w, h)
	var prev desync.ChunkID
	var b []byte
	for _, c := range idx.Chunks {
		if err := ctx.Err(); err != nil {
			return err
		}
		if b == nil || prev != c.ID {
			b, err = s.readChunk(ctx, dec, c)
			if err != nil {
				return err
			}
			prev = c.ID
		}
		if uint64(len(b)) != c.Size {
			return errors.New("chunk size mismatch")
		}
		if _, err := dst.Write(b); err != nil {
			return err
		}
	}
	if fmt.Sprintf("%x", h.Sum(nil)) != m.Disks[key].Hash {
		return fmt.Errorf("disk digest mismatch: %s", key)
	}
	return nil
}
