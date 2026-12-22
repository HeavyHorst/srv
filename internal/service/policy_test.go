package service

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"srv/internal/model"
	"srv/internal/store"
)

func TestVMPolicyCommand(t *testing.T) {
	a := &App{store: newServiceTestStore(t), cfg: loadServiceTestConfig(t, nil)}
	inst := serviceTestInstance("demo", model.StateStopped, time.Now())
	ctx := t.Context()
	if err := a.store.CreateInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	cmd := func(login, command string, valid bool) string {
		t.Helper()
		r, err := a.dispatch(ctx, model.Actor{UserLogin: login}, commandRequest{args: strings.Fields(command), format: outputFormatJSON})
		if (err == nil) != valid {
			t.Fatalf("%s: %+v %v", command, r, err)
		}
		return r.stdout
	}
	owner := inst.CreatedByUser
	cmd("other@example.org", "policy demo --restart always", false)
	for _, arg := range []string{"--restart invalid", "--shutdown-timeout 0s", "--shutdown-timeout 1.5s", "--shutdown-timeout 301s", "--restart always --restart=no"} {
		cmd(owner, "policy demo "+arg, false)
	}
	cmd(owner, "policy demo --restart=on-failure --shutdown-timeout 2m", true)
	inst.State = model.StateReady
	if err := a.store.UpdateInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	cmd(owner, "policy demo --restart no --shutdown-timeout 3s", false)
	if got := cmd(owner, "policy demo", true); !strings.Contains(got, "on-failure") || !strings.Contains(got, "120") {
		t.Fatal(got)
	}
	cmd(owner, "policy demo --restart always", true)
	if got := cmd(owner, "policy demo --restart startup-only", true); !strings.Contains(got, "startup-only") {
		t.Fatal(got)
	}
}

func TestConfigurationWritesWaitForHAFence(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	a := &App{store: newServiceTestStore(t), cfg: loadServiceTestConfig(t, nil)}
	inst := serviceTestInstance("demo", model.StateStopped, time.Now())
	if err := a.store.CreateInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	actor := model.Actor{UserLogin: inst.CreatedByUser}
	run := func(command string) (commandResult, error) {
		return a.dispatch(ctx, actor, commandRequest{args: strings.Fields(command), format: outputFormatJSON})
	}
	for _, command := range []string{
		"policy demo --restart on-failure --shutdown-timeout 20s",
		"integration add http existing --target https://example.com",
		"integration add http other --target https://example.org",
		"integration enable demo existing",
	} {
		if _, err := run(command); err != nil {
			t.Fatalf("%s: %v", command, err)
		}
	}
	writes := []string{"policy demo --restart always", "policy demo --shutdown-timeout 5s", "integration enable demo other", "integration disable demo existing"}
	done := make(chan error, len(writes))
	id := uuid.NewString()
	// Queue the writers before the HA coordinator commits its reservation.
	func() {
		unlock := a.lockInstance(inst.Name)
		defer unlock()
		for _, command := range writes {
			go func() {
				_, err := run(command)
				done <- err
			}()
		}
		if err := waitInstanceRefs(ctx, a, inst.Name, 1+len(writes)); err != nil {
			t.Fatal(err)
		}
		if _, _, err := a.store.BeginHAEnable(ctx, store.HAEnableRequest{
			ID: id, Actor: "ops", Name: inst.Name, InstanceID: inst.ID, Source: "a", Target: "b", Topology: "pair",
		}); err != nil {
			t.Fatal(err)
		}
	}()
	for range writes {
		select {
		case err := <-done:
			if err == nil || !strings.Contains(err.Error(), "fenced by HA operation "+id) {
				t.Errorf("expected HA fence, got %v", err)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	if r, err := run("policy demo"); err != nil || !strings.Contains(r.stdout, "on-failure") || !strings.Contains(r.stdout, "20") {
		t.Fatalf("policy changed or unreadable: %+v %v", r, err)
	}
	if r, err := run("integration list-enabled demo"); err != nil || !strings.Contains(r.stdout, "existing") || strings.Contains(r.stdout, "other") {
		t.Fatalf("bindings changed or unreadable: %+v %v", r, err)
	}
}
