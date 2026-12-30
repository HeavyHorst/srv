package vmrunner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"

	"golang.org/x/sys/unix"
	"srv/internal/diskhash"
	"srv/internal/storage"
	"srv/internal/transfer"
)

type HADataResult struct {
	Digest string       `json:"digest"`
	Disks  []HADataDisk `json:"disks"`
}

type HADataDisk struct {
	ID            string `json:"id"`
	ReadBytes     int64  `json:"read_bytes"`
	WrittenBytes  int64  `json:"written_bytes"`
	VerifiedBytes int64  `json:"verified_bytes"`
}

// A verified round has one common index: the independently computed target
// digest must match the source before we publish it. Only the outer journal
// can authorize its reuse (no intervening dirty round or loss of exclusivity).
type haRoundProof struct {
	Binding, Digest string
	Sequences       []uint64
	Images          []imageRef
	Thin            []backupRef
	Checksum        string
}

func (p haRoundProof) checksum() string {
	p.Checksum = ""
	b, _ := json.Marshal(p)
	return receiptKey(string(b))
}

func haRoundBinding(q HARequest, generation string) (string, error) {
	if !canonicalColdUUID(generation) || q.Action != "precopy-reserve" || q.validatePreCopy(q.Set.Source) != nil || q.PreCopy.Direction != "enable" {
		return "", errors.New("invalid HA enable round")
	}
	b, err := json.Marshal(q)
	return receiptKey("ha-round-v1:" + generation + ":" + string(b)), err
}

func haRoundPath(dir, generation string) string {
	return filepath.Join(dir, "round-"+generation)
}

func loadHARound(path, binding string, layout []diskhash.Disk, sequences []uint64) (haRoundProof, []byte, error) {
	var p haRoundProof
	owner, err := readBackupFile(path + ".owner")
	if err != nil || string(owner) != `"`+binding+`"` {
		return p, nil, errors.Join(err, errors.New("HA round parent ownership mismatch"))
	}
	b, err := readBackupFile(path + ".verified")
	if err != nil || json.Unmarshal(b, &p) != nil || p.Binding != binding || p.Checksum != p.checksum() ||
		len(p.Images) != len(layout) || len(p.Thin) != len(layout) || !slices.Equal(p.Sequences, sequences) {
		return p, nil, errors.Join(err, errors.New("unverified or mismatched HA round parent"))
	}
	n, err := diskhash.Size(layout)
	if err != nil {
		return p, nil, err
	}
	f, err := storage.OpenNoSymlinks(path+".index", unix.O_RDONLY|unix.O_NONBLOCK)
	if err != nil {
		return p, nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() != n {
		return p, nil, errors.New("invalid HA parent index size")
	}
	index, err := io.ReadAll(io.LimitReader(f, n+1))
	if err != nil {
		return p, nil, err
	}
	if digest, err := diskhash.Digest(layout, bytes.NewReader(index)); err != nil || digest != p.Digest {
		return p, nil, errors.New("HA parent index digest mismatch")
	}
	return p, index, nil
}

// The caller owns all target pins and the name/resource locks. After dirty
// publication a failure leaves the candidate for releaseHARound, never for
// resumption. The check callback covers both the VM and the whole DRBD set.
func (s *Server) copyHARound(ctx context.Context, q HARequest, dir string, state haRoundJournal, targets []haCopyFile, check func(context.Context) error) (HADataResult, error) {
	parent, generation := state.Parent, state.Candidate
	mark := func(string) {}
	if state.Final != nil {
		mark = s.haTimer(generation, "final-copy")
	}
	var empty HADataResult
	layout, err := haCopyLayout(q)
	if err != nil {
		return empty, err
	}
	binding, err := haRoundBinding(q, generation)
	if err != nil || generation == parent || len(targets) != len(layout) || check == nil {
		return empty, errors.New("invalid HA copy round")
	}
	if err := check(ctx); err != nil {
		return empty, err
	}
	proof := haRoundProof{Binding: binding, Images: make([]imageRef, len(layout)), Thin: make([]backupRef, len(layout))}
	for _, t := range targets {
		if t.file == nil || t.seq == 0 || slices.Contains(proof.Sequences, t.seq) {
			return empty, errors.New("missing or duplicate HA target pin")
		}
		proof.Sequences = append(proof.Sequences, t.seq)
	}
	var old haRoundProof
	var index []byte
	if parent != "" {
		key, err := haRoundBinding(q, parent)
		if err != nil {
			return empty, err
		}
		old, index, err = loadHARound(haRoundPath(dir, parent), key, layout, proof.Sequences)
		if err != nil {
			return empty, err
		}
		if old.Digest != state.Digest {
			return empty, errors.New("HA parent differs from confirmed round")
		}
	}
	path := haRoundPath(dir, generation)
	if _, err := os.Lstat(path + ".owner"); !errors.Is(err, os.ErrNotExist) {
		return empty, errors.New("reused HA round generation")
	}
	leave, err := s.receives.Enter(nil)
	if err != nil {
		return empty, err
	}
	defer leave()
	stopped := state.Final != nil
	acquire := storage.AcquirePayload
	if stopped {
		acquire = storage.TryPayload
	}
	ctx, unlock, err := acquire(ctx, filepath.Dir(s.config.InstancesDir))
	if err != nil {
		return empty, err
	}
	defer unlock()
	n, _ := diskhash.Size(layout)
	if err := storage.CheckDiskSpace(dir, 2*n+storage.PackMetadataBytes); err != nil {
		return empty, err
	}
	// Admission refusal must leave the confirmed parent retryable. Persist
	// the candidate before any mutation, but never an unverified receipt.
	state.Final = nil
	if err := atomicColdJSON(filepath.Join(dir, "copy-v1.json"), state, 0600); err != nil {
		return empty, err
	}
	// Keep independent evidence of the last attempted generation even
	// across interrupted release of the owner and its snapshot references.
	if err := atomicColdJSON(filepath.Join(dir, "copy-intent.json"), generation, 0600); err != nil {
		return empty, err
	}
	if err := atomicColdJSON(path+".owner", binding, 0600); err != nil {
		return empty, err
	}
	f, err := os.OpenFile(path+".index", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return empty, err
	}
	sources := haRoundSources{files: make([]haCopyFile, len(q.Disks)), origins: state.Origins, stopped: stopped}
	defer closeHACopyFiles(sources.files)
	result, err := func() (HADataResult, error) {
		if err := unix.Fallocate(int(f.Fd()), 0, 0, n); err != nil {
			return empty, fmt.Errorf("reserve HA index: %w", err)
		}
		mark("prepare")
		if err := sources.pin(ctx, s, q, &proof, old); err != nil {
			return empty, err
		}
		mark("pin")
		if err := check(ctx); err != nil {
			return empty, err
		}
		mark("check")
		return copyHARoundBlocks(ctx, layout, sources.files, targets, index, sources.changes, f)
	}()
	mark("blocks")
	if err := errors.Join(err, f.Sync(), f.Close()); err != nil {
		return empty, err
	}
	if err := sources.finish(ctx, s, proof); err != nil {
		return empty, err
	}
	mark("finish")
	if err := check(ctx); err != nil {
		return empty, err
	}
	proof.Digest = result.Digest
	proof.Checksum = proof.checksum()
	if err := atomicColdJSON(path+".verified", proof, 0600); err != nil {
		return empty, err
	}
	return result, ctx.Err()
}

// Invalidate the proof durably before removing any pin. Keep ownership until
// all side effects, including those of a partially completed pin, are gone.
func (s *Server) releaseHARound(ctx context.Context, q HARequest, dir, generation string) error {
	binding, err := haRoundBinding(q, generation)
	if err != nil {
		return err
	}
	path := haRoundPath(dir, generation)
	data, err := readBackupFile(path + ".owner")
	if errors.Is(err, os.ErrNotExist) {
		for _, suffix := range []string{".verified", ".index"} {
			if _, err := os.Lstat(path + suffix); !errors.Is(err, os.ErrNotExist) {
				return errors.New("missing HA round ownership")
			}
		}
		return syncDirectory(dir)
	}
	if err != nil || string(data) != `"`+binding+`"` {
		return errors.Join(err, errors.New("HA round release binding mismatch"))
	}
	for _, suffix := range []string{".verified", ".index"} {
		if err := os.Remove(path + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if err := syncDirectory(dir); err != nil {
		return err
	}
	if slices.ContainsFunc(q.Disks, func(d HADisk) bool { return d.Block.Token != "" }) {
		if err := releaseMigrationLVs(ctx, q.Name, haRoundLVGeneration(binding)); err != nil {
			return err
		}
	}
	if slices.ContainsFunc(q.Disks, func(d HADisk) bool { return d.Block.Token == "" }) {
		if err := storage.RemoveTree(ctx, s.haRoundImages(binding)); err != nil {
			return err
		}
		if err := syncDirectory(filepath.Dir(s.config.InstancesDir)); err != nil {
			return err
		}
	}
	if err := os.Remove(path + ".owner"); err != nil {
		return err
	}
	return syncDirectory(dir)
}

// diskhash calls ReadAt once for each complete disk-local candidate block,
// including an unaligned tail. Compare while the bytes are still in memory.
type haRoundReader struct {
	ctx            context.Context
	layout         []diskhash.Disk
	files, targets []haCopyFile
	stats          []HADataDisk
	parent         []byte
	writes         []diskhash.Range
}

func (r *haRoundReader) ReadAt(p []byte, off int64) (int, error) {
	var base, hashBase int64
	for i, d := range r.layout {
		if off >= base+d.Size {
			base += d.Size
			hashBase += 1 + (d.Size-1)/diskhash.BlockSize
			continue
		}
		pos := off - base
		if pos < 0 || pos%diskhash.BlockSize != 0 || int64(len(p)) != min(int64(diskhash.BlockSize), d.Size-pos) {
			return 0, fmt.Errorf("invalid HA block at %d", off)
		}
		in := r.files[i]
		n, err := io.ReadFull(transfer.Reader(r.ctx, io.NewSectionReader(in.file, pos, int64(len(p))), transfer.Read, in.pool), p)
		if r.targets == nil {
			r.stats[i].VerifiedBytes += int64(n)
			return n, err
		}
		r.stats[i].ReadBytes += int64(n)
		if err != nil {
			return n, err
		}
		if r.parent != nil {
			start := (hashBase + pos/diskhash.BlockSize) * sha256.Size
			hash := diskhash.BlockHash(p)
			if bytes.Equal(hash[:], r.parent[start:start+sha256.Size]) {
				return n, nil
			}
			r.writes = append(r.writes, diskhash.Range{Offset: off, Length: int64(n)})
		}
		out := r.targets[i]
		n, err = transfer.Writer(r.ctx, io.NewOffsetWriter(out.file, pos), transfer.Write, out.pool).Write(p)
		r.stats[i].WrittenBytes += int64(n)
		return n, err
	}
	return 0, io.EOF
}

// fsync alone leaves the just-written pages available to buffered reads.
// Invalidate them through the exclusive pin, without reopening by minor or
// imposing direct-I/O alignment on the final short diskhash block.
var invalidateHARoundTarget = func(f *os.File) error {
	return unix.IoctlSetInt(int(f.Fd()), unix.BLKFLSBUF, 0)
}

func copyHARoundBlocks(ctx context.Context, layout []diskhash.Disk, src, dst []haCopyFile, index []byte, changes []diskhash.Range, out io.Writer) (HADataResult, error) {
	var result HADataResult
	for _, d := range layout {
		result.Disks = append(result.Disks, HADataDisk{ID: d.ID})
	}
	parent := func() io.Reader {
		if index == nil {
			return nil
		}
		return bytes.NewReader(index)
	}
	source := &haRoundReader{ctx: ctx, layout: layout, files: src, targets: dst, stats: result.Disks, parent: index}
	digest, _, err := diskhash.Build(ctx, source, layout, parent(), changes, out)
	if err != nil {
		return HADataResult{}, err
	}
	for _, d := range dst {
		if err := d.file.Sync(); err != nil {
			return HADataResult{}, err
		}
		if err := invalidateHARoundTarget(d.file); err != nil {
			return HADataResult{}, fmt.Errorf("invalidate HA target %s before readback: %w", d.file.Name(), err)
		}
	}
	target := &haRoundReader{ctx: ctx, layout: layout, files: dst, stats: result.Disks}
	actual, _, err := diskhash.Build(ctx, target, layout, parent(), source.writes, io.Discard)
	if err != nil {
		return HADataResult{}, err
	}
	if actual != digest {
		return HADataResult{}, errors.New("HA round readback mismatch")
	}
	result.Digest = digest
	return result, nil
}
