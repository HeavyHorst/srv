package vmrunner

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"

	"golang.org/x/sys/unix"
	"srv/internal/storage"
)

// A mounted filesystem can outlive every userspace FD. Probe each upper
// device, including detached disks, before scanning for ordinary openers.
func probeLiveClaim(minor int, size int64) error {
	f, err := storage.OpenNoSymlinks(fmt.Sprintf("/dev/drbd%d", minor), unix.O_RDONLY|unix.O_EXCL|unix.O_NONBLOCK)
	if err != nil {
		return err
	}
	drive := blockDrive{blockClaim: blockClaim{Rdev: unix.Mkdev(drbdMajor, uint32(minor)), Block: BlockVolume{SizeBytes: size}}}
	return errors.Join(drive.inspectDRBD(int(f.Fd())), f.Close())
}

// The caller binds the active receipt and Firecracker socket under the name
// lock. Only the attached drives may be open, and only by that process.
func checkLiveHADevices(devices map[uint64]bool, receipt startReceipt, drives ramDrives) error {
	if receipt.PID <= 0 || receipt.Ticks == 0 {
		return errors.New("missing live HA process identity")
	}
	pidfd, err := unix.PidfdOpen(receipt.PID, 0)
	if err != nil {
		return err
	}
	defer unix.Close(pidfd)
	ticks, err := processTicks(receipt.PID)
	if err != nil || ticks != receipt.Ticks {
		return errors.New("live HA process identity changed")
	}
	if err := checkBlockOpeners(devices, -1, receipt.PID); err != nil {
		return err
	}
	dir := fmt.Sprintf("/proc/%d/fd", receipt.PID)
	fds, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var opens []liveHAOpen
	for _, entry := range fds {
		var st unix.Stat_t
		if err := unix.Stat(filepath.Join(dir, entry.Name()), &st); err != nil {
			return err
		}
		if st.Mode&unix.S_IFMT != unix.S_IFBLK {
			continue
		}
		n, err := strconv.Atoi(entry.Name())
		if err != nil {
			return err
		}
		open, err := readLiveHAOpen(pidfd, n, st.Rdev)
		if err != nil {
			return fmt.Errorf("verify Firecracker block fd %d: %w", n, err)
		}
		opens = append(opens, open)
	}
	jailed := make([]unix.Stat_t, len(drives))
	for i := range jailed {
		if err := unix.Lstat(fmt.Sprintf("/proc/%d/root/drive-%d", receipt.PID, i), &jailed[i]); err != nil {
			return err
		}
	}
	if err := matchLiveHAOpens(devices, receipt, drives, jailed, opens); err != nil {
		return err
	}
	// A reused numeric PID must not make the /proc scans look successful.
	n, err := unix.Poll([]unix.PollFd{{Fd: int32(pidfd), Events: unix.POLLIN}}, 0)
	if err != nil || n != 0 {
		return errors.New("cannot confirm live HA process survived device inspection")
	}
	return nil
}

type liveHAOpen struct {
	st                 unix.Stat_t
	size, seq, current uint64
}

func matchLiveHAOpens(devices map[uint64]bool, receipt startReceipt, drives ramDrives, jailed []unix.Stat_t, opens []liveHAOpen) error {
	if len(drives) != 1+len(receipt.Volumes) || len(receipt.HADiskSeq) != len(drives) || len(opens) != len(drives) || len(jailed) != len(drives) {
		return errors.New("unexpected live HA drive count")
	}
	// FD order is arbitrary. With equal counts, consuming each distinct
	// device once also rules out extra, duplicate and detached opens.
	byDevice := make(map[uint64]liveHAOpen, len(opens))
	for _, open := range opens {
		byDevice[open.st.Rdev] = open
	}
	for i := range len(drives) {
		id := RootClaimID(receipt.InstanceID)
		if i > 0 {
			id = receipt.Volumes[i-1]
		}
		d := drives[i]
		if d == nil || !d.drbd || d.ID != id || !devices[d.Rdev] || receipt.HADiskSeq[i] == 0 {
			return fmt.Errorf("invalid live HA drive %d", i)
		}
		open, ok := byDevice[d.Rdev]
		if !ok || open.size != uint64(d.Block.SizeBytes) || open.seq != receipt.HADiskSeq[i] || open.seq != open.current ||
			jailed[i].Rdev != d.Rdev || open.st.Dev != jailed[i].Dev || open.st.Ino != jailed[i].Ino {
			return fmt.Errorf("missing or substituted Firecracker drive %d", i)
		}
		delete(byDevice, d.Rdev)
	}
	return nil
}

// Inspect the open file description, not a reopen of a possibly recycled minor.
func readLiveHAOpen(pidfd, n int, dev uint64) (open liveHAOpen, err error) {
	fd, err := unix.PidfdGetfd(pidfd, n, 0)
	if err != nil {
		return open, err
	}
	defer unix.Close(fd)
	if err := unix.Fstat(fd, &open.st); err != nil {
		return open, err
	}
	if open.st.Mode&unix.S_IFMT != unix.S_IFBLK || open.st.Rdev != dev || unix.Major(dev) != drbdMajor {
		return open, errors.New("unexpected DRBD device")
	}
	flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0)
	if err != nil || flags&unix.O_ACCMODE != unix.O_RDWR {
		return open, errors.New("expected writable Firecracker drive")
	}
	open.size, err = unix.IoctlGetUint64(fd, unix.BLKGETSIZE64)
	if err != nil {
		return open, err
	}
	open.seq, err = unix.IoctlGetUint64(fd, unix.BLKGETDISKSEQ)
	if err != nil {
		return open, err
	}
	open.current, err = readBlockNumber(fmt.Sprintf("/sys/dev/block/%d:%d", drbdMajor, unix.Minor(dev)), "diskseq")
	return open, err
}
