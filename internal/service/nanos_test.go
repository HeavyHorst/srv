package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	gssh "github.com/gliderlabs/ssh"
	"tailscale.com/client/tailscale/v2"
	"tailscale.com/derp/derpserver"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/tailcfg"
	"tailscale.com/tsnet"
	"tailscale.com/tstest/integration/testcontrol"
	"tailscale.com/types/key"

	"srv/internal/model"
	"srv/internal/provision"
	"srv/internal/store"
	"srv/internal/vmrunner"
)

func TestNanosReleaseSwitch(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	t.Setenv("TS_AUTHKEY", "backend-key-must-not-be-used")
	t.Setenv("TS_NO_LOGS_NO_SUPPORT", "true")
	const appKey = "tskey-auth-test"
	relay := derpserver.New(key.NewNode(), t.Logf)
	defer relay.Close()
	derpHTTP := httptest.NewTLSServer(derpserver.Handler(relay))
	defer derpHTTP.Close()
	control := &testcontrol.Server{
		MagicDNSDomain: "nanos.test",
		DNSConfig:      &tailcfg.DNSConfig{Proxied: true},
		DERPMap: &tailcfg.DERPMap{Regions: map[tailcfg.DERPRegionID]*tailcfg.DERPRegion{1: {
			RegionID: 1, RegionCode: "test", Nodes: []*tailcfg.DERPNode{{
				Name: "test", RegionID: 1, HostName: "127.0.0.1", IPv4: "127.0.0.1", IPv6: "none",
				DERPPort: derpHTTP.Listener.Addr().(*net.TCPAddr).Port, STUNPort: -1, InsecureForTests: true,
			}},
		}}}, Logf: t.Logf,
	}
	control.HTTPTestServer = httptest.NewServer(control)
	defer control.HTTPTestServer.Close()
	var minted, revoked atomic.Int32
	var onMint atomic.Pointer[func() error]
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "POST /api/v2/oauth/token":
			fmt.Fprint(w, `{"access_token":"test-token","token_type":"Bearer","expires_in":3600}`)
		case "POST /api/v2/tailnet/test/keys":
			if hook := onMint.Swap(nil); hook != nil {
				if err := (*hook)(); err != nil {
					t.Error(err)
				}
			}
			var key tailscale.CreateKeyRequest
			err := json.NewDecoder(r.Body).Decode(&key)
			create := key.Capabilities.Devices.Create
			if err != nil || r.Header.Get("Authorization") != "Bearer test-token" || create.Ephemeral || create.Reusable || !create.Preauthorized || strings.Join(create.Tags, ",") != "tag:nanos" {
				t.Errorf("invalid app enrollment request: %+v, %v", create, err)
				http.Error(w, "invalid enrollment", 400)
				return
			}
			minted.Add(1)
			fmt.Fprintf(w, `{"id":"test-key","key":%q}`, appKey)
		case "DELETE /api/v2/tailnet/test/keys/test-key":
			revoked.Add(1)
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer api.Close()
	cfg := loadServiceTestConfig(t, map[string]string{
		"TS_TAILNET": "test", "TS_CLIENT_SECRET": "test-secret", "TS_API_BASE_URL": api.URL,
		"TS_CONTROL_URL": control.HTTPTestServer.URL, "SRV_NANOS_DEPLOY_TAGS": "tag:nanos",
	})
	cfg.GuestReadyTimeout, cfg.NanosDeployPort = 100*time.Millisecond, 8081
	a := &App{store: newServiceTestStore(t), cfg: cfg, nanosProxyContext: ctx, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	var err error
	a.provisioner, err = provision.New(cfg, a.log, a.store)
	if err != nil {
		t.Fatal(err)
	}
	defer a.closeNanosProxies(context.Background())
	var candidateHealthy atomic.Bool
	var redirectFollowed atomic.Bool
	startRelease := func(name string, port int, healthPath string, health func(w http.ResponseWriter)) (store.NanosRelease, string) {
		t.Helper()
		inst := serviceTestInstance(name, model.StateReady, time.Now().UTC())
		inst.Image, inst.NanosReadyPort = "nanos-release", port
		if err := a.store.CreateInstance(ctx, inst); err != nil {
			t.Fatal(err)
		}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == healthPath {
				health(w)
				return
			}
			if r.URL.Path == "/should-not-follow" {
				redirectFollowed.Store(true)
				return
			}
			fmt.Fprintf(w, "%s %s %q", name, r.URL.RequestURI(), r.Header.Get("X-Forwarded-Prefix"))
		}))
		t.Cleanup(server.Close)
		return store.NanosRelease{Name: name, ID: inst.ID, Port: port, HealthPath: healthPath}, strings.TrimPrefix(server.URL, "http://")
	}
	old, oldAddr := startRelease("old", 8080, "/ready-old", func(w http.ResponseWriter) { w.WriteHeader(http.StatusNoContent) })
	next, nextAddr := startRelease("next", 9000, "/ready-next", func(w http.ResponseWriter) {
		if candidateHealthy.Load() {
			w.WriteHeader(http.StatusNoContent)
		} else {
			w.Header().Set("Location", "/should-not-follow")
			w.WriteHeader(http.StatusFound)
		}
	})
	dial := (&net.Dialer{}).DialContext
	endpoint := func(inst model.Instance) (string, func(context.Context, string, string) (net.Conn, error), error) {
		return map[string]string{old.ID: oldAddr, next.ID: nextAddr}[inst.ID], dial, nil
	}
	ingress := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.proxyNanosApp(w, r, "hello", endpoint)
	}))
	defer ingress.Close()
	get := func(path string, status int, body string) {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, "GET", ingress.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Forwarded-Prefix", "/spoofed")
		r, err := ingress.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		data, err := io.ReadAll(r.Body)
		if err != nil || r.StatusCode != status || string(data) != body {
			t.Fatalf("GET %s: %d %q, %v", path, r.StatusCode, data, err)
		}
	}
	const path = "/apps/hello/hello%2Fworld?count=7"
	old.Env = map[string]string{"LOG_LEVEL": "info", "KEEP": "a=b"}
	old.Files = map[string][]byte{"settings.yaml": []byte("mode: old\n"), "keep.txt": []byte("keep me")}
	app := store.NanosApp{Name: "hello", Pending: old.Name}
	if err := a.store.SaveNanosApp(ctx, app); err != nil {
		t.Fatal(err)
	}
	get(path, 404, "404 page not found\n")
	appURL, err := a.activateNanosRelease(ctx, app, old, endpoint)
	if err != nil || appURL != "http://hello.nanos.test:8081/" {
		t.Fatalf("first release URL = %q, err = %v", appURL, err)
	}
	app, err = a.store.NanosApp(ctx, "hello")
	if err != nil || app.NodeID == "" {
		t.Fatalf("first release has no durable identity: %+v, %v", app, err)
	}
	firstID := app.NodeID
	if err := a.putNanosConfig(ctx, []string{"app", "config", "put", "hello", "settings.yaml"}, strings.NewReader("mode: new\n")); err != nil {
		t.Fatal(err)
	}
	assertConfig := func(wantLevel string, wantStaged bool) {
		t.Helper()
		result, err := a.showNanosConfig(ctx, []string{"app", "config", "show", "hello"})
		var got struct {
			Env         map[string]string `json:"env"`
			Files       []string          `json:"files"`
			StagedFiles []string          `json:"staged_files"`
		}
		if err != nil || json.Unmarshal([]byte(result.stdout), &got) != nil ||
			got.Env["LOG_LEVEL"] != wantLevel || got.Env["KEEP"] != "a=b" ||
			!slices.Equal(got.Files, []string{"keep.txt", "settings.yaml"}) ||
			wantStaged != slices.Equal(got.StagedFiles, []string{"settings.yaml"}) || strings.Contains(result.stdout, "mode:") {
			t.Fatalf("config show: %s, %v", result.stdout, err)
		}
	}
	app, err = a.store.NanosApp(ctx, "hello")
	if err != nil {
		t.Fatal(err)
	}
	shape := provision.CreateOptions{VCPUCount: 2, MemoryMiB: 128}
	options, err := nanosReleaseOptions([]string{"--env", "LOG_LEVEL=debug mode", "--env", "APP_CONFIG=/etc/app/settings.yaml", "--ram", "257MiB"}, app.Active, &shape, &app.DataSize)
	if err != nil {
		t.Fatal(err)
	}
	if shape.VCPUCount != 2 || shape.MemoryMiB != 257 {
		t.Fatalf("deploy did not preserve CPU while overriding RAM: %+v", shape)
	}
	next.Env = options.Env
	next.Files, err = nanosConfigFiles(app)
	if err != nil || string(next.Files["settings.yaml"]) != "mode: new\n" || string(next.Files["keep.txt"]) != "keep me" {
		t.Fatalf("candidate config files: %q, %v", next.Files, err)
	}
	app.Pending = next.Name
	if err := a.store.SaveNanosApp(ctx, app); err != nil {
		t.Fatal(err)
	}
	if _, err := a.activateNanosRelease(ctx, app, next, endpoint); err == nil || redirectFollowed.Load() {
		t.Fatalf("redirect must not pass health check, err = %v", err)
	}
	assertConfig("info", true)
	get(path, 200, `old /apps/hello/hello%2Fworld?count=7 ""`)
	candidateHealthy.Store(true)
	if gotURL, err := a.activateNanosRelease(ctx, app, next, endpoint); err != nil || gotURL != appURL {
		t.Fatalf("update URL = %q, err = %v", gotURL, err)
	}
	get(path, 200, `next /apps/hello/hello%2Fworld?count=7 ""`)
	app, err = a.store.NanosApp(ctx, "hello")
	if err != nil || app.NodeID != firstID || !reflect.DeepEqual(app.Active, next) || !reflect.DeepEqual(app.Previous, old) || app.Pending != "" {
		t.Fatalf("unexpected persisted route: %+v, %v", app, err)
	}
	assertConfig("debug mode", false)
	a.closeNanosProxies(ctx)
	if gotURL, err := a.activateNanosRelease(ctx, app, app.Previous, endpoint); err != nil || gotURL != appURL {
		t.Fatalf("rollback after restart URL = %q, err = %v", gotURL, err)
	}
	get(path, 200, `old /apps/hello/hello%2Fworld?count=7 ""`)
	assertConfig("info", false)
	other := store.NanosApp{Name: "other"}
	otherURL, err := a.ensureNanosProxy(ctx, &other)
	if err != nil || otherURL != "http://other.nanos.test:8081/" || other.NodeID == firstID {
		t.Fatalf("distinct app URL = %q, NodeID = %q, err = %v", otherURL, other.NodeID, err)
	}
	client := &tsnet.Server{Dir: t.TempDir(), Hostname: "caller", AuthKey: appKey, ControlURL: cfg.TailscaleControlURL}
	defer client.Close()
	if _, err := client.Up(ctx); err != nil {
		t.Fatal(err)
	}
	tailHTTP := &http.Client{Transport: nanosTransport(client.Dial), Timeout: 5 * time.Second}
	resp, err := tailHTTP.Get(otherURL + "apps/hello/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("other app must not route to hello: %s", resp.Status)
	}
	a.closeNanosProxies(ctx)
	if err := os.Remove(filepath.Join(cfg.StateDir(), "nanos-proxies", app.Name, "tailscaled.state")); err != nil {
		t.Fatal(err)
	}
	if _, err := a.ensureNanosProxy(ctx, &app); err == nil || minted.Load() != 2 || revoked.Load() != 2 {
		t.Fatalf("lost state must not replace an identity; minted=%d revoked=%d err=%v", minted.Load(), revoked.Load(), err)
	}
	// Break writes after opening the state store, not at initial file creation.
	broken := store.NanosApp{Name: "broken", Active: old, Pending: next.Name}
	if err := a.store.SaveNanosApp(ctx, broken); err != nil {
		t.Fatal(err)
	}
	stateFailurePath := filepath.Join(cfg.StateDir(), "nanos-proxies", broken.Name, "tailscaled.state")
	breakState := func() error {
		if err := os.Remove(stateFailurePath); err != nil {
			return err
		}
		return os.Mkdir(stateFailurePath, 0o700)
	}
	onMint.Store(&breakState)
	if _, err := a.activateNanosRelease(ctx, broken, next, endpoint); err == nil || !strings.Contains(err.Error(), "persist app Tailnet state") {
		t.Fatalf("activation with unwritable state: %v", err)
	}
	if stored, err := a.store.NanosApp(ctx, broken.Name); err != nil || !reflect.DeepEqual(stored.Active, old) || stored.NodeID != "" {
		t.Fatalf("unpersisted node changed route: %+v, %v", stored, err)
	}
	onMint.Store(nil)
	unsynced := store.NanosApp{Name: "unsynced", Active: old, Pending: next.Name}
	if err := a.store.SaveNanosApp(ctx, unsynced); err != nil {
		t.Fatal(err)
	}
	syncErr := errors.New("parent fsync failed")
	var synced []string
	syncDir := syncNanosStateDir
	syncNanosStateDir = func(path string) error {
		synced = append(synced, path)
		if path == cfg.StateDir() {
			return syncErr
		}
		return syncDir(path)
	}
	_, activationErr := a.activateNanosRelease(ctx, unsynced, next, endpoint)
	syncNanosStateDir = syncDir
	if !errors.Is(activationErr, syncErr) || !slices.Equal(synced, []string{filepath.Join(cfg.StateDir(), "nanos-proxies", unsynced.Name), filepath.Join(cfg.StateDir(), "nanos-proxies"), cfg.StateDir()}) {
		t.Fatalf("activation with failed directory sync: %v, paths: %v", activationErr, synced)
	}
	if stored, err := a.store.NanosApp(ctx, unsynced.Name); err != nil || !reflect.DeepEqual(stored.Active, old) || stored.NodeID != "" || a.nanosProxies[unsynced.Name] != nil {
		t.Fatalf("unsynced state published identity or route: %+v, %v", stored, err)
	}
	// A still-responsive endpoint does not make an instance stopped during
	// authorization eligible to take over the route.
	stopped := store.NanosApp{Name: "stopped", Active: old, Pending: next.Name}
	stopCandidate := func() error {
		unlock := a.lockInstance(next.Name)
		defer unlock()
		inst, err := a.store.GetInstance(ctx, next.Name)
		if err != nil {
			return err
		}
		inst.State = model.StateStopped
		return a.store.UpdateInstance(ctx, inst)
	}
	onMint.Store(&stopCandidate)
	if _, err := a.activateNanosRelease(ctx, stopped, next, endpoint); err == nil || !strings.Contains(err.Error(), "candidate release is not ready") {
		t.Fatalf("activation of stopped candidate: %v", err)
	}
	if stored, err := a.store.NanosApp(ctx, stopped.Name); err != nil || !reflect.DeepEqual(stored.Active, old) {
		t.Fatalf("stopped candidate changed route: %+v, %v", stored, err)
	}
}

func TestNanosOAuthCancellationUnblocksShutdown(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v2/oauth/token" {
			t.Errorf("unexpected OAuth request: %s", r.URL.Path)
			return
		}
		close(entered)
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer api.Close()
	defer close(release)
	cfg := loadServiceTestConfig(t, map[string]string{
		"TS_TAILNET": "test", "TS_CLIENT_SECRET": "test-secret", "TS_API_BASE_URL": api.URL,
		"SRV_NANOS_DEPLOY_TAGS": "tag:nanos",
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a := &App{store: newServiceTestStore(t), cfg: cfg, nanosProxyContext: ctx, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	var err error
	a.provisioner, err = provision.New(cfg, a.log, a.store)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := a.ensureNanosProxy(context.Background(), &store.NanosApp{Name: "stall"})
		done <- err
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("OAuth request did not reach endpoint")
	}
	cancel()
	closed := make(chan struct{})
	go func() { a.closeNanosProxies(context.Background()); close(closed) }()
	select {
	case <-closed:
	case <-time.After(3 * time.Second):
		t.Fatal("proxy shutdown blocked on stalled OAuth token response")
	}
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("enrollment error = %v, want context canceled", err)
	}
}

type nanosTestCloser func() error

func (f nanosTestCloser) Close() error { return f() }

type nanosTestProxyNode struct {
	status    *ipnstate.Status
	up, close func() error
	listen    func() (net.Listener, error)
}

func (n *nanosTestProxyNode) Up(context.Context) (*ipnstate.Status, error) {
	return n.status, n.up()
}

func (n *nanosTestProxyNode) Close() error { return n.close() }

func (n *nanosTestProxyNode) Listen(string, string) (net.Listener, error) { return n.listen() }

func TestNanosProxyStartupCleanupDoesNotBlock(t *testing.T) {
	for _, scenario := range []string{"attempt-deadline", "shutdown-during-close"} {
		t.Run(scenario, func(t *testing.T) {
			serviceCtx, stop := context.WithCancel(context.Background())
			defer stop()
			a := &App{cfg: loadServiceTestConfig(t, nil), nanosProxyContext: serviceCtx}
			app := store.NanosApp{Name: "test", NodeID: "persisted"}
			dir := filepath.Join(a.cfg.StateDir(), "nanos-proxies", app.Name)
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "tailscaled.state"), []byte("{}"), 0o600); err != nil {
				t.Fatal(err)
			}
			wait := func(ch <-chan struct{}, what string) {
				t.Helper()
				select {
				case <-ch:
				case <-time.After(5 * time.Second):
					t.Fatalf("timed out waiting for %s", what)
				}
			}
			upEntered, closeEntered := make(chan struct{}), make(chan struct{})
			allowUp, allowClose := make(chan struct{}), make(chan struct{})
			defer func() {
				select {
				case <-allowUp:
				default:
					close(allowUp)
				}
				select {
				case <-allowClose:
				default:
					close(allowClose)
				}
			}()
			upErr := errors.New("node failed")
			var nodes int
			a.newNanosProxyNode = func(*tsnet.Server) nanosProxyNode {
				nodes++
				if nodes > 1 {
					return &nanosTestProxyNode{up: func() error { return upErr }, close: func() error { return nil }}
				}
				return &nanosTestProxyNode{up: func() error {
					close(upEntered)
					<-allowUp
					return upErr
				}, close: func() error {
					close(closeEntered)
					<-allowClose
					return nil
				}}
			}
			attemptCtx := context.Background()
			if scenario == "attempt-deadline" {
				var cancel context.CancelFunc
				attemptCtx, cancel = context.WithTimeout(attemptCtx, 500*time.Millisecond)
				defer cancel()
			} else {
				close(allowUp)
			}
			done := make(chan error, 1)
			go func() {
				_, err := a.ensureNanosProxy(attemptCtx, &app)
				done <- err
			}()
			wait(upEntered, "Up")
			want := error(context.DeadlineExceeded)
			if scenario == "shutdown-during-close" {
				wait(closeEntered, "Close before service cancellation")
				stop()
				want = upErr
			}
			select {
			case err := <-done:
				if !errors.Is(err, want) {
					t.Fatalf("enrollment: %v, want %v", err, want)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("enrollment waited for blocked tsnet cleanup")
			}
			if scenario == "shutdown-during-close" {
				return
			}
			assertBusy := func() {
				t.Helper()
				if _, err := a.ensureNanosProxy(context.Background(), &app); err == nil || !strings.Contains(err.Error(), "cleanup is still in progress") || nodes != 1 {
					t.Fatalf("retry while state is in use: nodes=%d err=%v", nodes, err)
				}
			}
			assertBusy() // Up still owns state; Close must not run concurrently.
			select {
			case <-closeEntered:
				t.Fatal("Close started before Up returned")
			default:
			}
			close(allowUp)
			wait(closeEntered, "Close after Up")
			assertBusy()
			close(allowClose)
			deadline := time.Now().Add(5 * time.Second)
			for {
				_, err := a.ensureNanosProxy(context.Background(), &app)
				if errors.Is(err, upErr) && nodes == 2 {
					break
				}
				if nodes != 1 || time.Now().After(deadline) {
					t.Fatalf("retry after cleanup: nodes=%d err=%v", nodes, err)
				}
				time.Sleep(time.Millisecond)
			}
		})
	}
}

type nanosTestDeadline struct {
	context.Context
	deadline time.Time
}

func (c nanosTestDeadline) Deadline() (time.Time, bool) { return c.deadline, true }

func TestNanosProxyDoesNotPublishAfterListenDeadline(t *testing.T) {
	a := &App{cfg: loadServiceTestConfig(t, nil), nanosProxyContext: context.Background()}
	app := store.NanosApp{Name: "test", NodeID: "persisted"}
	dir := filepath.Join(a.cfg.StateDir(), "nanos-proxies", app.Name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tailscaled.state"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	defer a.closeNanosProxies(context.Background())
	parent, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Model a deadline whose cancellation callback has not run yet.
	ctx := nanosTestDeadline{Context: parent, deadline: time.Now().Add(250 * time.Millisecond)}
	closed := make(chan struct{})
	listened := false
	a.newNanosProxyNode = func(*tsnet.Server) nanosProxyNode {
		return &nanosTestProxyNode{
			status: &ipnstate.Status{Self: &ipnstate.PeerStatus{ID: "persisted", DNSName: "test.nanos.test."}},
			up:     func() error { return nil },
			listen: func() (net.Listener, error) {
				listened = true
				time.Sleep(time.Until(ctx.deadline))
				return listener, nil
			},
			close: func() error {
				defer close(closed)
				return listener.Close()
			},
		}
	}
	if got, err := a.ensureNanosProxy(ctx, &app); !errors.Is(err, context.DeadlineExceeded) || got != "" {
		t.Fatalf("late listener published: URL=%q err=%v", got, err)
	}
	if !listened || ctx.Err() != nil {
		t.Fatal("test did not exercise a late successful Listen before context cancellation")
	}
	select {
	case <-closed:
	case <-time.After(3 * time.Second):
		t.Fatal("late listener was not closed")
	}
	a.nanosProxyMu.Lock()
	proxy := a.nanosProxies[app.Name]
	a.nanosProxyMu.Unlock()
	if proxy != nil {
		t.Fatal("late listener entered the registry")
	}
}

func TestNanosShutdownDrainsSSHWhileProxyClosesBlock(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	a := &App{sshServer: &gssh.Server{}, nanosProxies: map[string]*nanosProxy{}, nanosProxyContext: context.Background()}
	sshStopped := make(chan error, 1)
	go func() { sshStopped <- a.sshServer.Serve(listener) }()
	// Wait for Serve to register its listener and accept a connection.
	conn, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, err = io.ReadFull(conn, make([]byte, 4))
	conn.Close()
	if err != nil {
		t.Fatal(err)
	}
	closing := make(chan string, 2)
	release := make(chan struct{})
	defer close(release)
	for _, name := range []string{"first", "second"} {
		a.nanosProxies[name] = &nanosProxy{url: "http://" + name, http: &http.Server{}, node: nanosTestCloser(func() error {
			closing <- name
			<-release
			return nil
		})}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	finished := make(chan struct{})
	go func() { a.shutdownSSHAndNanos(ctx); close(finished) }()
	timeout := time.After(3 * time.Second)
	for range 2 {
		select {
		case <-closing:
		case <-timeout:
			t.Fatal("proxy closes did not start concurrently")
		}
	}
	select {
	case err := <-sshStopped:
		if !errors.Is(err, gssh.ErrServerClosed) {
			t.Fatalf("SSH Serve returned %v", err)
		}
	case <-timeout:
		t.Fatal("SSH admission remained open during proxy cleanup")
	}
	cancel()
	select {
	case <-finished:
	case <-timeout:
		t.Fatal("blocked proxy cleanup exceeded shutdown budget")
	}
	// Keep admission live to model a call that already passed the service
	// cancellation check. Neither an old URL nor re-enrollment is safe here.
	if got, err := a.ensureNanosProxy(context.Background(), &store.NanosApp{Name: "first", NodeID: "persisted"}); got != "" || err == nil || !strings.Contains(err.Error(), "cleanup is still in progress") {
		t.Fatalf("retry during registered proxy cleanup: URL=%q err=%v", got, err)
	}
}

func TestNanosRunRejectsFailedRestoreAdmission(t *testing.T) {
	for _, missing := range []string{"nanos_apps", "nanos_restore"} {
		t.Run(missing, func(t *testing.T) {
			ctx := context.Background()
			cfg := loadServiceTestConfig(t, nil)
			path := filepath.Join(cfg.StateDir(), "app.db")
			st, err := store.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			inst := serviceTestInstance("active-nanos", model.StateReady, time.Now().UTC())
			inst.Image = "nanos-release"
			if err := st.CreateInstance(ctx, inst); err != nil {
				t.Fatal(err)
			}
			if err := st.SaveNanosApp(ctx, store.NanosApp{Name: "hello", Active: store.NanosRelease{Name: inst.Name, ID: inst.ID}}); err != nil {
				t.Fatal(err)
			}
			db, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if _, err := db.ExecContext(ctx, "DROP TABLE "+missing); err != nil {
				t.Fatal(err)
			}
			// Stop before any network work even if Run incorrectly ignores admission.
			if err := os.Mkdir(cfg.HostKeyPath(), 0o700); err != nil {
				t.Fatal(err)
			}
			a := &App{cfg: cfg, store: st, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
			if err := a.Run(ctx); err == nil || !strings.Contains(err.Error(), "admit Nanos startup restores") || !strings.Contains(err.Error(), missing) {
				t.Fatalf("Run did not reject failed admission: %v", err)
			}
		})
	}
}

func TestNanosDeployDataSize(t *testing.T) {
	shape := provision.CreateOptions{}
	var size int64
	release, err := nanosReleaseOptions([]string{"--port", "8080", "--data-size", "65MiB"}, store.NanosRelease{}, &shape, &size)
	if err != nil || size != 65<<20 {
		t.Fatalf("initial data size = %d, err = %v", size, err)
	}
	release.ID = "active"
	if _, err := nanosReleaseOptions(nil, release, &shape, &size); err != nil || size != 65<<20 {
		t.Fatalf("inherited data size = %d, err = %v", size, err)
	}
	if _, err := nanosReleaseOptions([]string{"--data-size", "66MiB"}, release, &shape, &size); err == nil {
		t.Fatal("changed data size of an existing app")
	}
	size = 0
	if _, err := nanosReleaseOptions([]string{"--data-size", "65MiB"}, release, &shape, &size); err == nil {
		t.Fatal("added data to an existing stateless app")
	}
}

func TestNanosAppResize(t *testing.T) {
	ctx := context.Background()
	cfg := loadServiceTestConfig(t, nil)
	dir, err := os.MkdirTemp("", "srv-nanos-resize-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	ln, err := net.Listen("unix", filepath.Join(dir, "runner.sock"))
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/vm/cold-disk-v1" {
			t.Errorf("unexpected helper operation: %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(vmrunner.ColdStatus{Phase: "hot"})
	})}
	go server.Serve(ln)
	defer server.Close()
	cfg.VMRunnerSocketPath = ln.Addr().String()
	a := &App{cfg: cfg, store: newServiceTestStore(t), log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	a.provisioner, err = provision.New(cfg, a.log, a.store)
	if err != nil {
		t.Fatal(err)
	}
	inst := serviceTestInstance("nanos-active", model.StateReady, time.Now().UTC())
	inst.Image, inst.NanosReadyPort = "nanos-release", 8080
	inst.RootFSPath = filepath.Join(cfg.InstancesDir(), inst.Name, "disk", "rootfs.img")
	writeSparseServiceTestFile(t, inst.RootFSPath, 4096)
	if err := a.store.CreateInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	app := store.NanosApp{Name: "hello", Active: store.NanosRelease{Name: inst.Name, ID: inst.ID}}
	if err := a.store.SaveNanosApp(ctx, app); err != nil {
		t.Fatal(err)
	}
	resize := []string{"app", "resize", app.Name, "--cpus", "4", "--ram", "257MiB"}
	if _, err := a.cmdNanosApp(ctx, resize); err == nil || !strings.Contains(err.Error(), "must be stopped") {
		t.Fatalf("resize running app: %v", err)
	}
	inst.State = model.StateStopped
	if err := a.store.UpdateInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	for _, flags := range [][]string{{"--cpus", "0", "--ram", "257MiB"}, {"--rootfs-size", "1GiB"}, {"--pool", "dev", "--fixed-memory"}} {
		if _, err := a.cmdNanosApp(ctx, append([]string{"app", "resize", app.Name}, flags...)); err == nil {
			t.Fatalf("accepted unsupported options: %v", flags)
		}
	}
	if _, err := a.cmdNanosApp(ctx, resize); err != nil {
		t.Fatal(err)
	}
	got, err := a.store.GetInstance(ctx, inst.Name)
	if err != nil || got.State != model.StateStopped || got.VCPUCount != 4 || got.MemoryMiB != 257 || got.ID != inst.ID || got.RootFSSizeBytes != inst.RootFSSizeBytes {
		t.Fatalf("resized app: %+v, %v", got, err)
	}
	now := time.Now().UTC()
	pool := model.MemoryPool{ID: "pool-id", Name: "dev", ReservedBytes: 2 << 30, CreatedAt: now, UpdatedAt: now}
	if err := a.store.CreateMemoryPool(ctx, pool); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []struct {
		args []string
		id   string
	}{{[]string{"--pool", pool.Name}, pool.ID}, {[]string{"--fixed-memory"}, ""}} {
		if _, err := a.cmdNanosApp(ctx, append([]string{"app", "resize", app.Name}, mode.args...)); err != nil {
			t.Fatal(err)
		}
		got, err := a.store.GetInstance(ctx, inst.Name)
		if err != nil || got.MemoryPoolID != mode.id || got.UsesMemoryPool() != (mode.id != "") || got.MemoryMiB != 257 {
			t.Fatalf("resized app using %v: %+v, %v", mode.args, got, err)
		}
	}
}

func TestNanosStartupRestoreRetry(t *testing.T) {
	ctx := context.Background()
	for _, scenario := range []string{"runner-recovers", "runtime-absent", "explicit-stop", "early-inspect"} {
		t.Run(scenario, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "app.db")
			st, err := store.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = st.Close() }()
			inst := serviceTestInstance("active-nanos", model.StateReady, time.Now().UTC())
			inst.Image, inst.NanosReadyPort, inst.GuestNetwork = "nanos-release", 8080, model.GuestNetworkHost
			inst.StartRequestID, inst.StartBootID = "restore", "boot"
			if err := st.CreateInstance(ctx, inst); err != nil {
				t.Fatal(err)
			}
			if err := st.SaveNanosApp(ctx, store.NanosApp{Name: "hello", Active: store.NanosRelease{Name: inst.Name, ID: inst.ID}}); err != nil {
				t.Fatal(err)
			}
			dir, err := os.MkdirTemp("", "srv-nanos-retry-")
			if err != nil {
				t.Fatal(err)
			}
			defer os.RemoveAll(dir)
			ln, err := net.Listen("unix", filepath.Join(dir, "runner.sock"))
			if err != nil {
				t.Fatal(err)
			}
			var available, stopped atomic.Bool
			var startChecks atomic.Int32
			server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/vm/start-result":
					if !available.Load() {
						http.Error(w, "runner unavailable", http.StatusServiceUnavailable)
						return
					}
					result := vmrunner.StartResponse{Outcome: vmrunner.StartRunning, PID: os.Getpid()}
					if stopped.Load() || scenario == "runtime-absent" || scenario == "early-inspect" {
						result = vmrunner.StartResponse{Outcome: vmrunner.StartAbsent}
					}
					_ = json.NewEncoder(w).Encode(result)
				case "/vm/cold-disk-v1":
					// Fail the disk check for a fresh start after the runtime was found absent.
					startChecks.Add(1)
					http.Error(w, "disk status unavailable", http.StatusServiceUnavailable)
				case "/vm/stop", "/network/cleanup-v2":
					stopped.Store(true)
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Errorf("unexpected helper operation: %s", r.URL.Path)
					http.NotFound(w, r)
				}
			})}
			go server.Serve(ln)
			defer server.Close()
			cfg := loadServiceTestConfig(t, nil)
			cfg.VMRunnerSocketPath, cfg.NetHelperSocketPath = ln.Addr().String(), ln.Addr().String()
			newApp := func() *App {
				a := &App{cfg: cfg, store: st, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
				a.provisioner, err = provision.New(cfg, a.log, st)
				if err != nil {
					t.Fatal(err)
				}
				return a
			}
			reopen := func() *App {
				if err := st.Close(); err != nil {
					t.Fatal(err)
				}
				st, err = store.Open(path)
				if err != nil {
					t.Fatal(err)
				}
				a := newApp()
				if err := a.admitNanosStartupRestores(ctx); err != nil {
					t.Fatal(err)
				}
				a.restoreInstances(ctx)
				return a
			}
			a := newApp()
			if err := a.admitNanosStartupRestores(ctx); err != nil {
				t.Fatal(err)
			}
			if scenario == "early-inspect" {
				available.Store(true)
				a.cfg.AdminUsers = []string{inst.CreatedByUser}
				if _, err := a.cmdInspect(ctx, model.Actor{UserLogin: inst.CreatedByUser}, []string{"inspect", inst.Name}, outputFormatText); err != nil {
					t.Fatal(err)
				}
				got, err := st.GetInstance(ctx, inst.Name)
				if err != nil || got.State != model.StateStopped {
					t.Fatalf("inspect: state=%s err=%v", got.State, err)
				}
				a.restoreInstances(ctx)
				if _, err := st.NanosRestoreApp(ctx, inst.ID); err != nil || startChecks.Load() != 1 {
					t.Fatalf("inspect prevented automatic restart: start checks=%d err=%v", startChecks.Load(), err)
				}
				return
			}
			a.restoreInstances(ctx)
			if _, err := st.NanosRestoreApp(ctx, inst.ID); err != nil {
				t.Fatalf("failed startup restore lost retry intent: %v", err)
			}
			available.Store(true)
			if scenario == "runtime-absent" {
				a.reconcileInstances(ctx)
				got, err := st.GetInstance(ctx, inst.Name)
				if err != nil || got.State != model.StateStopped || startChecks.Load() != 1 {
					t.Fatalf("first attempt: state=%s start checks=%d err=%v", got.State, startChecks.Load(), err)
				}
				a = reopen()
				if startChecks.Load() != 2 {
					t.Fatalf("startup lost restore intent: %d start checks, want 2", startChecks.Load())
				}
				a.reconcileInstances(ctx)
				if startChecks.Load() != 3 {
					t.Fatalf("reconciliation lost restore intent: %d start checks, want 3", startChecks.Load())
				}
				return
			}
			stop := scenario == "explicit-stop"
			if stop {
				actor := model.Actor{UserLogin: inst.CreatedByUser}
				result, err := a.cmdStop(ctx, actor, []string{"stop", inst.Name}, outputFormatText)
				// Managed releases can only be stopped by an admin.
				if err == nil || result.exitCode == 0 {
					t.Fatal("non-admin stopped a managed release")
				}
				a.cfg.AdminUsers = []string{inst.CreatedByUser}
				if _, err := a.cmdStop(ctx, actor, []string{"stop", inst.Name, "--save-state"}, outputFormatText); err == nil {
					t.Fatal("Nanos stop accepted --save-state")
				}
				if _, err := st.NanosRestoreApp(ctx, inst.ID); err != nil {
					t.Fatalf("a rejected stop canceled restore retry: %v", err)
				}
				if result, err := a.cmdStop(ctx, actor, []string{"stop", inst.Name}, outputFormatText); err != nil {
					t.Fatalf("stop: %v (%s)", err, result.stderr)
				}
				a = reopen()
			}
			a.reconcileInstances(ctx)
			got, err := st.GetInstance(ctx, inst.Name)
			want := model.StateReady
			if stop {
				want = model.StateStopped
			}
			if _, restoreErr := st.NanosRestoreApp(ctx, inst.ID); err != nil || !errors.Is(restoreErr, sql.ErrNoRows) || got.State != want || (!stop && got.FirecrackerPID != os.Getpid()) {
				t.Fatalf("restore state=%s pid=%d restoreErr=%v err=%v; want %s", got.State, got.FirecrackerPID, restoreErr, err, want)
			}
		})
	}
}
