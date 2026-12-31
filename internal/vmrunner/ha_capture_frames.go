package vmrunner

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"time"

	"srv/internal/diskhash"
)

// A capture body is single-use. Only a successful parse through the last
// disk terminator lets CaptureHA advance to the released control record.
type haFrameReader struct {
	body     io.Reader
	backup   HALiveBackup
	at       time.Time
	complete bool
}

func (*haFrameReader) Read([]byte) (int, error) {
	return 0, errors.New("HA v2 stream requires ReadHADisks")
}

// The index is the wire code. Zero is reserved.
var haDiskModes = [...]string{"", "full", "base", "delta"}

// Disk header: mode byte, big-endian guest size, NUL-terminated disk ID,
// then the canonical parent UUID (delta only). Compare the expected bytes
// directly: no wire length controls allocation or reads into the next frame.
func haDiskHeader(b HALiveBackup, i int, mode string, at time.Time) ([]byte, error) {
	code := slices.Index(haDiskModes[:], mode)
	if code <= 0 {
		return nil, errors.New("invalid HA disk mode")
	}
	h := binary.BigEndian.AppendUint64([]byte{byte(code)}, uint64(b.Binding.Set.Sizes[i]))
	h = append(h, b.Binding.Disks[i].ID...)
	h = append(h, 0)
	if mode == "delta" {
		if !b.Delta.fresh(at) {
			return nil, errors.New("missing or expired HA delta parent")
		}
		h = append(h, b.Delta.Parent...)
	}
	return h, nil
}

// A zero-length range at exactly the guest size ends the disk. All other
// ranges carry bytes, including discarded blocks and the partial last block.
func validHARange(r backupRange, size, next int64, mode string) bool {
	if mode != "delta" {
		return next == 0 && r == (backupRange{0, size})
	}
	return r.Offset >= next && r.Offset < size && r.Length > 0 && r.Length <= size-r.Offset &&
		r.Offset%diskhash.BlockSize == 0 && (r.Length%diskhash.BlockSize == 0 || r.Length == size-r.Offset)
}

// ReadHADisks consumes a v2 stream through the final disk end, without
// buffering the release receipt. Pass the original CaptureHA reader directly.
func ReadHADisks(src io.Reader, b HALiveBackup, at time.Time, begin func(i int, mode string) error, write func(i int, offset, length int64, src io.Reader) error) error {
	frames, capture := src.(*haFrameReader)
	if capture {
		if frames.body == nil || frames.at != at || !reflect.DeepEqual(frames.backup, b) {
			return errors.New("wrong or repeated HA stream binding")
		}
		src, frames.body = frames.body, nil
	}
	if src == nil || begin == nil || write == nil || at.IsZero() || !b.Delta.valid(b) {
		return errors.New("invalid HA disk stream request")
	}
	if _, err := haCopyLayout(b.Binding); err != nil {
		return err
	}
	for i, size := range b.Binding.Set.Sizes {
		var code [1]byte
		if _, err := io.ReadFull(src, code[:]); err != nil {
			return err
		}
		if int(code[0]) >= len(haDiskModes) {
			return errors.New("unknown HA disk mode")
		}
		mode := haDiskModes[code[0]]
		want, err := haDiskHeader(b, i, mode, at)
		if err != nil {
			return err
		}
		got := make([]byte, len(want)-1)
		if _, err := io.ReadFull(src, got); err != nil || !bytes.Equal(got, want[1:]) {
			return fmt.Errorf("invalid HA disk %d header", i)
		}
		if err := begin(i, mode); err != nil {
			return err
		}
		var next int64
		for {
			var r backupRange
			if err := binary.Read(src, binary.BigEndian, &r); err != nil {
				return err
			}
			if r == (backupRange{size, 0}) && (mode == "delta" || next == size) {
				break
			}
			if !validHARange(r, size, next, mode) {
				return fmt.Errorf("invalid HA disk %d range", i)
			}
			payload := &io.LimitedReader{R: src, N: r.Length}
			if err := write(i, r.Offset, r.Length, payload); err != nil {
				return err
			}
			if payload.N != 0 {
				return io.ErrUnexpectedEOF
			}
			next = r.Offset + r.Length
		}
	}
	if capture {
		frames.complete = true
	}
	return nil
}
