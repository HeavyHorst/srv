package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"golang.org/x/sys/unix"

	"srv/internal/model"
)

type haDisk struct {
	id, device, path string
	raw              bool
	block            *os.File
	size             uint64
	rdev             uint64
}

var guestName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,62}$`)

func mappings(args []string) ([]haDisk, error) {
	if len(args) < 2 || len(args) > 27 || !guestName.MatchString(args[0]) || args[1] != "@root=/" {
		return nil, errors.New("usage: srv-backup-freeze --ha-v1 NAME @root=/ [ID=/mount | ID=raw:/hook ...]")
	}
	var disks []haDisk
	ids, paths := map[string]bool{}, map[string]bool{}
	for i, arg := range args[1:] {
		id, value, _ := strings.Cut(arg, "=")
		path, raw := strings.CutPrefix(value, "raw:")
		if (i != 0 && !model.VolumeID.MatchString(id)) || ids[id] || paths[path] || !filepath.IsAbs(path) || path != filepath.Clean(path) {
			return nil, fmt.Errorf("invalid or duplicate disk mapping %q", arg)
		}
		ids[id], paths[path] = true, true
		disks = append(disks, haDisk{id: id, device: fmt.Sprintf("/dev/vd%c", 'a'+i), path: path, raw: raw})
	}
	return disks, nil
}

// Support only direct, whole Virtio disks. Match the open device, not a
// /dev pathname or mount source string, against both sysfs and statx.
func (d *haDisk) open() error {
	flags := os.O_RDONLY | unix.O_NOFOLLOW
	if d.raw {
		// Reject mounted/claimed devices and keep them unavailable for mounts.
		flags |= unix.O_EXCL
		st, err := os.Stat(d.path)
		if err != nil || !st.Mode().IsRegular() || unix.Access(d.path, unix.X_OK) != nil {
			return fmt.Errorf("not an executable RAW writer hook: %s", d.path)
		}
	}
	var err error
	d.block, err = os.OpenFile(d.device, flags, 0)
	if err != nil {
		return err
	}
	fd := int(d.block.Fd())
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return err
	}
	d.rdev = st.Rdev
	dev, err := os.ReadFile("/sys/block/" + filepath.Base(d.device) + "/dev")
	if err != nil || st.Mode&unix.S_IFMT != unix.S_IFBLK || string(dev) != fmt.Sprintf("%d:%d\n", unix.Major(st.Rdev), unix.Minor(st.Rdev)) {
		return fmt.Errorf("cannot verify %s", d.device)
	}
	if d.id == "@root" {
		if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
			return fmt.Errorf("reserve guest freeze: %w", err)
		}
	}
	d.size, err = unix.IoctlGetUint64(fd, unix.BLKGETSIZE64)
	if err != nil || d.size == 0 {
		return fmt.Errorf("cannot determine size of %s", d.device)
	}
	return nil
}

func runHA(ctx context.Context, args []string) error {
	disks, err := mappings(args)
	if err != nil {
		return err
	}
	in := bufio.NewReader(os.Stdin)
	hello, err := in.ReadSlice('\n')
	if err != nil {
		return fmt.Errorf("read HA1: %w", err)
	}
	mac, err := os.ReadFile("/sys/class/net/eth0/address")
	if err != nil {
		return err
	}
	devices, err := filepath.Glob("/sys/block/vd*")
	if err != nil || len(devices) != len(disks) {
		return errors.New("incomplete Virtio disk set")
	}
	var mounts []mount
	for i := range disks {
		d := &disks[i]
		err := d.open()
		if d.block != nil {
			defer d.block.Close()
		}
		if err != nil {
			return err
		}
		if d.raw {
			continue
		}
		fd, err := unix.Open(d.path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		if err != nil {
			return fmt.Errorf("open %s: %w", d.path, err)
		}
		defer unix.Close(fd)
		dev, err := mountDevice(fd, d.path)
		if err != nil {
			return err
		}
		if unix.Mkdev(dev[0], dev[1]) != d.rdev {
			return fmt.Errorf("%s is not mounted on %s", d.device, d.path)
		}
		mounts = append(mounts, mount{d.path, fd})
	}
	tag, err := checkHello(string(hello), args[0], strings.TrimSuffix(string(mac), "\n"), disks)
	if err != nil {
		return err
	}
	return session(ctx, tag, disks, mounts, unix.IoctlSetInt, in, os.Stdout)
}
