package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"tailscale.com/client/local"
	"tailscale.com/client/tailscale/apitype"
	"tailscale.com/tailcfg"

	"srv/internal/config"
	"srv/internal/model"
	"srv/internal/provision"
	"srv/internal/store"
	"srv/internal/vmrunner"
)

func checkHAAudit(t *testing.T, buf *bytes.Buffer, want haAudit) {
	t.Helper()
	defer buf.Reset()
	var got map[string]any
	if strings.Contains(buf.String(), "SECRET") || json.Unmarshal(buf.Bytes(), &got) != nil || got["msg"] != "HA audit" ||
		got["origin"] != want.origin || got["actor"] != want.actor || got["action"] != want.action || got["name"] != want.name ||
		got["operation"] != want.id || got["generation"] != float64(want.generation) || got["reason"] != want.reason {
		t.Fatalf("want %+v, got %s", want, buf)
	}
}

func TestHAAuditLocal(t *testing.T) {
	var buf bytes.Buffer
	h := &config.HA{ManagementNodeID: "manager", Data: [2]config.HANode{{Name: "a"}, {Name: "b"}}}
	a := App{log: slog.New(slog.NewJSONHandler(&buf, nil)), cfg: config.Config{Hostname: "a", HA: h, AdminUsers: []string{"ops"}}}
	id := uuid.NewString()
	unlock := a.acquireInstance("db", false)
	defer unlock()
	for _, tc := range []struct{ cmd, action string }{
		{"switch db --to b --generation 4 --request-id " + id, "switch"},
		{"takeover db --prepare --generation 4 --request-id " + id, "takeover-prepare"},
		{"rejoin db --generation 4 --request-id " + id + " --live --connect", "rejoin-live-connect"},
	} {
		_, err := a.cmdHA(t.Context(), model.Actor{UserLogin: "ops"}, commandRequest{args: strings.Fields("ha " + tc.cmd)})
		if err == nil || err.Error() != "instance_busy" {
			t.Fatal(err)
		}
		checkHAAudit(t, &buf, haAudit{origin: "local", actor: "ops", action: tc.action, name: "db", id: id, generation: 4, reason: "instance_busy"})
	}
	e := haAudit{actor: "ops", action: "switch", name: "db", id: id, generation: 4}
	op := store.HAOperation{HAEnableRequest: store.HAEnableRequest{ID: id}, Generation: 5, Payload: "SECRET key"}
	a.logLocalHA(e, op, nil)
	e.origin, e.generation, e.reason = "local", 5, "ok"
	checkHAAudit(t, &buf, e)
	diagnostic := errors.New("runner dump: SECRET")
	a.logLocalHA(e, op, diagnostic)
	e.reason = "operation_failed"
	checkHAAudit(t, &buf, e)
	res, err := haCommandResult(commandFailure(1, diagnostic))
	if err == nil || err.Error() != e.reason || res.stderr != diagnostic.Error()+"\n" {
		t.Fatal(res, err)
	}
}

func TestHAAuditTakeover(t *testing.T) {
	ctx := t.Context()
	var buf bytes.Buffer
	cfg := loadServiceTestConfig(t, nil)
	cfg.Hostname = "b"
	cfg.HA = &config.HA{ManagementNodeID: "manager", Data: [2]config.HANode{{Name: "a"}, {Name: "b"}}}
	a := &App{cfg: cfg, store: newServiceTestStore(t), log: slog.New(slog.NewJSONHandler(&buf, nil))}
	vm := serviceTestInstance("db", model.StateStopped, time.Now())
	vm.ID = uuid.NewString()
	standby := store.HAOperation{HAEnableRequest: store.HAEnableRequest{ID: uuid.NewString(), Actor: "node:a", Name: vm.Name, InstanceID: vm.ID, Source: "a", Target: "b", Topology: cfg.HA.Digest()}, ResourceID: uuid.NewString(), Generation: 1, Action: "enable"}
	if err := a.store.BeginHAStandby(ctx, standby, store.HAStandbyIdentity{CIDR: vm.NetworkCIDR, MAC: vm.GuestMAC, BackupSeries: vm.ID}); err != nil {
		t.Fatal(err)
	}
	standby, err := a.store.HAForName(ctx, vm.Name)
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []string{"reserved", "allocated", "configured", "ready", "standby"} {
		phase := "running"
		if step == "standby" {
			phase = "completed"
		}
		standby, err = a.store.AdvanceHA(ctx, standby, step, phase, "{}")
		if err != nil {
			t.Fatal(err)
		}
	}
	op, err := a.store.BeginHATakeover(ctx, standby, uuid.NewString(), "ops")
	if err != nil {
		t.Fatal(err)
	}
	req := commandRequest{args: []string{"ha", "takeover", vm.Name, "--cancel", op.ID}}
	if _, err := a.cmdHATakeover(ctx, "ops", req); err != nil {
		t.Fatal(err)
	}
	checkHAAudit(t, &buf, haAudit{origin: "local", actor: "ops", action: "takeover-cancel", name: vm.Name, id: op.ID, generation: 1, reason: "canceled"})

	// The retired reservation cannot commit a new generation.
	b := haBinding{Config: json.RawMessage("{}"), Request: vmrunner.HARequest{OperationID: standby.ID, Generation: 1}}
	if gen, err := a.promoteTakeover(ctx, op, b, "boot"); err == nil || gen != 1 {
		t.Fatalf("stale promotion: generation %d, error %v", gen, err)
	}
	a.provisioner, err = provision.New(cfg, a.log, a.store)
	if err != nil {
		t.Fatal(err)
	}
	op, err = a.store.BeginHATakeover(ctx, standby, uuid.NewString(), "ops")
	if err != nil {
		t.Fatal(err)
	}
	// The empty config fails materialization after promoting is durable.
	for _, phase := range []string{"awaiting_proof", "recovery_required"} {
		gen, promoteErr := a.promoteTakeover(ctx, op, b, "boot")
		op, err = a.store.HAForName(ctx, vm.Name)
		if err != nil || promoteErr == nil || op.Step != "promoting" || op.Phase != "recovery_required" || op.Generation != 2 || gen != op.Generation {
			t.Fatalf("promotion from %s: generation %d, error %v, stored %+v, read error %v", phase, gen, promoteErr, op, err)
		}
	}
}

func TestHAAuditAuthenticatedSSH(t *testing.T) {
	var buf bytes.Buffer
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(apitype.WhoIsResponse{Node: &tailcfg.Node{StableID: "remote"}})
	}))
	t.Cleanup(api.Close)
	h := &config.HA{Witness: config.HANode{Name: "w"}, Data: [2]config.HANode{{Name: "a", NodeID: "remote"}, {Name: "b"}}}
	a := App{log: slog.New(slog.NewJSONHandler(&buf, nil)), cfg: config.Config{Hostname: "w", HA: h}, localAPI: &local.Client{Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", api.Listener.Addr().String())
	}}}
	a.cfg.VMRunnerSocketPath = serviceTestColdRunner(t, func(w http.ResponseWriter, r *http.Request) {
		var q vmrunner.HARequest
		if json.NewDecoder(r.Body).Decode(&q) != nil || q.Action != "ready" {
			http.Error(w, "SECRET runner dump", 500)
			return
		}
		_ = json.NewEncoder(w).Encode(vmrunner.HAResult{BootID: "SECRET receipt"})
	})
	id := uuid.NewString()
	for _, tc := range []struct{ action, logged, reason string }{
		{"ready", "ready", "ok"}, {"allocate", "allocate", "operation_failed"}, {"SECRET action", "unknown", "operation_failed"},
	} {
		q := vmrunner.HARequest{Action: tc.action, OperationID: id, Generation: 3, Set: vmrunner.HASet{Topology: h.Digest(), ConfigHash: "SECRET hash"}}
		data, err := json.Marshal(haBinding{Request: q})
		if err != nil {
			t.Fatal(err)
		}
		s := newServiceTestSession(t.Context(), string(data), false, []string{"ha-apply-v1"})
		a.handleSession(s)
		if (s.exitCode == 0) != (tc.reason == "ok") {
			t.Fatal(tc.action, s.exitCode)
		}
		checkHAAudit(t, &buf, haAudit{origin: "peer", actor: "node:remote", action: tc.logged, id: id, generation: 3, reason: tc.reason})
	}
	a.cfg.Hostname = "b"
	for _, manager := range []string{"other", "remote"} {
		h.ManagementNodeID = manager
		s := newServiceTestSession(t.Context(), `{"nonce":"SECRET proof"}`, false, []string{"ha", "takeover", "db", "--takeover-confirm", id})
		a.handleSession(s)
		if s.exitCode != 1 || manager == "other" && buf.Len() != 0 {
			t.Fatal(s.exitCode, buf.String())
		}
	}
	checkHAAudit(t, &buf, haAudit{origin: "fence", actor: "node:remote", action: "takeover-confirm", id: id, name: "db", reason: "invalid_proof"})
}
