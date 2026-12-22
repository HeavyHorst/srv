package store

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"srv/internal/model"
)

func TestHAJournalRestart(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "srv.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	inst := testInstance("pg", model.StateStopped, time.Now().UTC())
	inst.ID = uuid.NewString()
	if err := s.CreateInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	q := HAEnableRequest{ID: uuid.NewString(), Actor: "ops", Name: inst.Name, InstanceID: inst.ID, Source: "a", Target: "b", Topology: "pair"}
	stale := q
	stale.InstanceID = uuid.NewString()
	if _, _, err := s.BeginHAEnable(ctx, stale); err == nil {
		t.Fatal("wrong VM accepted")
	}
	if _, err := s.HAOperation(ctx, q.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("partial journal", err)
	}
	op, fresh, err := s.BeginHAEnable(ctx, q)
	if err != nil || !fresh || op.ResourceID == "" || op.Generation != 1 {
		t.Fatal(op, fresh, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if got, fresh, err := s.BeginHAEnable(ctx, q); err != nil || fresh || got != op {
		t.Fatal("replayed intent", got, fresh, err)
	}
	for _, field := range []string{"ID", "Actor", "InstanceID", "Name", "Source", "Target", "Topology"} {
		changed := q
		fields := map[string]*string{"ID": &changed.ID, "Actor": &changed.Actor, "InstanceID": &changed.InstanceID, "Name": &changed.Name, "Source": &changed.Source, "Target": &changed.Target, "Topology": &changed.Topology}
		*fields[field] = uuid.NewString()
		if _, _, err := s.BeginHAEnable(ctx, changed); err == nil {
			t.Fatal("changed binding", field)
		}
	}
	if err := s.DeleteInstance(ctx, q.Name); err == nil {
		t.Fatal("deleted fenced VM")
	}
	if id, err := s.HAReservation(ctx, q.Name); err != nil || id != q.ID {
		t.Fatal(id, err)
	}
}

func TestHAConcurrentAdmission(t *testing.T) {
	ctx := t.Context()
	s := newTestStore(t)
	inst := testInstance("pg", model.StateStopped, time.Now().UTC())
	inst.ID = uuid.NewString()
	if err := s.CreateInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	q := HAEnableRequest{ID: uuid.NewString(), Actor: "ops", Name: inst.Name, InstanceID: inst.ID, Source: "a", Target: "b", Topology: "pair"}
	results := make(chan bool, 8)
	for range cap(results) {
		go func() {
			_, created, err := s.BeginHAEnable(ctx, q)
			if err != nil {
				t.Error(err)
			}
			results <- created
		}()
	}
	count := 0
	for range cap(results) {
		if <-results {
			count++
		}
	}
	if count != 1 {
		t.Fatal(count)
	}
}

func beginTestHA(t *testing.T, s *Store) HAOperation {
	t.Helper()
	inst := testInstance("pg", model.StateStopped, time.Now().UTC())
	inst.ID = uuid.NewString()
	if err := s.CreateInstance(t.Context(), inst); err != nil {
		t.Fatal(err)
	}
	op, fresh, err := s.BeginHAEnable(t.Context(), HAEnableRequest{ID: uuid.NewString(), Actor: "ops", Name: inst.Name, InstanceID: inst.ID, Source: "a", Target: "b", Topology: "pair"})
	if err != nil || !fresh || op.Action != "enable" {
		t.Fatal(op, fresh, err)
	}
	return op
}

func advanceTestHA(t *testing.T, s *Store, op HAOperation, steps ...string) HAOperation {
	t.Helper()
	for _, step := range steps {
		phase := "running"
		switch step {
		case "owned", "standby", "retired", "purged":
			phase = "completed"
		}
		next, err := s.AdvanceHA(t.Context(), op, step, phase, `{"local":"`+step+`"}`)
		if err != nil {
			t.Fatalf("%s -> %s: %v", op.Step, step, err)
		}
		op = next
	}
	return op
}

func TestHAAdvanceCAS(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "srv.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	op := beginTestHA(t, s)
	for _, change := range []func(*HAOperation){
		func(o *HAOperation) { o.ID = uuid.NewString() },
		func(o *HAOperation) { o.ResourceID = uuid.NewString() },
		func(o *HAOperation) { o.InstanceID = uuid.NewString() },
		func(o *HAOperation) { o.Generation++ },
		func(o *HAOperation) { o.Phase = "running" },
		func(o *HAOperation) { o.Step = "reserved" },
		func(o *HAOperation) { o.Payload = "{}" },
	} {
		stale := op
		change(&stale)
		if _, err := s.AdvanceHA(ctx, stale, "reserved", "running", `{"new":true}`); err == nil {
			t.Fatal("accepted stale receipt", stale)
		}
	}
	for _, bad := range [][3]string{{"reserved", "completed", ""}, {"reserved", "running", "{"}, {"owned", "completed", ""}, {"bootstrap", "running", ""}, {"retired", "completed", ""}} {
		if _, err := s.AdvanceHA(ctx, op, bad[0], bad[1], bad[2]); err == nil {
			t.Fatal("accepted transition", bad)
		}
	}
	ready := advanceTestHA(t, s, op, "staging", "reserved", "allocated", "configured", "ready")
	other, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	results := make(chan error, 2)
	for _, db := range []*Store{s, other} {
		go func() {
			_, err := db.AdvanceHA(ctx, ready, "bootstrap", "running", ready.Payload)
			results <- err
		}()
	}
	if a, b := <-results, <-results; (a == nil) == (b == nil) {
		t.Fatal("expected one bootstrap winner", a, b)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	got, fresh, err := s.BeginHAEnable(ctx, op.HAEnableRequest)
	if err != nil || fresh || got.Step != "bootstrap" || got.Payload != ready.Payload {
		t.Fatal(got, fresh, err)
	}
	if _, err := s.AdvanceHA(ctx, got, "bootstrap", "running", "{}"); err == nil {
		t.Fatal("replayed bootstrap")
	}
	if err := s.InterruptHA(ctx); err != nil {
		t.Fatal(err)
	}
	failed, err := s.HAOperation(ctx, got.ID)
	if err != nil || failed.Phase != "recovery_required" || failed.Step != "bootstrap" {
		t.Fatal(err)
	}
	for _, step := range []string{"ready", "bootstrap", "synced"} {
		if _, err := s.AdvanceHA(ctx, failed, step, "running", failed.Payload); err == nil {
			t.Fatal("resumed after ambiguous bootstrap", step)
		}
	}
}

func TestHAStandbyAndFollowup(t *testing.T) {
	ctx := t.Context()
	a, b := newTestStore(t), newTestStore(t)
	initial := beginTestHA(t, a)
	identity := HAStandbyIdentity{CIDR: "172.28.0.4/30", MAC: "02:fc:aa:bb:cc:ee", BackupSeries: initial.InstanceID}
	local := testInstance("local", model.StateStopped, time.Now().UTC())
	local.ID = uuid.NewString()
	if err := b.CreateInstance(ctx, local); err != nil {
		t.Fatal(err)
	}
	for _, collideName := range []bool{true, false} {
		collision := initial
		if collideName {
			collision.Name = local.Name
		} else {
			collision.InstanceID = local.ID
		}
		if err := b.BeginHAStandby(ctx, collision, identity); err == nil {
			t.Fatal("standby over local VM")
		}
	}
	owner := advanceTestHA(t, a, initial, "reserved", "allocated", "configured", "ready")
	if err := b.BeginHAStandby(ctx, owner, identity); err != nil {
		t.Fatal(err)
	}
	peer, err := b.HAForName(ctx, owner.Name)
	if err != nil || peer != initial {
		t.Fatal("imported remote progress", peer, err)
	}
	peer = advanceTestHA(t, b, peer, "reserved", "allocated", "configured", "ready")
	if err := b.BeginHAStandby(ctx, initial, identity); err != nil {
		t.Fatal(err)
	}
	changed := identity
	changed.CIDR = "172.28.0.8/30"
	if err := b.BeginHAStandby(ctx, initial, changed); err == nil {
		t.Fatal("standby replay changed subnet")
	}
	if _, err := b.AdvanceHA(ctx, peer, "bootstrap", "running", "{}"); err == nil {
		t.Fatal("standby may not bootstrap")
	}
	peer = advanceTestHA(t, b, peer, "standby")
	owner = advanceTestHA(t, a, owner, "bootstrap", "synced", "copied", "owned")
	if out, err := json.Marshal(owner); err != nil || bytes.Contains(out, []byte("local")) {
		t.Fatal("payload exposed", string(out), err)
	}
	for s, op := range map[*Store]HAOperation{a: owner, b: peer} {
		if s.CheckHAFence(ctx, op.Name) == nil {
			t.Fatal("missing fence", op.Step)
		}
		id := uuid.NewString()
		if _, _, err := s.BeginHAFollowup(ctx, op.ResourceID, op.Generation, id, "ops", "purge"); err == nil {
			t.Fatal("premature purge")
		}
		if _, _, err := s.BeginHAFollowup(ctx, op.ResourceID, op.Generation+1, id, "ops", "disable"); err == nil {
			t.Fatal("stale generation")
		}
		d, fresh, err := s.BeginHAFollowup(ctx, op.ResourceID, op.Generation, id, "ops", "disable")
		if err != nil || !fresh || d.Payload != op.Payload || d.ID != id || d.Action != "disable" {
			t.Fatal(d, fresh, err)
		}
		if got, err := s.HAForName(ctx, op.Name); err != nil || got != d {
			t.Fatal(got, err)
		}
		if _, _, err := s.BeginHAFollowup(ctx, op.ResourceID, op.Generation, id, "another", "disable"); err == nil {
			t.Fatal("actor changed")
		}
		if _, err := s.AdvanceHA(ctx, d, "retired", "completed", d.Payload); err == nil {
			t.Fatal("skipped teardown")
		}
		if s == a {
			d = advanceTestHA(t, s, d, "returning", "restored", "demoted")
		}
		d = advanceTestHA(t, s, d, "down")
		replacement := testInstance("replacement", model.StateStopped, time.Now().UTC())
		replacement.NetworkCIDR = identity.CIDR
		if s == b && s.CreateInstance(ctx, replacement) == nil {
			t.Fatal("released subnet before retire")
		}
		d = advanceTestHA(t, s, d, "retired")
		if s == b {
			if err := s.CreateInstance(ctx, replacement); err != nil {
				t.Fatal("subnet still reserved after retire", err)
			}
		}
		if got, fresh, err := s.BeginHAFollowup(ctx, op.ResourceID, op.Generation, id, "ops", "disable"); err != nil || fresh || got != d {
			t.Fatal(got, fresh, err)
		}
		if _, err := s.HAForName(ctx, op.Name); !errors.Is(err, sql.ErrNoRows) {
			t.Fatal("still bound", err)
		}
	}
	stale := initial
	stale.ID = uuid.NewString()
	if b.BeginHAStandby(ctx, initial, identity) == nil || b.BeginHAStandby(ctx, stale, identity) == nil {
		t.Fatal("rebound old resource")
	}
	q := initial.HAEnableRequest
	q.ID = uuid.NewString()
	newOp, fresh, err := a.BeginHAEnable(ctx, q)
	if err != nil || !fresh {
		t.Fatal(newOp, fresh, err)
	}
	p, fresh, err := a.BeginHAFollowup(ctx, owner.ResourceID, owner.Generation, uuid.NewString(), "ops", "purge")
	if err != nil || !fresh || p.Payload != `{"local":"retired"}` {
		t.Fatal(p, fresh, err)
	}
	if _, err := a.AdvanceHA(ctx, p, p.Step, "failed", p.Payload); err != nil {
		t.Fatal(err)
	}
	p, fresh, err = a.BeginHAFollowup(ctx, owner.ResourceID, owner.Generation, uuid.NewString(), "ops", "purge")
	if err != nil || !fresh {
		t.Fatal("backup rejection prevented a fresh purge", p, err)
	}
	p = advanceTestHA(t, a, p, "purged")
	if got, fresh, err := a.BeginHAFollowup(ctx, p.ResourceID, p.Generation, p.ID, p.Actor, "purge"); err != nil || fresh || got != p {
		t.Fatal(got, fresh, err)
	}
	if _, _, err := a.BeginHAFollowup(ctx, p.ResourceID, p.Generation, uuid.NewString(), p.Actor, "purge"); err == nil {
		t.Fatal("second purge")
	}
	if got, err := a.HAForName(ctx, q.Name); err != nil || got != newOp {
		t.Fatal("purge touched new binding", got, err)
	}
}
