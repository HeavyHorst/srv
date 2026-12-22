package coldstore

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"
	"srv/internal/diskhash"
	"srv/internal/storage"
	"srv/internal/transfer"
)

// LocalDelta compares two already verified, pinned read-only disk subvolumes
// containing only rootfs.img with identical geometry. The caller must keep both
// paths pinned throughout. Never use a peer's stream as this evidence.
func LocalDelta(ctx context.Context, parentPath, childPath, parentUUID, childUUID string, size int64) ([]diskhash.Range, int64, error) {
	if filepath.Base(parentPath) != "disk" || filepath.Base(childPath) != "disk" || parentPath == childPath ||
		!validID(parentUUID) || !validID(childUUID) || parentUUID == childUUID || size <= 0 {
		return nil, 0, errors.New("invalid local delta inputs")
	}
	var images [2]*os.File
	var before [2]unix.Stat_t
	for i, path := range []string{parentPath, childPath} {
		if !filepath.IsAbs(path) || filepath.Clean(path) != path {
			return nil, 0, errors.New("invalid local delta path")
		}
		f, err := storage.OpenNoSymlinks(filepath.Join(path, "rootfs.img"), unix.O_RDONLY|unix.O_NONBLOCK)
		if err != nil {
			return nil, 0, err
		}
		defer f.Close()
		if err := unix.Fstat(int(f.Fd()), &before[i]); err != nil {
			return nil, 0, err
		}
		if before[i].Mode&unix.S_IFMT != unix.S_IFREG || before[i].Size != size {
			return nil, 0, errors.New("invalid local delta image")
		}
		images[i] = f
	}
	cmd := exec.CommandContext(ctx, "btrfs", "send", "--proto", "2", "--no-data", "-p", parentPath, "--", childPath)
	storage.InheritLocks(ctx, cmd)
	var stderr limitBuffer
	cmd.Stderr = &stderr
	cmd.WaitDelay = time.Second
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, 0, err
	}
	if err := cmd.Start(); err != nil {
		return nil, 0, err
	}
	stop := context.AfterFunc(ctx, func() { pipe.Close() })
	defer stop()
	r := transfer.Reader(ctx, pipe, transfer.Read, "")
	d := deltaState{parent: uuid.MustParse(parentUUID), child: uuid.MustParse(childUUID), size: uint64(size), current: uint64(size), image: images[1]}
	ranges, n, decodeErr := d.decodeDelta(r)
	if decodeErr != nil {
		pipe.Close()
		_ = cmd.Process.Kill()
	}
	waitErr := cmd.Wait()
	if ctx.Err() != nil {
		return nil, n, ctx.Err()
	}
	if err := errors.Join(decodeErr, waitErr); err != nil {
		return nil, n, fmt.Errorf("local btrfs send: %w: %s", err, stderr.String())
	}
	ranges, err = filterHoles(ctx, images, ranges, size)
	if err != nil {
		return nil, n, err
	}
	// ENXIO proves a trailing hole only while the pinned EOF is unchanged.
	for i, old := range before {
		var now unix.Stat_t
		if err := unix.Lstat(images[i].Name(), &now); err != nil {
			return nil, n, err
		}
		if old.Dev != now.Dev || old.Ino != now.Ino || old.Size != now.Size || old.Ctim != now.Ctim || old.Mtim != now.Mtim {
			return nil, n, errors.New("local delta image changed")
		}
	}
	return ranges, n, nil
}

func nextData(f *os.File, pos, size int64) (int64, error) {
	off, err := f.Seek(pos, unix.SEEK_DATA)
	if errors.Is(err, unix.ENXIO) {
		return size, nil // no data through EOF on the pinned image
	}
	if err != nil {
		return 0, err
	}
	if off < pos || off >= size {
		return 0, errors.New("invalid local delta data extent")
	}
	return off, nil
}

// Skip only hash blocks wholly sparse in BOTH images. A hole in the child
// alone could be a discard. Bound work even for overlapping, fragmented
// ranges; if seeking is unavailable or too costly, retain the original marks.
func filterHoles(ctx context.Context, images [2]*os.File, ranges []diskhash.Range, size int64) ([]diskhash.Range, error) {
	const block = diskhash.BlockSize
	var out deltaState
	remaining := deltaMaxRanges
	for _, r := range ranges {
		end := r.Offset + r.Length
		for pos := r.Offset - r.Offset%block; pos < end; {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if remaining == 0 {
				return ranges, nil
			}
			remaining--
			data := size
			var source *os.File
			for _, f := range images {
				next, err := nextData(f, pos, size)
				if err != nil {
					return ranges, nil
				}
				if next < data {
					data, source = next, f
				}
			}
			start := data - data%block
			if source == nil || start >= end {
				break
			}
			pos = start + min(block, size-start)
			if pos < end {
				hole, err := source.Seek(data, unix.SEEK_HOLE)
				if err != nil || hole <= data || hole > size {
					return ranges, nil
				}
				pos = hole
				if rem := hole % block; rem != 0 {
					pos += min(block-rem, size-hole)
				}
			}
			if !out.mark(uint64(max(start, r.Offset)), uint64(min(pos, end))) {
				return ranges, nil
			}
		}
	}
	return out.ranges, nil
}

// Linux fs/btrfs/send.h. The command length excludes its header.
const (
	deltaHeader    = "btrfs-stream\x00\x01\x00\x00\x00"
	deltaHeaderV2  = "btrfs-stream\x00\x02\x00\x00\x00"
	deltaMaxRanges = 1 << 18

	deltaSubvol    = 1
	deltaSnapshot  = 2
	deltaMkfile    = 3
	deltaRename    = 9
	deltaWrite     = 15
	deltaClone     = 16
	deltaTruncate  = 17
	deltaChmod     = 18
	deltaChown     = 19
	deltaUtimes    = 20
	deltaEnd       = 21
	deltaUpdate    = 22
	deltaFallocate = 23
	deltaFileattr  = 24

	aUUID          = 1
	aTrans         = 2
	aIno           = 3
	aSize          = 4
	aMode          = 5
	aUID           = 6
	aGID           = 7
	aCtime         = 9
	aMtime         = 10
	aAtime         = 11
	aOtime         = 12
	aPath          = 15
	aPathTo        = 16
	aOffset        = 18
	aData          = 19
	aCloneUUID     = 20
	aCloneTrans    = 21
	aClonePath     = 22
	aCloneOffset   = 23
	aCloneLen      = 24
	aFallocateMode = 25
	aFileattr      = 26
)

var deltaCRC = crc32.MakeTable(crc32.Castagnoli)

type deltaAttrs [aFileattr + 1][]byte

// Require exactly the listed TLVs, in any order. Values borrow the command
// buffer; no allocations or copies proportional to the number of writes.
func (a *deltaAttrs) parse(b []byte, v2 bool, required ...int) bool {
	count := 0
	for len(b) > 0 {
		if len(b) < 2 {
			return false
		}
		id := binary.LittleEndian.Uint16(b)
		b = b[2:]
		// DATA in v2 has no length field and consumes the command tail.
		n := len(b)
		if !v2 || id != aData {
			if len(b) < 2 {
				return false
			}
			n = int(binary.LittleEndian.Uint16(b))
			b = b[2:]
		}
		if int(id) >= len(a) || a[id] != nil || n > len(b) {
			return false
		}
		switch id {
		case aPath, aPathTo, aClonePath, aData:
		case aUUID, aCloneUUID:
			if n != 16 {
				return false
			}
		case aFallocateMode:
			if n != 4 {
				return false
			}
		case aAtime, aMtime, aCtime, aOtime:
			if n != 12 {
				return false
			}
		default:
			if n != 8 {
				return false
			}
		}
		a[id], b = b[:n], b[n:]
		count++
	}
	for _, id := range required {
		if a[id] == nil {
			return false
		}
	}
	return count == len(required)
}

func (a *deltaAttrs) number(id int) uint64 { return binary.LittleEndian.Uint64(a[id]) }

type deltaState struct {
	parent, child           uuid.UUID
	parentTrans, childTrans uint64
	size, current           uint64
	ranges                  []diskhash.Range
	receive                 *receiveBudget
	created                 string
	v2                      bool
	image                   *os.File // local child only
}

// Linux send creates a new inode under an orphan name before renaming it.
var orphanName = regexp.MustCompile(`^o[0-9]+-[0-9]+-[0-9]+$`)

func (d *deltaState) apply(cmd uint16, b []byte) bool {
	var a deltaAttrs
	parse := func(ids ...int) bool { return a.parse(b, d.v2, ids...) }
	full := d.receive != nil && d.parent == uuid.Nil
	if d.childTrans == 0 {
		if full {
			if cmd != deltaSubvol || !parse(aPath, aUUID, aTrans) || string(a[aPath]) != "disk" || uuid.UUID(a[aUUID]) != d.child {
				return false
			}
			d.childTrans = a.number(aTrans)
			return d.childTrans != 0
		}
		if cmd != deltaSnapshot || !parse(aPath, aUUID, aTrans, aCloneUUID, aCloneTrans) ||
			string(a[aPath]) != "disk" || uuid.UUID(a[aUUID]) != d.child || uuid.UUID(a[aCloneUUID]) != d.parent {
			return false
		}
		d.parentTrans, d.childTrans = a.number(aCloneTrans), a.number(aTrans)
		return d.parentTrans != 0 && d.childTrans != 0
	}
	const image = "rootfs.img"
	if full && d.created != image {
		switch cmd {
		case deltaMkfile:
			if d.created != "" || !parse(aPath, aIno) || a.number(aIno) == 0 || len(a[aPath]) > 255 {
				return false
			}
			d.created = string(a[aPath])
			return d.created == image || orphanName.MatchString(d.created)
		case deltaRename:
			if d.created == "" || !parse(aPath, aPathTo) || string(a[aPath]) != d.created || string(a[aPathTo]) != image {
				return false
			}
			d.created = image
			return true
		case deltaChmod, deltaChown, deltaUtimes, deltaFileattr:
			// Root metadata may precede file creation.
		default:
			return false
		}
	}
	var offset, length uint64
	switch cmd {
	case deltaEnd:
		return len(b) == 0 && d.current == d.size
	case deltaChmod, deltaChown, deltaUtimes, deltaFileattr:
		// Local file attributes cannot affect content. Don't let a received
		// stream set arbitrary inode flags (e.g. immutable or append-only).
		valid := cmd == deltaChmod && parse(aPath, aMode) ||
			cmd == deltaChown && parse(aPath, aUID, aGID) ||
			cmd == deltaUtimes && !d.v2 && parse(aPath, aAtime, aMtime, aCtime) ||
			cmd == deltaUtimes && d.v2 && parse(aPath, aAtime, aMtime, aCtime, aOtime) ||
			cmd == deltaFileattr && d.v2 && parse(aPath, aFileattr) && (d.receive == nil || a.number(aFileattr) == 0)
		return valid && (len(a[aPath]) == 0 || string(a[aPath]) == image && (!full || d.created == image))
	case deltaUpdate:
		if !d.v2 || d.receive != nil || !parse(aPath, aOffset, aSize) {
			return false
		}
		offset, length = a.number(aOffset), a.number(aSize)
	case deltaFallocate:
		if !d.v2 || !parse(aPath, aOffset, aSize, aFallocateMode) ||
			binary.LittleEndian.Uint32(a[aFallocateMode]) != unix.FALLOC_FL_PUNCH_HOLE|unix.FALLOC_FL_KEEP_SIZE {
			return false
		}
		offset, length = a.number(aOffset), a.number(aSize)
	case deltaTruncate:
		if !parse(aPath, aSize) || string(a[aPath]) != image || a.number(aSize) > d.size {
			return false
		}
		old := d.current
		d.current = a.number(aSize)
		if d.receive != nil {
			// Extension is sparse. Shrinking may COW the final partial block.
			if d.current < old && d.current%d.receive.block != 0 {
				d.receive.data = d.receive.block
			}
			return true
		}
		// A later extension cannot restore the removed parent bytes.
		return d.mark(min(old, d.current), max(old, d.current))
	case deltaWrite:
		// v1 sends punched holes as writes of zeros, not FALLOCATE.
		if !parse(aPath, aOffset, aData) {
			return false
		}
		offset, length = a.number(aOffset), uint64(len(a[aData]))
	case deltaClone:
		if !parse(aPath, aOffset, aCloneLen, aCloneUUID, aCloneTrans, aClonePath, aCloneOffset) || string(a[aClonePath]) != image {
			return false
		}
		offset, length = a.number(aOffset), a.number(aCloneLen)
		source, trans := uuid.UUID(a[aCloneUUID]), a.number(aCloneTrans)
		var limit uint64
		switch {
		case !full && source == d.parent && trans == d.parentTrans:
			limit = d.size
		case source == d.child && trans == d.childTrans:
			limit = d.current
		default:
			return false
		}
		if length > limit || a.number(aCloneOffset) > limit-length {
			return false
		}
		// The pinned parent proves these bytes identical. Don't erase any
		// previous marks, or exempt a wire clone from receive accounting.
		if d.receive == nil && source == d.parent && a.number(aCloneOffset) == offset && offset+length <= d.current {
			return string(a[aPath]) == image && length != 0
		}
	default:
		// Includes file replacement and encoded writes.
		return false
	}
	if string(a[aPath]) != image || length > d.size || offset > d.size-length {
		return false
	}
	// Linux send_update_extent takes u32 len, even for explicit hole items
	// on older filesystems. Regular data extents are capped at 128 MiB.
	// Exact multiples of 4 GiB wrap to zero. Accept those only when the
	// pinned child proves a sufficiently long hole, and mark all of it.
	if cmd == deltaUpdate && d.size-offset-length >= 1<<32 {
		if d.image == nil {
			return false
		}
		next, err := nextData(d.image, int64(offset), int64(d.size))
		if err != nil {
			return false
		}
		if length == 0 {
			return uint64(next)-offset >= 1<<32 && d.mark(offset, uint64(next))
		}
		if uint64(next)-offset >= length+1<<32 && !d.mark(offset, uint64(next)) {
			return false
		}
	}
	if length == 0 {
		return false
	}
	if cmd == deltaFallocate {
		// KEEP_SIZE never extends the file. Fully punched blocks earn no
		// credit; partial edge blocks can each require a COW allocation.
		end := offset + length
		if d.receive == nil {
			return d.mark(offset, end)
		}
		block := d.receive.block
		if offset%block != 0 {
			d.receive.data = block
		}
		if end%block != 0 && (offset%block == 0 || offset/block != end/block) {
			d.receive.data += block
		}
		return true
	}
	start := min(offset, d.current) // include a sparse extension after truncate
	d.current = max(d.current, offset+length)
	if d.receive != nil {
		// Charge every touched block, even for clones and repeated zero writes.
		block := d.receive.block
		d.receive.data = ((offset+length-1)/block - offset/block + 1) * block
		return true
	}
	return d.mark(start, offset+length)
}

func (d *deltaState) mark(start, end uint64) bool {
	if start == end {
		return true
	}
	if n := len(d.ranges); n > 0 {
		last := &d.ranges[n-1]
		if int64(start) <= last.Offset+last.Length && int64(end) >= last.Offset {
			hi := max(int64(end), last.Offset+last.Length)
			last.Offset = min(last.Offset, int64(start))
			last.Length = hi - last.Offset
			return true
		}
	}
	if len(d.ranges) >= deltaMaxRanges {
		return false
	}
	d.ranges = append(d.ranges, diskhash.Range{Offset: int64(start), Length: int64(end - start)})
	return true
}

func (d *deltaState) decodeDelta(src io.Reader) ([]diskhash.Range, int64, error) {
	// Allow even a dense rewrite plus framing, but bound malformed streams
	// independently of how many writes coalesce into one interval.
	const slack = 1 << 20
	limit := 2*min(int64(d.size), (math.MaxInt64-slack)/2) + slack
	lr := &io.LimitedReader{R: src, N: limit}
	r := bufio.NewReaderSize(lr, 64<<10)
	err := d.read(r, nil)
	if err != nil || lr.N == 0 {
		if err == nil {
			err = errors.New("delta stream limit reached")
		}
		return nil, limit - lr.N, err
	}
	return d.ranges, limit - lr.N, nil
}

func (d *deltaState) read(r *bufio.Reader, forward func([]byte) error) error {
	// v2: ALIGN(16 KiB + 128 KiB, PAGE_SIZE), up to 64 KiB pages.
	buf := make([]byte, 192<<10)
	if _, err := io.ReadFull(r, buf[:len(deltaHeader)]); err != nil {
		return err
	}
	switch string(buf[:len(deltaHeader)]) {
	case deltaHeader:
		if d.image != nil {
			return errors.New("local --no-data requires btrfs send v2")
		}
		buf = buf[:64<<10]
	case deltaHeaderV2:
		d.v2 = true
	default:
		return errors.New("expected btrfs send v1 or v2")
	}
	if forward != nil {
		if err := forward(buf[:len(deltaHeader)]); err != nil {
			return err
		}
	}
	const header = 10
	for {
		if _, err := io.ReadFull(r, buf[:header]); err != nil {
			return err
		}
		n := binary.LittleEndian.Uint32(buf)
		if n > uint32(len(buf)-header) {
			return errors.New("oversized delta command")
		}
		cmd := binary.LittleEndian.Uint16(buf[4:])
		want := binary.LittleEndian.Uint32(buf[6:])
		clear(buf[6:header])
		if _, err := io.ReadFull(r, buf[header:header+n]); err != nil {
			return err
		}
		// Kernel crc32c starts at zero and does not complement the result.
		if ^crc32.Update(^uint32(0), deltaCRC, buf[:header+n]) != want {
			return errors.New("delta checksum mismatch")
		}
		if !d.apply(cmd, buf[header:header+n]) {
			return fmt.Errorf("invalid or unsupported delta command %d", cmd)
		}
		if cmd == deltaEnd {
			if _, err := r.ReadByte(); err != io.EOF {
				return errors.New("expected EOF after delta END")
			}
		}
		if forward != nil {
			binary.LittleEndian.PutUint32(buf[6:], want)
			if err := forward(buf[:header+n]); err != nil {
				return err
			}
		}
		if cmd == deltaEnd {
			return nil
		}
	}
}
