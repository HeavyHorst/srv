package service

import (
	"encoding/json"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	gssh "github.com/gliderlabs/ssh"
	"github.com/google/uuid"
	"srv/internal/config"
	"srv/internal/model"
	"srv/internal/store"
	"srv/internal/vmrunner"
)

func pendingHADisable(t *testing.T, peer gssh.Handler) (*App, model.Instance, store.HAOperation, store.HAOperation, haBinding) {
	t.Helper()
	ctx := t.Context()
	h := &config.HA{ManagementNodeID: "management"}
	h.Data[0].Name, h.Data[1].Name = "a", "b"
	if peer != nil {
		testHAPeer(t, &h.Data[1], peer)
	}
	a := &App{cfg: config.Config{Hostname: "a", HA: h}, store: newServiceTestStore(t)}
	i := serviceTestInstance("db", model.StateStopped, time.Now().UTC())
	i.ID = uuid.NewString()
	if err := a.store.CreateInstance(ctx, i); err != nil {
		t.Fatal(err)
	}
	op, _, err := a.store.BeginHAEnable(ctx, store.HAEnableRequest{ID: uuid.NewString(), Actor: "admin", Name: i.Name, InstanceID: i.ID, Source: "a", Target: "b", Topology: h.Digest()})
	if err != nil {
		t.Fatal(err)
	}
	b := haBinding{Request: vmrunner.HARequest{Name: i.Name, InstanceID: i.ID, OperationID: op.ID, Generation: 1, Set: vmrunner.HASet{ResourceID: op.ResourceID, RequestID: op.ID, Topology: op.Topology}}}
	data, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []string{"reserved", "allocated", "configured", "ready", "bootstrap", "synced", "copied", "owned"} {
		phase := "running"
		if step == "owned" {
			phase = "completed"
		}
		op, err = a.store.AdvanceHA(ctx, op, step, phase, string(data))
		if err != nil {
			t.Fatal(err)
		}
	}
	i.State, i.StartBootID, i.StartRequestID, i.FirecrackerPID = model.StateReady, uuid.NewString(), uuid.NewString(), 123
	if err := a.store.UpdateInstance(ctx, i); err != nil {
		t.Fatal(err)
	}
	job := op
	job.ID, job.Step, job.Phase, job.Action = uuid.NewString(), "preparing", "pending", "precopy-disable"
	prep := b
	prep.Previous, prep.Request.OperationID = op.ID, job.ID
	prep.Request.PreCopy = &vmrunner.HAPreCopy{Version: 1, Actor: job.Actor, Direction: "disable", Previous: op.ID}
	data, err = json.Marshal(prep)
	if err != nil {
		t.Fatal(err)
	}
	job.Payload = string(data)
	if err := a.store.BeginHAPreCopy(ctx, job, op.ID, &i, nil); err != nil {
		t.Fatal(err)
	}
	return a, i, op, job, b
}

func TestHADirtyFinalReturnAbort(t *testing.T) {
	ctx := t.Context()
	a, i, owner, job, b := pendingHADisable(t, func(s gssh.Session) {
		var wire haBinding
		if json.NewDecoder(s).Decode(&wire) != nil || wire.Request.Action != "precopy-abort" {
			t.Error("unexpected peer request")
			return
		}
		_ = json.NewEncoder(s).Encode(vmrunner.HAResult{Step: "aborted", Set: wire.Request.Set, PreCopy: wire.Request.PreCopy})
	})
	a.migrationDial = (&net.Dialer{}).DialContext
	if err := a.store.SetHAPreCopyPhase(ctx, job, "running"); err != nil {
		t.Fatal(err)
	}
	job.Phase = "running"
	commit := uuid.NewString()
	var err error
	for range 2 {
		id := uuid.NewString()
		job, err = a.store.BeginHARound(ctx, job, id, job.Actor, job.Round)
		if err != nil {
			t.Fatal(err)
		}
		data, _ := json.Marshal(haRoundState{Set: b.Request.Set, Parent: id, Commit: commit, Result: &vmrunner.HADataResult{Digest: strings.Repeat("a", 64)}})
		for _, step := range []string{"copying", "dirty", "prepared"} {
			job, err = a.store.SaveHARound(ctx, job, id, step, string(data))
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	job, err = a.store.BeginHACommit(ctx, job, commit, 1)
	if err != nil {
		t.Fatal(err)
	}
	i.State, i.FirecrackerPID = model.StateStopped, 0
	if err := a.store.UpdateInstance(ctx, i); err != nil {
		t.Fatal(err)
	}
	for _, step := range []string{"stopped", "finalizing"} {
		job, err = a.store.SaveHACommit(ctx, job, commit, step, job.RoundData)
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := a.store.InterruptHA(ctx); err != nil {
		t.Fatal(err)
	}
	a.cfg.VMRunnerSocketPath = serviceTestColdRunner(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/vm/ha-return-v1" {
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "interrupted HA return; abort required"})
			return
		}
		var q vmrunner.HARequest
		if json.NewDecoder(r.Body).Decode(&q) != nil || q.Action != "precopy-abort" {
			t.Error("unexpected runner request")
			return
		}
		_ = json.NewEncoder(w).Encode(vmrunner.HAResult{Step: "aborted", Set: q.Set, PreCopy: q.PreCopy})
	})
	run := func(action, round, id string) error {
		_, err := a.cmdHAPreCopy(ctx, job.Actor, commandRequest{args: []string{"ha", action, job.ID, "--round", round, "--request-id", id}})
		return err
	}
	if err := run("commit", "1", commit); err == nil || !strings.Contains(err.Error(), "abort required") {
		t.Fatal(err)
	}
	if err := run("abort", "2", uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	if got, err := a.store.HAForName(ctx, i.Name); err != nil || got != owner {
		t.Fatal(got, err)
	}
}

func TestHARejoinDisplacedDisable(t *testing.T) {
	ctx := t.Context()
	a, i, op, job, b := pendingHADisable(t, nil)
	a.haMaintenance = true
	if err := a.store.InterruptHA(ctx); err != nil {
		t.Fatal(err)
	}
	i.State, i.FirecrackerPID = model.StateStopped, 0
	if err := a.store.UpdateInstance(ctx, i); err != nil {
		t.Fatal(err)
	}
	var attempts atomic.Int32
	boot := uuid.NewString()
	a.cfg.VMRunnerSocketPath = serviceTestColdRunner(t, func(w http.ResponseWriter, r *http.Request) {
		var wire struct {
			vmrunner.HARequest
			Displaced *vmrunner.HARequest `json:"displaced_disable"`
		}
		if err := json.NewDecoder(r.Body).Decode(&wire); err != nil {
			t.Error(err)
		}
		res := vmrunner.HAResult{BootID: boot, Set: wire.Set, Step: "isolated"}
		if wire.Displaced != nil {
			if wire.Displaced.OperationID != job.ID || wire.Displaced.Action != "precopy-reserve" || wire.Rejoin.Previous != op.ID {
				t.Error("wrong local preparation")
			}
			if wire.Action == "rejoin-preflight" {
				res.Step = "eligible"
			} else if attempts.Add(1) == 1 {
				http.Error(w, "lost invalidation response", 409)
				return
			} else {
				res.Step, res.Previous = "invalidated", job.ID
			}
		} else if wire.Action == "rejoin-finish" {
			res.Step = "standby"
		}
		_ = json.NewEncoder(w).Encode(res)
	})
	b.Request.OperationID, b.Request.Action = uuid.NewString(), "rejoin-preflight"
	b.Request.Set.Source, b.Request.Generation = 1, 2
	b.Request.Rejoin = &vmrunner.HARejoin{Previous: op.ID, Resources: []string{op.ResourceID}}
	if _, err := a.peerRejoin(ctx, b, "node:b"); err == nil {
		t.Fatal("unconfirmed takeover")
	}
	b.Previous, b.Request.TakeoverBoot = uuid.NewString(), uuid.NewString()
	if r, err := a.peerRejoin(ctx, b, "node:b"); err != nil || r.Step != "eligible" {
		t.Fatal(r, err)
	}
	b.Request.Action = "rejoin-isolate"
	if _, err := a.peerRejoin(ctx, b, "node:b"); err == nil {
		t.Fatal("lost reply accepted")
	}
	if current, err := a.store.HAForName(ctx, i.Name); err != nil || current.ID != job.ID {
		t.Fatal(current, err)
	}
	for _, action := range []string{"rejoin-isolate", "rejoin-isolate", "rejoin-finish"} {
		b.Request.Action = action
		if action == "rejoin-finish" {
			b.Request.TakeoverBoot = ""
		}
		if _, err := a.peerRejoin(ctx, b, "node:b"); err != nil {
			t.Fatal(action, err)
		}
	}
	current, err := a.store.HAForName(ctx, i.Name)
	if err != nil || current.Source != "b" || current.Generation != 2 || current.Step != "standby" || attempts.Load() != 2 {
		t.Fatal(current, err)
	}
}
