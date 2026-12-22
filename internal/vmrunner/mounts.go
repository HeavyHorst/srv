package vmrunner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	firecracker "github.com/firecracker-microvm/firecracker-go-sdk"
	"golang.org/x/sys/unix"
	"srv/internal/storage"
)

// Hard links cannot cross btrfs subvolumes. Expose pinned files before the
// jailer starts, so its private mount namespace inherits all guest artifacts.
type bindChrootStrategy struct{ blocks map[int]*blockDrive }

func (b bindChrootStrategy) AdaptHandlers(handlers *firecracker.Handlers) error {
	if !handlers.FcInit.Has(firecracker.CreateLogFilesHandlerName) {
		return firecracker.ErrRequiredHandlerMissing
	}
	handlers.FcInit = handlers.FcInit.Prepend(firecracker.Handler{
		Name: firecracker.LinkFilesToRootFSHandlerName,
		Fn: func(ctx context.Context, m *firecracker.Machine) error {
			j := m.Cfg.JailerCfg
			if j == nil {
				return firecracker.ErrMissingJailerConfig
			}
			paths, err := resolveJailerRuntimePaths(j.ChrootBaseDir, j.ExecFile, j.ID)
			if err != nil {
				return err
			}
			for _, artifact := range []struct {
				path *string
				name string
			}{{&m.Cfg.KernelImagePath, "kernel"}, {&m.Cfg.InitrdPath, "initrd"}} {
				if *artifact.path == "" {
					continue
				}
				if err := bindFileIntoJail(*artifact.path, filepath.Join(paths.RootDir, artifact.name), true); err != nil {
					return err
				}
				*artifact.path = artifact.name
			}
			for i := range m.Cfg.Drives {
				drive := &m.Cfg.Drives[i]
				name := fmt.Sprintf("drive-%d", i)
				if c, ok := b.blocks[i]; ok {
					if err := c.jail(ctx, paths.RootDir, name, *j.UID, *j.GID); err != nil {
						return fmt.Errorf("jail volume %s: %w", c.ID, err)
					}
				} else if err := bindFileIntoJail(firecracker.StringValue(drive.PathOnHost), filepath.Join(paths.RootDir, name), firecracker.BoolValue(drive.IsReadOnly)); err != nil {
					return err
				}
				drive.PathOnHost = firecracker.String(name)
			}
			return nil
		},
	})
	return nil
}

func readBlockBinding(dir string) (*BlockVolume, error) {
	f, err := storage.OpenNoSymlinks(filepath.Join(dir, "device.json"), unix.O_PATH)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() || st.Size() > 4096 {
		return nil, errors.New("invalid device.json")
	}
	reader, err := os.Open(fmt.Sprintf("/proc/self/fd/%d", f.Fd()))
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	data, err := io.ReadAll(io.LimitReader(reader, 4097))
	if err != nil {
		return nil, err
	}
	if len(data) > 4096 {
		return nil, errors.New("oversized device.json")
	}
	var b BlockVolume
	if err := json.Unmarshal(data, &b); err != nil {
		return nil, err
	}
	if _, err := os.Lstat(filepath.Join(dir, "data.img")); !errors.Is(err, os.ErrNotExist) {
		return nil, errors.New("ambiguous block and file volume")
	}
	return &b, nil
}

type blockDrive struct {
	blockClaim
	drbd bool
	pin  *os.File
	seq  uint64
}

// Resolve all drives against one registry read, and skip it for file-only VMs.
func bindBlockDrives(name string, blocks map[int]*blockDrive) func(int, string, BlockVolume) error {
	var p blockPolicy
	var claims blockClaims
	return func(index int, id string, b BlockVolume) error {
		if claims == nil {
			var err error
			p, claims, err = readBlockState()
			if err != nil {
				return err
			}
		}
		c, err := claims.lookup(p, BlockRequest{Name: name, ID: id, Block: b})
		if err != nil {
			return err
		}
		blocks[index] = &blockDrive{blockClaim: c}
		return nil
	}
}

func (s *Server) blockDrives(req StartRequest) (map[int]*blockDrive, error) {
	if req.HAResource != "" {
		if req.resume != nil || len(req.haPins) != 1+len(req.Volumes) {
			return nil, errors.New("HA requires a complete set of pinned DRBD drives")
		}
		for i := range len(req.haPins) {
			d := req.haPins[i]
			if d == nil || !d.drbd || d.pin == nil || d.seq == 0 {
				return nil, errors.New("unverified HA drive")
			}
		}
		return req.haPins, nil
	}
	blocks := make(map[int]*blockDrive)
	bind := bindBlockDrives(req.Name, blocks)
	if req.RootFS != nil {
		if err := bind(0, RootClaimID(req.InstanceID), *req.RootFS); err != nil {
			return nil, err
		}
	}
	for i, id := range req.Volumes {
		b, err := readBlockBinding(filepath.Join(s.config.InstancesDir, req.Name, "volumes", id))
		if err != nil {
			return nil, err
		}
		if b != nil {
			if err := bind(i+1, id, *b); err != nil {
				return nil, err
			}
		}
	}
	return blocks, nil
}

func (c *blockDrive) pinIdle(ctx context.Context) error {
	f, err := c.open(ctx, true)
	if err != nil {
		return err
	}
	c.pin = f
	c.seq, err = unix.IoctlGetUint64(int(f.Fd()), unix.BLKGETDISKSEQ)
	return err
}

func (c *blockDrive) jail(ctx context.Context, root, name string, uid, gid int) error {
	// A resume already owns the exclusive open after lifting write protection.
	// Never drop it to reopen by path. Firecracker opens without O_EXCL.
	if c.drbd {
		if c.pin == nil || c.seq == 0 {
			return errors.New("missing DRBD pin")
		}
		if err := haCheckDRBD(c.pin, int(unix.Minor(c.Rdev)), c.Block.SizeBytes); err != nil {
			return err
		}
	} else if c.pin == nil {
		if err := c.pinIdle(ctx); err != nil {
			return err
		}
	}
	dir, err := storage.OpenNoSymlinks(root, unix.O_PATH|unix.O_DIRECTORY)
	if err != nil {
		return err
	}
	defer dir.Close()
	fd := int(dir.Fd())
	if err := unix.Mknodat(fd, name, unix.S_IFBLK|0600, int(c.Rdev)); err != nil {
		return err
	}
	return unix.Fchownat(fd, name, uid, gid, unix.AT_SYMLINK_NOFOLLOW)
}

// Check the actual open file description before InstanceStart. Reopening
// the jail node or /proc/PID/fd/N by path could resolve a recycled dev_t.
func (c *blockDrive) verifyAttached(ctx context.Context, pid int) error {
	if c.pin == nil || c.seq == 0 {
		return errors.New("missing block device pin")
	}
	pidfd, err := unix.PidfdOpen(pid, 0)
	if err != nil {
		return err
	}
	defer unix.Close(pidfd)
	dir := fmt.Sprintf("/proc/%d/fd", pid)
	fds, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range fds {
		var st unix.Stat_t
		if err := unix.Stat(filepath.Join(dir, entry.Name()), &st); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return err
		}
		if st.Mode&unix.S_IFMT != unix.S_IFBLK || st.Rdev != c.Rdev {
			continue
		}
		n, err := strconv.Atoi(entry.Name())
		if err != nil {
			return err
		}
		fd, err := unix.PidfdGetfd(pidfd, n, 0)
		if err != nil {
			return err
		}
		defer unix.Close(fd)
		seq, err := unix.IoctlGetUint64(fd, unix.BLKGETDISKSEQ)
		if err != nil {
			return err
		}
		if seq != c.seq {
			return errors.New("disk changed during Firecracker attachment")
		}
		if c.drbd {
			return c.inspectDRBD(fd)
		}
		return c.inspect(ctx, fd, c.Rdev, false, true)
	}
	return errors.New("Firecracker has not opened the block device")
}

func bindFileIntoJail(source, target string, readonly bool) error {
	// Resolve no symlinks, including parent components, and pin the inode until
	// mount completes. A renamed/replaced source path cannot change what we mount.
	f, err := storage.OpenNoSymlinks(source, unix.O_PATH)
	if err != nil {
		return fmt.Errorf("open jail source %s: %w", source, err)
	}
	defer f.Close()
	fd := int(f.Fd())
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return fmt.Errorf("jail source %s is not a regular file", source)
	}
	parent := filepath.Dir(target)
	dir, err := storage.OpenNoSymlinks(parent, unix.O_PATH|unix.O_DIRECTORY)
	if err != nil {
		return fmt.Errorf("open jail directory %s: %w", parent, err)
	}
	defer dir.Close()
	parentFD := int(dir.Fd())
	targetFD, err := unix.Openat(parentFD, filepath.Base(target), unix.O_CREAT|unix.O_EXCL|unix.O_RDWR|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		return fmt.Errorf("create jail mountpoint %s: %w", target, err)
	}
	defer unix.Close(targetFD)
	targetRef := fmt.Sprintf("/proc/self/fd/%d", targetFD)
	if err := unix.Mount(fmt.Sprintf("/proc/self/fd/%d", fd), targetRef, "", unix.MS_BIND, ""); err != nil {
		return fmt.Errorf("bind %s into jail: %w", source, err)
	}
	if readonly {
		// Resolve through the pinned parent after mounting: targetFD still refers
		// to the covered placeholder, not the new mount.
		mounted := fmt.Sprintf("/proc/self/fd/%d/%s", parentFD, filepath.Base(target))
		if err := unix.Mount("", mounted, "", unix.MS_BIND|unix.MS_REMOUNT|unix.MS_RDONLY|unix.MS_NOSUID|unix.MS_NODEV, ""); err != nil {
			return fmt.Errorf("make jailed artifact readonly: %w", err)
		}
	}
	return nil
}

// Unmount deepest paths first and never use lazy detach: successful cleanup
// must mean the jail no longer retains any reference to a guest disk.
func unmountJail(workspace string) error {
	if !filepath.IsAbs(workspace) || filepath.Clean(workspace) != workspace || workspace == "/" {
		return fmt.Errorf("invalid jail workspace %q", workspace)
	}
	data, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return err
	}
	var mounts []string
	decode := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 6 {
			continue
		}
		path := decode.Replace(fields[4])
		if path == workspace || strings.HasPrefix(path, workspace+"/") {
			mounts = append(mounts, path)
		}
	}
	sort.Slice(mounts, func(i, j int) bool { return len(mounts[i]) > len(mounts[j]) })
	for _, path := range mounts {
		if err := unix.Unmount(path, 0); err != nil {
			return fmt.Errorf("unmount jail path %s: %w", path, err)
		}
	}
	return nil
}
