package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

type writerFunc func([]byte) (int, error)

func (w writerFunc) Write(p []byte) (int, error) { return w(p) }

func TestCoordinate(t *testing.T) {
	const frozen = "freeze1 freeze2 FROZEN\n"
	const thaw = "thaw2 thaw1 "
	for _, tc := range []struct {
		name, input, fail, want string
	}{
		{"success", "THAW\n", "", frozen + thaw + "THAWED\n"},
		{"eof", "", "", frozen + thaw},
		{"unterminated", "THAW", "", frozen + thaw},
		{"crlf", "THAW\r\n", "", frozen + thaw},
		{"invalid", "NOPE\nTHAW\n", "", frozen + thaw},
		{"partial freeze", "THAW\n", "freeze2", "freeze1 freeze2 thaw1 "},
		{"broken pipe", "THAW\n", "FROZEN\n", frozen + thaw},
		{"failed thaw", "THAW\n", "thaw2", frozen + thaw},
		{"failed ack", "THAW\n", "THAWED\n", frozen + thaw + "THAWED\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var events strings.Builder
			ioctl := func(fd int, request uint, arg int) error {
				op := fmt.Sprint(map[uint]string{fiFreeze: "freeze", fiThaw: "thaw"}[request], fd)
				events.WriteString(op + " ")
				if op == tc.fail {
					return errors.New("ioctl failed")
				}
				return nil
			}
			out := writerFunc(func(p []byte) (int, error) {
				events.Write(p)
				if string(p) == tc.fail {
					return 0, io.ErrClosedPipe
				}
				return len(p), nil
			})
			err := coordinate(t.Context(), []mount{{"/", 1}, {"/data", 2}}, ioctl, strings.NewReader(tc.input), out)
			if (err == nil) != (tc.name == "success") || events.String() != tc.want {
				t.Fatalf("got %q, error %v; want %q", events.String(), err, tc.want)
			}
		})
	}
}

func TestBlockedFreeze(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		releaseFreeze := make(chan struct{})
		releaseFirstThaw := make(chan struct{})
		releaseLateThaw := make(chan struct{})
		thaws := make(chan int, 3)
		firstErr := errors.New("first thaw failed")
		lateErr := errors.New("late thaw failed")
		ioctl := func(fd int, request uint, arg int) error {
			if request == fiFreeze {
				if fd == 2 {
					<-releaseFreeze
				}
				return nil
			}
			thaws <- fd
			if fd == 2 {
				<-releaseLateThaw
				return lateErr
			}
			<-releaseFirstThaw
			return firstErr
		}
		var out strings.Builder
		done := make(chan error, 1)
		go func() {
			done <- coordinate(ctx, []mount{{"/", 1}, {"/data", 2}}, ioctl, strings.NewReader("THAW\n"), &out)
		}()
		synctest.Wait()
		<-ctx.Done()
		synctest.Wait()
		if len(thaws) != 1 || <-thaws != 1 || len(done) != 0 {
			t.Error("watchdog must thaw first mount while second freeze is pending, without returning")
		}
		close(releaseFreeze)
		synctest.Wait()
		if len(thaws) != 1 || <-thaws != 2 || len(done) != 0 {
			t.Error("must thaw late freeze and wait for its cleanup")
		}
		close(releaseLateThaw)
		synctest.Wait()
		if len(done) != 0 {
			t.Error("returned before watchdog cleanup completed")
		}
		close(releaseFirstThaw)
		err := <-done
		if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, firstErr) || !errors.Is(err, lateErr) || out.Len() != 0 {
			t.Fatalf("error %v, output %q", err, out.String())
		}
	})
}

func TestWatchdog(t *testing.T) {
	for _, blockWrite := range []bool{false, true} {
		r, w := io.Pipe()
		var out io.Writer = io.Discard
		if blockWrite {
			out = w
		}
		var thawed bool
		ioctl := func(fd int, request uint, arg int) error {
			thawed = request == fiThaw
			return nil
		}
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		err := coordinate(ctx, []mount{{"/", 1}}, ioctl, r, out)
		cancel()
		r.Close()
		w.Close()
		if !errors.Is(err, context.DeadlineExceeded) || !thawed {
			t.Fatalf("blockWrite=%v: error %v, thawed=%v", blockWrite, err, thawed)
		}
	}
}
