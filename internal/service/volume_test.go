package service

import (
	"strings"
	"testing"
	"time"

	"srv/internal/model"
	"srv/internal/provision"
)

func TestVolumeCommand(t *testing.T) {
	ctx := t.Context()
	st := newServiceTestStore(t)
	inst := serviceTestInstance("alpha", model.StateReady, time.Now())
	if err := st.CreateInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	a := &App{store: st, cfg: loadServiceTestConfig(t, nil)}
	owner := model.Actor{UserLogin: inst.CreatedByUser}
	// Invalid and unauthorized requests must never reach the provisioner.
	for _, cmd := range []string{"volume", "volume list alpha extra", "volume delete alpha data", "volume delete alpha data --force", "volume create alpha data --size 0", "volume create alpha data"} {
		res, err := a.cmdVolume(ctx, owner, strings.Fields(cmd), outputFormatJSON)
		if err == nil || res.exitCode != 2 {
			t.Fatalf("%s: %+v %v", cmd, res, err)
		}
	}
	for _, cmd := range []string{"volume list alpha", "volume create alpha data --size 1G", "volume delete alpha data --confirm", "volume attach alpha data", "volume detach alpha data", "volume backup alpha data", "volume restore alpha data"} {
		res, err := a.cmdVolume(ctx, model.Actor{UserLogin: "bob@example.com"}, strings.Fields(cmd), outputFormatJSON)
		if err == nil || res.exitCode != 1 {
			t.Fatalf("%s: %+v %v", cmd, res, err)
		}
	}
	p, err := provision.New(a.cfg, nil, st)
	if err != nil {
		t.Fatal(err)
	}
	a.provisioner = p
	res, err := a.cmdVolume(ctx, owner, strings.Fields("volume list alpha"), outputFormatJSON)
	if err != nil || strings.TrimSpace(res.stdout) != "[]" {
		t.Fatalf("list: %+v %v", res, err)
	}
	res, err = a.cmdVolume(ctx, owner, strings.Fields("volume create alpha data --size 1G"), outputFormatJSON)
	if err == nil || !strings.Contains(res.stderr, "stopped VM") {
		t.Fatalf("create: %+v %v", res, err)
	}
}

func TestVolumeSnapshotBarrier(t *testing.T) {
	a := &App{snapshotOn: true}
	sess := newServiceTestSession(t.Context(), "", false, strings.Fields("volume delete demo data --confirm"))
	a.handleSession(sess)
	if !strings.Contains(sess.stderr.String(), errSnapshotInProgress.Error()) {
		t.Fatal(sess.stderr.String())
	}
}
