package service

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	gssh "github.com/gliderlabs/ssh"
	"github.com/google/uuid"
	"srv/internal/config"
	"srv/internal/model"
	"srv/internal/offsite"
	"srv/internal/provision"
	"srv/internal/store"
	"srv/internal/vmrunner"
)

func testHAReplicaReport(alias string, promised int64) vmrunner.PoolReport {
	return vmrunner.PoolReport{Measured: time.Now(), Aliases: map[string]string{alias: "resolved"},
		Groups: map[string]vmrunner.VGCapacity{"resolved": {UUID: "GrOuP1-0000-1111-2222-3333-4444-555555", Extent: 1, TotalExtents: 100, FreeExtents: 50}},
		Pools:  map[string]vmrunner.PoolObservation{"resolved": {Unit: 1, Budget: vmrunner.PoolBudget{Promised: promised, Limiting: "vg", VGLeft: 50 - promised, Remaining: 50 - promised}}}}
}

func TestHAStopInterruptsOnlyMatchingBackup(t *testing.T) {
	a := App{cfg: loadServiceTestConfig(t, nil), store: newServiceTestStore(t)}
	a.cfg.HA = &config.HA{}
	vm := serviceTestInstance("guest", model.StateReady, time.Now())
	if err := a.store.CreateInstance(t.Context(), vm); err != nil {
		t.Fatal(err)
	}
	unlock := a.lockInstance(vm.Name)
	work, done := a.interruptibleHAWork(t.Context(), vm)
	if _, err := a.cmdStop(t.Context(), model.Actor{UserLogin: "other"}, []string{"stop", vm.Name}, outputFormatJSON); err == nil || work.Err() != nil {
		t.Fatal("unauthorized stop affected backup", err, work.Err())
	}
	stopped := make(chan struct{})
	go func() {
		a.acquireWithStop(vm.Name, true, vm.ID)()
		close(stopped)
	}()
	select {
	case <-work.Done():
	case <-time.After(3 * time.Second):
		unlock()
		t.Fatal("stop waited for the instance lock before interrupting the upload")
	}
	done()
	// The waiting stop must also cover registration after its signal, but
	// never a different VM with the same name.
	work, done = a.interruptibleHAWork(t.Context(), vm)
	if work.Err() != context.Canceled {
		t.Error("missed queued stop")
	}
	done()
	vm.ID = uuid.NewString()
	work, done = a.interruptibleHAWork(t.Context(), vm)
	if work.Err() != nil {
		t.Error("stop affected replacement")
	}
	done()
	unlock()
	<-stopped
}

func TestBackupScheduleHALivePolicy(t *testing.T) {
	var p offsite.Assignment
	p.Config.FreezeCommand = []string{"/helper", "--ha-v1"}
	if err := haLivePolicyError(p); err == nil || !strings.Contains(err.Error(), "freeze: true") {
		t.Fatal("missing opt-in", err)
	}
	p.Freeze = true
	if err := haLivePolicyError(p); err != nil {
		t.Fatal(err)
	}
	for _, argv := range [][]string{nil, {"--ha-v1"}, {"/helper", "--ha-v1-extra"}, {"/helper", "run --ha-v1"}} {
		p.Config.FreezeCommand = argv
		if err := haLivePolicyError(p); err == nil || !strings.Contains(err.Error(), "--ha-v1") {
			t.Fatal("accepted incompatible hook", argv, err)
		}
	}
}

func TestBackupScheduleHAWindow(t *testing.T) {
	t.Run("stopped policy", func(t *testing.T) { testBackupScheduleHA(t, false) })
	t.Run("live policy while stopped", func(t *testing.T) { testBackupScheduleHA(t, true) })
}

func testBackupScheduleHA(t *testing.T, freeze bool) {
	ctx := t.Context()
	dir := t.TempDir()
	s, err := offsite.Open(offsite.Config{Directory: dir})
	if err != nil {
		t.Fatal(err)
	}
	id, err := s.Initialize(ctx)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "stores.json")
	if err := os.WriteFile(path, []byte(fmt.Sprintf(`{"s":{"directory":%q,"store_id":%q,"freeze_command":["/bin/false","--ha-v1"]}}`, dir, id)), 0600); err != nil {
		t.Fatal(err)
	}
	policy := fmt.Sprintf(`{"default":"daily","policies":{"daily":{"store":"s","every_hours":24,"keep_days":30,"restore_test_days":7,"freeze":%t}}}`, freeze)
	if err := os.WriteFile(filepath.Join(filepath.Dir(path), "backup-policies.json"), []byte(policy), 0600); err != nil {
		t.Fatal(err)
	}
	plan, err := offsite.ReadSchedule(path)
	if err != nil {
		t.Fatal(err)
	}
	vm := serviceTestInstance("guest", model.StateStopped, time.Now())
	vm.ID, vm.RootFSSizeBytes = uuid.NewString(), 512
	p, err := plan.Resolve(path, vm.Name)
	if err != nil {
		t.Fatal(err)
	}
	var captures, probes, liveProbes atomic.Int32
	var promised atomic.Int64
	var stopped atomic.Bool
	streaming, abort := make(chan struct{}), make(chan struct{})
	h := &config.HA{ManagementNodeID: "manager", Data: [2]config.HANode{{Name: "a", Pool: "one"}, {Name: "b", Pool: "two"}}}
	host := func(name string) *App {
		a := &App{store: newServiceTestStore(t), cfg: loadServiceTestConfig(t, nil), log: slog.Default()}
		t.Cleanup(a.backupJobs.shutdown)
		a.cfg.Hostname, a.cfg.AdminUsers = name, []string{"admin"}
		a.cfg.HA = h
		a.migrationDial = (&net.Dialer{}).DialContext
		node := 0
		if name == "b" {
			node = 1
		}
		a.cfg.VMRunnerSocketPath = serviceTestColdRunner(t, func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/vm/pool-report-v1":
				_ = json.NewEncoder(w).Encode(testHAReplicaReport(h.Data[node].Pool, promised.Load()))
				return
			case "/vm/start-result":
				result := vmrunner.StartResponse{Outcome: vmrunner.StartRunning, PID: os.Getpid()}
				if stopped.Load() {
					result = vmrunner.StartResponse{Outcome: vmrunner.StartAbsent}
				}
				_ = json.NewEncoder(w).Encode(result)
				return
			case "/vm/stop":
				stopped.Store(true)
				w.WriteHeader(http.StatusNoContent)
				return
			case "/network/cleanup-v2":
				w.WriteHeader(http.StatusNoContent)
				return
			case "/vm/ha-backup-live-v1":
				var probe vmrunner.HALiveBackup
				if json.NewDecoder(r.Body).Decode(&probe) != nil || probe.ManifestID != "" || probe.Owner.PID != os.Getpid() || probe.SeriesID != vm.ID || probe.StoreID != id || probe.PolicyHash != p.Hash {
					t.Error("expected read-only owner probe", probe)
					http.Error(w, "invalid probe", http.StatusBadRequest)
					return
				}
				if unlock := a.acquireInstance(vm.Name, false); unlock != nil {
					unlock()
					t.Error("live maintenance without lock")
				}
				liveProbes.Add(1)
				_, _ = io.WriteString(w, probe.JobID)
				return
			}
			var b struct {
				Nonce string
				Probe bool
			}
			if r.URL.Path != "/vm/ha-backup-v1" || json.NewDecoder(r.Body).Decode(&b) != nil {
				t.Error(r.URL.Path)
				return
			}
			if unlock := a.acquireInstance(vm.Name, false); unlock != nil {
				unlock()
				t.Error("capture or maintenance without lock")
			}
			if b.Probe {
				probes.Add(1)
			} else if captures.Add(1) == 1 && !freeze {
				_, _ = io.WriteString(w, strings.Repeat("R", 256))
				w.(http.Flusher).Flush()
				close(streaming)
				<-abort
				return // Truncate the disk and omit the final nonce.
			} else {
				_, _ = io.WriteString(w, strings.Repeat("R", 512))
			}
			_, _ = io.WriteString(w, b.Nonce)
		})
		a.cfg.NetHelperSocketPath = a.cfg.VMRunnerSocketPath
		a.provisioner, err = provision.New(a.cfg, a.log, a.store)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	a, b := host("a"), host("b")
	for i, peer := range []*App{a, b} {
		testHAPeer(t, &h.Data[i], func(s gssh.Session) {
			var req haBinding
			if json.NewDecoder(s).Decode(&req) != nil || req.Request.Action != "replica-check" {
				t.Error("unexpected backup peer request")
				return
			}
			res, err := peer.applyPeerHA(s.Context(), req)
			if err != nil {
				_ = s.Exit(1)
				return
			}
			_ = json.NewEncoder(s).Encode(res)
		})
	}
	status := func(app *App) []scheduleRow {
		t.Helper()
		r, err := app.showBackupSchedule(ctx, path, false, outputFormatJSON)
		var report struct{ Instances []scheduleRow }
		if err != nil || json.Unmarshal([]byte(r.stdout), &report) != nil {
			t.Fatal(r, err)
		}
		return report.Instances
	}
	if err := a.store.CreateInstance(ctx, vm); err != nil {
		t.Fatal(err)
	}
	if err := a.store.UpdateRootFS(ctx, &vm, model.RootFSBinding{Pool: "thin", Token: uuid.NewString()}, "", vm.RootFSSizeBytes); err != nil {
		t.Fatal(err)
	}
	checkOwner := func(step string, scheduled bool) {
		t.Helper()
		got, ok, err := a.scheduleOwner(ctx, vm)
		if err != nil || got.Step != step || ok != scheduled {
			t.Fatalf("schedule owner: step=%q scheduled=%v err=%v; want %q, %v", got.Step, ok, err, step, scheduled)
		}
	}
	checkOwner("", true)
	op, _, err := a.store.BeginHAEnable(ctx, store.HAEnableRequest{ID: uuid.NewString(), Actor: "admin", Name: vm.Name, InstanceID: vm.ID, Source: "a", Target: "b", Topology: a.cfg.HA.Digest()})
	if err != nil {
		t.Fatal(err)
	}
	c := json.RawMessage(fmt.Sprintf(`{"name":%q,"instance_id":%q,"root_bytes":512,"backup_series":%q,"boot":{"backup_policy":%q}}`, vm.Name, vm.ID, vm.ID, p.Hash))
	q := vmrunner.HARequest{Name: vm.Name, InstanceID: vm.ID, Generation: op.Generation, Set: vmrunner.HASet{ResourceID: op.ResourceID, Topology: op.Topology, ConfigHash: fmt.Sprintf("%x", sha256.Sum256(c)), Sizes: []int64{512}}, Disks: []vmrunner.HADisk{{ID: vmrunner.RootClaimID(vm.ID), Attached: true, Block: vmrunner.BlockVolume{SizeBytes: 512}}}}
	if err := b.store.BeginHAStandby(ctx, op, store.HAStandbyIdentity{CIDR: vm.NetworkCIDR, MAC: vm.GuestMAC, BackupSeries: vm.BackupSeries()}); err != nil {
		t.Fatal(err)
	}
	advance := func(app *App, op store.HAOperation, steps ...string) store.HAOperation {
		t.Helper()
		q.Generation, q.OperationID = op.Generation, op.ID
		payload, err := json.Marshal(haBinding{Config: c, Request: q})
		if err != nil {
			t.Fatal(err)
		}
		for _, step := range steps {
			phase := "running"
			if step == "owned" || step == "standby" {
				phase = "completed"
			}
			op, err = app.store.AdvanceHA(ctx, op, step, phase, string(payload))
			if err != nil {
				t.Fatal(err)
			}
		}
		return op
	}
	peer := advance(b, op, "reserved", "allocated", "configured", "ready", "standby")
	op = advance(a, op, "reserved", "allocated", "configured", "ready", "bootstrap", "synced", "copied", "owned")
	checkOwner("owned", true)
	promised.Store(40)
	if err := a.checkHAReplica(ctx, q); err == nil {
		t.Fatal("peer holds project 90% usage")
	}
	promised.Store(39)
	if err := a.checkHAReplica(ctx, q); err != nil {
		t.Fatal(err)
	}
	slot := p.Slot(time.Now())
	if freeze {
		// Only a manual direct stream is allowed while this owner is stopped.
		s, err := offsite.Open(p.Config)
		if err != nil {
			t.Fatal(err)
		}
		unlock := a.lockInstance(vm.Name)
		manual, err := a.provisioner.CreateOffsite(ctx, vm, nil, s, id, offsite.CreateOptions{})
		unlock()
		if err != nil || manual.Slot != 0 {
			t.Fatal(manual, err)
		}
		if err := a.backupTick(ctx, path); err != nil {
			t.Fatal(err)
		}
		if run := a.backupSchedule.get(vm.ID); run.slot != 0 || !strings.Contains(run.problem, "running owner") {
			t.Fatal("stopped owner filled live slot", run)
		}
		if latest, tested, err := s.SeriesStatus(ctx, vm.ID); err != nil || latest.ID != manual.ID || tested.IsZero() || captures.Load() != 1 {
			t.Fatal("expected only a drill of the manual backup", latest, tested, err)
		}
		before := probes.Load()
		if err := a.backupTick(ctx, path); err != nil || probes.Load() != before {
			t.Fatal("repeated expensive probe of unchanged blocked slot", err)
		}
		prev := a.backupSchedule.get(vm.ID)
		prev.blockedSlot -= 86400
		a.backupSchedule.set(vm.ID, prev)
		if err := a.backupTick(ctx, path); err != nil || probes.Load() == before {
			t.Fatal("backoff hid a new slot", err)
		}
		// Model a matching publication from a previous running owner.
		key := "manifests/" + manual.ID + ".json"
		data, err := s.Get(ctx, key, 1<<20)
		var manifest map[string]json.RawMessage
		if err != nil || json.Unmarshal(data, &manifest) != nil {
			t.Fatal("cannot read manual backup", err)
		}
		manifest["slot"], _ = json.Marshal(slot)
		manifest["policy_hash"], _ = json.Marshal(p.Hash)
		data, err = json.Marshal(manifest)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Put(ctx, key, data); err != nil {
			t.Fatal(err)
		}
		// An unresolved journal overrides backoff, even if a new capture
		// would be forbidden. No daemon restart or guest hook is needed.
		manual.Slot, manual.PolicyHash = slot, p.Hash
		pub := struct {
			StoreID, JobID, SHA256 string
			Manifest               offsite.Info
		}{id, uuid.NewString(), fmt.Sprintf("%x", sha256.Sum256(data)), manual}
		body, _ := json.Marshal(pub)
		journal, _ := json.Marshal(map[string]any{"Publication": pub, "Checksum": fmt.Sprintf("%x", sha256.Sum256(body))})
		scope := uuid.NewSHA1(uuid.NameSpaceOID, []byte(id+":"+vm.BackupSeries())).String()
		if err := os.MkdirAll(a.cfg.StateDir(), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(a.cfg.StateDir(), "ha-publish-"+scope+".json"), journal, 0600); err != nil {
			t.Fatal(err)
		}
		if err := a.backupTick(ctx, path); err != nil {
			t.Fatal(err)
		}
		if run := a.backupSchedule.get(vm.ID); run.slot != slot || run.problem != "" || captures.Load() != 1 || liveProbes.Load() != 0 || a.provisioner.HAPublicationPending(id, vm.BackupSeries()) {
			t.Fatal("did not recognize live slot while stopped", run)
		}
		return
	}
	var published string
	// Repeat with the same slot already published. Pending ticks evict the
	// local schedule, so only the shared store can prevent a second capture.
	for cycle := range 2 {
		running := vm
		running.State, running.FirecrackerPID = model.StateReady, os.Getpid()
		running.StartRequestID, running.StartBootID = uuid.NewString(), uuid.NewString()
		stopped.Store(false)
		if err := a.store.UpdateInstance(ctx, running); err != nil {
			t.Fatal(err)
		}
		before, attempts := probes.Load(), captures.Load()
		checkDeferred := func() {
			t.Helper()
			jobs, checks := len(a.backupJobs.jobs), liveProbes.Load()
			if err := a.backupTick(ctx, path); err != nil {
				t.Fatal(err)
			}
			if probes.Load() != before || captures.Load() != attempts {
				t.Fatal("running owner used stopped path", op.Step, op.Phase, captures.Load(), probes.Load())
			}
			if op.Phase != "completed" && (len(a.backupJobs.jobs) != jobs || liveProbes.Load() != checks || a.backupSchedule.get(vm.ID) != (scheduledRun{})) {
				t.Fatal("scheduled pending owner", op.Step, op.Phase)
			}
			if history, err := s.List(ctx, vm.Name); err != nil || len(history) != cycle || cycle == 1 && history[0].ID != published {
				t.Fatal("changed published slot", op.Step, op.Phase, history, err)
			}
			rows := status(a)
			a.haMonitor.backups = a.readHABackups(ctx, path)
			if len(b.readHABackups(ctx, path)) != 0 {
				t.Fatal("standby must not report backup coverage")
			}
			if op.Phase != "completed" {
				if len(rows) != 0 {
					t.Fatal("pending owner visible", op.Step, op.Phase, rows)
				}
			} else if len(rows) != 1 || cycle == 0 && !strings.Contains(rows[0].Problem, "freeze: true") || cycle == 1 && rows[0].Problem != "" {
				t.Fatal(rows)
			}
			// Visibility continues during rejoin even though capture is fenced.
			counts := map[string]int{}
			a.haMonitor.backupIssues(op, &running, counts, time.Now())
			if counts["backup_unknown"] != 0 || counts["backup_due"] != 1-cycle || counts["maintenance_required"] != 1-cycle || counts["restore_test_due"] != 1-cycle {
				t.Fatal(cycle, counts)
			}
		}
		checkDeferred()
		q.OperationID = uuid.NewString()
		payload, err := json.Marshal(haBinding{Config: c, Request: q, LiveRejoin: &liveRejoin{
			Version: 1, Owner: vmrunner.HALiveOwner{RequestID: running.StartRequestID, BootID: running.StartBootID, PID: running.FirecrackerPID, Ticks: 99},
			Boots: [3]string{running.StartBootID, uuid.NewString(), uuid.NewString()},
		}})
		if err != nil {
			t.Fatal(err)
		}
		op, err = a.store.BeginHARejoin(ctx, op, q.OperationID, "admin", "a", string(payload))
		if err != nil {
			t.Fatal(err)
		}
		checkDeferred()
		op, err = a.store.MarkHAIsolated(ctx, op)
		if err != nil {
			t.Fatal(err)
		}
		checkDeferred()
		op, err = a.store.MarkHAConnecting(ctx, op)
		if err != nil {
			t.Fatal(err)
		}
		checkDeferred()
		if err := a.store.InterruptHA(ctx); err != nil {
			t.Fatal(err)
		}
		op.Phase = "recovery_required"
		checkDeferred()
		op, err = a.store.CompleteHARejoin(ctx, op, "owned")
		if err != nil {
			t.Fatal(err)
		}
		peer, err = b.store.BeginHARejoin(ctx, peer, q.OperationID, "admin", "a", string(payload))
		if err == nil {
			peer, err = b.store.MarkHAIsolated(ctx, peer)
		}
		if err == nil {
			peer, err = b.store.CompleteHARejoin(ctx, peer, "standby")
		}
		if err != nil {
			t.Fatal(err)
		}
		checkDeferred()
		if liveProbes.Load() == 0 || cycle == 1 && a.backupSchedule.get(vm.ID).slot != slot {
			t.Fatal("did not check shared slot on live owner", a.backupSchedule.get(vm.ID))
		}
		if got, err := a.provisioner.Stop(ctx, vm.Name); err != nil || got.State != model.StateStopped || !stopped.Load() {
			t.Fatal("explicit stop", got.State, err)
		}
		if cycle == 0 {
			done := make(chan error, 1)
			go func() { done <- a.backupTick(ctx, path) }()
			select {
			case <-streaming:
			case err := <-done:
				t.Fatal("capture never started", err, a.backupSchedule.get(vm.ID))
			}
			for _, command := range []string{"ha switch guest --to b", "ha rejoin guest"} {
				args := strings.Fields(fmt.Sprintf("%s --generation %d --request-id %s", command, op.Generation, uuid.NewString()))
				if _, err := a.cmdHA(ctx, model.Actor{UserLogin: "admin"}, commandRequest{args: args}); err == nil || err.Error() != "instance_busy" {
					t.Error(command, err)
				}
			}
			close(abort)
			if err := <-done; err != nil || a.backupSchedule.get(vm.ID).problem == "" {
				t.Fatal("expected failed capture", err, a.backupSchedule.get(vm.ID))
			}
			s, err = offsite.Open(p.Config)
			if err != nil {
				t.Fatal(err)
			}
			if history, err := s.List(ctx, vm.Name); err != nil || len(history) != 0 {
				t.Fatal("published interrupted capture", history, err)
			}
		}
		if err := a.backupTick(ctx, path); err != nil {
			t.Fatal(err)
		}
		if run := a.backupSchedule.get(vm.ID); run.problem != "" || run.slot != slot || captures.Load() != 2 || cycle == 0 && probes.Load()-before < 2 {
			t.Fatal(run, captures.Load(), probes.Load())
		}
		history, err := s.List(ctx, vm.Name)
		if err != nil || len(history) != 1 || history[0].Slot != slot || cycle == 1 && history[0].ID != published {
			t.Fatal("expected one publication of due slot", slot, history, err)
		}
		published = history[0].ID
	}
	if _, last, err := s.SeriesStatus(ctx, vm.ID); err != nil || last.IsZero() {
		t.Fatal(last, err)
	}
	switchID := uuid.NewString()
	op, _, err = a.store.BeginHATransition(ctx, op, switchID, "admin", "switch")
	if err != nil {
		t.Fatal(err)
	}
	peer, _, err = b.store.BeginHATransition(ctx, peer, switchID, "admin", "switch")
	if err != nil {
		t.Fatal(err)
	}
	peer = advance(b, peer, "prepared")
	// The original LV claim is local to a, not part of the handoff.
	vm.RootFSBinding = model.RootFSBinding{}
	if err := b.store.MaterializeHA(ctx, peer, vm, store.VMPolicy{}); err != nil {
		t.Fatal(err)
	}
	checkSkipped := func(app *App) {
		t.Helper()
		before := probes.Load()
		if err := app.backupTick(ctx, path); err != nil || len(status(app)) != 0 || probes.Load() != before || app.backupSchedule.get(vm.ID) != (scheduledRun{}) {
			t.Fatal("scheduled a standby or pending switch", app.cfg.Hostname, err)
		}
	}
	checkSkipped(a)
	checkSkipped(b)
	q.Set.Source = 1
	advance(a, op, "releasing", "released", "standby")
	advance(b, peer, "acquiring", "owned")
	checkOwner("standby", false)
	checkSkipped(a)
	// The new host has no local cache, but the previous owner filled this slot.
	vm.State = model.StateReady
	if err := b.store.UpdateInstance(ctx, vm); err != nil {
		t.Fatal(err)
	}
	if rows := status(b); len(rows) != 1 || rows[0].Problem != "" || !rows[0].Next.After(time.Now()) {
		t.Fatal(rows)
	}
	vm.State = model.StateStopped
	if err := b.store.UpdateInstance(ctx, vm); err != nil {
		t.Fatal(err)
	}
	before := probes.Load()
	if err := b.backupTick(ctx, path); err != nil {
		t.Fatal(err)
	}
	if run := b.backupSchedule.get(vm.ID); run.problem != "" || run.slot != p.Slot(time.Now()) || probes.Load() <= before || captures.Load() != 2 {
		t.Fatal("new owner failed to resume the shared slot", run, captures.Load(), probes.Load())
	}
	// Age the original generation past retention in this unencrypted store.
	// Its restore receipt must be replaced before the new owner can expire it.
	old, tested, err := s.SeriesStatus(ctx, vm.ID)
	if err != nil || old.ID == "" || tested.IsZero() {
		t.Fatal(old, tested, err)
	}
	key := "manifests/" + old.ID + ".json"
	data, err := s.Get(ctx, key, 1<<20)
	var manifest map[string]json.RawMessage
	if err != nil || json.Unmarshal(data, &manifest) != nil {
		t.Fatal("cannot read first backup", err)
	}
	past := time.Now().UTC().AddDate(0, 0, -31)
	manifest["created_at"], _ = json.Marshal(past)
	manifest["slot"], _ = json.Marshal(p.Slot(past))
	data, err = json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Put(ctx, key, data); err != nil {
		t.Fatal(err)
	}
	// Publish the replacement without running owner maintenance yet.
	if err := b.runScheduled(ctx, path, vm, p, time.Now(), &scheduledRun{}); err != nil {
		t.Fatal(err)
	}
	checkSkipped(a)
	replacement, proof, err := s.SeriesStatus(ctx, vm.ID)
	if err != nil || replacement.ID == old.ID || !proof.Equal(tested) {
		t.Fatal("standby changed restore proof", replacement, proof, err)
	}
	if history, err := s.List(ctx, vm.Name); err != nil || len(history) != 2 {
		t.Fatal("standby pruned expired generation", history, err)
	}
	vm.State, vm.FirecrackerPID = model.StateReady, os.Getpid()
	vm.StartRequestID, vm.StartBootID = uuid.NewString(), uuid.NewString()
	if err := b.store.UpdateInstance(ctx, vm); err != nil {
		t.Fatal(err)
	}
	if rows := status(b); len(rows) != 1 || !rows[0].TestedBackup.Equal(past) || !rows[0].Last.Equal(replacement.CreatedAt) {
		t.Fatal("latest upload is not the tested generation", rows)
	}
	// The slot is present but its portable metadata fails the restore drill.
	// Repair it and retry maintenance without scheduling another capture.
	key = "manifests/" + replacement.ID + ".json"
	good, err := s.Get(ctx, key, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	bad := strings.Replace(string(good), `"version":6`, `"version":-1`, 1)
	if bad == string(good) {
		t.Fatal("missing portable VM metadata")
	}
	if err := s.Put(ctx, key, []byte(bad)); err != nil {
		t.Fatal(err)
	}
	if err := b.backupTick(ctx, path); err != nil {
		t.Fatal(err)
	}
	failed := b.backupSchedule.get(vm.ID)
	if failed.slot != slot || !strings.Contains(failed.problem, "restore-test") {
		t.Fatal("missing failed restore test", failed)
	}
	if history, err := s.List(ctx, vm.Name); err != nil || len(history) != 2 {
		t.Fatal("pruned after failed restore test", history, err)
	}
	if err := s.Put(ctx, key, good); err != nil {
		t.Fatal(err)
	}
	b.backupSchedule.invalidate(id)
	before = liveProbes.Load()
	if err := b.backupTick(ctx, path); err != nil {
		t.Fatal(err)
	}
	latest, drill, err := s.SeriesStatus(ctx, vm.ID)
	if err != nil || !drill.After(tested) || latest.ID != replacement.ID || captures.Load() != 3 || liveProbes.Load()-before < 3 || b.backupSchedule.get(vm.ID).job != failed.job {
		t.Fatal("missing replacement restore test", latest, drill, err, b.backupSchedule.get(vm.ID))
	}
	if history, err := s.List(ctx, vm.Name); err != nil || len(history) != 1 || history[0].ID != latest.ID {
		t.Fatal("new owner did not expire old generation", history, err)
	}
}
