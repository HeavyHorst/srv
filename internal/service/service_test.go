package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	gssh "github.com/gliderlabs/ssh"
	gossh "golang.org/x/crypto/ssh"
	"hegel.dev/go/hegel"

	"srv/internal/config"
	"srv/internal/model"
	"srv/internal/nethelper"
	"srv/internal/provision"
	"srv/internal/store"
	"srv/internal/vmrunner"
)

var ansiRe = regexp.MustCompile(`\x1b\[[0-9;]*m`)

func TestStopSaveStateCommand(t *testing.T) {
	for _, tc := range []struct {
		flag, cold  string
		save, cache bool
	}{
		{},
		{flag: "--save-state", save: true},
		{flag: "--cache-state", cache: true},
		// Cold storage takes the disk right after the stop, so RAM is not saved.
		{flag: "--cache-state", cold: "true"},
		{flag: "--save-state", cold: "true", save: true},
	} {
		t.Run(tc.flag+tc.cold, func(t *testing.T) {
			save := tc.save
			var logs bytes.Buffer
			ctx := context.Background()
			st := newServiceTestStore(t)
			inst := serviceTestInstance("saved-orb", model.StateReady, time.Now().UTC())
			inst.Kind = model.KindOrb
			inst.StartRequestID, inst.StartBootID, inst.FirecrackerPID = "start-attempt", "host-boot", os.Getpid()
			if err := st.CreateInstance(ctx, inst); err != nil {
				t.Fatal(err)
			}
			dir, err := os.MkdirTemp("", "srv-ram-cli-")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			socket := filepath.Join(dir, "helper.sock")
			ln, err := net.Listen("unix", socket)
			if err != nil {
				t.Fatal(err)
			}
			server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/vm/start-result":
					_ = json.NewEncoder(w).Encode(vmrunner.StartResponse{Outcome: vmrunner.StartRunning, PID: os.Getpid()})
				case "/vm/stop", "/vm/stop-state-v1":
					var req vmrunner.StopRequest
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
						t.Error(err)
					}
					if req.SaveState != save || req.CacheState != tc.cache || req.InstanceID != inst.ID || (r.URL.Path == "/vm/stop-state-v1") != save {
						t.Errorf("wrong stop contract: %s %+v", r.URL.Path, req)
					}
					w.WriteHeader(http.StatusNoContent)
				case "/network/cleanup-v2":
					w.WriteHeader(http.StatusNoContent)
				case "/vm/cold-disk-v1":
					http.Error(w, "fixture has no cold store", 500)
				default:
					t.Errorf("unexpected operation: %s", r.URL.Path)
					http.Error(w, "unexpected", 500)
				}
			})}
			go server.Serve(ln)
			t.Cleanup(func() { _ = server.Close() })
			cfg := loadServiceTestConfig(t, nil)
			cfg.VMRunnerSocketPath, cfg.NetHelperSocketPath = socket, socket
			if tc.cold != "" {
				cfg.ColdStorageHost, cfg.ColdStorageAfterStop = "storage.example", true
			}
			app := &App{cfg: cfg, store: st, log: slog.New(slog.NewTextHandler(&logs, nil))}
			app.provisioner, err = provision.New(cfg, app.log, st)
			if err != nil {
				t.Fatal(err)
			}
			args := []string{"stop", inst.Name}
			if tc.flag != "" {
				args = append(args, tc.flag)
			}
			result, err := app.dispatch(ctx, model.Actor{UserLogin: inst.CreatedByUser}, commandRequest{args: args})
			if err != nil || result.exitCode != 0 {
				t.Fatalf("stop: %+v %v", result, err)
			}
			got, err := st.GetInstance(ctx, inst.Name)
			if err != nil || got.State != model.StateStopped || got.FirecrackerPID != 0 {
				t.Fatalf("stop state: %+v %v", got, err)
			}
			// The fixture has no cold store, so an attempted offload logs its failure.
			if wantOffload := tc.cold != "" && !save; strings.Contains(logs.String(), "cold disk offload after stop failed") != wantOffload {
				t.Fatalf("cold offload attempted = %v, want %v: %s", !wantOffload, wantOffload, logs.String())
			}
		})
	}
}

func TestNewRejectsUnsupportedStorageBeforeWritingState(t *testing.T) {
	cfg := loadServiceTestConfig(t, nil)
	dir := cfg.DataDirAbs()
	if err := ensureBtrfsSubvolume(dir); err == nil {
		t.Skip("fixture already is a supported btrfs subvolume")
	}
	_, err := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err == nil || !strings.Contains(err.Error(), "btrfs-only") {
		t.Fatalf("unsupported storage accepted: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("rejected startup modified data directory: %v %v", entries, err)
	}
}

func TestBackgroundReconciliationHonorsSnapshotAndBusyInstance(t *testing.T) {
	ctx := context.Background()
	st := newServiceTestStore(t)
	inst := serviceTestInstance("busy", model.StateAwaitingTailnet, time.Now().UTC())
	if err := st.CreateInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	// A nil provisioner deliberately makes any attempt to touch the protected
	// instance fail. The sweep must skip it before invoking lifecycle code.
	app := &App{store: st, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	lease, err := app.beginCommand()
	if err != nil {
		t.Fatal(err)
	}
	if err := lease.PromoteToSnapshot(ctx); err != nil {
		t.Fatal(err)
	}
	app.reconcileInstances(ctx)
	lease.Release()
	unlock := app.lockInstance(inst.Name)
	done := make(chan struct{})
	go func() { defer close(done); app.reconcileInstances(ctx) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		unlock()
		<-done
		t.Fatal("background sweep blocked behind interactive command")
	}
	unlock()
	if app.inFlight != 0 {
		t.Fatalf("background leaked snapshot lease: %d", app.inFlight)
	}
	got, err := st.GetInstance(ctx, inst.Name)
	if err != nil || !reflect.DeepEqual(got, inst) {
		t.Fatalf("protected instance changed: %#v %v", got, err)
	}

	// Exercise the sweep through the real provisioner and HTTP clients, using
	// a disposable helper socket rather than any host service.
	dir, err := os.MkdirTemp("", "srv-reconcile-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "helper.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	var failCleanup atomic.Bool
	failCleanup.Store(true)
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/vm/stop":
		case "/network/cleanup-v2":
			if failCleanup.Load() {
				http.Error(w, "temporarily unavailable", 503)
				return
			}
		default:
			t.Errorf("unexpected background operation: %s", r.URL.Path)
			http.Error(w, "unexpected operation", 400)
			return
		}
		_, _ = io.WriteString(w, "{}")
	})}
	served := make(chan struct{})
	go func() { defer close(served); _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close(); <-served })
	cfg := loadServiceTestConfig(t, nil)
	cfg.VMRunnerSocketPath, cfg.NetHelperSocketPath, cfg.OutboundInterface = socket, socket, "fixture0"
	app.provisioner, err = provision.New(cfg, app.log, st)
	if err != nil {
		t.Fatal(err)
	}
	inst.State = model.StateStopping
	if err := st.UpdateInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	app.reconcileInstances(ctx)
	got, err = st.GetInstance(ctx, inst.Name)
	if err != nil || got.State != model.StateStopping {
		t.Fatalf("cleanup failure lost intent: %#v %v", got, err)
	}
	failCleanup.Store(false)
	app.reconcileInstances(ctx)
	got, err = st.GetInstance(ctx, inst.Name)
	if err != nil || got.State != model.StateStopped || got.LastError != "" {
		t.Fatalf("background retry did not converge: %#v %v", got, err)
	}
	inst = got
	inst.State = model.StateDeleting
	if err := st.UpdateInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	actor := model.Actor{UserLogin: inst.CreatedByUser}
	for _, command := range []string{"stop", "restart"} {
		var err error
		if command == "stop" {
			_, err = app.cmdStop(ctx, actor, []string{command, inst.Name}, outputFormatJSON)
		} else {
			_, err = app.cmdRestart(ctx, actor, []string{command, inst.Name}, outputFormatJSON)
		}
		if err == nil || !strings.Contains(err.Error(), "cannot cancel deletion") {
			t.Fatalf("%s did not preserve deletion: %v", command, err)
		}
		current, err := st.GetInstance(ctx, inst.Name)
		if err != nil || !reflect.DeepEqual(current, inst) {
			t.Fatalf("%s changed deletion intent: %#v %v", command, current, err)
		}
	}
}

func stripAnsi(s string) string {
	return ansiRe.ReplaceAllString(s, "")
}

func bold(s string) string {
	return "\x1b[1m" + s + "\x1b[0m"
}

func TestAuthorize(t *testing.T) {
	actor := model.Actor{UserLogin: "alice@example.com"}

	tests := []struct {
		name         string
		allowedUsers []string
		adminUsers   []string
		actor        model.Actor
		command      string
		wantAllowed  bool
		wantReason   string
	}{
		{
			name:         "empty allowlist permits all",
			allowedUsers: nil,
			actor:        actor,
			command:      "list",
			wantAllowed:  true,
			wantReason:   "allowed because SRV_ALLOWED_USERS is empty",
		},
		{
			name:         "allowlist matches case-insensitively",
			allowedUsers: []string{"ALICE@example.com"},
			actor:        actor,
			command:      "new",
			wantAllowed:  true,
			wantReason:   "alice@example.com allowed to run new",
		},
		{
			name:         "unknown user denied",
			allowedUsers: []string{"bob@example.com"},
			actor:        actor,
			command:      "delete",
			wantAllowed:  false,
			wantReason:   "alice@example.com is not in SRV_ALLOWED_USERS",
		},
		{
			name:        "status requires admin",
			actor:       actor,
			command:     "status",
			wantAllowed: false,
			wantReason:  "alice@example.com is not in SRV_ADMIN_USERS",
		},
		{
			name:        "status allows admin",
			adminUsers:  []string{"alice@example.com"},
			actor:       actor,
			command:     "status",
			wantAllowed: true,
			wantReason:  "alice@example.com allowed to run status as admin",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			app := &App{cfg: config.Config{AllowedUsers: tt.allowedUsers, AdminUsers: tt.adminUsers}}
			allowed, reason := app.authorize(tt.actor, tt.command)
			if allowed != tt.wantAllowed {
				t.Fatalf("authorize() allowed = %v, want %v", allowed, tt.wantAllowed)
			}
			if reason != tt.wantReason {
				t.Fatalf("authorize() reason = %q, want %q", reason, tt.wantReason)
			}
		})
	}
}

func TestAdminCommandRoles(t *testing.T) {
	app := &App{cfg: config.Config{AllowedUsers: []string{"owner", "ops"}, AdminUsers: []string{"ops", "other-admin"}}}
	for _, command := range []string{"pool", "integration", "wazuh", "external-backup"} {
		for _, login := range []string{"outsider", "owner", "other-admin", "ops"} {
			allowed, reason := app.authorize(model.Actor{UserLogin: login}, command)
			if allowed != (login == "ops") {
				t.Errorf("%s as %s: allowed=%v (%s)", command, login, allowed, reason)
			}
		}
	}
}

func TestCmdListFormatsVisibleInstances(t *testing.T) {
	ctx := context.Background()
	st := newServiceTestStore(t)
	app := &App{
		cfg:   config.Config{Hostname: "srv"},
		log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		store: st,
	}

	ready := serviceTestInstance("alpha", model.StateReady, time.Date(2026, time.March, 29, 12, 0, 0, 0, time.UTC))
	ready.TailscaleIP = "100.64.0.10"
	ready.TailscaleName = "alpha.tailnet"
	otherOwner := serviceTestInstance("beta", model.StateStopped, ready.CreatedAt.Add(time.Minute))
	otherOwner.CreatedByUser = "bob@example.com"
	deleted := serviceTestInstance("gamma", model.StateDeleted, ready.CreatedAt.Add(2*time.Minute))

	for _, inst := range []model.Instance{ready, otherOwner, deleted} {
		if err := st.CreateInstance(ctx, inst); err != nil {
			t.Fatalf("CreateInstance(%s): %v", inst.Name, err)
		}
	}

	result, err := app.cmdList(ctx, model.Actor{UserLogin: "alice@example.com"}, outputFormatText)
	if err != nil {
		t.Fatalf("cmdList(): %v", err)
	}
	if result.exitCode != 0 {
		t.Fatalf("cmdList() exitCode = %d, want 0", result.exitCode)
	}
	upperOutput := strings.ToUpper(result.stdout)
	for _, want := range []string{"NAME", "STATE", "VCPUS", "MEMORY", "ROOTFS SIZE", "TAILSCALE IP", "TAILSCALE NAME"} {
		if !strings.Contains(upperOutput, want) {
			t.Fatalf("cmdList() stdout missing table header %q\nfull output:\n%s", want, result.stdout)
		}
	}
	rows := listOutputRows(result.stdout)
	if got := rows["alpha"]; !reflect.DeepEqual(got, []string{"alpha", "ready", "2", "2.0 GiB", "4.0 GiB", "100.64.0.10", "alpha.tailnet"}) {
		t.Fatalf("cmdList() parsed row = %v, want %v\nfull output:\n%s", got, []string{"alpha", "ready", "2", "2.0 GiB", "4.0 GiB", "100.64.0.10", "alpha.tailnet"}, result.stdout)
	}
}

func TestCmdListAdminSeesAllVisibleInstances(t *testing.T) {
	ctx := context.Background()
	st := newServiceTestStore(t)
	app := &App{
		cfg:   config.Config{Hostname: "srv", AdminUsers: []string{"ops@example.com"}},
		log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		store: st,
	}

	alpha := serviceTestInstance("alpha", model.StateReady, time.Date(2026, time.March, 29, 12, 0, 0, 0, time.UTC))
	beta := serviceTestInstance("beta", model.StateStopped, alpha.CreatedAt.Add(time.Minute))
	beta.CreatedByUser = "bob@example.com"

	for _, inst := range []model.Instance{alpha, beta} {
		if err := st.CreateInstance(ctx, inst); err != nil {
			t.Fatalf("CreateInstance(%s): %v", inst.Name, err)
		}
	}

	result, err := app.cmdList(ctx, model.Actor{UserLogin: "ops@example.com"}, outputFormatText)
	if err != nil {
		t.Fatalf("cmdList(): %v", err)
	}
	rows := listOutputRows(result.stdout)
	if got := rows["alpha"]; len(got) < 2 || got[1] != "ready" {
		t.Fatalf("cmdList() alpha row = %v\nfull output:\n%s", got, result.stdout)
	}
	if got := rows["beta"]; len(got) < 2 || got[1] != "stopped" {
		t.Fatalf("cmdList() beta row = %v\nfull output:\n%s", got, result.stdout)
	}
}

func TestCmdListJSONReturnsStructuredInstances(t *testing.T) {
	ctx := context.Background()
	st := newServiceTestStore(t)
	app := &App{
		cfg:   config.Config{Hostname: "srv"},
		log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		store: st,
	}

	inst := serviceTestInstance("alpha", model.StateReady, time.Date(2026, time.March, 29, 12, 0, 0, 0, time.UTC))
	inst.TailscaleIP = "100.64.0.10"
	inst.TailscaleName = "alpha.tailnet"
	if err := st.CreateInstance(ctx, inst); err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}

	result, err := app.cmdList(ctx, model.Actor{UserLogin: "alice@example.com"}, outputFormatJSON)
	if err != nil {
		t.Fatalf("cmdList(json): %v", err)
	}

	var payload struct {
		Instances []instanceSummaryJSON `json:"instances"`
	}
	if err := json.Unmarshal([]byte(result.stdout), &payload); err != nil {
		t.Fatalf("json.Unmarshal(cmdList): %v\noutput:\n%s", err, result.stdout)
	}
	if len(payload.Instances) != 1 {
		t.Fatalf("cmdList(json) instances = %#v", payload.Instances)
	}
	got := payload.Instances[0]
	if got.Name != "alpha" || got.State != model.StateReady || got.VCPUCount != 2 || got.MemoryMiB != 2048 || got.RootFSSizeBytes != 4<<30 || got.TailscaleIP != "100.64.0.10" || got.TailscaleName != "alpha.tailnet" {
		t.Fatalf("cmdList(json) instance = %#v", got)
	}
}

func TestCmdStatusFormatsCapacitySummary(t *testing.T) {
	ctx := context.Background()
	cfg := loadServiceTestConfig(t, nil)
	cfg.AdminUsers = []string{"ops@example.com"}
	st := newServiceTestStore(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	prov, err := provision.New(cfg, logger, st)
	if err != nil {
		t.Fatalf("provision.New(): %v", err)
	}
	app := &App{
		cfg:         cfg,
		log:         logger,
		store:       st,
		provisioner: prov,
	}

	ready := serviceTestInstance("alpha", model.StateReady, time.Date(2026, time.April, 1, 12, 0, 0, 0, time.UTC))
	ready.FirecrackerPID = os.Getpid()
	stopped := serviceTestInstance("beta", model.StateStopped, ready.CreatedAt.Add(time.Minute))
	failed := serviceTestInstance("gamma", model.StateFailed, ready.CreatedAt.Add(2*time.Minute))
	failed.RootFSPath = filepath.Join(cfg.InstancesDir(), failed.Name, "rootfs.img")
	failed.RootFSSizeBytes = 2 << 30
	writeSparseServiceTestFile(t, failed.RootFSPath, failed.RootFSSizeBytes)
	deleting := serviceTestInstance("epsilon", model.StateDeleting, ready.CreatedAt.Add(3*time.Minute))
	deleting.RootFSPath = filepath.Join(cfg.InstancesDir(), deleting.Name, "rootfs.img")
	deleting.RootFSSizeBytes = 2 << 30
	writeSparseServiceTestFile(t, deleting.RootFSPath, deleting.RootFSSizeBytes)
	deleted := serviceTestInstance("delta", model.StateDeleted, ready.CreatedAt.Add(3*time.Minute))
	deleted.RootFSPath = filepath.Join(cfg.InstancesDir(), deleted.Name, "rootfs.img")
	deleted.RootFSSizeBytes = 2 << 30
	writeSparseServiceTestFile(t, deleted.RootFSPath, deleted.RootFSSizeBytes)
	deletedAt := deleted.CreatedAt.Add(time.Minute)
	deleted.DeletedAt = &deletedAt

	for _, inst := range []model.Instance{ready, stopped, failed, deleting, deleted} {
		if err := st.CreateInstance(ctx, inst); err != nil {
			t.Fatalf("CreateInstance(%s): %v", inst.Name, err)
		}
	}

	result, err := app.cmdStatus(ctx, model.Actor{UserLogin: "ops@example.com"}, []string{"status"}, outputFormatText)
	if err != nil {
		t.Fatalf("cmdStatus(): %v", err)
	}
	if result.exitCode != 0 {
		t.Fatalf("cmdStatus() exitCode = %d, want 0", result.exitCode)
	}
	summary, err := prov.CapacitySummary(ctx)
	if err != nil {
		t.Fatalf("CapacitySummary(): %v", err)
	}
	expectedCPUUsage := ""
	expectedMemoryUsage := ""
	for _, resource := range summary.Capacity {
		pct := 0
		if resource.Budget > 0 {
			pct = int(float64(resource.Allocated) / float64(resource.Budget) * 100)
		}
		switch resource.Resource {
		case "cpu":
			expectedCPUUsage = formatStatusResourceLine(resource, pct)
		case "memory":
			expectedMemoryUsage = formatStatusResourceLine(resource, pct)
		case "disk":
			if resource.Filesystem == nil || resource.Allocated != resource.Filesystem.Used {
				t.Fatalf("disk allocation must reflect measured physical usage: %#v", resource)
			}
		}
	}
	if expectedCPUUsage == "" || expectedMemoryUsage == "" {
		t.Fatal("expected cpu and memory resources in CapacitySummary")
	}
	for _, want := range []string{
		"srv",
		"VERSION",
		"total",
		"running",
		"stopped",
		"failed",
		"CPU",
		"MEMORY",
		"DISK RSV",
		"FS SPACE",
		expectedCPUUsage,
		expectedMemoryUsage,
		"┌",
		"┬",
		"┐",
		"┼",
		"└",
		"┴",
		"┘",
		"│",
	} {
		if !strings.Contains(result.stdout, want) {
			t.Fatalf("cmdStatus() stdout missing %q\nfull output:\n%s", want, result.stdout)
		}
	}
	if strings.Contains(result.stdout, "\nready:") {
		t.Fatalf("cmdStatus() included duplicated state block\nfull output:\n%s", result.stdout)
	}
	if strings.Contains(stripAnsi(result.stdout), " | ") {
		t.Fatalf("cmdStatus() mixed ASCII pipes into the table content\nfull output:\n%s", result.stdout)
	}
	for _, unwanted := range []string{
		"advisory only; overcommit allowed",
		" total - ",
	} {
		if strings.Contains(result.stdout, unwanted) {
			t.Fatalf("cmdStatus() still included old standalone note content %q\nfull output:\n%s", unwanted, result.stdout)
		}
	}
	lines := strings.Split(strings.TrimSuffix(result.stdout, "\n"), "\n")
	for _, line := range lines {
		plain := stripAnsi(line)
		if strings.HasPrefix(plain, "│ LOAD ") && strings.Contains(plain, ".") {
			t.Fatalf("cmdStatus() still included numeric load values\nline: %q\nfull output:\n%s", line, result.stdout)
		}
	}
	for i := 0; i < len(lines)-1; i++ {
		plain := stripAnsi(lines[i])
		if strings.HasPrefix(plain, "│ SERVER") && i+1 < len(lines) && strings.Contains(lines[i+1], "├") {
			if i+2 < len(lines) && strings.HasPrefix(stripAnsi(lines[i+2]), "│ VERSION") {
				t.Fatalf("cmdStatus() included a separator between SERVER and VERSION\nfull output:\n%s", result.stdout)
			}
		}
		if strings.HasPrefix(plain, "│ OS") && i+1 < len(lines) && strings.Contains(lines[i+1], "├") {
			if i+2 < len(lines) && strings.HasPrefix(stripAnsi(lines[i+2]), "│ KERNEL") {
				t.Fatalf("cmdStatus() included a separator between OS and KERNEL\nfull output:\n%s", result.stdout)
			}
		}
		if strings.HasPrefix(plain, "│ LOAD 1m") && i+1 < len(lines) && strings.Contains(lines[i+1], "├") {
			if i+2 < len(lines) && strings.HasPrefix(stripAnsi(lines[i+2]), "│ LOAD 5m") {
				t.Fatalf("cmdStatus() included a separator between LOAD 1m and LOAD 5m\nfull output:\n%s", result.stdout)
			}
		}
		if strings.HasPrefix(plain, "│ LOAD 5m") && i+1 < len(lines) && strings.Contains(lines[i+1], "├") {
			if i+2 < len(lines) && strings.HasPrefix(stripAnsi(lines[i+2]), "│ LOAD 15m") {
				t.Fatalf("cmdStatus() included a separator between LOAD 5m and LOAD 15m\nfull output:\n%s", result.stdout)
			}
		}
	}
	for i, line := range lines {
		plain := stripAnsi(line)
		if strings.HasPrefix(plain, "│ MEMORY") || strings.HasPrefix(plain, "│ DISK") {
			if i == 0 || !strings.Contains(lines[i-1], "├") {
				t.Fatalf("cmdStatus() missing a separator before %q\nfull output:\n%s", strings.TrimSpace(plain), result.stdout)
			}
		}
	}
	wantWidth := utf8.RuneCountInString(stripAnsi(lines[0]))
	for _, line := range lines {
		if got := utf8.RuneCountInString(stripAnsi(line)); got != wantWidth {
			t.Fatalf("cmdStatus() produced uneven box width: line %q has width %d, want %d\nfull output:\n%s", line, got, wantWidth, result.stdout)
		}
	}
}

func TestCmdStatusJSONReturnsStructuredSummary(t *testing.T) {
	ctx := context.Background()
	cfg := loadServiceTestConfig(t, nil)
	cfg.AdminUsers = []string{"ops@example.com"}
	st := newServiceTestStore(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	prov, err := provision.New(cfg, logger, st)
	if err != nil {
		t.Fatalf("provision.New(): %v", err)
	}
	app := &App{
		cfg:         cfg,
		log:         logger,
		store:       st,
		provisioner: prov,
	}

	ready := serviceTestInstance("alpha", model.StateReady, time.Date(2026, time.April, 1, 12, 0, 0, 0, time.UTC))
	ready.FirecrackerPID = os.Getpid()
	stopped := serviceTestInstance("beta", model.StateStopped, ready.CreatedAt.Add(time.Minute))
	failed := serviceTestInstance("gamma", model.StateFailed, ready.CreatedAt.Add(2*time.Minute))
	failed.RootFSPath = filepath.Join(cfg.InstancesDir(), failed.Name, "rootfs.img")
	failed.RootFSSizeBytes = 2 << 30
	writeSparseServiceTestFile(t, failed.RootFSPath, failed.RootFSSizeBytes)
	deleting := serviceTestInstance("epsilon", model.StateDeleting, ready.CreatedAt.Add(3*time.Minute))
	deleting.RootFSPath = filepath.Join(cfg.InstancesDir(), deleting.Name, "rootfs.img")
	deleting.RootFSSizeBytes = 2 << 30
	writeSparseServiceTestFile(t, deleting.RootFSPath, deleting.RootFSSizeBytes)
	deleted := serviceTestInstance("delta", model.StateDeleted, ready.CreatedAt.Add(3*time.Minute))
	deleted.RootFSPath = filepath.Join(cfg.InstancesDir(), deleted.Name, "rootfs.img")
	deleted.RootFSSizeBytes = 2 << 30
	writeSparseServiceTestFile(t, deleted.RootFSPath, deleted.RootFSSizeBytes)
	deletedAt := deleted.CreatedAt.Add(time.Minute)
	deleted.DeletedAt = &deletedAt

	for _, inst := range []model.Instance{ready, stopped, failed, deleting, deleted} {
		if err := st.CreateInstance(ctx, inst); err != nil {
			t.Fatalf("CreateInstance(%s): %v", inst.Name, err)
		}
	}

	result, err := app.cmdStatus(ctx, model.Actor{UserLogin: "ops@example.com"}, []string{"status"}, outputFormatJSON)
	if err != nil {
		t.Fatalf("cmdStatus(json): %v", err)
	}

	var payload statusResponseJSON
	if err := json.Unmarshal([]byte(result.stdout), &payload); err != nil {
		t.Fatalf("json.Unmarshal(cmdStatus): %v\noutput:\n%s", err, result.stdout)
	}
	if payload.Hostname != "srv" {
		t.Fatalf("status hostname = %q, want %q", payload.Hostname, "srv")
	}
	if payload.Version == "" {
		t.Fatalf("status version is empty")
	}
	if payload.Instances.Total != 4 || payload.Instances.Running != 1 || payload.Instances.Stopped != 1 || payload.Instances.Failed != 1 {
		t.Fatalf("status instances = %#v", payload.Instances)
	}
	if payload.Instances.ByState[model.StateReady] != 1 || payload.Instances.ByState[model.StateStopped] != 1 || payload.Instances.ByState[model.StateFailed] != 1 || payload.Instances.ByState[model.StateDeleting] != 1 {
		t.Fatalf("status by_state = %#v", payload.Instances.ByState)
	}
	if _, ok := payload.Instances.ByState[model.StateDeleted]; ok {
		t.Fatalf("status by_state unexpectedly included deleted state: %#v", payload.Instances.ByState)
	}

	resources := make(map[string]statusResourceJSON, len(payload.Capacity))
	for _, resource := range payload.Capacity {
		resources[resource.Resource] = resource
	}
	cpu := resources["cpu"]
	if cpu.Allocated != 2 || cpu.Budget != int64(runtime.NumCPU()) || cpu.Left != cpu.Budget-cpu.Allocated || !cpu.Advisory {
		t.Fatalf("cpu status = %#v", cpu)
	}
	memory := resources["memory"]
	// Both the ready VM and unfinished deletion retain 2 GiB plus 256 MiB
	// VMM overhead. An absent PID alone cannot complete an interrupted delete.
	if memory.Allocated != 2*(2048+256)*mib || memory.Reserve != 512*mib || memory.Budget != max(memory.Total-memory.Reserve, int64(0)) || memory.Left != memory.Budget-memory.Allocated {
		t.Fatalf("memory status = %#v", memory)
	}
	disk := resources["disk"]
	if disk.Filesystem == nil {
		t.Fatalf("disk filesystem usage = %#v, want measured usage", disk)
	}
	// Compare fields from one measurement, not virtual disk sizes or a
	// second statfs sample that other writers may have changed already.
	if disk.Allocated != disk.Filesystem.Used || disk.Allocated < 0 || disk.Allocated > disk.Total || disk.Reserve != 1<<30 || disk.Budget != disk.Total-disk.Reserve || disk.Left != disk.Filesystem.Available-disk.Reserve {
		t.Fatalf("disk status = %#v", disk)
	}
	if disk.Filesystem.Available < 0 || disk.Filesystem.Available > disk.Total || !strings.Contains(disk.Note, "no virtual disk capacity promise") {
		t.Fatalf("disk must describe measured physical capacity: %#v", disk)
	}
}

func TestBoxRowKeepsUTF8BarsWhenTheyFit(t *testing.T) {
	value := "████░░░░░░░░░░░░░░"
	got := boxRow("LOAD", value, 12, 24)
	if !strings.Contains(got, value) {
		t.Fatalf("boxRow() cut off UTF-8 bar that fits the column\nwant substring: %q\ngot: %q", value, got)
	}
}

func TestFormatStatusLoadBarNormalizesByLogicalCores(t *testing.T) {
	got := formatStatusLoadBar(52, 12, 1.08)
	want := strings.Repeat("█", 4) + strings.Repeat("░", 48)
	if got != want {
		t.Fatalf("formatStatusLoadBar() = %q, want %q", got, want)
	}
}

func TestFormatStatusBarUsesRequestedWidth(t *testing.T) {
	got := formatStatusBar(52, 0, 100)
	if utf8.RuneCountInString(got) != 52 {
		t.Fatalf("formatStatusBar() width = %d, want 52", utf8.RuneCountInString(got))
	}
}

func TestSkipStatusSeparatorKeepsDiskStorageDetailsGrouped(t *testing.T) {
	for _, tc := range []struct {
		prev string
		curr string
	}{
		{prev: "DISK RSV", curr: "FS SPACE"},
		{prev: "FS SPACE", curr: "BTRFS"},
		{prev: "FS SPACE", curr: "MDADM"},
		{prev: "DISK RSV", curr: "BTRFS"},
		{prev: "DISK RSV", curr: "MDADM"},
		{prev: "BTRFS", curr: "MDADM"},
	} {
		if !skipStatusSeparator(tc.prev, tc.curr) {
			t.Fatalf("skipStatusSeparator(%q, %q) = false, want true", tc.prev, tc.curr)
		}
	}
}

func TestFormatStatusUsageLineUsesSharedByteUnit(t *testing.T) {
	got := formatStatusUsageLine("bytes", 0, 147*1024*1024/10, 0)
	const want = "0/14.7 MiB [0%]"
	if got != want {
		t.Fatalf("formatStatusUsageLine(bytes) = %q, want %q", got, want)
	}
}

func TestFormatStatusUsageLineUsesCompactVCPUFormat(t *testing.T) {
	got := formatStatusUsageLine("vcpu", 2, 12, 16)
	const want = "2/12 vCPU [16%]"
	if got != want {
		t.Fatalf("formatStatusUsageLine(vcpu) = %q, want %q", got, want)
	}
}

func TestFormatStatusResourceLineUsesInlineAdvisoryNote(t *testing.T) {
	got := formatStatusResourceLine(statusResourceJSON{Unit: "vcpu", Allocated: 0, Budget: 12, Advisory: true}, 0)
	const want = "0/12 vCPU [0%] - overcommit allowed"
	if got != want {
		t.Fatalf("formatStatusResourceLine(cpu) = %q, want %q", got, want)
	}
}

func TestFormatStatusResourceLineUsesInlineReserveNote(t *testing.T) {
	got := formatStatusResourceLine(statusResourceJSON{Unit: "bytes", Allocated: 0, Budget: 1473 * 1024 * 1024 / 100, Reserve: 512 * 1024 * 1024}, 0)
	const want = "0/14.73 MiB [0%] - 512.0 MiB host reserve"
	if got != want {
		t.Fatalf("formatStatusResourceLine(memory) = %q, want %q", got, want)
	}
}

func TestOrbBackupCommandsRejectOwnersAndAdmins(t *testing.T) {
	ctx := context.Background()
	cfg := loadServiceTestConfig(t, nil)
	cfg.AdminUsers = []string{"ops@example.com"}
	st := newServiceTestStore(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	prov, err := provision.New(cfg, logger, st)
	if err != nil {
		t.Fatal(err)
	}
	app := &App{cfg: cfg, log: logger, store: st, provisioner: prov}
	for _, state := range []string{model.StateStopped, model.StateReady} {
		inst := serviceTestInstance("orb-"+state, state, time.Now().UTC())
		inst.Kind, inst.Image = model.KindOrb, "amp-orb"
		inst.RootFSPath = filepath.Join(cfg.InstancesDir(), inst.Name, "disk", "rootfs.img")
		if state == model.StateReady {
			inst.FirecrackerPID = os.Getpid()
		}
		if err := st.CreateInstance(ctx, inst); err != nil {
			t.Fatal(err)
		}
		backupDir := filepath.Join(cfg.BackupsDir(), inst.Name, "legacy-backup")
		files := map[string]string{
			inst.RootFSPath:                           "live Orb disk",
			filepath.Join(backupDir, "rootfs.img"):    "old backup disk",
			filepath.Join(backupDir, "manifest.json"): "unreadable old manifest",
		}
		for path, contents := range files {
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
				t.Fatal(err)
			}
		}
		for _, user := range []string{inst.CreatedByUser, "ops@example.com"} {
			for _, args := range [][]string{
				{"backup", "create", inst.Name},
				{"backup", "list", inst.Name},
				{"backup", "delete", inst.Name, "legacy-backup"},
				{"restore", inst.Name, "legacy-backup"},
			} {
				t.Run(state+"/"+user+"/"+strings.Join(args, " "), func(t *testing.T) {
					result, err := app.dispatch(ctx, model.Actor{UserLogin: user}, commandRequest{args: args, format: outputFormatJSON})
					if err == nil || result.exitCode == 0 || !strings.Contains(result.stderr, "not Orbs") {
						t.Fatalf("Orb backup command not rejected: %+v, %v", result, err)
					}
					for path, want := range files {
						if data, err := os.ReadFile(path); err != nil || string(data) != want {
							t.Fatalf("rejected command changed %s: %q, %v", path, data, err)
						}
					}
					entries, err := os.ReadDir(filepath.Dir(backupDir))
					if err != nil || len(entries) != 1 {
						t.Fatal("rejected command created a backup", entries, err)
					}
					stored, err := st.GetInstance(ctx, inst.Name)
					if err != nil || stored.State != inst.State || stored.FirecrackerPID != inst.FirecrackerPID {
						t.Fatal("rejected command changed runtime state", stored, err)
					}
				})
			}
		}
	}
}

func TestCmdBackupListFormatsBackupsAsTable(t *testing.T) {
	ctx := context.Background()
	cfg := loadServiceTestConfig(t, nil)
	st := newServiceTestStore(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	prov, err := provision.New(cfg, logger, st)
	if err != nil {
		t.Fatalf("provision.New(): %v", err)
	}
	app := &App{cfg: cfg, log: logger, store: st, provisioner: prov}

	inst := serviceTestInstance("alpha", model.StateStopped, time.Date(2026, time.March, 29, 12, 0, 0, 0, time.UTC))
	inst.RootFSSizeBytes = 8 << 30
	if err := st.CreateInstance(ctx, inst); err != nil {
		t.Fatalf("CreateInstance(): %v", err)
	}

	backupID := "20260331T120000.000000000Z"
	backupDir := filepath.Join(cfg.BackupsDir(), inst.Name, backupID)
	if err := os.MkdirAll(backupDir, 0o755); err != nil {
		t.Fatalf("MkdirAll(backup dir): %v", err)
	}
	manifest := map[string]any{
		"version":    2,
		"volumes":    []provision.VolumeInfo{{ID: "mysql", SizeBytes: 1 << 30, Attached: true}},
		"id":         backupID,
		"created_at": inst.CreatedAt.Add(5 * time.Minute),
		"instance":   inst,
		"files": map[string]any{
			"rootfs":          "rootfs.img",
			"serial_log":      "serial.log",
			"firecracker_log": "firecracker.log",
		},
	}
	payload, err := json.Marshal(manifest)
	if err != nil {
		t.Fatalf("json.Marshal(manifest): %v", err)
	}
	if err := os.WriteFile(filepath.Join(backupDir, "manifest.json"), payload, 0o644); err != nil {
		t.Fatalf("WriteFile(manifest): %v", err)
	}

	result, err := app.cmdBackup(ctx, model.Actor{UserLogin: "alice@example.com"}, []string{"backup", "list", inst.Name}, outputFormatText)
	if err != nil {
		t.Fatalf("cmdBackup(list): %v", err)
	}
	if result.exitCode != 0 {
		t.Fatalf("cmdBackup(list) exitCode = %d, want 0", result.exitCode)
	}
	upperOutput := strings.ToUpper(result.stdout)
	for _, want := range []string{"backups for alpha:", "ID", "Created At", "RootFS Size", "VCPUs", "Memory", "Logs", "Volumes", "mysql", backupID, "8.0 GiB", "serial,firecracker"} {
		if !strings.Contains(upperOutput, strings.ToUpper(want)) {
			t.Fatalf("cmdBackup(list) stdout missing %q\nfull output:\n%s", want, result.stdout)
		}
	}

	result, err = app.cmdBackup(ctx, model.Actor{UserLogin: "alice@example.com"}, []string{"backup", "delete", inst.Name, backupID}, outputFormatText)
	if err != nil {
		t.Fatalf("cmdBackup(delete): %v", err)
	}
	for _, want := range []string{"backup-deleted: alpha", "backup-id: " + backupID} {
		if !strings.Contains(result.stdout, want) {
			t.Fatalf("cmdBackup(delete) stdout missing %q\nfull output:\n%s", want, result.stdout)
		}
	}
	if _, err := os.Stat(backupDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Stat(deleted backup) error = %v, want os.ErrNotExist", err)
	}
}

func TestCmdBackupListJSONReturnsStructuredBackups(t *testing.T) {
	ctx := context.Background()
	cfg := loadServiceTestConfig(t, nil)
	st := newServiceTestStore(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	prov, err := provision.New(cfg, logger, st)
	if err != nil {
		t.Fatalf("provision.New(): %v", err)
	}
	app := &App{cfg: cfg, log: logger, store: st, provisioner: prov}

	inst := serviceTestInstance("alpha", model.StateStopped, time.Date(2026, time.March, 29, 12, 0, 0, 0, time.UTC))
	inst.RootFSSizeBytes = 8 << 30
	if err := st.CreateInstance(ctx, inst); err != nil {
		t.Fatalf("CreateInstance(): %v", err)
	}

	backupID := "20260331T120000.000000000Z"
	backupDir := filepath.Join(cfg.BackupsDir(), inst.Name, backupID)
	if err := os.MkdirAll(backupDir, 0o755); err != nil {
		t.Fatalf("MkdirAll(backup dir): %v", err)
	}
	manifest := map[string]any{
		"version":    2,
		"volumes":    []provision.VolumeInfo{{ID: "mysql", SizeBytes: 1 << 30, Attached: true}},
		"id":         backupID,
		"created_at": inst.CreatedAt.Add(5 * time.Minute),
		"instance":   inst,
		"files": map[string]any{
			"rootfs":          "rootfs.img",
			"serial_log":      "serial.log",
			"firecracker_log": "firecracker.log",
		},
	}
	payload, err := json.Marshal(manifest)
	if err != nil {
		t.Fatalf("json.Marshal(manifest): %v", err)
	}
	if err := os.WriteFile(filepath.Join(backupDir, "manifest.json"), payload, 0o644); err != nil {
		t.Fatalf("WriteFile(manifest): %v", err)
	}

	result, err := app.cmdBackup(ctx, model.Actor{UserLogin: "alice@example.com"}, []string{"backup", "list", inst.Name}, outputFormatJSON)
	if err != nil {
		t.Fatalf("cmdBackup(list json): %v", err)
	}

	var response backupListResponseJSON
	if err := json.Unmarshal([]byte(result.stdout), &response); err != nil {
		t.Fatalf("json.Unmarshal(cmdBackup): %v\noutput:\n%s", err, result.stdout)
	}
	if response.Instance != inst.Name || len(response.Backups) != 1 {
		t.Fatalf("cmdBackup(list json) response = %#v", response)
	}
	backup := response.Backups[0]
	if len(backup.Volumes) != 1 || backup.Volumes[0].ID != "mysql" || !backup.Volumes[0].Attached || backup.Volumes[0].SizeBytes != 1<<30 {
		t.Fatalf("unexpected backup volumes: %+v", backup.Volumes)
	}
	if backup.ID != backupID || backup.RootFSSizeBytes != 8<<30 || !backup.HasSerialLog || !backup.HasFirecrackerLog {
		t.Fatalf("cmdBackup(list json) backup = %#v", backup)
	}
}

func listOutputRows(output string) map[string][]string {
	rows := make(map[string][]string)
	for _, line := range strings.Split(strings.TrimSpace(output), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if fields := boxedTableFields(trimmed); len(fields) > 0 {
			if strings.EqualFold(fields[0], "name") {
				continue
			}
			rows[fields[0]] = fields
			continue
		}
		if strings.Trim(trimmed, "-+┌┐└┘├┤┬┴┼─ ") == "" {
			continue
		}
		fields := strings.Fields(trimmed)
		if len(fields) == 0 || strings.EqualFold(fields[0], "name") {
			continue
		}
		rows[fields[0]] = fields
	}
	return rows
}

func boxedTableFields(line string) []string {
	separator := ""
	if strings.Contains(line, "│") {
		separator = "│"
	} else if strings.Count(line, "|") >= 2 {
		separator = "|"
	}
	if separator == "" {
		return nil
	}
	parts := strings.Split(line, separator)
	fields := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		fields = append(fields, part)
	}
	return fields
}

func TestCmdInspectFormatsInstanceAndEvents(t *testing.T) {
	ctx := context.Background()
	st := newServiceTestStore(t)
	app := &App{
		cfg:   config.Config{Hostname: "srv", VCPUCount: 1, MemoryMiB: 1024},
		log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		store: st,
	}

	inst := serviceTestInstance("alpha", model.StateReady, time.Date(2026, time.March, 29, 12, 0, 0, 0, time.UTC))
	inst.VCPUCount = 4
	inst.MemoryMiB = 4096
	inst.RootFSSizeBytes = 8 << 30
	inst.TailscaleName = "alpha.tailnet"
	inst.TailscaleIP = "100.64.0.10"
	inst.LastError = "previous boot hiccup"
	if err := st.CreateInstance(ctx, inst); err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}
	if err := st.RecordEvent(ctx, model.InstanceEvent{
		InstanceID: inst.ID,
		CreatedAt:  inst.CreatedAt.Add(10 * time.Second),
		Type:       "create",
		Message:    "instance record created",
	}); err != nil {
		t.Fatalf("RecordEvent: %v", err)
	}

	result, err := app.cmdInspect(ctx, model.Actor{UserLogin: "alice@example.com"}, []string{"inspect", inst.Name}, outputFormatText)
	if err != nil {
		t.Fatalf("cmdInspect(): %v", err)
	}
	if result.exitCode != 0 {
		t.Fatalf("cmdInspect() exitCode = %d, want 0", result.exitCode)
	}

	wants := []string{
		"name: alpha\n",
		"state: ready\n",
		"created-by: alice@example.com via laptop\n",
		"vcpus: 4\n",
		"memory: 4096 MiB\n",
		"rootfs-storage: btrfs\n",
		"rootfs-size: 8.0 GiB\n",
		"tailscale-name: alpha.tailnet\n",
		"tailscale-ip: 100.64.0.10\n",
		"last-error: previous boot hiccup\n",
		"logs-serial: ssh srv logs alpha serial\n",
		"logs-firecracker: ssh srv logs alpha firecracker\n",
		"debug-hint: boot and runtime failures usually show up first in the serial log, then in the Firecracker log\n",
		"events:\n",
		"- 2026-03-29T12:00:10Z [create] instance record created\n",
	}
	for _, want := range wants {
		if !strings.Contains(result.stdout, want) {
			t.Fatalf("cmdInspect() stdout missing %q\nfull output:\n%s", want, result.stdout)
		}
	}
}

func TestCmdInspectJSONReturnsStructuredInstanceAndEvents(t *testing.T) {
	ctx := context.Background()
	st := newServiceTestStore(t)
	app := &App{
		cfg:   config.Config{Hostname: "srv", VCPUCount: 1, MemoryMiB: 1024},
		log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		store: st,
	}

	inst := serviceTestInstance("alpha", model.StateReady, time.Date(2026, time.March, 29, 12, 0, 0, 0, time.UTC))
	inst.VCPUCount = 4
	inst.MemoryMiB = 4096
	inst.RootFSSizeBytes = 8 << 30
	inst.TailscaleName = "alpha.tailnet"
	inst.TailscaleIP = "100.64.0.10"
	inst.GuestNetwork = model.GuestNetworkHost
	if err := st.CreateInstance(ctx, inst); err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}
	if err := st.RecordEvent(ctx, model.InstanceEvent{
		InstanceID: inst.ID,
		CreatedAt:  inst.CreatedAt.Add(10 * time.Second),
		Type:       "create",
		Message:    "instance record created",
	}); err != nil {
		t.Fatalf("RecordEvent: %v", err)
	}

	result, err := app.cmdInspect(ctx, model.Actor{UserLogin: "alice@example.com"}, []string{"inspect", inst.Name}, outputFormatJSON)
	if err != nil {
		t.Fatalf("cmdInspect(json): %v", err)
	}

	var payload inspectResponseJSON
	if err := json.Unmarshal([]byte(result.stdout), &payload); err != nil {
		t.Fatalf("json.Unmarshal(cmdInspect): %v\noutput:\n%s", err, result.stdout)
	}
	if payload.Instance.Name != inst.Name || payload.Instance.GuestNetwork != model.GuestNetworkHost || payload.Instance.State != model.StateReady || payload.Instance.VCPUCount != 4 || payload.Instance.MemoryMiB != 4096 || payload.Instance.RootFSSizeBytes != 8<<30 {
		t.Fatalf("cmdInspect(json) instance = %#v", payload.Instance)
	}
	if payload.Instance.Logs.SerialCommand != "ssh srv logs alpha serial" || payload.Instance.Logs.FirecrackerCommand != "ssh srv logs alpha firecracker" {
		t.Fatalf("cmdInspect(json) logs = %#v", payload.Instance.Logs)
	}
	if len(payload.Events) != 1 || payload.Events[0].Type != "create" || payload.Events[0].Message != "instance record created" {
		t.Fatalf("cmdInspect(json) events = %#v", payload.Events)
	}
}

func TestCmdInspectIncludesBoundIntegrations(t *testing.T) {
	ctx := context.Background()
	st := newServiceTestStore(t)
	app := &App{
		cfg:                config.Config{Hostname: "srv", VCPUCount: 1, MemoryMiB: 1024, IntegrationGatewayPort: 11435},
		log:                slog.New(slog.NewTextHandler(io.Discard, nil)),
		store:              st,
		integrationGateway: &integrationGatewayManager{},
	}

	inst := serviceTestInstance("alpha", model.StateReady, time.Date(2026, time.March, 29, 12, 0, 0, 0, time.UTC))
	if err := st.CreateInstance(ctx, inst); err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}
	integration := model.Integration{
		ID:          "openai-id",
		Name:        "openai",
		Kind:        model.IntegrationKindHTTP,
		TargetURL:   "https://api.openai.com",
		AuthMode:    model.IntegrationAuthBearerEnv,
		BearerEnv:   "SRV_SECRET_OPENAI_PROD",
		HeadersJSON: "[]",
		CreatedAt:   inst.CreatedAt,
		UpdatedAt:   inst.CreatedAt,
	}
	if err := st.CreateIntegration(ctx, integration); err != nil {
		t.Fatalf("CreateIntegration: %v", err)
	}
	if err := st.BindIntegrationToInstance(ctx, model.InstanceIntegrationBinding{
		InstanceID:    inst.ID,
		IntegrationID: integration.ID,
		CreatedAt:     inst.CreatedAt,
		CreatedByUser: inst.CreatedByUser,
		CreatedByNode: inst.CreatedByNode,
	}); err != nil {
		t.Fatalf("BindIntegrationToInstance: %v", err)
	}

	textResult, err := app.cmdInspect(ctx, model.Actor{UserLogin: "alice@example.com"}, []string{"inspect", inst.Name}, outputFormatText)
	if err != nil {
		t.Fatalf("cmdInspect(text): %v", err)
	}
	if !strings.Contains(textResult.stdout, "integrations:\n") {
		t.Fatalf("cmdInspect(text) missing integrations block\nfull output:\n%s", textResult.stdout)
	}
	if !strings.Contains(textResult.stdout, "- openai: http://172.28.0.1:11435/integrations/openai\n") {
		t.Fatalf("cmdInspect(text) missing integration URL\nfull output:\n%s", textResult.stdout)
	}

	jsonResult, err := app.cmdInspect(ctx, model.Actor{UserLogin: "alice@example.com"}, []string{"inspect", inst.Name}, outputFormatJSON)
	if err != nil {
		t.Fatalf("cmdInspect(json): %v", err)
	}
	var payload inspectResponseJSON
	if err := json.Unmarshal([]byte(jsonResult.stdout), &payload); err != nil {
		t.Fatalf("json.Unmarshal(cmdInspect): %v\noutput:\n%s", err, jsonResult.stdout)
	}
	if len(payload.Integrations) != 1 {
		t.Fatalf("cmdInspect(json) integrations = %#v", payload.Integrations)
	}
	if payload.Integrations[0] != (inspectIntegrationJSON{Name: "openai", Type: "http", URL: "http://172.28.0.1:11435/integrations/openai"}) {
		t.Fatalf("cmdInspect(json) integration = %#v", payload.Integrations[0])
	}
}

func TestCmdInspectMissingInstanceReturnsFriendlyError(t *testing.T) {
	app := &App{
		cfg:   config.Config{Hostname: "srv"},
		log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		store: newServiceTestStore(t),
	}

	result, err := app.cmdInspect(context.Background(), model.Actor{UserLogin: "alice@example.com"}, []string{"inspect", "missing"}, outputFormatText)
	if err == nil {
		t.Fatalf("cmdInspect() error = nil, want non-nil")
	}
	if errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cmdInspect() returned unrelated not-exist error: %v", err)
	}
	if !strings.Contains(err.Error(), `instance "missing" does not exist`) {
		t.Fatalf("cmdInspect() error = %q, want friendly missing-instance message", err.Error())
	}
	if result.exitCode != 1 {
		t.Fatalf("cmdInspect() exitCode = %d, want 1", result.exitCode)
	}
	if !strings.Contains(result.stderr, `inspect missing: instance "missing" does not exist`) {
		t.Fatalf("cmdInspect() stderr = %q", result.stderr)
	}
}

func TestCmdInspectHidesInstancesFromOtherUsers(t *testing.T) {
	ctx := context.Background()
	st := newServiceTestStore(t)
	app := &App{
		cfg:   config.Config{Hostname: "srv"},
		log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		store: st,
	}

	inst := serviceTestInstance("alpha", model.StateReady, time.Date(2026, time.March, 29, 12, 0, 0, 0, time.UTC))
	if err := st.CreateInstance(ctx, inst); err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}

	result, err := app.cmdInspect(ctx, model.Actor{UserLogin: "bob@example.com"}, []string{"inspect", inst.Name}, outputFormatText)
	if err == nil {
		t.Fatalf("cmdInspect() error = nil, want non-nil")
	}
	if !strings.Contains(err.Error(), `instance "alpha" does not exist`) {
		t.Fatalf("cmdInspect() error = %q", err.Error())
	}
	if !strings.Contains(result.stderr, `inspect alpha: instance "alpha" does not exist`) {
		t.Fatalf("cmdInspect() stderr = %q", result.stderr)
	}
}

func TestCmdInspectAwaitingTailnetPointsToSerialLog(t *testing.T) {
	ctx := context.Background()
	st := newServiceTestStore(t)
	app := &App{
		cfg:   config.Config{Hostname: "srv"},
		log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		store: st,
	}

	inst := serviceTestInstance("alpha", model.StateAwaitingTailnet, time.Date(2026, time.March, 29, 12, 0, 0, 0, time.UTC))
	if err := st.CreateInstance(ctx, inst); err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}

	result, err := app.cmdInspect(ctx, model.Actor{UserLogin: "alice@example.com"}, []string{"inspect", inst.Name}, outputFormatText)
	if err != nil {
		t.Fatalf("cmdInspect(): %v", err)
	}
	if !strings.Contains(result.stdout, "debug-hint: tailnet readiness is unconfirmed; check the serial log, then retry start to verify the existing guest\n") {
		t.Fatalf("cmdInspect() stdout = %q", result.stdout)
	}
}

func TestRuntimeReadersReloadAfterConcurrentLifecycleChange(t *testing.T) {
	for _, command := range []string{"inspect", "startup"} {
		t.Run(command, func(t *testing.T) {
			ctx := context.Background()
			st := newServiceTestStore(t)
			cfg := loadServiceTestConfig(t, nil)
			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			prov, err := provision.New(cfg, logger, st)
			if err != nil {
				t.Fatal(err)
			}
			app := &App{cfg: cfg, log: logger, store: st, provisioner: prov}
			inst := serviceTestInstance("alpha", model.StateAwaitingTailnet, time.Now().UTC())
			inst.FirecrackerPID = 1 << 30 // An exited older runtime.
			inst.TailscaleName, inst.TailscaleIP = "alpha", "100.64.0.20"
			if err := st.CreateInstance(ctx, inst); err != nil {
				t.Fatal(err)
			}
			unlock := app.lockInstance(inst.Name)
			released := false
			defer func() {
				if !released {
					unlock()
				}
			}()
			done := make(chan error, 1)
			go func() {
				var err error
				switch command {
				case "inspect":
					_, err = app.cmdInspect(ctx, model.Actor{UserLogin: "alice@example.com"}, []string{"inspect", inst.Name}, outputFormatJSON)
				case "startup":
					app.restoreInstances(ctx)
				}
				done <- err
			}()
			// Wait for the reader to queue behind the lifecycle operation, rather
			// than relying on a sleep to guess when it has listed the old record.
			deadline := time.Now().Add(5 * time.Second)
			for {
				app.lockMu.Lock()
				waiting := app.locks[inst.Name].refs > 1
				app.lockMu.Unlock()
				if waiting {
					break
				}
				select {
				case err := <-done:
					t.Fatalf("reader bypassed lifecycle serialization: %v", err)
				default:
				}
				if time.Now().After(deadline) {
					t.Fatal("reader did not reach instance lock")
				}
				runtime.Gosched()
			}
			if command == "startup" {
				inst.State, inst.FirecrackerPID = model.StateStopped, 0
			} else {
				inst.State, inst.FirecrackerPID = model.StateReady, os.Getpid()
			}
			inst.UpdatedAt = time.Now().UTC()
			if err := st.UpdateInstance(ctx, inst); err != nil {
				t.Fatal(err)
			}
			unlock()
			released = true
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("reader did not finish")
			}
			got, err := st.GetInstance(ctx, inst.Name)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, inst) {
				t.Fatalf("reader overwrote newer lifecycle state: got %#v, want %#v", got, inst)
			}
		})
	}
}

func TestCmdListReadsStoredStateDuringLifecycleOperation(t *testing.T) {
	ctx := context.Background()
	st := newServiceTestStore(t)
	cfg := loadServiceTestConfig(t, nil)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	prov, err := provision.New(cfg, logger, st)
	if err != nil {
		t.Fatal(err)
	}
	app := &App{cfg: cfg, log: logger, store: st, provisioner: prov}
	busy := serviceTestInstance("exporting", model.StateStopped, time.Now().UTC())
	other := serviceTestInstance("other", model.StateReady, busy.CreatedAt.Add(time.Second))
	other.Kind = model.KindOrb
	// Listing must not reconcile even unlocked guests with an exited runtime.
	other.FirecrackerPID = 1 << 30
	for _, inst := range []model.Instance{busy, other} {
		if err := st.CreateInstance(ctx, inst); err != nil {
			t.Fatal(err)
		}
	}
	unlock := app.lockInstance(busy.Name) // Held for the entire export stream.
	defer unlock()
	for _, tt := range []struct {
		args []string
		want []model.Instance
	}{
		{[]string{"list"}, []model.Instance{busy}},
		{[]string{"list", "--all"}, []model.Instance{busy, other}},
		// The Orb dispatcher uses this inventory before create, resume and pause.
		{[]string{"orb", "list"}, []model.Instance{other}},
	} {
		done := make(chan struct{}, 1)
		var result commandResult
		var listErr error
		go func() {
			result, listErr = app.dispatch(ctx, model.Actor{UserLogin: busy.CreatedByUser}, commandRequest{args: tt.args, format: outputFormatJSON})
			done <- struct{}{}
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatalf("%v blocked behind an unrelated lifecycle operation", tt.args)
		}
		if listErr != nil || result.exitCode != 0 {
			t.Fatalf("%v: %+v, %v", tt.args, result, listErr)
		}
		var payload struct {
			Instances []instanceSummaryJSON `json:"instances"`
		}
		if err := json.Unmarshal([]byte(result.stdout), &payload); err != nil {
			t.Fatal(err)
		}
		if len(payload.Instances) != len(tt.want) {
			t.Fatalf("%v returned wrong inventory: %s", tt.args, result.stdout)
		}
		for i, inst := range tt.want {
			if item := payload.Instances[i]; item.Name != inst.Name || item.State != inst.State {
				t.Fatalf("list must report stored state for %s: %+v", inst.Name, item)
			}
		}
	}
	for _, inst := range []model.Instance{busy, other} {
		got, err := st.GetInstance(ctx, inst.Name)
		if err != nil || !reflect.DeepEqual(got, inst) {
			t.Fatalf("list changed stored state: got %+v, want %+v, err=%v", got, inst, err)
		}
	}
}

func TestTrimNodeName(t *testing.T) {
	if got := trimNodeName("node.example.", "fallback."); got != "node.example" {
		t.Fatalf("trimNodeName(primary) = %q, want %q", got, "node.example")
	}
	if got := trimNodeName("", "fallback."); got != "fallback" {
		t.Fatalf("trimNodeName(fallback) = %q, want %q", got, "fallback")
	}
}

func TestEnsureHostSignerPersistsKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "host_key")

	signer1, err := ensureHostSigner(path)
	if err != nil {
		t.Fatalf("ensureHostSigner(create): %v", err)
	}
	signer2, err := ensureHostSigner(path)
	if err != nil {
		t.Fatalf("ensureHostSigner(reuse): %v", err)
	}

	if !bytes.Equal(signer1.PublicKey().Marshal(), signer2.PublicKey().Marshal()) {
		t.Fatalf("public keys differ between create and reuse")
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat(%q): %v", path, err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("host key mode = %o, want 600", info.Mode().Perm())
	}
}

func TestHelpResultIncludesLifecycleCommands(t *testing.T) {
	result, err := (&App{}).cmdHelp(model.Actor{}, nil, outputFormatText)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"ssh srv [--json] <command>",
		"new <name> [--image NAME] [--template ID] [--cpus N] [--ram SIZE] [--pool NAME] [--rootfs-size SIZE] [--integration NAME]",
		"project-template create <name> <id>",
		"project-template delete <id>",
		"resize <name> [--cpus N] [--ram SIZE] [--pool NAME | --fixed-memory] [--rootfs-size SIZE]",
		"backup create <name>",
		"backup list <name>",
		"backup delete <name> <backup-id>",
		"List generation IDs and receipts.",
		"Verify all file hashes in the selected generation.",
		"export <name>",
		"import",
		"logs <name> [serial|firecracker]",
		"logs -f <name> <target>",
		"top [--interval DURATION]",
		"status",
		"restore <name> <backup-id>",
		"start <name>",
		"stop <name>",
		"restart <name>",
		"fsck <name>",
		"GLOBAL OPTIONS",
		"--json",
		"NEW AND RESIZE OPTIONS",
		"--cpus N",
		"--ram SIZE",
		"--pool NAME",
		"Pooled VMs use elastic memory",
		"use fixed mode for databases, JVMs, and caches",
		"--rootfs-size SIZE",
	} {
		if !strings.Contains(result.stdout, want) {
			t.Fatalf("helpResult() missing %q in %q", want, result.stdout)
		}
	}
}

func TestParseCommandRequestSupportsGlobalJSONFlag(t *testing.T) {
	req, err := parseCommandRequest([]string{"--json", "inspect", "alpha"})
	if err != nil {
		t.Fatalf("parseCommandRequest(): %v", err)
	}
	if req.format != outputFormatJSON {
		t.Fatalf("parseCommandRequest() format = %v, want %v", req.format, outputFormatJSON)
	}
	if !reflect.DeepEqual(req.args, []string{"inspect", "alpha"}) {
		t.Fatalf("parseCommandRequest() args = %#v", req.args)
	}
}

func TestMaybeUnsupportedJSONCommand(t *testing.T) {
	tests := []struct {
		name         string
		command      string
		format       outputFormat
		wantRejected bool
		wantStderr   string
	}{
		{name: "logs json rejected", command: "logs", format: outputFormatJSON, wantRejected: true, wantStderr: "logs does not support --json\n"},
		{name: "export json rejected", command: "export", format: outputFormatJSON, wantRejected: true, wantStderr: "export does not support --json\n"},
		{name: "import json rejected", command: "import", format: outputFormatJSON, wantRejected: true, wantStderr: "import does not support --json\n"},
		{name: "snapshot json rejected", command: "snapshot", format: outputFormatJSON, wantRejected: true, wantStderr: "snapshot does not support --json\n"},
		{name: "help json allowed", command: "help", format: outputFormatJSON},
		{name: "top json rejected", command: "top", format: outputFormatJSON, wantRejected: true, wantStderr: "top does not support --json\n"},
		{name: "list json allowed", command: "list", format: outputFormatJSON, wantRejected: false},
		{name: "logs text allowed", command: "logs", format: outputFormatText, wantRejected: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err, rejected := maybeUnsupportedJSONCommand(tt.command, tt.format)
			if rejected != tt.wantRejected {
				t.Fatalf("maybeUnsupportedJSONCommand() rejected = %v, want %v", rejected, tt.wantRejected)
			}
			if !tt.wantRejected {
				if err != nil {
					t.Fatalf("maybeUnsupportedJSONCommand() unexpected error = %v", err)
				}
				if result != (commandResult{}) {
					t.Fatalf("maybeUnsupportedJSONCommand() unexpected result = %#v", result)
				}
				return
			}
			if err == nil {
				t.Fatalf("maybeUnsupportedJSONCommand() error = nil, want non-nil")
			}
			if result.exitCode != 2 || result.stderr != tt.wantStderr {
				t.Fatalf("maybeUnsupportedJSONCommand() result = %#v, want stderr %q exitCode 2", result, tt.wantStderr)
			}
		})
	}
}

func TestDispatchHelpPermissions(t *testing.T) {
	app := &App{cfg: config.Config{AdminUsers: []string{"ops"}}}
	for _, tc := range []struct {
		topic       string
		admin, json bool
	}{
		{"disk move", true, true}, {"create", false, true},
		{"volume grow", true, true}, {"volume create", false, true}, {"volume attach", false, true},
		{"volume policy", true, true}, {"volume move", true, true},
		{"volume delete", false, true}, {"migration abort", true, true}, {"integration list", true, true}, {"orb bootstrap", false, false}, {"external-backup restore-vm", true, false}, {"help", false, true},
	} {
		for _, login := range []string{"ops", "owner"} {
			actor := model.Actor{UserLogin: login}
			args := strings.Fields("help " + tc.topic)
			res, err := app.dispatch(t.Context(), actor, commandRequest{args: args, format: outputFormatJSON})
			var got struct {
				Commands []commandHelp `json:"commands"`
			}
			if err != nil || json.Unmarshal([]byte(res.stdout), &got) != nil || len(got.Commands) != 1 {
				t.Fatal(tc.topic, res, err)
			}
			entry := got.Commands[0]
			if tc.topic == "orb bootstrap" && (entry.Synopsis != "orb bootstrap NAME --expect REQUEST_ID UUID CREATED_AT BACKEND_ID IMAGE" || !strings.Contains(entry.Description, "JSON credentials and generation on stdin")) {
				t.Fatal(entry)
			}
			if entry.AdminOnly != tc.admin || entry.SupportsJSON != tc.json || entry.Allowed != (!tc.admin || login == "ops") {
				t.Fatal(login, entry)
			}
			text, err := app.dispatch(t.Context(), actor, commandRequest{args: args})
			if err != nil || !strings.Contains(text.stdout, entry.Synopsis) || strings.Contains(text.stdout, "[denied") == entry.Allowed {
				t.Fatal(text, err)
			}
		}
	}
	if res, err := app.dispatch(t.Context(), model.Actor{}, commandRequest{args: []string{"help", "volume", "unknown"}}); err == nil || res.exitCode != 2 {
		t.Fatal(res, err)
	}
}

func TestParseTopArgsSupportsDurationAndSeconds(t *testing.T) {
	req, err := parseTopArgs([]string{"top", "--interval", "1500ms"})
	if err != nil {
		t.Fatalf("parseTopArgs(duration): %v", err)
	}
	if req.interval != 1500*time.Millisecond {
		t.Fatalf("parseTopArgs(duration) interval = %s, want 1.5s", req.interval)
	}

	req, err = parseTopArgs([]string{"top", "--interval", "2"})
	if err != nil {
		t.Fatalf("parseTopArgs(seconds): %v", err)
	}
	if req.interval != 2*time.Second {
		t.Fatalf("parseTopArgs(seconds) interval = %s, want 2s", req.interval)
	}
}

func TestParseTopArgsRejectsUnexpectedArguments(t *testing.T) {
	if _, err := parseTopArgs([]string{"top", "--interval", "100ms"}); err == nil || !strings.Contains(err.Error(), "interval must be at least 200ms") {
		t.Fatalf("parseTopArgs(short interval) error = %v", err)
	}
	if _, err := parseTopArgs([]string{"top", "--wat"}); err == nil || !strings.Contains(err.Error(), topUsage()) {
		t.Fatalf("parseTopArgs(unexpected) error = %v", err)
	}
}

func TestWatchTopExitKeyAcceptsCtrlC(t *testing.T) {
	quitCh := make(chan struct{}, 1)
	watchTopExitKey(bytes.NewBuffer([]byte{0x03}), quitCh)
	select {
	case <-quitCh:
	default:
		t.Fatal("watchTopExitKey() did not signal quit on Ctrl+C")
	}
}

func TestHandleTopSessionRequiresPTY(t *testing.T) {
	app := &App{}
	sess := newServiceTestSession(context.Background(), "", false, []string{"top"})

	exitCode, err := app.handleTopSession(sess, model.Actor{UserLogin: "alice@example.com"}, []string{"top"})
	if err == nil || err.Error() != "top requires a PTY (run with ssh -t)" {
		t.Fatalf("handleTopSession() error = %v", err)
	}
	if exitCode != 1 {
		t.Fatalf("handleTopSession() exitCode = %d, want 1", exitCode)
	}
	if got := sess.stderr.String(); got != "top requires a PTY (run with ssh -t)\n" {
		t.Fatalf("handleTopSession() stderr = %q", got)
	}
}

func TestHandleExportSessionRejectsPTY(t *testing.T) {
	app := &App{}
	sess := newServiceTestSession(context.Background(), "", true, []string{"export", "alpha"})

	exitCode, err := app.handleExportSession(sess, model.Actor{UserLogin: "alice@example.com"}, []string{"export", "alpha"})
	if err == nil || err.Error() != "export does not support PTY sessions" {
		t.Fatalf("handleExportSession() error = %v", err)
	}
	if exitCode != 1 {
		t.Fatalf("handleExportSession() exitCode = %d, want 1", exitCode)
	}
	if got := sess.stderr.String(); got != "export does not support PTY sessions\n" {
		t.Fatalf("handleExportSession() stderr = %q", got)
	}
}

func TestHandleImportSessionRejectsPTY(t *testing.T) {
	app := &App{}
	sess := newServiceTestSession(context.Background(), "", true, []string{"import"})

	exitCode, err := app.handleImportSession(sess, model.Actor{UserLogin: "alice@example.com"}, []string{"import"})
	if err == nil || err.Error() != "import does not support PTY sessions" {
		t.Fatalf("handleImportSession() error = %v", err)
	}
	if exitCode != 1 {
		t.Fatalf("handleImportSession() exitCode = %d, want 1", exitCode)
	}
	if got := sess.stderr.String(); got != "import does not support PTY sessions\n" {
		t.Fatalf("handleImportSession() stderr = %q", got)
	}
}

func TestHandleTopSessionRendersAndExitsOnQ(t *testing.T) {
	ctx := context.Background()
	st := newServiceTestStore(t)
	app := &App{
		cfg:         config.Config{MemoryMiB: 1024},
		log:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		store:       st,
		provisioner: &provision.Provisioner{},
	}

	inst := serviceTestInstance("alpha", model.StateReady, time.Date(2026, time.April, 15, 12, 0, 0, 0, time.UTC))
	if err := st.CreateInstance(ctx, inst); err != nil {
		t.Fatalf("CreateInstance(): %v", err)
	}

	sess := newServiceTestSession(ctx, "q", true, []string{"top", "--interval", "200ms"})
	exitCode, err := app.handleTopSession(sess, model.Actor{UserLogin: "alice@example.com"}, []string{"top", "--interval", "200ms"})
	if err != nil {
		t.Fatalf("handleTopSession(): %v", err)
	}
	if exitCode != 0 {
		t.Fatalf("handleTopSession() exitCode = %d, want 0", exitCode)
	}
	out := sess.stdout.String()
	for _, want := range []string{"\x1b[?1049h\x1b[?25l", "\x1b[H\x1b[J", "srv top", "alpha", "press q to exit", "\x1b[?25h\x1b[?1049l"} {
		if !strings.Contains(out, want) {
			t.Fatalf("handleTopSession() output missing %q\nfull output:\n%s", want, out)
		}
	}
	if !reflect.DeepEqual(sess.sentRequests, []string{"keepalive@openssh.com"}) {
		t.Fatalf("handleTopSession() sentRequests = %#v", sess.sentRequests)
	}
}

func TestReadTopSnapshotUsesMetricsAndConfiguredMemoryFallback(t *testing.T) {
	socketPath := filepath.Join(t.TempDir(), "vm-runner.sock")
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("net.Listen(unix): %v", err)
	}
	defer listener.Close()

	mux := http.NewServeMux()
	mux.HandleFunc("/vm/metrics", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Fatalf("metrics method = %s, want POST", r.Method)
		}
		var req vmrunner.MetricsRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("Decode(metrics request): %v", err)
		}
		if req.Name != "alpha" {
			t.Fatalf("metrics name = %q, want alpha", req.Name)
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(vmrunner.MetricsResponse{
			CPUUsageUsec:       12345,
			MemoryCurrentBytes: 256 << 20,
			MemoryLimitBytes:   0,
		}); err != nil {
			t.Fatalf("Encode(metrics response): %v", err)
		}
	})

	httpServer := &http.Server{Handler: mux}
	go func() {
		_ = httpServer.Serve(listener)
	}()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = httpServer.Shutdown(ctx)
	})

	ctx := context.Background()
	cfg := loadServiceTestConfig(t, map[string]string{"SRV_VM_RUNNER_SOCKET": socketPath})
	st := newServiceTestStore(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	prov, err := provision.New(cfg, logger, st)
	if err != nil {
		t.Fatalf("provision.New(): %v", err)
	}
	app := &App{cfg: cfg, log: logger, store: st, provisioner: prov}

	inst := serviceTestInstance("alpha", model.StateReady, time.Now().UTC().Add(-10*time.Minute))
	inst.FirecrackerPID = os.Getpid()
	inst.MemoryMiB = 4096
	inst.RootFSPath = filepath.Join(cfg.InstancesDir(), inst.Name, "rootfs.img")
	allocated := writeSparseServiceTestFile(t, inst.RootFSPath, inst.RootFSSizeBytes)
	if err := st.CreateInstance(ctx, inst); err != nil {
		t.Fatalf("CreateInstance(): %v", err)
	}

	snapshot, err := app.readTopSnapshot(ctx, model.Actor{UserLogin: "alice@example.com"})
	if err != nil {
		t.Fatalf("readTopSnapshot(): %v", err)
	}
	if len(snapshot.instances) != 1 {
		t.Fatalf("readTopSnapshot() instances = %#v", snapshot.instances)
	}
	got := snapshot.instances[0]
	if got.Name != inst.Name || got.State != model.StateReady || got.CPUUsageUsec != 12345 {
		t.Fatalf("readTopSnapshot() basic metrics = %#v", got)
	}
	if !got.HasLiveMetrics || got.MemoryCurrentBytes != 256<<20 || got.MemoryLimitBytes != inst.MemoryMiB*mib {
		t.Fatalf("readTopSnapshot() memory metrics = %#v", got)
	}
	if got.DiskAllocatedBytes != allocated || got.DiskLimitBytes != inst.RootFSSizeBytes {
		t.Fatalf("readTopSnapshot() disk metrics = %#v, allocated=%d", got, allocated)
	}
	if !got.HasUptime || got.Uptime <= 0 {
		t.Fatalf("readTopSnapshot() uptime = %#v", got)
	}
}

func TestTopInstanceUptimeUsesProcessStartTime(t *testing.T) {
	now := time.Now()
	inst := model.Instance{
		FirecrackerPID: os.Getpid(),
		UpdatedAt:      now.Add(time.Hour),
	}

	uptime, ok := topInstanceUptime(inst, now)
	if !ok {
		t.Fatal("topInstanceUptime() reported no uptime for current process")
	}
	if uptime < 0 {
		t.Fatalf("topInstanceUptime() = %s, want non-negative", uptime)
	}
	if uptime > 10*time.Minute {
		t.Fatalf("topInstanceUptime() = %s, unexpectedly large for test process", uptime)
	}
}

func TestRenderTopScreenFormatsLiveMetrics(t *testing.T) {
	prev := &topSnapshot{
		capturedAt: time.Date(2026, time.April, 15, 12, 0, 0, 0, time.UTC),
		instances: []topInstanceSnapshot{
			{Name: "alpha", State: model.StateReady, VCPUCount: 4, CPUUsageUsec: 1_000_000, NetRXBytes: 1024, NetTXBytes: 2048, HasLiveMetrics: true, HasNetStats: true, HasUptime: true, Uptime: 2*time.Hour + 12*time.Minute},
			{Name: "beta", State: model.StateStopped, DiskAllocatedBytes: 64 << 20, DiskLimitBytes: 4 << 30},
		},
	}
	snapshot := topSnapshot{
		capturedAt: prev.capturedAt.Add(time.Second),
		instances: []topInstanceSnapshot{
			{
				Name:               "alpha",
				State:              model.StateReady,
				VCPUCount:          4,
				CPUUsageUsec:       1_133_000,
				MemoryCurrentBytes: 811 << 20,
				MemoryLimitBytes:   8 << 30,
				DiskAllocatedBytes: 396 << 20,
				DiskLimitBytes:     20 << 30,
				NetRXBytes:         1024 + 1536,
				NetTXBytes:         2048 + 512,
				HasLiveMetrics:     true,
				HasNetStats:        true,
				HasUptime:          true,
				Uptime:             2*time.Hour + 13*time.Minute,
			},
			{Name: "beta", State: model.StateStopped, DiskAllocatedBytes: 64 << 20, DiskLimitBytes: 4 << 30},
		},
	}

	out := renderTopScreen(snapshot, prev, 12*time.Second, time.Second)
	for _, want := range []string{
		topEmphasize("srv top"),
		topMuted("uptime") + " 12s",
		topMuted("refresh") + " 1s",
		topMuted("visible") + " 2",
		topMuted("press q to exit"),
		topMuted("running") + " 1",
		topMuted("stopped") + " 1",
		topMuted("transition") + " 0",
		topMuted("failed") + " 0",
		topMuted("hot cpu") + " alpha",
		topMuted("hot mem") + " alpha",
		topMuted("hot disk") + " alpha",
		"VM",
		"STATUS",
		"CPU%",
		"MEM",
		"DISK",
		"NET RX",
		"NET TX",
		"UPTIME",
		"alpha",
		"running",
		"13.3%",
		formatTopUsage(811<<20, 8<<30),
		formatTopUsage(396<<20, 20<<30),
		"1.5 KiB/s",
		"512 B/s",
		"2h13m",
		"\x1b[38;2;0;121;76mrunning\x1b[0m",
		"\x1b[38;2;0;121;76m13.3%\x1b[0m",
		topMuted("MEM = live/configured RAM; pooled rows also show the pool name. DISK = host allocated/configured rootfs.\n"),
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("renderTopScreen() missing %q\nfull output:\n%s", want, out)
		}
	}
	if strings.Index(out, "alpha") > strings.Index(out, "beta") {
		t.Fatalf("renderTopScreen() rows were not sorted by CPU usage\nfull output:\n%s", out)
	}
}

func TestRenderTopScreenKeepsStableWidthAcrossRateChanges(t *testing.T) {
	prev := &topSnapshot{
		capturedAt: time.Date(2026, time.April, 15, 12, 0, 0, 0, time.UTC),
		instances: []topInstanceSnapshot{{
			Name:           "alpha",
			State:          model.StateReady,
			VCPUCount:      4,
			CPUUsageUsec:   1_000_000,
			NetRXBytes:     100,
			NetTXBytes:     100,
			HasLiveMetrics: true,
			HasNetStats:    true,
		}},
	}
	first := topSnapshot{
		capturedAt: prev.capturedAt.Add(time.Second),
		instances: []topInstanceSnapshot{{
			Name:               "alpha",
			State:              model.StateReady,
			VCPUCount:          4,
			CPUUsageUsec:       1_010_000,
			MemoryCurrentBytes: 256 << 20,
			MemoryLimitBytes:   8 << 30,
			DiskAllocatedBytes: 396 << 20,
			DiskLimitBytes:     20 << 30,
			NetRXBytes:         999,
			NetTXBytes:         999,
			HasLiveMetrics:     true,
			HasNetStats:        true,
		}},
	}
	second := topSnapshot{
		capturedAt: first.capturedAt.Add(time.Second),
		instances: []topInstanceSnapshot{{
			Name:               "alpha",
			State:              model.StateReady,
			VCPUCount:          4,
			CPUUsageUsec:       1_020_000,
			MemoryCurrentBytes: 256 << 20,
			MemoryLimitBytes:   8 << 30,
			DiskAllocatedBytes: 396 << 20,
			DiskLimitBytes:     20 << 30,
			NetRXBytes:         2 * 1024,
			NetTXBytes:         2 * 1024,
			HasLiveMetrics:     true,
			HasNetStats:        true,
		}},
	}
	firstOut := renderTopScreen(first, prev, 5*time.Second, time.Second)
	secondOut := renderTopScreen(second, &first, 6*time.Second, time.Second)
	firstLine := topTestFirstBoxLine(firstOut)
	secondLine := topTestFirstBoxLine(secondOut)
	if utf8.RuneCountInString(firstLine) != utf8.RuneCountInString(secondLine) {
		t.Fatalf("top width changed across rate updates\nfirst:  %q\nsecond: %q", firstLine, secondLine)
	}
}

func topTestFirstBoxLine(out string) string {
	for _, line := range strings.Split(strings.TrimSuffix(out, "\n"), "\n") {
		if strings.Contains(line, "┌") {
			return line
		}
	}
	return ""
}

func TestCmdResizeUpdatesStoppedInstance(t *testing.T) {
	ctx := context.Background()
	st := newServiceTestStore(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := loadServiceTestConfig(t, nil)
	cfg.VMRunnerSocketPath = serviceTestHotColdDiskSocket(t)
	cfg.Hostname, cfg.VCPUCount, cfg.MemoryMiB = "srv", 1, 1024
	prov, err := provision.New(cfg, logger, st)
	if err != nil {
		t.Fatalf("provision.New(): %v", err)
	}
	app := &App{cfg: cfg, log: logger, store: st, provisioner: prov}

	inst := serviceTestInstance("alpha", model.StateStopped, time.Date(2026, time.March, 29, 12, 0, 0, 0, time.UTC))
	inst.RootFSPath = filepath.Join(t.TempDir(), "rootfs.img")
	if err := os.WriteFile(inst.RootFSPath, []byte("rootfs"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateInstance(ctx, inst); err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}

	result, err := app.cmdResize(ctx, model.Actor{UserLogin: "alice@example.com"}, []string{"resize", inst.Name, "--cpus", "4", "--ram", "6G"}, outputFormatText)
	if err != nil {
		t.Fatalf("cmdResize(): %v", err)
	}
	if result.exitCode != 0 {
		t.Fatalf("cmdResize() exitCode = %d, want 0", result.exitCode)
	}
	for _, want := range []string{"resized: alpha\n", "state: stopped\n", "vcpus: 4\n", "memory: 6144 MiB\n"} {
		if !strings.Contains(result.stdout, want) {
			t.Fatalf("cmdResize() stdout missing %q\nfull output:\n%s", want, result.stdout)
		}
	}

	updated, err := st.GetInstance(ctx, inst.Name)
	if err != nil {
		t.Fatalf("GetInstance(): %v", err)
	}
	if updated.VCPUCount != 4 || updated.MemoryMiB != 6144 || updated.RootFSSizeBytes != inst.RootFSSizeBytes {
		t.Fatalf("updated instance = %#v", updated)
	}
	if !updated.UpdatedAt.After(inst.UpdatedAt) {
		t.Fatalf("updated timestamp did not advance: before=%s after=%s", inst.UpdatedAt, updated.UpdatedAt)
	}
}

func TestCmdPoolResize(t *testing.T) {
	ctx := context.Background()
	st := newServiceTestStore(t)
	cfg := loadServiceTestConfig(t, nil)
	dir, err := os.MkdirTemp("", "srv-pool-command-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	cfg.VMRunnerSocketPath = filepath.Join(dir, "runner.sock")
	listener, err := net.Listen("unix", cfg.VMRunnerSocketPath)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/pool/resize" {
			http.NotFound(w, r)
			return
		}
		var request json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"done": true, "request": request})
	})}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	prov, err := provision.New(cfg, logger, st)
	if err != nil {
		t.Fatal(err)
	}
	app := &App{cfg: cfg, store: st, provisioner: prov}
	now := time.Now().UTC()
	if err := st.CreateMemoryPool(ctx, model.MemoryPool{ID: "pool-id", Name: "pool-a", ReservedBytes: 2 << 30, CreatedAt: now, UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	for _, format := range []outputFormat{outputFormatText, outputFormatJSON} {
		result, err := app.cmdPool(ctx, model.Actor{}, []string{"pool", "resize", "pool-a", "--size=1G"}, format)
		if err != nil || result.exitCode != 0 {
			t.Fatalf("result = %+v, %v", result, err)
		}
		if format == outputFormatJSON {
			var payload memoryPoolActionJSON
			if err := json.Unmarshal([]byte(result.stdout), &payload); err != nil {
				t.Fatal(err)
			}
			if payload.Action != "pool-resized" || payload.Pool.ReservedBytes != 1<<30 || payload.Pool.Name != "pool-a" {
				t.Fatalf("payload = %+v", payload)
			}
		} else if !strings.Contains(result.stdout, "pool-resized: pool-a") {
			t.Fatalf("stdout = %s", result.stdout)
		}
	}
	for _, flags := range [][]string{nil, {"--size"}, {"--size", "0"}, {"--size", "bad"}, {"--size=1G", "--size=2G"}, {"--unknown=1G"}} {
		result, err := app.cmdPool(ctx, model.Actor{}, append([]string{"pool", "resize", "pool-a"}, flags...), outputFormatText)
		if err == nil || result.exitCode == 0 {
			t.Fatalf("flags %v accepted: %+v", flags, result)
		}
	}
	pool, err := st.GetMemoryPoolByName(ctx, "pool-a")
	if err != nil || pool.ReservedBytes != 1<<30 {
		t.Fatalf("stored pool = %+v, %v", pool, err)
	}
}

func TestCmdResizeMemoryPool(t *testing.T) {
	for _, kind := range []string{model.KindVM, model.KindOrb} {
		for _, tc := range []struct {
			name       string
			pooled     bool
			wantFixed  bool
			state      string
			flags      []string
			wantMemory int64
			wantErr    string
		}{
			{name: "join", flags: []string{"--pool", "target"}, wantMemory: 1024},
			{name: "leave", pooled: true, flags: []string{"--fixed-memory"}, wantFixed: true, wantMemory: 1024},
			{name: "leave and grow beyond pool", pooled: true, flags: []string{"--fixed-memory", "--ram", "3G"}, wantFixed: true, wantMemory: 3072},
			{name: "already fixed", flags: []string{"--fixed-memory"}, wantFixed: true, wantMemory: 1024},
			{name: "running cannot leave", pooled: true, state: model.StateReady, flags: []string{"--fixed-memory"}, wantErr: "must be stopped"},
			{name: "conflicting modes", pooled: true, flags: []string{"--pool", "target", "--fixed-memory"}, wantErr: "mutually exclusive"},
			{name: "switch and grow", pooled: true, flags: []string{"--pool=target", "--ram", "2G"}, wantMemory: 2048},
			{name: "missing pool", flags: []string{"--pool", "missing"}, wantErr: "does not exist"},
			{name: "too small", flags: []string{"--pool", "small"}, wantErr: "exceeds memory pool"},
			{name: "running", state: model.StateReady, flags: []string{"--pool", "target"}, wantErr: "must be stopped"},
		} {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				ctx := context.Background()
				st := newServiceTestStore(t)
				logger := slog.New(slog.NewTextHandler(io.Discard, nil))
				cfg := loadServiceTestConfig(t, nil)
				cfg.VMRunnerSocketPath = serviceTestHotColdDiskSocket(t)
				prov, err := provision.New(cfg, logger, st)
				if err != nil {
					t.Fatal(err)
				}
				app := &App{cfg: cfg, log: logger, store: st, provisioner: prov}
				now := time.Now().UTC()
				for name, size := range map[string]int64{"old": 1 << 30, "target": 2 << 30, "small": 512 << 20} {
					if err := st.CreateMemoryPool(ctx, model.MemoryPool{ID: name, Name: name, ReservedBytes: size, CreatedAt: now, UpdatedAt: now}); err != nil {
						t.Fatal(err)
					}
				}
				inst := serviceTestInstance("alpha", model.StateStopped, now)
				inst.Kind, inst.MemoryMiB = kind, 1024
				if tc.state != "" {
					inst.State = tc.state
				}
				if tc.pooled {
					inst.MemoryMode, inst.MemoryPoolID = model.MemoryModePool, "old"
				}
				inst.RootFSPath = filepath.Join(t.TempDir(), "rootfs.img")
				if err := os.WriteFile(inst.RootFSPath, []byte("rootfs"), 0600); err != nil {
					t.Fatal(err)
				}
				if err := st.CreateInstance(ctx, inst); err != nil {
					t.Fatal(err)
				}
				_, err = app.cmdResize(ctx, model.Actor{UserLogin: "alice@example.com"}, append([]string{"resize", inst.Name}, tc.flags...), outputFormatText)
				if tc.wantErr != "" {
					if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
						t.Fatalf("error = %v, want %q", err, tc.wantErr)
					}
				} else if err != nil {
					t.Fatal(err)
				}
				updated, err := st.GetInstance(ctx, inst.Name)
				if err != nil {
					t.Fatal(err)
				}
				if tc.wantErr != "" {
					if updated.MemoryPoolID != inst.MemoryPoolID || updated.MemoryMode != inst.MemoryMode || updated.MemoryMiB != inst.MemoryMiB {
						t.Fatalf("failed resize changed memory: %+v", updated)
					}
				} else if tc.wantFixed {
					if updated.MemoryPoolID != "" || updated.MemoryMode != model.MemoryModeFixed || updated.MemoryMiB != tc.wantMemory {
						t.Fatalf("unexpected fixed memory configuration: %+v", updated)
					}
				} else if updated.MemoryPoolID != "target" || !updated.UsesMemoryPool() || updated.MemoryMiB != tc.wantMemory {
					t.Fatalf("unexpected memory configuration: %+v", updated)
				}
			})
		}
	}
}

func TestCmdResizeDeniesOtherUsers(t *testing.T) {
	ctx := context.Background()
	st := newServiceTestStore(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := config.Config{Hostname: "srv", VCPUCount: 1, MemoryMiB: 1024}
	prov, err := provision.New(cfg, logger, st)
	if err != nil {
		t.Fatalf("provision.New(): %v", err)
	}
	app := &App{cfg: cfg, log: logger, store: st, provisioner: prov}

	inst := serviceTestInstance("alpha", model.StateStopped, time.Date(2026, time.March, 29, 12, 0, 0, 0, time.UTC))
	if err := st.CreateInstance(ctx, inst); err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}

	result, err := app.cmdResize(ctx, model.Actor{UserLogin: "bob@example.com"}, []string{"resize", inst.Name, "--cpus", "4"}, outputFormatText)
	if err == nil {
		t.Fatalf("cmdResize() error = nil, want non-nil")
	}
	if !strings.Contains(err.Error(), `instance "alpha" does not exist`) {
		t.Fatalf("cmdResize() error = %q", err.Error())
	}
	if !strings.Contains(result.stderr, `resize alpha: instance "alpha" does not exist`) {
		t.Fatalf("cmdResize() stderr = %q", result.stderr)
	}
}

func TestCmdFSCKChecksOwnedStoppedInstance(t *testing.T) {
	ctx := context.Background()
	st := newServiceTestStore(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := loadServiceTestConfig(t, nil)
	cfg.VMRunnerSocketPath = serviceTestHotColdDiskSocket(t)
	cfg.Hostname, cfg.VCPUCount, cfg.MemoryMiB = "srv", 1, 1024
	prov, err := provision.New(cfg, logger, st)
	if err != nil {
		t.Fatalf("provision.New(): %v", err)
	}
	app := &App{cfg: cfg, log: logger, store: st, provisioner: prov}

	inst := serviceTestInstance("alpha", model.StateStopped, time.Date(2026, time.March, 29, 12, 0, 0, 0, time.UTC))
	inst.RootFSPath = filepath.Join(t.TempDir(), "rootfs.img")
	if err := os.WriteFile(inst.RootFSPath, []byte("rootfs"), 0o644); err != nil {
		t.Fatalf("WriteFile(rootfs): %v", err)
	}
	if err := st.CreateInstance(ctx, inst); err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}

	binDir := filepath.Join(t.TempDir(), "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatalf("MkdirAll(bin): %v", err)
	}
	callsPath := filepath.Join(t.TempDir(), "calls")
	e2fsck := filepath.Join(binDir, "e2fsck")
	script := fmt.Sprintf("#!/bin/sh\necho e2fsck \"$@\" >> %q\nexit 0\n", callsPath)
	if err := os.WriteFile(e2fsck, []byte(script), 0o755); err != nil {
		t.Fatalf("WriteFile(e2fsck): %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	result, err := app.dispatch(ctx, model.Actor{UserLogin: "alice@example.com"}, commandRequest{args: []string{"fsck", inst.Name}})
	if err != nil {
		t.Fatalf("dispatch(fsck): %v", err)
	}
	if result.exitCode != 0 || result.stdout != "checked: alpha\nstate: stopped\n" {
		t.Fatalf("dispatch(fsck) result = %#v", result)
	}
	jsonResult, err := app.dispatch(ctx, model.Actor{UserLogin: "alice@example.com"}, commandRequest{
		args:   []string{"fsck", inst.Name},
		format: outputFormatJSON,
	})
	if err != nil {
		t.Fatalf("dispatch(fsck --json): %v", err)
	}
	var payload commandActionJSON
	if err := json.Unmarshal([]byte(jsonResult.stdout), &payload); err != nil {
		t.Fatalf("Unmarshal(fsck JSON): %v", err)
	}
	if payload.Action != "checked" || payload.Instance.Name != inst.Name || payload.Instance.State != model.StateStopped {
		t.Fatalf("fsck JSON payload = %#v", payload)
	}
	if strings.Contains(jsonResult.stdout, `"connect"`) {
		t.Fatalf("fsck JSON unexpectedly includes connect: %s", jsonResult.stdout)
	}
	calls, err := os.ReadFile(callsPath)
	if err != nil {
		t.Fatalf("ReadFile(calls): %v", err)
	}
	wantCalls := fmt.Sprintf("e2fsck -f -p %s\ne2fsck -f -p %s\n", inst.RootFSPath, inst.RootFSPath)
	if string(calls) != wantCalls {
		t.Fatalf("fsck calls = %q, want %q", string(calls), wantCalls)
	}
}

func TestCmdFSCKDeniesOtherUsers(t *testing.T) {
	ctx := context.Background()
	st := newServiceTestStore(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := config.Config{Hostname: "srv"}
	prov, err := provision.New(cfg, logger, st)
	if err != nil {
		t.Fatalf("provision.New(): %v", err)
	}
	app := &App{cfg: cfg, log: logger, store: st, provisioner: prov}

	inst := serviceTestInstance("alpha", model.StateStopped, time.Date(2026, time.March, 29, 12, 0, 0, 0, time.UTC))
	if err := st.CreateInstance(ctx, inst); err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}

	result, err := app.cmdFSCK(ctx, model.Actor{UserLogin: "bob@example.com"}, []string{"fsck", inst.Name}, outputFormatText)
	if err == nil || !strings.Contains(err.Error(), `instance "alpha" does not exist`) {
		t.Fatalf("cmdFSCK() error = %v, want hidden instance error", err)
	}
	if !strings.Contains(result.stderr, `fsck alpha: instance "alpha" does not exist`) {
		t.Fatalf("cmdFSCK() stderr = %q", result.stderr)
	}
}

func TestCmdWazuhOptsVMInAndOut(t *testing.T) {
	ctx := context.Background()
	st := newServiceTestStore(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := config.Config{Hostname: "srv", AdminUsers: []string{"ops@example.com"}}
	prov, err := provision.New(cfg, logger, st)
	if err != nil {
		t.Fatalf("provision.New(): %v", err)
	}
	app := &App{cfg: cfg, log: logger, store: st, provisioner: prov}
	admin := model.Actor{UserLogin: "ops@example.com"}

	inst := serviceTestInstance("alpha", model.StateStopped, time.Date(2026, time.March, 29, 12, 0, 0, 0, time.UTC))
	if err := st.CreateInstance(ctx, inst); err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}
	if on, err := st.WazuhOptIn(ctx, inst.ID); err != nil || on {
		t.Fatalf("new instance opt-in = %t, %v, want opted out", on, err)
	}

	for _, step := range []struct {
		verb string
		want bool
	}{{"enable", true}, {"disable", false}} {
		result, err := app.dispatch(ctx, admin, commandRequest{args: []string{"wazuh", step.verb, inst.Name}})
		if err != nil || result.exitCode != 0 || result.stdout != "wazuh-"+step.verb+": alpha\n" {
			t.Fatalf("dispatch(wazuh %s) = %#v, %v", step.verb, result, err)
		}
		if on, err := st.WazuhOptIn(ctx, inst.ID); err != nil || on != step.want {
			t.Fatalf("after wazuh %s: opt-in = %t, %v", step.verb, on, err)
		}
	}

	result, err := app.dispatch(ctx, admin, commandRequest{args: []string{"wazuh", "enable"}})
	if err == nil || result.exitCode != 2 || !strings.Contains(result.stderr, "usage: wazuh enable|disable <name>") {
		t.Fatalf("dispatch(wazuh enable) = %#v, %v, want usage error", result, err)
	}
}

func TestCmdLogsReturnsRecentOutput(t *testing.T) {
	ctx := context.Background()
	st := newServiceTestStore(t)
	app := &App{
		cfg:   config.Config{Hostname: "srv"},
		log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		store: st,
	}

	inst := serviceTestInstance("alpha", model.StateReady, time.Date(2026, time.March, 29, 12, 0, 0, 0, time.UTC))
	baseDir := t.TempDir()
	inst.SerialLogPath = filepath.Join(baseDir, "serial.log")
	inst.LogPath = filepath.Join(baseDir, "firecracker.log")
	if err := os.WriteFile(inst.SerialLogPath, []byte("serial-1\nserial-2\n"), 0o644); err != nil {
		t.Fatalf("WriteFile(serial): %v", err)
	}
	if err := os.WriteFile(inst.LogPath, []byte("fc-1\nfc-2\n"), 0o644); err != nil {
		t.Fatalf("WriteFile(firecracker): %v", err)
	}
	if err := st.CreateInstance(ctx, inst); err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}

	result, err := app.cmdLogsRequest(ctx, model.Actor{UserLogin: "alice@example.com"}, logsRequest{name: inst.Name, target: logTargetAll})
	if err != nil {
		t.Fatalf("cmdLogsRequest(): %v", err)
	}
	for _, want := range []string{"serial-log: " + inst.SerialLogPath + "\n", "serial-1\n", "serial-2\n", "firecracker-log: " + inst.LogPath + "\n", "fc-1\n", "fc-2\n"} {
		if !strings.Contains(result.stdout, want) {
			t.Fatalf("cmdLogsRequest() stdout missing %q\nfull output:\n%s", want, result.stdout)
		}
	}
	serialIndex := strings.Index(result.stdout, "serial-log: ")
	firecrackerIndex := strings.Index(result.stdout, "firecracker-log: ")
	if serialIndex < 0 || firecrackerIndex < 0 || serialIndex >= firecrackerIndex {
		t.Fatalf("cmdLogsRequest() stdout did not keep serial before firecracker:\n%s", result.stdout)
	}
}

func TestCmdLogsCanSelectSingleSurface(t *testing.T) {
	ctx := context.Background()
	st := newServiceTestStore(t)
	app := &App{
		cfg:   config.Config{Hostname: "srv"},
		log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		store: st,
	}

	inst := serviceTestInstance("alpha", model.StateReady, time.Date(2026, time.March, 29, 12, 0, 0, 0, time.UTC))
	baseDir := t.TempDir()
	inst.SerialLogPath = filepath.Join(baseDir, "serial.log")
	inst.LogPath = filepath.Join(baseDir, "firecracker.log")
	if err := os.WriteFile(inst.LogPath, []byte("fc-only\n"), 0o644); err != nil {
		t.Fatalf("WriteFile(firecracker): %v", err)
	}
	if err := st.CreateInstance(ctx, inst); err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}

	result, err := app.cmdLogsRequest(ctx, model.Actor{UserLogin: "alice@example.com"}, logsRequest{name: inst.Name, target: logTargetFirecracker})
	if err != nil {
		t.Fatalf("cmdLogsRequest(): %v", err)
	}
	if strings.Contains(result.stdout, "serial-log: ") {
		t.Fatalf("cmdLogsRequest() unexpectedly included serial output:\n%s", result.stdout)
	}
	if !strings.Contains(result.stdout, "firecracker-log: "+inst.LogPath+"\n") {
		t.Fatalf("cmdLogsRequest() stdout = %q", result.stdout)
	}
}

func TestCmdLogsSanitizesSerialOutputOnly(t *testing.T) {
	ctx := context.Background()
	st := newServiceTestStore(t)
	app := &App{
		cfg:   config.Config{Hostname: "srv"},
		log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		store: st,
	}

	inst := serviceTestInstance("alpha", model.StateReady, time.Date(2026, time.March, 29, 12, 0, 0, 0, time.UTC))
	baseDir := t.TempDir()
	inst.SerialLogPath = filepath.Join(baseDir, "serial.log")
	inst.LogPath = filepath.Join(baseDir, "firecracker.log")
	serialPayload := []byte("prefix\x1b[43;1Rsuffix\nname\x1b]0;title\adone\nutf8: \xc4\x9b\nxy\x01\tz\r\n")
	if err := os.WriteFile(inst.SerialLogPath, serialPayload, 0o644); err != nil {
		t.Fatalf("WriteFile(serial): %v", err)
	}
	firecrackerPayload := []byte("fc\x1b[43;1Rraw\n")
	if err := os.WriteFile(inst.LogPath, firecrackerPayload, 0o644); err != nil {
		t.Fatalf("WriteFile(firecracker): %v", err)
	}
	if err := st.CreateInstance(ctx, inst); err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}

	serialResult, err := app.cmdLogsRequest(ctx, model.Actor{UserLogin: "alice@example.com"}, logsRequest{name: inst.Name, target: logTargetSerial})
	if err != nil {
		t.Fatalf("cmdLogsRequest(serial): %v", err)
	}
	utf8Line := "utf8: " + string([]byte{0xc4, 0x9b}) + "\n"
	for _, want := range []string{"prefixsuffix\n", "namedone\n", utf8Line, "xy\tz\r\n"} {
		if !strings.Contains(serialResult.stdout, want) {
			t.Fatalf("cmdLogsRequest(serial) stdout missing %q\nfull output:\n%s", want, serialResult.stdout)
		}
	}
	if strings.Contains(serialResult.stdout, "\x1b[") || strings.Contains(serialResult.stdout, "\x1b]") {
		t.Fatalf("cmdLogsRequest(serial) leaked escape sequences:\n%s", serialResult.stdout)
	}

	firecrackerResult, err := app.cmdLogsRequest(ctx, model.Actor{UserLogin: "alice@example.com"}, logsRequest{name: inst.Name, target: logTargetFirecracker})
	if err != nil {
		t.Fatalf("cmdLogsRequest(firecracker): %v", err)
	}
	if !strings.Contains(firecrackerResult.stdout, string(firecrackerPayload)) {
		t.Fatalf("cmdLogsRequest(firecracker) stdout = %q, want raw payload %q", firecrackerResult.stdout, string(firecrackerPayload))
	}
}

func TestCmdLogsPreservesTrailingPartialLine(t *testing.T) {
	ctx := context.Background()
	st := newServiceTestStore(t)
	app := &App{
		cfg:   config.Config{Hostname: "srv"},
		log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		store: st,
	}

	inst := serviceTestInstance("alpha", model.StateReady, time.Date(2026, time.March, 29, 12, 0, 0, 0, time.UTC))
	inst.SerialLogPath = filepath.Join(t.TempDir(), "serial.log")
	if err := os.WriteFile(inst.SerialLogPath, []byte("login: "), 0o644); err != nil {
		t.Fatalf("WriteFile(serial): %v", err)
	}
	if err := st.CreateInstance(ctx, inst); err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}

	result, err := app.cmdLogsRequest(ctx, model.Actor{UserLogin: "alice@example.com"}, logsRequest{name: inst.Name, target: logTargetSerial})
	if err != nil {
		t.Fatalf("cmdLogsRequest(serial): %v", err)
	}
	if !strings.HasSuffix(result.stdout, "login: ") {
		t.Fatalf("cmdLogsRequest(serial) should preserve trailing partial line:\n%s", result.stdout)
	}
	if strings.Contains(result.stdout, "login: \n") {
		t.Fatalf("cmdLogsRequest(serial) injected a newline into trailing partial line:\n%s", result.stdout)
	}
}

func TestReadLastLinesSplitsLongChunkWithoutError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "serial.log")
	payload := bytes.Repeat([]byte("a"), maxLogChunkBytes+17)
	if err := os.WriteFile(path, payload, 0o644); err != nil {
		t.Fatalf("WriteFile(serial): %v", err)
	}

	lines, offset, exists, err := readLastLines(path, 4)
	if err != nil {
		t.Fatalf("readLastLines(): %v", err)
	}
	if !exists {
		t.Fatalf("readLastLines() exists = false, want true")
	}
	if offset != int64(len(payload)) {
		t.Fatalf("readLastLines() offset = %d, want %d", offset, len(payload))
	}
	if got := strings.Join(lines, ""); got != string(payload) {
		t.Fatalf("readLastLines() lost data for long chunk: got %d bytes, want %d", len(got), len(payload))
	}
}

func TestStreamLogOutputFollowsSingleLog(t *testing.T) {
	oldPollInterval := logFollowPollInterval
	oldKeepAliveInterval := logFollowKeepAliveInterval
	logFollowPollInterval = 10 * time.Millisecond
	logFollowKeepAliveInterval = time.Hour
	t.Cleanup(func() {
		logFollowPollInterval = oldPollInterval
		logFollowKeepAliveInterval = oldKeepAliveInterval
	})

	inst := serviceTestInstance("alpha", model.StateReady, time.Date(2026, time.March, 29, 12, 0, 0, 0, time.UTC))
	inst.SerialLogPath = filepath.Join(t.TempDir(), "serial.log")
	if err := os.WriteFile(inst.SerialLogPath, []byte("serial-1\n"), 0o644); err != nil {
		t.Fatalf("WriteFile(serial): %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	output := &lockedBuffer{}
	done := make(chan error, 1)
	go func() {
		done <- streamLogOutput(ctx, output, inst, logTargetSerial, nil)
	}()

	waitForOutput(t, output, "serial-1\n")
	file, err := os.OpenFile(inst.SerialLogPath, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatalf("OpenFile(serial): %v", err)
	}
	if _, err := io.WriteString(file, "serial-2\n"); err != nil {
		_ = file.Close()
		t.Fatalf("WriteString(serial): %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("Close(serial): %v", err)
	}
	waitForOutput(t, output, "serial-2\n")

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("streamLogOutput(): %v", err)
	}
	if strings.Contains(output.String(), "firecracker-log:") {
		t.Fatalf("streamLogOutput() unexpectedly included firecracker output:\n%s", output.String())
	}
}

func TestStreamLogOutputReturnsKeepAliveError(t *testing.T) {
	oldPollInterval := logFollowPollInterval
	oldKeepAliveInterval := logFollowKeepAliveInterval
	logFollowPollInterval = time.Hour
	logFollowKeepAliveInterval = 10 * time.Millisecond
	t.Cleanup(func() {
		logFollowPollInterval = oldPollInterval
		logFollowKeepAliveInterval = oldKeepAliveInterval
	})

	inst := serviceTestInstance("alpha", model.StateReady, time.Date(2026, time.March, 29, 12, 0, 0, 0, time.UTC))
	inst.SerialLogPath = filepath.Join(t.TempDir(), "serial.log")
	if err := os.WriteFile(inst.SerialLogPath, []byte("serial-1\n"), 0o644); err != nil {
		t.Fatalf("WriteFile(serial): %v", err)
	}

	keepAliveErr := errors.New("keepalive failed")
	output := &lockedBuffer{}
	done := make(chan error, 1)
	go func() {
		done <- streamLogOutput(context.Background(), output, inst, logTargetSerial, func() error {
			return keepAliveErr
		})
	}()

	select {
	case err := <-done:
		if !errors.Is(err, keepAliveErr) {
			t.Fatalf("streamLogOutput() error = %v, want %v", err, keepAliveErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("streamLogOutput() did not return keepalive error")
	}
}

func TestStreamLogOutputSanitizesSplitEscapeSequence(t *testing.T) {
	oldPollInterval := logFollowPollInterval
	oldKeepAliveInterval := logFollowKeepAliveInterval
	logFollowPollInterval = 10 * time.Millisecond
	logFollowKeepAliveInterval = time.Hour
	t.Cleanup(func() {
		logFollowPollInterval = oldPollInterval
		logFollowKeepAliveInterval = oldKeepAliveInterval
	})

	inst := serviceTestInstance("alpha", model.StateReady, time.Date(2026, time.March, 29, 12, 0, 0, 0, time.UTC))
	inst.SerialLogPath = filepath.Join(t.TempDir(), "serial.log")
	if err := os.WriteFile(inst.SerialLogPath, []byte("prefix\x1b[6"), 0o644); err != nil {
		t.Fatalf("WriteFile(serial): %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	output := &lockedBuffer{}
	done := make(chan error, 1)
	go func() {
		done <- streamLogOutput(ctx, output, inst, logTargetSerial, nil)
	}()

	waitForOutput(t, output, "serial-log: ")
	file, err := os.OpenFile(inst.SerialLogPath, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatalf("OpenFile(serial): %v", err)
	}
	if _, err := io.WriteString(file, "n suffix\n"); err != nil {
		_ = file.Close()
		t.Fatalf("WriteString(serial): %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("Close(serial): %v", err)
	}
	waitForOutput(t, output, "prefix suffix\n")

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("streamLogOutput(): %v", err)
	}
	if strings.Contains(output.String(), "\x1b[") || strings.Contains(output.String(), "[6n") {
		t.Fatalf("streamLogOutput() leaked split escape sequence:\n%s", output.String())
	}
}

func TestParseNewArgs(t *testing.T) {
	tests := []struct {
		name     string
		args     []string
		wantName string
		wantOpts provision.CreateOptions
		wantInts []string
		wantErr  string
	}{
		{
			name:     "selects image alongside sizing",
			args:     []string{"new", "--image=debian-13", "demo", "--ram", "1G"},
			wantName: "demo",
			wantOpts: provision.CreateOptions{Image: "debian-13", MemoryMiB: 1024},
		},
		{
			name:    "rejects duplicate images",
			args:    []string{"new", "demo", "--image", "arch", "--image", "debian-13"},
			wantErr: "--image requires one non-empty image name",
		},
		{
			name:    "rejects empty image",
			args:    []string{"new", "demo", "--image="},
			wantErr: "--image requires one non-empty image name",
		},
		{
			name:     "parses name before flags",
			args:     []string{"new", "demo", "--cpus", "2", "--ram", "4G", "--rootfs-size", "12G"},
			wantName: "demo",
			wantOpts: provision.CreateOptions{VCPUCount: 2, MemoryMiB: 4096, RootFSSizeBytes: 12 << 30},
		},
		{
			name:     "parses project template",
			args:     []string{"new", "demo", "--image", "amp-orb", "--template", "prepared"},
			wantName: "demo",
			wantOpts: provision.CreateOptions{Image: "amp-orb", Template: "prepared"},
		},
		{
			name: "rejects template traversal", args: []string{"new", "demo", "--template", "../other"},
			wantErr: "--template requires",
		},
		{
			name: "rejects duplicate template", args: []string{"new", "demo", "--template", "a", "--template", "b"},
			wantErr: "--template requires",
		},
		{
			name:     "parses flags before name and plain mib values",
			args:     []string{"new", "--ram=1536", "--cpus=4", "demo"},
			wantName: "demo",
			wantOpts: provision.CreateOptions{VCPUCount: 4, MemoryMiB: 1536},
		},
		{
			name:     "parses integration flags",
			args:     []string{"new", "demo", "--integration", "openai", "--integration=github-api"},
			wantName: "demo",
			wantInts: []string{"openai", "github-api"},
		},
		{
			name:     "parses external-only guest network",
			args:     []string{"new", "demo", "--guest-network", "external-only"},
			wantName: "demo",
			wantOpts: provision.CreateOptions{GuestNetwork: model.GuestNetworkExternalOnly},
		},
		{
			name:     "parses host guest network",
			args:     []string{"new", "demo", "--guest-network", "host"},
			wantName: "demo",
			wantOpts: provision.CreateOptions{GuestNetwork: model.GuestNetworkHost},
		},
		{
			name:     "parses explicit tailnet default",
			args:     []string{"new", "demo", "--guest-network=tailnet"},
			wantName: "demo",
			wantOpts: provision.CreateOptions{},
		},
		{
			name:    "rejects unknown guest network",
			args:    []string{"new", "demo", "--guest-network", "plain"},
			wantErr: "--guest-network must be tailnet, host or external-only",
		},
		{
			name:    "rejects unknown options",
			args:    []string{"new", "demo", "--wat", "1"},
			wantErr: `unknown option "--wat"`,
		},
		{
			name:    "requires a name",
			args:    []string{"new", "--cpus", "2"},
			wantErr: newUsage(),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotName, gotOpts, gotIntegrations, err := parseNewArgs(tt.args)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("parseNewArgs() error = %v, want substring %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseNewArgs() error = %v", err)
			}
			if gotName != tt.wantName {
				t.Fatalf("parseNewArgs() name = %q, want %q", gotName, tt.wantName)
			}
			if !reflect.DeepEqual(gotOpts, tt.wantOpts) {
				t.Fatalf("parseNewArgs() opts = %#v, want %#v", gotOpts, tt.wantOpts)
			}
			if !reflect.DeepEqual(gotIntegrations, tt.wantInts) {
				t.Fatalf("parseNewArgs() integrations = %#v, want %#v", gotIntegrations, tt.wantInts)
			}
		})
	}
}

func TestParseNewArgsHegelSizingFlags(t *testing.T) {
	sizeUnits := []string{"", "b", "B", "k", "kb", "KiB", "m", "mb", "MiB", "g", "gb", "GiB"}
	unitMultipliers := map[string]int64{
		"b":   1,
		"k":   1 << 10,
		"kb":  1 << 10,
		"kib": 1 << 10,
		"m":   1 << 20,
		"mb":  1 << 20,
		"mib": 1 << 20,
		"g":   1 << 30,
		"gb":  1 << 30,
		"gib": 1 << 30,
	}
	orders := [][3]int{
		{0, 1, 2},
		{0, 2, 1},
		{1, 0, 2},
		{1, 2, 0},
		{2, 0, 1},
		{2, 1, 0},
	}
	flagArgs := func(key, value string, equals bool) []string {
		if equals {
			return []string{key + "=" + value}
		}
		return []string{key, value}
	}
	sizeLiteral := func(number int64, suffix string) string {
		return strconv.FormatInt(number, 10) + suffix
	}
	sizeBytes := func(number int64, suffix string) int64 {
		if suffix == "" {
			return number * mib
		}
		return number * unitMultipliers[strings.ToLower(suffix)]
	}

	t.Run("sizing flags", func(t *testing.T) {
		hegel.Test(t, func(ht *hegel.T) {
			name := hegel.Draw(ht, hegel.SampledFrom([]string{"demo", "demo-1", "alpha"}))
			cpus := hegel.Draw(ht, hegel.Integers[int64](1, config.MaxVCPUCount))
			ramNumber := hegel.Draw(ht, hegel.Integers[int64](1, 64))
			ramSuffix := hegel.Draw(ht, hegel.SampledFrom(sizeUnits))
			rootNumber := hegel.Draw(ht, hegel.Integers[int64](1, 128))
			rootSuffix := hegel.Draw(ht, hegel.SampledFrom(sizeUnits))
			order := orders[hegel.Draw(ht, hegel.Integers(0, len(orders)-1))]
			namePosition := hegel.Draw(ht, hegel.Integers(0, len(order)))

			flags := [][]string{
				flagArgs("--cpus", strconv.FormatInt(cpus, 10), hegel.Draw(ht, hegel.Booleans())),
				flagArgs("--ram", sizeLiteral(ramNumber, ramSuffix), hegel.Draw(ht, hegel.Booleans())),
				flagArgs("--rootfs-size", sizeLiteral(rootNumber, rootSuffix), hegel.Draw(ht, hegel.Booleans())),
			}
			args := []string{"new"}
			for pos, flagIndex := range order {
				if pos == namePosition {
					args = append(args, name)
				}
				args = append(args, flags[flagIndex]...)
			}
			if namePosition == len(order) {
				args = append(args, name)
			}

			gotName, gotOpts, gotIntegrations, err := parseNewArgs(args)
			if err != nil {
				ht.Fatalf("parseNewArgs(%#v): %v", args, err)
			}
			wantOpts := provision.CreateOptions{
				VCPUCount:       cpus,
				MemoryMiB:       bytesToMiBCeil(sizeBytes(ramNumber, ramSuffix)),
				RootFSSizeBytes: sizeBytes(rootNumber, rootSuffix),
			}
			if gotName != name {
				ht.Fatalf("parseNewArgs(%#v) name = %q, want %q", args, gotName, name)
			}
			if !reflect.DeepEqual(gotOpts, wantOpts) {
				ht.Fatalf("parseNewArgs(%#v) opts = %#v, want %#v", args, gotOpts, wantOpts)
			}
			if len(gotIntegrations) != 0 {
				ht.Fatalf("parseNewArgs(%#v) integrations = %#v, want none", args, gotIntegrations)
			}
		}, hegel.WithTestCases(200))
	})
}

func TestParseNewArgsHegelRejectsInvalidInputs(t *testing.T) {
	validNames := []string{"demo", "demo-1", "alpha"}
	badUnits := []string{"x", "mi", "GiBB", "bytes", "%", "k b"}
	valueForFlag := func(flag string) string {
		switch flag {
		case "--cpus":
			return "2"
		case "--ram", "--rootfs-size":
			return "2G"
		case "--pool":
			return "pool-a"
		default:
			return "openai"
		}
	}
	assertRejected := func(ht *hegel.T, args []string, wantErr string) {
		ht.Helper()
		_, _, _, err := parseNewArgs(args)
		if err == nil || !strings.Contains(err.Error(), wantErr) {
			ht.Fatalf("parseNewArgs(%#v) error = %v, want substring %q", args, err, wantErr)
		}
	}

	t.Run("duplicate flags", func(t *testing.T) {
		hegel.Test(t, func(ht *hegel.T) {
			flag := hegel.Draw(ht, hegel.SampledFrom([]string{"--cpus", "--ram", "--rootfs-size", "--pool"}))
			value := valueForFlag(flag)
			args := []string{"new", hegel.Draw(ht, hegel.SampledFrom(validNames)), flag, value, flag, value}
			assertRejected(ht, args, flag+" specified more than once")
		}, hegel.WithTestCases(100))
	})

	t.Run("missing values", func(t *testing.T) {
		hegel.Test(t, func(ht *hegel.T) {
			flag := hegel.Draw(ht, hegel.SampledFrom([]string{"--cpus", "--ram", "--rootfs-size", "--pool", "--integration"}))
			args := []string{"new", hegel.Draw(ht, hegel.SampledFrom(validNames)), flag}
			assertRejected(ht, args, "missing value for "+flag)
		}, hegel.WithTestCases(100))
	})

	t.Run("bad size units", func(t *testing.T) {
		hegel.Test(t, func(ht *hegel.T) {
			flag := hegel.Draw(ht, hegel.SampledFrom([]string{"--ram", "--rootfs-size"}))
			number := hegel.Draw(ht, hegel.Integers[int64](1, 1_000_000))
			unit := hegel.Draw(ht, hegel.SampledFrom(badUnits))
			args := []string{"new", hegel.Draw(ht, hegel.SampledFrom(validNames)), flag, strconv.FormatInt(number, 10) + unit}
			assertRejected(ht, args, "unknown size unit")
		}, hegel.WithTestCases(100))
	})

	t.Run("zero and negative sizes", func(t *testing.T) {
		hegel.Test(t, func(ht *hegel.T) {
			flag := hegel.Draw(ht, hegel.SampledFrom([]string{"--ram", "--rootfs-size"}))
			number := hegel.Draw(ht, hegel.Integers[int64](-1_000_000, 0))
			unit := hegel.Draw(ht, hegel.SampledFrom([]string{"", "b", "KiB", "m", "G"}))
			args := []string{"new", hegel.Draw(ht, hegel.SampledFrom(validNames)), flag, strconv.FormatInt(number, 10) + unit}
			assertRejected(ht, args, "parse "+flag)
		}, hegel.WithTestCases(100))
	})

	t.Run("extra names", func(t *testing.T) {
		hegel.Test(t, func(ht *hegel.T) {
			name := hegel.Draw(ht, hegel.SampledFrom(validNames))
			extra := hegel.Draw(ht, hegel.SampledFrom([]string{"other", "extra-1", "beta"}))
			args := []string{"new", name, extra}
			assertRejected(ht, args, "unexpected argument")
		}, hegel.WithTestCases(100))
	})
}

func TestParseIntegrationAddArgs(t *testing.T) {
	tests := []struct {
		name     string
		args     []string
		wantKind string
		wantName string
		wantOpts integrationAddOptions
		wantErr  string
	}{
		{
			name:     "parses bearer auth and header envs",
			args:     []string{"integration", "add", "http", "openai", "--target", "https://api.openai.com/base", "--header", "X-App:srv", "--header-env", "X-Token:SRV_SECRET_TOKEN", "--bearer-env", "SRV_SECRET_OPENAI_PROD"},
			wantKind: "http",
			wantName: "openai",
			wantOpts: integrationAddOptions{
				TargetURL: "https://api.openai.com/base",
				AuthMode:  model.IntegrationAuthBearerEnv,
				BearerEnv: "SRV_SECRET_OPENAI_PROD",
				Headers: []model.IntegrationHeader{
					{Name: "X-App", Value: "srv"},
					{Name: "X-Token", Env: "SRV_SECRET_TOKEN"},
				},
			},
		},
		{
			name:    "rejects secret envs without prefix",
			args:    []string{"integration", "add", "http", "openai", "--target", "https://api.openai.com", "--bearer-env", "OPENAI_TOKEN"},
			wantErr: "secret env name must start with SRV_SECRET_",
		},
		{
			name:    "rejects mixed bearer and basic auth",
			args:    []string{"integration", "add", "http", "openai", "--target", "https://api.openai.com", "--bearer-env", "SRV_SECRET_OPENAI_PROD", "--basic-user", "alice", "--basic-password-env", "SRV_SECRET_BASIC"},
			wantErr: "bearer auth and basic auth cannot be combined",
		},
		{
			name:    "rejects targets with user info",
			args:    []string{"integration", "add", "http", "openai", "--target", "https://alice:secret@example.com/api"},
			wantErr: "target URL must not include user info",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotKind, gotName, gotOpts, err := parseIntegrationAddArgs(tt.args)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("parseIntegrationAddArgs() error = %v, want substring %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseIntegrationAddArgs() error = %v", err)
			}
			if gotKind != tt.wantKind || gotName != tt.wantName {
				t.Fatalf("parseIntegrationAddArgs() kind/name = %q/%q, want %q/%q", gotKind, gotName, tt.wantKind, tt.wantName)
			}
			if !reflect.DeepEqual(gotOpts, tt.wantOpts) {
				t.Fatalf("parseIntegrationAddArgs() opts = %#v, want %#v", gotOpts, tt.wantOpts)
			}
		})
	}
}

func TestParseResizeArgs(t *testing.T) {
	tests := []struct {
		name     string
		args     []string
		wantName string
		wantOpts provision.CreateOptions
		wantErr  string
	}{
		{
			name:     "parses name and one flag",
			args:     []string{"resize", "demo", "--rootfs-size", "12G"},
			wantName: "demo",
			wantOpts: provision.CreateOptions{RootFSSizeBytes: 12 << 30},
		},
		{
			name:    "requires at least one option",
			args:    []string{"resize", "demo"},
			wantErr: "resize requires at least one of --cpus, --ram, --pool, --fixed-memory, or --rootfs-size",
		},
		{
			name: "empty pool", args: []string{"resize", "demo", "--pool="}, wantErr: "--pool cannot be empty",
		},
		{
			name: "duplicate pool", args: []string{"resize", "demo", "--pool=a", "--pool=b"}, wantErr: "--pool specified more than once",
		},
		{name: "fixed before name", args: []string{"resize", "--fixed-memory", "demo"}, wantName: "demo", wantOpts: provision.CreateOptions{FixedMemory: true}},
		{name: "duplicate fixed", args: []string{"resize", "demo", "--fixed-memory", "--fixed-memory"}, wantErr: "specified more than once"},
		{name: "fixed value", args: []string{"resize", "demo", "--fixed-memory=false"}, wantErr: "does not take a value"},
		{name: "fixed then pool", args: []string{"resize", "demo", "--fixed-memory", "--pool=target"}, wantErr: "mutually exclusive"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotName, gotOpts, err := parseResizeArgs(tt.args)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("parseResizeArgs() error = %v, want substring %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseResizeArgs() error = %v", err)
			}
			if gotName != tt.wantName {
				t.Fatalf("parseResizeArgs() name = %q, want %q", gotName, tt.wantName)
			}
			if !reflect.DeepEqual(gotOpts, tt.wantOpts) {
				t.Fatalf("parseResizeArgs() opts = %#v, want %#v", gotOpts, tt.wantOpts)
			}
		})
	}
}

func TestParseBackupArgs(t *testing.T) {
	tests := []struct {
		name       string
		args       []string
		wantAction string
		wantName   string
		wantID     string
		wantErr    string
	}{
		{name: "create", args: []string{"backup", "create", "demo"}, wantAction: "create", wantName: "demo"},
		{name: "list", args: []string{"backup", "list", "demo"}, wantAction: "list", wantName: "demo"},
		{name: "delete", args: []string{"backup", "delete", "demo", "20260331T120000.000000000Z"}, wantAction: "delete", wantName: "demo", wantID: "20260331T120000.000000000Z"},
		{name: "rejects unknown action", args: []string{"backup", "prune", "demo"}, wantErr: `unknown backup action "prune"`},
		{name: "requires name", args: []string{"backup", "create"}, wantErr: backupUsage()},
		{name: "delete requires backup id", args: []string{"backup", "delete", "demo"}, wantErr: backupUsage()},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotAction, gotName, gotID, err := parseBackupArgs(tt.args)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("parseBackupArgs() error = %v, want substring %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseBackupArgs() error = %v", err)
			}
			if gotAction != tt.wantAction || gotName != tt.wantName || gotID != tt.wantID {
				t.Fatalf("parseBackupArgs() = (%q, %q, %q), want (%q, %q, %q)", gotAction, gotName, gotID, tt.wantAction, tt.wantName, tt.wantID)
			}
		})
	}
}

func TestParseRestoreArgs(t *testing.T) {
	tests := []struct {
		name         string
		args         []string
		wantName     string
		wantBackupID string
		wantErr      string
	}{
		{name: "valid", args: []string{"restore", "demo", "20260331T120000Z"}, wantName: "demo", wantBackupID: "20260331T120000Z"},
		{name: "requires backup id", args: []string{"restore", "demo"}, wantErr: restoreUsage()},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotName, gotBackupID, _, err := parseRestoreArgs(tt.args)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("parseRestoreArgs() error = %v, want substring %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseRestoreArgs() error = %v", err)
			}
			if gotName != tt.wantName || gotBackupID != tt.wantBackupID {
				t.Fatalf("parseRestoreArgs() = (%q, %q), want (%q, %q)", gotName, gotBackupID, tt.wantName, tt.wantBackupID)
			}
		})
	}
}

func TestParseExportArgs(t *testing.T) {
	tests := []struct {
		name     string
		args     []string
		wantName string
		wantErr  string
	}{
		{name: "valid", args: []string{"export", "demo"}, wantName: "demo"},
		{name: "requires name", args: []string{"export"}, wantErr: exportUsage()},
		{name: "rejects extra args", args: []string{"export", "demo", "extra"}, wantErr: exportUsage()},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotName, err := parseExportArgs(tt.args)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("parseExportArgs() error = %v, want substring %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseExportArgs() error = %v", err)
			}
			if gotName != tt.wantName {
				t.Fatalf("parseExportArgs() name = %q, want %q", gotName, tt.wantName)
			}
		})
	}
}

func TestParseImportArgs(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{name: "valid", args: []string{"import"}},
		{name: "rejects extra args", args: []string{"import", "demo", "extra"}, wantErr: importUsage()},
		{name: "rejects rename arg", args: []string{"import", "demo-moved"}, wantErr: importUsage()},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := parseImportArgs(tt.args)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("parseImportArgs() error = %v, want substring %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseImportArgs() error = %v", err)
			}
		})
	}
}

func TestParseSizeHegelSupportedUnits(t *testing.T) {
	supportedUnits := []string{"", "b", "B", "k", "kb", "KiB", "m", "mb", "MiB", "g", "gb", "GiB", "t", "tb", "TiB"}
	defaultUnits := []int64{1, 1024, mib, 1 << 30}
	unitMultipliers := map[string]int64{
		"b":   1,
		"k":   1 << 10,
		"kb":  1 << 10,
		"kib": 1 << 10,
		"m":   1 << 20,
		"mb":  1 << 20,
		"mib": 1 << 20,
		"g":   1 << 30,
		"gb":  1 << 30,
		"gib": 1 << 30,
		"t":   1 << 40,
		"tb":  1 << 40,
		"tib": 1 << 40,
	}

	t.Run("supported units", func(t *testing.T) {
		hegel.Test(t, func(ht *hegel.T) {
			number := hegel.Draw(ht, hegel.Integers[int64](1, 1_000_000))
			spaceBefore := hegel.Draw(ht, hegel.SampledFrom([]string{"", " ", "\t"}))
			spaceBeforeUnit := hegel.Draw(ht, hegel.SampledFrom([]string{"", " "}))
			suffix := hegel.Draw(ht, hegel.SampledFrom(supportedUnits))
			spaceAfter := hegel.Draw(ht, hegel.SampledFrom([]string{"", " ", "\t"}))
			defaultUnit := hegel.Draw(ht, hegel.SampledFrom(defaultUnits))

			input := spaceBefore + strconv.FormatInt(number, 10) + spaceBeforeUnit + suffix + spaceAfter
			got, err := parseSize(input, defaultUnit)
			if err != nil {
				ht.Fatalf("parseSize(%q, %d): %v", input, defaultUnit, err)
			}

			multiplier := defaultUnit
			if suffix != "" {
				multiplier = unitMultipliers[strings.ToLower(suffix)]
			}
			want := number * multiplier
			if got != want {
				ht.Fatalf("parseSize(%q, %d) = %d, want %d", input, defaultUnit, got, want)
			}
		}, hegel.WithTestCases(200))
	})
}

func TestParseSizeHegelRejectsInvalidInputs(t *testing.T) {
	defaultUnits := []int64{1, 1024, mib, 1 << 30}

	t.Run("bad units", func(t *testing.T) {
		hegel.Test(t, func(ht *hegel.T) {
			number := hegel.Draw(ht, hegel.Integers[int64](1, 1_000_000))
			unit := hegel.Draw(ht, hegel.SampledFrom([]string{"x", "mi", "GiBB", "bytes", "%", "k b"}))
			spaceBeforeUnit := hegel.Draw(ht, hegel.SampledFrom([]string{"", " "}))
			input := strconv.FormatInt(number, 10) + spaceBeforeUnit + unit
			_, err := parseSize(input, hegel.Draw(ht, hegel.SampledFrom(defaultUnits)))
			if err == nil || !strings.Contains(err.Error(), "unknown size unit") {
				ht.Fatalf("parseSize(%q) error = %v, want unknown size unit", input, err)
			}
		}, hegel.WithTestCases(100))
	})

	t.Run("zero and negative sizes", func(t *testing.T) {
		hegel.Test(t, func(ht *hegel.T) {
			number := hegel.Draw(ht, hegel.Integers[int64](-1_000_000, 0))
			unit := hegel.Draw(ht, hegel.SampledFrom([]string{"", "b", "KiB", "m", "G"}))
			spaceBefore := hegel.Draw(ht, hegel.SampledFrom([]string{"", " ", "\t"}))
			spaceAfter := hegel.Draw(ht, hegel.SampledFrom([]string{"", " ", "\t"}))
			input := spaceBefore + strconv.FormatInt(number, 10) + unit + spaceAfter
			_, err := parseSize(input, hegel.Draw(ht, hegel.SampledFrom(defaultUnits)))
			if err == nil {
				ht.Fatalf("parseSize(%q) unexpectedly succeeded", input)
			}
		}, hegel.WithTestCases(100))
	})
}

func TestFormatImportProgress(t *testing.T) {
	got := formatImportProgress(provision.ImportProgress{
		Name:           "rootfs.img",
		CompletedBytes: 6 * 1024 * 1024,
		TotalBytes:     18 * 1024 * 1024,
	})
	if got != "import rootfs.img 6.0 MiB / 18.0 MiB (33%)" {
		t.Fatalf("formatImportProgress() = %q", got)
	}
}

func TestParseLogsArgs(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		want    logsRequest
		wantErr string
	}{
		{name: "default to both logs", args: []string{"logs", "demo"}, want: logsRequest{name: "demo", target: logTargetAll}},
		{name: "select serial", args: []string{"logs", "demo", "serial"}, want: logsRequest{name: "demo", target: logTargetSerial}},
		{name: "follow before name", args: []string{"logs", "-f", "demo", "serial"}, want: logsRequest{name: "demo", target: logTargetSerial, follow: true}},
		{name: "follow after target", args: []string{"logs", "demo", "firecracker", "--follow"}, want: logsRequest{name: "demo", target: logTargetFirecracker, follow: true}},
		{name: "reject unknown target", args: []string{"logs", "demo", "kernel"}, wantErr: `unexpected argument "kernel"`},
		{name: "reject follow without explicit target", args: []string{"logs", "-f", "demo"}, wantErr: "follow requires an explicit log target"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseLogsArgs(tt.args)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("parseLogsArgs() error = %v, want substring %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseLogsArgs() error = %v", err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("parseLogsArgs() = %#v, want %#v", got, tt.want)
			}
		})
	}
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

func waitForOutput(t *testing.T, output *lockedBuffer, want string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(output.String(), want) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %q in output:\n%s", want, output.String())
}

type serviceTestAddr string

func (a serviceTestAddr) Network() string { return "test" }

func (a serviceTestAddr) String() string { return string(a) }

type serviceTestContext struct {
	context.Context
	mu            sync.Mutex
	user          string
	sessionID     string
	clientVersion string
	serverVersion string
	remoteAddr    net.Addr
	localAddr     net.Addr
	permissions   *gssh.Permissions
	values        map[any]any
}

func newServiceTestContext(ctx context.Context) *serviceTestContext {
	if ctx == nil {
		ctx = context.Background()
	}
	return &serviceTestContext{
		Context:       ctx,
		user:          "alice",
		sessionID:     "session-id",
		clientVersion: "SSH-2.0-test-client",
		serverVersion: "SSH-2.0-test-server",
		remoteAddr:    serviceTestAddr("remote"),
		localAddr:     serviceTestAddr("local"),
		permissions:   &gssh.Permissions{},
		values:        make(map[any]any),
	}
}

func (c *serviceTestContext) Lock() { c.mu.Lock() }

func (c *serviceTestContext) Unlock() { c.mu.Unlock() }

func (c *serviceTestContext) User() string { return c.user }

func (c *serviceTestContext) SessionID() string { return c.sessionID }

func (c *serviceTestContext) ClientVersion() string { return c.clientVersion }

func (c *serviceTestContext) ServerVersion() string { return c.serverVersion }

func (c *serviceTestContext) RemoteAddr() net.Addr { return c.remoteAddr }

func (c *serviceTestContext) LocalAddr() net.Addr { return c.localAddr }

func (c *serviceTestContext) Permissions() *gssh.Permissions { return c.permissions }

func (c *serviceTestContext) Value(key any) any {
	c.mu.Lock()
	defer c.mu.Unlock()
	if value, ok := c.values[key]; ok {
		return value
	}
	return c.Context.Value(key)
}

func (c *serviceTestContext) SetValue(key, value any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.values[key] = value
}

type serviceTestSession struct {
	ctx          *serviceTestContext
	stdin        io.Reader
	stdout       bytes.Buffer
	stderr       bytes.Buffer
	command      []string
	hasPty       bool
	pty          gssh.Pty
	sentRequests []string
	exitCode     int
}

func newServiceTestSession(ctx context.Context, stdin string, hasPty bool, command []string) *serviceTestSession {
	return &serviceTestSession{
		ctx:     newServiceTestContext(ctx),
		stdin:   strings.NewReader(stdin),
		command: append([]string(nil), command...),
		hasPty:  hasPty,
		pty: gssh.Pty{
			Term:   "xterm-256color",
			Window: gssh.Window{Width: 120, Height: 40},
		},
		exitCode: -1,
	}
}

func (s *serviceTestSession) Read(p []byte) (int, error) { return s.stdin.Read(p) }

func (s *serviceTestSession) Write(p []byte) (int, error) { return s.stdout.Write(p) }

func (s *serviceTestSession) Close() error { return nil }

func (s *serviceTestSession) CloseWrite() error { return nil }

func (s *serviceTestSession) SendRequest(name string, _ bool, _ []byte) (bool, error) {
	s.sentRequests = append(s.sentRequests, name)
	return true, nil
}

func (s *serviceTestSession) Stderr() io.ReadWriter { return &s.stderr }

func (s *serviceTestSession) User() string { return s.ctx.User() }

func (s *serviceTestSession) RemoteAddr() net.Addr { return s.ctx.RemoteAddr() }

func (s *serviceTestSession) LocalAddr() net.Addr { return s.ctx.LocalAddr() }

func (s *serviceTestSession) Environ() []string { return nil }

func (s *serviceTestSession) Exit(code int) error {
	s.exitCode = code
	return nil
}

func (s *serviceTestSession) Command() []string { return append([]string(nil), s.command...) }

func (s *serviceTestSession) RawCommand() string { return strings.Join(s.command, " ") }

func (s *serviceTestSession) Subsystem() string { return "" }

func (s *serviceTestSession) PublicKey() gssh.PublicKey { return nil }

func (s *serviceTestSession) Context() gssh.Context { return s.ctx }

func (s *serviceTestSession) Permissions() gssh.Permissions {
	if s.ctx.permissions == nil {
		return gssh.Permissions{}
	}
	return *s.ctx.permissions
}

func (s *serviceTestSession) Pty() (gssh.Pty, <-chan gssh.Window, bool) { return s.pty, nil, s.hasPty }

func (s *serviceTestSession) Signals(chan<- gssh.Signal) {}

func (s *serviceTestSession) Break(chan<- bool) {}

var _ gssh.Session = (*serviceTestSession)(nil)
var _ gssh.Context = (*serviceTestContext)(nil)
var _ gossh.Channel = (*serviceTestSession)(nil)

func newServiceTestStore(t *testing.T) *store.Store {
	t.Helper()
	path := filepath.Join(t.TempDir(), "state", "app.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatalf("store.Open(%q): %v", path, err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Fatalf("Close(): %v", err)
		}
	})
	return st
}

func loadServiceTestConfig(t *testing.T, env map[string]string) config.Config {
	t.Helper()
	oldArgs := os.Args
	oldCommandLine := flag.CommandLine

	fs := flag.NewFlagSet("srv.test", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	flag.CommandLine = fs
	os.Args = []string{"srv.test"}
	t.Cleanup(func() {
		flag.CommandLine = oldCommandLine
		os.Args = oldArgs
	})

	dataDir := t.TempDir()
	t.Setenv("SRV_DATA_DIR", dataDir)
	for key, value := range env {
		t.Setenv(key, value)
	}

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load(): %v", err)
	}
	return cfg
}

func serviceTestInstance(name, state string, createdAt time.Time) model.Instance {
	baseDir := filepath.Join("/tmp", name)
	return model.Instance{
		ID:              name + "-id",
		Name:            name,
		Kind:            model.KindVM,
		State:           state,
		CreatedAt:       createdAt,
		UpdatedAt:       createdAt.Add(30 * time.Second),
		CreatedByUser:   "alice@example.com",
		CreatedByNode:   "laptop",
		VCPUCount:       2,
		MemoryMiB:       2048,
		MemoryMode:      model.MemoryModeFixed,
		RootFSSizeBytes: 4 << 30,
		RootFSPath:      filepath.Join(baseDir, "rootfs.img"),
		KernelPath:      filepath.Join(baseDir, "vmlinux"),
		InitrdPath:      filepath.Join(baseDir, "initrd.img"),
		SocketPath:      filepath.Join(baseDir, "firecracker.sock"),
		LogPath:         filepath.Join(baseDir, "firecracker.log"),
		SerialLogPath:   filepath.Join(baseDir, "serial.log"),
		TapDevice:       "tap-1234567890",
		GuestMAC:        "02:fc:aa:bb:cc:dd",
		NetworkCIDR:     "172.28.0.0/30",
		HostAddr:        "172.28.0.1/30",
		GuestAddr:       "172.28.0.2/30",
		GatewayAddr:     "172.28.0.1",
	}
}

func writeSparseServiceTestFile(t *testing.T, path string, size int64) int64 {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll(%q): %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte("payload"), 0o644); err != nil {
		t.Fatalf("WriteFile(%q): %v", path, err)
	}
	if err := os.Truncate(path, size); err != nil {
		t.Fatalf("Truncate(%q): %v", path, err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat(%q): %v", path, err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("Stat(%q) sys = %T, want *syscall.Stat_t", path, info.Sys())
	}
	return stat.Blocks * 512
}

func TestExternalPolicyLossStopsOnlyThatGuest(t *testing.T) {
	ctx := context.Background()
	st := newServiceTestStore(t)
	exited := exec.Command("true")
	if err := exited.Run(); err != nil {
		t.Fatal(err)
	}
	guest := serviceTestInstance("ext", model.StateReady, time.Now().UTC())
	guest.GuestNetwork, guest.FirecrackerPID = model.GuestNetworkExternalOnly, exited.Process.Pid
	stopped := serviceTestInstance("ext-stopped", model.StateStopped, time.Now().UTC())
	stopped.GuestNetwork, stopped.TapDevice = model.GuestNetworkExternalOnly, "tap-stopped"
	normal := serviceTestInstance("normal", model.StateReady, time.Now().UTC())
	normal.FirecrackerPID, normal.TapDevice = os.Getpid(), "tap-normal"
	for _, inst := range []model.Instance{guest, stopped, normal} {
		if err := st.CreateInstance(ctx, inst); err != nil {
			t.Fatal(err)
		}
	}
	dir, err := os.MkdirTemp("", "srv-policy-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "helper.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var verified []string
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/network/verify-external-v1":
			var req nethelper.SetupRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			verified = append(verified, req.TapDevice)
			mu.Unlock()
			if len(req.ExternalUplinks) == 0 || req.GuestAddr != guest.GuestAddr {
				t.Errorf("verification without the instance policy: %+v", req)
			}
			http.Error(w, `{"error":"external-only jump is not the first FORWARD rule"}`, http.StatusConflict)
			return
		case "/vm/stop", "/network/cleanup-v2":
		default:
			t.Errorf("unexpected operation: %s", r.URL.Path)
			http.Error(w, "unexpected operation", 400)
			return
		}
		_, _ = io.WriteString(w, "{}")
	})}
	served := make(chan struct{})
	go func() { defer close(served); _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close(); <-served })
	cfg := loadServiceTestConfig(t, nil)
	cfg.VMRunnerSocketPath, cfg.NetHelperSocketPath, cfg.OutboundInterface = socket, socket, "fixture0"
	cfg.ExternalUplinks = []string{"wan0"}
	app := &App{cfg: cfg, store: st, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	if app.provisioner, err = provision.New(cfg, app.log, st); err != nil {
		t.Fatal(err)
	}
	app.checkExternalPolicies(ctx)
	if !slices.Equal(verified, []string{guest.TapDevice}) {
		t.Fatalf("verified %q, want only the running external-only guest", verified)
	}
	got, err := st.GetInstance(ctx, guest.Name)
	if err != nil || got.State != model.StateStopped || got.FirecrackerPID != 0 {
		t.Fatalf("guest with lost policy was not stopped: %#v %v", got, err)
	}
	if got, err := st.GetInstance(ctx, normal.Name); err != nil || got.State != model.StateReady {
		t.Fatalf("tailnet guest changed: %#v %v", got, err)
	}
	if shouldExposeGateway(guest) || !shouldExposeGateway(normal) {
		t.Fatal("gateway exposure must exclude only external-only guests")
	}
}

// The watchdog's persisting stop honours the snapshot barrier and is bound to
// the checked incarnation; the helper's quarantine is independent of both.
func TestExternalPolicyLossStopRespectsSnapshotAndIncarnation(t *testing.T) {
	for _, tc := range []string{"snapshot", "recreated", "restarted"} {
		t.Run(tc, func(t *testing.T) {
			ctx := context.Background()
			st := newServiceTestStore(t)
			exited := exec.Command("true")
			if err := exited.Run(); err != nil {
				t.Fatal(err)
			}
			guest := serviceTestInstance("ext", model.StateReady, time.Now().UTC())
			guest.GuestNetwork, guest.FirecrackerPID = model.GuestNetworkExternalOnly, exited.Process.Pid
			if err := st.CreateInstance(ctx, guest); err != nil {
				t.Fatal(err)
			}
			dir, err := os.MkdirTemp("", "srv-policy-")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			socket := filepath.Join(dir, "helper.sock")
			listener, err := net.Listen("unix", socket)
			if err != nil {
				t.Fatal(err)
			}
			var verifies, stops atomic.Int32
			// Runs after the failed check, before the watchdog takes the lock.
			var race func()
			server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/network/verify-external-v1":
					verifies.Add(1)
					if race != nil {
						race()
						race = nil
					}
					http.Error(w, `{"error":"external-only TAP is quarantined"}`, http.StatusConflict)
					return
				case "/vm/stop":
					stops.Add(1)
				case "/network/cleanup-v2":
				default:
					t.Errorf("unexpected operation: %s", r.URL.Path)
					http.Error(w, "unexpected operation", 400)
					return
				}
				_, _ = io.WriteString(w, "{}")
			})}
			served := make(chan struct{})
			go func() { defer close(served); _ = server.Serve(listener) }()
			t.Cleanup(func() { _ = server.Close(); <-served })
			cfg := loadServiceTestConfig(t, nil)
			cfg.VMRunnerSocketPath, cfg.NetHelperSocketPath, cfg.OutboundInterface = socket, socket, "fixture0"
			cfg.ExternalUplinks = []string{"wan0"}
			app := &App{cfg: cfg, store: st, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
			if app.provisioner, err = provision.New(cfg, app.log, st); err != nil {
				t.Fatal(err)
			}

			var current model.Instance
			switch tc {
			case "snapshot":
				lease, err := app.beginCommand()
				if err != nil {
					t.Fatal(err)
				}
				if err := lease.PromoteToSnapshot(ctx); err != nil {
					t.Fatal(err)
				}
				app.checkExternalPolicies(ctx)
				got, err := st.GetInstance(ctx, guest.Name)
				if verifies.Load() != 1 || stops.Load() != 0 || err != nil || !reflect.DeepEqual(got, guest) {
					t.Fatalf("snapshot did not defer the stop: verifies=%d stops=%d %#v %v", verifies.Load(), stops.Load(), got, err)
				}
				lease.Release()
				// The quarantined TAP keeps failing; the next check stops it.
				app.checkExternalPolicies(ctx)
				got, err = st.GetInstance(ctx, guest.Name)
				if stops.Load() != 1 || err != nil || got.State != model.StateStopped {
					t.Fatalf("deferred stop not retried: stops=%d %#v %v", stops.Load(), got, err)
				}
				return
			case "recreated":
				race = func() {
					if err := st.DeleteInstance(ctx, guest.Name); err != nil {
						t.Error(err)
					}
					current = serviceTestInstance("ext", model.StateReady, time.Now().UTC())
					// Same PID (reuse) isolates the identity binding from the PID check.
					current.ID, current.GuestNetwork, current.FirecrackerPID = "ext-new-id", model.GuestNetworkExternalOnly, guest.FirecrackerPID
					if err := st.CreateInstance(ctx, current); err != nil {
						t.Error(err)
					}
				}
			case "restarted":
				race = func() {
					current = guest
					current.StartRequestID = "new-attempt"
					if err := st.UpdateInstance(ctx, current); err != nil {
						t.Error(err)
					}
				}
			}
			app.checkExternalPolicies(ctx)
			if verifies.Load() != 1 || stops.Load() != 0 {
				t.Fatalf("stopped another incarnation: verifies=%d stops=%d", verifies.Load(), stops.Load())
			}
			got, err := st.GetInstance(ctx, guest.Name)
			if err != nil || got.ID != current.ID || got.StartRequestID != current.StartRequestID || got.State != model.StateReady {
				t.Fatalf("new incarnation changed: %#v %v", got, err)
			}
		})
	}
}
