package offsite

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sync"
	"time"

	"github.com/klauspost/compress/zstd"
)

// Stream must stop any external producer when its consumer fails.
type Stream = func(context.Context, io.Writer) error

const producerTimeout = 10 * time.Minute

// Keep producer errors separate from EOF so consumers can store the last
// partial block for a retry. Cancel the producer before waiting on early exit.
func startStream(ctx context.Context, stream Stream) (*io.PipeReader, func() error) {
	work, cancel := context.WithCancel(ctx)
	r, w := io.Pipe()
	stop := context.AfterFunc(work, func() { r.CloseWithError(context.Cause(work)) })
	done := make(chan error, 1)
	go func() {
		err := stream(work, w)
		w.Close()
		done <- err
	}()
	return r, sync.OnceValue(func() error {
		stop()
		cancel()
		r.Close()
		return <-done
	})
}

// Time only waits for producer progress, not compression or storage writes.
type producerReader struct{ io.ReadCloser }

func (r producerReader) Read(buf []byte) (int, error) {
	timer := time.AfterFunc(producerTimeout, func() { r.Close() })
	n, err := r.ReadCloser.Read(buf)
	if !timer.Stop() {
		return 0, context.DeadlineExceeded
	}
	return n, err
}

// A short final block is data. Only a clean EOF returns a nil block.
func readBlock(r *io.PipeReader, buf []byte) ([]byte, error) {
	n, err := io.ReadFull(producerReader{r}, buf)
	switch err {
	case nil, io.ErrUnexpectedEOF:
		return buf[:n], nil
	case io.EOF:
		return nil, nil
	default:
		return nil, err
	}
}

// Bound memory for object stores even when btrfs send has no known length.
const partSize = 16 << 20
const partPattern = `parts/[0-9a-f]{4}/[0-9a-f]{64}\.zst`

var partPath = regexp.MustCompile(`^` + partPattern + `$`)
var digestPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

func partKey(hash string) string { return "parts/" + hash[:4] + "/" + hash + ".zst" }

func (d disk) validateParts() error {
	if d.IndexHash != "" || d.Size <= 0 || (d.Size-1)/partSize+1 != int64(len(d.Parts)) || !digestPattern.MatchString(d.Hash) {
		return errors.New("invalid stream metadata")
	}
	for _, hash := range d.Parts {
		if !digestPattern.MatchString(hash) {
			return errors.New("invalid part digest")
		}
	}
	return nil
}

func (s *Store) saveStream(ctx context.Context, size int64, maxParts int, stream Stream) (disk, int64, error) {
	if maxParts <= 0 || size > int64(maxParts)*partSize {
		return disk{}, 0, errors.New("stream exceeds backup manifest limit")
	}
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1), zstd.WithEncoderLevel(zstd.SpeedFastest))
	if err != nil {
		return disk{}, 0, err
	}
	defer enc.Close()
	r, wait := startStream(ctx, stream)
	defer wait()
	var d disk
	var uploaded int64
	h := sha256.New()
	capacity := int64(partSize)
	if size > 0 {
		capacity = min(capacity, size)
	}
	buf := make([]byte, capacity)
	for {
		b, err := readBlock(r, buf)
		if err != nil {
			return disk{}, 0, errors.Join(ctx.Err(), err)
		}
		if b == nil {
			break
		}
		if len(d.Parts) >= maxParts {
			return disk{}, 0, errors.New("stream exceeds backup manifest limit")
		}
		d.Size += int64(len(b))
		if len(b) == 0 || size >= 0 && d.Size > size {
			return disk{}, 0, errors.New("invalid stream size")
		}
		h.Write(b)
		hash := fmt.Sprintf("%x", sha256.Sum256(b))
		d.Parts = append(d.Parts, hash)
		key := partKey(hash)
		exists, err := s.Has(ctx, key)
		if err != nil {
			return disk{}, 0, err
		}
		if !exists {
			data := s.encode(key, enc.EncodeAll(b, nil))
			if err := s.Put(ctx, key, data); err != nil {
				return disk{}, 0, err
			}
			uploaded += int64(len(data))
		}
	}
	if err := wait(); err != nil {
		return disk{}, 0, err
	}
	if d.Size == 0 || size >= 0 && d.Size != size {
		return disk{}, 0, io.ErrUnexpectedEOF
	}
	d.Hash = fmt.Sprintf("%x", h.Sum(nil))
	return d, uploaded, ctx.Err()
}

func (s *Store) extractStream(ctx context.Context, d disk, w io.Writer) error {
	if err := d.validateParts(); err != nil {
		return err
	}
	dec, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(2*partSize), zstd.WithDecodeAllCapLimit(true))
	if err != nil {
		return err
	}
	defer dec.Close()
	h := sha256.New()
	dst := io.MultiWriter(w, h)
	buf := make([]byte, min(partSize, d.Size))
	remaining := d.Size
	for _, hash := range d.Parts {
		key := partKey(hash)
		data, err := s.Get(ctx, key, 2*partSize)
		if err != nil {
			return err
		}
		data, err = s.decode(key, data)
		if err != nil {
			return err
		}
		n := min(partSize, remaining)
		plain, err := dec.DecodeAll(data, buf[:0:n])
		if err != nil {
			return err
		}
		if int64(len(plain)) != n || fmt.Sprintf("%x", sha256.Sum256(plain)) != hash {
			return errors.New("stream part mismatch")
		}
		if _, err := dst.Write(plain); err != nil {
			return err
		}
		remaining -= n
	}
	if fmt.Sprintf("%x", h.Sum(nil)) != d.Hash {
		return errors.New("stream digest mismatch")
	}
	return nil
}
