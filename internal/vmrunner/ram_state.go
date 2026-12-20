package vmrunner

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	firecracker "github.com/firecracker-microvm/firecracker-go-sdk"
	"golang.org/x/sys/unix"
	"srv/internal/model"
	"srv/internal/orbguest"
	"srv/internal/storage"
)

// A suspend image belongs to one incarnation and one stopped attempt. It is
// never a template or a backup: the disk must remain exactly as it was paused.
type ramState struct {
	LVPhase         string    `json:",omitempty"`
	pins            ramDrives // Resume only; owned by the caller through launch.
	Attempt         StartResultRequest
	Config          string
	Disk            fileStamp
	Volumes         map[string]fileStamp `json:",omitempty"`
	Binary          string
	SnapshotVersion string
	// A cache entry may be dropped at any time: its guest froze its disks
	// before the save. Manifests without the field are never dropped.
	Cache   bool `json:",omitempty"`
	SavedAt time.Time
}

type fileStamp struct {
	Inode      uint64
	Size       int64
	Mtime      unix.Timespec
	LVIdentity string `json:",omitempty"`
	Binding    string `json:",omitempty"`
}

func stampFile(path string) (fileStamp, error) {
	return stampDrive(path, "")
}

func stampDrive(path, mounted string) (fileStamp, error) {
	f, err := storage.OpenNoSymlinks(path, unix.O_PATH)
	if err != nil {
		return fileStamp{}, err
	}
	defer f.Close()
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return fileStamp{}, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return fileStamp{}, fmt.Errorf("not a regular file: %s", path)
	}
	if mounted != "" {
		var drive unix.Stat_t
		if err := unix.Lstat(mounted, &drive); err != nil {
			return fileStamp{}, fmt.Errorf("check jailed drive %s: %w", mounted, err)
		}
		if st.Dev != drive.Dev || st.Ino != drive.Ino {
			return fileStamp{}, fmt.Errorf("%s no longer matches jailed drive %s", path, mounted)
		}
	}
	return fileStamp{Inode: st.Ino, Size: st.Size, Mtime: st.Mtim}, nil
}

// A running VMM uses pinned bind mounts, not necessarily the current files at
// the instance paths. Check the mapping before pause and again at capture.
func (s *Server) stampDisks(ctx context.Context, r *startReceipt, jailRoot string, preflight bool, drives ramDrives) (fileStamp, map[string]fileStamp, error) {
	name, ids := r.Name, r.Volumes
	if r.RootLV != (r.RootFS != nil) {
		return fileStamp{}, nil, errors.New("missing LV root binding; cold-start before suspending")
	}
	bind := bindBlockDrives(name, drives)
	stamp := func(index int, id, path string, b *BlockVolume) (fileStamp, error) {
		var mounted string
		if jailRoot != "" {
			mounted = filepath.Join(jailRoot, fmt.Sprintf("drive-%d", index))
		}
		if b == nil {
			return stampDrive(path, mounted)
		}
		if b.Device != "" || b.Storage == "" {
			return fileStamp{}, errors.New("RAM snapshots are unsupported for RAW devices")
		}
		if err := bind(index, id, *b); err != nil {
			return fileStamp{}, err
		}
		return drives[index].stampRAMLV(ctx, mounted, r.PID, preflight)
	}
	disk, err := stamp(0, RootClaimID(r.InstanceID), filepath.Join(s.config.InstancesDir, name, "disk", "rootfs.img"), r.RootFS)
	if err != nil {
		return fileStamp{}, nil, fmt.Errorf("stamp rootfs: %w", err)
	}
	stamps := make(map[string]fileStamp, len(ids))
	for i, id := range ids {
		if !dataVolumeID.MatchString(id) || (i > 0 && id <= ids[i-1]) {
			return fileStamp{}, nil, errors.New("invalid or unordered data volume IDs")
		}
		path := filepath.Join(s.config.InstancesDir, name, "volumes", id, "data.img")
		block, err := readBlockBinding(filepath.Dir(path))
		if err != nil {
			return fileStamp{}, nil, err
		}
		volume, err := stamp(i+1, id, path, block)
		if err != nil {
			return fileStamp{}, nil, fmt.Errorf("stamp volume %q: %w", id, err)
		}
		stamps[id] = volume
	}
	if jailRoot != "" {
		// Old receipts did not record attachments. Never infer them from
		// today's attachment markers or save a root-only image by mistake.
		if _, err := os.Lstat(filepath.Join(jailRoot, fmt.Sprintf("drive-%d", len(ids)+1))); !errors.Is(err, os.ErrNotExist) {
			return fileStamp{}, nil, errors.New("cannot verify jailed drives against start receipt; cold-start before suspending")
		}
	}
	return disk, stamps, nil
}

func resumeConfig(req StartRequest) string {
	req.RequestID, req.HostBootID = "", ""
	req.Bootstrap = Bootstrap{}
	req.DiscardState = false
	req.ShutdownTimeoutSeconds = 0 // Runner policy does not affect the saved guest.
	b, _ := json.Marshal(req)
	return receiptKey(string(b))
}

func (s *Server) ramStateDir(name string) string {
	return filepath.Join(s.config.InstancesDir, name, "ram-state")
}

func (s *Server) readRAMState(name string) (*ramState, error) {
	dir := s.ramStateDir(name)
	if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	if err := storage.ValidatePath(filepath.Join(dir, "state.json")); err != nil {
		return nil, err
	}
	b, err := os.ReadFile(filepath.Join(dir, "state.json"))
	if err != nil {
		return nil, fmt.Errorf("incomplete RAM state: %w", err)
	}
	var state ramState
	if err := json.Unmarshal(b, &state); err != nil {
		return nil, err
	}
	if state.Attempt.Name != name || state.Attempt.Validate() != nil || state.Config == "" {
		return nil, errors.New("invalid RAM state identity")
	}
	return &state, nil
}

func (state *ramState) evictable() bool {
	return state != nil && state.Cache && state.LVPhase != ramOpening
}

// Rename first: a crash must never leave ram-state without its manifest.
// Every discard and every start also removes what such a crash left behind.
func (s *Server) removeRAMState(name string, state *ramState) error {
	if state != nil && state.LVPhase != "" {
		if err := s.discardRAMProtection(state); err != nil {
			return err
		}
	}
	dir := s.ramStateDir(name)
	doomed := filepath.Join(filepath.Dir(dir), ".ram-state-discarded")
	if err := storage.ValidatePath(dir); err != nil {
		return err
	}
	if err := os.RemoveAll(doomed); err != nil {
		return err
	}
	if state == nil {
		return nil
	}
	if err := os.Rename(dir, doomed); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	if err := os.RemoveAll(doomed); err != nil {
		return err
	}
	return syncDirectory(filepath.Dir(dir))
}

const (
	strictSaveTimeout = 9 * time.Minute // Baseline for file-only snapshots.
	cacheSaveTimeout  = 3 * time.Minute // Leave time to resume, thaw and shut down.
)

func (s *Server) snapshotMemoryMiB(ctx context.Context, socket string) (int64, error) {
	var cfg struct {
		MemoryMiB int64 `json:"mem_size_mib"`
	}
	if err := s.doFirecrackerAPIRequest(ctx, socket, http.MethodGet, "/machine-config", nil, http.StatusOK, &cfg); err != nil {
		return 0, err
	}
	if cfg.MemoryMiB <= 0 || cfg.MemoryMiB > (math.MaxInt64-ramStateHeadroom)/miBBytes {
		return 0, errors.New("VMM reports invalid guest memory to save")
	}
	return cfg.MemoryMiB, nil
}

// Probe the actual rename boundary, including distinct mounts of one device
// and Btrfs subvolumes. Reject unsupported layouts before recording save intent.
func (s *Server) checkRAMStateLayout(ctx context.Context, r *startReceipt, cache bool) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	name := r.Name
	jail, err := resolveJailerRuntimePaths(s.config.JailerBaseDir, s.config.FirecrackerBinary, name)
	if err != nil {
		return err
	}
	source, err := os.CreateTemp(jail.RootDir, ".ram-layout-")
	if err != nil {
		return err
	}
	defer os.Remove(source.Name())
	if err := source.Close(); err != nil {
		return err
	}
	target, err := os.CreateTemp(filepath.Join(s.config.InstancesDir, name), ".ram-layout-")
	if err != nil {
		return err
	}
	defer os.Remove(target.Name())
	if err := target.Close(); err != nil {
		return err
	}
	if err := os.Rename(source.Name(), target.Name()); err != nil {
		return fmt.Errorf("RAM state requires jailer and instance directories on the same rename-compatible filesystem/subvolume: %w", err)
	}
	drives := make(ramDrives)
	defer drives.close()
	if _, _, err = s.stampDisks(ctx, r, jail.RootDir, true, drives); err != nil {
		return err
	}
	memory, err := s.snapshotMemoryMiB(ctx, filepath.Join(s.config.InstancesDir, name, "firecracker.sock"))
	if err != nil {
		return err
	}
	limit := strictSaveTimeout
	if cache {
		limit = cacheSaveTimeout
	}
	if memory > int64((limit-30*time.Second)/time.Second)*128 {
		return errors.New("RAM snapshot exceeds save time budget")
	}
	return ctx.Err()
}

// Takes ownership of an already opened file. /proc/PID/exe deliberately follows
// the kernel's link to the verified VMM, not the possibly replaced installation.
func ramBinaryDigest(f *os.File) (string, error) {
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}

const ramStateHeadroom = 256 * miBBytes

var errInsufficientRAMStateDisk = errors.New("insufficient disk space for full RAM state plus 256 MiB headroom")

func diskFree(path string) (int64, error) {
	var space unix.Statfs_t
	if err := unix.Statfs(path, &space); err != nil {
		return 0, err
	}
	return int64(min(space.Bavail*uint64(space.Bsize), math.MaxInt64)), nil
}

var snapshotVersionOutput = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+$`)

// Execute the opened inode, not its installation path. ExtraFiles keeps it
// available even when the producer exits or the installed binary is replaced.
// Firecracker prints v<snapshot-format-version>; compare it exactly, not by
// Firecracker release or a semver compatibility heuristic.
func ramSnapshotVersion(ctx context.Context, binary *os.File) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/proc/self/fd/3", "--snapshot-version")
	cmd.ExtraFiles = []*os.File{binary}
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("query Firecracker snapshot format: %w", err)
	}
	// The version is the first line; recent Firecracker builds also print an
	// exit log to stdout. Do not mistake that log for part of the format ID.
	line, _, _ := strings.Cut(string(out), "\n")
	version := strings.TrimSpace(line)
	if !snapshotVersionOutput.MatchString(version) {
		return "", fmt.Errorf("invalid Firecracker snapshot format output: %q", version)
	}
	return version, nil
}

func (s *Server) snapshotCgroup(r *startReceipt) (string, string, error) {
	root, err := s.delegatedCgroupRoot()
	if err != nil {
		return "", "", err
	}
	group, pool, err := resolveFirecrackerCgroupPath(root, r.Name)
	if err != nil {
		return "", "", err
	}
	pids, err := readCgroupPIDs(filepath.Join(group, "cgroup.procs"))
	if err != nil {
		return "", "", err
	}
	if !slices.Contains(pids, r.PID) {
		return "", "", fmt.Errorf("snapshot cgroup %s does not contain VMM pid %d", group, r.PID)
	}
	return group, pool, nil
}

// A strict retry can arrive before or after the cache stop closed its receipt.
func (s *Server) retainRAMState(state *ramState) error {
	if state.LVPhase == ramOpening {
		return errors.New("cannot retain RAM after disk unlock began")
	}
	dir := s.ramStateDir(state.Attempt.Name)
	if !state.Cache {
		return syncDirectory(dir) // Retry a failed sync after manifest rename.
	}
	state.Cache = false
	return atomicColdJSON(filepath.Join(dir, "state.json"), state, 0600)
}

// Called while holding the lifecycle lock and a verified pidfd. Persist the
// complete image before killing the paused VM; retries never resume the source.
func (s *Server) saveRAMState(ctx context.Context, r *startReceipt, action stopAction) error {
	// Keep the lifecycle lock across HTTP disconnects while the VMM writes RAM.
	cache := r.stopIntent() == model.StopCache
	timeout := strictSaveTimeout
	if cache {
		timeout = cacheSaveTimeout
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()
	if r.ResumeConfig == "" {
		return errors.New("VM predates RAM-state support; cold-start it before suspending")
	}
	state, err := s.readRAMState(r.Name)
	if err != nil {
		return err
	}
	if state != nil {
		if state.Attempt != r.StartResultRequest {
			return errors.New("RAM state belongs to another attempt")
		}
		if state.Cache && !cache {
			if err := s.retainRAMState(state); err != nil {
				return err
			}
		}
		// Retry a failed directory sync before acknowledging the saved image.
		return syncDirectory(filepath.Dir(s.ramStateDir(r.Name)))
	}
	if action == stopRecoverCapture {
		return errors.New("interrupted cache save may have left the guest frozen")
	}
	jail, err := resolveJailerRuntimePaths(s.config.JailerBaseDir, s.config.FirecrackerBinary, r.Name)
	if err != nil {
		return err
	}
	stage := filepath.Join(jail.RootDir, "ram-save")
	socket := filepath.Join(s.config.InstancesDir, r.Name, "firecracker.sock")
	// Firecracker's API is synchronous. Wait for a timed-out snapshot/create
	// to finish before reclaiming its unpublished output files on retry.
	memory, err := s.snapshotMemoryMiB(ctx, socket)
	if err != nil {
		return err
	}
	need := memory * miBBytes
	// Everything that can refuse a cache save runs before admission: admission
	// deletes other VMs' images, and must not do so for a save that then fails.
	if cache && need > s.config.RAMCacheBytes {
		return fmt.Errorf("guest RAM of %d bytes exceeds the %d byte RAM cache", need, s.config.RAMCacheBytes)
	}
	group, pool, err := s.snapshotCgroup(r)
	if err != nil {
		return err
	}
	limit, err := readInt64File(filepath.Join(group, "memory.max"))
	if err != nil {
		return err
	}
	if pool != "" {
		lock, err := s.lockPoolMemory(pool, r.Name)
		if err != nil {
			return err
		}
		defer lock.Close()
	}
	// The synchronous API fence above excludes a writer from a prior attempt.
	// Drop its dirty pages before counting available pool or disk space.
	if err := os.RemoveAll(stage); err != nil {
		return err
	}
	if pool != "" {
		poolLimit, err := readInt64File(filepath.Join(pool, "memory.max"))
		if err != nil {
			return err
		}
		used, err := readInt64File(filepath.Join(pool, "memory.current"))
		if err != nil {
			return err
		}
		if poolLimit > 0 && poolLimit-used < need {
			return errors.New("insufficient memory pool headroom for RAM snapshot")
		}
	}
	if err := os.Mkdir(stage, 0700); err != nil {
		return err
	}
	if err := os.Chown(stage, s.config.JailerUID, s.config.JailerGID); err != nil {
		return err
	}
	runningBinary, err := os.Open(fmt.Sprintf("/proc/%d/exe", r.PID))
	if err != nil {
		return err
	}
	version, err := ramSnapshotVersion(ctx, runningBinary)
	if err != nil {
		runningBinary.Close()
		return err
	}
	binary, err := ramBinaryDigest(runningBinary)
	if err != nil {
		return err
	}
	if action == stopFreezeAndCapture {
		// Nothing may write between the freeze and the pause, so no file can
		// exist only in the saved RAM.
		guest := filepath.Join(s.config.InstancesDir, r.Name, "orb.vsock")
		freezeCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		// A missing guest agent is safe to skip; after dispatching Freeze,
		// even a lost reply must be treated as a possibly frozen guest.
		if err := orbguest.Ping(freezeCtx, guest); err != nil {
			return fmt.Errorf("contact guest before freeze: %w", err)
		}
		r.CacheStopPhase = cacheStopFreezing
		if err := s.writeReceipt(*r); err != nil {
			return err
		}
		if err := orbguest.Freeze(freezeCtx, guest); err != nil {
			return fmt.Errorf("freeze guest filesystems: %w", err)
		}
		release, err := s.reserveRAMCache(ctx, r.Name, need, stage)
		if err != nil {
			return err
		}
		defer release()
	} else if free, err := s.diskFree(stage); err != nil {
		return err
	} else if need+ramStateHeadroom > free {
		return errInsufficientRAMStateDisk
	}
	if err := s.doFirecrackerAPIRequest(ctx, socket, http.MethodPatch, "/vm", map[string]string{"state": "Paused"}, http.StatusNoContent, nil); err != nil {
		return err
	}
	// Firecracker writes the full guest in a buffered write. Dirty and writeback
	// pages count against the VMM until Btrfs can flush them. Only the paused
	// producer may borrow one image worth of cache, until its cgroup is removed.
	if pool == "" && limit > 0 {
		if r.PreSaveMemoryMax == 0 {
			r.PreSaveMemoryMax = limit
			if err := s.writeReceipt(*r); err != nil {
				return err
			}
		}
		if err := writeCgroupValue(group, "memory.max", strconv.FormatInt(r.PreSaveMemoryMax+need, 10)); err != nil {
			return fmt.Errorf("VM remains paused; retry stop after fixing RAM snapshot headroom: %w", err)
		}
	}
	if err := s.doFirecrackerAPIRequest(ctx, socket, http.MethodPut, "/snapshot/create", map[string]string{
		"snapshot_type": "Full", "snapshot_path": "ram-save/vmstate", "mem_file_path": "ram-save/memory",
	}, http.StatusNoContent, nil); err != nil {
		return fmt.Errorf("VM remains paused; retry stop to finish saving RAM: %w", err)
	}
	state = &ramState{Attempt: r.StartResultRequest, Config: r.ResumeConfig, Binary: binary, SnapshotVersion: version, Cache: cache, SavedAt: time.Now().UTC()}
	// Full snapshot creation has drained the backends. The guest remains
	// paused until exit (or until cache fallback abandons the image).
	drives := make(ramDrives)
	defer drives.close()
	state.Disk, state.Volumes, err = s.stampDisks(ctx, r, jail.RootDir, false, drives)
	if err != nil {
		return err
	}
	if len(drives) != 0 {
		state.LVPhase = ramSealing
	}
	for _, name := range []string{"vmstate", "memory"} {
		path := filepath.Join(stage, name)
		f, err := storage.OpenNoSymlinks(path, unix.O_RDONLY)
		if err != nil {
			return err
		}
		err = errors.Join(f.Chmod(0600), f.Sync(), f.Close())
		if err != nil {
			return err
		}
	}
	if err := atomicColdJSON(filepath.Join(stage, "state.json"), state, 0600); err != nil {
		return err
	}
	if err := os.Rename(stage, s.ramStateDir(r.Name)); err != nil {
		return err
	}
	return errors.Join(syncDirectory(jail.RootDir), syncDirectory(filepath.Join(s.config.InstancesDir, r.Name)))
}

func (s *Server) checkRAMState(ctx context.Context, req StartRequest) (*ramState, error) {
	state, err := s.readRAMState(req.Name)
	if err != nil {
		return nil, err
	}
	if req.DiscardState || state == nil {
		return nil, s.removeRAMState(req.Name, state)
	}
	// Even a format change or a cache fallback must not decide for the
	// operator after we may have restored write access to a disk.
	if state.LVPhase == ramOpening {
		return nil, errors.New("incomplete RAM protection; use start --discard-state")
	}
	discard, err := s.ramStateUnusable(ctx, req, state)
	// A disconnected caller is not evidence that the cache is stale. Do not
	// accept a cold launch after canceled verification.
	if ctx.Err() != nil {
		state.pins.close()
		return nil, ctx.Err()
	}
	if discard != "" || err != nil {
		state.pins.close()
	}
	if err != nil && state.evictable() {
		discard, err = err.Error(), nil
	}
	if err != nil {
		return nil, err
	}
	if discard != "" {
		s.log.Warn("discarding RAM snapshot; cold boot with existing disk", "name", req.Name, "reason", discard)
		state.pins = nil
		return nil, s.removeRAMState(req.Name, state)
	}
	return state, nil
}

// A reason means the image can never resume here and the disk boots alone.
// An error refuses the start: the operator decides whether to discard.
func (s *Server) ramStateUnusable(ctx context.Context, req StartRequest, state *ramState) (string, error) {
	if state.Attempt.InstanceID != req.InstanceID || state.Config != resumeConfig(req) {
		return "", errors.New("RAM state does not match VM configuration; use start --discard-state")
	}
	r, err := s.readReceipt(state.Attempt)
	if err != nil {
		return "", err
	}
	if r == nil || r.State != "closed" || !r.SaveState {
		return "", errors.New("RAM state source has not finished stopping")
	}
	if r.RootLV != (req.RootFS != nil) || req.RootFS != nil && (r.RootFS == nil || *r.RootFS != *req.RootFS) {
		return "", errors.New("RAM state does not match rootfs binding; use start --discard-state")
	}
	if !slices.Equal(r.Volumes, req.Volumes) || len(state.Volumes) != len(req.Volumes) {
		return "", errors.New("RAM state does not match attached volumes; use start --discard-state")
	}
	state.pins = make(ramDrives)
	disk, volumes, err := s.stampDisks(ctx, r, "", false, state.pins)
	if err != nil {
		return "", fmt.Errorf("verify suspended volumes: %w; use start --discard-state", err)
	}
	if disk != state.Disk {
		return "", errors.New("disk changed since suspend; use start --discard-state")
	}
	if !maps.Equal(volumes, state.Volumes) {
		return "", errors.New("volume changed since suspend; use start --discard-state")
	}
	if state.SnapshotVersion == "" {
		return "snapshot manifest has no format version", nil
	}
	f, err := storage.OpenNoSymlinks(s.config.FirecrackerBinary, unix.O_RDONLY)
	if err != nil {
		return "", err
	}
	defer f.Close()
	version, err := ramSnapshotVersion(ctx, f)
	if err != nil {
		return "", err
	}
	if version != state.SnapshotVersion {
		return fmt.Sprintf("Firecracker snapshot format mismatch: saved %s, installed %s", state.SnapshotVersion, version), nil
	}
	return "", s.unlockRAMDrives(ctx, state)
}

// Consume before any guest instruction can run. The accepted start receipt
// fences uncertain launches; a failed restore must never replay the same RAM.
func (s *Server) configureRAMRestore(m *firecracker.Machine, req StartRequest, jail jailerRuntimePaths) error {
	if err := os.MkdirAll(jail.RootDir, 0755); err != nil {
		return err
	}
	stage := filepath.Join(jail.RootDir, "ram-resume")
	if err := os.Rename(s.ramStateDir(req.Name), stage); err != nil {
		return err
	}
	if err := errors.Join(syncDirectory(jail.RootDir), syncDirectory(filepath.Join(s.config.InstancesDir, req.Name))); err != nil {
		return err
	}
	// Suppress InstanceStart: snapshot/load creates the device backends instead.
	m.Cfg.Snapshot.SnapshotPath = "ram-resume/vmstate"
	m.Handlers.FcInit = m.Handlers.FcInit.Remove(firecracker.CreateMachineHandlerName).
		Remove(firecracker.CreateBootSourceHandlerName).Remove(firecracker.AttachDrivesHandlerName).
		Remove(firecracker.CreateNetworkInterfacesHandlerName).Remove(firecracker.AddVsocksHandlerName).
		Remove(firecracker.ConfigMmdsHandlerName)
	m.Handlers.FcInit = m.Handlers.FcInit.Append(firecracker.Handler{Name: "srv.LoadRAMState", Fn: func(ctx context.Context, _ *firecracker.Machine) error {
		socket := filepath.Join(s.config.InstancesDir, req.Name, "firecracker.sock")
		if err := s.doFirecrackerAPIRequest(ctx, socket, http.MethodPut, "/snapshot/load", map[string]any{
			"snapshot_path": "ram-resume/vmstate", "mem_backend": map[string]string{"backend_type": "File", "backend_path": "ram-resume/memory"}, "resume_vm": false,
		}, http.StatusNoContent, nil); err != nil {
			return err
		}
		// Unlink, never truncate: Firecracker retains a private mmap of memory.
		if err := os.RemoveAll(stage); err != nil {
			return err
		}
		return syncDirectory(jail.RootDir)
	}})
	return nil
}
