// srv-fence runs on the independent management host. It never promotes DRBD.
package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
	"srv/internal/fence"
)

type config struct {
	Asset    string `json:"asset"`
	Probe    string `json:"fence_probe"`
	Command  string `json:"fence_command,omitempty"`
	StateDir string `json:"state_dir,omitempty"`
	Address  string `json:"address,omitempty"`
	HostKey  string `json:"host_key,omitempty"`
}

var assetID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:-]{0,127}$`)

func main() {
	blocked := flag.Bool("blocked", false, "also require all replication paths to be blocked")
	flag.Parse()
	if flag.NArg() < 2 {
		fmt.Fprintln(os.Stderr, "usage: srv-fence [-blocked] check-on|check-off|power-off ASSET < fence.json\n       srv-fence confirm|takeover ASSET NAME ID < fence.json")
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	status, err := run(ctx, os.Stdin, flag.Arg(0), flag.Arg(1), *blocked, flag.Args()[2:]...)
	if err != nil {
		fmt.Fprintln(os.Stderr, "STOP:", err)
		os.Exit(1)
	}
	if err := json.MarshalWrite(os.Stdout, status); err != nil {
		os.Exit(1)
	}
}

func run(ctx context.Context, input io.Reader, action, asset string, blocked bool, args ...string) (any, error) {
	var c config
	if json.UnmarshalRead(input, &c, json.RejectUnknownMembers(true)) != nil ||
		!assetID.MatchString(asset) || c.Asset != asset || !filepath.IsAbs(c.Probe) {
		return nil, errors.New("invalid fence configuration or asset mismatch")
	}
	if c.Command != "" {
		probe, err := os.Stat(c.Probe)
		command, cmdErr := os.Stat(c.Command)
		if !filepath.IsAbs(c.Command) || err != nil || cmdErr != nil || os.SameFile(probe, command) {
			return nil, errors.New("fence command and probe must be separate absolute executables")
		}
	}
	if action == "confirm" || action == "takeover" {
		if len(args) != 2 || blocked {
			return nil, errors.New("use confirm|takeover ASSET NAME ID without -blocked")
		}
		return c.confirm(ctx, args[0], args[1], action == "takeover", 30*time.Second)
	}
	if len(args) != 0 {
		return nil, errors.New("unexpected arguments after asset")
	}
	switch action {
	case "check-on", "check-off":
		return c.check(ctx, strings.TrimPrefix(action, "check-"), blocked, 0)
	case "power-off":
		if blocked || c.Command == "" {
			return nil, errors.New("power-off requires separate command and probe, without -blocked")
		}
		if _, err := c.check(ctx, "on", false, 0); err != nil {
			return nil, err
		}
		if err := c.consume(); err != nil {
			return nil, fmt.Errorf("cannot reserve host for power-off; use check-off: %w", err)
		}
		if err := hook(ctx, c.Command, asset, nil); err != nil {
			return nil, errors.New("power-off outcome unknown; check-off before any further action")
		}
		// A command receipt is not proof. Require a new observation after it returns.
		status, err := c.check(ctx, "off", false, float64(time.Now().UnixNano())/1e9)
		if err != nil {
			return nil, fmt.Errorf("power-off unconfirmed; do not retry automatically: %w", err)
		}
		return status, nil
	default:
		return nil, errors.New("unknown fence operation")
	}
}

// Never remove the marker, even if starting the hook fails. Re-arming a host
// after reconciliation is a separate operator decision, not a VM operation.
func (c config) consume() error {
	if !filepath.IsAbs(c.StateDir) {
		return errors.New("absolute state_dir required")
	}
	dir, err := os.OpenFile(c.StateDir, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer dir.Close()
	info, err := dir.Stat()
	if err != nil || info.Mode().Perm()&0077 != 0 || int(info.Sys().(*syscall.Stat_t).Uid) != os.Geteuid() {
		return errors.New("state_dir must be private and owned by the operator")
	}
	name := c.Asset + ".power-off"
	fd, err := unix.Openat(int(dir.Fd()), name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC, 0600)
	if err != nil {
		return err
	}
	marker := os.NewFile(uintptr(fd), name)
	return errors.Join(marker.Sync(), marker.Close(), dir.Sync())
}

func (c config) check(ctx context.Context, power string, blocked bool, since float64) (fence.Observation, error) {
	var output probeOutput
	if err := hook(ctx, c.Probe, c.Asset, &output); err != nil {
		return fence.Observation{}, errors.New("fence probe failed or timed out")
	}
	var s fence.Observation
	if json.Unmarshal(output.buf.Bytes(), &s, json.RejectUnknownMembers(true)) != nil || s.Asset != c.Asset || s.Power != power {
		return fence.Observation{}, errors.New("invalid fence observation, wrong asset or wrong power state")
	}
	now := float64(time.Now().UnixNano()) / 1e9
	if s.Observed > now || now-s.Observed > 30 || s.Observed < since {
		return fence.Observation{}, errors.New("stale or future fence observation")
	}
	if power == "off" && !s.Inhibited || blocked && !s.Blocked {
		return fence.Observation{}, errors.New("restart inhibition or replication isolation not proven")
	}
	return s, nil
}

type probeOutput struct{ buf bytes.Buffer }

func (p *probeOutput) Write(b []byte) (int, error) {
	if len(b) > 4096-p.buf.Len() {
		return 0, errors.New("oversized fence observation")
	}
	return p.buf.Write(b)
}

func hook(ctx context.Context, path, asset string, out io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, asset)
	cmd.Stdout = out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = time.Second
	return errors.Join(cmd.Run(), ctx.Err())
}
