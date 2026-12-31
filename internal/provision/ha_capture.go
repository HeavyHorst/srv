package provision

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"srv/internal/model"
	"srv/internal/vmrunner"
)

type liveHARunner interface {
	ProbeHALive(context.Context, vmrunner.HALiveBackup) (window, framed bool, err error)
	CaptureHA(context.Context, vmrunner.HALiveBackup, func(context.Context) (func() error, error), func(time.Time, time.Time, io.Reader) error) (time.Time, error)
}

func CheckHAHook(argv []string) error {
	if len(argv) < 2 || !slices.Contains(argv[1:], "--ha-v1") {
		return errors.New("HA freeze command requires an explicit --ha-v1 argument")
	}
	return nil
}

// Only the trusted store hook chooses the guest connection and mount paths.
// The runner starts the optional stream only after a confirmed thaw.
func CaptureHALive(ctx context.Context, c liveHARunner, b vmrunner.HALiveBackup, mac string, argv []string, consume func(time.Time, time.Time, io.Reader) error) (time.Time, error) {
	if err := CheckHAHook(argv); err != nil {
		return time.Time{}, err
	}
	q := b.Binding
	addr, err := net.ParseMAC(mac)
	if err != nil || len(addr) != 6 || len(q.Disks) == 0 || len(q.Disks) != len(q.Set.Sizes) || !q.Disks[0].Attached ||
		q.Disks[0].ID != vmrunner.RootClaimID(q.InstanceID) || strings.ContainsAny(q.Name+b.JobID, " \t\r\n") {
		return time.Time{}, errors.New("invalid HA guest binding")
	}
	id := b.JobID + " " + uuid.NewString()
	var hello strings.Builder
	fmt.Fprintf(&hello, "HA1 %s %s %s", id, q.Name, addr)
	for i, disk := range q.Disks {
		if !disk.Attached {
			continue
		}
		name := disk.ID
		if i == 0 {
			name = "@root"
		} else if !model.VolumeID.MatchString(name) {
			return time.Time{}, errors.New("invalid HA volume name")
		}
		fmt.Fprintf(&hello, " %s:%d", name, q.Set.Sizes[i])
	}
	// Cancellation may interrupt preparation. Once FREEZE is sent the
	// command must stay alive until the independent thaw attempt finishes.
	hookCtx, stop := context.WithCancel(context.WithoutCancel(ctx))
	defer stop()
	prepare := time.AfterFunc(time.Minute, stop)
	defer prepare.Stop()
	interrupt := context.AfterFunc(ctx, stop)
	defer interrupt()
	h, err := startFreezeHook(hookCtx, q.Name, argv)
	if err != nil {
		return time.Time{}, err
	}
	waited := false
	defer func() {
		if !waited {
			stop()
			h.cmd.Wait()
		}
	}()
	if _, err := fmt.Fprintln(h.in, hello.String()); err != nil {
		return time.Time{}, err
	}
	if err := h.expect("READY " + id + "\n"); err != nil {
		return time.Time{}, err
	}
	return c.CaptureHA(ctx, b, func(cut context.Context) (func() error, error) {
		if !interrupt() || !prepare.Stop() {
			return nil, errors.Join(ctx.Err(), errors.New("HA guest preparation interrupted"))
		}
		freezeID := id + " " + uuid.NewString()
		deadline, ok := cut.Deadline()
		if !ok || !time.Now().Before(deadline) || cut.Err() != nil {
			return nil, errors.Join(cut.Err(), errors.New("HA freeze authorization expired"))
		}
		_, err := fmt.Fprintln(h.in, "FREEZE", freezeID)
		out := bufio.NewReader(h.out)
		read := func() string {
			line, err := out.ReadSlice('\n')
			if err != nil {
				return ""
			}
			return string(line)
		}
		var pending chan string
		frozen := "FROZEN " + freezeID + "\n"
		if err == nil {
			pending = make(chan string, 1)
			go func(ch chan string) { ch <- read() }(pending)
			select {
			case line := <-pending:
				pending = nil
				if line != frozen {
					err = errors.New("missing HA freeze receipt")
				}
			case <-cut.Done():
				err = cut.Err()
			}
		}
		thaw := func() error {
			timer := time.AfterFunc(5*time.Second, stop)
			defer timer.Stop()
			thawID := id + " " + uuid.NewString()
			_, writeErr := fmt.Fprintln(h.in, "THAW", thawID)
			h.in.Close()
			// On cancellation send THAW before joining the outstanding read.
			// A late FROZEN may precede THAWED, never authorize a cut.
			var line string
			if pending != nil {
				line = <-pending
			}
			if pending == nil || line == frozen {
				line = read()
			}
			var ack error
			if line != "THAWED "+thawID+"\n" {
				ack = errors.New("missing HA thaw receipt")
			} else if _, e := out.ReadByte(); e != io.EOF {
				ack = errors.New("unexpected guest output after thaw")
			}
			// Even a bogus buffered receipt must not kill the hook before it
			// gets a chance to process THAW. The timer still bounds Wait.
			waited = true
			if err := errors.Join(writeErr, ack, h.cmd.Wait()); err != nil {
				return errors.Join(ErrThawUnconfirmed, err)
			}
			return nil
		}
		if err != nil {
			return nil, errors.Join(err, thaw())
		}
		return thaw, nil
	}, consume)
}
