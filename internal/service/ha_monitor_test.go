package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"srv/internal/config"
	"srv/internal/model"
	"srv/internal/provision"
	"srv/internal/store"
	"srv/internal/vmrunner"
)

func TestHAHealth(t *testing.T) {
	h := &config.HA{Data: [2]config.HANode{{Name: "a"}, {Name: "b"}}}
	a := App{cfg: config.Config{HA: h, Hostname: "b"}}
	op := store.HAOperation{HAEnableRequest: store.HAEnableRequest{ID: "private", Source: "b", Target: "a", Topology: h.Digest(), InstanceID: "vm"}, Generation: 2, Phase: "completed", Step: "owned", ResourceID: "r", Payload: `{"request":{"set":{"source":1,"resource_id":"r","sizes":[1,2]}}}`}
	base := time.Unix(1700000000, 0)
	r := vmrunner.HAResource{Name: "srv-r", Role: "Primary", Suspended: "no", Connections: map[int]string{0: "Connected", 2: "Connected"}, PeerRoles: map[int]string{0: "Secondary", 2: "Secondary"}}
	for _, n := range []int{1, 0} {
		r.Volumes = append(r.Volumes, vmrunner.HAVolume{Number: n, Disk: "UpToDate", Quorum: "yes", Peers: map[int]vmrunner.HAPeerVolume{0: {Disk: "UpToDate", Replication: "Established"}, 2: {Disk: "Diskless", Replication: "Established"}}, OutOfSyncKiB: map[int]uint64{0: 0, 2: 999}})
	}
	proof := vmrunner.HAReceipt{Step: "owned", CurrentBoot: true, FenceOK: true, Generation: 2, InstanceID: "vm", Source: 1, Topology: op.Topology}
	proof.OperationHash = sha256.Sum256([]byte(op.ID))
	read := func(seconds int, want ...string) haHealth {
		t.Helper()
		now := base.Add(time.Duration(seconds) * time.Second)
		inv := haObservation{ObservedAt: now, Resources: []vmrunner.HAResource{r}, receipts: map[string]vmrunner.HAReceipt{"r": proof}}
		got := a.localHealth(op, inv, now)
		a.haMonitor.observe(op, inv, &got, now)
		slices.Sort(got.Issues)
		slices.Sort(want)
		if !slices.Equal(got.Issues, want) {
			t.Fatalf("at %ds: got %+v, want %v", seconds, got, want)
		}
		return got
	}
	read(0)
	proof.BackupPhase, proof.BackupStarted, proof.BackupReserveBytes = "streaming", base.Add(-37*time.Second), 8192
	if h := read(0); h.BackupPhase != "streaming" || h.BackupSeconds == nil || *h.BackupSeconds != 37 || h.Reserve == nil || *h.Reserve != 8192 {
		t.Fatal(h)
	}
	proof.BackupPhase, proof.BackupStarted, proof.BackupReserveBytes = "", time.Time{}, 0
	proof.BackupBlocked = true
	read(0, "backup_recovery")
	proof.BackupBlocked = false
	proof.ReferenceUnknown = true
	read(0, "inventory_unavailable")
	proof.ReferenceUnknown = false
	standby := op
	standby.Source, standby.Target = "a", "b"
	standby.Payload = `{"request":{"operation_id":"previous","set":{"source":0,"resource_id":"r","sizes":[1,2]}}}`
	for _, tc := range []struct{ action, phase, step, id string }{
		{"takeover", "awaiting_proof", "prepared", "previous"},
		{"switch", "running", "released", op.ID},
	} {
		standby.Action, standby.Phase, standby.Step = tc.action, tc.phase, tc.step
		secondary, receipt := r, proof
		secondary.Role, receipt.Source, receipt.Step = "Secondary", 0, "standby"
		receipt.OperationHash = sha256.Sum256([]byte(tc.id))
		inv := haObservation{ObservedAt: base, Resources: []vmrunner.HAResource{secondary}, receipts: map[string]vmrunner.HAReceipt{"r": receipt}}
		if got := a.localHealth(standby, inv, base); len(got.Issues) != 0 {
			t.Fatalf("%s: %+v", tc.action, got)
		}
	}
	for _, tc := range []struct{ action, step string }{{"enable", "staging"}, {"disable", "retired"}} {
		standby.Action, standby.Step = tc.action, tc.step
		if got := a.localHealth(standby, haObservation{ObservedAt: base}, base); len(got.Issues) != 0 {
			t.Fatalf("%s: %+v", tc.step, got)
		}
	}
	for _, action := range []string{"recover", "rejoin"} {
		op.Action, op.ID = action, "earlier"
		read(0, "receipt_conflict")
	}
	op.ID = "private"
	r.Connections[2] = "StandAlone"
	read(1, "witness_missing")
	r.Connections[2] = "Connected"
	proof.Generation = 1
	r.PeerRoles[0] = "Primary"
	r.Suspended = "quorum"
	r.Volumes[0].Quorum = "no"
	read(2, "receipt_conflict", "role_conflict", "io_suspended", "no_quorum")
	r.Suspended, r.PeerRoles[0], r.Volumes[0].Quorum = "no", "Secondary", "yes"
	op.Action, op.Phase, op.Step = "rejoin", "running", "connecting"
	proof.Generation, proof.Step = 2, "isolated"
	r.Role = "Secondary"
	read(2, "role_conflict")
	r.Role = "Primary"
	for _, v := range r.Volumes {
		v.Peers[0] = vmrunner.HAPeerVolume{Disk: "Inconsistent", Replication: "SyncSource"}
		v.OutOfSyncKiB[0] = 4096
	}
	read(3, "data_missing")
	r.Volumes[1].OutOfSyncKiB[0] = 8192
	read(60, "data_missing")
	r.Volumes[1].OutOfSyncKiB[0] = 4096
	r.Volumes[0].OutOfSyncKiB[0] = 100
	got := read(123, "data_missing")
	if got.Age != 121 || got.Idle != 0 || *got.Volumes[0].Idle != 120 || *got.Volumes[1].Idle != 0 {
		t.Fatal(got)
	}
	r.Volumes[1].Peers[0] = vmrunner.HAPeerVolume{Disk: "UpToDate", Replication: "PausedSyncT"}
	delete(r.Volumes[1].OutOfSyncKiB, 0)
	got = read(130, "wrong_direction", "data_missing", "incomplete")
	if got.Volumes[0].RemainingKiB != "unknown" || got.Volumes[0].Idle != nil {
		t.Fatal(got)
	}
	stale := haObservation{ObservedAt: base.Add(130 * time.Second), Resources: []vmrunner.HAResource{r}}
	now := base.Add(161 * time.Second)
	got = a.localHealth(op, stale, now)
	a.haMonitor.observe(op, stale, &got, now)
	if got.Role != "unknown" || got.Volumes != nil || *got.InventoryAge != 38 || got.Idle != 38 || !slices.Equal(got.Issues, []string{"inventory_unavailable"}) {
		t.Fatal(got)
	}
}

func TestHAMetricsInventoryFailure(t *testing.T) {
	var logs bytes.Buffer
	a := App{cfg: loadServiceTestConfig(t, nil), store: newServiceTestStore(t), log: slog.New(slog.NewTextHandler(&logs, nil))}
	a.cfg.Hostname = "a"
	a.cfg.HA = &config.HA{Data: [2]config.HANode{{Name: "a", Pool: "fast"}, {Name: "b"}}}
	a.cfg.VMRunnerSocketPath = serviceTestColdRunner(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/vm/ha-inventory-v1" {
			t.Error(r.URL.Path)
		}
		_ = json.NewEncoder(w).Encode(vmrunner.HAInventory{Version: "9.2.21", AllocationUnit: 4096, FreeBytes: 8192, UsedMinors: []int{}, UsedPorts: []int{}, Resources: []vmrunner.HAResource{
			{Name: "srv-foreign", Role: "Primary", Suspended: "yes"},
			{Name: "srv-26f8d031-3ef4-45a9-a5c0-205a0310c121", Role: "Primary", Suspended: "quorum", Volumes: []vmrunner.HAVolume{{Quorum: "no"}}},
		}})
	})
	handler := a.metricsHandler()
	scrape := func() string {
		t.Helper()
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
		body := w.Body.String()
		if w.Code != 200 || !strings.Contains(body, "srv_migration_precopy_jobs ") || !strings.Contains(body, "srv_ha_inventory_last_success_timestamp_seconds ") || strings.Contains(body, "private") || strings.Contains(body, "secret") {
			t.Fatal(w.Code, body)
		}
		return body
	}
	a.sampleHAInventory(t.Context())
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if inv := a.localHAInventory(canceled, ""); inv.Error == "" {
		t.Fatal("expected canceled peer read to fail")
	}
	body := scrape()
	for _, want := range []string{"srv_ha_pool_free_bytes 8192", `srv_ha_resources{reason="unbound_resource"} 1`, `srv_ha_resources{reason="io_suspended"} 1`, `srv_ha_resources{reason="no_quorum"} 1`, `srv_ha_resources{reason="receipt_missing"} 1`} {
		if !strings.Contains(body, want) || strings.Contains(body, "26f8d031") {
			t.Fatal(body)
		}
	}
	good := a.cfg.VMRunnerSocketPath
	a.cfg.VMRunnerSocketPath = serviceTestColdRunner(t, func(w http.ResponseWriter, r *http.Request) { http.Error(w, `{"error":"secret runner dump"}`, 500) })
	_, _ = a.haBindingStatus(t.Context(), commandRequest{}, store.HAOperation{Phase: "completed", Step: "owned"}, "ready")
	if body := scrape(); !strings.Contains(body, "srv_ha_inventory_up 1") {
		t.Fatal(body)
	}
	// A complete success/failure pair between scrapes must retain the success.
	bad := a.cfg.VMRunnerSocketPath
	a.cfg.VMRunnerSocketPath = good
	a.sampleHAInventory(t.Context())
	last := a.haMonitor.inventory.ObservedAt
	a.cfg.VMRunnerSocketPath = bad
	a.sampleHAInventory(t.Context())
	a.cfg.VMRunnerSocketPath = good
	a.localHAInventory(t.Context(), "")
	if last.IsZero() || a.haMonitor.lastInventory != last {
		t.Fatal(last, a.haMonitor.lastInventory)
	}
	if body := scrape(); strings.Contains(body, "srv_ha_pool_free_bytes") || !strings.Contains(body, "srv_ha_inventory_up 0") || !strings.Contains(body, fmt.Sprintf("srv_ha_inventory_last_success_timestamp_seconds %d", last.Unix())) {
		t.Fatal(body)
	}
	if strings.Contains(logs.String(), "secret") {
		t.Fatal(logs.String())
	}
}

func TestHAMetricsDoNotOccupyVMWorkers(t *testing.T) {
	a := App{cfg: loadServiceTestConfig(t, nil), store: newServiceTestStore(t), log: slog.Default()}
	a.cfg.Hostname = "a"
	a.cfg.HA = &config.HA{Data: [2]config.HANode{{Name: "a", Pool: "fast"}, {Name: "b"}}}
	var calls atomic.Int32
	ready := make(chan struct{})
	a.cfg.VMRunnerSocketPath = serviceTestColdRunner(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 8 {
			close(ready)
		}
		select {
		case <-ready:
		case <-r.Context().Done():
			return
		}
		if r.URL.Path == "/vm/ha-inventory-v1" {
			http.Error(w, "failed", 500)
			return
		}
		fmt.Fprint(w, `{"cpu_usage_usec":10,"memory_current_bytes":600,"memory_limit_bytes":700}`)
	})
	var err error
	a.provisioner, err = provision.New(a.cfg, a.log, a.store)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 8 {
		name := fmt.Sprintf("vm%d", i)
		if err := a.store.CreateInstance(t.Context(), model.Instance{ID: name, Name: name, State: model.StateReady, FirecrackerPID: 100 + i}); err != nil {
			t.Fatal(err)
		}
	}
	m, err := a.collectMetrics(t.Context())
	if err != nil || calls.Load() != 8 || len(m["vm_memory_current_bytes"]) != 8 || !slices.Equal(m["ha_inventory_up"], []string{" 0"}) {
		t.Fatal(err, m)
	}
}

func haMetricsOwner(t *testing.T) (*App, model.Instance, store.HAOperation) {
	t.Helper()
	ctx := t.Context()
	a := App{cfg: loadServiceTestConfig(t, nil), store: newServiceTestStore(t), log: slog.Default()}
	a.cfg.Hostname = "a"
	a.cfg.HA = &config.HA{Data: [2]config.HANode{{Name: "a", Pool: "fast"}, {Name: "b"}}}
	if err := os.MkdirAll(a.cfg.StateDir(), 0700); err != nil {
		t.Fatal(err)
	}
	vm := serviceTestInstance("db", model.StateStopped, time.Now())
	vm.ID = uuid.NewString()
	if err := a.store.CreateInstance(ctx, vm); err != nil {
		t.Fatal(err)
	}
	op, _, err := a.store.BeginHAEnable(ctx, store.HAEnableRequest{ID: uuid.NewString(), Actor: "ops", InstanceID: vm.ID, Name: vm.Name, Source: "a", Target: "b", Topology: a.cfg.HA.Digest()})
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []string{"reserved", "allocated", "configured", "ready", "bootstrap", "synced", "copied", "owned"} {
		phase := "running"
		if step == "owned" {
			phase = "completed"
		}
		op, err = a.store.AdvanceHA(ctx, op, step, phase, `{}`)
		if err != nil {
			t.Fatal(err)
		}
	}
	return &a, vm, op
}

func TestHAMetricsBindingTransition(t *testing.T) {
	ctx := t.Context()
	a, _, owner := haMetricsOwner(t)
	resource := owner.ResourceID
	started, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	a.cfg.VMRunnerSocketPath = serviceTestColdRunner(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			close(started)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		_ = json.NewEncoder(w).Encode(vmrunner.HAInventory{Version: "9.2.21", AllocationUnit: 4096, UsedMinors: []int{}, UsedPorts: []int{},
			Resources: []vmrunner.HAResource{{Name: "srv-" + resource, Role: "Primary", Suspended: "quorum", Volumes: []vmrunner.HAVolume{{Quorum: "no"}}}},
			Receipts:  map[string]vmrunner.HAReceipt{resource: {Step: "owned", Generation: owner.Generation}}})
	})
	done := make(chan struct{})
	go func() {
		a.sampleHAInventory(ctx)
		close(done)
	}()
	select {
	case <-started:
	case <-done:
		t.Fatal("missing inventory request")
	}
	op, _, err := a.store.BeginHATransition(ctx, owner, uuid.NewString(), "ops", "switch")
	if err != nil {
		t.Fatal(err)
	}
	advance := func(steps ...string) {
		t.Helper()
		payload := fmt.Sprintf(`{"request":{"set":{"source":1,"resource_id":%q,"sizes":[1]}}}`, resource)
		for i, step := range steps {
			phase := "running"
			if i == len(steps)-1 {
				phase = "completed"
			}
			op, err = a.store.AdvanceHA(ctx, op, step, phase, payload)
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	advance("releasing", "released", "standby")
	close(release)
	<-done
	check := func(want ...string) metricFamilies {
		t.Helper()
		m := a.haMetrics(ctx, nil)
		for _, reason := range append(want, "io_suspended", "no_quorum") {
			if !slices.Contains(m["ha_resources"], `{reason="`+reason+`"} 1`) {
				t.Fatal(reason, m)
			}
		}
		return m
	}
	unknown := func() metricFamilies {
		t.Helper()
		m := check("inventory_unavailable")
		for _, reason := range []string{"role_conflict", "receipt_conflict", "unbound_resource"} {
			if strings.Contains(fmt.Sprint(m), reason) {
				t.Fatal(m)
			}
		}
		return m
	}
	if m := unknown(); !slices.Equal(m["ha_bindings"], []string{`{role="unknown"} 1`}) {
		t.Fatal(m)
	}
	a.sampleHAInventory(ctx)
	check("role_conflict", "receipt_conflict")
	op, _, err = a.store.BeginHAFollowup(ctx, resource, op.Generation, uuid.NewString(), "ops", "disable")
	if err != nil {
		t.Fatal(err)
	}
	advance("down", "retired")
	unknown()
	a.sampleHAInventory(ctx)
	check("unbound_resource")
	if calls.Load() != 3 {
		t.Fatal(calls.Load())
	}
}

func TestHABackupMonitorMetrics(t *testing.T) {
	ctx := t.Context()
	a, vm, op := haMetricsOwner(t)
	var calls atomic.Int32
	a.cfg.VMRunnerSocketPath = serviceTestColdRunner(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/vm/ha-inventory-v1" {
			t.Error(r.URL.Path)
		}
		_ = json.NewEncoder(w).Encode(vmrunner.HAInventory{Version: "9.2.21", AllocationUnit: 4096, FreeBytes: 8192, UsedMinors: []int{}, UsedPorts: []int{}, Resources: []vmrunner.HAResource{},
			Receipts: map[string]vmrunner.HAReceipt{op.ResourceID: {BackupPhase: "cleanup_pending", BackupReserveBytes: 4096}}})
	})
	now := time.Now()
	issues := haFullScanIssues("rootfs: expired parent; volume-private: expired parent; secret: index limit exceeded; using parts; disk: unknown secret")
	a.haMonitor.backups = map[string]haBackup{op.ID: {checked: now, next: now.Add(time.Hour), testDue: now.Add(time.Hour), last: now.Add(-time.Hour), fullScans: issues}}
	a.sampleHAInventory(ctx)
	m := a.haMetrics(ctx, []model.Instance{vm})
	if calls.Load() != 1 || !slices.Equal(m["ha_backup_min_reserve_bytes"], []string{" 4096"}) || len(m["ha_backup_max_age_seconds"]) != 1 || len(m["ha_tested_backup_max_age_seconds"]) != 0 {
		t.Fatal(calls.Load(), m)
	}
	for _, reason := range []string{"backup_cleanup_pending", "backup_full_scan_expired_parent", "backup_full_scan_index_limit", "backup_full_scan_other"} {
		if !slices.Contains(m["ha_resources"], `{reason="`+reason+`"} 1`) {
			t.Fatal(reason, m)
		}
	}
	if body := fmt.Sprint(m); strings.Contains(body, "secret") || strings.Contains(body, "private") {
		t.Fatal(body)
	}
	if err := os.WriteFile(filepath.Join(a.cfg.StateDir(), "ha-publish-broken.json"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	m = a.haMetrics(ctx, []model.Instance{vm})
	if len(m["ha_backup_max_age_seconds"]) != 0 || strings.Contains(fmt.Sprint(m), "backup_full_scan_") || !slices.Contains(m["ha_resources"], `{reason="backup_journal_unavailable"} 1`) {
		t.Fatal(m)
	}
}

func TestHABackupMonitorConfirmation(t *testing.T) {
	now := time.Unix(1700000000, 0)
	a := App{cfg: config.Config{Hostname: "owner"}}
	op := store.HAOperation{HAEnableRequest: store.HAEnableRequest{ID: "a", Source: "owner"}, Phase: "completed", Step: "owned"}
	b := haBackup{checked: now, last: now.Add(-time.Hour), next: now.Add(time.Hour), testDue: now.Add(time.Hour), testedBackup: now.Add(-24 * time.Hour)}
	read := func(at time.Time, publishing bool) haHealth {
		a.haMonitor.backups = map[string]haBackup{"a": b}
		var h haHealth
		a.backupHealth(op, &model.Instance{}, &h, at, publishing)
		return h
	}
	b.fullScans = haFullScanIssues("")
	if h := read(now.Add(6*time.Minute), false); h.BackupAge == nil || *h.BackupAge != 3960 || h.TestedAge == nil || *h.TestedAge != 86760 || len(h.BackupIssues) != 0 {
		t.Fatal(h)
	}
	b.fullScans = haFullScanIssues("rootfs: no parent")
	if h := read(now, true); h.BackupAge != nil || !slices.Equal(h.BackupIssues, []string{"backup_publication_pending"}) {
		t.Fatal(h)
	}
	if h := read(now.Add(6*time.Minute+1), false); h.BackupAge != nil || !slices.Equal(h.BackupIssues, []string{"backup_unknown"}) {
		t.Fatal(h)
	}
	b.last = now.Add(time.Second)
	if h := read(now, false); h.BackupAge != nil || !slices.Equal(h.BackupIssues, []string{"backup_unknown"}) {
		t.Fatal(h)
	}
}

func TestHABackupFreshness(t *testing.T) {
	now := time.Unix(1700000000, 0)
	m := haMonitor{backups: map[string]haBackup{"a": {checked: now, next: now.Add(time.Hour), testDue: now}}}
	for _, tc := range []struct {
		id     string
		delta  time.Duration
		reason string
	}{{"a", 0, "restore_test_due"}, {"a", 7 * time.Minute, "backup_unknown"}, {"b", 0, "backup_unknown"}} {
		counts := map[string]int{}
		m.backupIssues(store.HAOperation{HAEnableRequest: store.HAEnableRequest{ID: tc.id}}, &model.Instance{State: model.StateReady}, counts, now.Add(tc.delta))
		if len(counts) != 1 || counts[tc.reason] != 1 {
			t.Fatal(tc, counts)
		}
	}
	a := App{cfg: config.Config{Hostname: "owner"}}
	a.haMonitor.backups = map[string]haBackup{"a": {checked: now, next: now, testDue: now.Add(time.Hour), live: true, testedBackup: now.Add(-48 * time.Hour)}}
	op := store.HAOperation{HAEnableRequest: store.HAEnableRequest{ID: "a", Source: "owner"}, Phase: "completed", Step: "owned"}
	for _, state := range []string{model.StateReady, model.StateStopped} {
		var h haHealth
		a.backupHealth(op, &model.Instance{State: state}, &h, now, false)
		if h.TestedAge == nil || *h.TestedAge != 172800 || len(h.Issues) != 0 || !slices.Contains(h.BackupIssues, "backup_due") || slices.Contains(h.BackupIssues, "maintenance_required") || slices.Contains(h.BackupIssues, "live_guest_required") != (state == model.StateStopped) {
			t.Fatal(state, h)
		}
	}
	var unknown haHealth
	a.backupHealth(op, nil, &unknown, now, true)
	if unknown.BackupPhase != "publishing" || !slices.Contains(unknown.BackupIssues, "backup_publication_pending") || !slices.Contains(unknown.BackupIssues, "backup_unknown") {
		t.Fatal(unknown)
	}
}
