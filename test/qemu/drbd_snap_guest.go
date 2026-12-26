//go:build ignore

// PID 1 for the two-disk snapshot benchmark. /dev/vdb starts zero-filled.
package main

import (
	"bufio"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"hash/crc64"
	"io"
	mrand "math/rand/v2"
	"os"
	"os/exec"
	"slices"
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

type sqlite struct {
	cmd *exec.Cmd
	in  io.WriteCloser
	out *bufio.Scanner
}

func openSQLite(extra bool) *sqlite {
	cmd := exec.Command("/sqlite3", "-batch", "-bail", "-init", "/dev/null", "/snap.db")
	cmd.Env = []string{"LD_LIBRARY_PATH=/lib"}
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	must(err)
	out, err := cmd.StdoutPipe()
	must(err)
	must(cmd.Start())
	db := &sqlite{cmd, in, bufio.NewScanner(out)}
	// In DELETE mode EXTRA also syncs the directory after journal unlink.
	level := "2"
	if extra {
		level = "3"
	}
	db.send("PRAGMA journal_mode; PRAGMA synchronous=" + level + "; PRAGMA synchronous; PRAGMA integrity_check;")
	db.expect("delete")
	db.expect(level)
	db.expect("ok")
	db.expect("done")
	return db
}

// The CLI runs the marker only after the preceding statement commits. With
// -bail an error exits instead of acknowledging a failed transaction.
func (db *sqlite) send(sql string) {
	_, err := fmt.Fprintln(db.in, sql, "SELECT 'done';")
	must(err)
}

func (db *sqlite) next() string {
	if !db.out.Scan() {
		must(db.out.Err())
		panic("unexpected sqlite EOF")
	}
	return db.out.Text()
}

func (db *sqlite) expect(want string) {
	if got := db.next(); got != want {
		panic(fmt.Sprintf("sqlite: got %q, want %q", got, want))
	}
}

type position struct {
	seq   int64
	token string
}

// Never rewrite a sector containing an earlier acknowledged transaction.
type sector [512]byte

var journalBytes int64 = 32 << 20

var crc = crc64.MakeTable(crc64.ECMA)

func (p position) record() sector {
	var s sector
	binary.LittleEndian.PutUint64(s[:8], uint64(p.seq))
	copy(s[8:40], p.token)
	binary.LittleEndian.PutUint64(s[504:], crc64.Checksum(s[:504], crc))
	return s
}

func (p position) write(raw *os.File, s sector) {
	_, err := raw.WriteAt(s[:], (p.seq-1)*int64(len(s)))
	must(err)
	must(raw.Sync())
}

func recoverRows(db *sqlite, raw *os.File, crash bool, input *bufio.Scanner) position {
	db.send(`CREATE TABLE IF NOT EXISTS journal(seq INTEGER PRIMARY KEY, token TEXT NOT NULL);
SELECT seq,token FROM journal ORDER BY seq;`)
	last := position{0, "empty"}
	// The RAW journal precedes the random-write area on both original and restore.
	r := bufio.NewReaderSize(io.LimitReader(raw, journalBytes), 128<<10)
	var tail position
	for line := db.next(); line != "done"; line = db.next() {
		seq, token, _ := strings.Cut(line, "|")
		p := position{last.seq + 1, token}
		b, err := hex.DecodeString(token)
		if seq != strconv.FormatInt(p.seq, 10) || err != nil || len(b) != 16 {
			panic("invalid sqlite journal row: " + line)
		}
		var s sector
		_, err = io.ReadFull(r, s[:])
		must(err)
		if want := p.record(); s != want {
			// SQLite commits first. Never discard a divergent, checksummed
			// record, even in crash mode, or accept a second pending row.
			if !crash || (s != sector{} && binary.LittleEndian.Uint64(s[504:]) == crc64.Checksum(s[:504], crc)) {
				panic(fmt.Sprintf("journal mismatch at %d", p.seq))
			}
			for i, b := range s {
				if b != 0 && b != want[i] {
					panic(fmt.Sprintf("divergent raw tail at %d", p.seq))
				}
			}
			db.expect("done")
			tail = p
			break
		}
		last = p
		if crash {
			fmt.Printf("SNAP-ROW %d %s\n", p.seq, p.token)
		}
	}
	// Check the unused journal suffix, not just the first empty sector.
	var buf, zero [128 << 10]byte
	for block := 0; ; block++ {
		n, err := io.ReadFull(r, buf[:])
		if buf != zero {
			for i := 0; i < n; i += 512 {
				if sector(buf[i:i+512]) != (sector{}) {
					panic(fmt.Sprintf("raw tail after SQLite seq=%d pending=%d block=%d offset=%d raw=%d token=%s", last.seq, tail.seq, block, i, binary.LittleEndian.Uint64(buf[i:]), buf[i+8:i+40]))
				}
			}
		}
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			break
		}
		must(err)
	}
	if crash {
		fmt.Printf("SNAP-PREFIX %d %d\n", last.seq, tail.seq)
		if !input.Scan() || input.Text() != fmt.Sprintf("accept %d %d", last.seq, tail.seq) {
			panic("recovery prefix not authorized")
		}
	}
	if tail.seq != 0 {
		// Restore the matched prefix in reverse commit order.
		tail.write(raw, sector{})
		db.send(fmt.Sprintf("DELETE FROM journal WHERE seq=%d;", tail.seq))
		db.expect("done")
	}
	return last
}

func commit(db *sqlite, raw *os.File, seq int64, blocks int64) position {
	if seq > journalBytes/int64(len(sector{})) {
		panic("RAW journal full")
	}
	var token [16]byte
	rand.Read(token[:])
	p := position{seq, hex.EncodeToString(token[:])}
	start := time.Now()
	db.send(fmt.Sprintf("INSERT INTO journal VALUES(%d,'%s');", seq, p.token))
	db.expect("done")
	var fsync time.Duration
	if blocks > 0 {
		// The external ACK token determines both offset and payload for restore.
		var block [4096]byte
		var seed [32]byte
		copy(seed[:], token[:])
		_, err := io.ReadFull(mrand.NewChaCha8(seed), block[:])
		must(err)
		offset := int64(binary.LittleEndian.Uint64(token[:]) % uint64(blocks))
		_, err = raw.WriteAt(block[:], journalBytes+offset*4096)
		must(err)
		t := time.Now()
		must(raw.Sync())
		fsync = time.Since(t)
	}
	p.write(raw, p.record())
	elapsed := time.Since(start)
	var now unix.Timespec
	must(unix.ClockGettime(unix.CLOCK_MONOTONIC, &now))
	if blocks > 0 {
		fmt.Printf("SNAP-ACK %d %s %d %d %d\n", seq, p.token, elapsed.Microseconds(), now.Nano()/1000, fsync.Nanoseconds())
	} else {
		fmt.Printf("SNAP-ACK %d %s %d %d\n", seq, p.token, elapsed.Microseconds(), now.Nano()/1000)
	}
	return p
}

// Linux _IOWR('X', 119/120, int).
const (
	fiFreeze = 0xc0045877
	fiThaw   = 0xc0045878
)

func freeze(root, disk, raw *os.File, last position, id string, commands <-chan string) (stop bool) {
	fd := int(root.Fd())
	must(raw.Sync())
	must(unix.Syncfs(fd))
	must(unix.IoctlSetInt(fd, fiFreeze, 0))
	// The watchdog owns the thaw if Stop returns false. It can release
	// the filesystem even if serial output blocks before the host replies.
	expired := make(chan struct{})
	watchdog := time.AfterFunc(2*time.Second, func() {
		must(unix.IoctlSetInt(fd, fiThaw, 0))
		close(expired)
	})
	if err := disk.Sync(); err != nil {
		if watchdog.Stop() {
			must(unix.IoctlSetInt(fd, fiThaw, 0))
		} else {
			<-expired
		}
		panic(err)
	}
	select {
	case <-expired:
		fmt.Println("SNAP-TIMEOUT", id)
		return false
	default:
	}
	fmt.Printf("SNAP-FROZEN %s %d %s\n", id, last.seq, last.token)
	for {
		select {
		case <-expired:
			fmt.Println("SNAP-TIMEOUT", id)
			return false
		case cmd := <-commands:
			if cmd != "thaw "+id && cmd != "stop" {
				continue
			}
			if watchdog.Stop() {
				must(unix.IoctlSetInt(fd, fiThaw, 0))
				fmt.Println("SNAP-THAW", id)
			} else {
				<-expired
				fmt.Println("SNAP-TIMEOUT", id)
			}
			return cmd == "stop"
		}
	}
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
	cmdline, err := os.ReadFile("/proc/cmdline")
	must(err)
	if slices.Contains(strings.Fields(string(cmdline)), "snap.large=1") {
		journalBytes = 512 << 20
	}
	root, err := os.Open("/")
	must(err)
	disk, err := os.Open("/dev/vda")
	must(err)
	raw, err := os.OpenFile("/dev/vdb", os.O_RDWR, 0)
	must(err)
	db := openSQLite(slices.Contains(strings.Fields(string(cmdline)), "snap.extra=1"))
	s := bufio.NewScanner(os.Stdin)
	last := recoverRows(db, raw, slices.Contains(strings.Fields(string(cmdline)), "snap.crash=1"), s)
	fmt.Printf("SNAP-READY %d %s\n", last.seq, last.token)

	commands := make(chan string)
	go func() {
		for s.Scan() {
			commands <- s.Text()
		}
		must(s.Err())
		panic("serial EOF")
	}()
	var ticks <-chan time.Time
	var interval time.Duration
	var blocks int64
	fill := mrand.NewChaCha8([32]byte{1})
	for {
		select {
		case cmd := <-commands:
			arg, value, _ := strings.Cut(cmd, " ")
			switch arg {
			case "load":
				mib, err := strconv.Atoi(value)
				must(err)
				if ticks != nil || mib < 1 || mib > 128 {
					panic("invalid load")
				}
				buf := make([]byte, 1<<20)
				for range mib {
					_, err = io.ReadFull(fill, buf)
					must(err)
					_, err = raw.WriteAt(buf, journalBytes+blocks*4096)
					must(err)
					blocks += 256
				}
				must(raw.Sync())
				fmt.Println("SNAP-LOADED", blocks/256)
			case "run":
				ms, err := strconv.ParseUint(value, 10, 32)
				must(err)
				interval = time.Duration(ms) * time.Millisecond
				ticks = time.After(0)
			case "freeze":
				if !freeze(root, disk, raw, last, value, commands) {
					continue
				}
				fallthrough
			case "stop":
				must(db.in.Close())
				must(db.cmd.Wait())
				must(raw.Close())
				must(disk.Close())
				must(root.Close())
				unix.Sync()
				must(unix.Mount("/dev/vda", "/", "ext4", unix.MS_REMOUNT|unix.MS_RDONLY, ""))
				fmt.Println("SNAP-STOP")
				must(unix.Reboot(unix.LINUX_REBOOT_CMD_RESTART))
			case "thaw": // Late reply after a timeout.
			default:
				panic("unknown command: " + cmd)
			}
		case <-ticks:
			last = commit(db, raw, last.seq+1, blocks)
			ticks = time.After(interval)
		}
	}
}
