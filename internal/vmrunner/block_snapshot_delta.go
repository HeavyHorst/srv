package vmrunner

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"srv/internal/diskhash"
	"srv/internal/storage"
)

// Both decoders check bounds, but Btrfs may revisit earlier offsets or
// report changes within a previous range. Expand and merge in place,
// reading even left_only extents from the fixed snapshot: a discarded thin
// chunk may share a verification block with unchanged, nonzero data.
func offsiteRanges(ranges []backupRange, size int64) []backupRange {
	const block = diskhash.BlockSize
	slices.SortFunc(ranges, func(a, b backupRange) int { return cmp.Compare(a.Offset, b.Offset) })
	out := ranges[:0]
	for _, r := range ranges {
		// HA backing devices include DRBD metadata beyond the guest disk.
		// Clip before rounding so metadata alone never triggers a guest read.
		if r.Offset >= size {
			break // sorted by offset
		}
		start := r.Offset / block * block
		end := r.Offset + min(max(r.Length, -r.Length), size-r.Offset)
		if rem := end % block; rem != 0 {
			end += min(block-rem, size-end)
		}
		if n := len(out); n > 0 && start <= out[n-1].Offset+out[n-1].Length {
			out[n-1].Length = max(out[n-1].Length, end-out[n-1].Offset)
		} else {
			out = append(out, backupRange{start, end - start})
		}
	}
	return out
}

// DM reports the held metadata root, not an owner. Root "-" records an
// uncertain operation and never authorizes release. Only a successful reserve
// can publish a numeric proof. Callers hold the inherited registry lock.
type metadataReservation struct {
	Pool, Metadata, Mapper, Root string
}

func (p thinPool) reservation(ctx context.Context) (metadataReservation, error) {
	target, meta := p.mapper+"-tpool", p.mapper+"_tmeta"
	for name, expected := range map[string]string{target: p.uuid + "-tpool", meta: p.metadataUUID} {
		id, err := blockCommand(ctx, "dmsetup", "info", "-c", "--noheadings", "-o", "uuid", name)
		if err != nil || id != expected && !(name == meta && id == expected+"-tmeta") {
			return metadataReservation{}, fmt.Errorf("cannot verify mapper %s", name)
		}
	}
	status, err := blockCommand(ctx, "dmsetup", "status", "--noflush", target)
	if err != nil {
		return metadataReservation{}, err
	}
	// start length thin-pool transaction metadata-used/total data-used/total held-root ...
	f := strings.Fields(status)
	if len(f) < 8 || strings.Contains(status, "\n") || f[0] != "0" || f[2] != "thin-pool" {
		return metadataReservation{}, fmt.Errorf("invalid thin pool status for %s", target)
	}
	if root, err := strconv.ParseUint(f[6], 10, 64); f[6] != "-" && (err != nil || root == 0) {
		return metadataReservation{}, fmt.Errorf("invalid held metadata root for %s", target)
	}
	return metadataReservation{p.uuid, p.metadataUUID, p.mapper, f[6]}, nil
}

func (p thinPool) reservationPath(dir string) string {
	return filepath.Join(dir, "metadata-"+p.uuid+".json")
}

func (p thinPool) recoverReservation(ctx context.Context, dir string) error {
	path := p.reservationPath(dir)
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var owned metadataReservation
	if err := json.Unmarshal(b, &owned); err != nil {
		return err
	}
	canonical, err := json.Marshal(owned)
	if err != nil || !bytes.Equal(b, canonical) {
		return fmt.Errorf("invalid metadata reservation on %s", p.mapper)
	}
	return p.releaseReservation(ctx, dir, owned, true)
}

func (p thinPool) releaseReservation(ctx context.Context, dir string, owned metadataReservation, recovering bool) error {
	current, err := p.reservation(ctx)
	if err != nil {
		return fmt.Errorf("cannot verify metadata reservation on %s: %w", p.mapper, err)
	}
	if recovering && current.Root == "-" {
		owned.Root = "-"
	}
	if owned != current {
		return fmt.Errorf("ambiguous metadata reservation on %s (held root %s); inspect %s and verify ownership manually", p.mapper, current.Root, p.reservationPath(dir))
	}
	path := p.reservationPath(dir)
	if current.Root != "-" {
		// Replace the proof durably BEFORE release. Even if DM reuses the
		// same root, recovery must report the hold, not release it again.
		owned.Root = "-"
		if err := atomicColdJSON(path, owned, 0600); err != nil {
			return err
		}
		if _, err := blockCommand(context.WithoutCancel(ctx), "dmsetup", "message", p.mapper+"-tpool", "0", "release_metadata_snap"); err != nil {
			return fmt.Errorf("cannot confirm metadata snapshot release on %s; inspect %s: %w", p.mapper, path, err)
		}
	}
	if err := os.Remove(path); err != nil {
		return err
	}
	return syncDirectory(dir)
}

func (p thinPool) delta(ctx context.Context, dir string, left, right backupRef, probe *backupProbe) ([]backupRange, bool, error) {
	if err := p.recoverReservation(ctx, dir); err != nil {
		return nil, false, err
	}
	before, err := p.reservation(ctx)
	if err != nil || before.Root != "-" {
		return nil, false, nil
	}
	if err := atomicColdJSON(p.reservationPath(dir), before, 0600); err != nil {
		return nil, false, err
	}
	cleanup := context.WithoutCancel(ctx)
	if _, err := blockCommand(ctx, "dmsetup", "message", p.mapper+"-tpool", "0", "reserve_metadata_snap"); err != nil {
		// The message may have taken effect despite the command failure.
		return nil, false, p.recoverReservation(cleanup, dir)
	}
	owned, err := p.reservation(cleanup)
	if err != nil || owned.Root == "-" {
		return nil, false, fmt.Errorf("cannot confirm metadata reservation on %s", p.mapper)
	}
	if err := atomicColdJSON(p.reservationPath(dir), owned, 0600); err != nil {
		// A failed directory sync may have published the marker.
		return nil, false, errors.Join(err, p.releaseReservation(cleanup, dir, owned, false))
	}
	stop := probe.startDelta()
	ranges, ok, err := p.runDelta(ctx, left, right)
	stop()
	if releaseErr := p.releaseReservation(cleanup, dir, owned, false); releaseErr != nil {
		return nil, false, releaseErr
	}
	return ranges, ok, err
}

func (p thinPool) runDelta(ctx context.Context, left, right backupRef) ([]backupRange, bool, error) {
	// Wait for the metadata reader itself, including on monitor cancellation.
	// A shell waiter could exit while the reader still uses the held root.
	cmd := exec.CommandContext(ctx, "thin_delta", "--metadata-snap", "--thin1", strconv.FormatInt(left.ThinID, 10), "--thin2", strconv.FormatInt(right.ThinID, 10), "/dev/mapper/"+p.mapper+"_tmeta")
	if errors.Is(cmd.Err, exec.ErrNotFound) {
		return nil, false, ctx.Err()
	}
	storage.InheritLocks(ctx, cmd)
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, false, err
	}
	if err := cmd.Start(); err != nil {
		return nil, false, err
	}
	ranges, ok := parseThinDelta(out, p.chunk, right.Size, left.ThinID, right.ThinID)
	// Drain ignored/oversized output before releasing the reservation.
	_, _ = io.Copy(io.Discard, out)
	if err := cmd.Wait(); err != nil {
		return nil, false, ctx.Err()
	}
	return ranges, ok, ctx.Err()
}

// Accept only the compact thin_delta format. Unknown versions are a full
// read, as are malformed, truncated and excessively fragmented reports.
var (
	deltaHeader = regexp.MustCompile(`^<superblock uuid="[^"]*" time="[0-9]+" transaction="[0-9]+" data_block_size="([0-9]+)" nr_data_blocks="[0-9]+"( metadata_snap="[0-9]+")?>$`)
	deltaExtent = regexp.MustCompile(`^<(same|different|left_only|right_only) begin="([0-9]+)" length="([0-9]+)"/>$`)
)

func parseThinDelta(r io.Reader, chunk, size, left, right int64) ([]backupRange, bool) {
	s := bufio.NewScanner(r)
	next := func() string {
		if !s.Scan() {
			return ""
		}
		return strings.TrimSpace(s.Text())
	}
	header := deltaHeader.FindStringSubmatch(next())
	if size <= 0 || chunk <= 0 || chunk%512 != 0 || header == nil || header[1] != strconv.FormatInt(chunk/512, 10) || next() != fmt.Sprintf(`<diff left="%d" right="%d">`, left, right) {
		return nil, false
	}
	blocks := (size-1)/chunk + 1
	var end int64
	var ranges []backupRange
	for {
		line := next()
		if line == "</diff>" {
			if next() != "</superblock>" || s.Scan() || s.Err() != nil {
				return nil, false
			}
			return ranges, true
		}
		fields := deltaExtent.FindStringSubmatch(line)
		if fields == nil || len(ranges) >= 1<<20 {
			return nil, false
		}
		start, e1 := strconv.ParseInt(fields[2], 10, 64)
		length, e2 := strconv.ParseInt(fields[3], 10, 64)
		if e1 != nil || e2 != nil || start < end || length <= 0 || length > blocks-start {
			return nil, false
		}
		end = start + length
		if fields[1] == "same" {
			continue
		}
		limit := size
		if end < blocks {
			limit = end * chunk
		}
		offset := start * chunk
		// Managed thin LVs have no external origin; the pool's zeroing
		// policy was verified before comparing. Old-only means discarded.
		n := limit - offset
		if fields[1] == "left_only" {
			n = -n
		}
		ranges = append(ranges, backupRange{offset, n})
	}
}
