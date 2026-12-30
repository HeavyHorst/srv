package vmrunner

import (
	"context"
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

func (s *Server) haLocalDigest(ctx context.Context, q HARequest) (string, error) {
	return s.haTransfer(ctx, q, nil, nil)
}

func (q HARequest) sourceClaims() haSourceRequest {
	source := haSourceRequest{Name: q.Name, Blocks: make(map[string]BlockVolume)}
	for _, d := range q.Disks {
		if d.Block.Token != "" {
			source.Blocks[d.ID] = d.Block
		}
	}
	return source
}

func haCopyLayout(q HARequest) ([]diskhash.Disk, error) {
	if !canonicalColdUUID(q.InstanceID) || len(q.Disks) == 0 || len(q.Disks) != len(q.Set.Sizes) || q.Disks[0].ID != RootClaimID(q.InstanceID) {
		return nil, errors.New("invalid HA root or disk count")
	}
	seen := make(map[string]bool)
	layout := make([]diskhash.Disk, len(q.Disks))
	for i, d := range q.Disks {
		size := q.Set.Sizes[i]
		if size <= 0 || size%512 != 0 || seen[d.ID] || i != 0 && !dataVolumeID.MatchString(d.ID) {
			return nil, fmt.Errorf("invalid HA disk %d", i)
		}
		seen[d.ID] = true
		if d.Block.SizeBytes != size || d.Block.Device != "" {
			return nil, fmt.Errorf("invalid HA disk descriptor at disk %d", i)
		}
		if d.Block.Token == "" && d.Block.Storage != "" && d.Block.Storage != "btrfs" {
			return nil, errors.New("HA LV missing claim token")
		}
		layout[i] = diskhash.Disk{Role: "data", ID: d.ID, Size: size, Span: size}
	}
	if !q.sourceClaims().valid() {
		return nil, errors.New("invalid HA source or unmanaged device")
	}
	layout[0].Role = "root"
	_, err := diskhash.Size(layout)
	return layout, err
}

type haCopyFile struct {
	file  *os.File
	pool  string
	seq   uint64
	write thinWrite
}

func closeHACopyFiles(files []haCopyFile) (err error) {
	for i := range files {
		d := &files[i]
		if d.file != nil {
			err = errors.Join(err, d.file.Close())
			d.file = nil
		}
		d.write.close()
		d.write = thinWrite{}
	}
	return err
}

// The caller owns even a partially opened set. A supplied sequence pins the
// device to an earlier round; otherwise checkDRBD records it on first open.
func (d haDRBD) pinCopyFiles(files []haCopyFile, flags int) error {
	if d.h == nil || d.node < 0 || d.node >= len(d.h.Data) {
		return errors.New("invalid HA source placement")
	}
	minors := d.set.Nodes[d.node].Minors
	if len(minors) != len(files) || len(files) != len(d.set.Sizes) {
		return errors.New("invalid HA source placement")
	}
	seen := make(map[int]bool)
	for i, minor := range minors {
		if minor < 0 || minor >= 1<<20 || seen[minor] {
			return errors.New("invalid or duplicate DRBD minor")
		}
		seen[minor] = true
		f, err := storage.OpenNoSymlinks(fmt.Sprintf("/dev/drbd%d", minor), flags|unix.O_EXCL|unix.O_NONBLOCK)
		if err != nil {
			return err
		}
		files[i].file, files[i].pool = f, d.h.Data[d.node].Pool
	}
	return d.checkCopyFiles(files)
}

func (d haDRBD) checkCopyFiles(files []haCopyFile) error {
	for i, minor := range d.set.Nodes[d.node].Minors {
		if err := files[i].checkDRBD(minor, d.set.Sizes[i]); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) withHAPrimary(ctx context.Context, q HARequest, synced func(context.Context) error, use func(context.Context, []haCopyFile) error) (err error) {
	d := haDRBD{h: s.config.HA, node: q.Set.Source, set: q.Set}
	files := make([]haCopyFile, len(q.Disks))
	defer func() { err = errors.Join(err, closeHACopyFiles(files)) }()
	if err := d.pinCopyFiles(files, unix.O_RDONLY); err != nil {
		return err
	}
	if err := synced(ctx); err != nil {
		return err
	}
	if err := use(ctx, files); err != nil {
		return err
	}
	if err := d.checkCopyFiles(files); err != nil {
		return err
	}
	return synced(ctx)
}

// The caller holds the name lock, fences starts and verifies the stopped VM
// and DRBD Primary. Only a local digest omits the DRBD check.
func (s *Server) haTransfer(ctx context.Context, q HARequest, synced func(context.Context) error, beginRestore func() error) (digest string, err error) {
	reverse := beginRestore != nil
	layout, err := haCopyLayout(q)
	if err != nil {
		return "", err
	}
	if s.transfers != nil {
		ctx = s.transfers.Budget.Context(ctx, "")
	}
	// Match HA round lock order: payload before the block registry. Keep
	// one lock across both pin checks, the write and its flush.
	if reverse && slices.ContainsFunc(q.Disks, func(d HADisk) bool { return d.Block.Token == "" }) {
		leave, err := s.receives.Enter(nil)
		if err != nil {
			return "", err
		}
		defer leave()
		var unlock func()
		ctx, unlock, err = storage.AcquirePayload(ctx, filepath.Dir(s.config.InstancesDir))
		if err != nil {
			return "", err
		}
		defer unlock()
	}
	local := make([]haCopyFile, len(layout))
	var drbd []haCopyFile
	defer func() {
		err = errors.Join(err, closeHACopyFiles(local), closeHACopyFiles(drbd))
		if err != nil {
			digest = ""
		}
	}()
	if err := s.haPinLocal(ctx, q, local, reverse); err != nil {
		return "", err
	}
	d := haDRBD{h: s.config.HA, node: q.Set.Source, set: q.Set}
	if synced != nil {
		drbd = make([]haCopyFile, len(layout))
		flags := unix.O_RDWR
		if reverse {
			flags = unix.O_RDONLY
		}
		if err := d.pinCopyFiles(drbd, flags); err != nil {
			return "", err
		}
	}
	digest, err = haCopyPinned(ctx, layout, local, drbd, synced, beginRestore)
	if err != nil {
		return "", err
	}
	if drbd != nil {
		if err := d.checkCopyFiles(drbd); err != nil {
			return "", err
		}
	}
	if err := s.haPinLocal(ctx, q, local, reverse); err != nil {
		return "", err
	}
	return digest, ctx.Err()
}

func haCopyPinned(ctx context.Context, layout []diskhash.Disk, local, drbd []haCopyFile, synced func(context.Context) error, beginRestore func() error) (string, error) {
	// A minor can be reused between the initial observation and open. Check
	// the effective kernel slaves again with the entire set pinned, before I/O.
	if drbd != nil {
		if err := synced(ctx); err != nil {
			return "", err
		}
	}
	if beginRestore != nil {
		// Every byte is rewritten, including holes.
		demand := make(haDiskDemand)
		for i, d := range local {
			if d.pool != "" { // Managed LV, admitted separately.
				continue
			}
			if err := demand.charge(d.file.Name(), layout[i].Size, 1); err != nil {
				return "", err
			}
		}
		// Keep the pins and admission locks across the durable write intent.
		if err := beginRestore(); err != nil {
			return "", err
		}
		return haCopyVerified(ctx, layout, drbd, local)
	}
	return haCopyVerified(ctx, layout, local, drbd)
}

func (d *haCopyFile) checkDRBD(minor int, size int64) error {
	if err := haCheckDRBD(d.file, minor, size); err != nil {
		return err
	}
	seq, err := unix.IoctlGetUint64(int(d.file.Fd()), unix.BLKGETDISKSEQ)
	if err != nil || seq == 0 || d.seq != 0 && seq != d.seq {
		return errors.New("DRBD disk sequence unavailable or changed")
	}
	d.seq = seq
	return nil
}

func haCheckDRBD(f *os.File, minor int, size int64) error {
	fd := int(f.Fd())
	drive := blockDrive{blockClaim: blockClaim{Rdev: unix.Mkdev(drbdMajor, uint32(minor)), Block: BlockVolume{SizeBytes: size}}}
	if err := drive.inspectDRBD(fd); err != nil {
		return err
	}
	var path unix.Stat_t
	if err := unix.Lstat(f.Name(), &path); err != nil {
		return err
	}
	if path.Mode&unix.S_IFMT != unix.S_IFBLK || path.Rdev != drive.Rdev {
		return errors.New("DRBD pin changed")
	}
	return checkBlockOpeners(map[uint64]bool{drive.Rdev: true}, fd, 0)
}

// Pin the whole set before writing. Repeat against the same descriptors after
// readback, without holding the global registry lock across the transfer.
func (s *Server) haPinLocal(ctx context.Context, q HARequest, local []haCopyFile, writable bool) error {
	flags := unix.O_RDONLY
	if writable {
		flags = unix.O_RDWR
	}
	instance := filepath.Join(s.config.InstancesDir, q.Name)
	hasLV := false
	for i, d := range q.Disks {
		if err := ctx.Err(); err != nil {
			return err
		}
		if d.Block.Token != "" {
			hasLV = true
			continue
		}
		path := filepath.Join(instance, "disk", "rootfs.img")
		if i != 0 {
			path = filepath.Join(instance, "volumes", d.ID, "data.img")
		}
		f, err := storage.OpenNoSymlinks(path, flags|unix.O_NONBLOCK)
		if err != nil {
			return err
		}
		if local[i].file == nil {
			local[i].file = f
		} else {
			defer f.Close()
		}
		var st unix.Stat_t
		var fs unix.Statfs_t
		fd := int(f.Fd())
		if unix.Fstat(fd, &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1 || st.Size != q.Set.Sizes[i] ||
			unix.Fstatfs(fd, &fs) != nil || fs.Type != unix.BTRFS_SUPER_MAGIC {
			return fmt.Errorf("invalid HA Btrfs image at disk %d", i)
		}
		var pin unix.Stat_t
		if unix.Fstat(int(local[i].file.Fd()), &pin) != nil || pin.Dev != st.Dev || pin.Ino != st.Ino {
			return errors.New("HA image replaced")
		}
	}
	if !hasLV {
		return nil
	}
	lock := unix.LOCK_SH
	if writable {
		lock = unix.LOCK_EX
	}
	return withBlockRegistry(ctx, lock, true, func(ctx context.Context, p blockPolicy, claims blockClaims) error {
		for i, d := range q.Disks {
			if d.Block.Token == "" {
				continue
			}
			c, err := claims.lookup(p, BlockRequest{Name: q.Name, ID: d.ID, Block: d.Block})
			if err != nil {
				return err
			}
			if c.SnapshotToken != "" || c.checkSnapshotOrigin() != nil {
				return errors.New("HA requires a managed LV without a pending snapshot")
			}
			if f := local[i].file; f == nil {
				// Reverse copies hydrate the original local claims, not the
				// replica LVs covered by HA placement.
				if writable {
					if err := local[i].write.begin(ctx, blockDir, c); err != nil {
						return err
					}
				}
				local[i].pool = d.Block.Storage
				local[i].file, err = c.open(ctx, writable)
			} else {
				var st unix.Stat_t
				if err := unix.Stat(f.Name(), &st); err != nil || st.Mode&unix.S_IFMT != unix.S_IFBLK || st.Rdev == 0 {
					return errors.New("HA LV path changed")
				}
				err = c.inspect(ctx, int(f.Fd()), st.Rdev, true, writable)
			}
			if err != nil {
				return err
			}
		}
		return nil
	})
}

// diskhash reads each logical block in layout order. Mirror those exact bytes,
// including holes, then hash the synced destination in a separate full pass.
type haCopyReader struct {
	ctx      context.Context
	layout   []diskhash.Disk
	src, dst []haCopyFile
}

func (r haCopyReader) ReadAt(p []byte, off int64) (int, error) {
	for i, d := range r.layout {
		if off >= d.Size {
			off -= d.Size
			continue
		}
		if int64(len(p)) > d.Size-off {
			return 0, errors.New("HA block crosses disk boundary")
		}
		src := r.src[i]
		in := transfer.Reader(r.ctx, io.NewSectionReader(src.file, off, int64(len(p))), transfer.Read, src.pool)
		n, err := io.ReadFull(in, p)
		if err != nil || r.dst == nil {
			return n, err
		}
		dst := r.dst[i]
		out := transfer.Writer(r.ctx, io.NewOffsetWriter(dst.file, off), transfer.Write, dst.pool)
		return out.Write(p)
	}
	return 0, io.EOF
}

func haCopyVerified(ctx context.Context, layout []diskhash.Disk, src, dst []haCopyFile) (string, error) {
	digest, _, err := diskhash.Build(ctx, haCopyReader{ctx, layout, src, dst}, layout, nil, nil, io.Discard)
	if dst == nil {
		return digest, err
	}
	// Even a failed copy can leave delayed allocations on multiple images.
	for _, d := range dst {
		err = errors.Join(err, d.file.Sync())
	}
	if err != nil {
		return "", err
	}
	actual, _, err := diskhash.Build(ctx, haCopyReader{ctx, layout, dst, nil}, layout, nil, nil, io.Discard)
	if err != nil {
		return "", err
	}
	if actual != digest {
		return "", errors.New("HA disk readback mismatch")
	}
	return digest, ctx.Err()
}
