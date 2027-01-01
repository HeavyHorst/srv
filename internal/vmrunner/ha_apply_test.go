package vmrunner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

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

func TestHAHandoffBackupGate(t *testing.T) {
	d := testDRBD(t, 0)
	d.h.Data[0].Name = "owner"
	d.h.PortMin, d.h.PortMax, d.h.MinorMax = 7789, 7791, 5
	s := &Server{}
	s.config.HA, s.config.HAHost, s.config.JailerBaseDir = d.h, "owner", d.dir
	q := haCopyFixture()
	d.set.Sizes, d.set.Topology, d.set.ConfigHash = q.Set.Sizes, d.h.Digest(), strings.Repeat("ab", 32)
	q.Set, q.Generation, q.OperationID, q.Action = d.set, 2, uuid.NewString(), "acquire"
	dir := filepath.Join(s.haRoot(), q.Set.ResourceID)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	r := haRecord{Request: q, Step: "owned", BootID: uuid.NewString()}
	if err := r.write(dir); err != nil {
		t.Fatal(err)
	}
	q.Action, q.OperationID = "backup-check", uuid.NewString()
	lock, err := lockHADir(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	_, err = s.applyHA(ctx, q)
	lock.Close()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("probe bypassed resource lock", err)
	}
	if result, err := s.applyHA(t.Context(), q); err != nil || result.Step != "backup-clear" {
		t.Fatal(result, err)
	}
	path := filepath.Join(dir, "backup-v1.json")
	intent := haBackupIntent{HALiveBackup: HALiveBackup{
		Binding: r.Request, Owner: HALiveOwner{RequestID: uuid.NewString(), BootID: r.BootID, PID: 77, Ticks: 91},
		JobID: uuid.NewString(), SeriesID: uuid.NewString(), StoreID: uuid.NewString(), ManifestID: uuid.NewString(),
	}}
	for i, lv := range d.lvs {
		intent.addOrigin(i, strings.Repeat("d", 32), lv.UUID)
	}
	for _, phase := range []string{"reserved", "capturing", "cleanup_pending"} {
		intent.Phase = phase
		if phase == "cleanup_pending" {
			intent.Origins[0].SnapshotUUID = "abcdef-1234-5678-abcd-efgh-1234-567899"
		}
		if err := atomicColdJSON(path, intent, 0600); err != nil {
			t.Fatal(err)
		}
		if phase == "reserved" {
			if _, err := s.applyHA(t.Context(), q); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(path); err != nil {
				t.Fatal("probe removed disposable receipt", err)
			}
			continue
		}
		for _, action := range []string{"backup-check", "release", "restore", "purge", "rejoin-resume"} {
			request := q
			request.Action = action
			if action == "rejoin-resume" {
				request.Rejoin = &HARejoin{}
			}
			if _, err := s.applyHA(t.Context(), request); err == nil || !strings.Contains(err.Error(), "HA backup recovery required") {
				t.Fatal(phase, action, err)
			}
		}
		if got, err := readHARecord(dir); err != nil || !reflect.DeepEqual(got, r) {
			t.Fatal("changed binding before clearance", got, err)
		}
		released := haRecord{Request: q, Step: "released", BootID: r.BootID}
		released.Request.Action = "release"
		if err := released.write(dir); err != nil {
			t.Fatal(err)
		}
		if _, err := s.applyHA(t.Context(), released.Request); err == nil || !strings.Contains(err.Error(), "HA backup recovery required") {
			t.Fatal("replayed release", phase, err)
		}
		if err := r.write(dir); err != nil {
			t.Fatal(err)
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
		{"standby", "standby", "takeover-check"},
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

func TestHATakeoverBinding(t *testing.T) {
	set := testDRBD(t, 0).set
	q := HARequest{Set: set, Generation: 7, OperationID: uuid.NewString(), Action: "takeover-check"}
	r := haRecord{Request: q, Step: "standby"}
	for _, action := range []string{"standby", "switch-standby", "recover-standby"} {
		r.Request.Action = action
		for _, node := range []int{1, 2} {
			if step, err := r.next(q, node); err != nil || step != "standby" {
				t.Fatalf("%s node %d: %s %v", action, node, step, err)
			}
		}
	}
	if _, err := r.next(q, 0); err == nil {
		t.Fatal("accepted owner")
	}
	for _, change := range []func(*haRecord){
		func(r *haRecord) { r.Request.OperationID = uuid.NewString() },
		func(r *haRecord) { r.Request.Generation++ },
		func(r *haRecord) { r.Request.Set.Source = 1 },
		func(r *haRecord) { r.Request.Action = "release" },
		func(r *haRecord) { r.Step = "recover-check" },
		func(r *haRecord) { r.Pending = "acquire" },
	} {
		bad := r
		change(&bad)
		if _, err := bad.next(q, 2); err == nil {
			t.Fatalf("accepted conflicting record %+v", bad)
		}
	}
}

func TestHATakeoverJournal(t *testing.T) {
	for node := range 2 {
		d := testDRBD(t, node)
		d.h.PortMin, d.h.PortMax, d.h.MinorMax = 7789, 7791, 5
		d.h.ManagementNodeID = "manager"
		old := haCopyFixture()
		d.set.Sizes = old.Set.Sizes
		old.Set, old.Action, old.OperationID, old.Generation = d.set, "recover-standby", uuid.NewString(), 7
		old.Set.Source, old.Set.Topology, old.Set.ConfigHash = 1-node, d.h.Digest(), strings.Repeat("ab", 32)
		r := haRecord{Request: old, Step: "standby", BootID: uuid.NewString()}
		q := old
		q.Action, q.OperationID, q.TakeoverBoot = "takeover", uuid.NewString(), r.BootID
		q.Set.Source, q.Generation = node, old.Generation+1
		status, check := q, old
		status.Action, check.Action = "takeover-status", "takeover-check"
		for _, req := range []HARequest{q, status} {
			if err := req.validate(d.h, node); err != nil {
				t.Fatal(err)
			}
			if req.validate(d.h, 1-node) == nil || req.validate(d.h, 2) == nil {
				t.Fatal("accepted takeover on wrong host")
			}
		}
		assert := func(req HARequest, want string) {
			t.Helper()
			if step, err := r.next(req, node); step != want || (err == nil) != (want != "") {
				t.Fatalf("%s/%s -> %s: got %s %v, want %s", r.Step, r.Pending, req.Action, step, err, want)
			}
		}
		assert(status, "")
		assert(q, "owned")
		bad := q
		bad.OperationID = old.OperationID
		assert(bad, "")
		bad.OperationID = old.Set.RequestID
		assert(bad, "")
		mutations := []func(*HARequest){
			func(b *HARequest) { b.Generation++ },
			func(b *HARequest) { b.Set.Source = 1 - node },
			func(b *HARequest) { b.TakeoverBoot = uuid.NewString() },
			func(b *HARequest) { b.Disks = slices.Clone(b.Disks); b.Disks[1].Block.Token = uuid.NewString() },
		}
		for _, mutate := range mutations {
			bad = q
			mutate(&bad)
			assert(bad, "")
		}
		r.Request, r.StandbyOperation, r.Pending = q, old.OperationID, "takeover"
		assert(q, "")
		assert(check, "standby")
		bad = check
		bad.OperationID = uuid.NewString()
		assert(bad, "")
		r.TakeoverRechecked = true
		assert(q, "owned")
		bad = q
		bad.OperationID = uuid.NewString()
		assert(bad, "")
		for _, step := range []string{"standby", "owned"} {
			if step == "owned" {
				r.Step, r.Pending = step, ""
				assert(check, "")
			}
			r.TakeoverRechecked = false
			assert(q, "")
			assert(status, "owned")
			bad = status
			bad.OperationID = uuid.NewString()
			assert(bad, "")
			for _, mutate := range mutations {
				bad = status
				mutate(&bad)
				assert(bad, "")
			}
			r.BootID = uuid.NewString()
			assert(status, "")
			r.BootID = q.TakeoverBoot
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
		actions := []string{"allocate", "configure"}
		if node != 2 {
			actions = append(actions, "link")
		}
		actions = append(actions, "ready")
		if node == 0 {
			actions = append(actions, "bootstrap", "synced", "copy", "owned", "restore", "demote")
		} else {
			actions = append(actions, "synced", "standby")
		}
		actions = append(actions, "down", "retire", "purge")
		for _, action := range actions {
			q.Action = action
			if r.Step == "configured" || r.Step == "linked" {
				wrong := q
				wrong.Action = "bootstrap"
				if _, err := r.next(wrong, node); err == nil {
					t.Fatal("bootstrap before ready", node, r.Step)
				}
			}
			if r.Step == "configured" {
				wrong := q
				wrong.Action = "ready"
				if node == 2 {
					wrong.Action = "link"
				}
				if _, err := r.next(wrong, node); err == nil {
					t.Fatal("accepted wrong data link transition", node, wrong.Action)
				}
			}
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
			if _, err := loaded.next(bad, node); err == nil {
				t.Fatal("replayed interrupted action with changed generation", action)
			}
			if retry, err := loaded.next(q, node); action == "allocate" {
				if err != nil || retry != "allocated" {
					t.Fatal("cannot reconcile interrupted allocation", retry, err)
				}
			} else if err == nil {
				t.Fatal("replayed interrupted action", action)
			}
			r.Step, r.Pending = step, ""
			if action == "allocate" && (r.replayPhase(q, node) != "allocated" || r.replayPhase(bad, node) != "") {
				t.Fatal("lost allocation reply must match the exact request", node)
			}
			if action == "copy" {
				r.Digest = "verified"
			}
			if _, err := r.next(q, node); err == nil {
				t.Fatal("replayed completed action", action)
			}
		}
	}
}
