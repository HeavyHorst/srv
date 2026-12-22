package coldstore

import (
	"context"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"time"

	"golang.org/x/sys/unix"
	"srv/internal/diskhash"
	"srv/internal/storage"
	"srv/internal/transfer"
)

type meteredImage struct {
	ctx   context.Context
	image io.ReaderAt
}

func (m meteredImage) ReadAt(b []byte, off int64) (int, error) {
	r := io.NewSectionReader(m.image, off, int64(len(b)))
	return io.ReadFull(transfer.Reader(m.ctx, r, transfer.Read, ""), b)
}

func (p indexProof) parent(ctx context.Context, dir string, age time.Duration) (indexProof, error) {
	prior, err := readProof(dir)
	if err != nil {
		return prior, err
	}
	if prior.Object.ID != p.Spec.Previous || prior.Object.BlockHash != p.Spec.ParentHash ||
		prior.Spec.Mode != p.Spec.Mode || prior.Spec.Binding != p.Spec.Binding || !slices.Equal(prior.Spec.Disks, p.Spec.Disks) ||
		prior.Identity.UUID != p.Identity.ParentUUID || (prior.Identity.ReceivedUUID == "") != (p.Identity.ReceivedUUID == "") {
		return prior, errors.New("migration index parent mismatch")
	}
	if err := prior.check(ctx, dir); err != nil {
		return prior, err
	}
	return prior, prior.fresh(age)
}

// BuildIndex runs in the runner's private unpublished generation. Only
// the source supplies changes; receive derives them from the local pair.
func BuildIndex(ctx context.Context, dir string, o Object, spec IndexSpec, parentDir string, changes []diskhash.Range, age time.Duration) (Object, error) {
	if o.BlockHash != "" {
		return Object{}, errors.New("refusing to replace an existing block hash")
	}
	return buildIndex(ctx, dir, o, spec, parentDir, changes, age, false)
}

func buildIndex(ctx context.Context, dir string, o Object, spec IndexSpec, parentDir string, changes []diskhash.Range, age time.Duration, received bool) (Object, error) {
	if age <= 0 || (parentDir == "") != (spec.Previous == "") {
		return Object{}, errors.New("invalid verification age or parent path")
	}
	if err := trustedRoot(dir, os.Lstat); err != nil {
		return Object{}, err
	}
	if received {
		if err := spec.Validate(o); err != nil {
			return Object{}, err
		}
	} else {
		if o.SHA256 != "" {
			return Object{}, errors.New("unexpected whole-image checksum")
		}
		if err := o.validateIdentity(); err != nil {
			return Object{}, err
		}
		if err := spec.layout(o); err != nil {
			return Object{}, err
		}
	}
	id, err := inspectImage(ctx, dir, o, received)
	if err != nil {
		return Object{}, err
	}
	p := indexProof{Object: o, Spec: spec, Identity: id}
	p.IndexBytes, err = diskhash.Size(spec.Disks)
	if err != nil {
		return Object{}, err
	}
	if p.IndexBytes > math.MaxInt64/2 {
		return Object{}, errors.New("migration index reservation overflow")
	}
	if err := storage.CheckDiskSpace(dir, 2*p.IndexBytes); err != nil {
		return Object{}, err
	}
	var parent io.Reader
	if parentDir != "" {
		pin, err := LockGeneration(ctx, parentDir)
		if err != nil {
			return Object{}, err
		}
		defer pin.Close()
		ctx = storage.WithInheritedLock(ctx, pin)
		prior, err := p.parent(ctx, parentDir, age)
		if err != nil {
			return Object{}, err
		}
		p.Verified, p.EpochInode, p.Depth = prior.Verified, prior.EpochInode, prior.Depth+1
		f, err := indexFile(parentDir, "hashes", p.IndexBytes)
		if err != nil {
			return Object{}, err
		}
		defer f.Close()
		parent = transfer.Reader(ctx, f, transfer.Read, "")
		if received {
			start := time.Now()
			changes, p.DeltaBytes, err = LocalDelta(ctx, filepath.Join(parentDir, "disk"), filepath.Join(dir, "disk"), prior.Identity.ReceivedUUID, id.ReceivedUUID, o.Size)
			p.DeltaTime = time.Since(start)
			if err != nil {
				return Object{}, err
			}
		}
	}
	stage, err := os.MkdirTemp(dir, ".index-")
	if err != nil {
		return Object{}, err
	}
	defer os.RemoveAll(stage)
	image, err := storage.OpenNoSymlinks(filepath.Join(dir, "disk", "rootfs.img"), unix.O_RDONLY|unix.O_NONBLOCK)
	if err != nil {
		return Object{}, err
	}
	defer image.Close()
	reader := meteredImage{ctx, image}
	out, err := os.OpenFile(filepath.Join(stage, "hashes"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return Object{}, err
	}
	start := time.Now()
	p.Object.BlockHash, p.ReadBytes, err = diskhash.Build(ctx, reader, spec.Disks, parent, changes, transfer.Writer(ctx, out, transfer.Write, ""))
	err = errors.Join(err, out.Sync(), out.Close())
	p.IndexTime = time.Since(start)
	if err != nil {
		return Object{}, err
	}
	if received && p.Object.BlockHash != o.BlockHash {
		return Object{}, errors.New("received migration index digest mismatch")
	}
	if spec.Mode == "shadow" {
		start = time.Now()
		hash, n, err := diskhash.Build(ctx, reader, spec.Disks, nil, nil, io.Discard)
		p.ShadowBytes, p.ShadowTime = n, time.Since(start)
		if err != nil {
			return Object{}, err
		}
		if hash != p.Object.BlockHash {
			return Object{}, errors.New("migration shadow verification mismatch")
		}
	}
	current, err := inspectImage(ctx, dir, o, received)
	if err != nil {
		return Object{}, err
	}
	if current != id {
		return Object{}, errors.New("migration disk changed during indexing")
	}
	if parent == nil {
		if err := p.startEpoch(stage); err != nil {
			return Object{}, err
		}
	} else if err := os.Link(p.epoch(filepath.Join(parentDir, "index")), p.epoch(stage)); err != nil {
		return Object{}, err
	}
	if err := p.checkEpoch(stage); err != nil {
		return Object{}, err
	}
	if err := writeProof(stage, p); err != nil {
		return Object{}, err
	}
	if err := p.fresh(age); err != nil {
		return Object{}, err
	}
	if err := ctx.Err(); err != nil {
		return Object{}, err
	}
	if err := unix.Renameat2(unix.AT_FDCWD, stage, unix.AT_FDCWD, filepath.Join(dir, "index"), unix.RENAME_NOREPLACE); err != nil {
		return Object{}, err
	}
	if err := storage.SyncPath(dir); err != nil {
		return Object{}, err
	}
	return p.Object, nil
}

// RefreshIndex takes only the generation lock, never the global namespace
// lock. Revoke before opening the image or scanning the index. Only another
// full scan against the same expected values can repair an interruption.
func RefreshIndex(ctx context.Context, dir string, o Object, spec IndexSpec) error {
	ctx = transfer.WithPriority(ctx, transfer.Backup)
	pin, err := LockGeneration(ctx, dir)
	if err != nil {
		return err
	}
	defer pin.Close()
	p, err := loadProof(dir)
	if err != nil {
		return err
	}
	if !p.matches(o, spec) {
		return errors.New("migration refresh binding mismatch")
	}
	index := filepath.Join(dir, "index")
	if err := p.recoverEpochs(index); err != nil {
		return err
	}
	suspended, err := p.beginVerification(index)
	if err != nil {
		return err
	}
	if err := p.check(ctx, dir); err != nil {
		return err
	}
	image, err := storage.OpenNoSymlinks(filepath.Join(dir, "disk", "rootfs.img"), unix.O_RDONLY|unix.O_NONBLOCK)
	if err != nil {
		return err
	}
	defer image.Close()
	hash, _, err := diskhash.Build(ctx, meteredImage{ctx, image}, spec.Disks, nil, nil, io.Discard)
	if err != nil {
		return err
	}
	if hash != o.BlockHash {
		return errors.New("migration full verification mismatch")
	}
	current, err := loadProof(dir)
	if err != nil {
		return err
	}
	if !current.matches(o, spec) || current.Identity != p.Identity || current.activeEpoch() != p.activeEpoch() || !slices.Equal(current.Retained, p.Retained) {
		return errors.New("migration proof changed during refresh")
	}
	if err := current.check(ctx, dir); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return p.finishVerification(ctx, index, suspended)
}

// Send's caller enforces local age policy. Pin the exact pair and recheck
// their proofs without requiring the receiver namespace lock.
func sendIndexed(ctx context.Context, o Object, path, parent string, out io.Writer) error {
	if filepath.Clean(path) != path || filepath.Base(path) != "disk" ||
		parent != "" && (parent == path || filepath.Clean(parent) != parent || filepath.Base(parent) != "disk") {
		return errors.New("invalid migration disk path")
	}
	dir := filepath.Dir(path)
	pin, err := LockGeneration(ctx, dir)
	if err != nil {
		return err
	}
	defer pin.Close()
	ctx = storage.WithInheritedLock(ctx, pin)
	p, err := readProof(dir)
	if err != nil {
		return err
	}
	if o.Parent != p.Spec.Previous {
		return errors.New("wrong migration stream parent")
	}
	o.Parent = ""
	if p.Object != o {
		return errors.New("wrong migration stream object")
	}
	if err := p.check(ctx, dir); err != nil {
		return err
	}
	if parent != "" {
		prior, err := LockGeneration(ctx, filepath.Dir(parent))
		if err != nil {
			return err
		}
		defer prior.Close()
		ctx = storage.WithInheritedLock(ctx, prior)
		if _, err := p.parent(ctx, filepath.Dir(parent), math.MaxInt64); err != nil {
			return err
		}
	}
	return sendLocal(ctx, path, parent, out)
}
