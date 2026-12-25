package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/google/uuid"
)

// The independent session owns every lock from the outset. Only the SSH
// helper holds the write end of its command pipe, so even SIGKILL delivers
// EOF to the watchdog. Never kill the watchdog on client cancellation.
func superviseHA(ctx context.Context, args []string) error {
	cmd := exec.Command("/proc/self/exe", append([]string{"--ha-v1-watchdog"}, args...)...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		return err
	}
	defer w.Close()
	cmd.Stdin = r
	err = cmd.Start()
	r.Close()
	if err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, func() { w.Close() })
	defer stop()
	go func() {
		defer w.Close()
		io.Copy(w, os.Stdin)
	}()
	return cmd.Wait()
}

var guestMAC = regexp.MustCompile(`^([0-9a-f]{2}:){5}[0-9a-f]{2}$`)

func checkHello(line, name, mac string, disks []haDisk) (string, error) {
	parts := strings.SplitN(line, " ", 4)
	if len(parts) != 4 || parts[0] != "HA1" || parts[1] == parts[2] || !guestMAC.MatchString(mac) {
		return "", errors.New("invalid HA1 header")
	}
	for _, s := range parts[1:3] {
		if id, err := uuid.Parse(s); err != nil || id == uuid.Nil || id.String() != s {
			return "", errors.New("invalid HA1 UUID")
		}
	}
	want := name + " " + mac
	for _, d := range disks {
		want += fmt.Sprintf(" %s:%d", d.id, d.size)
	}
	if parts[3] != want+"\n" {
		return "", errors.New("HA1 guest identity or disk inventory mismatch")
	}
	return " " + parts[1] + " " + parts[2] + "\n", nil
}

func challenge(in *bufio.Reader, op, tag, previous string) (string, error) {
	got, err := in.ReadSlice('\n')
	prefix := op + tag + " "
	value, ok := strings.CutPrefix(strings.TrimSuffix(string(got), "\n"), prefix)
	id, parseErr := uuid.Parse(value)
	if err != nil || in.Buffered() != 0 || !ok || parseErr != nil || id == uuid.Nil || id.String() != value ||
		strings.Contains(tag, value) || value == previous {
		return "", fmt.Errorf("invalid HA1 %s challenge", op)
	}
	return value, nil
}

// A stalled fsync must not prevent the watchdog from releasing the locks.
func flush(ctx context.Context, disks []haDisk) error {
	done := make(chan error, 1)
	go func() {
		for _, d := range disks {
			if ctx.Err() != nil {
				return
			}
			if err := d.block.Sync(); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-done:
		return err
	}
}

func session(ctx context.Context, tag string, disks []haDisk, mounts []mount, ioctl ioctlFunc, in *bufio.Reader, out io.Writer) error {
	if in.Buffered() != 0 {
		return errors.New("premature HA1 command")
	}
	if err := exchange(ctx, out, "READY"+tag, nil); err != nil {
		return err
	}
	tag = strings.TrimSuffix(tag, "\n")
	freezeID, err := challenge(in, "FREEZE", tag, "")
	if err != nil {
		return err
	}
	deadline := time.Now().Add(15 * time.Second)
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	// Detect EOF even while a writer, FIFREEZE or fsync is still pending.
	var frozen atomic.Bool
	thaw := make(chan string, 1)
	go func() {
		id, err := challenge(in, "THAW", tag, freezeID)
		if err != nil || !frozen.Load() {
			cancel()
			return
		}
		thaw <- id
	}()
	var raw []haDisk
	for _, d := range disks {
		if d.raw {
			// Even a failed acknowledgement may have stopped the writer.
			raw = append(raw, d)
			if err := d.writer(ctx, "freeze", "FSYNCED\n"); err != nil {
				return errors.Join(err, releaseRaw(raw))
			}
		}
	}
	// Root last, then flush every block device, including RAW.
	mounts = append(mounts[1:], mounts[0])
	var thawID string
	err = hold(ctx, mounts, ioctl, raw, func() error {
		if err := flush(ctx, disks); err != nil {
			return err
		}
		if !time.Now().Before(deadline) {
			return context.DeadlineExceeded
		}
		frozen.Store(true)
		if err := exchange(ctx, out, "FROZEN"+tag+" "+freezeID+"\n", nil); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
		case thawID = <-thaw:
		}
		return ctx.Err()
	})
	if err != nil || ctx.Err() != nil {
		return errors.Join(err, ctx.Err())
	}
	// The process may have been descheduled past the deadline before
	// the timeout callback ran. Never acknowledge that as regular thaw.
	if !time.Now().Before(deadline) {
		return context.DeadlineExceeded
	}
	return exchange(ctx, out, "THAWED"+tag+" "+thawID+"\n", nil)
}

// Only the locally configured executable is invoked. `freeze /dev/vdX`
// must stop the writer, drain I/O and fsync before printing FSYNCED\n.
// `thaw /dev/vdX` must be idempotent and confirm release with THAWED\n.
func (d haDisk) writer(ctx context.Context, op, ack string) error {
	cmd := exec.CommandContext(ctx, d.path, op, d.device)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = time.Second
	output, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("RAW %s %s: %w", d.id, op, err)
	}
	if string(output) != ack {
		return fmt.Errorf("RAW %s did not confirm %s", d.id, op)
	}
	return nil
}

func releaseRaw(raw []haDisk) error {
	var err error
	for i := len(raw) - 1; i >= 0; i-- {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err = errors.Join(err, raw[i].writer(ctx, "thaw", "THAWED\n"))
		cancel()
	}
	return err
}
