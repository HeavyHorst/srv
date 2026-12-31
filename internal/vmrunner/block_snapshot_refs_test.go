package vmrunner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"
)

func TestBackupRoleRejectsAliases(t *testing.T) {
	parent := backupRef{Token: "old", Generation: "a", Identity: "parent"}
	for _, bad := range []backupRef{
		{Token: "old", Generation: "b", Identity: "other"},
		{Token: "new", Generation: "a", Identity: "other"},
		{Token: "active", Generation: "b", Identity: "other"},
		{Token: "new", Generation: "b"},
		{Generation: "b", Identity: "other"},
	} {
		c := blockClaim{ConfirmedBackup: parent, PendingBackup: bad, SnapshotToken: "active"}
		if c.backupRole("", bad) != backupAmbiguous {
			t.Fatalf("unsafe candidate %+v", bad)
		}
		if next, err := c.promoteBackup("", bad.Generation); err == nil || next != c {
			t.Fatal("promoted ambiguous snapshot", bad)
		}
	}
}

func FuzzBackupPromotion(f *testing.F) {
	f.Add([]byte{0, 1, 0, 3, 1, 3, 255, 0, 255})
	f.Fuzz(func(t *testing.T, events []byte) {
		var c blockClaim
		var parent, pending string
		for i, event := range events[:min(64, len(events))] {
			switch event {
			case 0: // New stream, abandoning any unconfirmed candidate.
				pending = fmt.Sprint(i + 1)
				c.PendingBackup = backupRef{Token: pending, Identity: pending, Generation: pending}
			case 255: // Startup recovery drops the second slot only.
				pending, c.PendingBackup = "", backupRef{}
			default:
				generation := fmt.Sprint(int(event))
				next, err := c.promoteBackup("", generation)
				if (err == nil) != (generation == pending || generation == parent) {
					t.Fatalf("ack %s: parent=%s pending=%s: %v", generation, parent, pending, err)
				}
				if generation == pending {
					if parent != "" && next.backupRole("", next.PendingBackup) != backupRetired {
						t.Fatal("lost retirement")
					}
					parent, pending = pending, ""
				} else if next != c {
					t.Fatal("replayed or stale acknowledgement changed claim")
				}
				c = next
			}
			if c.ConfirmedBackup.Token != parent || c.PendingBackup.Generation != pending {
				t.Fatal("wrong parent or pending generation")
			}
		}
	})
}

func TestBackupPoolWatcher(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	for tool, script := range map[string]string{
		"lvs": `echo "$*" >> "$LOG"
echo "a:p:m:pool:twi-aotz--:$USAGE:65536:536870912:4194304"`,
		"lvm": `echo vg:0`, // No LV left; the watcher must still clear the slot durably.
	} {
		if err := os.WriteFile(dir+"/"+tool, []byte("#!/bin/sh\n"+script+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	s := &Server{log: slog.Default(), config: ServerConfig{JailerBaseDir: t.TempDir()}}
	const healthy = "89.99:89.99"
	const full = "90.00:1"
	for _, tc := range []struct {
		name, first, second        string
		loads, probes              int
		keepConfirmed, keepPending bool
	}{
		{"healthy", healthy, "", 1, 1, true, true},
		{"data", full, full, 2, 2, false, false},
		{"metadata", "1:90", "1:90", 2, 2, false, false},
		{"recovered", full, healthy, 2, 2, true, true},
		{"replaced", full, full, 2, 1, true, true},
		{"wrong-pool", full, full, 2, 2, true, true},
		{"disabled", healthy, healthy, 2, 2, false, false},
		{"enabled-again", healthy, healthy, 2, 2, true, true},
		{"expired", healthy, healthy, 2, 2, true, false},
		{"expired-invalid", healthy, "1:NaN", 2, 2, true, true},
		{"invalid", "101:90", "", 1, 1, true, true},
		{"missing", "90:", "", 1, 1, true, true},
		{"locked", full, full, 1, 1, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("LOG", dir+"/probes")
			c := blockClaim{Name: "vm", ID: "data", Target: "vg/pool", Identity: "origin",
				Block:           BlockVolume{Storage: "thin", Token: "source", SizeBytes: 4096},
				ConfirmedBackup: backupRef{Token: uuid.NewString(), Identity: "parent", PoolUUID: "LVM-ap", Generation: uuid.NewString()},
				PendingBackup:   backupRef{Token: uuid.NewString(), Identity: "new", PoolUUID: "LVM-ap", Generation: uuid.NewString()}}
			if tc.name == "wrong-pool" {
				c.ConfirmedBackup.PoolUUID = "LVM-another"
			}
			claims := blockClaims{"source": c}
			if tc.name == "healthy" {
				for i := range 100 {
					other := c
					other.Name = fmt.Sprintf("other%d", i)
					other.Block.Token = uuid.NewString()
					other.ConfirmedBackup.Token = uuid.NewString()
					other.PendingBackup = backupRef{}
					claims[other.Block.Token] = other
				}
			}
			loads := 0
			r := blockRegistry{dir, func(bool) (blockPolicy, blockClaims, error) {
				loads++
				p := blockPolicy{Pools: map[string]string{"thin": c.Target}}
				if tc.name == "disabled" || tc.name == "enabled-again" && loads == 1 {
					p.Options = map[string]poolOptions{"thin": {Incremental: new(false)}}
				}
				if loads == 1 {
					t.Setenv("USAGE", tc.first)
					return p, maps.Clone(claims), nil
				}
				t.Setenv("USAGE", tc.second)
				if tc.name == "replaced" {
					other := c
					other.Identity = "replacement"
					claims["source"] = other
				}
				return p, claims, nil
			}}
			seen := map[string]time.Time{}
			if strings.HasPrefix(tc.name, "expired") {
				seen[c.PendingBackup.Token] = time.Now().Add(-pendingBackupGrace)
			}
			if tc.name == "locked" {
				unlock, err := s.lockName(c.Name)
				if err != nil {
					t.Fatal(err)
				}
				defer unlock()
			}
			next := s.checkBackupPools(t.Context(), r, seen)
			if next[c.PendingBackup.Token].IsZero() != (tc.name == "locked") {
				t.Fatalf("unexpected grace clock: %v", next)
			}
			log, err := os.ReadFile(dir + "/probes")
			if err != nil || loads != tc.loads || bytes.Count(log, []byte("\n")) != tc.probes {
				t.Fatalf("registry loads=%d probes=%s error=%v", loads, log, err)
			}
			got := claims["source"]
			if (got.ConfirmedBackup == c.ConfirmedBackup) != tc.keepConfirmed || (got.PendingBackup == c.PendingBackup) != tc.keepPending {
				t.Fatalf("unexpected refs: %+v", got)
			}
		})
	}
}

func TestBackupPoolWatcherAmbiguousHold(t *testing.T) {
	dir := t.TempDir()
	ref := backupRef{Token: uuid.NewString(), Generation: uuid.NewString(), Identity: "dm/uuid:LVM-ac", PoolUUID: "LVM-ap"}
	c := blockClaim{Name: "vm", ID: "data", Target: "vg/pool", Identity: "dm/uuid:LVM-ab", ConfirmedBackup: ref,
		Block: BlockVolume{Storage: "thin", Token: "source", SizeBytes: 4096}}
	claims := blockClaims{"source": c}
	r := blockRegistry{dir, func(bool) (blockPolicy, blockClaims, error) {
		return blockPolicy{Pools: map[string]string{"thin": c.Target}}, claims, nil
	}}
	// An interrupted reserve left no numeric proof for the kernel's held root.
	path := (thinPool{uuid: ref.PoolUUID}).reservationPath(dir)
	const marker = `{"Pool":"LVM-ap","Metadata":"LVM-am","Mapper":"vg-pool","Root":"-"}`
	if err := os.WriteFile(path, []byte(marker), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	t.Setenv("TOKEN", ref.Token)
	t.Setenv("LOG", dir+"/actions")
	for tool, script := range map[string]string{
		"dmsetup": `case "$*" in
info*tpool) echo LVM-ap-tpool;;
info*tmeta) echo LVM-am;;
status*) echo status >> "$LOG"; echo "0 1024 thin-pool 5 1/10 9/10 42 rw";;
*) echo "$*" >> "$LOG"; exit 1;; esac`,
		"lvm": `echo vg:1`,
		"lvs": `case "$*" in
*metadata_lv_uuid*) echo "a:p:m:pool:twi-aotz--:90:1:65536:536870912:4194304";;
*vg_name,lv_name*) echo "vg:srv-$TOKEN:a:c";;
*origin_uuid*) echo "a:c:b:srv-source:srv.$TOKEN:pool:Vri---tz-k::p:2:4096";;
*lv_kernel_major*) echo "-1:-1:srv.$TOKEN";;
*) exit 1;; esac`,
		"lvremove": `echo "$*" >> "$LOG"`,
	} {
		if err := os.WriteFile(dir+"/"+tool, []byte("#!/bin/sh\n"+script+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	s := &Server{log: slog.Default(), config: ServerConfig{JailerBaseDir: t.TempDir()}}
	s.checkBackupPools(t.Context(), r, nil)
	if got, err := os.ReadFile(path); err != nil || string(got) != marker {
		t.Fatalf("changed ambiguous reservation: %q, %v", got, err)
	}
	if got, err := os.ReadFile(dir + "/actions"); err != nil || string(got) != "status\n-y vg/srv-"+ref.Token+"\n" {
		t.Fatalf("expected only status and idle snapshot removal: %q, %v", got, err)
	}
	c.ConfirmedBackup = backupRef{}
	if claims["source"] != c {
		t.Fatal("failed to retire idle reference")
	}
}

// Run alongside TestBlockJailIntegration, before the first runner in life-volumes.
func TestBackupPoolPressureIntegration(t *testing.T) {
	cmdline, err := os.ReadFile("/proc/cmdline")
	if err != nil || !strings.Contains(string(cmdline), "srv.mode=life-volumes") {
		t.Skip("requires disposable volume host")
	}
	if serial, err := os.ReadFile("/sys/block/vdc/serial"); err != nil || strings.TrimSpace(string(serial)) != "srv-test-pv" {
		t.Fatal("missing disposable PV")
	}
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	// Use a separate pool, registry and policy, never the later fixture's vg/pool.
	must(os.Mkdir(blockDir, 0700))
	defer func() { must(os.RemoveAll(blockDir)) }()
	config, err := os.OpenFile(blockConfig, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	must(err)
	defer func() { must(os.Remove(blockConfig)) }()
	_, err = config.WriteString(`{"pools":{"thin":"vg/pressure"}}`)
	must(err)
	must(config.Close())
	_, err = blockCommand(ctx, "lvcreate", "-y", "--type", "thin-pool", "-L", "64M", "-c", "64K", "-n", "pressure", "vg")
	must(err)
	defer func() {
		_, err := blockCommand(ctx, "lvremove", "-y", "vg/pressure")
		must(err)
	}()
	s := &Server{log: slog.Default(), config: ServerConfig{JailerBaseDir: t.TempDir()}}
	h := httptest.NewServer(http.HandlerFunc(s.handleBackupBlocks))
	defer h.Close()
	client := Client{baseURL: h.URL, httpClient: h.Client()}
	q := BlockRequest{Name: "pressure", ID: "data", Action: "create", OperationID: uuid.NewString(), Storage: "thin", FS: "unknown", Image: true, SizeBytes: 56 << 20}
	var b BlockVolume
	must(withBlockRegistry(ctx, unix.LOCK_EX, true, func(ctx context.Context, p blockPolicy, claims blockClaims) error {
		var err error
		b, _, err = claims.apply(ctx, p, q, backupRegistry)
		return err
	}))
	readClaim := func() blockClaim {
		_, claims, err := readBlockState()
		must(err)
		if claims[b.Token].Block != b {
			t.Fatal("lost origin")
		}
		return claims[b.Token]
	}
	origin := readClaim()
	write := func(c blockClaim, value byte, mib int) {
		f, err := c.open(ctx, true)
		must(err)
		defer f.Close()
		buf := bytes.Repeat([]byte{value}, 1<<20)
		for range mib {
			_, err := f.Write(buf)
			must(err)
		}
		must(f.Sync())
	}
	write(origin, 1, 1)
	image, err := os.CreateTemp("/disk", "backup-*")
	must(err)
	defer os.Remove(image.Name())
	requests := []BlockRequest{{ID: q.ID, Block: b}}
	gen := uuid.NewString()
	must(client.BackupBlocks(ctx, q.Name, gen, requests, nil, func(_ string, _, length int64, data io.Reader) error {
		_, err := io.CopyN(image, data, length)
		return err
	}))
	must(image.Sync())
	must(image.Close())
	must(client.ConfirmBackup(ctx, q.Name, gen, requests))
	ref := readClaim().ConfirmedBackup
	if ref.Generation != gen {
		t.Fatal("missing confirmed backup")
	}
	// The initial cut must fit below 90%. After confirmation another
	// writer takes 4 MiB: 60 MiB live + 1 MiB unique to the snapshot.
	other := q
	other.ID, other.OperationID, other.SizeBytes = "other", uuid.NewString(), 4<<20
	extra, _, err := blockLocked(ctx, other)
	must(err)
	_, claims, err := readBlockState()
	must(err)
	defer func() { must(claims[extra.Token].removeLV(ctx)) }()
	write(claims[extra.Token], 3, 4)
	write(origin, 2, 56)
	usage, err := blockCommand(ctx, "lvs", "--noheadings", "-o", "data_percent", origin.Target)
	must(err)
	var percent float64
	_, err = fmt.Sscan(usage, &percent)
	must(err)
	if !(percent >= 90 && percent < 98) {
		t.Fatalf("unexpected thin data usage %s", usage)
	}
	// Wait for the production watcher's immediate first pass and stop it
	// before pin can itself retire references on the next backup request.
	func() {
		watch, cancel := context.WithTimeout(ctx, 10*time.Second)
		done := make(chan struct{})
		go func() {
			defer close(done)
			s.watchBackupPools(watch)
		}()
		defer func() { cancel(); <-done }()
		for readClaim() != origin {
			select {
			case <-done:
				t.Fatal("watcher did not retire confirmed backup")
			case <-time.After(20 * time.Millisecond):
			}
		}
	}()
	// Even without the old snapshot the live LVs still occupy 60/64 MiB.
	next := uuid.NewString()
	err = client.BackupBlocks(ctx, q.Name, next, requests, nil, func(string, int64, int64, io.Reader) error {
		return errors.New("unexpected stream under pool pressure")
	})
	if !errors.Is(err, ErrBlockRejected) || !strings.Contains(err.Error(), "thin pool data or metadata pressure") {
		t.Fatalf("expected explicit pressure rejection, got %v", err)
	}
	if err := client.ConfirmBackup(ctx, q.Name, next, requests); !errors.Is(err, ErrBlockRejected) || readClaim() != origin {
		t.Fatalf("rejected generation left a reference or could be confirmed: %v", err)
	}
	origin.SnapshotToken = ref.Token
	present, err := origin.snapshotLV().lvPresent(ctx, nil)
	must(err)
	if present {
		t.Fatal("retired snapshot LV still present")
	}
	f, err := os.Open(image.Name())
	must(err)
	defer f.Close()
	got, want := sha256.New(), sha256.New()
	n, err := io.Copy(got, f)
	must(err)
	want.Write(bytes.Repeat([]byte{1}, 1<<20))
	zeros := make([]byte, 1<<20)
	for range 55 {
		want.Write(zeros)
	}
	if n != b.SizeBytes || !bytes.Equal(got.Sum(nil), want.Sum(nil)) {
		t.Fatal("previous backup changed after pressure cleanup")
	}
	// Remove the origin explicitly before its pool.
	must(readClaim().removeLV(ctx))
}
