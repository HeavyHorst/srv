package store

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"srv/internal/model"
)

func standbyRequest(name string) HAOperation {
	return HAOperation{
		HAEnableRequest: HAEnableRequest{ID: uuid.NewString(), InstanceID: uuid.NewString(), Name: name, Actor: "node:a", Source: "a", Target: "b", Topology: "pair"},
		ResourceID:      uuid.NewString(), Action: "enable", Generation: 1,
	}
}

func TestHAStandbyConcurrentAdmission(t *testing.T) {
	for _, contender := range []string{"instance", "standby"} {
		t.Run(contender, func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "srv.db")
			a, err := Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer a.Close()
			b, err := Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer b.Close()
			inst := testInstance("local", model.StateStopped, time.Now())
			first, second := standbyRequest("first"), standbyRequest("second")
			start := make(chan struct{})
			result := make(chan error, 1)
			go func() {
				<-start
				result <- a.BeginHAStandby(ctx, first, HAStandbyIdentity{CIDR: inst.NetworkCIDR, MAC: "02:fc:aa:bb:cc:ee", BackupSeries: first.InstanceID})
			}()
			close(start)
			if contender == "instance" {
				err = b.CreateInstance(ctx, inst)
			} else {
				err = b.BeginHAStandby(ctx, second, HAStandbyIdentity{CIDR: inst.NetworkCIDR, MAC: inst.GuestMAC, BackupSeries: second.InstanceID})
			}
			firstErr := <-result
			if (firstErr == nil) == (err == nil) {
				t.Fatal("expected exactly one subnet owner", firstErr, err)
			}
			for op, failure := range map[HAOperation]error{first: firstErr, second: err} {
				if failure != nil {
					if _, err := a.HAOperation(ctx, op.ID); !errors.Is(err, sql.ErrNoRows) {
						t.Fatal("partial reservation", err)
					}
				}
			}
		})
	}
}

func TestHAStandbyIdentityConflicts(t *testing.T) {
	ctx := t.Context()
	inst := testInstance("local", model.StateStopped, time.Now())
	inst.TailnetNodeID = "node"
	for field, identity := range map[string]HAStandbyIdentity{
		"cidr":   {inst.NetworkCIDR, "02:fc:aa:bb:cc:ee", "", "series"},
		"mac":    {"172.28.0.4/30", inst.GuestMAC, "", "series"},
		"node":   {"172.28.0.4/30", "02:fc:aa:bb:cc:ee", inst.TailnetNodeID, "series"},
		"series": {"172.28.0.4/30", "02:fc:aa:bb:cc:ee", "", inst.ID},
	} {
		t.Run(field, func(t *testing.T) {
			a, b := newTestStore(t), newTestStore(t)
			op := standbyRequest("peer")
			if err := a.CreateInstance(ctx, inst); err != nil {
				t.Fatal(err)
			}
			if a.BeginHAStandby(ctx, op, identity) == nil {
				t.Fatal("reserved local identity")
			}
			other := standbyRequest("other")
			claims := HAStandbyIdentity{inst.NetworkCIDR, inst.GuestMAC, inst.TailnetNodeID, inst.ID}
			if err := b.CheckHAPreCopyStandby(ctx, other, claims); err != nil {
				t.Fatal(err)
			}
			if err := b.BeginHAStandby(ctx, op, identity); err != nil {
				t.Fatal(err)
			}
			if err := b.InterruptHA(ctx); err != nil {
				t.Fatal(err)
			}
			if b.CheckHAPreCopyStandby(ctx, other, claims) == nil || b.CreateInstance(ctx, inst) == nil || b.BeginHAStandby(ctx, other, claims) == nil {
				t.Fatal("reused standby identity during recovery")
			}
		})
	}
}
