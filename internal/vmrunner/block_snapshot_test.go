package vmrunner

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestSnapshotBlockCommit(t *testing.T) {
	for _, body := range []string{"abc", "abcd"} {
		finished := 0
		var dst bytes.Buffer
		err := streamSnapshot(&dst, io.NopCloser(strings.NewReader(body)), 4, func() error {
			finished++
			if len(body) == 4 {
				return errors.New("invalid snapshot")
			}
			return nil
		})
		if err == nil || dst.String() != "abc" || finished != 1 {
			t.Fatalf("body=%q got %q %v finished=%d", body, dst.String(), err, finished)
		}
	}
}

func TestSnapshotBlockInterrupted(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "source")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(4096); err != nil {
		t.Fatal(err)
	}
	reader, writer := io.Pipe()
	reader.Close()
	defer writer.Close()
	finished := false
	err = streamSnapshot(writer, f, 4096, func() error {
		finished = true
		if _, err := f.Stat(); !errors.Is(err, os.ErrClosed) {
			t.Fatal("removing snapshot before stream closed")
		}
		return nil
	})
	if !errors.Is(err, io.ErrClosedPipe) || !finished {
		t.Fatal("did not abort and clean up interrupted stream")
	}
}

func TestSnapshotBlockClaim(t *testing.T) {
	p := blockPolicy{Devices: map[string]string{"raw": "/dev/unused"}}
	b := BlockVolume{Device: "raw", Token: uuid.NewString(), SizeBytes: 4096}
	claims := blockClaims{b.Token: {Name: "vm", ID: "db", Target: "/dev/unused", Block: b, Identity: "dm/uuid:LVM-ab"}}
	q := BlockRequest{Action: "snapshot", Name: "vm", ID: "db", Block: b}
	d := backupDisk{request: q}
	if err := d.pinSnapshot(t.Context(), p, claims); err == nil || !strings.Contains(err.Error(), "managed LV") {
		t.Fatalf("RAW snapshot: %v", err)
	}
	d.request.Block.SizeBytes -= 512
	if err := d.pinSnapshot(t.Context(), p, claims); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("stale descriptor: %v", err)
	}
}

func TestSnapshotBlockHealth(t *testing.T) {
	for _, tc := range []struct {
		attr, used string
		ok         bool
	}{
		{"sri-a-s---", "99.99", true}, {"sri-a-s---", "100.00", false},
		{"sri-a-s---", "", false}, {"sri-a-s---", "NaN", false},
		{"sri-I-s---", "0.01", false}, {"sri-S-s---", "0.01", false},
		{"swi-a-s---", "0.01", false}, {"Vri-a-tz-k", "100.00", true},
	} {
		status := lvSnapshotStatus{attr: tc.attr, percent: tc.used}
		if (status.healthy() == nil) != tc.ok {
			t.Fatalf("unexpected health: %+v", tc)
		}
	}
}

func TestSnapshotBlockRecovery(t *testing.T) {
	dir := t.TempDir()
	registry := filepath.Join(dir, "claims.json")
	log := filepath.Join(dir, "log")
	t.Setenv("PATH", dir)
	t.Setenv("LOG", log)
	for name, script := range map[string]string{
		"lvm": `echo vg:2`,
		"lvs": `case "$*" in
*origin_uuid*) echo "$STATUS";;
*lv_kernel_major*) echo "253:2:srv.$TOKEN";;
*) echo "vg:srv-source:a:b"; echo "vg:srv-$TOKEN:a:c";;
esac`,
		"lvremove": `echo "$*" >> "$LOG"; exit "${FAIL:-0}"`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	c := blockClaim{Target: "vg", Identity: "dm/uuid:LVM-ab", SnapshotToken: uuid.NewString(), Block: BlockVolume{Token: "source", Storage: "fast", SizeBytes: 4096}}
	claims := blockClaims{"source": c}
	t.Setenv("TOKEN", c.SnapshotToken)
	status := "a:c:b:srv-source:srv." + c.SnapshotToken + "::sri-I-s---:100.00"
	for _, row := range []string{"", strings.Replace(status, ":b:", ":other:", 1), strings.Replace(status, "::", "-other::", 1), strings.Replace(status, "sri", "Vri", 1)} {
		t.Setenv("STATUS", row)
		if err := claims.removeSnapshot(t.Context(), &c, registry, false); err == nil || c.SnapshotToken == "" {
			t.Fatalf("accepted wrong snapshot: %q", row)
		}
	}
	t.Setenv("STATUS", status)
	claims["raw"] = blockClaim{Identity: "dm/uuid:LVM-ac"}
	if err := claims.removeSnapshot(t.Context(), &c, registry, false); err == nil {
		t.Fatal("removed another claim")
	}
	delete(claims, "raw")
	if _, err := os.Stat(log); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("unexpected lvremove")
	}
	t.Setenv("FAIL", "1")
	if err := claims.removeSnapshot(t.Context(), &c, registry, false); err == nil || c.SnapshotToken == "" {
		t.Fatal("lost recovery intent on failed remove")
	}
	want := "-y vg/srv-" + c.SnapshotToken + "\n"
	t.Setenv("FAIL", "0")
	if err := claims.removeSnapshot(t.Context(), &c, registry, true); err == nil || c.SnapshotToken != "" {
		t.Fatal("expected invalid snapshot to be rejected but removed")
	}
	if data, err := os.ReadFile(log); err != nil || string(data) != want+want {
		t.Fatalf("lvremove: %q %v", data, err)
	}

	for _, target := range []string{"vg", "vg/pool"} {
		t.Run("startup/"+target, func(t *testing.T) {
			old := c
			old.Target = target
			old.SnapshotToken = uuid.NewString()
			t.Setenv("TOKEN", old.SnapshotToken)
			attr := ":sri-I-s---:100.00"
			if target == "vg/pool" {
				attr = "pool:Vri---tz-k::p:7:4096"
			}
			t.Setenv("STATUS", "a:c:b:srv-source:srv."+old.SnapshotToken+":"+attr)
			claims := blockClaims{"source": old, "other": {Name: "other"}}
			if err := atomicColdJSON(registry, claims, 0600); err != nil {
				t.Fatal(err)
			}
			stale := old
			stale.SnapshotToken = uuid.NewString()
			if err := claims.recoverSnapshot(t.Context(), "source", stale, registry); err != nil || claims["source"] != old {
				t.Fatalf("changed newer intent: %v", err)
			}
			t.Setenv("FAIL", "1")
			if err := claims.recoverSnapshot(t.Context(), "source", old, registry); err == nil || claims["source"] != old {
				t.Fatal("lost intent on failed startup cleanup")
			}
			t.Setenv("FAIL", "0")
			if err := claims.recoverSnapshot(t.Context(), "source", old, registry); err != nil {
				t.Fatal(err)
			}
			var disk blockClaims
			data, err := os.ReadFile(registry)
			old.SnapshotToken = ""
			if err != nil || json.Unmarshal(data, &disk) != nil || disk["source"] != old || disk["other"] != claims["other"] {
				t.Fatalf("unexpected registry after startup: %s %v", data, err)
			}
		})
	}
}
