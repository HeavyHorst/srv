package vmrunner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"
	"srv/internal/coldstore"
	"srv/internal/diskhash"
	"srv/internal/model"
	"srv/internal/storage"
	"srv/internal/transfer"
)

// A plan never crosses the host boundary. Only its digest and the portable
// layout accompany the single verified Btrfs object sent for this generation.
type MigrationPlan struct {
	Sparse                      bool   `json:"sparse,omitempty"`
	BlockVerify                 string `json:"block_verify,omitempty"`
	Layout, Job, Start, Storage string
	Size                        int64
	Parts                       []MigrationPart
}

type MigrationPart struct {
	ID     string
	Backup bool
	Size   int64
	Block  BlockVolume
}

type MigrationDiskStat struct {
	ID, Method     string
	Read, Written  int64
	Elapsed        time.Duration
	Logical        int64  `json:",omitempty"`
	EstimatedBytes int64  `json:",omitempty"`
	EstimateSource string `json:",omitempty"`
	Punched        int64  `json:",omitempty"`
	MinFree        int64  `json:",omitempty"`
	Reserve        int64  `json:",omitempty"`
}

func (p MigrationPlan) Identity() string {
	p.Sparse = false // Local admission policy can differ between live and final.
	b, _ := json.Marshal(p)
	return fmt.Sprintf("%x", sha256.Sum256(b))
}

// Keep each range cloneable even on a receiver with 64 KiB Btrfs sectors.
func MigrationSpan(size int64) int64 {
	const mask = 64<<10 - 1
	return (size + mask) &^ mask
}

func (p MigrationPlan) checkCutover(ctx context.Context, q MigrationDiskRequest, root string) error {
	if err := p.validate(); err != nil {
		return err
	}
	space, err := packSpace(p.Size, p.indexDisks(), false)
	if err != nil {
		return err
	}
	if q.SparseCutover {
		if q.EstimatedBytes <= 0 || q.EstimatedBytes > p.Size {
			return errors.New("invalid cutover write estimate")
		}
		if space-p.Size > math.MaxInt64-storage.PackMetadataBytes-q.EstimatedBytes {
			return errors.New("cutover space overflow")
		}
		space = space - p.Size + q.EstimatedBytes + storage.PackMetadataBytes
	}
	if err := checkPreCopySpace(root, space); err != nil {
		return err
	}
	return p.checkLVReserves(ctx, q.Name, q.InstanceID, q.Previous)
}

func (p MigrationPlan) indexDisks() []diskhash.Disk {
	if p.BlockVerify == "" {
		return nil
	}
	return p.Geometry()
}

func (p MigrationPlan) validate() error {
	if p.BlockVerify != "" && p.BlockVerify != "shadow" && p.BlockVerify != "incremental" {
		return errors.New("invalid block verification mode")
	}
	if !canonicalColdUUID(p.Job) || p.Start == "" || len(p.Layout) != 64 || len(p.Parts) == 0 {
		return errors.New("invalid migration plan")
	}
	remaining := p.Size
	for i, part := range p.Parts {
		span := MigrationSpan(part.Size)
		if part.Size <= 0 || span <= 0 || span > remaining || i == 0 && (part.ID != "" || part.Backup) || i != 0 && !model.VolumeID.MatchString(part.ID) {
			return errors.New("invalid migration disk")
		}
		if b := part.Block; b != (BlockVolume{}) && (part.Backup || b.Token == "" || b.Storage == "" || b.Device != "" || b.SizeBytes != part.Size) {
			return errors.New("invalid migration LV")
		}
		remaining -= span
	}
	if remaining != 0 {
		return errors.New("migration disk set size mismatch")
	}
	return nil
}

// Each private generation starts as a writable snapshot of the previous
// read-only pack. Skipping equal blocks keeps btrfs send -p incremental even
// for thick snapshots. An unmapped source range must overwrite old data.
type migrationBuffers struct {
	current, previous [migrationChunk]byte
	changes           []diskhash.Range
	window            *storage.WriteWindow
	punchRemaining    int64
	punch             func(int, uint32, int64, int64) error
}

func (buf *migrationBuffers) updateMigrationRange(ctx context.Context, dst *os.File, base int64, part MigrationPart, stat *MigrationDiskStat, src io.ReaderAt, offset, length int64) error {
	if base < 0 || part.Size <= 0 || base > math.MaxInt64-part.Size || offset < 0 || length <= 0 || offset > part.Size-length {
		return errors.New("migration range exceeds disk")
	}
	read := transfer.Reader(ctx, io.NewSectionReader(src, offset, length), transfer.Read, part.Block.Storage)
	old := transfer.Reader(ctx, io.NewSectionReader(dst, base+offset, length), transfer.Read, "")
	position := io.NewOffsetWriter(dst, base)
	out := transfer.Writer(ctx, position, transfer.Write, "")
	write := func(off int64, data []byte) error {
		if buf.window != nil {
			if err := buf.window.Reserve(dst, int64(len(data))); err != nil {
				return err
			}
		}
		if _, err := position.Seek(off-base, io.SeekStart); err != nil {
			return err
		}
		n, err := out.Write(data)
		stat.Written += int64(n)
		if err == nil && n != len(data) {
			return io.ErrShortWrite
		}
		return err
	}
	a, b := buf.current[:], buf.previous[:]
	for length > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		n := min(length, int64(len(a)))
		if _, err := io.ReadFull(read, a[:n]); err != nil {
			return err
		}
		if _, err := io.ReadFull(old, b[:n]); err != nil {
			return err
		}
		stat.Read += 2 * n
		if !bytes.Equal(a[:n], b[:n]) {
			if buf.window != nil && bytes.Equal(a[:n], migrationZeros[:n]) {
				if err := buf.zeroRange(dst, base+offset, a[:n], stat, write); err != nil {
					return err
				}
			} else if err := write(base+offset, a[:n]); err != nil {
				return err
			}
			if stat.EstimateSource == "compare" {
				stat.EstimatedBytes += n
			}
			if buf.changes != nil {
				last := len(buf.changes) - 1
				// A gap inside the same disk-local hash block costs no extra read.
				if last >= 0 && buf.changes[last].Offset >= base && buf.changes[last].Offset <= base+offset &&
					(buf.changes[last].Offset+buf.changes[last].Length-base)/diskhash.BlockSize >= offset/diskhash.BlockSize {
					buf.changes[last].Length = max(buf.changes[last].Length, base+offset+n-buf.changes[last].Offset)
				} else {
					if len(buf.changes) >= 1<<20 {
						return errors.New("too many changed migration ranges")
					}
					buf.changes = append(buf.changes, diskhash.Range{Offset: base + offset, Length: n})
				}
			}
		}
		offset += n
		length -= n
	}
	return nil
}

func (s *Server) packPart(ctx context.Context, q MigrationDiskRequest, dst *os.File, base int64, part MigrationPart, buf *migrationBuffers) (MigrationDiskStat, error) {
	stat := MigrationDiskStat{ID: "volume-" + part.ID}
	if buf.window != nil {
		stat.Logical, stat.Reserve = part.Size, storage.DiskRuntimeFloorBytes
		if q.Previous == "" {
			stat.EstimatedBytes, stat.EstimateSource = part.Size, "logical"
		} else {
			stat.EstimateSource = "compare"
		}
	}
	if part.ID == "" {
		stat.ID = "rootfs"
	} else if part.Backup {
		stat.ID += "/backup"
	}
	apply := func(src io.ReaderAt, offset, length int64) error {
		return buf.updateMigrationRange(ctx, dst, base, part, &stat, src, offset, length)
	}
	if part.Block.Token != "" {
		id := part.ID
		if id == "" {
			id = RootClaimID(q.InstanceID)
		}
		req := BlockRequest{Name: q.Name, ID: id, Action: "snapshot", Block: part.Block}
		method, err := copyMigrationLVStat(ctx, req, q.Token, q.Previous, q.PreCopy, apply, &stat)
		stat.Method = method
		return stat, err
	}
	instance := filepath.Join(s.config.InstancesDir, q.Name)
	path := filepath.Join(instance, "disk", "rootfs.img")
	if part.ID != "" {
		file := "data.img"
		if part.Backup {
			file = "backup.img"
		}
		path = filepath.Join(instance, "volumes", part.ID, file)
	}
	src, err := storage.OpenNoSymlinks(path, unix.O_RDONLY|unix.O_NONBLOCK)
	if err != nil {
		return stat, err
	}
	defer src.Close()
	info, err := src.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() != part.Size {
		return stat, errors.New("migration image changed")
	}
	// Never compare the previous generation against a moving file.
	f, err := os.CreateTemp(s.migrationSource(q), ".image-")
	if err != nil {
		return stat, err
	}
	defer f.Close()
	if err := os.Remove(f.Name()); err != nil {
		return stat, err
	}
	if err := unix.IoctlFileClone(int(f.Fd()), int(src.Fd())); err != nil {
		return stat, err
	}
	if info, err := f.Stat(); err != nil || info.Size() != part.Size {
		return stat, errors.New("migration image size changed during reflink")
	}
	stat.Method = "reflink-compare"
	if buf.window != nil && q.Previous == "" {
		stat.EstimatedBytes, stat.EstimateSource, err = estimateMigrationImage(ctx, part.Size, f.Seek)
		if err != nil {
			return stat, err
		}
	}
	err = apply(f, 0, part.Size)
	return stat, err
}

func (s *Server) packMigration(ctx context.Context, q MigrationDiskRequest, path string, result *MigrationDiskResult) error {
	plan := q.Plan
	var parent string
	var buf migrationBuffers
	var parentDir, parentHash string
	intent := preCopyIntent{InstanceID: q.InstanceID, Token: q.Token, Disk: q.ExpectedDisk, Scratch: uuid.NewString()}
	if q.Previous != "" {
		prev := q
		prev.PreCopy, prev.Token = true, q.Previous
		stage := s.migrationSource(prev)
		var prior migrationDiskReceipt
		data, err := os.ReadFile(filepath.Join(stage, "manifest.json"))
		if err != nil || json.Unmarshal(data, &prior) != nil || prior.InstanceID != q.InstanceID || prior.LocalDisk != q.ExpectedDisk || prior.Transfer.SetID != plan.Identity() || prior.Transfer.Disk.ID != q.Previous || prior.Transfer.Disk.Size != plan.Size {
			return errors.New("migration disk set parent mismatch")
		}
		parent = filepath.Join(stage, "disk")
		id, err := storage.ValidateDiskSubvolume(ctx, parent)
		if err != nil || id.UUID != prior.Transfer.Disk.UUID || storage.RequireReadonly(ctx, parent) != nil {
			return errors.New("migration disk set parent changed")
		}
		intent.Parent = id.UUID
		if (prior.Transfer.Index != nil) != (plan.BlockVerify != "") {
			return errors.New("migration verification mode changed")
		}
		if err := prior.checkSourceIndex(ctx, stage); err != nil {
			return err
		}
		if plan.BlockVerify != "" {
			parentDir, parentHash = stage, prior.Transfer.Disk.BlockHash
			buf.changes = []diskhash.Range{}
		}
	}
	// Persist a private creation name and expected ancestry before Btrfs
	// allocates a UUID. Only expose disk once that UUID is durable.
	dir := filepath.Dir(path)
	if err := atomicColdJSON(filepath.Join(dir, "intent"), intent, 0600); err != nil {
		return err
	}
	scratch := filepath.Join(dir, intent.Scratch)
	if parent == "" {
		if err := storage.CreateSubvolume(ctx, scratch); err != nil {
			return err
		}
	} else if err := storage.SnapshotSubvolume(ctx, parent, scratch, false); err != nil {
		return err
	}
	id, err := storage.InspectSubvolume(ctx, scratch)
	if err != nil {
		return err
	}
	intent.Pack = id.UUID
	if err := atomicColdJSON(filepath.Join(dir, "intent"), intent, 0600); err != nil {
		return err
	}
	if err := os.Rename(scratch, path); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(path, "rootfs.img"), os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW, 0660)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := f.Truncate(plan.Size); err != nil {
		return err
	}
	if plan.Sparse {
		space, err := packSpace(plan.Size, plan.indexDisks(), false)
		if err != nil {
			return err
		}
		buf.window = &storage.WriteWindow{Overhead: space - plan.Size + storage.PackMetadataBytes}
		if err := buf.window.Check(f.Name()); err != nil {
			return err
		}
	}
	var base int64
	for _, part := range plan.Parts {
		start := time.Now()
		stat, err := s.packPart(ctx, q, f, base, part, &buf)
		if err != nil {
			return fmt.Errorf("pre-copy %s: %w", stat.ID, err)
		}
		stat.Elapsed = time.Since(start)
		if buf.window != nil {
			stat.MinFree = buf.window.MinFree
		}
		result.Disks = append(result.Disks, stat)
		base += MigrationSpan(part.Size)
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if _, err := storage.Command(ctx, "property", "set", "-ts", path, "ro", "true"); err != nil {
		return err
	}
	if buf.window != nil {
		if err := buf.window.Check(path); err != nil {
			return err
		}
		result.Disks[len(result.Disks)-1].MinFree = buf.window.MinFree
	}
	result.Transfer.Layout, result.Transfer.SetID = plan.Layout, plan.Identity()
	result.Transfer.Storage, result.Transfer.Previous = plan.Storage, q.Previous
	if plan.BlockVerify != "" {
		result.Transfer.Index = &coldstore.IndexSpec{Disks: plan.Geometry(), Binding: result.Transfer.SetID, Mode: plan.BlockVerify, Previous: q.Previous, ParentHash: parentHash}
		result.Transfer.Disk = coldstore.Object{ID: q.Token, UUID: id.UUID, Size: plan.Size}
		result.changes = buf.changes
		result.parentDir = parentDir
	}
	return nil
}
