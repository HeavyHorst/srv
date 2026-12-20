package vmrunner

import (
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestRestoreAllocationChecks(t *testing.T) {
	p := blockPolicy{Pools: map[string]string{"fast": "vg"}}
	for _, id := range []string{RootClaimID("vm1"), "db"} {
		b := BlockVolume{Token: uuid.NewString(), Storage: "fast", FS: "ext4", SizeBytes: 8192}
		old := blockClaim{Name: "demo", ID: id, Block: b, Identity: "old", Target: "vg", Image: true, OperationID: uuid.NewString(), RequestedBytes: b.SizeBytes}
		claims := blockClaims{b.Token: old}
		q := BlockRequest{Name: old.Name, ID: id, Action: "create", Storage: "fast", FS: "ext4", SizeBytes: 4096, OperationID: uuid.NewString(), Image: true, Replaces: &b}
		checks, err := claims.restoreChecks(p, q)
		if err != nil || claims[b.Token] != old {
			t.Fatal("lost original claim", err)
		}
		next := old
		next.Block.Token, next.OperationID = uuid.NewString(), q.OperationID
		next.Block.SizeBytes, next.RequestedBytes = q.SizeBytes, q.SizeBytes
		if checks.available(next) == nil {
			t.Fatal("same physical device accepted")
		}
		next.Identity = "new"
		if checks.available(next) != nil || claims.available(next) == nil {
			t.Fatal("same-pool replacement must require explicit authorization")
		}
		claims[next.Block.Token] = next
		if _, err := claims.restoreChecks(p, q); err == nil {
			t.Fatal("accepted a third claim")
		}
		verify := BlockRequest{Name: old.Name, ID: id, Action: "verify-root", Block: next.Block, OperationID: old.OperationID}
		if _, _, err := claims.apply(t.Context(), p, verify, ""); err == nil || !strings.Contains(err.Error(), "cannot confirm restore successor") {
			t.Fatal("expected allocation mismatch", err)
		}
		verify.OperationID = next.OperationID
		if _, _, err := claims.apply(t.Context(), p, verify, ""); err == nil || claims[next.Block.Token] != next {
			t.Fatal("missing successor device must fail verification", err)
		}
		release := BlockRequest{Name: old.Name, ID: id, Action: "release", Block: b, OperationID: next.OperationID}
		if _, _, err := claims.apply(t.Context(), p, release, ""); err == nil || !strings.Contains(err.Error(), "verify restore successor") || claims[b.Token] != old {
			t.Fatal("missing successor must protect original", err)
		}
		delete(claims, b.Token)
		if _, _, err := claims.apply(t.Context(), p, release, ""); err != nil || claims[next.Block.Token] != next {
			t.Fatal("lost release response", err)
		}
		release.Block = next.Block
		if _, _, err := claims.apply(t.Context(), p, release, ""); err == nil {
			t.Fatal("accepted release of successor")
		}
	}
}
