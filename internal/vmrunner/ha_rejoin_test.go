package vmrunner

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/google/uuid"
)

func TestHARejoinProtocol(t *testing.T) {
	boot := uuid.NewString()
	live := &HALiveOwner{BootID: uuid.NewString()}
	if (HARejoin{Live: live, Version: 1, ExpectedBoot: boot}).validProtocol("rejoin-connect", boot) {
		t.Fatal("accepted live request for both paths")
	}
	for _, action := range []string{"rejoin-preflight", "rejoin-probe", "rejoin-isolate", "rejoin-resume", "rejoin-link", "rejoin-finish"} {
		t.Run(action, func(t *testing.T) {
			p := HARejoin{Live: live, Version: 1, ExpectedBoot: boot}
			if !p.validProtocol(action, boot) || p.validProtocol(action, live.BootID) {
				t.Fatal("expected the local boot, not the owner's boot")
			}
			p.ExpectedBoot = ""
			if p.validProtocol(action, boot) != (action == "rejoin-preflight") {
				t.Fatal("only boot discovery may omit the local boot")
			}
			p.Returning = []HAGeneration{{}}
			if p.validProtocol(action, boot) {
				t.Fatal("accepted unbound direction check")
			}
			for _, version := range []int{0, 2} {
				p = HARejoin{Live: live, Version: version}
				if p.validProtocol(action, boot) {
					t.Fatalf("accepted live protocol %d", version)
				}
			}
			if (HARejoin{}).validProtocol(action, boot) != (action != "rejoin-probe" && action != "rejoin-link") {
				t.Fatal("wrong stopped protocol decision")
			}
			for _, p := range []HARejoin{{Version: 1}, {ExpectedBoot: boot}, {Grant: &HALiveGrant{}}, {Reservation: &HALiveReservation{}}, {Returning: []HAGeneration{{}}}} {
				if p.validProtocol(action, boot) {
					t.Fatal("accepted mixed stopped and live protocol")
				}
			}
		})
	}
}

func TestHARejoinStoppedProtocol(t *testing.T) {
	boot := uuid.NewString()
	p := HARejoin{Stopped: true, Version: 2}
	if !p.validProtocol("rejoin-preflight", boot) {
		t.Fatal("cannot discover lost reservation")
	}
	for _, action := range []string{"rejoin-isolate", "rejoin-resume", "rejoin-link", "rejoin-finish"} {
		if p.validProtocol(action, boot) {
			t.Fatal("missing live identity", action)
		}
		bound := p
		bound.Live, bound.ExpectedBoot = &HALiveOwner{BootID: boot}, boot
		if !bound.validProtocol(action, boot) || bound.validProtocol(action, uuid.NewString()) || bound.validProtocol("rejoin-probe", boot) {
			t.Fatal("unexpected boot or probe decision", action)
		}
		for _, version := range []int{0, 1, 3} {
			bound.Version = version
			if bound.validProtocol(action, boot) {
				t.Fatalf("accepted stopped %s with version %d", action, version)
			}
		}
	}
}

func TestHARejoinStoppedReservation(t *testing.T) {
	q := HARequest{Action: "recover-owner", OperationID: uuid.NewString(), Set: testDRBD(t, 0).set, Generation: 8}
	boot := uuid.NewString()
	live := HALiveOwner{BootID: boot, RequestID: uuid.NewString(), PID: 101, Ticks: 99}
	reservation := HALiveReservation{Actor: "admin", Boots: [3]string{boot, uuid.NewString(), uuid.NewString()}}
	r := haRecord{Request: q, Step: "isolated", BootID: boot, LiveOwner: &live, LivePrevious: uuid.NewString(), LiveReservation: &reservation, LiveStopped: true}
	dir := filepath.Join(t.TempDir(), q.Set.ResourceID)
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := r.write(dir); err != nil {
		t.Fatal(err)
	}
	r, err := readHARecord(dir)
	if err != nil {
		t.Fatal(err)
	}
	p := HARejoin{Previous: r.LivePrevious, Version: 2, Stopped: true}
	for _, step := range []string{"isolated", "owned"} {
		r.Step = step
		if !r.stoppedOwner(q, p, boot, true) || r.stoppedOwner(q, p, boot, false) {
			t.Fatal("only preflight may recover identity", step)
		}
	}
	for _, change := range []func(*haRecord){
		func(r *haRecord) { r.Step = "connecting" },
		func(r *haRecord) { r.LiveOwner = nil },
		func(r *haRecord) { r.LiveReservation = nil },
		func(r *haRecord) { r.LivePrevious = uuid.NewString() },
		func(r *haRecord) { r.Request.OperationID = uuid.NewString() },
		func(r *haRecord) { r.Request.Generation++ },
		func(r *haRecord) { r.BootID = uuid.NewString() },
	} {
		bad := r
		change(&bad)
		if bad.stoppedOwner(q, p, boot, true) {
			t.Fatal("recovered a different reservation")
		}
	}
	p.Live, p.Reservation = &live, &reservation
	if !r.stoppedOwner(q, p, boot, false) {
		t.Fatal("cannot resume original reservation")
	}
	p.Stopped = false
	if r.matchesRejoin(q, &p, boot) {
		t.Fatal("lost stopped-only fence on restart")
	}
	p.Stopped = true
	reservation.Boots[2] = uuid.NewString()
	if r.stoppedOwner(q, p, boot, false) {
		t.Fatal("accepted substituted witness")
	}
}

func TestHALiveRejoinIdentity(t *testing.T) {
	q := HARequest{Name: "demo", InstanceID: uuid.NewString(), Set: testDRBD(t, 1).set, Generation: 8, OperationID: uuid.NewString(), Action: "recover-owner"}
	live := HALiveOwner{BootID: uuid.NewString(), RequestID: uuid.NewString(), PID: 101, Ticks: 99}
	a := startReceipt{StartResultRequest: StartResultRequest{Name: q.Name, InstanceID: q.InstanceID, HostBootID: live.BootID, RequestID: live.RequestID},
		State: "started", HAResource: q.Set.ResourceID, HAGeneration: q.Generation, PID: live.PID, Ticks: live.Ticks}
	if !live.matches(&a, q, live.BootID) || live.matches(nil, q, live.BootID) || live.matches(&a, q, uuid.NewString()) {
		t.Fatal("wrong active receipt or boot decision")
	}
	for name, change := range map[string]func(*startReceipt){
		"boot":        func(a *startReceipt) { a.HostBootID = uuid.NewString() },
		"state":       func(a *startReceipt) { a.State = "accepted" },
		"name":        func(a *startReceipt) { a.Name = "other" },
		"incarnation": func(a *startReceipt) { a.InstanceID = uuid.NewString() },
		"resource":    func(a *startReceipt) { a.HAResource = uuid.NewString() },
		"generation":  func(a *startReceipt) { a.HAGeneration = 0 },
		"attempt":     func(a *startReceipt) { a.RequestID = uuid.NewString() },
		"pid":         func(a *startReceipt) { a.PID++ },
		"ticks":       func(a *startReceipt) { a.Ticks++ },
	} {
		bad := a
		change(&bad)
		if live.matches(&bad, q, live.BootID) {
			t.Errorf("accepted wrong %s", name)
		}
	}
	r := haRecord{Request: q, Step: "isolated", BootID: live.BootID, LiveOwner: &live, LivePrevious: uuid.NewString()}
	dir := filepath.Join(t.TempDir(), q.Set.ResourceID)
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := r.write(dir); err != nil {
		t.Fatal(err)
	}
	r, err := readHARecord(dir)
	if err != nil {
		t.Fatal(err)
	}
	proof := HARejoin{Previous: r.LivePrevious, Live: &live}
	if !r.matchesRejoin(q, &proof, live.BootID) || r.matchesRejoin(q, &proof, uuid.NewString()) {
		t.Fatal("wrong live replay decision")
	}
	if r.matchesRejoin(q, &HARejoin{Previous: proof.Previous}, live.BootID) {
		t.Fatal("accepted live to stopped replay")
	}
	proof.Previous = uuid.NewString()
	if r.matchesRejoin(q, &proof, live.BootID) {
		t.Fatal("accepted changed predecessor")
	}
	proof.Previous = r.LivePrevious
	live.Ticks++
	if r.matchesRejoin(q, &proof, live.BootID) {
		t.Fatal("accepted new process on replay")
	}
}

func TestHARejoinPredecessors(t *testing.T) {
	for owner := range 2 {
		q := HARequest{Set: testDRBD(t, owner).set, Generation: 8, OperationID: uuid.NewString(), Action: "recover-standby"}
		q.Set.Source = owner
		boot, previous := uuid.NewString(), uuid.NewString()
		for _, node := range []int{1 - owner, 2, owner} {
			for _, takeover := range []bool{false, true} {
				old := q
				old.OperationID, old.Action = previous, "standby"
				if takeover && node != owner {
					old.Set.Source, old.Generation = 1-owner, 7
				}
				r := haRecord{Request: old, Step: "standby", BootID: boot}
				if node == 1-owner {
					r.BootID = uuid.NewString()
				}
				if node == old.Set.Source {
					r.Step, r.Request.Action = "owned", "acquire"
					if takeover && node == owner {
						r.Request.Action, r.Request.TakeoverBoot, r.StandbyOperation = "takeover", boot, uuid.NewString()
					}
				}
				if !r.acceptsRejoin(q, node, boot, previous) {
					t.Fatalf("node %d takeover %t rejected", node, takeover)
				}
				wrongBoot := uuid.NewString()
				if node == 1-owner {
					wrongBoot = r.BootID
				}
				if r.acceptsRejoin(q, node, wrongBoot, previous) || r.acceptsRejoin(q, node, boot, uuid.NewString()) {
					t.Fatal("wrong boot or predecessor accepted")
				}
				for _, change := range []func(*haRecord){
					func(r *haRecord) { r.Request.Generation-- },
					func(r *haRecord) { r.Request.Set.ResourceID = uuid.NewString() },
					func(r *haRecord) { r.Request.Set.ConfigHash = "changed" },
					func(r *haRecord) { r.Pending = "release" },
					func(r *haRecord) { r.Step = "released" },
				} {
					bad := r
					change(&bad)
					if bad.acceptsRejoin(q, node, boot, previous) {
						t.Fatalf("accepted stale record: %+v", bad)
					}
				}
			}
		}
	}
}

func TestHARejoinInventoryIncludesOtherOwner(t *testing.T) {
	h := testDRBD(t, 0).h
	h.Data[0].Name = "a"
	s := &Server{config: ServerConfig{JailerBaseDir: t.TempDir(), HA: h, HAHost: "a"}}
	topology := h.Digest()
	ids := []string{uuid.NewString(), uuid.NewString()}
	slices.Sort(ids)
	for i, id := range ids {
		dir := filepath.Join(s.haRoot(), id)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		r := haRecord{Step: []string{"owned", "standby"}[i], Request: HARequest{Set: HASet{ResourceID: id, Topology: topology, Source: i}}}
		if err := r.write(dir); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.rejoinInventory(ids, topology); err != nil {
		t.Fatal(err)
	}
	if s.rejoinInventory(ids[:1], topology) == nil || s.rejoinInventory(ids[1:], topology) == nil || s.rejoinInventory(ids, "other") == nil {
		t.Fatal("incomplete or conflicting inventory accepted")
	}
	s.haMaintenance = true
	if err := s.checkMaintenanceExit(t.Context()); err != nil {
		t.Fatal(err)
	}
	s.haMaintenance = false
	for range 2 {
		if s.checkMaintenanceExit(t.Context()) == nil {
			t.Fatal("premature marker removal allowed normal operation")
		}
	}
}
