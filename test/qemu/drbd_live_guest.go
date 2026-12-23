//go:build ignore

// Firecracker PID 1 for the two-volume live rejoin test.
package main

import (
	"bufio"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"hash/crc64"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

func must(err error) {
	if err != nil {
		panic(err)
	}
}

// Keep the hot blocks and append log in one file so one fsync covers both.
const hotSize = 64 * 4096

type record [32]byte // sequence, random token, CRC

var crc = crc64.MakeTable(crc64.ECMA)

func (r record) valid(seq uint64) bool {
	return binary.LittleEndian.Uint64(r[:8]) == seq && binary.LittleEndian.Uint64(r[24:]) == crc64.Checksum(r[:24], crc)
}

func ledger(dir string) *os.File {
	f, err := os.OpenFile(dir+"/live.log", os.O_CREATE|os.O_RDWR, 0600)
	must(err)
	d, err := os.Open(dir)
	must(err)
	must(d.Sync())
	must(d.Close())
	_, err = f.Seek(hotSize, io.SeekStart)
	must(err)
	return f
}

// Root is durable before the data append starts. Only one transaction can
// be incomplete. Reject divergent valid records, gaps and any longer tail.
func recoverRows(root, data *os.File) uint64 {
	a, b := bufio.NewReader(root), bufio.NewReader(data)
	for seq := uint64(1); ; seq++ {
		var x, y record
		n, err := io.ReadFull(a, x[:])
		if err != io.EOF && err != io.ErrUnexpectedEOF {
			must(err)
		}
		m, err := io.ReadFull(b, y[:])
		if err != io.EOF && err != io.ErrUnexpectedEOF {
			must(err)
		}
		if n == 0 && m == 0 {
			return seq
		}
		if n == len(x) && x.valid(seq) && m == len(y) && x == y {
			fmt.Printf("LIVE-ROW %d %x\n", seq, x[8:24])
			continue
		}
		if m > 0 && (n != len(x) || !x.valid(seq) || m == len(y) && y.valid(seq)) {
			panic(fmt.Sprintf("ledger mismatch at %d", seq))
		}
		for _, reader := range []*bufio.Reader{a, b} {
			if _, err := reader.ReadByte(); err != io.EOF {
				panic(fmt.Sprintf("invalid ledger prefix at %d", seq))
			}
		}
		off := hotSize + int64(seq-1)*int64(len(x))
		for _, f := range []*os.File{data, root} {
			must(f.Truncate(off))
			must(f.Sync())
			_, err := f.Seek(off, io.SeekStart)
			must(err)
		}
		return seq
	}
}

func commit(root, data *os.File, seq uint64) {
	var r record
	binary.LittleEndian.PutUint64(r[:8], seq)
	rand.Read(r[8:24])
	binary.LittleEndian.PutUint64(r[24:], crc64.Checksum(r[:24], crc))
	var block [4096]byte
	for i := 0; i < len(block); i += len(r) {
		copy(block[i:], r[:])
	}
	var slowest time.Duration
	for _, f := range []*os.File{root, data} {
		_, err := f.WriteAt(block[:], int64((seq-1)%64)*4096)
		must(err)
		_, err = f.Write(r[:])
		must(err)
		start := time.Now()
		must(f.Sync())
		slowest = max(slowest, time.Since(start))
	}
	var now unix.Timespec
	must(unix.ClockGettime(unix.CLOCK_MONOTONIC, &now))
	fmt.Printf("LIVE-ACK %d %x %d %d\n", seq, r[8:24], slowest.Microseconds(), now.Nano()/1000)
}

func dirty(n int) {
	// Both ext4 images end before 72 MiB on the 128 MiB devices.
	if n < 0 || n > 128-72 {
		panic("invalid dirty size")
	}
	buf := make([]byte, 1<<20)
	rand.Read(buf)
	for _, dev := range []string{"/dev/vda", "/dev/vdb"} {
		f, err := os.OpenFile(dev, os.O_WRONLY, 0)
		must(err)
		for i := range n {
			_, err := f.WriteAt(buf, int64(72+i)<<20)
			must(err)
		}
		must(f.Sync())
		must(f.Close())
	}
	fmt.Println("LIVE-DIRTY", n)
}

func main() {
	if os.Getpid() != 1 {
		panic("must run as PID 1")
	}
	tty, err := unix.Open("/dev/ttyS0", unix.O_RDWR|unix.O_NOCTTY, 0)
	must(err)
	t, err := unix.IoctlGetTermios(tty, unix.TCGETS)
	must(err)
	t.Iflag, t.Oflag, t.Lflag = 0, 0, 0
	t.Cflag = t.Cflag&^(unix.CSIZE|unix.PARENB) | unix.CS8 | unix.CREAD
	t.Cc[unix.VMIN], t.Cc[unix.VTIME] = 1, 0
	must(unix.IoctlSetTermios(tty, unix.TCSETS, t))
	must(unix.Mount("proc", "/proc", "proc", 0, ""))
	id, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	must(err)
	fmt.Println("LIVE-BOOT", strings.TrimSpace(string(id)))
	must(unix.Mount("/dev/vdb", "/data", "ext4", 0, ""))
	root, data := ledger("/"), ledger("/data")
	seq := recoverRows(root, data)
	fmt.Println("LIVE-READY")

	commands := make(chan string)
	go func() {
		s := bufio.NewScanner(os.Stdin)
		for s.Scan() {
			commands <- s.Text()
		}
		must(s.Err())
		panic("serial EOF")
	}()
	var ticks <-chan time.Time
	for {
		select {
		case cmd := <-commands:
			switch {
			case cmd == "run":
				if ticks == nil {
					ticks = time.Tick(40 * time.Millisecond)
				}
			case strings.HasPrefix(cmd, "dirty "):
				n, err := strconv.Atoi(strings.TrimPrefix(cmd, "dirty "))
				must(err)
				dirty(n)
			case cmd == "stop":
				must(data.Close())
				must(root.Close())
				unix.Sync()
				must(unix.Unmount("/data", 0))
				must(unix.Mount("/dev/vda", "/", "ext4", unix.MS_REMOUNT|unix.MS_RDONLY, ""))
				fmt.Println("LIVE-STOP")
				must(unix.Reboot(unix.LINUX_REBOOT_CMD_RESTART))
			default:
				panic("unknown command: " + cmd)
			}
		case <-ticks:
			commit(root, data, seq)
			seq++
		}
	}
}
