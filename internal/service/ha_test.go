package service

import (
	"context"
	"encoding/json"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	gssh "github.com/gliderlabs/ssh"
	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"
	"tailscale.com/client/local"
	"tailscale.com/client/tailscale/apitype"
	"tailscale.com/tailcfg"

	"srv/internal/config"
	"srv/internal/model"
	"srv/internal/provision"
	"srv/internal/storage"
	"srv/internal/store"
	"srv/internal/vmrunner"
)

func TestHARejoinPeerRejectsUnboundLiveProof(t *testing.T) {
	a := App{haMaintenance: true, cfg: config.Config{HA: &config.HA{ManagementNodeID: "manager"}}}
	for _, proof := range []vmrunner.HARejoin{{Live: &vmrunner.HALiveOwner{}}, {Returning: []vmrunner.HAGeneration{{}}}, {Grant: &vmrunner.HALiveGrant{}}} {
		b := haBinding{Request: vmrunner.HARequest{Action: "rejoin-isolate", Rejoin: &proof}}
		if _, err := a.applyPeerHA(t.Context(), b); err == nil || !strings.Contains(err.Error(), "invalid peer rejoin proof") {
			t.Fatalf("unexpected peer response: %v", err)
		}
	}
}

func TestHALivePeerBootBinding(t *testing.T) {
	boots := [3]string{uuid.NewString(), uuid.NewString(), uuid.NewString()}
	owner := vmrunner.HALiveOwner{BootID: boots[1], PID: 42, Ticks: 123, RequestID: uuid.NewString()}
	proof := vmrunner.HARejoin{Version: 1, Live: &owner, ExpectedBoot: boots[0]}
	b := haBinding{LiveRejoin: &liveRejoin{Version: 1, Boots: boots, Owner: owner}, Request: vmrunner.HARequest{
		Set: vmrunner.HASet{Source: 1}, Action: "rejoin-isolate", Rejoin: &proof,
	}}
	if !b.validPeerRejoin(false) {
		t.Fatal("rejected returning boot")
	}
	if b.validPeerRejoin(true) {
		t.Fatal("accepted returning boot on witness")
	}
	b.Request.Action = "rejoin-connect"
	if b.validPeerRejoin(false) {
		t.Fatal("accepted legacy multi-link connect for live rejoin")
	}
	b.Request.Action = "rejoin-link"
	if !b.validPeerRejoin(false) {
		t.Fatal("rejected single-link connect")
	}
	proof.ExpectedBoot = boots[2]
	if b.validPeerRejoin(true) {
		t.Fatal("witness may not initiate a connection")
	}
	b.Request.Action = "rejoin-isolate"
	if !b.validPeerRejoin(true) || b.validPeerRejoin(false) {
		t.Fatal("wrong witness boot decision")
	}
	b.LiveRejoin.Stopped = true
	if b.validPeerRejoin(true) {
		t.Fatal("accepted running proof after stop")
	}
	proof.Stopped = true
	if b.validPeerRejoin(true) {
		t.Fatal("accepted stopped proof with live protocol")
	}
	proof.Version = 2
	if !b.validPeerRejoin(true) || b.validPeerRejoin(false) {
		t.Fatal("stopped proof lost witness binding")
	}
	b.LiveRejoin.Stopped, proof.Stopped, proof.Version = false, false, 1
	proof.ExpectedBoot = ""
	if b.validPeerRejoin(true) {
		t.Fatal("missing witness boot")
	}
	b.Request.Action = "rejoin-preflight"
	if !b.validPeerRejoin(true) {
		t.Fatal("preflight must discover the witness boot")
	}
	owner.Ticks++
	if b.validPeerRejoin(true) {
		t.Fatal("accepted different owner process")
	}
}

func TestHARejoinRejectsInvalidOptions(t *testing.T) {
	for _, suffix := range []string{"--connect", "--live --live", "--live --force", "--connect --live", "--live --connect --connect", "--stopped", "--live --stopped --stopped", "--live --connect --stopped"} {
		args := strings.Fields("ha rejoin db --generation 3 --request-id " + uuid.NewString() + " " + suffix)
		if result, err := (&App{}).cmdHARejoin(t.Context(), "admin", commandRequest{args: args}); err == nil || result.exitCode != 2 {
			t.Fatalf("unexpected result for %s: %v, %v", suffix, result, err)
		}
	}
}

func TestHARejoinRetainedStandby(t *testing.T) {
	active := store.HAOperation{ResourceID: "active", Phase: "completed", Step: "owned"}
	active.Source, active.Topology = "b", "pair"
	retired := store.HAOperation{ResourceID: "old", Action: "disable", Phase: "completed", Step: "retired"}
	for _, host := range []string{"a", "b"} {
		ops := []store.HAOperation{retired, active}
		ids, err := activeRejoinResources(ops, "pair", host, host == "a")
		if err != nil || !slices.Equal(ids, []string{"active"}) {
			t.Fatalf("%s: got %v, %v", host, ids, err)
		}
		ops[0].Phase = "recovery_required"
		if _, err := activeRejoinResources(ops, "pair", host, host == "a"); err == nil {
			t.Fatal("ignored incomplete retirement")
		}
	}
}

func TestHAMaintenanceCommands(t *testing.T) {
	a := App{haMaintenance: true, cfg: config.Config{AdminUsers: []string{"admin"}}, store: newServiceTestStore(t)}
	admin := model.Actor{UserLogin: "admin"}
	inst := serviceTestInstance("db", model.StateStopped, time.Now().UTC())
	if err := a.store.CreateInstance(t.Context(), inst); err != nil {
		t.Fatal(err)
	}
	for _, command := range []string{"ha status", "ha status db", "ha operation id"} {
		args := strings.Fields(command)
		if !a.maintenanceRead(admin, args) || a.maintenanceRead(model.Actor{UserLogin: inst.CreatedByUser}, args) {
			t.Fatal(command, "must be admin-only")
		}
	}
	if res, err := a.dispatch(t.Context(), admin, commandRequest{args: strings.Fields("ha status db")}); err != nil || res.exitCode != 0 {
		t.Fatal(res, err)
	}
	for _, command := range []string{"list", "start db", "new db", "backup schedule", "ha plan db --to b", "ha takeover db --prepare", "ha recover db", "ha status db extra"} {
		res, err := a.dispatch(t.Context(), admin, commandRequest{args: strings.Fields(command)})
		if err == nil || res.exitCode == 0 || !strings.Contains(res.stderr, "maintenance") {
			t.Fatal(command, res, err)
		}
	}
}

func TestHAPermissions(t *testing.T) {
	a := App{store: newServiceTestStore(t)}
	inst := serviceTestInstance("db", model.StateStopped, time.Now().UTC())
	if err := a.store.CreateInstance(t.Context(), inst); err != nil {
		t.Fatal(err)
	}
	owner := model.Actor{UserLogin: inst.CreatedByUser}
	for _, command := range []string{"ha status", "ha plan db --to b", "ha plan db --to b --pre-copy", "ha abort id --round 0 --request-id id", "ha enable db --to b", "ha rejoin --inventory", "ha rejoin db --generation 1 --request-id id", "ha status db --all", "ha-inventory-v1"} {
		res, err := a.dispatch(t.Context(), owner, commandRequest{args: strings.Fields(command)})
		if err == nil || res.exitCode == 0 || res.stdout != "" {
			t.Fatal(command, res, err)
		}
	}
	q := commandRequest{args: strings.Fields("ha status db"), format: outputFormatJSON}
	if _, err := a.dispatch(t.Context(), model.Actor{UserLogin: "bob"}, q); err == nil {
		t.Fatal("another owner's VM was visible")
	}
	if res, err := a.dispatch(t.Context(), owner, q); err != nil || !strings.Contains(res.stdout, `"phase": "unbound"`) || strings.Contains(res.stdout, "nodes") {
		t.Fatal(res, err)
	}
	res, err := a.cmdHelp(owner, []string{"ha"}, outputFormatJSON)
	var help struct{ Commands []commandHelp }
	if err != nil || json.Unmarshal([]byte(res.stdout), &help) != nil || len(help.Commands) != 22 {
		t.Fatal(res, err)
	}
	for _, entry := range help.Commands {
		if !entry.SupportsJSON || entry.Allowed != (entry.Synopsis == "ha status NAME") || entry.AdminOnly == entry.Allowed {
			t.Fatal(entry)
		}
	}
}

func testHAPeer(t *testing.T, n *config.HANode, handler gssh.Handler) {
	t.Helper()
	signer, err := ensureHostSigner(filepath.Join(t.TempDir(), "key"))
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	n.HostKey, n.Address = string(ssh.MarshalAuthorizedKey(signer.PublicKey())), l.Addr().String()
	s := &gssh.Server{Handler: handler, HostSigners: []gssh.Signer{signer}}
	done := make(chan struct{})
	go func() { defer close(done); _ = s.Serve(l) }()
	t.Cleanup(func() { s.Close(); l.Close(); <-done })
}

func TestHAFenceRejectsOtherAdminNode(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(apitype.WhoIsResponse{Node: &tailcfg.Node{StableID: "other"}, UserProfile: &tailcfg.UserProfile{LoginName: "ops"}})
	}))
	t.Cleanup(api.Close)
	cfg := loadServiceTestConfig(t, nil)
	cfg.HA, cfg.AdminUsers = &config.HA{ManagementNodeID: "manager"}, []string{"ops"}
	a := &App{cfg: cfg, localAPI: &local.Client{Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", api.Listener.Addr().String())
	}}}
	for _, action := range []string{"--challenge", "--confirm", "--takeover-challenge", "--takeover-confirm"} {
		s := newServiceTestSession(t.Context(), "{}", false, []string{"ha", "takeover", "db", action, uuid.NewString()})
		a.handleSession(s)
		if s.exitCode != 1 || s.stdout.Len() != 0 || s.stdin.(*strings.Reader).Len() != 2 {
			t.Fatalf("%s: expected rejection before reading proof", action)
		}
	}
}

func TestHAPlanOverSSH(t *testing.T) {
	inspect := storage.InspectSubvolume
	t.Cleanup(func() { storage.InspectSubvolume = inspect })
	storage.InspectSubvolume = func(context.Context, string) (storage.SubvolumeIdentity, error) {
		return storage.SubvolumeIdentity{UUID: "test-disk", ID: "257"}, nil
	}
	ctx := t.Context()
	var wrongID, oldRunner, oldWitness, busy, legacyPeer atomic.Bool
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := tailcfg.StableNodeID("id-a")
		if wrongID.Load() {
			id = "id-w"
		}
		_ = json.NewEncoder(w).Encode(apitype.WhoIsResponse{Node: &tailcfg.Node{StableID: id}, UserProfile: &tailcfg.UserProfile{LoginName: "ops"}})
	}))
	t.Cleanup(api.Close)
	h := &config.HA{Data: [2]config.HANode{{Name: "a", NodeID: "id-a", Pool: "thin"}, {Name: "b", NodeID: "id-b", Pool: "thick"}},
		Witness: config.HANode{Name: "w", NodeID: "id-w"}, PortMin: 7789, PortMax: 7790, MinorMin: 10, MinorMax: 12}
	h.Data[0].ReplicationIP, h.Data[1].ReplicationIP, h.Witness.ReplicationIP = "10.0.0.1", "10.0.0.2", "10.0.0.3"
	cfg := loadServiceTestConfig(t, nil)
	cfg.Hostname, cfg.AdminUsers, cfg.HA = "a", []string{"ops"}, h
	cfg.VMRunnerSocketPath = serviceTestColdRunner(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/vm/ha-inventory-v1":
			if oldRunner.Load() {
				http.NotFound(w, r)
				return
			}
			var q struct{ Pool string }
			if json.NewDecoder(r.Body).Decode(&q) != nil || q.Pool != "thin" && q.Pool != "thick" {
				t.Error("unexpected pool", q)
			}
			_ = json.NewEncoder(w).Encode(vmrunner.HAInventory{Version: "9.2.21", PoolAdmission: true, WitnessFirst: q.Pool == "thin" || !legacyPeer.Load(), AllocationUnit: 4 << 20, UsedMinors: []int{9, 10}, UsedPorts: []int{7789, 7789, 8000}, FreeBytes: 6 << 30, Resources: []vmrunner.HAResource{}})
		case "/vm/ha-source-v1":
			if busy.Load() {
				http.Error(w, "active runtime", http.StatusConflict)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]bool{"verified": true})
		case "/vm/cold-disk-v1":
			var q vmrunner.ColdRequest
			if json.NewDecoder(r.Body).Decode(&q) != nil || q.Action != "status" {
				t.Error("unexpected cold command", q)
			}
			_ = json.NewEncoder(w).Encode(vmrunner.ColdStatus{Phase: "hot"})
		default:
			t.Error("unexpected runner command", r.URL.Path)
			http.NotFound(w, r)
		}
	})
	a := &App{cfg: cfg, store: newServiceTestStore(t), log: slog.Default(), migrationDial: (&net.Dialer{}).DialContext}
	var err error
	a.provisioner, err = provision.New(cfg, a.log, a.store)
	if err != nil {
		t.Fatal(err)
	}
	b := &App{cfg: cfg, store: newServiceTestStore(t), log: a.log, localAPI: &local.Client{Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", api.Listener.Addr().String())
	}}}
	b.cfg.Hostname = "b"
	testHAPeer(t, &h.Data[1], b.handleSession)
	testHAPeer(t, &h.Witness, func(s gssh.Session) {
		if !slices.Equal(s.Command(), []string{"ha-inventory-v1", haTopology(h)}) {
			t.Error("witness received VM information", s.Command())
		}
		version := "9.2.21"
		if oldWitness.Load() {
			version = "9.2.20"
		}
		_ = json.NewEncoder(s).Encode(haObservation{Host: "w", ObservedAt: time.Now(), Version: version, FreeMinors: 2, FreePorts: 1, Resources: []vmrunner.HAResource{}})
		_ = s.Exit(0)
	})
	inst := serviceTestInstance("pg", model.StateStopped, time.Now().UTC())
	inst.ID = uuid.NewString()
	dir := filepath.Join(cfg.InstancesDir(), inst.Name)
	inst.RootFSPath = filepath.Join(dir, "disk", "rootfs.img")
	writeSparseServiceTestFile(t, inst.RootFSPath, inst.RootFSSizeBytes)
	writeSparseServiceTestFile(t, filepath.Join(dir, "volumes", "data", "data.img"), 1<<30)
	if err := a.store.CreateInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	plan := func() haReport {
		t.Helper()
		res, err := a.dispatch(ctx, model.Actor{UserLogin: "ops"}, commandRequest{args: strings.Fields("ha plan pg --to b"), format: outputFormatJSON})
		var r haReport
		if err != nil || json.Unmarshal([]byte(res.stdout), &r) != nil {
			t.Fatal(res, err)
		}
		return r
	}
	r := plan()
	if len(r.Blockers) != 0 || len(r.Volumes) != 2 || r.Nodes[1].RequiredBytes != (5<<30)+(40<<20) || r.Nodes[1].Pool != "thick" || r.Nodes[0].FreePorts != 1 || r.Nodes[0].FreeMinors != 2 {
		t.Fatalf("wrong inventory: %+v", r)
	}
	if r.Nodes[1].NameTaken == nil || *r.Nodes[1].NameTaken || r.Nodes[2].NameTaken != nil {
		t.Fatal("missing negative name check or witness received name check", r.Nodes)
	}
	a.localAPI = b.localAPI
	status := newServiceTestSession(ctx, "", false, strings.Fields("ha status"))
	a.handleSession(status)
	if text := status.stdout.String(); status.exitCode != 0 || !strings.Contains(text, "Witness: w") || strings.Count(text, "DRBD 9.2.21") != 3 || strings.Contains(text, "Blockers:") {
		t.Fatal(text, status.stderr.String())
	}
	oldRunner.Store(true)
	if got := plan().Blockers; !slices.Equal(got, []string{"a:inventory_unavailable", "b:inventory_unavailable"}) {
		t.Fatal(got)
	}
	oldRunner.Store(false)
	legacyPeer.Store(true)
	if got := plan().Blockers; !slices.Equal(got, []string{"b:missing_witness_first"}) {
		t.Fatal(got)
	}
	legacyPeer.Store(false)
	oldWitness.Store(true)
	if got := plan().Blockers; !slices.Equal(got, []string{"w:invalid_inventory"}) {
		t.Fatal(got)
	}
	oldWitness.Store(false)
	busy.Store(true)
	if got := plan().Blockers; !slices.Equal(got, []string{"source_unverified"}) {
		t.Fatal(got)
	}
	busy.Store(false)
	if err := b.store.CreateInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	if got := plan().Blockers; !slices.Equal(got, []string{"b:name_taken"}) {
		t.Fatal(got)
	}
	// A pinned host with a different topology or an untrusted caller cannot
	// contribute a green preflight, even if general user access is open.
	wrongID.Store(true)
	if got := plan().Blockers; !slices.Equal(got, []string{"b:peer_unavailable"}) {
		t.Fatal(got)
	}
	wrongID.Store(false)
	other := *h
	other.PortMin++
	client := App{cfg: cfg, log: a.log, migrationDial: a.migrationDial}
	client.cfg.HA = &other
	if got := client.remoteHAInventory(ctx, h.Data[1], "pg"); got.Error != "peer_unavailable" {
		t.Fatal(got)
	}
	// The actual witness SSH handler must distinguish an authorized caller
	// with no usable drbdsetup from a caller outside the configured pair.
	t.Setenv("PATH", t.TempDir())
	witness := App{cfg: config.Config{Hostname: "w", HA: &other}, localAPI: b.localAPI, log: a.log}
	testHAPeer(t, &other.Witness, witness.handleSession)
	if got := client.remoteHAInventory(ctx, other.Witness, ""); got.Error != "inventory_unavailable" {
		t.Fatal(got)
	}
	wrongID.Store(true)
	if got := client.remoteHAInventory(ctx, other.Witness, ""); got.Error != "peer_unavailable" {
		t.Fatal(got)
	}
	wrongID.Store(false)
	op, created, err := a.store.BeginHAEnable(ctx, store.HAEnableRequest{ID: uuid.NewString(), Actor: "ops", InstanceID: inst.ID, Name: inst.Name, Source: "a", Target: "b", Topology: haTopology(h)})
	if err != nil || !created {
		t.Fatal(err)
	}
	if _, err := a.provisioner.Start(ctx, inst.Name); err == nil || !strings.Contains(err.Error(), op.ID) {
		t.Fatal("HA start fence", err)
	}
	sess := newServiceTestSession(ctx, "", false, []string{"--json", "ha", "operation", op.ID})
	a.handleSession(sess)
	if sess.exitCode != 0 || !strings.Contains(sess.stdout.String(), op.ResourceID) || strings.Contains(sess.stdout.String(), op.Topology) {
		t.Fatal(sess.stdout.String(), sess.stderr.String())
	}
	if _, err := a.dispatch(ctx, model.Actor{UserLogin: inst.CreatedByUser}, commandRequest{args: []string{"ha", "operation", op.ID}}); err == nil {
		t.Fatal("non-admin read operation")
	}
	for _, cmd := range []string{"list", "migration-stream", "ha status", "ha-inventory-v1 " + haTopology(h) + " pg"} {
		w := App{cfg: config.Config{Hostname: "w", HA: h}, log: a.log}
		sess := newServiceTestSession(ctx, "", false, strings.Fields(cmd))
		w.handleSession(sess)
		if sess.exitCode == 0 || sess.stdout.Len() != 0 {
			t.Fatal("witness accepted", cmd)
		}
	}
}

func TestHAResourceWarnings(t *testing.T) {
	var r haReport
	ips := [3]string{"10.0.0.1", "10.0.0.2", "10.0.0.3"}
	h := &config.HA{Data: [2]config.HANode{{ReplicationIP: ips[0]}, {ReplicationIP: ips[1]}}, Witness: config.HANode{ReplicationIP: ips[2]}}
	for id, host := range []string{"a", "b", "w"} {
		disk := "UpToDate"
		if id == 2 {
			disk = "Diskless"
		}
		paths := map[int][]vmrunner.HAPath{}
		peers := map[int]vmrunner.HAPeerVolume{}
		for peer, ip := range ips {
			if peer != id {
				paths[peer] = []vmrunner.HAPath{{Local: ips[id], Peer: ip}}
				peers[peer] = vmrunner.HAPeerVolume{Disk: []string{"UpToDate", "UpToDate", "Diskless"}[peer], Replication: "Established"}
			}
		}
		r.Nodes[id] = haObservation{Host: host, Resources: []vmrunner.HAResource{{
			Name: "foreign", Suspended: "no", Connections: map[int]string{(id + 1) % 3: "Connected", (id + 2) % 3: "Connected"},
			Paths: paths, Volumes: []vmrunner.HAVolume{{Number: 0, Disk: disk, Quorum: "yes", Peers: peers}},
		}}}
	}
	r.checkResources(h)
	if len(r.Warnings) != 0 {
		t.Fatal(r.Warnings)
	}
	r.Nodes[0].Resources[0].Connections[1] = "Connecting"
	delete(r.Nodes[0].Resources[0].Volumes[0].Peers, 1)
	r.Nodes[1].Resources[0].Paths[0][0].Peer = "10.0.0.4"
	r.Nodes[1].Resources[0].Volumes[0].Disk = "Outdated"
	r.Nodes[2].Resources[0].Connections = map[int]string{1: "Connected", 3: "Connected"}
	r.Nodes[2].Resources[0].Volumes = nil
	r.checkResources(h)
	if !slices.Equal(r.Warnings, []string{"a:foreign:disconnected", "a:foreign:0:peer_1_not_synced", "b:foreign:wrong_peers", "b:foreign:0:disk_or_quorum", "w:foreign:no_volumes", "w:foreign:wrong_peers", "foreign:0:incomplete_volume_set"}) || len(r.Blockers) != 0 {
		t.Fatal(r.text())
	}
}

func TestHAPlanLimits(t *testing.T) {
	r := haReport{Target: "b", Witness: "w", Volumes: []haDisk{{SizeBytes: 1 << 30}, {SizeBytes: 1 << 30}}, Nodes: [3]haObservation{
		{Host: "a", WitnessFirst: true, PoolAdmission: true, AllocationUnit: 4 << 20, FreeBytes: 2088 << 20, FreePorts: 1, FreeMinors: 2}, {Host: "b", WitnessFirst: true, PoolAdmission: true, AllocationUnit: 64 << 20, FreeBytes: 2112 << 20, FreeMinors: 2}, {Host: "w", FreePorts: 1, FreeMinors: 1},
	}}
	r.checkNodes()
	if !slices.Equal(r.Blockers, []string{"b:insufficient_space", "b:no_free_port", "w:insufficient_minors"}) {
		t.Fatal(r.Blockers)
	}
	r.Volumes = []haDisk{{SizeBytes: math.MaxInt64 - 511}}
	if _, ok := r.estimate(4 << 20); ok {
		t.Fatal("overflow in capacity estimate")
	}
}
