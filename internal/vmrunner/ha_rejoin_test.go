package vmrunner

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/google/uuid"
)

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
