package service

import (
	"strings"
	"testing"
	"time"

	"srv/internal/model"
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
