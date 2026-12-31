package vmrunner

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"srv/internal/storage"
)

func TestHAStreamProbeCommands(t *testing.T) {
	for _, tc := range []struct {
		phase, tool string
		args        []string
	}{
		{"initial", "lvs", []string{"--noheadings"}},
		{"initial", "dmsetup", []string{"info", "-c"}},
		{"periodic", "lvm", []string{"vgs", "--noheadings"}},
		{"final", "drbdsetup", []string{"show", "test"}},
		{"final", "drbdsetup", []string{"events2", "--now", "--statistics", "test"}},
	} {
		t.Run(tc.phase+"/"+tc.tool+"/"+tc.args[0], func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("PATH", dir)
			t.Setenv("READY", filepath.Join(dir, "ready"))
			// Killing just the waiter would leave the sleeper holding both
			// output pipes and the inherited lock.
			stub := `#!/bin/sh
test -e /proc/self/fd/3 || exit 1
/bin/sleep 8 &
: > "$READY"
wait
`
			if err := os.WriteFile(filepath.Join(dir, tc.tool), []byte(stub), 0700); err != nil {
				t.Fatal(err)
			}
			lock, err := os.Create(filepath.Join(dir, "lock"))
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Close()
			if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX); err != nil {
				t.Fatal(err)
			}
			ctx := storage.WithInheritedLock(t.Context(), lock)
			var w http.ResponseWriter = stalledHAWriter{httptest.NewRecorder(), make(chan struct{})}
			pins := []pinnedSnapshot{{file: haTestPin{strings.NewReader("bytes")}}}
			if tc.phase == "final" {
				w = haFrameRecorder{httptest.NewRecorder()} // Deliver the payload before the final probe.
			}
			calls := 0
			var started time.Time
			err = writeHAStream(ctx, w, haCut{}, pins, []int64{5}, "fast", func(ctx context.Context) error {
				calls++
				if calls == 1 && tc.phase != "initial" {
					return nil
				}
				started = time.Now()
				ctx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
				defer cancel()
				_, err := blockCommand(ctx, tc.tool, tc.args...)
				return err
			})
			if !errors.Is(err, context.DeadlineExceeded) || time.Since(started) > 3*time.Second {
				t.Fatalf("probe returned after %v: %v", time.Since(started), err)
			}
			if _, err := os.Stat(os.Getenv("READY")); err != nil {
				t.Fatal(err)
			}
			lock.Close()
			other, err := os.Open(lock.Name())
			if err != nil {
				t.Fatal(err)
			}
			defer other.Close()
			if err := unix.Flock(int(other.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
				t.Fatalf("probe left a lock holder behind: %v", err)
			}
		})
	}
}

func TestHAProbeDoesNotInterruptMutations(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	for tool, arg := range map[string]string{"lvremove": "-y", "lvm": "lvremove", "drbdsetup": "connect", "lvs": "--noheadings"} {
		if err := os.WriteFile(filepath.Join(dir, tool), []byte("#!/bin/sh\n/bin/sleep 0.2\necho done\n"), 0700); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		if tool != "lvs" { // Ordinary reads outside HA probes retain the waiter, too.
			ctx = haProbeContext(ctx)
		}
		out, err := blockCommand(ctx, tool, arg)
		cancel()
		if err != nil || out != "done" {
			t.Fatalf("%s interrupted: %q %v", tool, out, err)
		}
	}
}
