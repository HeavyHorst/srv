package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	gssh "github.com/gliderlabs/ssh"
	"github.com/google/uuid"
	"srv/internal/config"
	"srv/internal/model"
	"srv/internal/provision"
	"srv/internal/storage"
	"srv/internal/store"
	"srv/internal/vmrunner"
	"tailscale.com/client/local"
	"tailscale.com/client/tailscale/apitype"
	"tailscale.com/tailcfg"
)

// Drop the SSH response only after the peer has applied the reservation.
type loseHAReserveReply struct{ gssh.Session }

func (s loseHAReserveReply) Write(p []byte) (int, error) {
	var result vmrunner.HAResult
	if json.Unmarshal(p, &result) == nil && (result.Step == "reserved" && result.PreCopy != nil || result.Step == "disable-cancelled") {
		return 0, errors.New("lost SSH reply")
	}
	return s.Session.Write(p)
}

// Exercise both SQLite journals and the authenticated SSH handlers. Only the
// privileged device actions are simulated; drbd-runner tests those in QEMU.
func TestHACoordination(t *testing.T) {
	inspect, snapshot, readonly := storage.InspectSubvolume, storage.SnapshotSubvolume, storage.RequireReadonly
	require := storage.RequireBtrfs
	storage.RequireBtrfs = storage.ValidatePath
	t.Cleanup(func() {
		storage.RequireBtrfs = require
		storage.InspectSubvolume, storage.SnapshotSubvolume, storage.RequireReadonly = inspect, snapshot, readonly
	})
	storage.InspectSubvolume = func(context.Context, string) (storage.SubvolumeIdentity, error) {
		return storage.SubvolumeIdentity{UUID: "test-disk", ID: "257"}, nil
	}
	storage.RequireReadonly = func(context.Context, string) error { return nil }
	storage.SnapshotSubvolume = func(_ context.Context, src, dst string, _ bool) error {
		return os.CopyFS(dst, os.DirFS(src))
	}
	for _, fail := range []string{"", "old-peer", "old-local", "old-pool-peer", "old-pool-local", "reject-placement", "reject-placement-legacy", "lost-placement", "allocate-peer", "allocate-local", "allocate-last", "allocate-reboot", "configure", "link", "link-last", "ready", "ready-last", "bootstrap", "copy", "standby", "collision", "precopy", "precopy-ssh", "precopy-stop", "precopy-rollback", "precopy-legacy", "restore", "disable-cancel"} {
		t.Run("failure-"+fail, func(t *testing.T) {
			ctx := t.Context()
			h := &config.HA{Data: [2]config.HANode{{Name: "a", NodeID: "id-a"}, {Name: "b", NodeID: "id-b"}}, Witness: config.HANode{Name: "w"}}
			h.Data[0].Pool, h.Data[1].Pool = "fast", "bulk"
			h.Data[0].ReplicationIP, h.Data[1].ReplicationIP, h.Witness.ReplicationIP = "10.0.0.1", "10.0.0.2", "10.0.0.3"
			h.PortMin, h.PortMax, h.MinorMax, h.Witness.NodeID = 7789, 7791, 3, "id-w"
			h.ManagementNodeID, h.Data[0].Asset, h.Data[1].Asset = "manager", "rack-a", "rack-b"
			var fromStandby atomic.Bool
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				id := tailcfg.StableNodeID("id-b")
				if fromStandby.Load() {
					id = "id-a"
				}
				_ = json.NewEncoder(w).Encode(apitype.WhoIsResponse{Node: &tailcfg.Node{StableID: id}})
			}))
			defer api.Close()
			kernel := filepath.Join(t.TempDir(), "kernel")
			writeSparseServiceTestFile(t, kernel, 4096)
			var boots, plans, checks, purges atomic.Int32
			var applies atomic.Int32
			var upgraded atomic.Bool
			var lostReserve, lostAbort atomic.Bool
			lostNode, allocationTest := map[string]int{"allocate-peer": 0, "allocate-local": 1, "allocate-last": 2, "allocate-reboot": 0}[fail]
			var allocations [3]atomic.Pointer[vmrunner.HARequest]
			var reservations, configurations atomic.Int32
			var peerAbort atomic.Pointer[string]
			var backupBlocked atomic.Bool
			var rejectRestore atomic.Pointer[string]
			var effects atomic.Int32
			var reconciles atomic.Int32
			firstPlan, resume := make(chan struct{}), make(chan struct{})
			var apps [3]*App
			var ownerDB, peerDB string
			for node, n := range []*config.HANode{&h.Data[0], &h.Data[1], &h.Witness} {
				cfg := loadServiceTestConfig(t, nil)
				cfg.HA = h
				cfg.Hostname = n.Name
				cfg.OutboundInterface = "fixture0"
				cfg.VMNetworkCIDR = "172.28.0.0/16"
				legacy := fail == "old-peer" && node == 0 || fail == "old-local" && node == 1
				oldPool := fail == "old-pool-peer" && node == 0 || fail == "old-pool-local" && node == 1
				cfg.VMRunnerSocketPath = serviceTestColdRunner(t, func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/vm/pool-report-v1":
						_ = json.NewEncoder(w).Encode(testHAReplicaReport(n.Pool, 0))
						return
					case "/vm/ha-round-v1":
						var req vmrunner.HARoundRequest
						if fail != "precopy-rollback" || json.NewDecoder(r.Body).Decode(&req) != nil || req.Set.Nodes[node].Port != 7789+node || req.Job.PreCopy != nil && req.Job.PreCopy.AbortID != "" {
							t.Error("unexpected recovered round", req)
						}
						step := map[string]string{"cleanup": "clean", "demote": "demoted", "down": "down", "purge": "purged"}[req.Action]
						if step == "" || node != 1 && req.Action != "down" && req.Action != "purge" {
							t.Error("non-teardown request after rollback", req.Action)
						}
						if step == "purged" {
							purges.Add(1)
						}
						_ = json.NewEncoder(w).Encode(vmrunner.HAResult{RoundID: req.ID, RoundAction: req.Action, Set: req.Set, Step: step})
						return
					case "/vm/ha-inventory-v1":
						_ = json.NewEncoder(w).Encode(vmrunner.HAInventory{Version: "9.2.21", PoolAdmission: !oldPool || upgraded.Load(), WitnessFirst: !legacy || upgraded.Load(), FreeBytes: 1 << 30, AllocationUnit: 4096, UsedMinors: []int{}, UsedPorts: []int{}, Resources: []vmrunner.HAResource{}})
						return
					case "/vm/start-result":
						// Purge's local backup also resolves the old start after retirement.
						if reconciles.Add(1) == 1 {
							reserved, err := apps[0].store.HAForName(r.Context(), "db")
							if err != nil || reserved.Action != "recover" || reserved.Phase != "pending" {
								t.Error("runtime reconciliation before standby reservation", reserved.Action, reserved.Phase, err)
							}
						}
						_ = json.NewEncoder(w).Encode(vmrunner.StartResponse{Outcome: vmrunner.StartAbsent})
						return
					case "/network/cleanup-v2":
						w.WriteHeader(http.StatusNoContent)
						return
					case "/vm/cold-disk-v1":
						_ = json.NewEncoder(w).Encode(vmrunner.ColdStatus{Phase: "hot"})
						return
					case "/vm/ha-source-v1":
						if fail == "collision" && plans.Add(1) == 1 {
							close(firstPlan)
							select {
							case <-resume:
							case <-r.Context().Done():
								return
							}
						}
						_ = json.NewEncoder(w).Encode(map[string]bool{"verified": true})
						return
					case "/vm/boot-artifacts-v1":
						_ = json.NewEncoder(w).Encode(vmrunner.BootFiles{KernelPath: kernel})
						return
					}
					var q vmrunner.HARequest
					if r.URL.Path != "/vm/ha-apply-v1" || json.NewDecoder(r.Body).Decode(&q) != nil {
						t.Error(r.URL.Path)
						http.Error(w, "bad action", 400)
						return
					}
					if node == 2 && (q.Name != "" || q.InstanceID != "" || len(q.Disks) > 0) || node == 0 && q.Disks[0].Block.Token != "" {
						t.Error("private disk state leaked")
					}
					applies.Add(1)
					if allocationTest {
						switch q.Action {
						case "reserve":
							reservations.Add(1)
						case "allocate":
							if prior := allocations[node].Swap(&q); prior != nil {
								if !reflect.DeepEqual(*prior, q) {
									t.Error("allocation changed on retry")
								}
								if fail == "allocate-reboot" {
									_ = json.NewEncoder(w).Encode(vmrunner.HAResult{Set: q.Set, Step: "allocated", BootID: "other-boot"})
									return
								}
							} else if node == lostNode {
								panic(http.ErrAbortHandler)
							}
						case "configure":
							configurations.Add(1)
						}
					}
					if q.PreCopy != nil {
						step := map[string]string{"precopy-check": "checked", "precopy-reserve": "reserved", "precopy-abort": "aborted", "precopy-abort-check": "abort-checked"}[q.Action]
						if node == 0 && !upgraded.Load() {
							q.PreCopy = nil
						} else if step == "abort-checked" && fail == "precopy-rollback" {
							for i := range q.Set.Nodes {
								q.Set.Nodes[i] = vmrunner.HAPlacement{Port: 7789 + i, Minors: []int{i}}
							}
						} else if node == 1 && step == "reserved" && fail == "precopy-stop" {
							close(firstPlan)
							select {
							case <-resume:
							case <-r.Context().Done():
							}
							return
						} else if node == 0 && step == "reserved" && fail == "precopy" && !lostReserve.Swap(true) {
							http.Error(w, "lost reply", 500)
							return
						} else if node == 0 && step == "aborted" && fail == "precopy-ssh" {
							if old := peerAbort.Swap(&q.PreCopy.AbortID); old != nil && *old != q.PreCopy.AbortID {
								http.Error(w, "conflicting runner tombstone", 409)
								return
							}
						} else if node == 1 && step == "aborted" && (fail == "precopy" || fail == "precopy-rollback") && !lostAbort.Swap(true) {
							q.PreCopy.AbortID = uuid.NewString()
						}
						_ = json.NewEncoder(w).Encode(vmrunner.HAResult{Set: q.Set, Step: step, PreCopy: q.PreCopy, PoolAdmission: true})
						return
					}
					if q.Action == "bootstrap" {
						boots.Add(1)
					}
					if q.Action == "purge" {
						purges.Add(1)
					}
					if node == 1 && q.Action == "release" {
						t.Error("released despite rejected switch")
					}
					if node == 1 && q.Action == "backup-check" {
						if backupBlocked.Load() {
							http.Error(w, "HA backup recovery required", 409)
							return
						}
						_ = json.NewEncoder(w).Encode(vmrunner.HAResult{Set: q.Set, Step: "backup-clear", BootID: "boot"})
						return
					}
					if node == 1 && (q.Action == "restore" || q.Action == "recover-up") {
						effects.Add(1)
						reserved, err := apps[0].store.HAForName(r.Context(), q.Name)
						if err != nil || reserved.ID != q.OperationID || reserved.Phase != "pending" {
							t.Error("owner acted before peer reservation", q.Action, reserved, err)
						}
						if _, err := apps[0].cmdHATakeover(r.Context(), "ops", commandRequest{args: strings.Fields("ha takeover db --prepare --generation 1 --request-id " + uuid.NewString())}); err == nil || !strings.Contains(err.Error(), "conflicting HA operation") {
							t.Error("reservation did not exclude takeover", err)
						}
						if prior := rejectRestore.Load(); q.Action == "restore" && prior != nil {
							_ = json.NewEncoder(w).Encode(vmrunner.HAResult{Set: q.Set, Step: "restore-rejected", BootID: "boot", RestoreID: q.OperationID, Previous: *prior, Rejection: "insufficient space"})
							return
						}
					}
					if q.Action == "switch-check" || q.Action == "takeover-check" {
						if q.Action == "switch-check" && node == 0 && checks.Add(1) == 2 {
							http.Error(w, "standby no longer ready", 409)
							return
						}
						_ = json.NewEncoder(w).Encode(vmrunner.HAResult{Set: q.Set, Step: "standby", BootID: "boot"})
						return
					}
					if q.Action == "allocate" && strings.HasPrefix(fail, "old-") {
						http.Error(w, "unexpected allocation", 409)
						return
					}
					if q.Action == fail || fail == "link-last" && q.Action == "link" && node == 1 || fail == "ready-last" && q.Action == "ready" && node == 2 {
						http.Error(w, "lost reply", 500)
						return
					}
					if node == 0 && q.Action == "reserve" && strings.HasPrefix(fail, "reject-placement") && effects.Load() == 0 {
						if q.Set.Nodes[1].Port == 0 {
							t.Error("peer reserved before owner")
						}
						_ = json.NewEncoder(w).Encode(vmrunner.HAResult{Set: q.Set, Step: "reserve-rejected", BootID: "boot", Rejection: "insufficient space", PoolAdmission: true})
						return
					}
					if node == 0 && q.Action == "reserve" && fail == "lost-placement" {
						if lostReserve.Swap(true) {
							t.Error("created a second reservation")
						}
						panic(http.ErrAbortHandler)
					}
					if q.Action == "reserve-cancel" || q.Action == "reserve-status" {
						effects.Add(1)
					}
					if q.Action == "reserve-cancel" && fail != "reject-placement-legacy" {
						_ = json.NewEncoder(w).Encode(vmrunner.HAResult{Set: q.Set, Step: "reserve-cancelled", BootID: "boot"})
						return
					}
					if q.Action == "reserve" || q.Action == "reserve-status" {
						q.Set.Nodes[node] = vmrunner.HAPlacement{Port: 7789 + node, Minors: []int{node}}
					}
					steps := map[string]string{"reserve": "reserved", "allocate": "allocated", "configure": "configured", "ready": "ready", "bootstrap": "initialized", "synced": "synced", "copy": "copied", "standby": "standby", "owned": "owned", "restore": "restored", "demote": "demoted", "down": "down", "retire": "retired", "purge": "purged"}
					steps["link"] = "linked"
					steps["reserve-status"], steps["reserve-cancel"] = "reserved", "purged"
					steps["recover-up"], steps["recover-check"] = "recover-up", "recover-check"
					steps["recover-owner"], steps["recover-standby"] = "owned", "standby"
					_ = json.NewEncoder(w).Encode(vmrunner.HAResult{Set: q.Set, Step: steps[q.Action], BootID: "boot", Digest: "verified", WitnessFirst: steps[q.Action] == "reserved" && !legacy, PoolAdmission: !oldPool})
				})
				cfg.NetHelperSocketPath = cfg.VMRunnerSocketPath
				path := filepath.Join(t.TempDir(), "app.db")
				if node == 1 {
					ownerDB = path
				} else if node == 0 {
					peerDB = path
				}
				a := &App{cfg: cfg, store: newServiceTestStoreAt(t, path), log: slog.Default(), migrationDial: (&net.Dialer{}).DialContext, localAPI: &local.Client{Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, "tcp", api.Listener.Addr().String())
				}}}
				apps[node] = a
				var err error
				a.provisioner, err = provision.New(cfg, a.log, a.store)
				if err != nil {
					t.Fatal(err)
				}
				if node == 0 && fail == "precopy-legacy" {
					testHAPeer(t, n, func(s gssh.Session) {
						if s.RawCommand() != "ha-apply-v1" {
							a.handleSession(s)
							return
						}
						var legacy struct {
							Request vmrunner.HARequest
							Config  json.RawMessage
						}
						dec := json.NewDecoder(s)
						dec.DisallowUnknownFields()
						if err := dec.Decode(&legacy); err == nil || !strings.Contains(err.Error(), "unknown field") || legacy.Request.Action != "precopy-check" {
							t.Errorf("expected unsupported preflight options: %v", err)
						}
						_ = s.Exit(1)
					})
				} else if node == 0 && (fail == "precopy-ssh" || fail == "disable-cancel") {
					testHAPeer(t, n, func(s gssh.Session) { a.handleSession(loseHAReserveReply{s}) })
				} else if node == 2 && strings.HasPrefix(fail, "precopy") {
					testHAPeer(t, n, func(s gssh.Session) {
						if s.RawCommand() == "ha-apply-v1" {
							a.handleSession(s)
							return
						}
						_ = json.NewEncoder(s).Encode(haObservation{Host: "w", ObservedAt: time.Now(), Version: "9.2.21", FreeMinors: 2, FreePorts: 1, Resources: []vmrunner.HAResource{}})
						_ = s.Exit(0)
					})
				} else if node != 1 {
					testHAPeer(t, n, a.handleSession)
				}
			}
			a := apps[1]
			inst := serviceTestInstance("db", model.StateStopped, time.Now())
			inst.ID = uuid.NewString()
			inst.GuestNetwork = model.GuestNetworkHost
			inst.MemoryMiB = 512
			inst.RootFSPath = filepath.Join(a.cfg.InstancesDir(), inst.Name, "disk/rootfs.img")
			inst.RootFSSizeBytes = 4096
			writeSparseServiceTestFile(t, inst.RootFSPath, inst.RootFSSizeBytes)
			if err := a.store.CreateInstance(ctx, inst); err != nil {
				t.Fatal(err)
			}
			id := uuid.NewString()
			if strings.HasPrefix(fail, "precopy") {
				inst.State, inst.StartRequestID, inst.StartBootID, inst.FirecrackerPID = model.StateReady, uuid.NewString(), uuid.NewString(), os.Getpid()
				if err := a.store.UpdateInstance(ctx, inst); err != nil {
					t.Fatal(err)
				}
				run := func(cmd string) error {
					_, err := a.cmdHAPreCopy(ctx, "ops", commandRequest{args: strings.Fields(cmd)})
					return err
				}
				prepare := "ha enable db --to a --pre-copy --request-id " + id
				if fail == "precopy-rollback" {
					a.cfg.HAPreCopyAdmission = "disable"
					if err := run(prepare); err == nil || !strings.Contains(err.Error(), "precopy_admission_closed") || applies.Load() != 0 {
						t.Fatal("new enable during drain", err)
					}
					a.cfg.HAPreCopyAdmission = "enable"
				}
				if fail == "precopy-legacy" {
					for _, option := range []string{"--sync-interval 5s", "--max-downtime 2s"} {
						if err := run(strings.Replace(prepare, "--request-id", option+" --request-id", 1)); err == nil {
							t.Fatal("legacy peer accepted", option)
						}
						if _, err := a.store.HAOperation(ctx, id); !errors.Is(err, sql.ErrNoRows) {
							t.Fatal("reserved before checking options", err)
						}
					}
					if applies.Load() != 2 {
						t.Fatal("expected only local checks", applies.Load())
					}
					return
				}
				if err := run(prepare); err == nil || applies.Load() != 2 {
					t.Fatal("expected two checks and a legacy peer", err, applies.Load())
				}
				for _, app := range apps[:2] {
					if _, err := app.store.HAOperation(ctx, id); !errors.Is(err, sql.ErrNoRows) {
						t.Fatal("legacy peer caused reservation", err)
					}
				}
				upgraded.Store(true)
				if fail == "precopy-rollback" {
					prepare = strings.Replace(prepare, "--request-id", "--sync-interval 1m --request-id", 1)
					if err := run(prepare); err != nil {
						t.Fatal(err)
					}
					peer := apps[0]
					if jobs, err := a.store.ScheduledHARounds(ctx, a.cfg.Hostname); err != nil || len(jobs) != 1 || jobs[0].ID != id {
						t.Fatal("expected scheduled round", jobs, err)
					}
					for _, app := range []*App{a, peer} {
						app.cfg.HAPreCopyAdmission = "none"
						if err := app.store.InterruptHA(ctx); err != nil {
							t.Fatal(err)
						}
					}
					if jobs, err := a.store.ScheduledHARounds(ctx, a.cfg.Hostname); err != nil || len(jobs) != 0 {
						t.Fatal("scheduled interrupted job", jobs, err)
					}
					if err := run(prepare); err != nil {
						t.Fatal("lost existing receipt during drain", err)
					}
					// Only the runners remember the targets. Restore the peer to
					// before the reservation itself.
					job, err := peer.store.HAForName(ctx, inst.Name)
					var binding haBinding
					if err != nil || json.Unmarshal([]byte(job.Payload), &binding) != nil {
						t.Fatal(job, err)
					}
					peer.store = newServiceTestStoreAt(t, filepath.Join(t.TempDir(), "empty.db"))
					binding.Request.Action = "precopy-reserve"
					for _, action := range []string{"probe", "reserve", "allocate", "configure", "link", "ready", "synced", "check"} {
						binding.Round = &vmrunner.HARoundRequest{Action: action, ID: uuid.NewString(), Set: binding.Request.Set}
						if _, err := peer.applyPeerHA(ctx, binding); err == nil || !strings.Contains(err.Error(), "missing HA peer reservation") {
							t.Fatal(action, err)
						}
					}
					abort := "ha abort " + id + " --round 0 --request-id " + uuid.NewString()
					for i, wantPurges := range []int32{3, 6, 6} {
						if err := a.store.InterruptHA(ctx); err != nil {
							t.Fatal(err)
						}
						if err := run(abort); (err != nil) != (i == 0) || !lostAbort.Load() || purges.Load() != wantPurges {
							t.Fatal(i, err, purges.Load())
						}
						if op, err := a.store.HAOperation(ctx, id); err != nil || op.RoundData != "" || (op.Step == "aborted") != (i > 0) {
							t.Fatal(op, err)
						}
						if _, err := peer.store.HAOperation(ctx, id); !errors.Is(err, sql.ErrNoRows) {
							t.Fatal("recreated peer reservation", err)
						}
					}
					return
				}
				if fail == "precopy-stop" {
					defer close(resume)
					finished := make(chan error, 1)
					go func() { finished <- run(prepare) }()
					select {
					case <-firstPlan:
					case err := <-finished:
						t.Fatal("did not reach reservation", err)
					}
					stopped := make(chan struct{})
					go func() {
						a.acquireWithStop(inst.Name, true, inst.ID)()
						close(stopped)
					}()
					select {
					case <-stopped:
					case <-time.After(3 * time.Second):
						t.Fatal("stop blocked behind runner")
					}
					if err := <-finished; !errors.Is(err, context.Canceled) {
						t.Fatal("reservation not canceled", err)
					}
					if op, err := a.store.HAForName(ctx, inst.Name); err != nil || op.Phase != "recovery_required" {
						t.Fatal("canceled reservation lost its fence", op, err)
					}
					return
				}
				if fail == "precopy-ssh" {
					peer := apps[0]
					if err := run(prepare); err == nil {
						t.Fatal("missing SSH reply accepted")
					}
					if job, err := peer.store.HAForName(ctx, inst.Name); err != nil || job.ID != id || job.Phase != "running" {
						t.Fatal("peer did not persist reservation", job, err)
					}
					rollback := filepath.Join(t.TempDir(), "before-abort.db")
					for i, path := range []string{peerDB, ownerDB} {
						app := apps[i]
						if err := app.store.Close(); err != nil {
							t.Fatal(err)
						}
						if app == a {
							data, err := os.ReadFile(path)
							if err != nil {
								t.Fatal(err)
							}
							if err := os.WriteFile(rollback, data, 0600); err != nil {
								t.Fatal(err)
							}
						}
						app.store = newServiceTestStoreAt(t, path)
						if err := app.store.InterruptHA(ctx); err != nil {
							t.Fatal(err)
						}
					}
					// This ID belongs to a different VM on the peer only.
					foreign := store.HAOperation{HAEnableRequest: store.HAEnableRequest{ID: uuid.NewString(), Actor: "node:b", Name: "other", InstanceID: uuid.NewString(), Source: "b", Target: "a", Topology: h.Digest()}, ResourceID: uuid.NewString(), Action: "enable", Generation: 1}
					if err := peer.store.BeginHAStandby(ctx, foreign, store.HAStandbyIdentity{CIDR: "172.28.238.0/30", MAC: "02:fc:aa:bb:cc:ef", BackupSeries: foreign.InstanceID}); err != nil {
						t.Fatal(err)
					}
					abort := "ha abort " + id + " --round 0 --request-id "
					original := a.store
					a.store = newServiceTestStoreAt(t, filepath.Join(t.TempDir(), "missing.db"))
					if err := a.store.CreateInstance(ctx, inst); err != nil {
						t.Fatal(err)
					}
					if run(abort+foreign.ID) == nil || peerAbort.Load() != nil || peer.store.CheckHAFence(ctx, inst.Name) == nil {
						t.Fatal("missing source job allowed abort")
					}
					a.store = original
					for range 2 {
						if err := run(abort + foreign.ID); err != nil {
							t.Fatal(err)
						}
						for _, app := range apps[:2] {
							if op, err := app.store.HAOperation(ctx, id); err != nil || op.Phase != "aborted" || app.store.CheckHAFence(ctx, inst.Name) != nil {
								t.Fatal(op, err)
							}
						}
						if got, err := peer.store.HAForName(ctx, foreign.Name); err != nil || got.ID != foreign.ID || got.Phase != "pending" {
							t.Fatal("foreign operation changed", got, err)
						}
					}
					if err := peer.store.CreateInstance(ctx, inst); err != nil {
						t.Fatal("standby network still reserved", err)
					}
					// Restore the source to before the abort. The peer runner still
					// has its tombstone, even when its SQLite job is lost too.
					a.store = newServiceTestStoreAt(t, rollback)
					if err := a.store.InterruptHA(ctx); err != nil {
						t.Fatal(err)
					}
					peer.store = newServiceTestStoreAt(t, filepath.Join(t.TempDir(), "empty.db"))
					if peerAbort.Load() == nil || a.store.CheckHAFence(ctx, inst.Name) == nil {
						t.Fatal("missing rollback preconditions")
					}
					if err := run(abort + uuid.NewString()); err != nil || a.store.CheckHAFence(ctx, inst.Name) != nil {
						t.Fatal("new client ID after rollback", err)
					}
					return
				}
				if err := run(prepare); err == nil || !lostReserve.Load() {
					t.Fatal("missing peer reply", err)
				}
				if op, err := a.store.HAForName(ctx, "db"); err != nil || op.Phase != "recovery_required" {
					t.Fatal(op, err)
				}
				abort := "ha abort " + id + " --round 0 --request-id " + uuid.NewString()
				if err := run(abort); err == nil || !lostAbort.Load() {
					t.Fatal("wrong abort receipt", err)
				}
				if op, err := a.store.HAForName(ctx, "db"); err != nil || op.Step != "aborting" {
					t.Fatal(op, err)
				}
				for range 2 {
					if err := a.store.InterruptHA(ctx); err != nil {
						t.Fatal(err)
					}
					if err := run(abort); err != nil {
						t.Fatal(err)
					}
					if op, err := a.store.HAOperation(ctx, id); err != nil || op.Phase != "aborted" {
						t.Fatal(op, err)
					}
				}
				return
			}
			if fail == "collision" {
				other := inst
				other.ID, other.Name = uuid.NewString(), "other"
				other.RootFSPath = filepath.Join(a.cfg.InstancesDir(), other.Name, "disk/rootfs.img")
				writeSparseServiceTestFile(t, other.RootFSPath, other.RootFSSizeBytes)
				if err := a.store.CreateInstance(ctx, other); err != nil {
					t.Fatal(err)
				}
				loser := make(chan error, 1)
				go func() {
					_, err := a.changeHA(ctx, "ops", strings.Fields("ha enable other --to a --request-id "+id))
					loser <- err
				}()
				select {
				case <-firstPlan:
				case err := <-loser:
					t.Fatal("second VM did not reach planning", err)
				}
				_, err := a.changeHA(ctx, "ops", strings.Fields("ha enable db --to a --request-id "+id))
				close(resume)
				if rejected := <-loser; err != nil || rejected == nil || !strings.Contains(rejected.Error(), "already bound") {
					t.Fatal(err, rejected)
				}
				if backups, err := a.provisioner.ListBackups(ctx, other.Name); err != nil || len(backups) != 0 {
					t.Fatal("losing request created a backup", backups, err)
				}
				return
			}
			var inherited string
			if fail == "" {
				old, err := a.provisioner.CreateBackup(ctx, inst.Name)
				if err != nil {
					t.Fatal(err)
				}
				inherited = old.ID
			}
			args := strings.Fields("ha enable db --to a --request-id " + id)
			op, err := a.changeHA(ctx, "ops", args)
			if allocationTest {
				current, readErr := a.store.HAForName(ctx, inst.Name)
				if err == nil || readErr != nil || current.Step != "reserved" || current.Phase != "recovery_required" || allocations[lostNode].Load() == nil || configurations.Load() != 0 {
					t.Fatal("missing allocation interruption", current, err, readErr)
				}
				standby, readErr := apps[0].store.HAForName(ctx, inst.Name)
				if readErr != nil || lostNode == 0 && (standby.Step != "reserved" || standby.Phase != "recovery_required") || lostNode != 0 && standby.Step != "allocated" {
					t.Fatal("unexpected standby allocation receipt", standby, readErr)
				}
				if fail == "allocate-last" {
					if err := apps[0].store.InterruptHA(ctx); err != nil {
						t.Fatal(err)
					}
				}
				var changed haBinding
				if err := json.Unmarshal([]byte(current.Payload), &changed); err != nil {
					t.Fatal(err)
				}
				changed.Request.Action = "allocate"
				changed.Request.Set.Nodes[2].Port--
				before := applies.Load()
				if _, err := a.callHA(ctx, 0, changed); err == nil || applies.Load() != before {
					t.Fatal("standby accepted changed witness placement", err)
				}
				replay, err := a.changeHA(ctx, "ops", args)
				peer, readErr := apps[0].store.HAForName(ctx, inst.Name)
				if readErr != nil || reservations.Load() != 3 {
					t.Fatal("repeated reservation", readErr, reservations.Load())
				}
				if fail == "allocate-reboot" {
					if err == nil || peer.Phase != "recovery_required" || configurations.Load() != 0 {
						t.Fatal("accepted changed allocation boot", peer, err)
					}
					return
				}
				if err != nil || replay.Step != "owned" || peer.Step != "standby" || configurations.Load() != 3 || boots.Load() != 1 {
					t.Fatal("allocation recovery", replay, peer, err)
				}
				return
			}
			if fail == "reject-placement-legacy" {
				current, readErr := a.store.HAForName(ctx, inst.Name)
				if err == nil || readErr != nil || current.Phase != "recovery_required" || effects.Load() != 1 {
					t.Fatal("accepted legacy cancellation", current, err, readErr)
				}
				return
			}
			if fail == "lost-placement" || fail == "reject-placement" {
				if effects.Load() != 1 || fail == "lost-placement" && (err != nil || !lostReserve.Load() || op.Step != "owned") || fail == "reject-placement" && (err == nil || boots.Load() != 0) {
					t.Fatal(op.Step, err, effects.Load())
				}
				if fail == "reject-placement" {
					for _, host := range apps[:2] {
						failed, e := host.store.HAOperation(ctx, id)
						if e != nil || failed.Phase != "failed" || host.store.CheckHAFence(ctx, inst.Name) != nil {
							t.Fatal("rejection stranded binding", failed, e)
						}
					}
					before := applies.Load()
					if replay, _ := a.changeHA(ctx, "ops", args); replay != op || applies.Load() != before {
						t.Fatal("replayed rejected request", replay)
					}
					args[len(args)-1] = uuid.NewString()
					if next, e := a.changeHA(ctx, "ops", args); e != nil || next.Step != "owned" || next.ResourceID == op.ResourceID {
						t.Fatal("fresh enable blocked", next, e)
					}
				}
				return
			}
			if fail == "restore" || fail == "disable-cancel" {
				if err != nil {
					t.Fatal(err)
				}
				if fail == "disable-cancel" {
					rejectRestore.Store(&id)
				}
				disable := strings.Fields("ha disable db --pool local --generation 1 --request-id " + uuid.NewString())
				for range 2 {
					if _, err := a.changeHA(ctx, "ops", disable); err == nil {
						t.Fatal("uncertain disable reported success")
					}
				}
				if current, err := a.store.HAForName(ctx, inst.Name); err != nil || current.Step != "returning" || current.Phase != "recovery_required" || effects.Load() != 1 {
					t.Fatal(current, err, effects.Load())
				}
				if peer, err := apps[0].store.HAForName(ctx, inst.Name); err != nil || (peer.ID == id) != (fail == "disable-cancel") {
					t.Fatal(peer, err)
				}
				return
			}
			if strings.HasPrefix(fail, "old-") {
				missing := "lacks witness-first initialization"
				if strings.HasPrefix(fail, "old-pool-") {
					missing = "lacks pool admission"
				}
				if err == nil || !strings.Contains(err.Error(), missing) || applies.Load() != 0 {
					t.Fatal("legacy runner not rejected before apply", err, applies.Load())
				}
				if backups, err := a.provisioner.ListBackups(ctx, inst.Name); err != nil || len(backups) != 0 {
					t.Fatal("legacy runner created a backup", backups, err)
				}
				for _, app := range apps[:2] {
					if _, err := app.store.HAOperation(ctx, id); !errors.Is(err, sql.ErrNoRows) {
						t.Fatal("legacy runner bound request", err)
					}
					if reservation, err := app.store.HAReservation(ctx, inst.Name); err != nil || reservation != "" {
						t.Fatal("legacy runner reserved name", reservation, err)
					}
				}
				// Retry the same ID after upgrade, then race a downgrade at reserve.
				upgraded.Store(true)
				op, err = a.changeHA(ctx, "ops", args)
				if err == nil || !strings.Contains(err.Error(), missing) {
					t.Fatal("missing capability not rejected at reserve", err)
				}
			}
			if fail != "" && err == nil || fail == "" && err != nil {
				t.Fatal(err)
			}
			replay, err := a.changeHA(ctx, "ops", strings.Fields("ha enable db --to a --request-id "+id))
			wantBoots := int32(1)
			if fail != "" && fail != "bootstrap" && fail != "copy" && fail != "standby" {
				wantBoots = 0
			}
			if err != nil || boots.Load() != wantBoots {
				t.Fatal(replay, err, boots.Load())
			}
			if backups, err := a.provisioner.ListBackups(ctx, inst.Name); err != nil || len(backups) != 0 && (len(backups) != 1 || backups[0].ID != inherited) {
				t.Fatal("enable created a local backup", backups, err)
			}
			if fail != "" {
				if replay.Phase != "recovery_required" || a.store.CheckHAFence(ctx, inst.Name) == nil {
					t.Fatal(replay)
				}
				return
			}
			if replay.Step != "owned" {
				t.Fatal(replay)
			}
			peer, err := apps[0].store.HAForName(ctx, inst.Name)
			if err != nil || peer.Step != "standby" {
				t.Fatal(peer, err)
			}
			// Two boot reconciliations can share a generation. A stale sender
			// must not consume the current reservation or reach the runner.
			var stale haBinding
			if err := json.Unmarshal([]byte(peer.Payload), &stale); err != nil {
				t.Fatal(err)
			}
			stale.Previous, stale.Request.OperationID = uuid.NewString(), uuid.NewString()
			for _, action := range []string{"standby-preflight", "switch-preflight", "switch-check", "recover-reserve", "disable-reserve", "recover-up", "down"} {
				stale.Request.Action = action
				if _, err := a.callHA(ctx, 0, stale); err == nil {
					t.Fatal("accepted stale predecessor", action)
				}
				if current, err := apps[0].store.HAForName(ctx, inst.Name); err != nil || current != peer {
					t.Fatal("stale request consumed standby", current, err)
				}
			}
			// Reject after the read-only preflight, but before the peer's
			// first durable write. Both old receipts must still be usable.
			if err := os.MkdirAll(apps[0].cfg.InstancesDir(), 0700); err != nil {
				t.Fatal(err)
			}
			rejected, err := a.changeHA(ctx, "ops", strings.Fields("ha switch db --to a --generation 1 --request-id "+uuid.NewString()))
			if err == nil || rejected.Phase != "failed" || checks.Load() != 2 {
				t.Fatal("expected explicit rejection", rejected, err, checks.Load())
			}
			if current, err := a.store.HAForName(ctx, inst.Name); err != nil || current != replay {
				t.Fatal("rejection changed owner", current, err)
			}
			backupBlocked.Store(true)
			for _, change := range []string{"disable db --pool local", "switch db --to a"} {
				if strings.HasPrefix(change, "switch") {
					running := inst
					running.State, running.FirecrackerPID = model.StateReady, os.Getpid()
					if err := a.store.UpdateInstance(ctx, running); err != nil {
						t.Fatal(err)
					}
				}
				request := uuid.NewString()
				if _, err := a.changeHA(ctx, "ops", strings.Fields("ha "+change+" --generation 1 --request-id "+request)); err == nil || !strings.Contains(err.Error(), "backup-check") {
					t.Fatal("expected blocked owner backup", change, err)
				}
				if _, err := a.store.HAOperation(ctx, request); err == nil {
					t.Fatal("blocked handoff bound request", change)
				}
				if current, err := apps[0].store.HAForName(ctx, inst.Name); err != nil || current != peer {
					t.Fatal("blocked handoff reserved standby", current, err)
				}
			}
			if current, err := a.store.GetInstance(ctx, inst.Name); err != nil || current.State != model.StateReady || current.FirecrackerPID != os.Getpid() {
				t.Fatal("blocked switch touched guest", current.State, current.FirecrackerPID, err)
			}
			if err := a.store.UpdateInstance(ctx, inst); err != nil {
				t.Fatal(err)
			}
			backupBlocked.Store(false)
			for _, change := range []string{"switch db --to a", "disable db --pool local", "recover db"} {
				if change == "recover db" {
					boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
					if err != nil {
						t.Fatal(err)
					}
					inst.State, inst.FirecrackerPID = model.StateReady, os.Getpid()
					inst.StartRequestID, inst.StartBootID = uuid.NewString(), strings.TrimSpace(string(boot))
					if err := a.store.UpdateInstance(ctx, inst); err != nil {
						t.Fatal(err)
					}
					if _, err := a.changeHA(ctx, "ops", strings.Fields("ha recover db --generation 1 --request-id "+uuid.NewString())); err == nil || reconciles.Load() != 0 {
						t.Fatal("recovery touched a potentially live VM", err)
					}
					// A host reboot left the previous boot's runtime in the journal.
					inst.StartBootID = uuid.NewString()
					if err := a.store.UpdateInstance(ctx, inst); err != nil {
						t.Fatal(err)
					}
				}
				t.Run("takeover-before-"+strings.Fields(change)[0], func(t *testing.T) {
					// Hold the second data-peer RPC after preflight and local intent,
					// but before the standby can commit the reservation.
					dial := a.migrationDial
					defer func() { a.migrationDial = dial }()
					ready, resume := make(chan struct{}), make(chan struct{})
					var calls int
					a.migrationDial = func(ctx context.Context, network, address string) (net.Conn, error) {
						if address == h.Data[0].Address {
							calls++
							if calls == 2 {
								close(ready)
								<-resume
							}
						}
						return dial(ctx, network, address)
					}
					request := uuid.NewString()
					done := make(chan error, 1)
					go func() {
						_, err := a.changeHA(ctx, "ops", strings.Fields("ha "+change+" --generation 1 --request-id "+request))
						done <- err
					}()
					select {
					case <-ready:
					case err := <-done:
						t.Fatal("never reached reservation", err)
					}
					takeover := uuid.NewString()
					fromStandby.Store(true)
					_, prepareErr := apps[0].cmdHATakeover(ctx, "ops", commandRequest{args: strings.Fields("ha takeover db --prepare --generation 1 --request-id " + takeover)})
					fromStandby.Store(false)
					close(resume)
					if err := <-done; prepareErr != nil || err == nil || effects.Load() != 0 {
						t.Fatal("expected takeover only", prepareErr, err, effects.Load())
					}
					if failed, err := a.store.HAOperation(ctx, request); err != nil || failed.Phase != "failed" {
						t.Fatal("owner request not retired", failed, err)
					}
					if _, err := apps[0].cmdHATakeover(ctx, "ops", commandRequest{args: strings.Fields("ha takeover db --cancel " + takeover)}); err != nil {
						t.Fatal(err)
					}
					if current, err := a.store.HAForName(ctx, inst.Name); err != nil || current != replay {
						t.Fatal("owner changed", current, err)
					}
					if current, err := apps[0].store.HAForName(ctx, inst.Name); err != nil || current != peer {
						t.Fatal("standby changed", current, err)
					}
				})
			}
			if current, err := a.store.GetInstance(ctx, inst.Name); err != nil || current.State != model.StateReady || current.FirecrackerPID != inst.FirecrackerPID || reconciles.Load() != 0 {
				t.Fatal("rejected recovery changed runtime", current.State, current.FirecrackerPID, reconciles.Load(), err)
			}
			op, err = a.changeHA(ctx, "ops", strings.Fields("ha recover db --generation 1 --request-id "+uuid.NewString()))
			if err != nil || op.Step != "owned" || reconciles.Load() != 1 {
				t.Fatal(op, err, reconciles.Load())
			}
			// Simulate the owner journal left by an older release with an enable backup.
			db, err := sql.Open("sqlite", ownerDB)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if _, err := db.ExecContext(ctx, `UPDATE ha_operations SET payload=json_set(payload,'$.backup',?) WHERE id=?`, inherited, op.ID); err != nil {
				t.Fatal(err)
			}
			prior := op.ID
			rejectRestore.Store(&prior)
			disable := strings.Fields("ha disable db --pool local --generation 1 --request-id " + uuid.NewString())
			for range 2 {
				if failed, err := a.changeHA(ctx, "ops", disable); err == nil || failed.Phase != "failed" {
					t.Fatal("expected rejected restore", failed, err)
				}
			}
			for _, app := range apps[:2] {
				if current, err := app.store.HAForName(ctx, inst.Name); err != nil || current.ID != prior || current.Phase != "completed" {
					t.Fatal("reservation not released", current, err)
				}
			}
			rejectRestore.Store(nil)
			op, err = a.changeHA(ctx, "ops", strings.Fields("ha disable db --pool local --generation 1 --request-id "+uuid.NewString()))
			if err != nil || op.Step != "retired" {
				t.Fatal(op, err)
			}
			var retired haBinding
			if json.Unmarshal([]byte(op.Payload), &retired) != nil || retired.Backup != inherited {
				t.Fatal("missing legacy backup in retired journal")
			}
			purge := strings.Fields("ha purge " + op.ResourceID + " --generation 1 --request-id " + uuid.NewString())
			if err := os.Truncate(inst.RootFSPath, inst.RootFSSizeBytes*2); err != nil {
				t.Fatal(err)
			}
			if _, err := a.changeHA(ctx, "ops", purge); err == nil {
				t.Fatal("purged despite changed root")
			}
			writeSparseServiceTestFile(t, inst.RootFSPath, inst.RootFSSizeBytes)
			// Let indexing finish, then fail the published backup's verification.
			verificationErr := errors.New("backup no longer read-only")
			checkReadonly := storage.RequireReadonly
			storage.RequireReadonly = func(ctx context.Context, path string) error {
				if _, err := os.Stat(filepath.Join(filepath.Dir(path), "manifest.json")); err == nil && filepath.Base(filepath.Dir(path)) != inherited {
					return verificationErr
				}
				return checkReadonly(ctx, path)
			}
			_, err = a.changeHA(ctx, "ops", purge)
			storage.RequireReadonly = checkReadonly
			if !errors.Is(err, verificationErr) || purges.Load() != 0 {
				t.Fatal("expected verification failure before any purge action", err, purges.Load())
			}
			if failed, err := a.store.HAOperation(ctx, purge[len(purge)-1]); err != nil || failed.Phase != "failed" || failed.Step != "retired" {
				t.Fatal("purge did not stop at retirement", failed, err)
			} else if json.Unmarshal([]byte(failed.Payload), &retired) != nil || retired.Backup == "" || retired.Backup == inherited {
				t.Fatal("purge did not persist a fresh backup ID")
			}
			purge[len(purge)-1] = uuid.NewString()
			op, err = a.changeHA(ctx, "ops", purge)
			if err != nil || op.Step != "purged" || purges.Load() != 3 {
				t.Fatal(op, err, purges.Load())
			}
			if backups, err := a.provisioner.ListBackups(ctx, inst.Name); err != nil || len(backups) != 3 {
				t.Fatal("expected one backup per purge attempt", backups, err)
			}
			for _, app := range apps[:2] {
				if err := app.store.CheckHAFence(ctx, inst.Name); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestHAPurgeRequiresDetachedDisk(t *testing.T) {
	q := vmrunner.HARequest{Set: vmrunner.HASet{Sizes: []int64{4096, 8192}}, Disks: []vmrunner.HADisk{
		{ID: "root", Attached: true, Block: vmrunner.BlockVolume{SizeBytes: 4096}},
		{ID: "db", Block: vmrunner.BlockVolume{SizeBytes: 8192}},
	}}
	volumes := []provision.VolumeInfo{{ID: "root", SizeBytes: 4096}, {ID: "db", SizeBytes: 8192}}
	if err := checkHADisks(q, volumes); err != nil {
		t.Fatal(err)
	}
	if checkHADisks(q, volumes[:1]) == nil {
		t.Fatal("missing detached disk accepted")
	}
	volumes[1].ID = "other"
	if checkHADisks(q, volumes) == nil {
		t.Fatal("different disk of same size accepted")
	}
}
