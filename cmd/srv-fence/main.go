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
)

type config struct {
	Asset   string `json:"asset"`
	Probe   string `json:"fence_probe"`
	Command string `json:"fence_command,omitempty"`
}

type observation struct {
	Asset     string  `json:"asset"`
	Power     string  `json:"power"`
	Inhibited bool    `json:"restart_inhibited"`
	Blocked   bool    `json:"replication_paths_blocked"`
	Observed  float64 `json:"observed_unix"`
}

var assetID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:-]{0,127}$`)

func main() {
	blocked := flag.Bool("blocked", false, "also require all replication paths to be blocked")
	flag.Parse()
	if flag.NArg() != 2 {
		fmt.Fprintln(os.Stderr, "usage: srv-fence [-blocked] check-on|check-off|power-off ASSET < fence.json")
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	status, err := run(ctx, os.Stdin, flag.Arg(0), flag.Arg(1), *blocked)
	if err != nil {
		fmt.Fprintln(os.Stderr, "STOP:", err)
		os.Exit(1)
	}
	if err := json.MarshalWrite(os.Stdout, status); err != nil {
		os.Exit(1)
	}
}

func run(ctx context.Context, input io.Reader, action, asset string, blocked bool) (observation, error) {
	var c config
	if json.UnmarshalRead(input, &c, json.RejectUnknownMembers(true)) != nil ||
		!assetID.MatchString(asset) || c.Asset != asset || !filepath.IsAbs(c.Probe) {
		return observation{}, errors.New("invalid fence configuration or asset mismatch")
	}
	if c.Command != "" {
		probe, err := os.Stat(c.Probe)
		command, cmdErr := os.Stat(c.Command)
		if !filepath.IsAbs(c.Command) || err != nil || cmdErr != nil || os.SameFile(probe, command) {
			return observation{}, errors.New("fence command and probe must be separate absolute executables")
		}
	}
	switch action {
	case "check-on", "check-off":
		return c.check(ctx, strings.TrimPrefix(action, "check-"), blocked, 0)
	case "power-off":
		if blocked || c.Command == "" {
			return observation{}, errors.New("power-off requires separate command and probe, without -blocked")
		}
		if _, err := c.check(ctx, "on", false, 0); err != nil {
			return observation{}, err
		}
		if err := hook(ctx, c.Command, asset, nil); err != nil {
			return observation{}, errors.New("power-off outcome unknown; check-off before any further action")
		}
		// A command receipt is not proof. Require a new observation after it returns.
		status, err := c.check(ctx, "off", false, time.Now().Unix())
		if err != nil {
			return observation{}, fmt.Errorf("power-off unconfirmed; do not retry automatically: %w", err)
		}
		return status, nil
	default:
		return observation{}, errors.New("unknown fence operation")
	}
}

func (c config) check(ctx context.Context, power string, blocked bool, since int64) (observation, error) {
	var output probeOutput
	if err := hook(ctx, c.Probe, c.Asset, &output); err != nil {
		return observation{}, errors.New("fence probe failed or timed out")
	}
	var s observation
	if json.Unmarshal(output.buf.Bytes(), &s, json.RejectUnknownMembers(true)) != nil || s.Asset != c.Asset || s.Power != power {
		return observation{}, errors.New("invalid fence observation, wrong asset or wrong power state")
	}
	now := float64(time.Now().UnixNano()) / 1e9
	if s.Observed > now || now-s.Observed > 30 || s.Observed < float64(since) {
		return observation{}, errors.New("stale or future fence observation")
	}
	if power == "off" && !s.Inhibited || blocked && !s.Blocked {
		return observation{}, errors.New("restart inhibition or replication isolation not proven")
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
