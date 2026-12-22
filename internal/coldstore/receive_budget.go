package coldstore

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"path/filepath"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"
	"srv/internal/diskhash"
	"srv/internal/storage"
)

// Policy margins, not estimates of actual Btrfs metadata consumption. Keep
// space for staging/publication plus a cumulative allowance for fragmentation.
const (
	receiveMetadata = storage.PackMetadataBytes
	commandMetadata = 4 << 10
)

type receiveBudgetKey struct{}
type receiveParentKey struct{}

type receiveBudget struct {
	stats                   *ReceiveStats
	root                    string
	size, overhead, pending int64
	block, data             uint64
	check                   func(string, int64) error
}

// ReceiveStats counts rounded writes, clones and partial punch blocks.
// Read it only after the receive pipeline has joined.
type ReceiveStats struct {
	Charged, MinFree int64
}

func PackReceiveStats(ctx context.Context) *ReceiveStats {
	b, _ := ctx.Value(receiveBudgetKey{}).(receiveBudget)
	return b.stats
}

// WithReceiveBudget opts local pack receives into strict v1/v2 admission. The
// caller holds payload admission throughout receive and supplies the logical
// pack length and additional space for the index and its temporary copy.
func WithReceiveBudget(ctx context.Context, root string, size, extra int64) (context.Context, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !filepath.IsAbs(root) || filepath.Clean(root) != root || size <= 0 || extra < 0 || extra > math.MaxInt64-receiveMetadata {
		return nil, errors.New("invalid pack receive budget")
	}
	stats := &ReceiveStats{MinFree: math.MaxInt64}
	b := receiveBudget{root: root, size: size, overhead: extra + receiveMetadata, stats: stats}
	b.check = func(path string, payload int64) error {
		free, err := storage.AvailableDiskSpace(path)
		if err != nil {
			return err
		}
		stats.MinFree = min(stats.MinFree, free)
		return storage.CheckAvailableSpace(free, payload)
	}
	if err := b.check(root, b.overhead); err != nil {
		return nil, err
	}
	var fs unix.Statfs_t
	if err := unix.Statfs(root, &fs); err != nil {
		return nil, err
	}
	if fs.Bsize <= 0 || fs.Bsize > 64<<10 {
		return nil, errors.New("invalid receive filesystem block size")
	}
	b.block = uint64(fs.Bsize)
	return context.WithValue(ctx, receiveBudgetKey{}, b), nil
}

// WithReceiveParent binds a non-indexed pre-copy stream to its previous
// object without recording a permanent Object.Parent dependency. Indexed
// streams already carry this binding in IndexSpec.Previous.
func WithReceiveParent(ctx context.Context, previous string) context.Context {
	return context.WithValue(ctx, receiveParentKey{}, previous)
}

func (s server) receiveDecoder(ctx context.Context, o Object, spec *IndexSpec, compression string) (*deltaState, error) {
	b, ok := ctx.Value(receiveBudgetKey{}).(receiveBudget)
	if !ok {
		return nil, nil
	}
	if b.root != s.root || b.size != o.Size || compression != "" || s.forcedOperation != "" {
		return nil, errors.New("pack receive budget mismatch")
	}
	previous := o.Parent
	if spec != nil {
		previous = spec.Previous
		n, err := diskhash.Size(spec.Disks)
		if err != nil || n > (b.overhead-receiveMetadata)/2 {
			return nil, errors.New("insufficient pack index reservation")
		}
	}
	if id, ok := ctx.Value(receiveParentKey{}).(string); ok {
		if (spec != nil || previous != "") && id != previous {
			return nil, errors.New("conflicting pack parent")
		}
		previous = id
	}
	d := &deltaState{child: uuid.MustParse(o.UUID), size: uint64(o.Size), receive: &b}
	if previous != "" {
		if !validID(previous) || previous == o.ID {
			return nil, errors.New("invalid pack parent")
		}
		prior, err := s.stat(ctx, previous)
		if err != nil {
			return nil, fmt.Errorf("pack parent: %w", err)
		}
		if prior.Size != o.Size || prior.UUID == o.UUID || spec != nil && prior.BlockHash != spec.ParentHash {
			return nil, errors.New("pack parent mismatch")
		}
		d.parent, d.current = uuid.MustParse(prior.UUID), d.size
	}
	return d, b.check(b.root, b.overhead)
}

// Run inside the normal metered pipeline relay, so a failed helper can still
// interrupt the original RPC reader. Never infer completion from pipe writes
// or statfs changes: even already visible allocations remain charged here.
func (d *deltaState) forward(ctx context.Context, src io.Reader, dst io.Writer) error {
	b := d.receive
	return d.read(bufio.NewReaderSize(contextReader{ctx, src}, 64<<10), func(frame []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if d.childTrans != 0 { // stream header carries no operation
			remaining := math.MaxInt64 - b.overhead - b.pending
			if remaining < commandMetadata || b.data > uint64(remaining-commandMetadata) {
				return errors.New("pack receive budget overflow")
			}
			b.pending += commandMetadata + int64(b.data)
			if b.stats != nil {
				b.stats.Charged += int64(b.data)
			}
			b.data = 0
			if err := b.check(b.root, b.overhead+b.pending); err != nil {
				return fmt.Errorf("pack receive: %w", err)
			}
		}
		n, err := dst.Write(frame)
		if n != len(frame) && err == nil {
			return io.ErrShortWrite
		}
		return err
	})
}
