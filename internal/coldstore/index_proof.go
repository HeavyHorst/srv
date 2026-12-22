package coldstore

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
	"srv/internal/diskhash"
	"srv/internal/model"
	"srv/internal/storage"
	"srv/internal/transfer"
)

// IndexSpec is the negotiated binding, never an image path or change list.
type IndexSpec struct {
	Disks                               []diskhash.Disk
	ParentHash, Previous, Binding, Mode string
}

// Validate checks the complete wire identity before accepting a packed disk.
func (s IndexSpec) Validate(o Object) error {
	if err := o.validateIndexed(); err != nil {
		return err
	}
	return s.layout(o)
}

func (s IndexSpec) layout(o Object) error {
	if o.Parent != "" || !validHash(s.Binding) || (s.Mode != "incremental" && s.Mode != "shadow") {
		return errors.New("invalid migration index binding or mode")
	}
	if s.Previous != "" || s.ParentHash != "" {
		if !validID(s.Previous) || s.Previous == o.ID || !validHash(s.ParentHash) {
			return errors.New("invalid migration index parent")
		}
	}
	if _, err := diskhash.Size(s.Disks); err != nil {
		return err
	}
	remaining := o.Size
	for _, d := range s.Disks {
		if d.Span > remaining || d.Span%(64<<10) != 0 || d.Span-d.Size >= 64<<10 {
			return errors.New("invalid packed disk span")
		}
		remaining -= d.Span
	}
	if remaining != 0 {
		return errors.New("invalid packed disk size")
	}
	return nil
}

type indexIdentity struct {
	storage.SubvolumeIdentity
	ImageInode
}

// ImageInode detects writes even if a subvolume was made read-only again.
// Delayed extent completion after receive can advance the transaction ID
// even on a read-only tree. It does not change the inode sequence.
type ImageInode struct {
	Inode, Generation, Sequence uint64
}

func inspectImage(ctx context.Context, dir string, o Object, received bool) (indexIdentity, error) {
	var id indexIdentity
	disk := filepath.Join(dir, "disk")
	sub, err := diskStructure(ctx, disk)
	if err != nil {
		return id, err
	}
	if err := readonly(disk); err != nil {
		return id, err
	}
	if received && sub.ReceivedUUID != o.UUID || !received && (sub.ReceivedUUID != "" || sub.UUID != o.UUID) {
		return id, errors.New("indexed disk UUID mismatch")
	}
	inode, err := InspectImageInode(filepath.Join(disk, "rootfs.img"), o.Size)
	return indexIdentity{sub, inode}, err
}

// InspectImageInode queries the exact BTRFS_INODE_ITEM_KEY in the file's own
// subvolume. FS_IOC_GETFLAGS alone cannot distinguish NODATASUM. Search arguments
// and result header are native-endian; the on-disk inode item is little-endian.
func InspectImageInode(path string, size int64) (ImageInode, error) {
	var id ImageInode
	f, err := storage.OpenNoSymlinks(path, unix.O_RDONLY|unix.O_NONBLOCK)
	if err != nil {
		return id, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return id, err
	}
	if !st.Mode().IsRegular() || st.Size() != size {
		return id, errors.New("indexed disk size mismatch")
	}
	ino := st.Sys().(*syscall.Stat_t).Ino
	var search struct {
		Tree, MinID, MaxID, MinOffset, MaxOffset, MinTrans, MaxTrans uint64
		MinType, MaxType, Count, Pad                                 uint32
		Reserved                                                     [4]uint64
		Trans, Object, Offset                                        uint64
		Type, Length                                                 uint32
		Item                                                         [4096 - 104 - 32]byte
	}
	search.MinID, search.MaxID, search.MaxTrans = ino, ino, ^uint64(0)
	search.MinType, search.MaxType, search.Count = 1, 1, 1
	const treeSearch = 0xd0009411 // BTRFS_IOC_TREE_SEARCH
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, f.Fd(), treeSearch, uintptr(unsafe.Pointer(&search))); errno != 0 {
		return id, fmt.Errorf("inspect btrfs disk inode: %w", errno)
	}
	if search.Count != 1 || search.Object != ino || search.Type != 1 || search.Offset != 0 || search.Length < 80 {
		return id, errors.New("missing btrfs disk inode")
	}
	word := binary.LittleEndian.Uint64
	if word(search.Item[64:])&3 != 0 {
		return id, errors.New("btrfs NODATASUM or NOCOW on indexed disk")
	}
	return ImageInode{ino, word(search.Item[:]), word(search.Item[72:])}, nil
}

type indexProof struct {
	Object            Object
	Spec              IndexSpec
	Identity          indexIdentity
	Verified          time.Time
	EpochInode, Depth uint64
	// Older epochs still used by descendants. These links convey no
	// authority to this generation and are not inherited by new children.
	Retained   []epochRef `json:",omitempty"`
	IndexBytes int64
	model.IndexWork
}

type epochRef struct {
	Stamp        int64
	Inode, Depth uint64
}

func (p indexProof) activeEpoch() epochRef {
	return epochRef{p.Verified.UnixNano(), p.EpochInode, p.Depth}
}

// A full check starts an independent epoch. Inheriting generations hardlink
// its revocation field so removing intermediates cannot hide a later mismatch.
// The field holds the first invalid depth; ancestors remain usable. The runner
// serializes rounds and refreshes for this migration on each host.
func (p indexProof) epoch(index string) string {
	return p.activeEpoch().path(index)
}

func (e epochRef) path(index string) string {
	return filepath.Join(index, fmt.Sprintf("epoch-%d", e.Stamp))
}

func (p *indexProof) startEpoch(index string) error {
	p.Verified, p.Depth = time.Now().UTC(), 0
	f, err := os.OpenFile(p.epoch(index), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	p.EpochInode = st.Sys().(*syscall.Stat_t).Ino
	if err := binary.Write(f, binary.BigEndian, ^uint64(0)); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	return storage.SyncPath(index)
}

func (e epochRef) open(index string, flags int) (*os.File, uint64, bool, error) {
	f, err := storage.OpenNoSymlinks(e.path(index), flags|unix.O_NONBLOCK)
	if err != nil {
		return nil, 0, false, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, 0, false, err
	}
	raw := st.Sys().(*syscall.Stat_t)
	if !st.Mode().IsRegular() || st.Mode().Perm() != 0600 || st.Size() != 8 || raw.Ino != e.Inode {
		f.Close()
		return nil, 0, false, errors.New("migration verification epoch changed")
	}
	var first uint64
	if err := binary.Read(f, binary.BigEndian, &first); err != nil {
		f.Close()
		return nil, 0, false, err
	}
	return f, first, raw.Nlink > 1, nil
}

func (p indexProof) checkEpoch(index string) error {
	f, first, _, err := p.activeEpoch().open(index, unix.O_RDONLY)
	if err != nil {
		return err
	}
	defer f.Close()
	if p.Depth >= first {
		return errors.New("poisoned migration verification epoch")
	}
	return nil
}

func setCutoff(f *os.File, depth uint64) error {
	if _, err := f.WriteAt(binary.BigEndian.AppendUint64(nil, depth), 0); err != nil {
		return err
	}
	return f.Sync()
}

// Keep previous cutoffs only in memory. After interruption a retry can
// establish independent trust, but cannot revive any revoked descendant.
type suspendedEpoch struct {
	epochRef
	first uint64
}

func (p indexProof) beginVerification(index string) ([]suspendedEpoch, error) {
	var suspended []suspendedEpoch
	for _, e := range append([]epochRef{p.activeEpoch()}, p.Retained...) {
		f, first, shared, err := e.open(index, unix.O_RDWR)
		if err != nil {
			return nil, err
		}
		if first > e.Depth {
			err = setCutoff(f, e.Depth)
			if shared && first > e.Depth+1 {
				suspended = append(suspended, suspendedEpoch{e, first})
			}
		} else {
			// Stabilize even a previous writer's interrupted revocation.
			err = f.Sync()
		}
		if err := errors.Join(err, f.Close()); err != nil {
			return nil, err
		}
	}
	return suspended, nil
}

// Publish and sync our links before restoring trust through them. A crash
// between these steps leaves the affected descendants revoked, never detached.
func (p *indexProof) finishVerification(ctx context.Context, index string, suspended []suspendedEpoch) error {
	p.Retained = nil
	for _, e := range suspended {
		p.Retained = append(p.Retained, e.epochRef)
	}
	if err := p.startEpoch(index); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := writeProof(index, *p); err != nil {
		return err
	}
	for _, e := range suspended {
		f, first, _, err := e.open(index, unix.O_RDWR)
		if err != nil {
			return err
		}
		if first != e.Depth {
			f.Close()
			return errors.New("migration verification cutoff changed")
		}
		if err := errors.Join(setCutoff(f, e.first), f.Close()); err != nil {
			return err
		}
	}
	return p.recoverEpochs(index)
}

const maxProof = 1 << 20

func indexFile(dir, name string, size int64) (*os.File, error) {
	f, err := storage.OpenNoSymlinks(filepath.Join(dir, "index", name), unix.O_RDONLY|unix.O_NONBLOCK)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	raw := st.Sys().(*syscall.Stat_t)
	if !st.Mode().IsRegular() || raw.Uid != 0 || raw.Nlink != 1 || st.Mode().Perm() != 0600 || (size >= 0 && st.Size() != size) || (size < 0 && st.Size() > maxProof) {
		f.Close()
		return nil, errors.New("unsafe or incorrectly sized migration index file")
	}
	return f, nil
}

func readProof(dir string) (indexProof, error) {
	p, err := loadProof(dir)
	if err == nil {
		err = p.checkEpoch(filepath.Join(dir, "index"))
	}
	if err == nil && p.Verified.After(time.Now()) {
		err = errors.New("invalid migration verification time")
	}
	return p, err
}

// Only a full refresh may use a revoked or future proof as expected values.
func loadProof(dir string) (indexProof, error) {
	var p indexProof
	if err := trustedRoot(filepath.Join(dir, "index"), os.Lstat); err != nil {
		return p, err
	}
	f, err := indexFile(dir, "proof", -1)
	if err != nil {
		return p, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxProof+1))
	if err != nil {
		return p, err
	}
	if len(b) <= sha256.Size || len(b) > maxProof || sha256.Sum256(b[sha256.Size:]) != [sha256.Size]byte(b) {
		return p, errors.New("corrupt migration index proof")
	}
	if err := json.Unmarshal(b[sha256.Size:], &p); err != nil {
		return p, err
	}
	if err := p.Spec.Validate(p.Object); err != nil {
		return p, err
	}
	if p.Verified.IsZero() {
		return p, errors.New("invalid migration verification time")
	}
	return p, nil
}

// Validate the entire private index namespace before deleting anything.
// Epochs can have links in other generations; only unlink our own names.
// A crash during creation may leave a short epoch or temporary proof.
func indexArtifacts(index string) ([]string, error) {
	st, err := os.Lstat(index)
	if err != nil {
		return nil, err
	}
	if !st.IsDir() || st.Mode().Perm() != 0700 || st.Sys().(*syscall.Stat_t).Ino == 256 {
		return nil, errors.New("unsafe migration index directory")
	}
	entries, err := os.ReadDir(index)
	if err != nil {
		return nil, err
	}
	var artifacts []string
	for _, entry := range entries {
		name := entry.Name()
		info, err := entry.Info()
		if err != nil {
			return nil, err
		}
		raw := info.Sys().(*syscall.Stat_t)
		if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || raw.Uid != st.Sys().(*syscall.Stat_t).Uid {
			return nil, fmt.Errorf("unsafe migration index file %q", name)
		}
		if suffix, epoch := strings.CutPrefix(name, "epoch-"); epoch {
			n, err := strconv.ParseInt(suffix, 10, 64)
			if err != nil || strconv.FormatInt(n, 10) != suffix {
				return nil, errors.New("invalid migration epoch name")
			}
		} else {
			if raw.Nlink != 1 {
				return nil, errors.New("unexpected migration index hardlink")
			}
			if name == "proof" || name == "hashes" {
				continue
			}
			suffix, ok := strings.CutPrefix(name, ".proof-")
			n, err := strconv.ParseUint(suffix, 10, 32)
			if !ok || err != nil || strconv.FormatUint(n, 10) != suffix {
				return nil, fmt.Errorf("unexpected migration index file %q", name)
			}
		}
		artifacts = append(artifacts, filepath.Join(index, name))
	}
	return artifacts, nil
}

// Caller holds the generation pin and has validated the published proof.
// Stabilize a potentially interrupted proof rename before dropping old links.
func (p indexProof) recoverEpochs(index string) error {
	artifacts, err := indexArtifacts(index)
	if err != nil {
		return err
	}
	keep := map[string]bool{p.epoch(index): true}
	for _, e := range p.Retained {
		keep[e.path(index)] = true
	}
	var stale []string
	for _, path := range artifacts {
		if keep[path] {
			delete(keep, path)
		} else {
			stale = append(stale, path)
		}
	}
	if len(keep) != 0 {
		return errors.New("missing migration epoch")
	}
	if len(stale) == 0 {
		return nil
	}
	if err := storage.SyncPath(index); err != nil {
		return err
	}
	for _, path := range stale {
		if err := unix.Unlink(path); err != nil {
			return err
		}
	}
	return storage.SyncPath(index)
}

func writeProof(index string, p indexProof) error {
	b, err := json.Marshal(p)
	if err != nil {
		return err
	}
	if len(b)+sha256.Size > maxProof {
		return errors.New("migration index proof too large")
	}
	f, err := os.CreateTemp(index, ".proof-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	sum := sha256.Sum256(b)
	_, err = f.Write(append(sum[:], b...))
	if err := errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), filepath.Join(index, "proof")); err != nil {
		return err
	}
	return storage.SyncPath(index)
}

// IndexMetrics reports local work, never transfer or admission authority.
func IndexMetrics(dir string) model.IndexWork {
	p, err := readProof(dir)
	if err != nil {
		return model.IndexWork{}
	}
	return p.IndexWork
}

// IndexTime is for status only. Admission always uses CheckIndex.
func IndexTime(dir string) (time.Time, error) {
	p, err := readProof(dir)
	if err != nil {
		return time.Time{}, err
	}
	return p.Verified, nil
}

func (p indexProof) fresh(age time.Duration) error {
	elapsed := time.Since(p.Verified)
	if age <= 0 || elapsed < 0 || elapsed >= age {
		return errors.New("migration full verification expired")
	}
	return nil
}

func (p indexProof) matches(o Object, spec IndexSpec) bool {
	return p.Object == o && p.Spec.Previous == spec.Previous && p.Spec.ParentHash == spec.ParentHash && p.Spec.Binding == spec.Binding && p.Spec.Mode == spec.Mode && slices.Equal(p.Spec.Disks, spec.Disks)
}

func (p indexProof) check(ctx context.Context, dir string) error {
	id, err := inspectImage(ctx, dir, p.Object, p.Identity.ReceivedUUID != "")
	if err != nil {
		return err
	}
	if id != p.Identity {
		return fmt.Errorf("migration image identity changed: expected %+v, got %+v", p.Identity, id)
	}
	n, err := diskhash.Size(p.Spec.Disks)
	if err != nil {
		return err
	}
	f, err := indexFile(dir, "hashes", n)
	if err != nil {
		return err
	}
	defer f.Close()
	hash, err := diskhash.Digest(p.Spec.Disks, transfer.Reader(ctx, contextReader{ctx, f}, transfer.Read, ""))
	if err != nil {
		return err
	}
	if hash != p.Object.BlockHash {
		return errors.New("migration index digest mismatch")
	}
	return nil
}

func checkIndex(ctx context.Context, dir string, o Object, spec IndexSpec, age time.Duration) (indexProof, error) {
	p, err := readProof(dir)
	if err != nil {
		return p, err
	}
	if !p.matches(o, spec) {
		return p, errors.New("migration index binding mismatch")
	}
	if err := p.check(ctx, dir); err != nil {
		return p, err
	}
	if err := p.recoverEpochs(filepath.Join(dir, "index")); err != nil {
		return p, err
	}
	return p, p.fresh(age)
}

func CheckIndex(ctx context.Context, dir string, o Object, spec IndexSpec, age time.Duration) error {
	pin, err := LockGeneration(ctx, dir)
	if err != nil {
		return err
	}
	defer pin.Close()
	_, err = checkIndex(ctx, dir, o, spec, age)
	return err
}
