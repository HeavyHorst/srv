package service

import (
	"encoding/json"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"srv/internal/config"
	"srv/internal/model"
	"srv/internal/store"
	"srv/internal/vmrunner"
)

func TestHARejoinDisplacedDisable(t *testing.T) {
	ctx := t.Context()
	h := &config.HA{ManagementNodeID: "management"}
	h.Data[0].Name, h.Data[1].Name = "a", "b"
	a := App{haMaintenance: true, cfg: config.Config{Hostname: "a", HA: h}, store: newServiceTestStore(t)}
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
