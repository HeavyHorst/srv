package vmrunner

import (
	"bytes"
	"context"
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

const migrationChunk = 128 << 10

var migrationZeros [migrationChunk]byte

// Input extents are ordered. Count their union at disk-local comparison
// granularity without materializing a bitmap, even for fragmented images.
type migrationEstimate struct {
	size, last, end, total int64
}

func (e *migrationEstimate) add(off, length int64) error {
	if e.size <= 0 || off < e.last || length <= 0 || off > e.size-length {
		return errors.New("invalid migration estimate range")
	}
	e.last = off
	start := off - off%migrationChunk
	end := off + length
	if rem := end % migrationChunk; rem != 0 {
		end += min(migrationChunk-rem, e.size-end)
	}
	if end > e.end {
		e.total += end - max(start, e.end)
		e.end = end
	}
	return nil
}

func estimateMigrationImage(ctx context.Context, size int64, seek func(int64, int) (int64, error)) (int64, string, error) {
	e := migrationEstimate{size: size}
	for pos := int64(0); pos < size; {
		if err := ctx.Err(); err != nil {
			return 0, "", err
		}
		data, err := seek(pos, unix.SEEK_DATA)
		if errors.Is(err, unix.ENXIO) {
			break
		}
		if err != nil {
			return size, "logical", nil
		}
		if data < pos || data >= size {
			return 0, "", errors.New("invalid migration data extent")
		}
		hole, err := seek(data, unix.SEEK_HOLE)
		if err != nil {
			return size, "logical", nil
		}
		if hole <= data || hole > size {
			return 0, "", errors.New("invalid migration hole extent")
		}
		if err := e.add(data, hole-data); err != nil {
			return 0, "", err
		}
		pos = hole
	}
	return e.total, "seek-data", nil
}

// The candidate is private. Never punch through a disk edge, even on hosts
// with 64 KiB Btrfs sectors. Fallback and edge writes use the normal meter.
func (buf *migrationBuffers) zeroRange(dst *os.File, off int64, data []byte, stat *MigrationDiskStat, write func(int64, []byte) error) error {
	const align = 64 << 10
	start := (-off) & (align - 1)
	end := int64(len(data)) - (off+int64(len(data)))%align
	if end <= start {
		return write(off, data)
	}
	if !bytes.Equal(buf.previous[start:end], data[start:end]) {
		// Discard-only streams may consume metadata but never earn credit.
		if buf.punchRemaining < end-start {
			if err := buf.window.Check(dst.Name()); err != nil {
				return err
			}
			buf.punchRemaining = 8 << 20
		}
		buf.punchRemaining -= end - start
		punch := buf.punch
		if punch == nil {
			punch = unix.Fallocate
		}
		if err := punch(int(dst.Fd()), unix.FALLOC_FL_PUNCH_HOLE|unix.FALLOC_FL_KEEP_SIZE, off+start, end-start); err != nil {
			if errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.ENOSYS) {
				return write(off, data)
			}
			return err
		}
		stat.Punched += end - start
	}
	if start != 0 {
		if err := write(off, data[:start]); err != nil {
			return err
		}
	}
	if end < int64(len(data)) {
		return write(off+end, data[end:])
	}
	return nil
}
