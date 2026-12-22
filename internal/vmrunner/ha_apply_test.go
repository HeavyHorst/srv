package vmrunner

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestHAGeneration(t *testing.T) {
	d := testDRBD(t, 2)
	d.h.PortMin, d.h.PortMax, d.h.MinorMax = 7789, 7791, 5
	d.set.Topology, d.set.ConfigHash = d.h.Digest(), strings.Repeat("ab", 32)
	q := HARequest{Set: d.set, OperationID: d.set.RequestID}
	for _, generation := range []int64{-1, 0, 1, 7} {
		q.Generation = generation
		q.Action, q.OperationID = "reserve", d.set.RequestID
		if (q.validate(d.h, 2) == nil) != (generation == 1) {
			t.Fatal("reserve", generation)
		}
		q.Action, q.OperationID = "switch-check", uuid.NewString()
		if (q.validate(d.h, 2) == nil) != (generation > 0) {
			t.Fatal("switch-check", generation)
		}
	}
}

func TestHAWitnessChecksNeverAssumeSuccess(t *testing.T) {
	d := testDRBD(t, 2)
	d.h.Witness.Name = "witness"
	d.h.PortMin, d.h.PortMax, d.h.MinorMax = 7789, 7791, 5
	d.set.Topology, d.set.ConfigHash = d.h.Digest(), strings.Repeat("ab", 32)
	s := &Server{}
	s.config.HA, s.config.HAHost, s.config.JailerBaseDir = d.h, d.h.Witness.Name, d.dir
	dir := filepath.Join(s.haRoot(), d.set.ResourceID)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	d.dir = dir
	// A non-root test fails the directory ownership check first. As root,
	// the same inspection fails on the deliberately absent drbd.conf.
	want := d.checkConfig()
	if want == nil {
		t.Fatal("accepted missing DRBD config")
	}
	boot, err := hostBootID()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ step, previous, action string }{
		{"standby", "standby", "switch-check"},
		{"standby", "switch-standby", "switch-standby"},
		{"recover-up", "recover-up", "recover-check"},
		{"recover-check", "recover-check", "recover-check"},
		{"standby", "recover-standby", "recover-standby"},
	} {
		q := HARequest{Set: d.set, Generation: 2, OperationID: uuid.NewString(), Action: tc.previous}
		r := haRecord{Step: tc.step, Request: q, BootID: boot}
		if err := r.write(dir); err != nil {
			t.Fatal(err)
		}
		q.Action = tc.action
		if q.Action == "switch-check" {
			q.OperationID = uuid.NewString()
		}
		// Even an exact replay must inspect without overwriting the journal.
		if _, err := s.applyHA(t.Context(), q); err == nil || err.Error() != want.Error() {
			t.Fatalf("%+v: %v", tc, err)
		}
		if got, err := readHARecord(dir); err != nil || !reflect.DeepEqual(got, r) {
			t.Fatalf("journal changed after failed %s: %v", tc.action, err)
		}
	}
}

func TestHASwitchAndRecovery(t *testing.T) {
	set := testDRBD(t, 0).set
	var records [3]haRecord
	for node := range records {
		q := HARequest{Set: set, Generation: 1, OperationID: set.RequestID, Action: "standby"}
		if node != 2 {
			q.Disks = haCopyFixture().Disks
		}
		if node == set.Source {
			q.Action = "owned"
		}
		records[node] = haRecord{Request: q, Step: q.Action}
	}
	transition := func(node int, op, action, want, phase string) {
		t.Helper()
		r := &records[node]
		q := r.Request
		q.Action, q.OperationID = action, op
		if action == "switch-standby" || action == "acquire" {
			q.Generation++
			q.Set.Source = 1 - q.Set.Source
		}
		if step, err := r.next(q, node); err != nil || step != want {
			t.Fatalf("node %d %s: %s, %v", node, action, step, err)
		}
		bad := q
		bad.Generation++
		if _, err := r.next(bad, node); err == nil {
			t.Fatal(action, "accepted generation jump")
		}
		bad = q
		bad.Set.Source = 1 - q.Set.Source
		if _, err := r.next(bad, node); err == nil {
			t.Fatal(action, "accepted wrong owner")
		}
		bad = q
		bad.OperationID = r.Request.OperationID
		if bad.OperationID == op {
			bad.OperationID = uuid.NewString()
		}
		if _, err := r.next(bad, node); err == nil {
			t.Fatal(action, "accepted wrong operation")
		}
		if node != 2 {
			bad = q
			bad.Disks = slices.Clone(q.Disks)
			bad.Disks[1].Block.Token = records[1-node].Request.Disks[1].Block.Token
			if _, err := r.next(bad, node); err == nil {
				t.Fatal(action, "accepted peer token")
			}
		}
		if action == "switch-check" {
			return
		}
		r.Pending = action
		if _, err := r.next(q, node); err == nil {
			t.Fatal(action, "accepted pending action")
		}
		r.Request, r.Step = q, want
		if r.replayPhase(q, node) != "" {
			t.Fatal(action, "confirmed pending action")
		}
		r.Pending = ""
		if r.replayPhase(q, node) != phase || r.replayPhase(bad, node) != "" {
			t.Fatal(action, "wrong replay check")
		}
		if _, err := r.next(q, node); err == nil {
			t.Fatal(action, "would execute twice")
		}
	}
	for owner := range 2 {
		target := 1 - owner
		op := uuid.NewString()
		transition(target, op, "switch-check", "standby", "")
		transition(2, op, "switch-check", "standby", "")
		transition(owner, op, "release", "released", "secondary")
		transition(owner, op, "switch-standby", "standby", "recover")
		transition(2, op, "switch-standby", "standby", "recover")
		transition(target, op, "acquire", "owned", "synced")
		op = uuid.NewString()
		for node := range records {
			transition(node, op, "recover-up", "recover-up", "recover-up")
		}
		for node := range records {
			transition(node, op, "recover-check", "recover-check", "recover")
		}
		transition(target, op, "recover-owner", "owned", "synced")
		transition(owner, op, "recover-standby", "standby", "synced")
		transition(2, op, "recover-standby", "standby", "synced")
	}
}

func TestHAInterruptedSteps(t *testing.T) {
	for node := range 3 {
		d := testDRBD(t, node)
		dir := filepath.Join(d.dir, d.set.ResourceID)
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		q := HARequest{Set: d.set, Generation: 1, OperationID: d.set.RequestID, Action: "reserve"}
		r := haRecord{Request: q, Step: "reserved"}
		actions := []string{"allocate", "configure", "ready"}
		if node == 0 {
			actions = append(actions, "bootstrap", "synced", "copy", "owned", "restore", "demote")
		} else {
			actions = append(actions, "synced", "standby")
		}
		actions = append(actions, "down", "retire", "purge")
		for _, action := range actions {
			q.Action = action
			if action == "restore" || action == "down" && node != 0 || action == "purge" {
				q.OperationID = uuid.NewString()
			}
			step, err := r.next(q, node)
			if err != nil {
				t.Fatal(node, action, err)
			}
			bad := q
			bad.Generation++
			if _, err := r.next(bad, node); err == nil {
				t.Fatal("accepted stale generation", action)
			}
			r.Request, r.Pending = q, action
			if err := r.write(dir); err != nil {
				t.Fatal(err)
			}
			loaded, err := readHARecord(dir)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := loaded.next(q, node); err == nil {
				t.Fatal("replayed interrupted action", action)
			}
			r.Step, r.Pending = step, ""
			if action == "copy" {
				r.Digest = "verified"
			}
			if _, err := r.next(q, node); err == nil {
				t.Fatal("replayed completed action", action)
			}
		}
	}
}
