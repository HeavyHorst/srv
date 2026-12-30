package vmrunner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
	"srv/internal/storage"
)

var poolNameRE = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.+-]*(/[a-zA-Z0-9_][a-zA-Z0-9_.+-]*)?$`)

func blockCommand(ctx context.Context, name string, args ...string) (string, error) {
	return blockCommandFD(ctx, nil, name, args...)
}

type haProbeKey struct{}

func haProbeContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, haProbeKey{}, true)
}

// Restrict cancellation to the reports used by the HA stream monitor. In
// particular, neither lvm nor drbdsetup is read-only in general.
func haProbeReport(name string, args []string) bool {
	switch name {
	case "lvs":
		return true
	case "dmsetup":
		return len(args) > 0 && args[0] == "info"
	case "lvm":
		return len(args) > 0 && args[0] == "vgs"
	case "drbdsetup":
		return len(args) > 0 && (args[0] == "show" || args[0] == "events2")
	}
	return false
}

func blockCommandFD(ctx context.Context, pin *os.File, name string, args ...string) (string, error) {
	path, err := exec.LookPath(name)
	if err != nil {
		return "", err
	}
	if pin != nil {
		args = append(args, "/proc/self/fd/3")
	}
	// LVM closes inherited descriptors on entry. Keep a waiting shell as
	// their owner even if the runner dies. The explicit exit prevents tail
	// exec; no arguments are interpolated into shell code.
	cmd := exec.CommandContext(ctx, "/bin/sh", append([]string{"-c", `"$@"; exit $?`, "srv-block", path}, args...)...)
	probe := pin == nil && ctx.Value(haProbeKey{}) == true && haProbeReport(name, args)
	if probe {
		// Killing only the waiter would leave the report running with open
		// output pipes. Output waits for the waiter and drains both pipes.
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Cancel = func() error { return unix.Kill(-cmd.Process.Pid, unix.SIGKILL) }
	} else {
		// Never interrupt an in-flight mutation or its lock holder.
		cmd.Cancel = nil
	}
	if pin != nil {
		cmd.ExtraFiles = []*os.File{pin}
	}
	storage.InheritLocks(ctx, cmd)
	out, err := cmd.Output()
	if probe && ctx.Err() != nil {
		return "", context.Cause(ctx)
	}
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return "", fmt.Errorf("%s: %w: %s", name, err, exit.Stderr)
		}
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func (c blockClaim) lv() string {
	vg, _, _ := strings.Cut(c.Target, "/")
	return vg + "/srv-" + c.Block.Token
}

// A partial write in a non-zeroing thin pool can expose the rest of a
// recycled chunk. Before creation check the pool, then check the actual
// thin LV on each writable open. Read-only recovery/removal must still work.
func (c blockClaim) checkThinZeroing(report string, kind byte) error {
	_, pool, _ := strings.Cut(c.Target, "/")
	got, attr, _ := strings.Cut(report, ":")
	if got != pool || len(attr) != 10 || attr[0] != kind || attr[7] != 'z' {
		return fmt.Errorf("expected LVM thin pool %s with zeroing enabled", c.Target)
	}
	return nil
}

func (c blockClaim) checkPool(ctx context.Context, size int64) error {
	if rootID(c.ID) {
		return c.rootCapacity(ctx, size)
	}
	if !strings.Contains(c.Target, "/") {
		return nil
	}
	report, err := blockCommand(ctx, "lvs", "--noheadings", "--separator", ":", "-o", "lv_name,lv_attr", c.Target)
	if err != nil {
		return err
	}
	return c.checkThinZeroing(report, 't')
}

func (c *blockClaim) createLV(ctx context.Context, size int64, claims blockClaims) (err error) {
	args := []string{"-y", "--addtag", "srv." + c.Block.Token, "-n", filepath.Base(c.lv())}
	if strings.Contains(c.Target, "/") {
		args = append(args, "-V", fmt.Sprintf("%dB", size), "-T", c.Target)
	} else {
		args = append(args, "-L", fmt.Sprintf("%dB", size), c.Target)
	}
	if _, err = blockCommand(ctx, "lvcreate", args...); err != nil {
		// A failed command can still have allocated the LV.
		return errors.Join(err, c.removeOrphan(context.WithoutCancel(ctx), claims))
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, c.removeLV(context.WithoutCancel(ctx)))
		}
	}()
	f, err := c.open(ctx, true)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := claims.available(*c); err != nil {
		return err
	}
	if c.Block.SizeBytes < size || rootID(c.ID) && c.Block.SizeBytes != size {
		return errors.New("unexpected new LV size")
	}
	return c.initializeLV(ctx, f)
}

// A missing node or a failed lvs lookup is not evidence of deletion. Require
// a successful inventory of the pinned VG, including a count for empty VGs.
func (c blockClaim) lvPresent(ctx context.Context, claims blockClaims) (bool, error) {
	vg, name, _ := strings.Cut(c.lv(), "/")
	group, err := blockCommand(ctx, "lvm", "vgs", "--noheadings", "--separator", ":", "-o", "vg_name,lv_count", vg)
	if err != nil {
		return false, err
	}
	got, count, _ := strings.Cut(group, ":")
	n, err := strconv.Atoi(strings.TrimSpace(count))
	if err != nil || strings.TrimSpace(got) != vg || n < 0 {
		return false, errors.New("cannot confirm LV inventory for " + vg)
	}
	if n == 0 {
		return false, nil
	}
	report, err := blockCommand(ctx, "lvs", "--noheadings", "--separator", ":", "-o", "vg_name,lv_name,vg_uuid,lv_uuid", vg)
	if err != nil {
		return false, err
	}
	rows := strings.Split(report, "\n")
	if len(rows) != n {
		return false, errors.New("incomplete LV inventory")
	}
	names := make(map[string]bool, n)
	for _, row := range rows {
		fields := strings.Split(strings.TrimSpace(row), ":")
		if len(fields) != 4 || fields[0] != vg || !poolNameRE.MatchString(fields[1]) || names[fields[1]] || fields[2] == "" || fields[3] == "" {
			return false, errors.New("invalid LV inventory")
		}
		names[fields[1]] = true
		if fields[1] != name {
			continue
		}
		// An unpublished LV may since have been claimed via a RAW alias.
		identity := "dm/uuid:LVM-" + strings.ReplaceAll(fields[2]+fields[3], "-", "")
		for token, other := range claims {
			if token != c.Block.Token && other.Identity == identity {
				return false, errors.New("LV claimed by another volume")
			}
		}
	}
	return names[name], nil
}

func (c blockClaim) removeOrphan(ctx context.Context, claims blockClaims) error {
	present, err := c.lvPresent(ctx, claims)
	if err != nil || !present {
		return err
	}
	return c.removeLV(ctx)
}

func (c blockClaim) removeLV(ctx context.Context) error {
	// Rollback may be needed even if the device node never appeared.
	if c.Block.Device != "" || c.Block.Storage == "" || c.Block.Token == "" {
		return errors.New("not a managed LV")
	}
	if err := c.verifyLV(ctx, c.Rdev, false); err != nil {
		return err
	}
	_, err := blockCommand(ctx, "lvremove", "-y", c.lv())
	return err
}

// LVM names alone are reusable. Match both the ownership tag and the kernel
// device of the active LV, then pin its DM UUID in the registry.
func (c blockClaim) verifyLV(ctx context.Context, dev uint64, writable bool) error {
	columns := "lv_kernel_major,lv_kernel_minor,lv_tags"
	checkPool := writable && strings.Contains(c.Target, "/")
	if checkPool {
		columns += ",pool_lv,lv_attr"
	}
	report, err := blockCommand(ctx, "lvs", "--noheadings", "--separator", ":", "-o", columns, c.lv())
	if err != nil {
		return err
	}
	fields := strings.SplitN(report, ":", 4)
	if len(fields) < 3 || (len(fields) == 4) != checkPool || dev != 0 && (strings.TrimSpace(fields[0]) != fmt.Sprint(unix.Major(dev)) || strings.TrimSpace(fields[1]) != fmt.Sprint(unix.Minor(dev))) ||
		!slices.Contains(strings.Split(strings.TrimSpace(fields[2]), ","), "srv."+c.Block.Token) {
		return errors.New("LV does not match expected device and ownership tag")
	}
	if checkPool {
		return c.checkThinZeroing(fields[3], 'V')
	}
	return nil
}

var openGrowLV = (*blockClaim).open

func (c *blockClaim) growLV(ctx context.Context, size int64) error {
	// Always inspect the LV, even on a retry after device.json publication
	// failed. Only zero space beyond the trusted, committed high-water mark.
	old := c.Block.SizeBytes
	c.Block.SizeBytes = 0
	f, err := openGrowLV(c, ctx, true)
	if err != nil {
		return err
	}
	defer f.Close()
	if c.Block.SizeBytes < old {
		return errors.New("LV shrank unexpectedly")
	}
	if rootID(c.ID) && c.Block.SizeBytes != old && c.Block.SizeBytes != size {
		return errors.New("unexpected root LV size during grow")
	}
	if c.Block.SizeBytes >= size {
		if c.Block.SizeBytes == old {
			return nil
		}
		return c.zeroThick(f, old)
	}
	if rootID(c.ID) {
		if err := c.rootCapacity(ctx, size-old); err != nil {
			return err
		}
	}
	if err := f.Close(); err != nil {
		return err
	}
	if _, err := blockCommand(ctx, "lvextend", "-L", fmt.Sprintf("%dB", size), c.lv()); err != nil {
		return err
	}
	c.Block.SizeBytes = 0
	f, err = openGrowLV(c, ctx, true)
	if err != nil {
		return err
	}
	defer f.Close()
	if c.Block.SizeBytes < size || rootID(c.ID) && c.Block.SizeBytes != size {
		return errors.New("LV did not reach requested size")
	}
	return c.zeroThick(f, old)
}

var blockZeroout = func(f *os.File, rangeBytes [2]uint64) error {
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, f.Fd(), unix.BLKZEROOUT, uintptr(unsafe.Pointer(&rangeBytes)))
	if errno != 0 {
		return errno
	}
	return nil
}

// mkfs does not initialize every sector. New thick extents can otherwise
// disclose data from a previous allocation via the guest or raw export.
func (c blockClaim) zeroThick(f *os.File, offset int64) error {
	if strings.Contains(c.Target, "/") {
		return nil
	}
	rangeBytes := [2]uint64{uint64(offset), uint64(c.Block.SizeBytes - offset)}
	if err := blockZeroout(f, rangeBytes); err != nil {
		return fmt.Errorf("zero LV: %w", err)
	}
	// The registry must never commit a high-water mark ahead of durable zeros.
	if err := f.Sync(); err != nil {
		return fmt.Errorf("flush zeroed LV: %w", err)
	}
	return nil
}

func (c blockClaim) initializeLV(ctx context.Context, f *os.File) error {
	if err := c.zeroThick(f, 0); err != nil {
		return err
	}
	// Image allocations are still zeroed before the claim is published:
	// the subsequent verified write can be interrupted or never arrive.
	if c.Image {
		return f.Close()
	}
	// mkfs needs its own exclusive open. The path is the verified, root-managed
	// LV, never a path supplied by the caller or a configured raw device.
	if err := f.Close(); err != nil {
		return err
	}
	if c.Block.FS == "xfs" {
		_, err := blockCommand(ctx, "mkfs.xfs", "-f", "-K", f.Name())
		return err
	}
	_, err := blockCommand(ctx, "mkfs.ext4", "-F", "-E", "nodiscard", f.Name())
	return err
}

// O_EXCL on a Linux block device rejects mounted filesystems (even in
// other namespaces), swap and device-mapper holders. Keep it through copy.
func (c *blockClaim) open(ctx context.Context, writable bool) (*os.File, error) {
	path := c.Target
	if c.Block.Device == "" {
		path = "/dev/" + c.lv()
	}
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		return nil, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFBLK || st.Rdev == 0 {
		return nil, errors.New("not a block device")
	}
	flags := os.O_RDONLY
	if writable {
		flags = os.O_RDWR
	}
	f, err := os.OpenFile(path, flags|unix.O_EXCL, 0)
	if err != nil {
		return nil, fmt.Errorf("open idle device: %w", err)
	}
	if err := c.inspect(ctx, int(f.Fd()), st.Rdev, true, writable); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func (c *blockClaim) inspect(ctx context.Context, fd int, expected uint64, idle, writable bool) error {
	if err := c.inspectKernel(fd, expected, idle); err != nil {
		return err
	}
	if c.Block.Device == "" {
		return c.verifyLV(ctx, c.Rdev, writable)
	}
	return nil
}

// LV callers must also bind the pinned device to its LVM ownership report.
func (c *blockClaim) inspectKernel(fd int, expected uint64, idle bool) error {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return err
	}
	dev := st.Rdev
	if st.Mode&unix.S_IFMT != unix.S_IFBLK || dev == 0 || expected != 0 && dev != expected {
		return errors.New("device changed during open")
	}
	size, err := unix.IoctlGetInt(fd, unix.BLKGETSIZE64)
	if err != nil {
		return err
	}
	root := fmt.Sprintf("/sys/dev/block/%d:%d", unix.Major(dev), unix.Minor(dev))
	boot, err := hostBootID()
	if err != nil {
		return err
	}
	devices := map[uint64]bool{dev: true}
	if err := c.matchDevice(root, boot, dev, int64(size), devices); err != nil {
		return err
	}
	if idle {
		if err := checkBlockOpeners(devices, fd, 0); err != nil {
			return err
		}
	}
	if c.Block.Device == "" && (c.Partition || !strings.HasPrefix(c.Identity, "dm/uuid:LVM-")) {
		return errors.New("not an LVM device")
	}
	return nil
}

// O_EXCL detects kernel holders, not ordinary opens by e.g. another VMM.
// Match rdev rather than pathnames so a second node or symlink cannot hide one.
func checkBlockOpeners(devices map[uint64]bool, held, verifiedVMM int) error {
	procs, err := os.ReadDir("/proc")
	if err != nil {
		return err
	}
	self := strconv.Itoa(os.Getpid())
	for _, proc := range procs {
		pid := proc.Name()
		if n, err := strconv.Atoi(pid); err != nil || n == verifiedVMM {
			continue
		}
		dir := filepath.Join("/proc", pid, "fd")
		fds, err := os.ReadDir(dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		for _, fd := range fds {
			if pid == self && fd.Name() == strconv.Itoa(held) {
				continue
			}
			var st unix.Stat_t
			err := unix.Stat(filepath.Join(dir, fd.Name()), &st)
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.ESRCH) {
				continue
			}
			if err != nil {
				return fmt.Errorf("check block openers for pid %s: %w", pid, err)
			}
			if st.Mode&unix.S_IFMT == unix.S_IFBLK && devices[st.Rdev] {
				comm, _ := os.ReadFile(filepath.Join("/proc", pid, "comm"))
				return fmt.Errorf("block device is in use by pid %s (%q, fd %s, device %d:%d)",
					pid, strings.TrimSpace(string(comm)), fd.Name(), unix.Major(st.Rdev), unix.Minor(st.Rdev))
			}
		}
	}
	return nil
}

func (c *blockClaim) matchDevice(root, boot string, dev uint64, size int64, devices map[uint64]bool) error {
	if size <= 0 || size%512 != 0 || c.Block.SizeBytes != 0 && size != c.Block.SizeBytes {
		return errors.New("unexpected block device size")
	}
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		return err
	}
	// Partition numbers and dev_t can change. Bind to the parent disk and
	// exact sector range, not the partition's current kernel name.
	var start, end uint64
	var part string
	_, err = os.Stat(filepath.Join(root, "partition"))
	partition := err == nil
	if partition {
		start, end, err = partitionRange(root)
		if err != nil {
			return err
		}
		if end-start != uint64(size/512) {
			return errors.New("invalid partition geometry")
		}
		part, root = root, filepath.Dir(root)
		// A whole-disk opener can write the partition through its parent.
		if devices != nil {
			if err := addBlockDevice(root, devices); err != nil {
				return err
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	children, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	for _, child := range children {
		if !child.IsDir() {
			continue
		}
		dir := filepath.Join(root, child.Name())
		if dir == part {
			continue
		}
		if _, err := os.Stat(filepath.Join(dir, "partition")); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return err
		}
		if partition {
			otherStart, otherEnd, err := partitionRange(dir)
			if err != nil {
				return err
			}
			if start < otherEnd && otherStart < end {
				return errors.New("overlapping sibling partition")
			}
			continue
		}
		// A guest can partition a claimed RAW disk. After a rescan the
		// exclusive whole-disk open still excludes mounts and holders, but
		// ordinary opens of the new partition nodes must also be checked.
		if c.Block.Device == "" || c.Identity == "" || c.Partition || devices == nil {
			return errors.New("refusing whole disk with partitions")
		}
		if err := addBlockDevice(dir, devices); err != nil {
			return err
		}
	}
	identity, err := blockIdentity(root, boot)
	if err != nil {
		return err
	}
	if c.Identity != "" && (c.Identity != identity || c.Partition != partition || c.StartSector != start) {
		return errors.New("block device identity changed")
	}
	c.Partition, c.StartSector, c.BootID = partition, start, boot
	c.Identity, c.Rdev, c.Block.SizeBytes = identity, dev, size
	return nil
}

func addBlockDevice(root string, devices map[uint64]bool) error {
	data, err := os.ReadFile(filepath.Join(root, "dev"))
	if err != nil {
		return err
	}
	var major, minor uint32
	if _, err := fmt.Sscanf(string(data), "%d:%d", &major, &minor); err != nil {
		return fmt.Errorf("invalid block device: %w", err)
	}
	devices[unix.Mkdev(major, minor)] = true
	return nil
}

func partitionRange(root string) (uint64, uint64, error) {
	start, err := readBlockNumber(root, "start")
	if err != nil {
		return 0, 0, err
	}
	sectors, err := readBlockNumber(root, "size")
	if err != nil || sectors == 0 || start+sectors < start {
		return 0, 0, errors.New("invalid partition geometry")
	}
	return start, start + sectors, nil
}

func readBlockNumber(root, key string) (uint64, error) {
	data, err := os.ReadFile(filepath.Join(root, key))
	if err != nil {
		return 0, err
	}
	return strconv.ParseUint(strings.TrimSpace(string(data)), 10, 64)
}

func blockIdentity(root, boot string) (string, error) {
	for _, key := range []string{"dm/uuid", "wwid", "device/wwid", "serial", "device/serial"} {
		data, err := os.ReadFile(filepath.Join(root, key))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		if value := strings.TrimSpace(string(data)); value != "" {
			return key + ":" + value, nil
		}
	}
	// Without a stable hardware identifier fail closed across hotplug/reboot.
	seq, err := readBlockNumber(root, "diskseq")
	if err != nil {
		return "", err
	}
	if seq == 0 || boot == "" {
		return "", errors.New("missing disk identity")
	}
	return fmt.Sprintf("%s:%d", boot, seq), nil
}
