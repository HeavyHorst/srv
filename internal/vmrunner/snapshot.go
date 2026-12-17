package vmrunner

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"regexp"
	"unsafe"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"

	"srv/internal/storage"
)

const (
	createSnapshotEndpoint = "/vm/create-snapshot-v1"
	sealSnapshotEndpoint   = "/vm/seal-snapshot-v1"
	snapshotReadonly       = 1 << 1 // BTRFS_SUBVOL_RDONLY
)

var snapshotStage = regexp.MustCompile(`^\.incomplete-[0-9]{8}T[0-9]{6}\.[0-9]{9}Z-[0-9]+$`)
var snapshotDiskSource = regexp.MustCompile(`^(instances/[^/]+|(templates|backups)/[^/]+/[^/]+|image-bases/[0-9a-f]{64})/disk$`)
var snapshotDiskTarget = regexp.MustCompile(`^disk-[0-9]{6}$`)

type createSnapshotRequest struct {
	Stage    string `json:"stage"`
	Source   string `json:"source"`
	Target   string `json:"target"`
	Writable bool   `json:"writable"`
}

func (req createSnapshotRequest) valid() bool {
	if !snapshotStage.MatchString(req.Stage) || filepath.Clean(req.Source) != req.Source {
		return false
	}
	if req.Source == "." {
		return req.Target == "root"
	}
	return !req.Writable && snapshotDiskSource.MatchString(req.Source) && snapshotDiskTarget.MatchString(req.Target)
}

func (c *Client) CreateSnapshot(ctx context.Context, stage, source, target string, writable bool) error {
	return c.post(ctx, createSnapshotEndpoint, createSnapshotRequest{Stage: stage, Source: source, Target: target, Writable: writable}, nil)
}

func (s *Server) handleCreateSnapshot(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		respondError(w, http.StatusMethodNotAllowed, errors.New("POST required"))
		return
	}
	var req createSnapshotRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || !req.valid() {
		respondError(w, http.StatusBadRequest, errors.New("invalid snapshot component"))
		return
	}
	if err := createSnapshot(r.Context(), filepath.Dir(s.config.InstancesDir), req); err != nil {
		respondError(w, http.StatusInternalServerError, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// Btrfs checks ownership of the source even for readonly snapshots. Pin both
// directories before asking the kernel to create a single, non-overwriting name.
func createSnapshot(ctx context.Context, dataDir string, req createSnapshotRequest) error {
	archive := filepath.Join(dataDir, ".snapshots")
	if _, err := storage.InspectSubvolume(ctx, archive); err != nil {
		return err
	}
	source, err := storage.OpenNoSymlinks(filepath.Join(dataDir, req.Source), unix.O_RDONLY|unix.O_DIRECTORY)
	if err != nil {
		return err
	}
	defer source.Close()
	var st unix.Stat_t
	if err := unix.Fstat(int(source.Fd()), &st); err != nil {
		return err
	}
	if st.Ino != 256 {
		return errors.New("snapshot source is not a subvolume root")
	}
	stage, err := storage.OpenNoSymlinks(filepath.Join(archive, req.Stage), unix.O_RDONLY|unix.O_DIRECTORY)
	if err != nil {
		return err
	}
	defer stage.Close()
	// linux/btrfs.h: btrfs_ioctl_vol_args_v2, BTRFS_IOC_SNAP_CREATE_V2.
	var args struct {
		FD             int64
		TransID, Flags uint64
		_              [4]uint64
		Name           [4040]byte
	}
	args.FD = int64(source.Fd())
	if !req.Writable {
		args.Flags = snapshotReadonly
	}
	copy(args.Name[:], req.Target)
	const create = 0x40000000 | (unsafe.Sizeof(args) << 16) | (0x94 << 8) | 23
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, stage.Fd(), create, uintptr(unsafe.Pointer(&args))); errno != 0 {
		return errno
	}
	return stage.Sync()
}

type sealSnapshotRequest struct {
	Stage string    `json:"stage"`
	UUID  uuid.UUID `json:"uuid"`
}

func (c *Client) SealSnapshot(ctx context.Context, stage, id string) error {
	u, err := uuid.Parse(id)
	if err != nil {
		return err
	}
	return c.post(ctx, sealSnapshotEndpoint, sealSnapshotRequest{Stage: stage, UUID: u}, nil)
}

func (s *Server) handleSealSnapshot(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		respondError(w, http.StatusMethodNotAllowed, errors.New("POST required"))
		return
	}
	var req sealSnapshotRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || !snapshotStage.MatchString(req.Stage) || req.UUID == uuid.Nil {
		respondError(w, http.StatusBadRequest, errors.New("invalid snapshot stage or UUID"))
		return
	}
	if err := sealSnapshot(r.Context(), filepath.Dir(s.config.InstancesDir), req); err != nil {
		respondError(w, http.StatusInternalServerError, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// The root snapshot inherits the data directory's root ownership. Only the
// runner can seal it. Check lineage and seal on the same descriptor because
// the service owns the staging directory and can rename its entries.
func sealSnapshot(ctx context.Context, dataDir string, req sealSnapshotRequest) error {
	source, err := storage.InspectSubvolume(ctx, dataDir)
	if err != nil {
		return err
	}
	f, err := storage.OpenNoSymlinks(filepath.Join(dataDir, ".snapshots", req.Stage, "root"), unix.O_RDONLY|unix.O_DIRECTORY)
	if err != nil {
		return err
	}
	defer f.Close()
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return err
	}
	if st.Ino != 256 {
		return errors.New("snapshot target is not a subvolume root")
	}
	// linux/btrfs.h: btrfs_ioctl_get_subvol_info_args, with unused fields omitted.
	var info struct {
		_          [296]byte
		UUID       uuid.UUID
		ParentUUID uuid.UUID
		_          [176]byte
	}
	const getInfo = 0x80000000 | (unsafe.Sizeof(info) << 16) | (0x94 << 8) | 60
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, f.Fd(), getInfo, uintptr(unsafe.Pointer(&info))); errno != 0 {
		return errno
	}
	if info.UUID != req.UUID || info.ParentUUID.String() != source.UUID {
		return errors.New("snapshot identity or data parent mismatch")
	}
	const setFlags = 0x40000000 | (8 << 16) | (0x94 << 8) | 26 // BTRFS_IOC_SUBVOL_SETFLAGS
	flags := uint64(snapshotReadonly)
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, f.Fd(), setFlags, uintptr(unsafe.Pointer(&flags))); errno != 0 {
		return errno
	}
	return nil
}
