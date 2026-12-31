package vmrunner

import (
	"encoding/binary"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
)

const deltaExample = `<superblock uuid="" time="0" transaction="2" data_block_size="128" nr_data_blocks="100">
  <diff left="1" right="2">
    <left_only begin="0" length="1"/>
    <same begin="1" length="1"/>
    <different begin="2" length="1"/>
    <right_only begin="4" length="1"/>
  </diff>
</superblock>`

func TestBackupThinDelta(t *testing.T) {
	const chunk = 65536
	parse := func(report string) ([]backupRange, bool) {
		return parseThinDelta(strings.NewReader(report), chunk, 4*chunk+512, 1, 2)
	}
	got, ok := parse(deltaExample)
	if !ok || !slices.Equal(got, []backupRange{{0, -chunk}, {2 * chunk, chunk}, {4 * chunk, 512}}) {
		t.Fatalf("unexpected ranges %v", got)
	}
	for _, bad := range [][2]string{{"128", "64"}, {`left="1"`, `left="2"`}, {"</diff>", ""}, {"</superblock>", ""}, {"different", "unknown"}, {`begin="4"`, `begin="2"`}, {`begin="4"`, `begin="5"`}, {`length="1"`, `length="0"`}, {`length="1"`, `length="9999999999999999999999"`}, {"</superblock>", "</superblock>\nextra"}} {
		if _, ok := parse(strings.Replace(deltaExample, bad[0], bad[1], 1)); ok {
			t.Errorf("accepted %v", bad)
		}
	}
}

func TestBackupReservation(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("LOG", dir+"/log")
	t.Setenv("REPORT", deltaExample)
	for tool, script := range map[string]string{
		"dmsetup": `case "$*" in
info*tpool) echo pool-tpool;;
info*tmeta) echo meta;;
status*) root=-; if [ -f "$LOG.root" ]; then read root < "$LOG.root"; fi
echo "0 1024 thin-pool 5 1/10 1/10 $root rw";;
*) echo "$4" >> "$LOG"; if [ "$4" = "$FAIL" ]; then exit 1; fi
if [ "$4" = reserve_metadata_snap ]; then echo 42; else echo -; fi > "$LOG.root";; esac`,
		"thin_delta": `echo "$*" >> "$LOG"; echo "$REPORT"
if [ "$FAIL" = delta ]; then exit 1; fi
if [ "$FAIL" = killed ]; then kill -9 "$$"; fi`,
	} {
		if err := os.WriteFile(filepath.Join(dir, tool), []byte("#!/bin/sh\n"+script+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	p := thinPool{uuid: "pool", metadataUUID: "meta", mapper: "vg-pool", chunk: 65536}
	for _, fail := range []string{"", "reserve_metadata_snap", "delta", "killed", "release_metadata_snap"} {
		t.Setenv("FAIL", fail)
		_, ok, err := p.delta(t.Context(), dir, backupRef{ThinID: 1}, backupRef{ThinID: 2, Size: 5 * 65536}, &backupProbe{})
		if ok != (fail == "") || (err != nil) != (fail == "release_metadata_snap") {
			t.Fatalf("%s ok=%v err=%v", fail, ok, err)
		}
		got, err := os.ReadFile(dir + "/log")
		want := "reserve_metadata_snap\n"
		if fail != "reserve_metadata_snap" {
			want += "--metadata-snap --thin1 1 --thin2 2 /dev/mapper/vg-pool_tmeta\nrelease_metadata_snap\n"
		}
		if err != nil || string(got) != want {
			t.Fatalf("%s got %q err=%v", fail, got, err)
		}
		if err := os.Remove(dir + "/log"); err != nil {
			t.Fatal(err)
		}
	}
	// A held root alone (including an uncertain release) is not ownership.
	t.Setenv("FAIL", "")
	if _, ok, err := p.delta(t.Context(), dir, backupRef{}, backupRef{}, &backupProbe{}); err == nil || ok {
		t.Fatalf("uncertain release went unreported: ok=%v err=%v", ok, err)
	}
	if _, ok, err := p.delta(t.Context(), t.TempDir(), backupRef{}, backupRef{}, &backupProbe{}); err != nil || ok {
		t.Fatalf("foreign reservation: ok=%v err=%v", ok, err)
	}
	path := p.reservationPath(dir)
	for _, owned := range []metadataReservation{
		{"other", "meta", "vg-pool", "42"},
		{"pool", "other", "vg-pool", "42"},
		{"pool", "meta", "other", "42"},
		{"pool", "meta", "vg-pool", "43"},
	} {
		if err := atomicColdJSON(path, owned, 0600); err != nil {
			t.Fatal(err)
		}
		if err := p.recoverReservation(t.Context(), dir); err == nil {
			t.Fatalf("accepted ambiguous ownership %+v", owned)
		}
	}
	if _, err := os.Stat(dir + "/log"); !os.IsNotExist(err) {
		t.Fatalf("unexpected message for ambiguous reservation: %v", err)
	}
	// Replay the state left by a dead runner, then repeat with no held root.
	for range 2 {
		if err := atomicColdJSON(path, metadataReservation{"pool", "meta", "vg-pool", "42"}, 0600); err != nil {
			t.Fatal(err)
		}
		if err := p.recoverReservation(t.Context(), dir); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("reservation marker survived recovery: %v", err)
		}
	}
	if got, err := os.ReadFile(dir + "/log"); err != nil || string(got) != "release_metadata_snap\n" {
		t.Fatalf("recovery messages %q err=%v", got, err)
	}
}

func TestBackupBlocksClient(t *testing.T) {
	root := RootClaimID("instance")
	requests := []BlockRequest{{ID: root, Block: BlockVolume{SizeBytes: 4}}, {ID: "data", Block: BlockVolume{SizeBytes: 4}}}
	gen, parent := uuid.NewString(), uuid.NewString()
	for _, mode := range []string{"ok", "underread", "missing-parent", "overlap", "overflow", "truncated", "wrong-commit"} {
		t.Run(mode, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var b backupRequest
				if json.NewDecoder(r.Body).Decode(&b) != nil || b.Generation != gen || b.Name != "vm" || !b.valid() {
					t.Error("bad request")
					return
				}
				if r.URL.Path == confirmBackupEndpoint {
					io.WriteString(w, gen)
					return
				}
				frame := func(off, n int64) { binary.Write(w, binary.BigEndian, backupRange{off, n}) }
				frame(1, -1)
				if mode == "overlap" {
					frame(1, -1)
				}
				if mode == "overflow" {
					frame(3, -2)
				}
				frame(3, 1)
				io.WriteString(w, "X")
				frame(4, 0)
				frame(0, 4)
				io.WriteString(w, "full")
				frame(4, 0)
				if mode == "truncated" {
					return
				}
				if mode == "wrong-commit" {
					io.WriteString(w, parent)
					return
				}
				io.WriteString(w, gen)
			}))
			defer srv.Close()
			c := Client{baseURL: srv.URL, httpClient: srv.Client()}
			parents := map[string]string{root: parent, "data": parent}
			if mode == "missing-parent" {
				delete(parents, root)
			}
			images := map[string][]byte{root: []byte("abcd"), "data": []byte("base")}
			err := c.BackupBlocks(t.Context(), "vm", gen, requests, parents, func(id string, off, n int64, data io.Reader) error {
				dst := images[id][off : off+n]
				if data == nil {
					clear(dst)
					return nil
				}
				if mode == "underread" {
					return nil
				}
				_, err := io.ReadFull(data, dst)
				return err
			})
			if (err == nil) != (mode == "ok") {
				t.Fatalf("unexpected result: %v", err)
			}
			if err == nil {
				if string(images[root]) != "a\x00cX" || string(images["data"]) != "full" {
					t.Fatal(images)
				}
				if err := c.ConfirmBackup(t.Context(), "vm", gen, requests); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestBackupConfirm(t *testing.T) {
	dir := t.TempDir()
	registry := dir + "/claims.json"
	t.Setenv("PATH", dir)
	p := blockPolicy{Pools: map[string]string{"fast": "vg/pool", "alias": "vg/pool"}}
	if !p.trackBackup("vg/pool") {
		t.Fatal("not enabled by default")
	}
	p.Options = map[string]poolOptions{"alias": {Incremental: new(false)}}
	if p.trackBackup("vg/pool") {
		t.Fatal("ignored alias")
	}
	p.Options = nil
	ref := backupRef{uuid.NewString(), uuid.NewString(), "dm/uuid:LVM-ac", "LVM-ap", 4096, 2}
	old := backupRef{uuid.NewString(), uuid.NewString(), "dm/uuid:LVM-ad", "LVM-ap", 4096, 1}
	t.Setenv("TOKEN", ref.Token)
	for name, script := range map[string]string{
		"lvs": `case "$*" in
*metadata_lv_uuid*) echo "a:p:m:pool:twi-aotz--:1:$USAGE:65536:536870912:4194304";;
*origin_uuid*pool_lv_uuid,thin_id,lv_size*) echo "a:c:b:srv-source:srv.$TOKEN:pool:Vri---tz-k::p:$ID:4096";;
*) exit 1;; esac`,
		"lvm": `exit 1`,
	} {
		if err := os.WriteFile(dir+"/"+name, []byte("#!/bin/sh\n"+script+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	c := blockClaim{Name: "vm", ID: "data", Block: BlockVolume{Token: "source", Storage: "fast", SizeBytes: 4096}, Target: "vg/pool", Identity: "dm/uuid:LVM-ab", ConfirmedBackup: old, PendingBackup: ref}
	claims := blockClaims{"source": c}
	b := backupRequest{snapshotBlocksRequest: snapshotBlocksRequest{Name: c.Name, Requests: []BlockRequest{{Name: c.Name, ID: c.ID, Action: "snapshot", Block: c.Block}}}}
	for _, test := range []struct{ generation, id, usage string }{{uuid.NewString(), "2", "1"}, {ref.Generation, "3", "1"}, {ref.Generation, "2", "90"}, {ref.Generation, "2", "NaN"}} {
		b.Generation = test.generation
		t.Setenv("ID", test.id)
		t.Setenv("USAGE", test.usage)
		if err := b.confirm(t.Context(), p, claims, registry); err == nil || claims["source"] != c {
			t.Fatalf("accepted stale or unsafe confirmation: %+v", test)
		}
	}
	t.Setenv("USAGE", "1")
	// A stale second disk must leave the entire group untouched.
	other := c
	other.ID, other.Block.Token, other.Identity = "logs", "other", "dm/uuid:LVM-ae"
	other.ConfirmedBackup = backupRef{}
	other.PendingBackup = backupRef{uuid.NewString(), uuid.NewString(), "dm/uuid:LVM-af", "LVM-ap", 4096, 3}
	claims[other.Block.Token] = other
	if err := atomicColdJSON(registry, claims, 0600); err != nil {
		t.Fatal(err)
	}
	group := b
	group.Requests = append(group.Requests, BlockRequest{Name: other.Name, ID: other.ID, Action: "snapshot", Block: other.Block})
	if err := group.confirm(t.Context(), p, claims, registry); err == nil || !strings.Contains(err.Error(), "no matching pending backup") {
		t.Fatal("expected rejection of second disk", err)
	}
	var persisted blockClaims
	before, err := os.ReadFile(registry)
	if err != nil || json.Unmarshal(before, &persisted) != nil || !maps.Equal(persisted, claims) || claims["source"] != c || claims["other"] != other {
		t.Fatal("partial group promotion", err)
	}
	// Simulate failed retirement after durable publication of the new ref.
	if err := b.confirm(t.Context(), p, claims, registry); err == nil {
		t.Fatal("expected retirement error")
	}
	data, err := os.ReadFile(registry)
	if err != nil || json.Unmarshal(data, &claims) != nil {
		t.Fatalf("missing commit: %v", err)
	}
	got := claims["source"]
	if got.ConfirmedBackup != ref || got.PendingBackup.Token != old.Token || got.PendingBackup.Generation != "" {
		t.Fatalf("lost retirement: %+v", got)
	}
	b.Generation = old.Generation
	if err := b.confirm(t.Context(), p, claims, registry); err == nil {
		t.Fatal("delayed confirmation rolled back parent")
	}
}
