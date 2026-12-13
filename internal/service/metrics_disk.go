package service

import (
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unsafe"

	"golang.org/x/sys/unix"

	"srv/internal/host"
	"srv/internal/model"
	"srv/internal/storage"
)

func (m metricFamilies) diskIO(labels string, inst model.Instance) {
	b, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(inst.FirecrackerPID), "cgroup"))
	if err != nil {
		return
	}
	path := vmMetricCgroup(string(b), inst.Name)
	if path == "" {
		return
	}
	if stat, err := os.ReadFile(filepath.Join(path, "io.stat")); err == nil {
		m.ioStat(labels, string(stat))
	}
	if pressure, err := os.ReadFile(filepath.Join(path, "io.pressure")); err == nil {
		for line := range strings.SplitSeq(string(pressure), "\n") {
			if !strings.HasPrefix(line, "some ") {
				continue
			}
			_, total, ok := strings.Cut(line, " total=")
			if us, err := strconv.ParseUint(total, 10, 64); ok && err == nil {
				m.add("vm_io_stall_seconds_total", labels, float64(us)/1e6)
			}
		}
	}
}

// A recorded PID may have been reused. Only accept the runner's fixed or
// pooled cgroup layout for the same VM, never the host root or another VM.
func vmMetricCgroup(data, name string) string {
	for line := range strings.SplitSeq(data, "\n") {
		path, ok := strings.CutPrefix(line, "0::")
		if !ok || !filepath.IsAbs(path) || filepath.Clean(path) != path || filepath.Base(path) != name {
			continue
		}
		parent := filepath.Dir(path)
		if filepath.Base(parent) == "firecracker-vms" || filepath.Base(filepath.Dir(parent)) == "firecracker-pools" {
			return filepath.Join("/sys/fs/cgroup", path)
		}
	}
	return ""
}

func (m metricFamilies) ioStat(labels, data string) {
	for line := range strings.SplitSeq(data, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		device := labels + `,device="` + metricEscape.Replace(fields[0]) + `"`
		for _, field := range fields[1:] {
			key, raw, _ := strings.Cut(field, "=")
			n, err := strconv.ParseUint(raw, 10, 64)
			if err != nil {
				continue
			}
			switch key {
			case "rbytes":
				m.add("vm_disk_read_bytes_total", device, n)
			case "wbytes":
				m.add("vm_disk_write_bytes_total", device, n)
			case "rios":
				m.add("vm_disk_reads_total", device, n)
			case "wios":
				m.add("vm_disk_writes_total", device, n)
			case "avg_lat":
				// blk-iolatency reports a moving average in microseconds.
				m.add("vm_disk_average_latency_seconds", device, float64(n)/1e6)
			}
		}
	}
}

func (m metricFamilies) btrfs(path string) {
	if storage.RequireBtrfs(path) != nil {
		return
	}
	if usage, err := host.DefaultReadFilesystemUsage(path); err == nil {
		m.add("btrfs_available_bytes", "", usage.Available)
	}
	id, err := storage.FilesystemUUID(path)
	if err != nil {
		return
	}
	root := filepath.Join("/sys/fs/btrfs", id)
	devices, err := os.ReadDir(filepath.Join(root, "devinfo"))
	if err != nil || len(devices) == 0 {
		return
	}
	f, err := storage.OpenNoSymlinks(path, unix.O_RDONLY|unix.O_DIRECTORY)
	if err != nil {
		return
	}
	defer f.Close()
	var capacity uint64
	for _, dev := range devices {
		devid, err := strconv.ParseUint(dev.Name(), 10, 64)
		if err != nil || devid == 0 {
			return
		}
		missing, err := readUint64File(filepath.Join(root, "devinfo", dev.Name(), "missing"))
		if err != nil || missing != 0 {
			return
		}
		// BTRFS_IOC_DEV_INFO (linux/btrfs.h): total_bytes is the size
		// assigned to Btrfs, not necessarily the whole block device.
		info := struct {
			DeviceID   uint64
			_          [24]byte
			TotalBytes uint64
			_          [4056]byte
		}{DeviceID: devid}
		const devInfo = uintptr(0xc0000000 | (unsafe.Sizeof(info) << 16) | (0x94 << 8) | 30)
		if _, _, errno := unix.Syscall(unix.SYS_IOCTL, f.Fd(), devInfo, uintptr(unsafe.Pointer(&info))); errno != 0 || info.TotalBytes > math.MaxUint64-capacity {
			return
		}
		capacity += info.TotalBytes
	}
	m.btrfsPhysicalFree(root, capacity)
}

// disk_used includes redundant copies. statfs, in contrast, adjusts block
// counts for the data profile and cannot supply raw physical free space.
func (m metricFamilies) btrfsPhysicalFree(root string, capacity uint64) {
	for _, class := range []string{"data", "metadata", "system"} {
		used, err := readUint64File(filepath.Join(root, "allocation", class, "disk_used"))
		if err != nil || used > capacity {
			return
		}
		capacity -= used
	}
	m.add("btrfs_physical_free_bytes", "", capacity)
}
