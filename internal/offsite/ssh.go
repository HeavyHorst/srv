package offsite

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"srv/internal/transfer"
)

type sshObjects struct {
	addr, name string
	config     *ssh.ClientConfig
	mu         sync.Mutex // Serialize complete frames, including parallel chunk writes.
	conn       net.Conn
	lockedRole string
	r          *bufio.Reader
	w          io.Writer
}

func (s *sshObjects) canMaintain() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lockedRole == "full"
}

func openSSH(c Config) (*sshObjects, error) {
	user, addr, ok := strings.Cut(c.SSH, "@")
	if !ok || !storeName.MatchString(user) || !storeName.MatchString(c.Store) || strings.ContainsAny(addr, " \t\n\r/@") || c.EncryptionKey == "" {
		return nil, errors.New("SSH store requires ssh=user@host[:port], store and encryption_key")
	}
	if !strings.Contains(addr, ":") || strings.HasSuffix(addr, "]") {
		addr += ":22"
	}
	host, port, err := net.SplitHostPort(addr)
	p, parseErr := strconv.ParseUint(port, 10, 16)
	if err != nil || host == "" || parseErr != nil || p == 0 {
		return nil, errors.New("invalid SSH store address")
	}
	for _, path := range []string{c.IdentityFile, c.KnownHosts} {
		st, err := os.Lstat(path)
		if !filepath.IsAbs(path) || filepath.Clean(path) != path || err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0022 != 0 || (path == c.IdentityFile && st.Mode().Perm()&0077 != 0) {
			return nil, errors.New("expected private SSH identity_file and trusted known_hosts at absolute paths")
		}
	}
	key, err := os.ReadFile(c.IdentityFile)
	if err != nil {
		return nil, err
	}
	signer, err := ssh.ParsePrivateKey(key)
	if err != nil {
		return nil, errors.New("invalid SSH store private key")
	}
	check, err := knownhosts.New(c.KnownHosts)
	if err != nil {
		return nil, errors.New("invalid SSH store known_hosts")
	}
	return &sshObjects{addr: addr, name: c.Store, config: &ssh.ClientConfig{User: user, Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)}, HostKeyCallback: check}}, nil
}

// Keep the original command for manual transfers. Never forward arbitrary
// scheduler ranks or local job identities to the store.
func (s *sshObjects) command(ctx context.Context) string {
	cmd := sshCommand + s.name
	switch _, p := transfer.Identity(ctx); p {
	case transfer.Backup:
		return cmd + " backup"
	case transfer.Restore:
		return cmd + " restore"
	default:
		return cmd
	}
}

// One SSH process holds the directory lock for the entire transaction. A
// broken connection can never resume on a new lock, even for a read.
func (s *sshObjects) Lock(ctx context.Context) (func() error, error) {
	return s.connect(ctx, s.command(ctx))
}

func (s *sshObjects) connect(ctx context.Context, command string) (func() error, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conn != nil {
		return nil, errors.New("SSH store already locked")
	}
	d := net.Dialer{Timeout: 30 * time.Second}
	conn, err := d.DialContext(ctx, "tcp", s.addr)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer func() {
		if s.conn == nil {
			stop()
			conn.Close()
		}
	}()
	conn.SetDeadline(time.Now().Add(30 * time.Second))
	c, channels, requests, err := ssh.NewClientConn(conn, s.addr, s.config)
	if err != nil {
		return nil, err
	}
	session, err := ssh.NewClient(c, channels, requests).NewSession()
	if err != nil {
		return nil, err
	}
	in, err := session.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := session.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := session.Start(command); err != nil {
		return nil, err
	}
	r := bufio.NewReader(out)
	hello, err := readLine(r)
	role, ok := strings.CutPrefix(hello, command+" ")
	if err != nil || !ok || !validSSHRole(role) {
		return nil, errors.New("SSH store unavailable: check store name, forced command and lock")
	}
	stopHeartbeat := watchSSH(conn, func() error {
		// Even SSH_MSG_REQUEST_FAILURE proves the peer is alive. This is
		// independent of the forced command and its store protocol version.
		_, _, err := c.SendRequest("keepalive@openssh.com", true, nil)
		return err
	})
	s.conn, s.r, s.w = conn, r, in
	if command == s.command(ctx) {
		s.lockedRole = role
	}
	return sync.OnceValue(func() error {
		s.mu.Lock()
		defer s.mu.Unlock()
		defer stop()
		defer stopHeartbeat()
		defer conn.Close()
		s.lockedRole = ""
		s.conn, s.r, s.w = nil, nil, nil
		// Bound shutdown independently of transport liveness.
		timer := time.AfterFunc(30*time.Second, func() { conn.Close() })
		defer timer.Stop()
		if _, err := io.WriteString(in, "end\n"); err != nil {
			return err
		}
		return session.Wait()
	}), nil
}

const sshIdleTimeout = 10 * time.Minute

// Either side may be waiting on a budget with no store traffic. Renew the
// transport deadline only after a reply, never just for sending a probe.
// Close conn before stopping the watcher to unblock an outstanding probe.
func watchSSH(conn net.Conn, probe func() error) func() {
	conn.SetDeadline(time.Now().Add(sshIdleTimeout))
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(sshIdleTimeout / 2)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				if err := probe(); err != nil {
					conn.Close()
					return
				}
				conn.SetDeadline(time.Now().Add(sshIdleTimeout))
			}
		}
	}()
	return func() { close(stop); <-done }
}

func (s *sshObjects) exchange(ctx context.Context, line string, data []byte, receive func(context.Context, string) error) (err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Transport keepalives say nothing about progress of the store command.
	ctx, cancel := context.WithTimeout(ctx, 6*time.Hour)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.conn == nil || strings.ContainsAny(line, "\r\n") || len(line) >= 4096 {
		return errors.New("invalid or unlocked SSH store request")
	}
	conn := s.conn
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer func() {
		if !stop() {
			err = ctx.Err()
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, errOversize) {
			conn.Close()
		}
	}()
	if _, err := io.WriteString(s.w, line+"\n"); err != nil {
		return err
	}
	if len(data) > 0 {
		if _, err := transfer.Writer(ctx, s.w, transfer.Send, "").Write(data); err != nil {
			return err
		}
	}
	reply, err := readLine(s.r)
	if err != nil {
		return err
	}
	if reply == "error no space left on device" {
		return errors.New("SSH store: no space left on device")
	}
	if receive != nil {
		return receive(ctx, reply)
	}
	if reply != "ok" {
		return errors.New("SSH store rejected request")
	}
	return nil
}

func (s *sshObjects) Get(ctx context.Context, k string, limit int64) ([]byte, error) {
	var data []byte
	err := s.exchange(ctx, fmt.Sprintf("get %s %d", k, limit), nil, func(ctx context.Context, reply string) error {
		if reply == "missing" {
			return fs.ErrNotExist
		}
		if reply == "oversize" {
			return errOversize
		}
		length, ok := strings.CutPrefix(reply, "data ")
		n, valid := sshObjectSize(length)
		if !ok || !valid || n > limit {
			return errors.New("invalid SSH object size")
		}
		data = make([]byte, n)
		_, err := io.ReadFull(transfer.Reader(ctx, s.r, transfer.Receive, ""), data)
		return err
	})
	return data, err
}

func (s *sshObjects) Put(ctx context.Context, k string, b []byte) error {
	return s.exchange(ctx, fmt.Sprintf("put %s %d", k, len(b)), b, nil)
}

func (s *sshObjects) hasMany(ctx context.Context, keys []string) (string, error) {
	var bits string
	err := s.exchange(ctx, "has "+strings.Join(keys, " "), nil, func(_ context.Context, reply string) error {
		var ok bool
		bits, ok = strings.CutPrefix(reply, "has ")
		if !ok || len(bits) != len(keys) || strings.Trim(bits, "01") != "" {
			return errors.New("invalid SSH presence response")
		}
		return nil
	})
	return bits, err
}

func (s *sshObjects) Has(ctx context.Context, k string) (bool, error) {
	bits, err := s.hasMany(ctx, []string{k})
	return bits == "1", err
}

func (s *sshObjects) List(ctx context.Context, prefix string) ([]string, error) {
	var keys []string
	err := s.exchange(ctx, "list "+prefix, nil, func(_ context.Context, line string) error {
		for line != "ok" {
			if !strings.HasPrefix(line, prefix) || !storeKey.MatchString(line) || !validKey(line) {
				return errors.New("invalid SSH store listing")
			}
			keys = append(keys, line)
			var err error
			line, err = readLine(s.r)
			if err != nil {
				return err
			}
		}
		return nil
	})
	return keys, err
}

func (s *sshObjects) Delete(ctx context.Context, k string) error {
	return s.exchange(ctx, "delete "+k, nil, nil)
}
func (s *sshObjects) syncFiles() error    { return s.exchange(context.Background(), "sync", nil, nil) }
func (s *sshObjects) cleanUploads() error { return s.exchange(context.Background(), "clean", nil, nil) }
func (s *sshObjects) fenceManifests() error {
	return s.exchange(context.Background(), "fence", nil, nil)
}
