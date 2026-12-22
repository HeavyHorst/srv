// srv-backup-freeze holds guest filesystems frozen during VM backup capture.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
)

// linux/fs.h: _IOWR('X', 119/120, int). Both Linux ioctl layouts set
// the top two bits for read+write and encode sizeof(int) at bit 16.
const (
	fiFreeze = 3<<30 | 4<<16 | 'X'<<8 | 119
	fiThaw   = 3<<30 | 4<<16 | 'X'<<8 | 120
)

func main() {
	// A disconnected SSH client must cause EPIPE, not process exit.
	signal.Ignore(unix.SIGPIPE)
	ctx, stop := signal.NotifyContext(context.Background(), unix.SIGHUP, unix.SIGINT, unix.SIGTERM, unix.SIGQUIT)
	err := run(ctx, os.Args[1:])
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "srv-backup-freeze:", err)
		os.Exit(1)
	}
}

type mount struct {
	path string
	fd   int
}

func run(ctx context.Context, paths []string) error {
	if len(paths) == 0 {
		return errors.New("usage: srv-backup-freeze / [/data ...]")
	}
	var mounts []mount
	seen := make(map[[2]uint32]string)
	for _, path := range paths {
		if !filepath.IsAbs(path) {
			return fmt.Errorf("expected absolute mount path: %q", path)
		}
		fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		if err != nil {
			return fmt.Errorf("open %q: %w", path, err)
		}
		defer unix.Close(fd)
		var st unix.Statx_t
		if err := unix.Statx(fd, "", unix.AT_EMPTY_PATH, unix.STATX_BASIC_STATS, &st); err != nil {
			return fmt.Errorf("statx %q: %w", path, err)
		}
		if st.Attributes_mask&unix.STATX_ATTR_MOUNT_ROOT == 0 {
			return errors.New("kernel cannot verify mount roots via statx")
		}
		if st.Attributes&unix.STATX_ATTR_MOUNT_ROOT == 0 {
			return fmt.Errorf("not a mount root: %q", path)
		}
		dev := [2]uint32{st.Dev_major, st.Dev_minor}
		if other, ok := seen[dev]; ok {
			return fmt.Errorf("%q and %q share a filesystem", other, path)
		}
		seen[dev] = path
		mounts = append(mounts, mount{path, fd})
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return coordinate(ctx, mounts, unix.IoctlSetInt, os.Stdin, os.Stdout)
}

type ioctlFunc func(int, uint, int) error

func coordinate(ctx context.Context, mounts []mount, ioctl ioctlFunc, in io.Reader, out io.Writer) error {
	if err := hold(ctx, mounts, ioctl, in, out); err != nil {
		return err
	}
	return exchange(ctx, out, "THAWED\n", nil)
}

func hold(ctx context.Context, mounts []mount, ioctl ioctlFunc, in io.Reader, out io.Writer) error {
	for i, m := range mounts {
		if err := ctx.Err(); err != nil {
			return errors.Join(err, thaw(mounts[:i], ioctl))
		}

		// FIFREEZE can block indefinitely. During this call only, the
		// watchdog may take ownership of the already frozen prefix.
		done := make(chan error, 1)
		stop := context.AfterFunc(ctx, func() { done <- thaw(mounts[:i], ioctl) })
		err := ioctl(m.fd, fiFreeze, 0)
		if err != nil {
			err = fmt.Errorf("freeze %q: %w", m.path, err)
		}
		if !stop() {
			// Thaw a late success before waiting for the watchdog. Join
			// both cleanups before run can close any mount descriptor.
			if err == nil {
				err = thaw(mounts[i:i+1], ioctl)
			}
			return errors.Join(ctx.Err(), err, <-done)
		}
		if err != nil {
			return errors.Join(err, thaw(mounts[:i], ioctl))
		}
	}
	err := exchange(ctx, out, "FROZEN\n", in)
	return errors.Join(err, thaw(mounts, ioctl))
}

func thaw(mounts []mount, ioctl ioctlFunc) error {
	var err error
	for i := len(mounts) - 1; i >= 0; i-- {
		m := mounts[i]
		if e := ioctl(m.fd, fiThaw, 0); e != nil {
			err = errors.Join(err, fmt.Errorf("thaw %q: %w", m.path, e))
		}
	}
	return err
}

func exchange(ctx context.Context, out io.Writer, line string, in io.Reader) error {
	// Either SSH pipe can block. Keep cleanup independent of both; the
	// process exits after thaw, even if a pipe never becomes ready.
	done := make(chan error, 1)
	go func() {
		if ctx.Err() != nil {
			return
		}
		n, err := io.WriteString(out, line)
		if err == nil && n != len(line) {
			err = io.ErrShortWrite
		}
		if err != nil || in == nil {
			done <- err
			return
		}
		var reply [1]byte
		for _, want := range []byte("THAW\n") {
			if _, err := io.ReadFull(in, reply[:]); err != nil {
				done <- fmt.Errorf("read THAW: %w", err)
				return
			}
			if reply[0] != want {
				done <- errors.New("expected THAW line")
				return
			}
		}
		done <- nil
	}()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-done:
		return errors.Join(err, ctx.Err())
	}
}
