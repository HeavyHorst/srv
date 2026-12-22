package coldstore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
	"srv/internal/storage"
	"srv/internal/transfer"
)

// DefaultTimeout accommodates large disk transfers; both peers must allow it.
const DefaultTimeout = 6 * time.Hour
const defaultTimeout = DefaultTimeout
const cleanupTimeout = 30 * time.Second

type Client struct{ Config Config }

var hostPattern = regexp.MustCompile(`^(root@)?[a-zA-Z0-9][a-zA-Z0-9.:-]*$`)

// Check the whole trust chain: a safe leaf can still be replaced through a
// writable or user-owned ancestor. No sticky-directory exception is permitted.
func validateCredential(path string, lstat func(string) (os.FileInfo, error), private ...bool) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return errors.New("SSH credential path must be absolute and clean")
	}
	for p := path; ; p = filepath.Dir(p) {
		st, err := lstat(p)
		if err != nil {
			return err
		}
		raw, ok := st.Sys().(*syscall.Stat_t)
		if !ok || raw.Uid != 0 || st.Mode().Perm()&0022 != 0 {
			return fmt.Errorf("SSH credential component %s must be root-owned and not writable by group or others", p)
		}
		if p == path {
			if len(private) > 0 && private[0] && st.Mode().Perm()&0077 != 0 {
				return errors.New("private SSH key must not grant group or other permissions")
			}
			if !st.Mode().IsRegular() {
				return errors.New("SSH credentials must be regular files")
			}
		} else if !st.IsDir() {
			return errors.New("SSH credential ancestors must be nonsymlink directories")
		}
		if p == "/" {
			return nil
		}
	}
}

// Validate allows an entirely disabled configuration. Zero Timeout selects the
// default; a negative timeout is never meaningful for an enabled transport.
func (c Config) Validate() error {
	if c.Host == "" {
		return nil
	}
	if c.Timeout < 0 {
		return errors.New("cold store timeout must be nonnegative")
	}
	if err := c.validateSSH(); err != nil {
		return err
	}
	for _, name := range []string{"ssh", "btrfs", "zstd"} {
		if _, err := exec.LookPath(name); err != nil {
			return fmt.Errorf("cold store requires %s: %w", name, err)
		}
	}
	return nil
}

func (c Config) validateSSH() error {
	if !hostPattern.MatchString(c.Host) {
		return errors.New("host must be a hostname/IP, optionally prefixed root@")
	}
	for i, p := range []string{c.IdentityFile, c.KnownHostsFile} {
		if err := validateCredential(p, os.Lstat, i == 0); err != nil {
			return err
		}
		// OpenSSH expands tokens in filenames. Do not allow administrator paths
		// whose actual interpretation differs from the validated filesystem path.
		for _, ch := range p {
			if ch <= ' ' || ch == '%' || ch == '"' || ch == '\'' || ch == '\\' {
				return errors.New("unsafe SSH filename")
			}
		}
	}
	return nil
}

func (c Client) sshArgs(r request) ([]string, error) {
	if err := c.Config.validateSSH(); err != nil {
		return nil, err
	}
	command, err := encodeRequest(r)
	if err != nil {
		return nil, err
	}
	return []string{"-F", "/dev/null", "-T", "-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=yes", "-o", "IdentitiesOnly=yes", "-o", "IdentityAgent=none", "-o", "GlobalKnownHostsFile=/dev/null", "-o", "UserKnownHostsFile=" + c.Config.KnownHostsFile, "-o", "ConnectTimeout=15", "-o", "ConnectionAttempts=1", "-o", "ServerAliveInterval=15", "-o", "ServerAliveCountMax=2", "-o", "ClearAllForwardings=yes", "-o", "PermitLocalCommand=no", "-o", "ProxyCommand=none", "-l", "root", "-i", c.Config.IdentityFile, "--", c.Config.Host, command}, nil
}

func bounded(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	return context.WithTimeout(ctx, timeout)
}

// limitBuffer keeps subprocess diagnostics and metadata bounded without making
// the child block when it writes more than the retained diagnostic prefix.
type limitBuffer struct {
	buffer   bytes.Buffer
	overflow bool
}

func (b *limitBuffer) Len() int                   { return b.buffer.Len() }
func (b *limitBuffer) String() string             { return b.buffer.String() }
func (b *limitBuffer) Read(p []byte) (int, error) { return b.buffer.Read(p) }

func (b *limitBuffer) Write(p []byte) (int, error) {
	n := len(p)
	keep := maxMetadata - b.Len()
	if len(p) > keep {
		p = p[:keep]
		b.overflow = true
	}
	_, _ = b.buffer.Write(p)
	return n, nil
}

func run(ctx context.Context, name string, args []string, in io.Reader, out io.Writer) error {
	cmd := exec.CommandContext(ctx, name, args...)
	// Pin local storage writers, not the transport: OpenSSH closes inherited
	// descriptors. Remote mutations have their own namespace lock and journal.
	if name == "btrfs" {
		storage.InheritLocks(ctx, cmd)
	}
	cmd.Stdin, cmd.Stdout = in, out
	var stderr limitBuffer
	cmd.Stderr = &stderr
	cmd.WaitDelay = time.Second
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s: %w: %s", name, err, stderr.String())
	}
	return nil
}

// Meter the uncompressed Btrfs stream and the compressed SSH payload, not
// the local RPC or zstd's work. A migration uses just the Btrfs endpoint.
func pipelineReader(ctx context.Context, from, to string, in io.Reader) io.Reader {
	switch from {
	case "btrfs":
		in = transfer.Reader(ctx, in, transfer.Read, "")
	case "ssh":
		in = transfer.Reader(ctx, in, transfer.Receive, "")
	}
	switch to {
	case "btrfs":
		return transfer.Reader(ctx, in, transfer.Write, "")
	case "ssh":
		return transfer.Reader(ctx, in, transfer.Send, "")
	}
	return in
}

func pipeline(ctx context.Context, in io.Reader, out io.Writer, commands ...[]string) error {
	return runPipeline(ctx, "", in, out, commands...)
}

// Probe both meters before sshPipe changes the descriptor flags. Helpers
// expect blocking stdio; an already nonblocking SSH stream needs a relay.
func directPipelineFile(ctx context.Context, from, to string, f *os.File) bool {
	if pipelineReader(ctx, from, to, f) != f {
		return false
	}
	flags, err := unix.FcntlInt(f.Fd(), unix.F_GETFL, 0)
	return err == nil && flags&unix.O_NONBLOCK == 0
}

// The forced command owns its SSH stdio. Register inherited blocking pipes
// with Go's poller so a failed helper can interrupt an idle SSH peer. The
// duplicate shares O_NONBLOCK with the original; never do this on local RPCs.
func sshPipe(ctx context.Context, f *os.File) (*os.File, error) {
	fd, err := unix.FcntlInt(f.Fd(), unix.F_DUPFD_CLOEXEC, 3)
	if err != nil {
		return nil, err
	}
	if err := unix.SetNonblock(fd, true); err != nil {
		unix.Close(fd)
		return nil, err
	}
	pipe := os.NewFile(uintptr(fd), f.Name())
	context.AfterFunc(ctx, func() { _ = pipe.Close() })
	return pipe, nil
}

// Keep throttled copies separate from Cmd.Wait. A child failure must cancel
// outstanding grants, and successful exit must not truncate a slow final copy.
func runPipeline(ctx context.Context, forcedOperation string, in io.Reader, out io.Writer, commands ...[]string) error {
	return runStreamPipeline(ctx, forcedOperation, in, out, nil, commands...)
}

func runStreamPipeline(ctx context.Context, forcedOperation string, in io.Reader, out io.Writer, receive *deltaState, commands ...[]string) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmds := make([]*exec.Cmd, len(commands))
	stderrs := make([]limitBuffer, len(commands))
	var pipes []*os.File
	var relays []func() error
	closePipes := func() {
		for _, p := range pipes {
			_ = p.Close()
		}
	}
	defer closePipes()
	for i, command := range commands {
		cmd := exec.CommandContext(ctx, command[0], command[1:]...)
		if command[0] == "btrfs" {
			storage.InheritLocks(ctx, cmd)
		}
		cmd.Stderr = &stderrs[i]
		cmd.WaitDelay = time.Second
		cmds[i] = cmd
		var upstream *os.File
		var src io.Reader
		if i > 0 {
			r, w, err := os.Pipe()
			if err != nil {
				return err
			}
			pipes = append(pipes, w)
			cmds[i-1].Stdout = w
			src = pipelineReader(ctx, commands[i-1][0], command[0], r)
			if src == r {
				pipes = append(pipes, r)
				cmd.Stdin = r
				continue
			}
			defer r.Close() // also cover setup failure before relays start
			upstream = r
		} else if in != nil {
			from := ""
			if forcedOperation == "put" {
				from = "ssh"
			}
			if f, ok := in.(*os.File); ok {
				if receive == nil && directPipelineFile(ctx, from, command[0], f) {
					cmd.Stdin = f
					continue
				}
				if forcedOperation == "put" {
					pipe, err := sshPipe(ctx, f)
					if err != nil {
						return err
					}
					defer pipe.Close()
					in = pipe
				}
			}
			src = pipelineReader(ctx, from, command[0], in)
		} else {
			continue
		}
		r, w, err := os.Pipe()
		if err != nil {
			return err
		}
		pipes = append(pipes, r)
		cmd.Stdin = r
		defer w.Close()
		relays = append(relays, func() error {
			if upstream != nil {
				defer upstream.Close()
			}
			defer w.Close()
			if receive != nil && i == 0 {
				return receive.forward(ctx, src, w)
			}
			_, err := io.Copy(w, src)
			return err
		})
	}
	last := len(cmds) - 1
	send := commands[last][0] == "btrfs" && len(commands[last]) > 1 && commands[last][1] == "send"
	to := ""
	if forcedOperation == "get" {
		to = "ssh"
	}
	f, file := out.(*os.File)
	if out == nil || (!send && to == "") || (file && directPipelineFile(ctx, commands[last][0], to, f)) {
		cmds[last].Stdout = out
	} else {
		if file && forcedOperation == "get" {
			pipe, err := sshPipe(ctx, f)
			if err != nil {
				return err
			}
			defer pipe.Close()
			out = pipe
		}
		r, w, err := os.Pipe()
		if err != nil {
			return err
		}
		pipes = append(pipes, w)
		cmds[last].Stdout = w
		defer r.Close()
		src := pipelineReader(ctx, commands[last][0], to, r)
		relays = append(relays, func() error {
			defer r.Close()
			_, err := io.Copy(out, src)
			return err
		})
	}
	results := make(chan error, len(cmds)+len(relays))
	started := 0
	var failures []error
	for i := len(cmds) - 1; i >= 0; i-- {
		if err := cmds[i].Start(); err != nil {
			failures = append(failures, err)
			cancel()
			break
		}
		started++
		go func(i int) {
			err := cmds[i].Wait()
			if err != nil {
				err = fmt.Errorf("%s: %w: %s", commands[i][0], err, stderrs[i].String())
			}
			results <- err
		}(i)
	}
	closePipes()
	if started == len(cmds) {
		for _, relay := range relays {
			go func() { results <- relay() }()
		}
		started += len(relays)
	}
	for range started {
		if err := <-results; err != nil {
			failures = append(failures, err)
			cancel()
			// A failed helper can leave either HTTP relay blocked on its peer.
			if body, ok := in.(interface{ CancelRead() }); ok {
				body.CancelRead()
			}
			if body, ok := out.(interface{ CancelWrite() }); ok {
				body.CancelWrite()
			}
		}
	}
	return errors.Join(failures...)
}

func (c Client) stat(ctx context.Context, id string) (Object, error) {
	var o Object
	args, err := c.sshArgs(request{Operation: "stat", Object: Object{ID: id}})
	if err != nil {
		return o, err
	}
	var out limitBuffer
	if err := run(ctx, "ssh", args, nil, &out); err != nil {
		return o, err
	}
	if out.overflow {
		return o, errors.New("oversized stat response")
	}
	if err := decode(&out, &o); err != nil {
		return o, err
	}
	if err := o.validate(); err != nil {
		return o, err
	}
	if o.ID != id {
		return o, errors.New("stat returned wrong object ID")
	}
	return o, nil
}

func (c Client) Stat(ctx context.Context, id string) (Object, error) {
	ctx, cancel := bounded(ctx, c.Config.Timeout)
	defer cancel()
	return c.stat(ctx, id)
}

func (c Client) Put(ctx context.Context, o Object, snapshotPath, parentPath string) error {
	ctx, cancel := bounded(ctx, c.Config.Timeout)
	defer cancel()
	if err := o.validate(); err != nil {
		return err
	}
	if (parentPath == "") != (o.Parent == "") {
		return errors.New("parent path and object parent must be supplied together")
	}
	if err := verifyDiskIdentity(ctx, snapshotPath, o, false); err != nil {
		return err
	}
	args, err := c.sshArgs(request{Operation: "put", Object: o, Compression: "zstd"})
	if err != nil {
		return err
	}
	// An unsuccessful stat is not proof of absence. Only a successful exact
	// match skips upload; the remote put independently refuses all overwrites.
	if existing, err := c.stat(ctx, o.ID); err == nil {
		if existing != o {
			return errors.New("immutable object already exists with different metadata")
		}
		return nil
	}
	if o.Parent != "" {
		parent, err := c.stat(ctx, o.Parent)
		if err != nil {
			return fmt.Errorf("parent: %w", err)
		}
		if err := verifyDiskIdentity(ctx, parentPath, parent, false); err != nil {
			return err
		}
	}
	if err := pipeline(ctx, nil, nil, append([]string{"btrfs"}, sendArgs(snapshotPath, parentPath)...), []string{"zstd", "-q", "-c"}, append([]string{"ssh"}, args...)); err != nil {
		// Do not delete an object after a lost acknowledgement: it may already
		// have been durably published. A later exact Stat/Put resolves ambiguity.
		return err
	}
	actual, err := c.stat(ctx, o.ID)
	if err != nil {
		return err
	}
	if actual != o {
		return errors.New("uploaded object metadata mismatch")
	}
	return nil
}

func (c Client) Get(ctx context.Context, o Object, destDir, parentID string) (string, error) {
	ctx, cancel := bounded(ctx, c.Config.Timeout)
	defer cancel()
	if err := o.validate(); err != nil {
		return "", err
	}
	args, err := c.sshArgs(request{Operation: "get", Object: Object{ID: o.ID}, Parent: parentID, Compression: "zstd"})
	if err != nil {
		return "", err
	}
	actual, err := c.stat(ctx, o.ID)
	if err != nil {
		return "", err
	}
	if actual != o {
		return "", errors.New("remote object metadata mismatch")
	}
	if err := storage.RequireBtrfs(destDir); err != nil {
		return "", err
	}
	st, err := os.Stat(destDir)
	if err != nil {
		return "", err
	}
	if !st.IsDir() || st.Mode().Perm()&0022 != 0 {
		return "", errors.New("receive destination must be a non-writable-by-others directory")
	}
	stage, err := os.MkdirTemp(destDir, ".cold-receive-")
	if err != nil {
		return "", err
	}
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer cancel()
		_ = storage.RemoveTree(cleanupCtx, stage)
	}()
	if err := pipeline(ctx, nil, nil, append([]string{"ssh"}, args...), []string{"zstd", "-q", "-d", "-c"}, []string{"btrfs", "receive", stage}); err != nil {
		return "", err
	}
	disk, err := receivedDisk(ctx, stage, o)
	if err != nil {
		return "", err
	}
	if err := storage.SyncPath(filepath.Join(disk, "rootfs.img")); err != nil {
		return "", err
	}
	if err := storage.SyncPath(disk); err != nil {
		return "", err
	}
	if err := storage.SyncPath(stage); err != nil {
		return "", err
	}
	dest := filepath.Join(destDir, o.ID)
	// Publish the ordinary container: RENAME_NOREPLACE on a read-only Btrfs
	// subvolume can return EROFS. Keep the received disk immutable throughout.
	if err := unix.Renameat2(unix.AT_FDCWD, stage, unix.AT_FDCWD, dest, unix.RENAME_NOREPLACE); err != nil {
		return "", err
	}
	if err := storage.SyncPath(destDir); err != nil {
		return "", err
	}
	return filepath.Join(dest, filepath.Base(disk)), nil
}

func (c Client) Delete(ctx context.Context, id string) error {
	ctx, cancel := bounded(ctx, c.Config.Timeout)
	defer cancel()
	args, err := c.sshArgs(request{Operation: "delete", Object: Object{ID: id}})
	if err != nil {
		return err
	}
	return run(ctx, "ssh", args, nil, io.Discard)
}
