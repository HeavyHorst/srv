package store

import (
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"srv/internal/model"
)

func TestHATakeoverPromotion(t *testing.T) {
	ctx := t.Context()
	s := newTestStore(t)
	initial := standbyRequest("pg")
	inst := testInstance(initial.Name, model.StateStopped, time.Now())
	inst.ID, inst.BackupSeriesID = initial.InstanceID, uuid.NewString()
	identity := HAStandbyIdentity{inst.NetworkCIDR, inst.GuestMAC, inst.TailnetNodeID, inst.BackupSeries()}
	if err := s.BeginHAStandby(ctx, initial, identity); err != nil {
		t.Fatal(err)
	}
	initial, err := s.HAForName(ctx, initial.Name)
	if err != nil {
		t.Fatal(err)
	}
	prev := advanceTestHA(t, s, initial, "reserved", "allocated", "configured", "ready", "standby")
	pending, err := s.BeginHATakeover(ctx, prev, uuid.NewString(), "ops")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ConfirmHATakeover(ctx, pending); err != nil {
		t.Fatal(err)
	}
	const payload = `{"config":{"memory_mib":768},"proof":"checked"}`
	if _, err := s.PromoteHATakeover(ctx, pending, payload); err == nil {
		t.Fatal("promoted stale prepared receipt")
	}
	pending.Step = "proof_checked"
	for _, bad := range []string{"", "{", pending.Payload} {
		if _, err := s.PromoteHATakeover(ctx, pending, bad); err == nil {
			t.Fatal("invalid promotion payload", bad)
		}
	}
	want := pending
	want.Source, want.Target, want.Generation = prev.Target, prev.Source, prev.Generation+1
	want.Phase, want.Step, want.Payload = "running", "promoting", payload
	op, err := s.PromoteHATakeover(ctx, pending, payload)
	if err != nil || op != want {
		t.Fatal(op, err)
	}
	if _, err := s.PromoteHATakeover(ctx, pending, payload); err == nil || s.CancelHATakeover(ctx, pending) == nil || s.CreateInstance(ctx, inst) == nil {
		t.Fatal("replayed promotion or bypassed reservation")
	}
	if _, err := s.AdvanceHA(ctx, op, "owned", "completed", payload); err == nil {
		t.Fatal("owned before materialization")
	}
	if err := s.InterruptHA(ctx); err != nil {
		t.Fatal(err)
	}
	interrupted := op
	interrupted.Phase = "recovery_required"
	if _, err := s.CompleteHATakeover(ctx, interrupted); err == nil || s.MaterializeHA(ctx, interrupted, inst, VMPolicy{}) == nil {
		t.Fatal("unconfirmed recovery")
	}
	if _, err := s.AdvanceHA(ctx, interrupted, "promoting", "running", payload); err == nil {
		t.Fatal("generic resume")
	}
	if ram, err := s.HASwitchMemoryMiB(ctx); err != nil || ram[op.Name] != 768 {
		t.Fatal(ram, err)
	}
	if resumed, err := s.ResumeHATakeover(ctx, interrupted); err != nil || resumed != op {
		t.Fatal(resumed, err)
	}
	if _, err := s.ResumeHATakeover(ctx, interrupted); err == nil {
		t.Fatal("duplicate resume")
	}
	if err := s.MaterializeHA(ctx, op, inst, VMPolicy{}); err != nil {
		t.Fatal(err)
	}
	if got, err := s.AdvanceHA(ctx, op, op.Step, "recovery_required", payload); err != nil || got != interrupted {
		t.Fatal(got, err)
	}
	if _, err := s.AdvanceHA(ctx, interrupted, "owned", "completed", payload); err == nil {
		t.Fatal("generic recovery completion")
	}
	want.Phase, want.Step = "completed", "owned"
	if got, err := s.CompleteHATakeover(ctx, interrupted); err != nil || got != want {
		t.Fatal(got, err)
	}
	if _, err := s.CompleteHATakeover(ctx, interrupted); err == nil || s.CheckHAFence(ctx, inst.Name) == nil {
		t.Fatal("duplicate completion or lost fence")
	}
}

func TestHATakeover(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "srv.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	var prev HAOperation
	for i, name := range []string{"pg", "cache", "other"} {
		op := standbyRequest(name)
		if name == "other" {
			op.Source = "c"
		}
		identity := HAStandbyIdentity{CIDR: fmt.Sprintf("172.28.0.%d/30", i*4), MAC: fmt.Sprintf("02:fc:aa:bb:cc:%02x", i), BackupSeries: op.InstanceID}
		if err := s.BeginHAStandby(ctx, op, identity); err != nil {
			t.Fatal(err)
		}
		if name == "pg" {
			op, err = s.HAForName(ctx, name)
			if err != nil {
				t.Fatal(err)
			}
			op = advanceTestHA(t, s, op, "reserved", "allocated", "configured", "ready")
			prev, err = s.AdvanceHA(ctx, op, "standby", "completed", `{"config":{"memory_mib":768}}`)
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	id := uuid.NewString()
	stale := prev
	stale.Payload = "{}"
	if _, err := s.BeginHATakeover(ctx, stale, id, "ops"); err == nil {
		t.Fatal("accepted changed standby")
	}
	want := prev
	want.ID, want.Actor, want.Action, want.Phase, want.Step = id, "ops", "takeover", "awaiting_proof", "prepared"
	op, err := s.BeginHATakeover(ctx, prev, id, "ops")
	if err != nil || op != want {
		t.Fatal(op, err)
	}
	if names, err := s.HAAffected(ctx, prev.Source); err != nil || !slices.Equal(names, []string{"cache", "pg"}) {
		t.Fatal(names, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.InterruptHA(ctx); err != nil {
		t.Fatal(err)
	}
	for _, step := range []string{"prepared", "proof_checked"} {
		want.Step = step
		if got, err := s.BeginHATakeover(ctx, prev, id, "ops"); err != nil || got != want {
			t.Fatal("replay", got, err)
		}
		if ram, err := s.HASwitchMemoryMiB(ctx); err != nil || ram[prev.Name] != 768 {
			t.Fatal(ram, err)
		}
		if _, err := s.BeginHATakeover(ctx, prev, id, "other"); err == nil {
			t.Fatal("changed actor")
		}
		if _, err := s.BeginHATakeover(ctx, prev, uuid.NewString(), "ops"); err == nil {
			t.Fatal("second takeover")
		}
		for _, action := range []string{"switch", "recover"} {
			if _, _, err := s.BeginHATransition(ctx, prev, uuid.NewString(), "ops", action); err == nil {
				t.Fatal(action)
			}
		}
		if _, _, err := s.BeginHAFollowup(ctx, prev.ResourceID, prev.Generation, uuid.NewString(), "ops", "disable"); err == nil {
			t.Fatal("disabled during takeover")
		}
		if _, err := s.AdvanceHA(ctx, want, "owned", "completed", want.Payload); err == nil || s.CheckHAFence(ctx, prev.Name) == nil {
			t.Fatal("unfenced takeover")
		}
		if err := s.ConfirmHATakeover(ctx, want); err != nil {
			t.Fatal(err)
		}
	}
	if s.ConfirmHATakeover(ctx, op) == nil || s.CancelHATakeover(ctx, op) == nil {
		t.Fatal("accepted stale prepared receipt")
	}
	if err := s.CancelHATakeover(ctx, want); err != nil {
		t.Fatal(err)
	}
	if got, err := s.HAForName(ctx, prev.Name); err != nil || got != prev {
		t.Fatal("lost standby", got, err)
	}
	if ram, err := s.HASwitchMemoryMiB(ctx); err != nil || len(ram) != 0 {
		t.Fatal(ram, err)
	}
	if _, err := s.BeginHATakeover(ctx, prev, id, "ops"); err == nil || s.ConfirmHATakeover(ctx, want) == nil {
		t.Fatal("reused canceled takeover")
	}
	sw := transitionTestHA(t, s, prev, uuid.NewString(), "switch")
	for _, phase := range []string{"pending", "running", "recovery_required"} {
		for _, host := range []string{sw.Source, sw.Target} {
			if names, err := s.HAAffected(ctx, host); err != nil || !slices.Contains(names, sw.Name) {
				t.Fatal(phase, host, names, err)
			}
		}
		switch phase {
		case "pending":
			sw = advanceTestHA(t, s, sw, "prepared")
		case "running":
			if err := s.InterruptHA(ctx); err != nil {
				t.Fatal(err)
			}
		}
	}
}
