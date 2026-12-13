package store

import (
	"testing"
	"time"

	"srv/internal/model"
)

func TestRestartBackoff(t *testing.T) {
	s := newTestStore(t)
	ctx := t.Context()
	now := time.Unix(1700000000, 0)
	inst := testInstance("demo", model.StateStopped, now)
	if err := s.CreateInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	if err := s.SetVMPolicy(ctx, inst.ID, VMPolicy{Restart: "always"}); err != nil {
		t.Fatal(err)
	}
	for _, seconds := range []int{30, 60, 120, 240, 300, 300} {
		if err := s.QueueRestart(ctx, inst.ID, false, now); err != nil {
			t.Fatal(err)
		}
		if ok, err := s.BeginRestart(ctx, inst.ID, now); err != nil || !ok {
			t.Fatalf("due attempt: %t %v", ok, err)
		}
		now = now.Add(time.Duration(seconds) * time.Second)
		p, err := s.VMPolicy(ctx, inst.ID)
		if err != nil || p.RestartDue != now.Unix() {
			t.Fatalf("want %v: %+v %v", now, p, err)
		}
		if ok, err := s.BeginRestart(ctx, inst.ID, now.Add(-time.Second)); err != nil || ok {
			t.Fatalf("early attempt: %t %v", ok, err)
		}
	}
	inst.State = model.StateReady
	if err := s.UpdateInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	if p, err := s.VMPolicy(ctx, inst.ID); err != nil || p.RestartDue != 0 {
		t.Fatalf("ready: %+v %v", p, err)
	}
	if err := s.QueueRestart(ctx, inst.ID, false, now.Add(-299*time.Second)); err != nil {
		t.Fatal(err)
	}
	if p, err := s.VMPolicy(ctx, inst.ID); err != nil || p.RestartDue != now.Unix() {
		t.Fatalf("rapid crash bypassed delay: %+v %v", p, err)
	}
	if err := s.SetVMPolicy(ctx, inst.ID, VMPolicy{Restart: "no"}); err != nil {
		t.Fatal(err)
	}
	if p, err := s.VMPolicy(ctx, inst.ID); err != nil || p.RestartDue != 0 {
		t.Fatalf("disabled: %+v %v", p, err)
	}
}
