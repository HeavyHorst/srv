package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"tailscale.com/ipn"
	"tailscale.com/ipn/ipnstate"
	ipnstore "tailscale.com/ipn/store"
	"tailscale.com/tsnet"
	"tailscale.com/types/logger"

	"srv/internal/provision"
	"srv/internal/store"
)

type nanosProxy struct {
	node    io.Closer
	http    *http.Server
	url     string
	closing chan struct{} // Protected by nanosProxyMu; non-nil once cleanup starts.
}

type nanosProxyNode interface {
	io.Closer
	Up(context.Context) (*ipnstate.Status, error)
	Listen(string, string) (net.Listener, error)
}

// tsnet can go online even if its profile write failed. Retain the first
// failure through enrollment, including failures followed by cached writes.
type nanosProxyState struct {
	ipn.StateStore
	mu  sync.Mutex
	err error
}

func (s *nanosProxyState) WriteState(key ipn.StateKey, value []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	err := s.StateStore.WriteState(key, value)
	if s.err == nil {
		s.err = err
	}
	return err
}

var syncNanosStateDir = func(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

// ensureNanosProxy runs under the app mutation lock so an initial enrollment
// and the later release update cannot overwrite each other's stored state.
func (a *App) ensureNanosProxy(ctx context.Context, app *store.NanosApp) (string, error) {
	name := app.Name
	a.nanosProxyMu.Lock()
	if err := a.nanosProxyContext.Err(); err != nil {
		a.nanosProxyMu.Unlock()
		return "", err
	}
	if p := a.nanosProxies[name]; p != nil {
		closing := p.closing != nil
		a.nanosProxyMu.Unlock()
		if closing {
			return "", fmt.Errorf("app proxy %q cleanup is still in progress", name)
		}
		return p.url, nil
	}
	if _, busy := a.nanosProxyStarting[name]; busy {
		a.nanosProxyMu.Unlock()
		return "", fmt.Errorf("app proxy %q startup or cleanup is still in progress", name)
	}
	if a.nanosProxyStarting == nil {
		a.nanosProxyStarting = make(map[string]struct{})
	}
	a.nanosProxyStarting[name] = struct{}{}
	a.nanosProxyMu.Unlock()
	release := func() {
		a.nanosProxyMu.Lock()
		delete(a.nanosProxyStarting, name)
		a.nanosProxyMu.Unlock()
	}
	releaseHere := true
	defer func() {
		if releaseHere {
			release()
		}
	}()

	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	stop := context.AfterFunc(a.nanosProxyContext, cancel)
	defer cancel()
	defer stop()

	dir := filepath.Join(a.cfg.StateDir(), "nanos-proxies", app.Name)
	path := filepath.Join(dir, "tailscaled.state")
	if app.NodeID != "" {
		if _, err := os.Stat(path); err != nil {
			return "", fmt.Errorf("restore app Tailnet state for node %s: %w", app.NodeID, err)
		}
	}
	file, err := ipnstore.NewFileStore(logger.Discard, path)
	if err != nil {
		return "", fmt.Errorf("open app Tailnet state: %w", err)
	}
	state := &nanosProxyState{StateStore: file}
	// tsnet falls back to process-wide credentials when AuthKey is empty.
	// Never use the backend's credentials to enroll a replacement app node.
	authKey := "tskey-auth-invalid"
	if app.NodeID == "" {
		key, revoke, err := a.provisioner.NanosProxyAuthKey(ctx)
		if err != nil {
			return "", err
		}
		defer func() {
			done := make(chan struct{})
			go func() {
				defer close(done)
				cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if err := revoke(cleanup); err != nil {
					a.log.Warn("revoke Nanos proxy enrollment key", "app", name, "err", err)
				}
			}()
			select {
			case <-done:
			case <-ctx.Done():
			}
		}()
		if key == "" {
			return "", errors.New("Tailnet OAuth returned no app enrollment key")
		}
		authKey = key
	}
	serverConfig := &tsnet.Server{
		Dir: dir, Hostname: app.Name, AuthKey: authKey, ControlURL: a.cfg.TailscaleControlURL,
		Store:    state,
		UserLogf: func(string, ...any) {},
	}
	var node nanosProxyNode = serverConfig
	if a.newNanosProxyNode != nil {
		node = a.newNanosProxyNode(serverConfig)
	}
	closeAndRelease := func() {
		_ = node.Close()
		release()
	}
	defer func() {
		if releaseHere {
			releaseHere = false
			go closeAndRelease()
		}
	}()
	// Up may ignore cancellation during initialization. Its worker retains
	// exclusive access to the state directory until both Up and Close return.
	type upResult struct {
		status *ipnstate.Status
		err    error
	}
	up := make(chan upResult)
	go func() {
		status, err := node.Up(ctx)
		select {
		case up <- upResult{status, err}:
		case <-ctx.Done():
			closeAndRelease()
		}
	}()
	var result upResult
	select {
	case result = <-up:
	case <-ctx.Done():
		releaseHere = false // Cleanup belongs to the worker until Up returns.
		return "", ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	state.mu.Lock()
	writeErr := state.err
	if result.err == nil && writeErr == nil && app.NodeID == "" {
		// FileStore syncs the file before rename, not its directory entry.
		for _, parent := range []string{dir, filepath.Dir(dir), a.cfg.StateDir(), a.cfg.DataDirAbs()} {
			if syncErr := syncNanosStateDir(parent); syncErr != nil {
				writeErr = fmt.Errorf("sync %s: %w", parent, syncErr)
				break
			}
		}
	}
	state.mu.Unlock()
	if writeErr != nil {
		return "", fmt.Errorf("persist app Tailnet state: %w", writeErr)
	}
	if result.err != nil {
		return "", fmt.Errorf("connect app proxy to Tailnet: %w", result.err)
	}
	self := result.status.Self
	if self == nil || self.ID == "" || self.DNSName == "" {
		return "", errors.New("app proxy has no Tailnet identity or DNS name")
	}
	id := string(self.ID)
	if app.NodeID != "" && app.NodeID != id {
		return "", fmt.Errorf("app Tailnet identity changed: expected %s, got %s", app.NodeID, id)
	}
	if app.NodeID == "" {
		app.NodeID = id
		if err := a.store.SaveNanosApp(ctx, *app); err != nil {
			return "", fmt.Errorf("save app Tailnet identity: %w", err)
		}
	}
	port := strconv.Itoa(a.cfg.NanosDeployPort)
	listener, err := node.Listen("tcp", ":"+port)
	if err != nil {
		return "", fmt.Errorf("listen on app Tailnet node: %w", err)
	}
	host := strings.TrimSuffix(self.DNSName, ".")
	if port != "80" {
		host = net.JoinHostPort(host, port)
	}
	server := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			a.proxyNanosApp(w, r, name, provision.NanosEndpoint)
		}),
		ReadHeaderTimeout: 5 * time.Second, IdleTimeout: time.Minute,
	}
	appURL := (&url.URL{Scheme: "http", Host: host, Path: "/"}).String()
	proxy := &nanosProxy{node: node, http: server, url: appURL}
	a.nanosProxyMu.Lock()
	if err := ctx.Err(); err != nil {
		a.nanosProxyMu.Unlock()
		return "", err
	}
	// The timer callback may not have canceled ctx yet at the deadline.
	if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
		a.nanosProxyMu.Unlock()
		return "", context.DeadlineExceeded
	}
	if err := a.nanosProxyContext.Err(); err != nil {
		a.nanosProxyMu.Unlock()
		return "", err
	}
	if a.nanosProxies == nil {
		a.nanosProxies = make(map[string]*nanosProxy)
	}
	a.nanosProxies[name] = proxy
	delete(a.nanosProxyStarting, name)
	a.nanosProxyMu.Unlock()
	releaseHere = false
	go func() {
		if err := server.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
			a.log.Warn("serve Nanos proxy", "app", name, "err", err)
			a.nanosProxyMu.Lock()
			if a.nanosProxies[name] == proxy {
				a.startNanosProxyClose(name, proxy)
			}
			a.nanosProxyMu.Unlock()
		}
	}()
	return appURL, nil
}

func (a *App) shutdownSSHAndNanos(ctx context.Context) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		a.closeNanosProxies(ctx)
	}()
	if a.sshServer != nil {
		_ = a.sshServer.Shutdown(ctx)
	}
	<-done
}

func (a *App) closeNanosProxies(ctx context.Context) {
	a.nanosProxyMu.Lock()
	closing := make([]<-chan struct{}, 0, len(a.nanosProxies))
	for name, proxy := range a.nanosProxies {
		closing = append(closing, a.startNanosProxyClose(name, proxy))
	}
	a.nanosProxyMu.Unlock()
	for _, done := range closing {
		select {
		case <-done:
		case <-ctx.Done():
			return
		}
	}
}

// Called under nanosProxyMu. Keep the registry entry until the sole cleanup
// worker has finished using the app's state, even if shutdown stops waiting.
func (a *App) startNanosProxyClose(name string, proxy *nanosProxy) <-chan struct{} {
	if proxy.closing == nil {
		done := make(chan struct{})
		proxy.closing = done
		go func() {
			_ = proxy.http.Close()
			_ = proxy.node.Close()
			a.nanosProxyMu.Lock()
			delete(a.nanosProxies, name)
			close(done)
			a.nanosProxyMu.Unlock()
		}()
	}
	return proxy.closing
}
