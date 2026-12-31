package offsite

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash"
	"io"
	"strings"
	"sync/atomic"
	"time"

	"github.com/folbricht/desync"
	"golang.org/x/sync/errgroup"

	"srv/internal/diskhash"
	"srv/internal/transfer"
)

// DeltaWriter belongs to one capture. Parents are candidates, not proof that
// a matching local read-only snapshot exists. The runner must establish that
// independently before asking Begin to inherit anything.
type DeltaWriter struct {
	Generation string
	Parents    map[string]string

	ctx        context.Context
	s          *Store
	m, parent  *manifest
	invalid    map[string]string
	seen       map[desync.ChunkID]bool
	remaining  int
	imageMode  string
	capturedAt func() time.Time
	cut        time.Time
	chunkPuts  atomic.Int64 // QEMU: successful PUT bytes, independent of manifest accounting

	id          string
	d           disk
	idx         diskIndex
	next        int64
	incremental bool
	err         error
}

func (s *Store) newDeltaWriter(ctx context.Context, m, parent *manifest) *DeltaWriter {
	w := &DeltaWriter{Generation: m.ID, Parents: make(map[string]string), ctx: ctx, s: s, m: m, parent: parent, remaining: vmDiskBudget,
		invalid: make(map[string]string), seen: make(map[desync.ChunkID]bool)}
	if parent == nil {
		return w
	}
	// The runner selects full or delta before Begin. Preflight each eligible
	// index so corruption can still trigger a full capture, but retain only
	// the decision. At most one disk's index (256 MiB encoded) is decoded at
	// a time. Begin re-reads only indexes the runner actually wants to use.
	for id, d := range parent.Disks {
		if ctx.Err() != nil {
			break
		}
		if d.BlockDigest == "" {
			continue
		}
		if !freshParent(m.CreatedAt, d.FullReadAt) {
			w.invalid[id] = "expired parent"
			continue
		}
		if _, err := s.index(ctx, *parent, id); err != nil {
			w.invalid[id] = "unusable parent index"
			continue
		}
		w.Parents[id] = parent.ID
	}
	return w
}

func freshParent(at time.Time, full int64) bool {
	age := at.Sub(time.Unix(full, 0))
	return age >= 0 && age < 168*time.Hour
}

// ParentIndex returns only preflighted candidates of the requested geometry.
func (w *DeltaWriter) ParentIndex(id string, size int64) (hash string, fullReadAt int64) {
	if w.parent == nil || w.Parents[id] != w.parent.ID || w.parent.Disks[id].Size != size {
		return "", 0
	}
	d := w.parent.Disks[id]
	return d.IndexHash, d.FullReadAt
}

func (w *DeltaWriter) start(id string) error {
	if err := w.finish(); err != nil {
		return err
	}
	if _, ok := w.m.Disks[id]; ok || !diskID.MatchString(id) {
		return errors.New("invalid or repeated disk")
	}
	if w.remaining < diskEntryBytes {
		return errors.New("backup disk inventory exceeds manifest limit")
	}
	return w.ctx.Err()
}

func (w *DeltaWriter) record(id string, d disk) {
	w.remaining -= diskEntryBytes + len(d.Parts)*partEntryBytes
	w.m.Disks[id] = d
	w.m.SizeBytes += d.Size
	if transfer.QEMUHAProbe && w.capturedAt != nil {
		fmt.Printf("HA-CHUNKS %s %s uploaded=%d\n", w.m.ID, id, w.chunkPuts.Swap(0))
	}
}

func (w *DeltaWriter) fallback(id, reason string) {
	if w.m.Fallback != "" {
		w.m.Fallback += "; "
	}
	w.m.Fallback += id + ": " + reason
}

func (w *DeltaWriter) save(id string, size int64, stream Stream) error {
	if err := w.start(id); err != nil {
		return err
	}
	if id == "dump" || size > 0 && !FitsIndex(size, false) {
		if id != "dump" {
			w.fallback(id, "index limit exceeded; using parts")
		}
		d, n, err := w.s.saveStream(w.ctx, size, (w.remaining-diskEntryBytes)/partEntryBytes, stream)
		if err != nil {
			return err
		}
		w.m.SourceBytes += d.Size
		w.m.UploadedBytes += n
		w.record(id, d)
		return nil
	}
	if size == 0 {
		return errors.New("empty disk")
	}
	if w.capturedAt != nil && w.m.Version == 2 {
		// A framed HA stream uses save rather than Begin for a full-only disk.
		w.fallback(id, "local delta unavailable")
	}
	if w.imageMode == "delta" && size > 0 && !FitsIndex(size, true) {
		w.fallback(id, "delta index limit exceeded; using full index")
	}
	w.id, w.d, w.idx, w.incremental = id, disk{Size: size}, diskIndex{Index: newIndex()}, false
	if err := w.write(0, size, nil, stream); err != nil {
		return err
	}
	return w.finish()
}

// Begin closes the preceding disk. A full capture must cover every byte;
// incremental captures may supply no ranges for an unchanged disk.
func (w *DeltaWriter) Begin(id string, size int64, incremental bool) error {
	if err := w.start(id); err != nil {
		return err
	}
	if id == "dump" {
		return errors.New("invalid delta disk")
	}
	if !FitsIndex(size, true) {
		return errors.New("disk exceeds delta index limit")
	}
	at := w.m.CreatedAt
	if w.capturedAt != nil {
		if w.cut.IsZero() {
			w.cut = w.capturedAt()
			if w.cut.Unix() <= 0 {
				return errors.New("missing live capture time")
			}
		}
		at = w.cut
	}
	var idx diskIndex
	ok := w.parent != nil && w.Parents[id] == w.parent.ID && w.parent.Disks[id].BlockDigest != "" && w.invalid[id] == ""
	if ok && !freshParent(at, w.parent.Disks[id].FullReadAt) {
		w.invalid[id] = "expired parent"
		ok = false
	}
	if incremental {
		if !ok || w.parent.Disks[id].Size != size {
			return errors.New("missing or mismatched delta parent")
		}
		// After the mode decision, a changed index must abort the capture;
		// gaps in the supplied ranges are not evidence of zeroes.
		var err error
		idx, err = w.s.index(w.ctx, *w.parent, id)
		if err != nil {
			return fmt.Errorf("reload delta parent %s: %w", id, err)
		}
		w.d = w.parent.Disks[id]
	} else {
		reason := w.invalid[id]
		switch {
		case ok && w.parent.Disks[id].Size != size:
			reason = "geometry changed"
		case ok:
			reason = "local delta unavailable"
		case reason == "":
			reason = "no parent"
		}
		w.fallback(id, reason)
		w.d = disk{Size: size, FullReadAt: at.Unix()}
		idx = diskIndex{newIndex(), make([]byte, blockBytes(size))}
		idx.Chunks = make([]desync.IndexChunk, (size-1)/chunkSize+1)
	}
	w.id, w.idx, w.next, w.incremental = id, idx, 0, incremental
	return nil
}

// Write consumes exactly length bytes, including zeroes for discarded blocks.
// Ranges are ordered, non-overlapping, and rounded to complete check blocks.
func (w *DeltaWriter) Write(id string, offset, length int64, data io.Reader) error {
	if w.err != nil {
		return w.err
	}
	if id == "" || id != w.id || data == nil || offset < w.next || !w.incremental && offset != w.next ||
		length <= 0 || offset > w.d.Size-length || offset%diskhash.BlockSize != 0 ||
		length%diskhash.BlockSize != 0 && offset+length != w.d.Size {
		w.err = errors.New("invalid delta range")
		return w.err
	}
	return w.write(offset, offset+length, io.LimitReader(data, length), nil)
}

// Ranges stop at end. A classic snapshot stream must also reach EOF and
// be joined on every exit, including cancellation by an upload worker.
func (w *DeltaWriter) write(offset, end int64, data io.Reader, stream Stream) error {
	var wait func() error
	h := sha256.New()
	off := offset
	uploaded, err := w.uploadChunks(func(work context.Context, add func(*desync.Chunk) error) error {
		if stream != nil {
			var pipe *io.PipeReader
			pipe, wait = startStream(work, stream)
			data = producerReader{pipe}
		}
		for stream != nil || off < end {
			if err := work.Err(); err != nil {
				return err
			}
			b, err := readBlock(data, make([]byte, chunkSize))
			if err != nil || stream != nil && b == nil {
				return err
			}
			n := int64(len(b))
			if stream == nil && n != min(end-off, chunkSize) {
				return io.ErrUnexpectedEOF
			}
			if stream != nil {
				if end >= 0 && off+n > end || len(w.idx.Chunks) >= maxIndexChunks {
					return errors.New("invalid disk or index size")
				}
				w.idx.Chunks = append(w.idx.Chunks, desync.IndexChunk{})
			}
			h.Write(b)
			c := desync.NewChunk(b)
			w.idx.Chunks[off/chunkSize] = desync.IndexChunk{ID: c.ID(), Start: uint64(off), Size: uint64(n)}
			off += n
			if w.idx.blocks != nil && (off%diskhash.BlockSize == 0 || off == end) {
				pos := (off - 1) / diskhash.BlockSize * sha256.Size
				copy(w.idx.blocks[pos:], h.Sum(nil))
				h.Reset()
			}
			if err := add(c); err != nil {
				return err
			}
		}
		return nil
	})
	if wait != nil {
		if producerErr := wait(); err == nil && producerErr != nil {
			err = errors.Join(producerErr, w.s.syncFiles())
		}
		w.d.Hash = fmt.Sprintf("%x", h.Sum(nil))
		if end < 0 {
			w.d.Size = off
		}
	}
	w.err = err
	w.next = off
	w.m.SourceBytes += off - offset
	w.m.UploadedBytes += uploaded
	return err
}

func (w *DeltaWriter) finish() error {
	if w.err != nil || w.id == "" {
		return w.err
	}
	if w.d.Size <= 0 || !w.incremental && w.next != w.d.Size {
		return io.ErrUnexpectedEOF
	}
	if w.idx.blocks != nil {
		digest, err := blockDigest(w.id, w.d.Size, w.idx.blocks)
		if err != nil {
			return err
		}
		w.d.BlockDigest = digest
	}
	checksum, err := w.s.putIndex(w.ctx, indexKey(w.m.ID, w.id), w.idx.Index, w.idx.blocks)
	if err != nil {
		return err
	}
	w.d.IndexHash = checksum
	w.record(w.id, w.d)
	w.id, w.idx = "", diskIndex{}
	return nil
}

func blockDigest(id string, size int64, blocks []byte) (string, error) {
	return diskhash.Digest([]diskhash.Disk{{Role: id, Size: size, Span: size}}, bytes.NewReader(blocks))
}

// Both extraction and the independent temporary-file readback feed consecutive
// 1 MiB chunks (possibly short at EOF). Never use a full-image hash as a
// fallback when the v2 block digest disagrees.
type verifier struct {
	d      disk
	h      hash.Hash
	n      int64
	blocks []byte
}

func newVerifier(d disk) *verifier { return &verifier{d: d, h: sha256.New()} }

func (v *verifier) add(b []byte) {
	v.h.Write(b)
	v.n += int64(len(b))
	if v.d.BlockDigest != "" && (v.n%diskhash.BlockSize == 0 || v.n == v.d.Size) {
		v.blocks = v.h.Sum(v.blocks)
		v.h.Reset()
	}
}

func (v *verifier) valid(id string) bool {
	if v.n != v.d.Size {
		return false
	}
	if v.d.BlockDigest == "" {
		return fmt.Sprintf("%x", v.h.Sum(nil)) == v.d.Hash
	}
	got, err := blockDigest(id, v.d.Size, v.blocks)
	return err == nil && got == v.d.BlockDigest
}

const presenceBatch = 256
const presenceWorkers = 8

// Validate one index at a time. Within this check only, remember chunk IDs
// across batches: each is either queued for a mandatory HEAD or already
// checked. Eviction costs another lookup, never a skipped validation.
func (s *Store) checkPresence(ctx context.Context, m manifest) error {
	chunks := make(map[desync.ChunkID]bool)
	seen := make(map[string]bool)
	keys := make([]string, 0, presenceBatch)
	add := func(key string) error {
		if seen[key] {
			return ctx.Err()
		}
		seen[key] = true
		keys = append(keys, key)
		if len(keys) == presenceBatch {
			if err := s.requireObjects(ctx, keys); err != nil {
				return err
			}
			keys = keys[:0]
			clear(seen)
		}
		return ctx.Err()
	}
	for id, d := range m.Disks {
		if len(d.Parts) != 0 {
			if err := d.validateParts(); err != nil {
				return err
			}
			for _, hash := range d.Parts {
				if err := add(partKey(hash)); err != nil {
					return err
				}
			}
			continue
		}
		idx, err := s.index(ctx, m, id)
		if err != nil {
			return err
		}
		if err := add(indexKey(m.ID, id)); err != nil {
			return err
		}
		for _, c := range idx.Chunks {
			if chunks[c.ID] {
				if err := ctx.Err(); err != nil {
					return err
				}
				continue
			}
			if len(chunks) == dedupWindow {
				clear(chunks)
			}
			chunks[c.ID] = true
			if err := add(s.chunkKey(c.ID)); err != nil {
				return err
			}
		}
	}
	return s.requireObjects(ctx, keys)
}

func (s *Store) requireObjects(ctx context.Context, keys []string) error {
	if remote, ok := s.objects.(*sshObjects); ok {
		for len(keys) != 0 {
			n := min(len(keys), sshBatch)
			bits, err := remote.hasMany(ctx, keys[:n])
			if err != nil {
				return err
			}
			if i := strings.IndexByte(bits, '0'); i >= 0 {
				return fmt.Errorf("missing backup object %s", keys[i])
			}
			keys = keys[n:]
		}
		return ctx.Err()
	}
	// Local directory Has already serializes on a mutex. Parallelize remote
	// HEADs and join every worker before allowing the store lock to release.
	workers := min(presenceWorkers, len(keys))
	if _, local := s.objects.(*directoryObjects); local {
		workers = 1
	}
	g, work := errgroup.WithContext(ctx)
	for start := range workers {
		g.Go(func() error {
			for i := start; i < len(keys); i += workers {
				if err := work.Err(); err != nil {
					return err
				}
				ok, err := s.Has(work, keys[i])
				if err != nil {
					return err
				}
				if !ok {
					return fmt.Errorf("missing backup object %s", keys[i])
				}
			}
			return nil
		})
	}
	return errors.Join(g.Wait(), ctx.Err())
}
