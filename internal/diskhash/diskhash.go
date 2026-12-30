// Package diskhash indexes immutable disk images in layout order. An index
// stores only consecutive 32-byte SHA-256 hashes, without headers or padding.
package diskhash

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"sync"
)

const BlockSize = 4 << 20

var zeroBlockHash = sync.OnceValue(func() [sha256.Size]byte {
	return sha256.Sum256(make([]byte, BlockSize))
})

// BlockHash returns SHA-256 of the actual bytes, including short tails.
// Comparing adjacent bytes proves a full block is zero without allocating
// another block or trusting a device's allocation metadata.
func BlockHash(p []byte) [sha256.Size]byte {
	if len(p) == BlockSize && p[0] == 0 && p[len(p)-1] == 0 && bytes.Equal(p[1:], p[:len(p)-1]) {
		return zeroBlockHash()
	}
	return sha256.Sum256(p)
}

// Disk occupies Span packed bytes, of which the first Size are logical data.
// ID may be empty (for example, for the root disk).
type Disk struct {
	Role, ID   string
	Size, Span int64
}

// Range identifies changed bytes relative to the start of the entire pack.
type Range struct{ Offset, Length int64 }

// Size returns the exact number of bytes in a complete index.
func Size(disks []Disk) (int64, error) {
	_, size, err := geometry(disks)
	return size, err
}

func geometry(disks []Disk) (packed, size int64, err error) {
	if len(disks) == 0 {
		return 0, 0, errors.New("empty disk layout")
	}
	for i, d := range disks {
		if d.Role == "" || d.Size <= 0 || d.Span < d.Size || d.Span > math.MaxInt64-packed {
			return 0, 0, fmt.Errorf("invalid disk layout at disk %d", i)
		}
		packed += d.Span
		n := (1 + (d.Size-1)/BlockSize) * sha256.Size
		if n > math.MaxInt64-size {
			return 0, 0, errors.New("disk index size overflow")
		}
		size += n
	}
	return packed, size, nil
}

// Digest binds the layout and an exact-length index. The SHA-256 input is
// "srv/diskhash/v1\x00", BlockSize, disk count, then for each disk: role and
// ID (each byte-length prefixed), logical size, and for each logical block:
// zero-based disk-local number, actual length and raw hash. All integers are
// unsigned 64-bit big endian. Packing is not part of logical identity.
func Digest(disks []Disk, index io.Reader) (string, error) {
	if _, err := Size(disks); err != nil {
		return "", err
	}
	if index == nil {
		return "", errors.New("missing disk index")
	}
	s := stream{index: bufio.NewReader(index)}
	return s.run(context.Background(), disks)
}

// Build writes a complete index and returns its digest and image bytes read
// (including padding). An immutable image may implement “Hole(off, length int64) bool”
// to certify zero-filled ranges without reading them. With nil parent Build indexes
// all disks. Otherwise supply a verified same-layout parent and all changes.
// Discard partial output on error.
func Build(ctx context.Context, image io.ReaderAt, disks []Disk, parent io.Reader, changes []Range, out io.Writer) (digest string, readBytes int64, err error) {
	packed, _, err := geometry(disks)
	if err != nil {
		return "", 0, err
	}
	if image == nil || out == nil {
		return "", 0, errors.New("missing disk image or index writer")
	}
	for _, r := range changes {
		if r.Offset < 0 || r.Length <= 0 || r.Offset > packed-r.Length {
			return "", 0, fmt.Errorf("invalid disk change %+v", r)
		}
	}
	s := stream{image: image, out: bufio.NewWriter(out)}
	if parent != nil {
		s.index = bufio.NewReader(parent)
		s.changes = slices.Clone(changes)
		slices.SortFunc(s.changes, func(a, b Range) int { return cmp.Compare(a.Offset, b.Offset) })
	}
	digest, err = s.run(ctx, disks)
	return digest, s.read, err
}

type stream struct {
	index   *bufio.Reader
	image   io.ReaderAt
	out     *bufio.Writer
	changes []Range
	buf     []byte
	read    int64
}

// Sweep the sorted ranges once. Testing intersection once per block coalesces
// overlaps and rounds to block boundaries without losing cross-disk changes.
func (s *stream) changed(start, end int64) bool {
	for len(s.changes) != 0 {
		r := s.changes[0]
		if r.Offset+r.Length > start {
			return r.Offset < end
		}
		s.changes = s.changes[1:]
	}
	return false
}

func (s *stream) load(off, length int64) ([]byte, error) {
	if int64(cap(s.buf)) < length {
		s.buf = make([]byte, length)
	}
	p := s.buf[:length]
	n, err := s.image.ReadAt(p, off)
	s.read += int64(n)
	if err != nil && err != io.EOF {
		return nil, fmt.Errorf("read disk at %d: %w", off, err)
	}
	if n != len(p) {
		return nil, fmt.Errorf("read disk at %d: %w", off, io.ErrUnexpectedEOF)
	}
	return p, nil
}

func (s *stream) run(ctx context.Context, disks []Disk) (string, error) {
	h := sha256.New()
	var word [8]byte
	number := func(v int64) {
		binary.BigEndian.PutUint64(word[:], uint64(v))
		h.Write(word[:])
	}
	h.Write([]byte("srv/diskhash/v1\x00"))
	number(BlockSize)
	number(int64(len(disks)))
	var base int64
	var hash [sha256.Size]byte
	sparse, _ := s.image.(interface{ Hole(off, length int64) bool })
	for _, d := range disks {
		number(int64(len(d.Role)))
		h.Write([]byte(d.Role))
		number(int64(len(d.ID)))
		h.Write([]byte(d.ID))
		number(d.Size)
		end := base + d.Size
		for off := base; off < end; {
			if err := ctx.Err(); err != nil {
				return "", err
			}
			length := min(int64(BlockSize), end-off)
			if s.index != nil {
				if _, err := io.ReadFull(s.index, hash[:]); err != nil {
					return "", fmt.Errorf("read disk index at image offset %d: %w", off, err)
				}
			}
			if s.index == nil || s.changed(off, off+length) {
				if sparse != nil && length == BlockSize && sparse.Hole(off, length) {
					hash = zeroBlockHash()
				} else {
					p, err := s.load(off, length)
					if err != nil {
						return "", err
					}
					hash = BlockHash(p)
				}
			}
			if s.out != nil {
				if _, err := s.out.Write(hash[:]); err != nil {
					return "", err
				}
			}
			number((off - base) / BlockSize)
			number(length)
			h.Write(hash[:])
			off += length
		}
		base += d.Span
		for s.image != nil && end < base {
			if err := ctx.Err(); err != nil {
				return "", err
			}
			length := min(int64(BlockSize), base-end)
			p, err := s.load(end, length)
			if err != nil {
				return "", err
			}
			if len(bytes.Trim(p, "\x00")) != 0 {
				return "", fmt.Errorf("nonzero disk padding at %d", end)
			}
			end += length
		}
	}
	if s.index != nil {
		if _, err := s.index.ReadByte(); err == nil {
			return "", errors.New("trailing disk index bytes")
		} else if err != io.EOF {
			return "", err
		}
	}
	if s.out != nil {
		if err := s.out.Flush(); err != nil {
			return "", err
		}
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
