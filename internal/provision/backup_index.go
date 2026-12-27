package provision

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"

	"srv/internal/diskhash"
	"srv/internal/storage"
	"srv/internal/transfer"
	"srv/internal/vmrunner"
)

const backupIndexDir = "indexes"
const backupReceiptName = "verified.json"
const backupEpochName = ".verification-epoch"

// The only mutable file in a published backup is verified.json. In particular,
// a scan never replaces an expected digest, even when the receipt is missing.
type backupIndex struct {
	RootBytes int64             `json:"root_bytes"`
	Digests   map[string]string `json:"digests"`
	Parents   []string          `json:"parent_candidates,omitempty"`
	Initial   time.Time         `json:"initial_verification"`
	Binding   string            `json:"binding"`
}

type backupDisk struct {
	diskhash.Disk
	image, index, digest string
}

func (m backupManifest) backupDisks() []backupDisk {
	root := vmrunner.RootClaimID(m.Instance.ID)
	size := m.Index.RootBytes
	disks := []backupDisk{{diskhash.Disk{Role: "root", ID: root, Size: size, Span: size}, m.Files.RootFS, "root", m.Index.Digests[root]}}
	for _, v := range m.Volumes {
		disks = append(disks, backupDisk{diskhash.Disk{Role: "data", ID: v.ID, Size: v.SizeBytes, Span: v.SizeBytes},
			filepath.Join("volumes", v.ID, "data.img"), "volume-" + v.ID, m.Index.Digests[v.ID]})
	}
	return disks
}

// Keep the binding independent of changes to the runtime Instance schema.
func (m backupManifest) indexBinding() string {
	b, _ := json.Marshal([]any{"srv/backup/v3", m.ID, m.Instance.Name, m.Instance.ID, m.Generation, m.CreatedAt, m.Index.Initial,
		m.Trees, m.Pools, m.ManagedVolumes, m.Instance.RootFSSizeBytes, m.Index.RootBytes, m.Volumes, m.Index.Digests, m.Index.Parents})
	return fmt.Sprintf("%x", sha256.Sum256(b))
}

func (m backupManifest) validateBackupIndex(name, id string) error {
	if m.Index == nil || m.ID != id || m.Instance.Name != name || m.Instance.ID == "" || uuid.Validate(m.Generation) != nil ||
		m.Files.RootFS != filepath.Join("disk", backupRootFSName) || len(m.Index.Digests) != 1+len(m.Volumes) ||
		m.Index.Binding != m.indexBinding() {
		return fmt.Errorf("invalid backup index binding for %q", id)
	}
	for i, d := range m.backupDisks() {
		if d.Size <= 0 || len(d.digest) != 64 || i > 0 && (!volumeID.MatchString(d.ID) || i > 1 && m.Volumes[i-2].ID >= d.ID) {
			return errors.New("invalid backup disk index")
		}
	}
	return nil
}

func (m backupManifest) checkBackupTrees(ctx context.Context, dir string) error {
	building := m.Index == nil || m.Index.Binding == ""
	trees := []string{"disk"}
	if len(m.Volumes) != 0 {
		trees = append(trees, "volumes")
	}
	for _, tree := range trees {
		path := filepath.Join(dir, tree)
		id, err := storage.InspectSubvolume(ctx, path)
		if err != nil {
			return err
		}
		if err := storage.RequireReadonly(ctx, path); err != nil {
			return err
		}
		if id.UUID == "" || !building && id.UUID != m.Trees[tree] {
			return fmt.Errorf("backup tree %q identity mismatch", tree)
		}
		if building {
			m.Trees[tree] = id.UUID
		}
	}
	return nil
}

func openBackupFile(path string, size int64) (*os.File, error) {
	f, err := storage.OpenNoSymlinks(path, unix.O_RDONLY|unix.O_NONBLOCK)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() != size {
		f.Close()
		return nil, fmt.Errorf("inconsistent volume image or index %q (expected %d bytes)", path, size)
	}
	return f, nil
}

func (d backupDisk) openIndex(dir string) (*os.File, error) {
	size, err := diskhash.Size([]diskhash.Disk{d.Disk})
	if err != nil {
		return nil, err
	}
	return openBackupFile(filepath.Join(dir, backupIndexDir, d.index), size)
}

func (d backupDisk) checkIndex(dir string) error {
	f, err := d.openIndex(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	got, err := diskhash.Digest([]diskhash.Disk{d.Disk}, f)
	if err != nil {
		return err
	}
	if got != d.digest {
		return fmt.Errorf("backup disk %q index mismatch", d.ID)
	}
	return nil
}

type backupDelta struct {
	base     string
	disk     backupDisk
	epoch    string
	verified time.Time
	maxAge   time.Duration
	changes  []diskhash.Range
}

// The service cannot issue privileged Btrfs tree searches. Only qualify
// inodes we create ourselves, under checksummed mount defaults and without
// inherited NOCOW. Never promote a pre-existing file image to an LV parent.
func checksummedBackupLV(f *os.File) bool {
	const fsNoCow = 0x00800000 // FS_NOCOW_FL in linux/fs.h
	flags, err := unix.IoctlGetInt(int(f.Fd()), unix.FS_IOC_GETFLAGS)
	if err != nil || flags&fsNoCow != 0 {
		return false
	}
	var st unix.Statx_t
	if unix.Statx(int(f.Fd()), "", unix.AT_EMPTY_PATH, unix.STATX_MNT_ID, &st) != nil || st.Mask&unix.STATX_MNT_ID == 0 {
		return false
	}
	mounts, err := storage.ReadProcMountInfo()
	if err != nil {
		return false
	}
	prefix := strconv.FormatUint(st.Mnt_id, 10) + " "
	for line := range strings.SplitSeq(string(mounts), "\n") {
		if strings.HasPrefix(line, prefix) {
			_, fs, _ := strings.Cut(line, " - ")
			fields := strings.Fields(fs)
			return len(fields) == 3 && fields[0] == "btrfs" && !strings.Contains(fields[2], "nodatasum") && !strings.Contains(fields[2], "nodatacow")
		}
	}
	return false
}

func (d *backupDelta) clone(dst *os.File) bool {
	src, err := openBackupFile(filepath.Join(d.base, d.disk.image), d.disk.Size)
	if err != nil {
		return false
	}
	defer src.Close()
	return unix.IoctlFileClone(int(dst.Fd()), int(src.Fd())) == nil
}

// Runner frames are ordered. Bound memory even for alternating writes and
// holes: on overflow conservatively read the entire sealed image.
func (d *backupDelta) changed(off, n int64) {
	if count := len(d.changes); count > 0 {
		last := &d.changes[count-1]
		if off <= last.Offset+last.Length {
			last.Length = max(last.Length, off+n-last.Offset)
			return
		}
		if count >= 65536 {
			d.changes = []diskhash.Range{{Length: d.disk.Size}}
			return
		}
	}
	d.changes = append(d.changes, diskhash.Range{Offset: off, Length: n})
}

type backupReader struct {
	ctx    context.Context
	f      *os.File
	size   int64
	sparse bool
	next   int64
}

// diskhash visits a sealed regular file in ascending order. Only trust whole
// holes during index construction. Verification always reads the file back.
func (r *backupReader) Hole(off, length int64) bool {
	if !r.sparse {
		return false
	}
	if off >= r.next {
		data, err := r.f.Seek(off, unix.SEEK_DATA)
		switch {
		case errors.Is(err, unix.ENXIO):
			st, err := r.f.Stat()
			if err != nil || st.Size() != r.size {
				return false
			}
			r.next = r.size
		case err != nil || data < off || data >= r.size:
			r.sparse = false
			return false
		default:
			r.next = data
		}
	}
	return off+length <= r.next
}

func (r *backupReader) ReadAt(p []byte, off int64) (int, error) {
	return io.ReadFull(transfer.Reader(r.ctx, io.NewSectionReader(r.f, off, int64(len(p))), transfer.Read, ""), p)
}

func (d backupDisk) hash(ctx context.Context, dir string, delta *backupDelta, out io.Writer) (string, error) {
	f, err := openBackupFile(filepath.Join(dir, d.image), d.Size)
	if err != nil {
		return "", err
	}
	defer f.Close()
	var parent io.Reader
	var changes []diskhash.Range
	if delta != nil {
		if delta.disk.Disk != d.Disk {
			return "", errors.New("backup parent geometry changed")
		}
		index, err := delta.disk.openIndex(delta.base)
		if err != nil {
			return "", err
		}
		defer index.Close()
		parent, changes = index, delta.changes
	}
	image := &backupReader{ctx: ctx, f: f, size: d.Size, sparse: out != nil}
	if out == nil {
		out = io.Discard
	}
	digest, _, err := diskhash.Build(ctx, image, []diskhash.Disk{d.Disk}, parent, changes, out)
	return digest, err
}

func (m *backupManifest) buildBackupIndex(ctx context.Context, dir string) error {
	if err := m.checkBackupTrees(ctx, dir); err != nil {
		return err
	}
	// The configured VM capacity and the actual image length are separate
	// in legacy layouts. Hash exactly the sealed file, including its tail.
	st, err := os.Lstat(filepath.Join(dir, m.Files.RootFS))
	if err != nil {
		return err
	}
	if m.Instance.RootFSBinding.Managed() && st.Size() != m.Instance.RootFSSizeBytes {
		return errors.New("incomplete root LV backup")
	}
	if m.Index == nil {
		m.Index = &backupIndex{}
	}
	m.Index.RootBytes, m.Index.Digests = st.Size(), make(map[string]string)
	disks := m.backupDisks()
	var reserve int64
	for _, d := range disks {
		n, err := diskhash.Size([]diskhash.Disk{d.Disk})
		if err != nil || n > (math.MaxInt64-reserve)/2 {
			return errors.New("invalid backup index size")
		}
		reserve += 2 * n
	}
	if err := storage.CheckDiskSpace(dir, reserve); err != nil {
		return err
	}
	indexes := filepath.Join(dir, backupIndexDir)
	if err := os.Mkdir(indexes, 0700); err != nil {
		return err
	}
	for _, d := range disks {
		out, err := os.OpenFile(filepath.Join(indexes, d.index), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		digest, err := d.hash(ctx, dir, m.deltas[d.ID], out)
		if err := errors.Join(err, out.Sync(), out.Close()); err != nil {
			return err
		}
		m.Index.Digests[d.ID] = digest
	}
	if err := storage.SyncPath(indexes); err != nil {
		return err
	}
	verified := time.Now().UTC()
	var epoch string
	for _, d := range m.deltas {
		if d.epoch == "" || epoch != "" && epoch != d.epoch {
			return errors.New("invalid backup parent verification epoch")
		}
		epoch = d.epoch
		if d.verified.Before(verified) {
			verified = d.verified
		}
	}
	m.Index.Initial = verified
	m.Index.Binding = m.indexBinding()
	return m.recordVerification(dir, verified, epoch)
}

type backupVerification struct {
	At      time.Time `json:"verified_at"`
	Epoch   string    `json:"inherited_epoch,omitempty"`
	Binding string    `json:"binding"`
}

// The epoch lives outside retained generations. Absence, corruption or a
// restart during verification invalidates every inherited proof. A new full
// source can start a fresh epoch but cannot revive old receipts.
func backupEpoch(dir string) string {
	f, err := openBackupFile(filepath.Join(filepath.Dir(dir), backupEpochName), 36)
	if err != nil {
		return ""
	}
	defer f.Close()
	var b [36]byte
	if _, err := io.ReadFull(f, b[:]); err != nil || uuid.Validate(string(b[:])) != nil {
		return ""
	}
	return string(b[:])
}

func publishBackupEpoch(dir, epoch string) error {
	path := filepath.Join(filepath.Dir(dir), backupEpochName)
	return publishVolumeFile(path, path, ".epoch-", func(f *os.File) error {
		_, err := f.WriteString(epoch)
		return err
	})
}

func (m backupManifest) receipt(at time.Time, epoch string) backupVerification {
	// Include the empty epoch for independent scans as well. Pre-epoch
	// receipts cannot prove independence and must be verified again.
	binding := sha256.Sum256([]byte(m.Index.Binding + ":" + epoch + ":" + at.UTC().Format(time.RFC3339Nano)))
	return backupVerification{at, epoch, fmt.Sprintf("%x", binding)}
}

func (m backupManifest) recordVerification(dir string, at time.Time, epoch string) error {
	path := filepath.Join(dir, backupReceiptName)
	return publishVolumeJSON(path, path, ".verified-", m.receipt(at, epoch))
}

func (m backupManifest) lastFullVerification(dir string) time.Time {
	f, err := storage.OpenNoSymlinks(filepath.Join(dir, backupReceiptName), unix.O_RDONLY|unix.O_NONBLOCK)
	if err != nil {
		return time.Time{}
	}
	defer f.Close()
	var r backupVerification
	b, err := io.ReadAll(io.LimitReader(f, 1024))
	if err != nil || len(b) == 1024 || json.Unmarshal(b, &r) != nil || r.Binding != m.receipt(r.At, r.Epoch).Binding {
		return time.Time{}
	}
	if r.Epoch != "" && r.Epoch != backupEpoch(dir) {
		return time.Time{}
	}
	return r.At
}

func freshBackup(at, now time.Time, age time.Duration) bool {
	return !at.IsZero() && !at.After(now) && now.Sub(at) < age
}

func (m backupManifest) checkParentAge(now time.Time) error {
	for _, d := range m.deltas {
		if d.epoch == "" || d.epoch != backupEpoch(d.base) || !freshBackup(d.verified, now, d.maxAge) {
			return errors.New("backup parent verification expired during capture; retry for a full backup")
		}
	}
	return nil
}

// VerifyBackup runs under the same per-instance lock as deletion and restore.
func (p *Provisioner) VerifyBackup(ctx context.Context, name, id string) error {
	return p.verifyInstanceBackup(ctx, name, id, nil)
}

func (p *Provisioner) verifyInstanceBackup(ctx context.Context, name, id string, disks []vmrunner.HADisk) error {
	if err := p.store.CheckHAFence(ctx, name); err != nil {
		return err
	}
	inst, err := p.requireBackupVM(ctx, name)
	if err != nil {
		return err
	}
	m, dir, err := p.readBackupManifest(name, id)
	if err != nil {
		return err
	}
	if m.Version != indexedBackupVersion || m.Instance.ID != inst.ID {
		return errors.New("backup has no block index for this VM")
	}
	if disks != nil {
		if err := m.checkHADisks(disks); err != nil {
			return err
		}
	}
	return p.verifyBackup(transfer.WithPriority(ctx, transfer.Backup), m, dir)
}

func (p *Provisioner) verifyBackup(ctx context.Context, m backupManifest, dir string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	epoch, err := beginBackupVerification(dir)
	if err != nil {
		return err
	}
	if err := m.checkBackupTrees(ctx, dir); err != nil {
		return err
	}
	for _, d := range m.backupDisks() {
		if err := d.checkIndex(dir); err != nil {
			return err
		}
		got, err := d.hash(ctx, dir, nil, nil)
		if err != nil {
			return err
		}
		if got != d.digest {
			return fmt.Errorf("backup disk %q hash mismatch", d.ID)
		}
	}
	if len(m.Volumes) != 0 {
		actual, err := ReadVolumes(filepath.Join(dir, "volumes"))
		if err != nil || !slices.Equal(actual, m.Volumes) {
			return errors.New("backup volumes do not match manifest")
		}
	}
	current, _, err := p.readBackupManifest(m.Instance.Name, m.ID)
	if err != nil || current.Index == nil || current.Index.Binding != m.Index.Binding {
		return errors.New("backup changed during verification")
	}
	if err := m.checkBackupTrees(ctx, dir); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := m.recordVerification(dir, time.Now().UTC(), ""); err != nil {
		return err
	}
	if epoch != "" {
		return publishBackupEpoch(dir, epoch)
	}
	return nil
}

// Under the instance lock, durably withdraw trust BEFORE reading any data.
// Only a successful full scan restores the epoch held in memory. On failure
// or interruption no sweep, retained ancestor or clock comparison is needed.
func beginBackupVerification(dir string) (string, error) {
	epoch := backupEpoch(dir)
	for _, path := range []string{filepath.Join(filepath.Dir(dir), backupEpochName), filepath.Join(dir, backupReceiptName)} {
		if err := unix.Unlink(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		if err := storage.SyncPath(filepath.Dir(path)); err != nil {
			return "", err
		}
	}
	return epoch, nil
}
