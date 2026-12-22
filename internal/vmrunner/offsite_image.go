package vmrunner

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
	"srv/internal/coldstore"
	"srv/internal/model"
	"srv/internal/storage"
)

const (
	offsiteImageEndpoint = "/vm/offsite-image-v1"
	finishImagesEndpoint = "/vm/finish-offsite-images-v1"
	pruneImagesEndpoint  = "/vm/prune-offsite-images-v1"
)

// Stage is the basename of provision's private MkdirTemp directory, not a path.
type OffsiteImageRequest struct {
	Name, InstanceID, Scope, Generation, Parent, Stage, ID string
	Size                                                   int64
}

var offsiteStage = regexp.MustCompile(`^\.offsite-[0-9]{1,10}$`)

func validImageID(id string) bool {
	volume, ok := strings.CutPrefix(id, "volume-")
	return id == "rootfs" || ok && model.VolumeID.MatchString(volume)
}

func (q OffsiteImageRequest) valid(finish bool) bool {
	if !validName.MatchString(q.Name) || !canonicalColdUUID(q.InstanceID) || !canonicalColdUUID(q.Scope) || !canonicalColdUUID(q.Generation) {
		return false
	}
	if finish {
		return q.Stage == "" && q.ID == "" && q.Size == 0 && q.Parent == ""
	}
	return offsiteStage.MatchString(q.Stage) && validImageID(q.ID) && q.Size > 0 &&
		(q.Parent == "" || canonicalColdUUID(q.Parent) && q.Parent != q.Generation)
}

func (q OffsiteImageRequest) disk() BlockRequest {
	return BlockRequest{ID: q.ID, Block: BlockVolume{SizeBytes: q.Size}}
}

// OffsiteImage uses the same framed stream and transfer budget as OffsiteBlocks.
func (c *Client) OffsiteImage(ctx context.Context, q OffsiteImageRequest, begin func(string, int64, bool) error, consume func(string, int64, int64, io.Reader) error) error {
	if !q.valid(false) || begin == nil || consume == nil {
		return errors.New("invalid offsite image request")
	}
	b := backupRequest{snapshotBlocksRequest{q.Name, []BlockRequest{q.disk()}}, q.Generation, map[string]string{q.ID: q.Parent}, q.Scope}
	return c.readBackup(ctx, offsiteImageEndpoint, q, b, nil, begin, consume)
}

type finishImagesRequest struct {
	OffsiteImageRequest
	Confirm, Clear bool
}

func (q finishImagesRequest) valid(finish bool) bool {
	if q.Clear {
		// No generation on the wire: older runners must reject this request
		// rather than acknowledge it as a release of pending candidates.
		if !finish || q.Confirm || q.Generation != "" {
			return false
		}
		q.Generation = q.Scope
	}
	return (finish || !q.Confirm) && q.OffsiteImageRequest.valid(finish)
}

func (q finishImagesRequest) echo() string {
	if q.Clear {
		return q.Scope
	}
	return q.Generation
}

// FinishOffsiteImages promotes the group only after verified publication.
func (c *Client) FinishOffsiteImages(ctx context.Context, name, instanceID, scope, generation string, confirm bool) error {
	q := OffsiteImageRequest{Name: name, InstanceID: instanceID, Scope: scope, Generation: generation}
	return c.finishImages(ctx, finishImagesRequest{OffsiteImageRequest: q, Confirm: confirm})
}

// ClearOffsiteImages retires one scope after publication without image disks.
func (c *Client) ClearOffsiteImages(ctx context.Context, name, instance, scope string) error {
	q := OffsiteImageRequest{Name: name, InstanceID: instance, Scope: scope}
	return c.finishImages(ctx, finishImagesRequest{OffsiteImageRequest: q, Clear: true})
}

func (c *Client) finishImages(ctx context.Context, q finishImagesRequest) error {
	if !q.valid(true) {
		return errors.New("invalid offsite image group")
	}
	return c.postBackup(ctx, finishImagesEndpoint, q, q.echo())
}

func (s *Server) handleOffsiteImage(w http.ResponseWriter, r *http.Request) {
	var q finishImagesRequest
	finish := r.URL.Path == finishImagesEndpoint
	if r.Method != http.MethodPost || json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&q) != nil || !q.valid(finish) {
		respondError(w, http.StatusBadRequest, errors.New("invalid offsite image request"))
		return
	}
	// Acquire before runner admission (as for cold disks). Only the name lock
	// is inherited by commands: the payload lock ends before comparison/upload.
	var release func()
	if !finish {
		leave, err := s.receives.Enter(nil)
		if err != nil {
			respondBlockError(w, err)
			return
		}
		_, unlock, err := storage.AcquirePayload(r.Context(), filepath.Dir(s.config.InstancesDir))
		if err != nil {
			leave()
			respondBlockError(w, err)
			return
		}
		release = sync.OnceFunc(func() { unlock(); leave() })
		defer release()
	}
	ctx, unlock := s.lockBlock(w, r, q.Name, false)
	if unlock == nil {
		return
	}
	defer unlock()
	if err := s.coldDeletionFence(ColdRequest{Name: q.Name, InstanceID: q.InstanceID}); err != nil {
		respondBlockError(w, err)
		return
	}
	var err error
	if q.Clear {
		err = s.clearImageScope(ctx, q.Name, q.InstanceID, q.Scope)
	} else if refs, loadErr := s.imageRefs(q.OffsiteImageRequest); loadErr != nil {
		err = loadErr
	} else if finish {
		err = refs.finish(ctx, q.Generation, q.Confirm)
	} else {
		err = s.captureImage(ctx, w, refs, q.OffsiteImageRequest, release)
	}
	if err != nil {
		respondBlockError(w, err)
		return
	}
	_, _ = io.WriteString(w, q.echo())
}

func (s *Server) imageRoot() string {
	return filepath.Join(filepath.Dir(s.config.InstancesDir), ".offsite-refs")
}

func (s *Server) clearImageScope(ctx context.Context, name, instance, scope string) error {
	root := s.imageRoot()
	if err := coldPrivateDir(root, true); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	return storage.RemoveTree(ctx, filepath.Join(root, receiptKey(name+":"+instance), scope))
}

type pruneImagesRequest struct {
	Name, InstanceID string
	Images, Thin     []string
}

// The backend holds its instance lock, including across multi-disk captures.
func (c *Client) PruneOffsiteRefs(ctx context.Context, name, instance string, images, thin []string) error {
	return c.postBackup(ctx, pruneImagesEndpoint, pruneImagesRequest{name, instance, images, thin}, instance)
}

func (s *Server) handlePruneImages(w http.ResponseWriter, r *http.Request) {
	var q pruneImagesRequest
	if r.Method != http.MethodPost || json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&q) != nil || !validName.MatchString(q.Name) || !canonicalColdUUID(q.InstanceID) {
		respondError(w, http.StatusBadRequest, errors.New("invalid image cleanup request"))
		return
	}
	for _, scope := range slices.Concat(q.Images, q.Thin) {
		if !canonicalColdUUID(scope) {
			respondError(w, http.StatusBadRequest, errors.New("invalid retained image scope"))
			return
		}
	}
	ctx, unlock := s.lockBlock(w, r, q.Name, false)
	if unlock == nil {
		return
	}
	defer unlock()
	if err := s.pruneOffsiteBlocks(ctx, q.Name, q.Thin); err != nil {
		respondBlockError(w, err)
		return
	}
	dir := filepath.Join(s.imageRoot(), receiptKey(q.Name+":"+q.InstanceID))
	if err := storage.ValidatePath(dir); err != nil {
		respondBlockError(w, err)
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		respondBlockError(w, err)
		return
	}
	for _, e := range entries {
		if !canonicalColdUUID(e.Name()) {
			continue
		}
		if slices.Contains(q.Images, e.Name()) {
			// Under the backend instance lock no publication can still be in flight.
			var refs *imageRefs
			refs, err = s.imageRefs(OffsiteImageRequest{Name: q.Name, InstanceID: q.InstanceID, Scope: e.Name()})
			if err == nil {
				err = refs.finish(ctx, refs.Pending.Generation, false)
			}
		} else {
			err = s.clearImageScope(ctx, q.Name, q.InstanceID, e.Name())
		}
		if err != nil {
			respondBlockError(w, err)
			return
		}
	}
	_, _ = io.WriteString(w, q.InstanceID)
}

func (s *Server) removeOffsiteImages(ctx context.Context, name, instanceID string) error {
	return s.clearImageScope(ctx, name, instanceID, "")
}

// Only this atomic record grants parent status. A crash before/after its
// rename leaves at most an unreferenced generation, never a partial promotion.
type imageRefs struct {
	dir                string
	Confirmed, Pending imageGroup
}

type imageGroup struct {
	Generation string
	Disks      map[string]imageRef
	COWBytes   int64
}

type imageRef struct {
	Filesystem, UUID string
	Size             int64
	coldstore.ImageInode
	Parent  string `json:",omitempty"`
	Skipped bool   `json:",omitempty"`
}

func (s *Server) imageRefs(q OffsiteImageRequest) (*imageRefs, error) {
	root := s.imageRoot()
	if err := storage.ValidatePath(root); err != nil {
		return nil, err
	}
	if err := os.Mkdir(root, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	if err := coldPrivateDir(root, true); err != nil {
		return nil, err
	}
	dir := filepath.Join(root, receiptKey(q.Name+":"+q.InstanceID), q.Scope)
	if err := storage.ValidatePath(dir); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	refs := &imageRefs{dir: dir}
	f, err := storage.OpenNoSymlinks(filepath.Join(dir, "state"), unix.O_RDONLY|unix.O_NONBLOCK)
	if errors.Is(err, os.ErrNotExist) {
		return refs, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if err := json.NewDecoder(io.LimitReader(f, 2<<20)).Decode(refs); err != nil {
		return nil, err
	}
	for _, g := range []imageGroup{refs.Confirmed, refs.Pending} {
		if g.Generation != "" && (!canonicalColdUUID(g.Generation) || g.Disks == nil) {
			return nil, errors.New("invalid offsite generation")
		}
	}
	if refs.Pending.Generation != "" && refs.Pending.Generation == refs.Confirmed.Generation {
		return nil, errors.New("ambiguous offsite image generation")
	}
	return refs, nil
}

func (r *imageRefs) save(ctx context.Context) error {
	if err := atomicColdJSON(filepath.Join(r.dir, "state"), r, 0600); err != nil {
		return err
	}
	return r.removeOrphans(ctx, true)
}

func (r *imageRefs) removeOrphans(ctx context.Context, synced bool) error {
	entries, err := os.ReadDir(r.dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		id := entry.Name()
		if canonicalColdUUID(id) && id != r.Confirmed.Generation && id != r.Pending.Generation {
			// A visible rename is not proof that the directory sync succeeded.
			if !synced {
				if err := syncColdStateDir(r.dir); err != nil {
					return err
				}
				synced = true
			}
			if err := storage.RemoveTree(ctx, filepath.Join(r.dir, id)); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *imageRefs) finish(ctx context.Context, generation string, confirm bool) error {
	if generation == "" || r.Pending.Generation != generation {
		if confirm && (generation == "" || r.Confirmed.Generation != generation) {
			return errors.New("missing offsite image group")
		}
		// Retry the barrier even without orphans before acknowledging a replay.
		if confirm {
			if err := syncColdStateDir(r.dir); err != nil {
				return err
			}
		}
		return r.removeOrphans(ctx, confirm)
	}
	if confirm {
		if len(r.Pending.Disks) == 0 {
			return errors.New("empty offsite image group")
		}
		for id, ref := range r.Pending.Disks {
			if ref == (imageRef{Skipped: true}) {
				delete(r.Pending.Disks, id)
				continue
			}
			if !validImageID(id) || !r.matchesCandidate(ctx, id, ref) {
				return errors.New("offsite candidate or parent changed before confirmation")
			}
		}
		r.Confirmed = r.Pending
	}
	r.Pending = imageGroup{}
	return r.save(ctx)
}

func inspectImage(ctx context.Context, disk string) (imageRef, error) {
	id, err := storage.ValidateDiskSubvolume(ctx, disk)
	if err != nil {
		return imageRef{}, err
	}
	if !canonicalColdUUID(id.UUID) || id.ReceivedUUID != "" {
		return imageRef{}, errors.New("not a local offsite image")
	}
	if err := storage.RequireReadonly(ctx, disk); err != nil {
		return imageRef{}, err
	}
	fs, err := storage.FilesystemUUID(disk)
	if err != nil {
		return imageRef{}, err
	}
	path := filepath.Join(disk, "rootfs.img")
	st, err := os.Lstat(path)
	if err != nil {
		return imageRef{}, err
	}
	inode, err := offsiteInode(path, st.Size())
	return imageRef{Filesystem: fs, UUID: id.UUID, Size: st.Size(), ImageInode: inode}, err
}

func (ref imageRef) matches(ctx context.Context, disk string) bool {
	ref.Parent = "" // Dependency during capture, not part of this disk's identity.
	actual, err := inspectImage(ctx, disk)
	return err == nil && actual == ref
}

func (r *imageRefs) matchesCandidate(ctx context.Context, id string, ref imageRef) bool {
	if !ref.matches(ctx, filepath.Join(r.dir, r.Pending.Generation, id, "disk")) {
		return false
	}
	return ref.Parent == "" || ref.Parent == r.Confirmed.Generation &&
		r.Confirmed.Disks[id].matches(ctx, filepath.Join(r.dir, ref.Parent, id, "disk"))
}

func (q OffsiteImageRequest) openPinned(instances string) (*os.File, error) {
	f, err := storage.OpenNoSymlinks(filepath.Join(instances, q.Name, q.Stage, q.ID), unix.O_RDONLY|unix.O_NONBLOCK)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() != q.Size || st.Sys().(*syscall.Stat_t).Nlink != 1 {
		f.Close()
		return nil, errors.New("invalid pinned offsite image")
	}
	return f, nil
}

var offsiteImageDelta = coldstore.LocalDelta
var offsiteReflink = unix.IoctlFileClone
var offsiteInode = coldstore.InspectImageInode
var offsiteAvailable = storage.AvailableDiskSpace

// Reserve room for overwriting all allocated extents retained by this group,
// not the logical length of sparse images. Linux st_blocks uses 512-byte units.
func (g *imageGroup) admit(available, blocks int64) error {
	if blocks < 0 || g.COWBytes < 0 || g.COWBytes > math.MaxInt64-storage.PackMetadataBytes || blocks > (math.MaxInt64-storage.PackMetadataBytes-g.COWBytes)/512 {
		return errors.New("invalid offsite CoW estimate")
	}
	if err := storage.CheckAvailableSpace(available, storage.PackMetadataBytes+g.COWBytes+blocks*512); err != nil {
		return err
	}
	g.COWBytes += blocks * 512
	return nil
}

func cloneOffsiteImage(ctx context.Context, src *os.File, parent, disk string) (imageRef, error) {
	if err := storage.ValidatePath(disk); err != nil {
		return imageRef{}, err
	}
	if err := os.MkdirAll(filepath.Dir(disk), 0700); err != nil {
		return imageRef{}, err
	}
	flags := os.O_WRONLY | unix.O_NOFOLLOW
	if parent != "" {
		if err := storage.SnapshotSubvolume(ctx, parent, disk, false); err != nil {
			return imageRef{}, err
		}
	} else {
		if err := storage.CreateSubvolume(ctx, disk); err != nil {
			return imageRef{}, err
		}
		flags |= os.O_CREATE | os.O_EXCL
	}
	// Replace the extents, not the inode inherited from the parent snapshot.
	dst, err := os.OpenFile(filepath.Join(disk, "rootfs.img"), flags, 0600)
	if err != nil {
		return imageRef{}, err
	}
	if err := errors.Join(offsiteReflink(int(dst.Fd()), int(src.Fd())), dst.Sync(), dst.Close()); err != nil {
		return imageRef{}, err
	}
	if _, err := storage.Command(ctx, "property", "set", "-ts", disk, "ro", "true"); err != nil {
		return imageRef{}, err
	}
	return inspectImage(ctx, disk)
}

func (s *Server) captureImage(ctx context.Context, w http.ResponseWriter, r *imageRefs, q OffsiteImageRequest, release func()) error {
	src, err := q.openPinned(s.config.InstancesDir)
	if err != nil {
		return err
	}
	defer src.Close()
	if _, seen := r.Pending.Disks[q.ID]; r.Confirmed.Generation == q.Generation || r.Pending.Generation == q.Generation && seen {
		return errors.New("reused offsite image generation")
	}
	// Provision holds the store lock across all disks and publication. A new
	// generation supersedes any interrupted job for this scope, not its parent.
	if r.Pending.Generation != q.Generation {
		r.Pending = imageGroup{Generation: q.Generation, Disks: make(map[string]imageRef)}
	}
	// Bound both generations together below the 2 MiB state reader limit.
	if len(r.Pending.Disks) >= 2048 {
		return errors.New("too many offsite images")
	}
	// An interrupted disk must fail confirmation of the whole group.
	r.Pending.Disks[q.ID] = imageRef{}
	if err := r.save(ctx); err != nil {
		return err
	}
	st, err := src.Stat()
	if err != nil {
		return err
	}
	available, err := offsiteAvailable(r.dir)
	if err != nil {
		return err
	}
	d := backupDisk{request: q.disk(), scope: q.Scope, file: src, ranges: []backupRange{{0, q.Size}}}
	pin := st.Sys().(*syscall.Stat_t)
	if err := r.Pending.admit(available, pin.Blocks); err != nil {
		release()
		s.log.Warn("full offsite scan without retaining image", "name", q.Name, "disk", q.ID, "err", err)
		return s.streamImage(ctx, w, r, q, &d, imageRef{Skipped: true}, pin)
	}
	var parent string
	prev := r.Confirmed.Disks[q.ID]
	if q.Parent != "" {
		path := filepath.Join(r.dir, q.Parent, q.ID, "disk")
		if q.Parent == r.Confirmed.Generation && prev.Size == q.Size && prev.matches(ctx, path) {
			parent = path
		} else {
			s.log.Warn("full offsite scan: no matching immutable parent", "name", q.Name, "disk", q.ID)
		}
	}
	disk := filepath.Join(r.dir, q.Generation, q.ID, "disk")
	ref, err := cloneOffsiteImage(ctx, src, parent, disk)
	release()
	if err != nil {
		return err
	}
	if ref.Size != q.Size || parent != "" && ref.Filesystem != prev.Filesystem {
		return errors.New("unexpected offsite child geometry or filesystem")
	}
	f, err := storage.OpenNoSymlinks(filepath.Join(disk, "rootfs.img"), unix.O_RDONLY)
	if err != nil {
		return err
	}
	defer f.Close()
	d.file = f
	if parent != "" {
		ref.Parent = q.Parent
		ranges, _, err := offsiteImageDelta(ctx, parent, disk, prev.UUID, ref.UUID, q.Size)
		if err != nil {
			s.log.Warn("full offsite scan: local delta unavailable", "name", q.Name, "disk", q.ID, "err", err)
		} else {
			d.delta = true
			d.ranges = make([]backupRange, len(ranges))
			for i, change := range ranges {
				d.ranges[i] = backupRange(change)
			}
		}
	}
	return s.streamImage(ctx, w, r, q, &d, ref, nil)
}

func (s *Server) streamImage(ctx context.Context, w http.ResponseWriter, r *imageRefs, q OffsiteImageRequest, d *backupDisk, ref imageRef, pin *syscall.Stat_t) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	if err := d.writeRanges(ctx, &offsiteWriter{w, time.Now()}); err != nil {
		s.log.Warn("stream offsite image", "name", q.Name, "disk", q.ID, "err", err)
		panic(http.ErrAbortHandler)
	}
	if ref.Skipped {
		// Read the original open pin to EOF, never reopen by path. A write,
		// resize or unlink during the scan must not yield a generation echo.
		st, err := d.file.Stat()
		if err != nil || st.Size() != q.Size || st.Sys().(*syscall.Stat_t).Ctim != pin.Ctim {
			panic(http.ErrAbortHandler)
		}
	} else if !r.matchesCandidate(ctx, q.ID, ref) {
		panic(http.ErrAbortHandler)
	}
	if ctx.Err() != nil {
		panic(http.ErrAbortHandler)
	}
	r.Pending.Disks[q.ID] = ref
	if err := r.save(ctx); err != nil {
		s.log.Warn("record offsite candidate", "name", q.Name, "disk", q.ID, "err", err)
		panic(http.ErrAbortHandler)
	}
	if err := binary.Write(w, binary.BigEndian, backupRange{q.Size, 0}); err != nil {
		panic(http.ErrAbortHandler)
	}
	return nil
}
