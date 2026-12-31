package offsite

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"sync"
	"sync/atomic"

	"github.com/folbricht/desync"
	"github.com/klauspost/compress/zstd"
	"golang.org/x/sync/errgroup"

	"srv/internal/diskhash"
	"srv/internal/transfer"
)

const chunkSize = 1 << 20
const maxIndex = 256 << 20
const indexOverhead = 48 + 16 + 40 // index header, table header and tail
const maxIndexChunks = (maxIndex - indexOverhead) / 40
const dedupWindow = 4096 // distinct chunk IDs, not a generation-wide inventory

func (s *Store) chunkKey(id desync.ChunkID) string {
	h := id.String()
	return "chunks/" + h[:4] + "/" + h + s.converters.StorageExtension()
}

func newIndex() desync.Index {
	return desync.Index{Index: desync.FormatIndex{FeatureFlags: desync.CaFormatSHA512256, ChunkSizeMin: chunkSize, ChunkSizeAvg: chunkSize, ChunkSizeMax: chunkSize}}
}

// Share deduplication, bounded upload concurrency and SSH batching between
// whole-image streams and changed ranges. Always join before unlocking.
func (w *DeltaWriter) uploadChunks(produce func(context.Context, func(*desync.Chunk) error) error) (int64, error) {
	s, ctx, seen := w.s, w.ctx, w.seen
	g, work := errgroup.WithContext(ctx)
	g.SetLimit(4)
	var uploaded atomic.Int64
	var inFlight sync.WaitGroup
	remote, ssh := s.objects.(*sshObjects)
	queue := func(k string, c *desync.Chunk) {
		inFlight.Add(1)
		g.Go(func() error {
			defer inFlight.Done()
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
			if transfer.QEMUHAProbe {
				w.chunkPuts.Add(int64(len(data)))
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
	readErr := produce(work, func(c *desync.Chunk) error {
		id := c.ID()
		if seen[id] {
			return work.Err()
		}
		if len(seen) == dedupWindow {
			// A cache miss repeats Has. Drain even a partial SSH batch before
			// eviction so a repeated chunk cannot race its own append-only PUT.
			if len(pending) > 0 {
				if err := flushSSH(); err != nil {
					return err
				}
			}
			inFlight.Wait()
			if err := work.Err(); err != nil {
				return err
			}
			clear(seen)
		}
		seen[id] = true
		if !ssh {
			queue(s.chunkKey(id), c)
			return work.Err()
		}
		pending = append(pending, c)
		if len(pending) == sshBatch {
			return flushSSH()
		}
		return work.Err()
	})
	if readErr == nil && work.Err() == nil && len(pending) > 0 {
		readErr = flushSSH()
	}
	err := errors.Join(readErr, g.Wait(), ctx.Err())
	return uploaded.Load(), err
}

// FitsIndex includes the verification trailer for incremental format disks,
// even when the source must be read in full.
func FitsIndex(size int64, incremental bool) bool {
	if size <= 0 || size > maxIndexChunks*chunkSize {
		return false
	}
	return !incremental || indexOverhead+40*((size-1)/chunkSize+1)+blockBytes(size) <= maxIndex
}

func blockBytes(size int64) int64 {
	return ((size-1)/diskhash.BlockSize + 1) * sha256.Size
}

// A delta index adds an exact-length diskhash trailer to the caibx object.
// Both tables share a single checksum, lifetime and publication barrier.
func (s *Store) putIndex(ctx context.Context, key string, idx desync.Index, blocks []byte) (string, error) {
	n := indexOverhead + 40*len(idx.Chunks) + len(blocks)
	if n > maxIndex {
		return "", errors.New("oversize backup index")
	}
	// Write the fixed caibx layout directly into the object. desync.WriteTo
	// builds a second 40-byte table entry per chunk before encoding it.
	buf := make([]byte, 0, n)
	word := func(v uint64) { buf = binary.LittleEndian.AppendUint64(buf, v) }
	word(48)
	word(desync.CaFormatIndex)
	word(idx.Index.FeatureFlags)
	word(idx.Index.ChunkSizeMin)
	word(idx.Index.ChunkSizeAvg)
	word(idx.Index.ChunkSizeMax)
	word(math.MaxUint64)
	word(desync.CaFormatTable)
	var end uint64
	for _, c := range idx.Chunks {
		end += c.Size
		word(end)
		buf = append(buf, c.ID[:]...)
	}
	word(0)
	word(0)
	word(48)                           // table offset
	word(uint64(n - len(blocks) - 48)) // table size including tail
	word(desync.CaFormatTableTailMarker)
	buf = append(buf, blocks...)
	if len(buf) != n {
		return "", errors.New("incorrect backup index length")
	}
	if err := s.Put(ctx, key, buf); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(buf)), nil
}

type diskIndex struct {
	desync.Index
	blocks []byte
}

func (s *Store) index(ctx context.Context, m manifest, key string) (diskIndex, error) {
	d := m.Disks[key]
	// IndexFromReader stops at the table tail. Require exactly the fixed
	// index header (48), table header (16), entries (40) and tail (40),
	// so an unclaimed verification trailer can never pass as a v1 index.
	table := indexOverhead + 40*((d.Size-1)/chunkSize+1)
	limit := table
	if d.BlockDigest != "" {
		limit += blockBytes(d.Size)
	}
	if limit > maxIndex {
		return diskIndex{}, errors.New("oversize backup index")
	}
	b, err := s.Get(ctx, indexKey(m.ID, key), limit)
	if err != nil {
		return diskIndex{}, err
	}
	if transfer.QEMUHAProbe {
		fmt.Println("INDEX-GET", key, len(b))
	}
	if int64(len(b)) != limit {
		return diskIndex{}, errors.New("incorrect backup index length")
	}
	if fmt.Sprintf("%x", sha256.Sum256(b)) != d.IndexHash {
		return diskIndex{}, fmt.Errorf("index checksum mismatch: %s", key)
	}
	var blocks []byte
	if d.BlockDigest != "" {
		// A parent keeps only the decoded table and mutable block hashes.
		b, blocks = b[:table], bytes.Clone(b[table:])
		if got, err := blockDigest(key, d.Size, blocks); err != nil || got != d.BlockDigest {
			return diskIndex{}, fmt.Errorf("block index mismatch: %s", key)
		}
	}
	idx, err := desync.IndexFromReader(bytes.NewReader(b))
	if err != nil {
		return diskIndex{}, err
	}
	remaining := d.Size
	for _, c := range idx.Chunks {
		if remaining <= 0 || c.Size != uint64(min(remaining, chunkSize)) {
			return diskIndex{}, errors.New("invalid chunk length")
		}
		remaining -= int64(c.Size)
	}
	if remaining != 0 {
		return diskIndex{}, io.ErrUnexpectedEOF
	}
	return diskIndex{idx, blocks}, nil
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
	h := newVerifier(m.Disks[key])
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
		h.add(b)
		if n, err := w.Write(b); err != nil {
			return err
		} else if n != len(b) {
			return io.ErrShortWrite
		}
	}
	if !h.valid(key) {
		return fmt.Errorf("disk digest mismatch: %s", key)
	}
	return nil
}
