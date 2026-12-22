package vmrunner

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestBackupReleaseClient(t *testing.T) {
	gen := uuid.NewString()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b releaseBackupRequest
		if r.URL.Path != releaseBackupEndpoint || json.NewDecoder(r.Body).Decode(&b) != nil || b.Name != "vm" || b.Generation != gen {
			t.Error("bad release request")
			return
		}
		if b.Invalidate {
			io.WriteString(w, gen)
		}
	}))
	defer srv.Close()
	c := Client{baseURL: srv.URL, httpClient: srv.Client()}
	if err := c.ReleaseBackup(t.Context(), "vm", gen, false); err == nil {
		t.Fatal("accepted missing release echo")
	}
	if err := c.ReleaseBackup(t.Context(), "vm", gen, true); err != nil {
		t.Fatal(err)
	}
}

func TestBackupRelease(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	if err := os.WriteFile(dir+"/lvm", []byte("#!/bin/sh\necho vg:0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	registry := dir + "/claims.json"
	parent := backupRef{Token: uuid.NewString(), Generation: uuid.NewString(), Identity: "parent"}
	next := backupRef{Token: uuid.NewString(), Generation: uuid.NewString(), Identity: "next"}
	first := blockClaim{Name: "vm", ID: "first", Block: BlockVolume{Token: "a", Storage: "fast"}, Target: "vg/pool", Identity: "origin", ConfirmedBackup: parent, PendingBackup: next}
	// A later disk still has a live reader when the group fails.
	later := blockClaim{Name: "vm", ID: "later", Block: BlockVolume{Token: "b"}, SnapshotToken: uuid.NewString()}
	other := first
	other.Block.Token, other.Name = "c", "other"
	claims := blockClaims{"a": first, "b": later, "c": other}
	release := func(generation string, invalidate bool) {
		t.Helper()
		if err := claims.releaseBackup(t.Context(), releaseBackupRequest{"vm", generation, invalidate, ""}, registry); err != nil {
			t.Fatal(err)
		}
		if claims["b"] != later || claims["c"] != other {
			t.Fatal("changed active reader or other VM")
		}
	}
	release(next.Generation, false)
	release(next.Generation, false)
	release(parent.Generation, false)
	if got := claims["a"]; got.PendingBackup != (backupRef{}) || got.ConfirmedBackup != parent {
		t.Fatalf("incorrect abandonment: %+v", got)
	}
	claims["a"] = first
	release(uuid.NewString(), true)
	if claims["a"] != first {
		t.Fatal("stale invalidation changed a reference")
	}
	release(parent.Generation, true)
	if got := claims["a"]; got.PendingBackup != next || got.ConfirmedBackup != (backupRef{}) {
		t.Fatalf("incorrect invalidation: %+v", got)
	}
}

func TestBackupPendingGrace(t *testing.T) {
	start := time.Now()
	if backupPending.expired("", start, time.Time{}) || backupPending.expired("", start.Add(pendingBackupGrace-time.Second), start) || !backupPending.expired("", start.Add(pendingBackupGrace), start) {
		t.Fatal("pending reference grace not respected")
	}
	if !backupRetired.expired("", start, time.Time{}) || !backupRetired.expired("offsite", start, time.Time{}) {
		t.Fatal("retired reference should be removed immediately")
	}
	for _, role := range []backupRole{backupConfirmed, backupEmpty, backupAmbiguous} {
		if role.expired("", start.Add(time.Hour), start) {
			t.Fatal("expired protected slot", role)
		}
	}
}
