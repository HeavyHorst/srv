package vmrunner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"srv/internal/config"
)

func TestHARejectedPlacement(t *testing.T) {
	ctx := t.Context()
	old := reserveHAPlacement
	t.Cleanup(func() { reserveHAPlacement = old })
	reserveHAPlacement = func(_ context.Context, _ *config.HA, node int, _ HASet, _ []HASet) (HAPlacement, error) {
		if node == 1 {
			return HAPlacement{}, errors.New("insufficient capacity")
		}
		return HAPlacement{Port: 7789, Minors: []int{0, 1}}, nil
	}
	q := haCopyFixture()
	q.Action, q.Generation, q.OperationID = "reserve", 1, uuid.NewString()
	q.Set.ResourceID, q.Set.RequestID = uuid.NewString(), q.OperationID
	for node := range 2 {
		s, _, _ := newRunnerShutdownTestServer(t)
		dir := filepath.Join(s.haRoot(), q.Set.ResourceID)
		if err := os.MkdirAll(s.haRoot(), 0700); err != nil {
			t.Fatal(err)
		}
		res, err := s.reserveHALocked(ctx, node, q, dir, nil)
		if err != nil || res.BootID == "" {
			t.Fatal(res, err)
		}
		if node == 0 {
			q.Set = res.Set
			s.haRecoveryRegistry = testRootRegistry(t, t.TempDir(), blockClaims{})
			holds := haPoolHolds{haSpaceKey(q.Set): {Pool: "fast", Replica: 512, Sources: map[string]int64{}}}
			if err := atomicColdJSON(poolHoldsPath(s.haRecoveryRegistry.dir), holds, 0600); err != nil {
				t.Fatal(err)
			}
			cancel := q
			cancel.Action = "reserve-cancel"
			unlock, err := s.lockName(q.Name)
			if err != nil {
				t.Fatal(err)
			}
			busy, stop := context.WithTimeout(ctx, 50*time.Millisecond)
			_, err = s.readHAReservation(busy, node, cancel, dir, nil)
			stop()
			unlock()
			if err == nil || s.matchHAFence(q) != nil {
				t.Fatal("released busy name")
			}
			if got, err := s.readHAReservation(ctx, node, cancel, dir, nil); err != nil || got.Step != "reserve-cancelled" {
				t.Fatal(got, err)
			}
			if got, err := readPoolHolds(s.haRecoveryRegistry.dir); err != nil || len(got) != 0 {
				t.Fatal("capacity stranded", got, err)
			}
		} else if res.Step != "reserve-rejected" || res.Rejection == "" {
			t.Fatal(res)
		}
		s = NewServer(s.log, s.config)
		r, err := readHARecord(dir)
		if err != nil || r.Step != "purged" {
			t.Fatal("missing tombstone", r, err)
		}
		if _, err := s.reserveHALocked(ctx, node, q, dir, nil); err == nil {
			t.Fatal("replayed rejected reservation")
		}
		allocate := q
		allocate.Action, allocate.Set.Nodes = "allocate", testDRBD(t, node).set.Nodes
		if _, err := r.next(allocate, node); err == nil {
			t.Fatal("allocated rejected reservation")
		}
		if node == 0 {
			start := receiptRequest(t)
			start.InstanceID = q.InstanceID
			s.start = func(context.Context, StartRequest) (StartResponse, error) {
				receiptRuntime(t, s.config, q.Name)
				return StartResponse{PID: os.Getpid()}, nil
			}
			if got, err := receiptHTTPClient(t, s.Handler()).StartInstanceVM(ctx, start); err != nil || got.PID != os.Getpid() {
				t.Fatal("local start still blocked", got, err)
			}
		}
	}
}
