package service

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"srv/internal/config"
	"srv/internal/fence"
	"srv/internal/model"
	"srv/internal/store"
	"srv/internal/vmrunner"
)

func TestHAStaleDiskPrecedesMissingQuorum(t *testing.T) {
	missing := vmrunner.HAVolume{Disk: "UpToDate", Quorum: "no"}
	for _, disk := range []string{"Inconsistent", "Outdated"} {
		stale := vmrunner.HAVolume{Disk: disk, Quorum: "yes"}
		for _, volumes := range [][]vmrunner.HAVolume{{missing, stale}, {stale, missing}} {
			if got := standbyDiskBlocker(volumes); got != "stale_disk" {
				t.Fatalf("%v: %s", volumes, got)
			}
		}
	}
}

func TestHAFenceReplacement(t *testing.T) {
	var a App
	first := fence.Challenge{OperationID: "op", Nonce: "first"}
	second := first
	second.Nonce = "second"
	a.haChallenges.Store("op", pendingFence{challenge: first})
	a.haChallenges.Store("op", pendingFence{challenge: second})
	if _, ok := a.consumeFence(first); ok {
		t.Fatal("accepted superseded challenge")
	}
	if _, ok := a.consumeFence(second); !ok {
		t.Fatal("lost replacement challenge")
	}
	if _, ok := a.consumeFence(second); ok {
		t.Fatal("accepted replay")
	}
}

func TestHAFenceProof(t *testing.T) {
	start := time.Unix(100, 0)
	c := fence.Challenge{Nonce: "nonce", Asset: "a", Name: "db", Source: "a", Target: "b", OperationID: "op", ResourceID: "resource", InstanceID: "vm", Generation: 7, NextGeneration: 8, ConfigHash: "config", Topology: "pair", BootID: "boot", IssuedUnix: 100}
	p := pendingFence{c, start}
	proof := fence.Proof{Challenge: c, Observation: fence.Observation{Asset: "a", Power: "off", Inhibited: true, Observed: 101}}
	now := start.Add(2 * time.Second)
	if !p.valid(c, proof, now) || p.valid(c, proof, start.Add(30*time.Second)) {
		t.Fatal("incorrect challenge lifetime")
	}
	for name, change := range map[string]func(*fence.Proof){
		"changed purpose":  func(x *fence.Proof) { x.Challenge.Promote = true },
		"wrong boot":       func(x *fence.Proof) { x.Challenge.BootID = "previous" },
		"other operation":  func(x *fence.Proof) { x.Challenge.OperationID = "other" },
		"other generation": func(x *fence.Proof) { x.Challenge.Generation++ },
		"old nonce":        func(x *fence.Proof) { x.Challenge.Nonce = "previous" },
		"wrong chassis":    func(x *fence.Proof) { x.Observation.Asset = "b" },
		"power on":         func(x *fence.Proof) { x.Observation.Power = "on" },
		"restart allowed":  func(x *fence.Proof) { x.Observation.Inhibited = false },
		"cached":           func(x *fence.Proof) { x.Observation.Observed = 99.99 },
		"future":           func(x *fence.Proof) { x.Observation.Observed = 102.01 },
	} {
		bad := proof
		change(&bad)
		if p.valid(c, bad, now) {
			t.Errorf("accepted %s", name)
		}
	}
	c.BootID = "new"
	if p.valid(c, proof, now) {
		t.Fatal("accepted proof after runner boot changed")
	}
}

func TestHATakeoverLostPromotionReply(t *testing.T) {
	ctx := t.Context()
	cfg := loadServiceTestConfig(t, nil)
	cfg.Hostname = "b"
	cfg.HA = &config.HA{ManagementNodeID: "manager", Data: [2]config.HANode{{Name: "a"}, {Name: "b"}}}
	a := &App{cfg: cfg, store: newServiceTestStore(t)}
	vm := serviceTestInstance("db", model.StateStopped, time.Now())
	vm.ID = uuid.NewString()
	op := store.HAOperation{HAEnableRequest: store.HAEnableRequest{ID: uuid.NewString(), Actor: "node:a", Name: vm.Name, InstanceID: vm.ID, Source: "a", Target: "b", Topology: cfg.HA.Digest()}, ResourceID: uuid.NewString(), Generation: 1, Action: "enable"}
	if err := a.store.BeginHAStandby(ctx, op, store.HAStandbyIdentity{CIDR: vm.NetworkCIDR, MAC: vm.GuestMAC, BackupSeries: vm.ID}); err != nil {
		t.Fatal(err)
	}
	op, err := a.store.HAForName(ctx, vm.Name)
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []string{"reserved", "allocated", "configured", "ready", "standby"} {
		phase := "running"
		if step == "standby" {
			phase = "completed"
		}
		op, err = a.store.AdvanceHA(ctx, op, step, phase, "{}")
		if err != nil {
			t.Fatal(err)
		}
	}
	id, boot := uuid.NewString(), uuid.NewString()
	set := vmrunner.HASet{Source: 1, Topology: op.Topology, ResourceID: op.ResourceID, RequestID: op.ID, ConfigHash: fmt.Sprintf("%x", sha256.Sum256([]byte("{}"))), Sizes: []int64{vm.RootFSSizeBytes}}
	b := haBinding{Config: json.RawMessage("{}"), Previous: op.ID, Request: vmrunner.HARequest{Name: vm.Name, InstanceID: vm.ID, Set: set, OperationID: id, Action: "takeover", Generation: 2, TakeoverBoot: boot}}
	payload, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	op, err = a.store.BeginHATakeover(ctx, op, id, "ops")
	if err != nil {
		t.Fatal(err)
	}
	op, err = a.store.PromoteHATakeover(ctx, op, string(payload))
	if err != nil {
		t.Fatal(err)
	}
	if err = a.store.MaterializeHA(ctx, op, vm, store.VMPolicy{}); err != nil {
		t.Fatal(err)
	}
	if err = a.store.InterruptHA(ctx); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	a.cfg.VMRunnerSocketPath = serviceTestColdRunner(t, func(w http.ResponseWriter, r *http.Request) {
		var q vmrunner.HARequest
		if json.NewDecoder(r.Body).Decode(&q) != nil || q.Action != "takeover-status" || q.OperationID != id || q.TakeoverBoot != boot {
			t.Error("replayed or changed promotion", q)
		}
		res := vmrunner.HAResult{Set: set, BootID: boot, Step: "owned"}
		switch calls.Add(1) {
		case 1:
			res.BootID = uuid.NewString()
		case 2:
			res.Set.Sizes = []int64{512}
		}
		_ = json.NewEncoder(w).Encode(res)
	})
	req := commandRequest{args: []string{"ha", "takeover", vm.Name, "--reconcile", id}}
	for i := range 4 {
		res, err := a.cmdHATakeover(ctx, "ops", req)
		if i < 2 && err == nil {
			t.Fatal("accepted stale promotion receipt")
		}
		if i >= 2 && (err != nil || !strings.Contains(res.stdout, "completed (owned)")) {
			t.Fatal(i, res, err)
		}
	}
	if calls.Load() != 3 {
		t.Fatal("repeated reconciliation contacted runner", calls.Load())
	}
}
