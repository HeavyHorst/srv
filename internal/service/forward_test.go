package service

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	gssh "github.com/gliderlabs/ssh"
	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"
	"tailscale.com/client/local"
	"tailscale.com/client/tailscale/apitype"
	"tailscale.com/tailcfg"

	"srv/internal/coldstore"
	"srv/internal/config"
	"srv/internal/front"
	"srv/internal/host"
	"srv/internal/model"
	"srv/internal/provision"
	"srv/internal/storage"
	"srv/internal/transfer"
	"srv/internal/vmrunner"
)

func TestIncomingIndexVerification(t *testing.T) {
	for _, action := range []string{"index-check", "index-status", "index-confirmed", "index-refresh", "index-final"} {
		for _, live := range []bool{false, true} {
			for _, target := range []bool{false, true} {
				q := vmrunner.MigrationDiskRequest{Action: action, PreCopy: live, TargetIndex: target}
				b, err := json.Marshal(q)
				if err != nil {
					t.Fatal(err)
				}
				if incomingMigration([]string{"migration-disk", base64.RawURLEncoding.EncodeToString(b)}) != (live && target && action != "index-final") {
					t.Fatalf("%s: live=%t target=%t", action, live, target)
				}
			}
		}
	}
}

func TestForwardedCommandsPreserveUserIsolation(t *testing.T) {
	ctx := context.Background()
	st := newServiceTestStore(t)
	for _, name := range []string{"alice", "bob"} {
		inst := serviceTestInstance(name, model.StateStopped, time.Now().UTC())
		inst.CreatedByUser = name + "@example.com"
		if err := st.CreateInstance(ctx, inst); err != nil {
			t.Fatal(err)
		}
	}
	who := apitype.WhoIsResponse{Node: &tailcfg.Node{StableID: "front-node", Tags: []string{"tag:srv-front"}}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(who)
	}))
	defer server.Close()
	app := &App{
		cfg:   config.Config{TrustedFrontends: []string{"front-node"}, MigrationSources: []string{"source-node"}, AllowedUsers: []string{"alice@example.com"}},
		store: st, log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		localAPI: &local.Client{Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", server.Listener.Addr().String())
		}},
	}
	for _, tc := range []struct {
		name, node, user string
		command          []string
		wantError        string
	}{
		{name: "trusted tagged frontend", node: "front-node", user: "alice@example.com", command: []string{"--json", "list"}},
		{name: "spoofed frontend", node: "other-node", user: "alice@example.com", command: []string{"--json", "list"}, wantError: "trusted frontend"},
		{name: "migration peer cannot list", node: "source-node", user: "alice@example.com", command: []string{"--json", "list"}, wantError: "incoming migration"},
		{name: "migration peer cannot send", node: "source-node", user: "alice@example.com", command: []string{"migration-disk", base64.RawURLEncoding.EncodeToString([]byte(`{"action":"send-disk","name":"alice"}`))}, wantError: "incoming migration"},
		{name: "migration peer cannot start arbitrary VM", node: "source-node", user: "alice@example.com", command: []string{"start", "alice"}, wantError: "incoming migration"},
		{name: "migration peer needs import receipt", node: "source-node", user: "alice@example.com", command: []string{"start", "alice", "--migration-token", "wrong"}, wantError: "matching migration receipt"},
		{name: "backend allowlist still applies", node: "front-node", user: "bob@example.com", command: []string{"--json", "list"}, wantError: "not authorized"},
		{name: "admin not inherited", node: "front-node", user: "alice@example.com", command: []string{"--json", "status"}, wantError: "SRV_ADMIN_USERS"},
		{name: "nested forwarding", node: "front-node", user: "alice@example.com", command: []string{"forward", "anything", "list"}, wantError: "nested"},
		{name: "native receiver respects ownership", node: "front-node", user: "alice@example.com", command: []string{"migration-disk", base64.RawURLEncoding.EncodeToString([]byte(`{"action":"receive-disk","name":"bob"}`))}, wantError: "owner or an admin"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			who.Node.StableID = tailcfg.StableNodeID(tc.node)
			payload, _ := json.Marshal(model.Actor{UserLogin: tc.user, NodeName: "user-laptop"})
			args := append([]string{"forward", base64.RawURLEncoding.EncodeToString(payload)}, tc.command...)
			sess := newServiceTestSession(ctx, "", false, args)
			app.handleSession(sess)
			if tc.wantError != "" {
				if sess.exitCode == 0 || !strings.Contains(sess.stderr.String(), tc.wantError) || sess.stdout.Len() != 0 {
					t.Fatalf("exit=%d stdout=%s stderr=%s", sess.exitCode, sess.stdout.String(), sess.stderr.String())
				}
				return
			}
			var result struct {
				Instances []instanceSummaryJSON `json:"instances"`
			}
			if err := json.Unmarshal(sess.stdout.Bytes(), &result); err != nil || sess.exitCode != 0 {
				t.Fatalf("exit=%d stdout=%s stderr=%s decode=%v", sess.exitCode, sess.stdout.String(), sess.stderr.String(), err)
			}
			if len(result.Instances) != 1 || result.Instances[0].Name != "alice" {
				t.Fatalf("forwarded user saw other user's instances: %+v", result.Instances)
			}
		})
	}
	// A normal human connection cannot access privileged stream reception,
	// even when that user otherwise passes the backend allowlist.
	who.Node.Tags = nil
	who.UserProfile = &tailcfg.UserProfile{LoginName: "alice@example.com"}
	ownerSession := newServiceTestSession(ctx, "", false, []string{"wazuh", "enable", "alice"})
	app.handleSession(ownerSession)
	if ownerSession.exitCode == 0 || strings.TrimSpace(ownerSession.stderr.String()) != "not authorized: alice@example.com is not in SRV_ADMIN_USERS" {
		t.Fatalf("owner enabling Wazuh: exit=%d stderr=%s", ownerSession.exitCode, ownerSession.stderr.String())
	}
	inst, err := st.GetInstance(ctx, "alice")
	if err != nil {
		t.Fatal(err)
	}
	if enabled, err := st.WazuhOptIn(ctx, inst.ID); err != nil || enabled {
		t.Fatalf("denied enable changed opt-in: enabled=%v err=%v", enabled, err)
	}
	sess := newServiceTestSession(ctx, "", false, []string{"migration-disk", "import"})
	app.handleSession(sess)
	if sess.exitCode == 0 || !strings.Contains(sess.stderr.String(), "authenticated trusted frontend") {
		t.Fatalf("direct native command accepted: exit=%d stderr=%s", sess.exitCode, &sess.stderr)
	}
}

func TestMigrationStreamTicketIsSingleUse(t *testing.T) {
	app := &App{}
	ticket := migrationTicket{peer: make(chan gssh.Session), done: make(chan struct{})}
	var key [32]byte
	copy(key[:], uuid.NewString())
	app.migrationTickets.Store(key, ticket)
	attempt := func(key string) int {
		sess := newServiceTestSession(t.Context(), key+"payload", false, []string{"migration-stream"})
		app.handleSession(sess)
		return sess.exitCode
	}
	if attempt(strings.Repeat("x", 32)) == 0 {
		t.Fatal("accepted unknown ticket")
	}
	done := make(chan int, 1)
	go func() { done <- attempt(string(key[:])) }()
	peer := <-ticket.peer
	if attempt(string(key[:])) == 0 {
		t.Fatal("reused live ticket")
	}
	data, err := io.ReadAll(peer)
	close(ticket.done)
	if code := <-done; err != nil || code != 0 || string(data) != "payload" {
		t.Fatalf("direct stream: %d %q %v", code, data, err)
	}
}

// Exercise the real frontend protocol against two SSH backends, SQLite stores,
// and native disk/metadata streams. Tailnet identity and the privileged runner
// are substituted; no hypervisor is needed to migrate an already stopped VM.
func TestColdAndPreCopyMigrationOverSSH(t *testing.T) {
	createSubvolume, requireBtrfs, inspect := storage.CreateSubvolume, storage.RequireBtrfs, storage.InspectSubvolume
	acquirePayload := storage.AcquirePayload
	t.Cleanup(func() {
		storage.CreateSubvolume, storage.RequireBtrfs, storage.InspectSubvolume = createSubvolume, requireBtrfs, inspect
		storage.AcquirePayload = acquirePayload
	})
	// Substitute the root-provisioned host lock with cancellable in-process
	// serialization; this protocol test must not require a privileged install.
	payloadGate := make(chan struct{}, 1)
	storage.AcquirePayload = func(ctx context.Context, _ string) (context.Context, func(), error) {
		select {
		case payloadGate <- struct{}{}:
			return ctx, func() { <-payloadGate }, nil
		case <-ctx.Done():
			return ctx, nil, ctx.Err()
		}
	}
	storage.RequireBtrfs = storage.ValidatePath
	storage.CreateSubvolume = func(_ context.Context, path string) error {
		return os.Mkdir(path, 0o770)
	}
	storage.InspectSubvolume = func(_ context.Context, path string) (storage.SubvolumeIdentity, error) {
		_, err := os.Stat(path)
		return storage.SubvolumeIdentity{UUID: uuid.NewSHA1(uuid.NameSpaceURL, []byte(path)).String(), ID: "256"}, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	var direct atomic.Bool
	var refuseCutover atomic.Bool
	var reserved sync.Map
	var budget [2]atomic.Pointer[transfer.Scheduler]
	var network [2][4]atomic.Int64
	who := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("addr") == "remote" {
			_ = json.NewEncoder(w).Encode(apitype.WhoIsResponse{Node: &tailcfg.Node{StableID: "laptop"}, UserProfile: &tailcfg.UserProfile{LoginName: "alice@example.com"}})
			return
		}
		if direct.Load() {
			_ = json.NewEncoder(w).Encode(apitype.WhoIsResponse{Node: &tailcfg.Node{StableID: "source-node", Tags: []string{"tag:srv"}}})
			return
		}
		_ = json.NewEncoder(w).Encode(apitype.WhoIsResponse{Node: &tailcfg.Node{StableID: "front-node", Tags: []string{"tag:srv-front"}}})
	}))
	defer who.Close()
	localAPI := &local.Client{Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", who.Listener.Addr().String())
	}}
	// Exercise real delete orchestration against disposable helper endpoints.
	helperDir, err := os.MkdirTemp("", "srv-migration-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(helperDir) })
	var apps []*App
	var sourceDisks, receivedDisks, bindings sync.Map
	var halted atomic.Bool
	var slowReceiver atomic.Bool
	var interruptCleanup atomic.Bool
	var legacyRunner atomic.Value
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/vm/start-result":
			if halted.Load() {
				_ = json.NewEncoder(w).Encode(vmrunner.StartResponse{Outcome: vmrunner.StartAbsent})
				return
			}
			_ = json.NewEncoder(w).Encode(vmrunner.StartResponse{Outcome: vmrunner.StartRunning, PID: os.Getpid()})
		case "/vm/stop":
			halted.Store(true)
			_, _ = io.WriteString(w, "{}")
		case "/vm/cleanup-proof-v2", "/network/cleanup-v2", "/network/finalize-v1":
			_, _ = io.WriteString(w, "{}")
		case "/vm/cold-disk-v1":
			var q vmrunner.ColdRequest
			if err := json.NewDecoder(r.Body).Decode(&q); err != nil || q.Name == "" || q.InstanceID == "" || (q.Action != "status" && q.Action != "delete") {
				t.Errorf("unexpected cold disk request: %+v (%v)", q, err)
				http.Error(w, "unexpected cold disk request", http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(vmrunner.ColdStatus{Phase: "hot", Remote: false, JournalPresent: false})
		case "/vm/migration-disk-v1":
			var q vmrunner.MigrationDiskRequest
			if err := json.Unmarshal([]byte(r.Header.Get("X-Srv-Migration")), &q); err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			runner := filepath.Base(r.Context().Value(http.LocalAddrContextKey).(net.Addr).String())
			result := vmrunner.MigrationDiskResult{SerializedPayload: true, DirectBtrfs: true, PreCopy: true, Generations: true, BoundReceipts: legacyRunner.Load() != runner, CutoverAdmission: true}
			binding := [2]string{q.ReceiverPeer, strings.ToLower(q.ReceiverLogin)}
			if q.Action == "receive-disk" || q.Action == "drop-precopy" || q.Action == "publish" || q.Action == "discard" {
				token := q.Token
				if q.Action == "receive-disk" {
					token = q.Previous
				}
				prior, exists := bindings.Load(token)
				if binding[0] == "" || binding[1] == "" || token != "" && (!exists || prior != binding) {
					http.Error(w, "receiver binding mismatch", 409)
					return
				}
			}
			switch q.Action {
			case "check":
			case "reserve-cutover", "reserve-source":
				if refuseCutover.Swap(false) {
					http.Error(w, "target busy", http.StatusConflict)
					return
				}
				key := [2]string{q.Token, runner}
				reserved.Store(key, q.Action)
				defer reserved.Delete(key)
				io.WriteString(w, "ready\n")
				w.(http.Flusher).Flush()
				<-r.Context().Done()
				return
			case "cleanup":
				if interruptCleanup.Swap(false) {
					http.Error(w, "interrupted cleanup", 409)
					return
				}
				sourceDisks.Delete(q.Token)
			case "drop-precopy", "discard":
				bindings.Delete(q.Token)
				receivedDisks.Delete(q.Token)
			case "prepare":
				if action, _ := reserved.Load([2]string{q.Token, runner}); !q.PreCopy && action != "reserve-source" {
					t.Error("missing source reservation during final prepare")
				}
				for _, a := range apps {
					inst, err := a.store.GetInstance(r.Context(), q.Name)
					if err == nil && inst.ID == q.InstanceID {
						data, err := os.ReadFile(inst.RootFSPath)
						if err != nil {
							http.Error(w, err.Error(), 409)
							return
						}
						sourceDisks.Store(q.Token, data)
						result.Transfer.Disk = coldstore.Object{ID: q.Token, UUID: q.Token, Size: int64(len(data)), SHA256: strings.Repeat("a", 64)}
					}
				}
			case "base-present":
				result.BasePresent = true
			case "send-disk":
				data, _ := sourceDisks.Load(q.Token)
				_, _ = w.Write(data.([]byte))
				return
			case "receive-disk":
				if !q.PreCopy {
					for _, app := range apps {
						checkCutoverReserved(t, app)
					}
				}
				if prior, _ := bindings.LoadOrStore(q.Token, binding); prior != binding {
					http.Error(w, "different receiver on retry", 409)
					return
				}
				data, err := io.ReadAll(r.Body)
				if err != nil {
					http.Error(w, err.Error(), 409)
					return
				}
				if slowReceiver.Load() {
					time.Sleep(100 * time.Millisecond)
				}
				receivedDisks.Store(q.Token, data)
			case "publish":
				if action, _ := reserved.Load([2]string{q.Token, runner}); action != "reserve-cutover" {
					t.Error("cutover reservation lost before metadata publication")
				}
				for _, a := range apps {
					inst, err := a.store.GetInstance(r.Context(), q.Name)
					if err == nil && inst.ID == q.InstanceID {
						if err := os.MkdirAll(filepath.Dir(inst.RootFSPath), 0700); err != nil {
							t.Error(err)
						}
						data, _ := receivedDisks.Load(q.Token)
						if err := os.WriteFile(inst.RootFSPath, data.([]byte), 0600); err != nil {
							t.Error(err)
						}
					}
				}
			default:
				t.Errorf("unexpected migration action: %s", q.Action)
				http.Error(w, "unexpected action", 400)
				return
			}
			_ = json.NewEncoder(w).Encode(result)
		default:
			t.Errorf("unexpected helper operation: %s", r.URL.Path)
			http.Error(w, "unexpected operation", 400)
		}
	})
	var hosts []front.Host
	for _, name := range []string{"a", "b"} {
		helperSocket := filepath.Join(helperDir, name)
		helperListener, err := net.Listen("unix", helperSocket)
		if err != nil {
			t.Fatal(err)
		}
		helper := &http.Server{Handler: handler}
		helperDone := make(chan struct{})
		go func() { defer close(helperDone); _ = helper.Serve(helperListener) }()
		t.Cleanup(func() { _ = helper.Close(); <-helperDone })
		cfg := loadServiceTestConfig(t, nil)
		cfg.VMRunnerSocketPath, cfg.NetHelperSocketPath, cfg.OutboundInterface = helperSocket, helperSocket, "fixture0"
		cfg.Hostname = name
		cfg.TrustedFrontends = []string{"front-node"}
		if name == "b" {
			cfg.MigrationSources = []string{"source-node"}
		}
		cfg.MigrationHostsFile = filepath.Join(cfg.DataDirAbs(), "migration-hosts.json")
		cfg.AdminUsers = []string{"ops@example.com"}
		if name == "a" {
			cfg.AdminUsers = append(cfg.AdminUsers, "local-admin@example.com")
		}
		cfg.BaseKernelPath = filepath.Join(cfg.DataDirAbs(), "kernel")
		cfg.BaseRootFSPath = filepath.Join(cfg.DataDirAbs(), "base.img")
		cfg.BaseInitrdPath = ""
		if err := os.MkdirAll(cfg.InstancesDir(), 0700); err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{cfg.BaseKernelPath, cfg.BaseRootFSPath} {
			if err := os.WriteFile(path, []byte("fixture"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		st := newServiceTestStore(t)
		logger := slog.New(slog.NewTextHandler(io.Discard, nil))
		p, err := provision.New(cfg, logger, st)
		if err != nil {
			t.Fatal(err)
		}
		app := &App{cfg: cfg, store: st, provisioner: p, log: logger, localAPI: localAPI}
		index := len(apps)
		app.transfers = transfer.Budget{Acquire: func(ctx context.Context, q transfer.Request) (time.Time, error) {
			if s := budget[index].Load(); s != nil {
				w := transfer.Writer(s.Budget.Context(ctx, q.Job), io.Discard, q.Direction, q.Pool)
				if _, err := w.Write(make([]byte, q.Bytes)); err != nil {
					return time.Time{}, err
				}
			}
			network[index][q.Direction].Add(int64(q.Bytes))
			return time.Now(), nil
		}}
		app.migrationDial = (&net.Dialer{}).DialContext
		app.backendID = "fixture-" + name
		p.SetCleanup(app.backendID, app.closeInstanceGateways)
		apps = append(apps, app)
		signer, err := ensureHostSigner(cfg.HostKeyPath())
		if err != nil {
			t.Fatal(err)
		}
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		if name == "a" {
			// Only the first direct dial reaches the wrong SSH server. Both
			// frontend control connections still reach the correct hosts.
			var first sync.Once
			app.migrationDial = func(ctx context.Context, network, addr string) (net.Conn, error) {
				first.Do(func() { addr = listener.Addr().String() })
				return (&net.Dialer{}).DialContext(ctx, network, addr)
			}
		}
		server := &gssh.Server{HostSigners: []gssh.Signer{signer}, Handler: app.handleSession}
		done := make(chan error, 1)
		go func() { done <- server.Serve(listener) }()
		t.Cleanup(func() { _ = server.Close(); _ = listener.Close(); <-done })
		hosts = append(hosts, front.Host{Name: name, Address: listener.Addr().String(), HostKey: string(ssh.MarshalAuthorizedKey(signer.PublicKey()))})
	}
	source := serviceTestInstance("demo", model.StateStopped, time.Now().UTC())
	source.ID = uuid.NewString()
	source.CreatedByUser = "alice@example.com"
	source.RootFSPath = filepath.Join(apps[0].cfg.InstancesDir(), source.Name, "disk", "rootfs.img")
	source.SerialLogPath = filepath.Join(filepath.Dir(filepath.Dir(source.RootFSPath)), "serial.log")
	source.LogPath = filepath.Join(filepath.Dir(filepath.Dir(source.RootFSPath)), "firecracker.log")
	payload := bytes.Repeat([]byte("native-rootfs\x00\xff"), 4096)
	source.RootFSSizeBytes = int64(len(payload))
	if err := os.MkdirAll(filepath.Dir(source.RootFSPath), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(source.RootFSPath, payload, 0600); err != nil {
		t.Fatal(err)
	}
	if err := apps[0].store.CreateInstance(ctx, source); err != nil {
		t.Fatal(err)
	}
	volumes := map[string][]byte{
		"db/data.img":      bytes.Repeat([]byte{1}, 1024),
		"db/attached":      nil,
		"db/backup.img":    bytes.Repeat([]byte{2}, 1024),
		"archive/data.img": bytes.Repeat([]byte{3}, 512),
	}
	for file, data := range volumes {
		path := filepath.Join(apps[0].cfg.InstancesDir(), source.Name, "volumes", file)
		if err := os.MkdirAll(filepath.Dir(path), 0770); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0660); err != nil {
			t.Fatal(err)
		}
	}
	checkVolumes := func(host int) {
		t.Helper()
		root := filepath.Join(apps[host].cfg.InstancesDir(), source.Name, "volumes")
		for file, data := range volumes {
			if got, err := os.ReadFile(filepath.Join(root, file)); err != nil || !bytes.Equal(data, got) {
				t.Fatalf("host %d: %s mismatch: %v", host, file, err)
			}
		}
		if _, err := os.Stat(filepath.Join(root, "archive", "attached")); !os.IsNotExist(err) {
			t.Fatalf("archive must remain detached: %v", err)
		}
	}
	router := front.Router{Hosts: hosts, Transport: front.SSHTransport{Dial: (&net.Dialer{}).DialContext}}
	actor := model.Actor{UserLogin: source.CreatedByUser}
	var out, stderr bytes.Buffer
	if err := router.Run(ctx, actor, []string{"node", "list"}, nil, &out, &stderr); err == nil || !strings.Contains(stderr.String(), "SRV_ADMIN_USERS") {
		t.Fatalf("node stats bypassed backend authorization: %v %s", err, &stderr)
	}
	out.Reset()
	stderr.Reset()
	if err := router.Run(ctx, model.Actor{UserLogin: "ops@example.com"}, []string{"--json", "node", "list"}, nil, &out, &stderr); err != nil {
		t.Fatalf("node stats: %v %s", err, &stderr)
	}
	var nodes struct {
		Hosts []struct {
			Host string               `json:"host"`
			Data host.CapacitySummary `json:"data"`
		} `json:"hosts"`
	}
	if err := json.Unmarshal(out.Bytes(), &nodes); err != nil || len(nodes.Hosts) != 2 || nodes.Hosts[0].Host != "a" || nodes.Hosts[0].Data.Instances.Total != 1 || nodes.Hosts[1].Data.Instances.Total != 0 || len(nodes.Hosts[0].Data.Capacity) != 3 {
		t.Fatalf("wrong per-host stats: %s %v", &out, err)
	}
	out.Reset()
	stderr.Reset()
	if err := router.Run(ctx, actor, []string{"migrate", "a/demo", "--to", "b"}, nil, &out, &stderr); err == nil || !strings.Contains(err.Error(), "source not prepared") || !strings.Contains(stderr.String(), "host key pin mismatch") {
		t.Fatalf("expected pinned direct route failure: %v %s", err, &stderr)
	}
	refuseCutover.Store(true)
	if err := router.Run(ctx, actor, []string{"migrate", "a/demo", "--to", "b", "--cold"}, nil, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "cutover admission failed (source not prepared)") {
		t.Fatalf("expected admission failure before fencing: %v", err)
	}
	if _, err := apps[0].store.GetMigration(ctx, source.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("failed preflight created a migration fence: %v", err)
	}
	var cleanupID string
	t.Run("persistent live generations", func(t *testing.T) {
		live := source
		live.Kind, live.State, live.StartRequestID, live.StartBootID, live.FirecrackerPID = model.KindVM, model.StateReady, uuid.NewString(), uuid.NewString(), os.Getpid()
		if err := apps[0].store.UpdateInstance(ctx, live); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := apps[0].store.UpdateInstance(ctx, source); err != nil {
				t.Error(err)
			}
		}()
		run := func(args ...string) string {
			t.Helper()
			var stdout, progress bytes.Buffer
			r := front.Router{Hosts: hosts, Transport: router.Transport}
			if err := r.Run(ctx, actor, append([]string{"migrate"}, args...), nil, &stdout, &progress); err != nil {
				t.Fatalf("%v: %v %s", args, err, &progress)
			}
			return stdout.String()
		}
		for _, host := range []string{"a", "b"} {
			legacyRunner.Store(host)
			err := router.Run(ctx, actor, []string{"migrate", "a/demo", "--to", "b", "--cold"}, nil, io.Discard, io.Discard)
			legacyRunner.Store("")
			if err == nil || !strings.Contains(err.Error(), "host "+host+" native migration unavailable (source not prepared)") || !strings.Contains(err.Error(), "authenticated disk receipts") {
				t.Fatalf("expected legacy runner refusal on %s: %v", host, err)
			}
			if _, err := apps[0].store.GetMigration(ctx, live.ID); !errors.Is(err, sql.ErrNoRows) || halted.Load() {
				t.Fatalf("legacy runner on %s fenced or stopped the source: %v", host, err)
			}
		}
		localAdmin := model.Actor{UserLogin: "local-admin@example.com"}
		if err := router.Run(ctx, localAdmin, []string{"migrate", "a/demo", "--to", "b", "--prepare"}, nil, &out, &stderr); err == nil || !strings.Contains(err.Error(), "artifact owner") || halted.Load() {
			t.Fatalf("target did not reject foreign owner before preparation: %v %s", err, &stderr)
		}
		// No per-job cap. Make each host the only bottleneck in turn.
		for i, d := range []transfer.Direction{transfer.Send, transfer.Receive} {
			var limits transfer.Limits
			limits.Rates[d] = int64(len(payload)) * 2
			s, err := transfer.New(limits, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			budget[i].Store(s)
			beforeSend, beforeReceive := network[0][transfer.Send].Load(), network[1][transfer.Receive].Load()
			start := time.Now()
			if i == 0 {
				run("a/demo", "--to", "b", "--prepare")
			} else {
				run("sync", "a/demo")
			}
			budget[i].Store(nil)
			if sent, received := network[0][transfer.Send].Load()-beforeSend, network[1][transfer.Receive].Load()-beforeReceive; sent != int64(len(payload)) || received != sent || time.Since(start) < 400*time.Millisecond {
				t.Fatalf("SSH direction %d payload %d bytes, sent %d, received %d in %s", d, len(payload), sent, received, time.Since(start))
			}
		}
		status := newServiceTestSession(ctx, "", false, []string{"migrate", "status", "demo"})
		apps[0].handleSession(status)
		if status.exitCode != 0 || apps[0].migrations != nil || !strings.Contains(status.stdout.String(), "token=") {
			t.Fatal("cannot discover job without source router", &status.stdout, &status.stderr)
		}
		_, suffix, _ := strings.Cut(status.stdout.String(), "token=")
		id, _, _ := strings.Cut(suffix, " ")
		if _, err := apps[0].cmdMigration(ctx, localAdmin, []string{"migration", "cancel-precopy", "demo", id}, ""); err != nil {
			t.Fatal(err)
		}
		run("abort", "a/demo", "--job-id", id)
		direct.Store(true)
		defer direct.Store(false)
		data, err := json.Marshal(hosts[1:])
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(apps[0].cfg.MigrationHostsFile, data, 0600); err != nil {
			t.Fatal(err)
		}
		start := func() (*front.Router, func()) {
			stop, err := apps[0].startMigrations(ctx, hosts[0].HostKey)
			if err != nil {
				t.Fatal(err)
			}
			return apps[0].migrations, stop
		}
		_, stop := start()
		sess := newServiceTestSession(ctx, "", false, []string{"migrate", "demo", "--to", "b", "--prepare", "--sync-interval", "1s", "--max-downtime", "1h"})
		apps[0].handleSession(sess)
		stop()
		if sess.exitCode != 0 || !strings.Contains(sess.stdout.String(), "generation=1") {
			t.Fatal(sess.exitCode, &sess.stderr, &sess.stdout)
		}
		// The journal becomes ready before the scheduler releases the round
		// lock. Join the worker before aborting from a fresh coordinator.
		func() {
			_, stop := start()
			defer stop()
			deadline := time.Now().Add(10 * time.Second)
			for {
				job, err := apps[0].store.PreCopy(ctx, source.ID)
				if err != nil || time.Now().After(deadline) || halted.Load() {
					t.Fatal(job, err, "expected periodic sync without cutover")
				}
				if job.Generation >= 2 && job.Phase() == model.PreCopyReady {
					return
				}
				time.Sleep(50 * time.Millisecond)
			}
		}()
		r, stop := start()
		defer stop()
		if err := r.Run(ctx, actor, []string{"migrate", "abort", "a/demo"}, nil, &out, &stderr); err != nil {
			t.Fatal(err)
		}
		// Small buffered writes cannot price a full volume, even with a generous budget.
		archive := filepath.Join(apps[0].cfg.InstancesDir(), source.Name, "volumes/archive/data.img")
		if err := os.Truncate(archive, 2<<20); err != nil {
			t.Fatal(err)
		}
		slowReceiver.Store(true)
		err = r.Run(ctx, actor, []string{"migrate", "demo", "--to", "b", "--max-downtime", "1h"}, nil, &out, &stderr)
		slowReceiver.Store(false)
		if err == nil || !strings.Contains(err.Error(), "no usable downtime estimate") || halted.Load() {
			t.Fatal("buffered sample allowed shutdown", err, &stderr)
		}
		if job, err := apps[0].store.PreCopy(ctx, source.ID); err != nil || job.Estimate != 0 || job.RemainingBytes != (2<<20)+2048 ||
			job.Sample.Acknowledged < 100*time.Millisecond || job.Sample.Elapsed < job.Sample.Acknowledged {
			t.Fatal(job, err)
		}
		if err := r.Run(ctx, actor, []string{"migrate", "abort", "demo"}, nil, &out, &stderr); err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(archive, 512); err != nil {
			t.Fatal(err)
		}
		err = r.Run(ctx, actor, []string{"migrate", "a/demo", "--to", "b", "--max-downtime", "1ns"}, nil, &out, &stderr)
		if err == nil || !strings.Contains(err.Error(), "budget not met") || halted.Load() {
			t.Fatal(err, &stderr)
		}
		refused, err := apps[0].store.PreCopy(ctx, source.ID)
		if err != nil || refused.Generation != 6 || refused.Estimate <= 0 || refused.RemainingBytes != 2560 || refused.Sample.Bytes <= 0 {
			t.Fatal(refused, err)
		}
		for _, args := range [][]string{{"migrate", "abort", "demo"}, {"migrate", "demo", "--to", "b", "--prepare", "--sync-interval", "1h", "--max-downtime", "1ns"}} {
			if err := r.Run(ctx, actor, args, nil, &out, &stderr); err != nil {
				t.Fatal(err, &stderr)
			}
		}
		before, err := apps[0].store.PreCopy(ctx, source.ID)
		if err != nil || before.Interval != time.Hour {
			t.Fatal(before, err)
		}
		direct.Store(false)
		for _, op := range []string{"commit", "abort", "sync"} {
			err := router.Run(ctx, actor, []string{"migrate", op, "a/demo"}, nil, &out, &stderr)
			if err == nil || !strings.Contains(err.Error(), "original coordinator") {
				t.Fatalf("foreign coordinator %s: %v", op, err)
			}
			if after, err := apps[0].store.PreCopy(ctx, source.ID); err != nil || after != before {
				t.Fatal("foreign coordinator changed journal or timer", after, err)
			}
			if _, ok := receivedDisks.Load(before.Confirmed); !ok {
				t.Fatal("foreign coordinator dropped confirmed disk")
			}
		}
		direct.Store(true)
		if err := r.Run(ctx, actor, []string{"migrate", "commit", "demo"}, nil, &out, &stderr); err == nil || !strings.Contains(err.Error(), "budget not met") || halted.Load() {
			t.Fatal(err, &stderr)
		}
		if err := r.Run(ctx, actor, []string{"migrate", "sync", "demo"}, nil, &out, &stderr); err != nil {
			t.Fatal(err, &stderr)
		}
		if j, err := apps[0].store.PreCopy(ctx, source.ID); err != nil || j.Interval != 0 || j.Generation != 7 || j.Budget != time.Nanosecond || halted.Load() {
			t.Fatal("manual sync after refused commit", j, err)
		}
		if err := r.Run(ctx, actor, []string{"migrate", "abort", "demo"}, nil, &out, &stderr); err != nil {
			t.Fatal(err)
		}
		direct.Store(false)
		run("a/demo", "--to", "b", "--prepare")
		first, err := apps[0].store.PreCopy(ctx, source.ID)
		if err != nil || first.Generation != 1 || first.HostKey != hosts[1].HostKey {
			t.Fatal(first, err)
		}
		for _, host := range []string{"a", "b"} {
			legacyRunner.Store(host)
			for _, op := range []string{"sync", "commit"} {
				err := router.Run(ctx, actor, []string{"migrate", op, "a/demo"}, nil, io.Discard, io.Discard)
				if err == nil || !strings.Contains(err.Error(), "authenticated disk receipts") || halted.Load() {
					t.Fatalf("%s after downgrade on %s: %v", op, host, err)
				}
				if job, err := apps[0].store.PreCopy(ctx, source.ID); err != nil || job != first {
					t.Fatal("downgrade changed confirmed job", job, err)
				}
				if _, ok := receivedDisks.Load(first.Confirmed); !ok {
					t.Fatal("downgrade removed confirmed parent")
				}
			}
			legacyRunner.Store("")
		}
		if _, err := apps[0].cmdRestart(ctx, actor, []string{"restart", "demo"}, outputFormatJSON); err == nil || !strings.Contains(err.Error(), "active pre-copy") || halted.Load() {
			t.Fatal("restart touched live source", err)
		}
		run("sync", "a/demo")
		if got := run("status", "a/demo"); !strings.Contains(got, "generation=2") {
			t.Fatal(got)
		}
		second, err := apps[0].store.PreCopy(ctx, source.ID)
		if err != nil || second.Confirmed == first.Confirmed || second.Retired != "" {
			t.Fatal(second, err)
		}
		for _, disks := range []*sync.Map{&sourceDisks, &receivedDisks} {
			if _, ok := disks.Load(first.Confirmed); ok {
				t.Fatal("old parent retained")
			}
			if _, ok := disks.Load(second.Confirmed); !ok {
				t.Fatal("new parent missing")
			}
		}
		offline := front.Router{Hosts: hosts[:1], Transport: router.Transport}
		if err := offline.Run(ctx, actor, []string{"migrate", "abort", "a/demo"}, nil, &out, &stderr); err == nil || !strings.Contains(err.Error(), "cleanup pending") {
			t.Fatal(err)
		}
		if err := apps[0].store.CheckPreCopyFence(ctx, source.ID); err != nil {
			t.Fatal("unavailable target blocked source", err)
		}
		if _, ok := sourceDisks.Load(second.Confirmed); ok {
			t.Fatal("source not cleaned")
		}
		if _, ok := receivedDisks.Load(second.Confirmed); !ok {
			t.Fatal("unexpected remote cleanup")
		}
		cleanupID = second.ID
		if status := run("status", "a/demo"); !strings.Contains(status, "migrate abort a/demo --job-id "+cleanupID) {
			t.Fatal("cleanup ID lost after abort", status)
		}
		run("a/demo", "--to", "b", "--prepare")
		replanned, err := apps[0].store.PreCopy(ctx, source.ID)
		if err != nil || replanned.ID == cleanupID || replanned.Generation != 1 {
			t.Fatal("pending cleanup blocked a new job", replanned, err)
		}
		if status := run("status", "a/demo"); !strings.Contains(status, "token="+replanned.ID) || !strings.Contains(status, "--job-id "+cleanupID) {
			t.Fatal("missing active or retired job", status)
		}
		var other bytes.Buffer
		if err := router.Run(ctx, model.Actor{UserLogin: "bob@example.com"}, []string{"migrate", "status", "a/demo"}, nil, &other, &stderr); err == nil || other.Len() != 0 {
			t.Fatal("another user saw the journals", err, &other)
		}
		run("abort", "a/demo")
		if _, err := apps[0].store.GetMigration(ctx, source.ID); !errors.Is(err, sql.ErrNoRows) {
			t.Fatal("live phase stopped source", err)
		}
	})
	out.Reset()
	stderr.Reset()
	interruptCleanup.Store(true)
	if err := router.Run(ctx, actor, []string{"migrate", "a/demo", "--to", "b"}, nil, &out, &stderr); err != nil {
		t.Fatalf("migration: %v\nstdout=%s\nstderr=%s", err, &out, &stderr)
	}
	dest, err := apps[1].store.GetInstance(ctx, "demo")
	if err != nil || dest.State != model.StateStopped || dest.CreatedByUser != source.CreatedByUser {
		t.Fatalf("destination: %+v %v", dest, err)
	}
	got, err := os.ReadFile(dest.RootFSPath)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("destination payload mismatch: %v", err)
	}
	checkVolumes(1)
	migration, err := apps[0].store.GetMigration(ctx, source.ID)
	if err != nil || migration.Phase != "completed" || migration.Target != "b" {
		t.Fatalf("source migration: %+v %v", migration, err)
	}
	if _, ok := sourceDisks.Load(migration.Token); !ok || !strings.Contains(stderr.String(), "source transfer snapshot needs cleanup") {
		t.Fatal("expected interrupted source cleanup", &stderr)
	}
	out.Reset()
	stderr.Reset()
	if err := router.Run(ctx, actor, []string{"start", "a/demo"}, nil, &out, &stderr); err == nil || !strings.Contains(stderr.String(), "fenced") {
		t.Fatalf("source restarted: %v %s", err, &stderr)
	}
	out.Reset()
	stderr.Reset()
	if err := router.Run(ctx, actor, []string{"--json", "inspect", "demo"}, nil, &out, &stderr); err != nil {
		t.Fatalf("short name must resolve to destination: %v %s", err, &stderr)
	}
	var inspected inspectResponseJSON
	if err := json.Unmarshal(out.Bytes(), &inspected); err != nil || inspected.Instance.RootFSPath != dest.RootFSPath {
		t.Fatalf("wrong short-name destination: %s %v", &out, err)
	}
	out.Reset()
	stderr.Reset()
	if err := router.Run(ctx, actor, []string{"delete", "a/demo"}, nil, &out, &stderr); err != nil {
		t.Fatalf("delete completed source: %v %s", err, &stderr)
	}
	deleted, err := apps[0].store.GetInstance(ctx, source.Name)
	if err != nil || deleted.State != model.StateDeleted {
		t.Fatalf("expected deleted source tombstone: %+v %v", deleted, err)
	}
	// A return import must not depend on a local rootfs template.
	if err := os.Remove(apps[0].cfg.BaseRootFSPath); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	stderr.Reset()
	if err := router.Run(ctx, actor, []string{"migrate", "b/demo", "--to", "a"}, nil, &out, &stderr); err != nil {
		t.Fatalf("return migration: %v %s", err, &stderr)
	}
	returned, err := apps[0].store.GetInstance(ctx, source.Name)
	if _, ok := sourceDisks.Load(migration.Token); ok {
		t.Fatal("reusing the name orphaned the original source snapshot")
	}
	checkVolumes(0)
	if err != nil || returned.State != model.StateStopped || returned.CreatedByUser != source.CreatedByUser {
		t.Fatalf("returned instance: %+v %v", returned, err)
	}
	if dest.BackupSeries() != source.ID || returned.BackupSeries() != source.ID || dest.ID == source.ID || returned.ID == dest.ID || returned.ID == source.ID {
		t.Fatalf("backup series or local incarnation changed incorrectly: %s -> %s/%s -> %s/%s", source.ID, dest.ID, dest.BackupSeries(), returned.ID, returned.BackupSeries())
	}
	got, err = os.ReadFile(returned.RootFSPath)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("return payload mismatch: %v", err)
	}
	if _, err := apps[0].store.GetMigration(ctx, returned.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("obsolete source fence survived return: %v", err)
	}
	reverse, err := apps[1].store.GetMigration(ctx, dest.ID)
	if err != nil || reverse.Phase != "completed" || reverse.Token == migration.Token {
		t.Fatalf("return source journal: %+v %v", reverse, err)
	}
	receipt, err := apps[0].store.GetImportReceipt(ctx, returned.ID)
	if err != nil || receipt.Phase != "imported" || receipt.Token != reverse.Token || receipt.SourceInstanceID != dest.ID {
		t.Fatalf("return receipt: %+v %v", receipt, err)
	}
	out.Reset()
	stderr.Reset()
	if err := router.Run(ctx, actor, []string{"--json", "inspect", "demo"}, nil, &out, &stderr); err != nil {
		t.Fatalf("return short-name lookup: %v %s", err, &stderr)
	}
	if err := json.Unmarshal(out.Bytes(), &inspected); err != nil || inspected.Instance.RootFSPath != returned.RootFSPath || inspected.Instance.MigrationPhase != "" {
		t.Fatalf("wrong return short-name destination: %s %v", &out, err)
	}
	t.Run("commit after return", func(t *testing.T) {
		if err := router.Run(ctx, actor, []string{"delete", "b/demo"}, nil, &out, &stderr); err != nil {
			t.Fatal(err, &stderr)
		}
		old, err := apps[0].store.PreCopyByID(ctx, cleanupID)
		if err != nil || !old.Aborting || source.ID == returned.ID {
			t.Fatal(old, err)
		}
		retry := []string{"migrate", "abort", "a/demo", "--job-id", cleanupID}
		if err := router.Run(ctx, model.Actor{UserLogin: "bob@example.com"}, retry, nil, &out, &stderr); err == nil {
			t.Fatal("other user cleaned up old job")
		}
		if err := router.Run(ctx, actor, retry, nil, &out, &stderr); err != nil {
			t.Fatal(err, &stderr)
		}
		if _, ok := receivedDisks.Load(old.Confirmed); ok {
			t.Fatal("cleanup retry missed destination")
		}
		if current, err := apps[0].store.GetInstance(ctx, "demo"); err != nil || current.ID != returned.ID || current.State != model.StateStopped {
			t.Fatal("replacement changed", current, err)
		}
		halted.Store(false)
		returned.State, returned.StartRequestID, returned.StartBootID, returned.FirecrackerPID = model.StateReady, uuid.NewString(), uuid.NewString(), os.Getpid()
		if err := apps[0].store.UpdateInstance(ctx, returned); err != nil {
			t.Fatal(err)
		}
		direct.Store(true)
		transport := &migrationStartRecorder{Transport: migrationTransport{apps[0]}, beforeStart: func() {
			checkCutoverReserved(t, apps[0])
			checkCutoverReserved(t, apps[1])
		}}
		r := front.Router{LocalHost: "a", Hosts: hosts, Transport: transport}
		for _, args := range [][]string{{"migrate", "demo", "--to", "b", "--prepare", "--max-downtime", "1h"}, {"migrate", "sync", "demo"}} {
			stderr.Reset()
			if err := r.Run(ctx, actor, args, nil, &out, &stderr); err != nil {
				t.Fatalf("%v: %v %s", args, err, &stderr)
			}
		}
		stderr.Reset()
		if err := r.Run(ctx, actor, []string{"migrate", "commit", "demo"}, nil, &out, &stderr); !errors.Is(err, errTargetBoot) {
			t.Fatal(err, &stderr)
		}
		m, err := apps[0].store.GetMigration(ctx, returned.ID)
		if err != nil || m.Phase != "completed" || !m.WasRunning || !halted.Load() || transport.start != "b/demo" || transport.token != m.Token || !strings.Contains(stderr.String(), "live delta") || !strings.Contains(stderr.String(), "final delta") {
			t.Fatal(m, err, transport.start, &stderr)
		}
		if err := apps[0].store.CheckPreCopyFence(ctx, returned.ID); err != nil {
			t.Fatal(err, &stderr)
		}
		if j, err := apps[0].store.PreCopyByID(ctx, m.Token); err != nil || j.ID != "" {
			t.Fatal("failed boot left a pending cleanup", j, err, &stderr)
		}
		imported, err := apps[1].store.GetInstance(ctx, "demo")
		if err != nil {
			t.Fatal(err)
		}
		consume := func(peer string) error {
			return apps[1].store.ConsumeMigrationStart(ctx, imported, m.Token, peer, actor.UserLogin)
		}
		if consume("other-node") == nil {
			t.Fatal("another source claimed the start")
		}
		if err := consume("source-node"); err != nil {
			t.Fatal(err)
		}
		if consume("source-node") == nil {
			t.Fatal("replayed start accepted")
		}
		if receipt, err := apps[1].store.GetImportReceipt(ctx, imported.ID); err != nil || receipt.Token != m.Token {
			t.Fatal(receipt, err)
		}
		if err := apps[1].store.DeleteInstance(ctx, imported.Name); err != nil {
			t.Fatal(err)
		}
		replacement := imported
		replacement.ID = uuid.NewString()
		if err := apps[1].store.CreateInstance(ctx, replacement); err != nil {
			t.Fatal(err)
		}
		if _, err := apps[1].cmdStart(ctx, actor, []string{"start", imported.Name, "--migration-token", m.Token}, outputFormatJSON, "source-node"); err == nil || !strings.Contains(err.Error(), "matching migration receipt") {
			t.Fatal("stale start reached replacement", err)
		}
	})
}

var errTargetBoot = errors.New("target boot unavailable")

func checkCutoverReserved(t *testing.T, app *App) {
	t.Helper()
	if app.cutoverMu.TryLock() {
		app.cutoverMu.Unlock()
		t.Errorf("cutover not reserved on %s", app.cfg.Hostname)
	}
}

// Stop at the guest boot boundary; this fixture has no Firecracker process.
type migrationStartRecorder struct {
	front.Transport
	beforeStart func()
	start       string
	token       string
}

func (r *migrationStartRecorder) Run(ctx context.Context, h front.Host, a model.Actor, args []string, in io.Reader, out, stderr io.Writer) error {
	if len(args) == 4 && args[0] == "start" && args[2] == "--migration-token" && args[3] != "" {
		r.beforeStart()
		r.start = h.Name + "/" + args[1]
		r.token = args[3]
		return errTargetBoot
	}
	return r.Transport.Run(ctx, h, a, args, in, out, stderr)
}
