package vmrunner

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"srv/internal/diskhash"
	"srv/internal/transfer"
)

type offsiteTransport func(*http.Request) (*http.Response, error)

func (f offsiteTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestOffsiteProducerTimeout(t *testing.T) {
	for _, stall := range []string{"headers", "mode", "frame", "payload", "commit", "cancel", "slow-upload"} {
		t.Run(stall, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				generation := uuid.NewString()
				var rpc context.Context
				transport := offsiteTransport(func(r *http.Request) (*http.Response, error) {
					r.Body.Close()
					rpc = r.Context()
					if stall == "headers" {
						<-rpc.Done()
						return nil, rpc.Err()
					}
					body, w := io.Pipe()
					context.AfterFunc(rpc, func() { w.CloseWithError(rpc.Err()) })
					go func() {
						if stall == "mode" || stall == "cancel" {
							return
						}
						w.Write([]byte{0})
						if stall == "frame" {
							return
						}
						binary.Write(w, binary.BigEndian, backupRange{0, 2})
						w.Write([]byte{1})
						if stall == "payload" {
							return
						}
						w.Write([]byte{2})
						binary.Write(w, binary.BigEndian, backupRange{2, 0})
						if stall != "commit" {
							io.WriteString(w, generation)
							w.Close()
						}
					}()
					return &http.Response{StatusCode: http.StatusOK, Body: body}, nil
				})
				c := Client{baseURL: "http://runner", httpClient: &http.Client{Transport: transport}}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				want, duration := context.DeadlineExceeded, 10*time.Minute
				if stall == "cancel" {
					want, duration = context.Canceled, time.Minute
					time.AfterFunc(duration, cancel)
				}
				if stall == "slow-upload" {
					want, duration = nil, 22*time.Minute
					ctx = transfer.WithGrant(ctx, func(context.Context, transfer.Request) error {
						time.Sleep(11 * time.Minute)
						return nil
					}, "upload")
				}
				start := time.Now()
				requests := []BlockRequest{{ID: "data", Block: BlockVolume{SizeBytes: 2}}}
				err := c.OffsiteBlocks(ctx, "vm", uuid.NewString(), generation, requests, nil, func() error { return nil }, func(string, int64, bool) error { return nil }, func(_ string, _, _ int64, data io.Reader) error {
					_, err := io.Copy(transfer.Writer(ctx, io.Discard, transfer.Send, ""), data)
					return err
				})
				if !errors.Is(err, want) || time.Since(start) != duration || rpc.Err() == nil {
					t.Fatalf("after %s: %v, want %s: %v; RPC: %v", time.Since(start), err, duration, want, rpc.Err())
				}
			})
		})
	}
}

func TestOffsiteLowReadBudgetFlush(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		recorder := httptest.NewRecorder()
		w := &offsiteWriter{recorder, time.Now()}
		ctx := transfer.WithGrant(t.Context(), func(context.Context, transfer.Request) error {
			time.Sleep(time.Minute)
			return nil
		}, "read")
		r := transfer.Reader(ctx, bytes.NewReader([]byte{1}), transfer.Read, "thin")
		if _, err := io.Copy(w, r); err != nil || !recorder.Flushed {
			t.Fatal("throttled progress was not flushed", err)
		}
	})
}

func TestOffsiteBlocks(t *testing.T) {
	const block = diskhash.BlockSize
	const size = 3*block + 512
	file, err := os.CreateTemp(t.TempDir(), "snapshot")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if err := file.Truncate(size); err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteAt([]byte("live"), 0); err != nil {
		t.Fatal(err)
	}
	scope, generation, parent := uuid.NewString(), uuid.NewString(), uuid.NewString()
	requests := []BlockRequest{{ID: "data", Block: BlockVolume{SizeBytes: size}}, {ID: "same", Block: BlockVolume{SizeBytes: size}}, {ID: "fallback", Block: BlockVolume{SizeBytes: 4}}}
	parents := map[string]string{"data": parent, "same": parent, "fallback": parent}
	thawed := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b backupRequest
		if json.NewDecoder(r.Body).Decode(&b) != nil || b.Name != "vm" || b.Scope != scope || b.Generation != generation {
			t.Error("bad offsite request")
			return
		}
		switch r.URL.Path {
		case offsiteBlocksEndpoint:
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			select {
			case <-thawed:
			case <-r.Context().Done():
				return
			}
			for _, q := range b.Requests {
				d := backupDisk{request: q, scope: scope, file: file, delta: q.ID != "fallback"}
				switch q.ID {
				case "data":
					// Overlap after rounding, adjacent block, gap and partial tail.
					d.ranges = []backupRange{{512, -512}, {2048, 512}, {block, 512}, {3 * block, -512}}
				case "fallback":
					d.ranges = []backupRange{{0, 4}}
				}
				if err := d.writeRanges(r.Context(), w); err != nil {
					t.Error(err)
					return
				}
				binary.Write(w, binary.BigEndian, backupRange{q.Block.SizeBytes, 0})
			}
		case confirmOffsiteEndpoint, releaseOffsiteEndpoint:
		default:
			t.Error("unexpected endpoint", r.URL.Path)
		}
		io.WriteString(w, generation)
	}))
	defer srv.Close()
	c := Client{baseURL: srv.URL, httpClient: srv.Client()}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var events []string
	err = c.OffsiteBlocks(ctx, "vm", scope, generation, requests, parents, func() error {
		close(thawed)
		return nil
	}, func(id string, size int64, delta bool) error {
		events = append(events, fmt.Sprintf("%s:%d:%t", id, size, delta))
		return nil
	}, func(id string, off, n int64, data io.Reader) error {
		events = append(events, fmt.Sprintf("%s:%d+%d", id, off, n))
		got, err := io.ReadAll(data)
		want := make([]byte, n)
		if off == 0 {
			copy(want, "live")
		}
		if err != nil || !bytes.Equal(got, want) {
			t.Fatal("expected actual snapshot bytes", err)
		}
		return nil
	})
	want := []string{"data:12583424:true", "data:0+8388608", "data:12582912+512", "same:12583424:true", "fallback:4:false", "fallback:0+4"}
	if err != nil || !slices.Equal(events, want) {
		t.Fatalf("events %v: %v", events, err)
	}
	for _, published := range []bool{true, false} {
		if err := c.FinishOffsiteBlocks(ctx, "vm", scope, generation, requests, published); err != nil {
			t.Fatal(err)
		}
		for _, bad := range []string{"", "not-uuid", uuid.Nil.String()} {
			if c.FinishOffsiteBlocks(ctx, "vm", bad, generation, requests, published) == nil {
				t.Fatal("accepted invalid scope", bad)
			}
		}
	}
}

func TestOffsiteBlockPublication(t *testing.T) {
	scope, generation := uuid.NewString(), uuid.NewString()
	requests := []BlockRequest{{ID: "data", Block: BlockVolume{SizeBytes: 512}}}
	for _, tc := range []struct {
		published bool
		echo      string
		want      []string
	}{
		{false, "", []string{releaseOffsiteEndpoint}},
		{true, generation, []string{confirmOffsiteEndpoint}},
		{true, generation + "x", []string{confirmOffsiteEndpoint, releaseOffsiteEndpoint}},
	} {
		var calls []string
		client := Client{baseURL: "http://runner", httpClient: &http.Client{Transport: offsiteTransport(func(r *http.Request) (*http.Response, error) {
			calls = append(calls, r.URL.Path)
			echo := tc.echo
			if r.URL.Path == releaseOffsiteEndpoint {
				var b releaseBackupRequest
				if json.NewDecoder(r.Body).Decode(&b) != nil || b != (releaseBackupRequest{"vm", generation, false, scope}) {
					t.Fatal("release must target only this candidate", b)
				}
				echo = generation
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewBufferString(echo))}, nil
		})}}
		err := client.FinishOffsiteBlocks(t.Context(), "vm", scope, generation, requests, tc.published)
		if !slices.Equal(calls, tc.want) || (err != nil) != (tc.published && tc.echo != generation) {
			t.Fatal(calls, err)
		}
	}
}

func TestOffsiteReleaseAfterConfirmTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		generation := uuid.NewString()
		released := false
		client := Client{baseURL: "http://runner", httpClient: &http.Client{Transport: offsiteTransport(func(r *http.Request) (*http.Response, error) {
			deadline, ok := r.Context().Deadline()
			if !ok || time.Until(deadline) != time.Minute {
				t.Fatal("expected a fresh minute per request", r.URL.Path, deadline)
			}
			if r.URL.Path == confirmOffsiteEndpoint {
				<-r.Context().Done()
				return nil, r.Context().Err()
			}
			released = r.URL.Path == releaseOffsiteEndpoint
			return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewBufferString(generation))}, nil
		})}}
		requests := []BlockRequest{{ID: "data", Block: BlockVolume{SizeBytes: 512}}}
		err := client.FinishOffsiteBlocks(t.Context(), "vm", uuid.NewString(), generation, requests, true)
		if !released || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(released, err)
		}
	})
}

func TestOffsiteRejectsInvalidStream(t *testing.T) {
	scope, generation := uuid.NewString(), uuid.NewString()
	requests := []BlockRequest{{ID: "data", Block: BlockVolume{SizeBytes: 4}}}
	for _, tc := range []struct {
		name   string
		mode   byte
		parent bool
		frame  backupRange
	}{
		{"no-parent", 1, false, backupRange{4, 0}},
		{"unknown-mode", 2, true, backupRange{4, 0}},
		{"incomplete-fallback", 0, true, backupRange{4, 0}},
		{"unaligned", 1, true, backupRange{1, 3}},
		{"zero-run", 1, true, backupRange{0, -4}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Write([]byte{tc.mode})
				binary.Write(w, binary.BigEndian, tc.frame)
				if tc.frame.Length != 0 {
					if tc.frame.Length > 0 {
						w.Write(make([]byte, tc.frame.Length))
					}
					binary.Write(w, binary.BigEndian, backupRange{4, 0})
				}
				io.WriteString(w, generation)
			}))
			defer srv.Close()
			c := Client{baseURL: srv.URL, httpClient: srv.Client()}
			parents := map[string]string{}
			if tc.parent {
				parents["data"] = uuid.NewString()
			}
			err := c.OffsiteBlocks(t.Context(), "vm", scope, generation, requests, parents, func() error { return nil }, func(string, int64, bool) error { return nil }, func(string, int64, int64, io.Reader) error {
				t.Fatal("received malformed range")
				return nil
			})
			if err == nil {
				t.Fatal("accepted malformed stream")
			}
		})
	}
}

func TestOffsiteReferences(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	registry := dir + "/claims.json"
	scope, other, generation := uuid.NewString(), uuid.NewString(), uuid.NewString()
	ref := func(gen string) backupRef {
		return backupRef{gen, uuid.NewString(), "dm/uuid:LVM-ac", "LVM-ap", 4096, 2}
	}
	pending := ref(generation)
	t.Setenv("TOKEN", pending.Token)
	t.Setenv("USAGE", "1")
	for tool, script := range map[string]string{
		"lvm": `echo vg:0`,
		"lvs": `case "$*" in
*metadata_lv_uuid*) echo "a:p:m:pool:twi-aotz--:1:$USAGE:65536:536870912:4194304";;
*origin_uuid*) echo "a:c:b:srv-source:srv.$TOKEN:pool:Vri---tz-k::p:2:4096";;
*) exit 1;; esac`,
	} {
		if err := os.WriteFile(dir+"/"+tool, []byte("#!/bin/sh\n"+script+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	c := blockClaim{Name: "vm", ID: "data", Block: BlockVolume{Token: "source", Storage: "fast", SizeBytes: 4096}, Target: "vg/pool", Identity: "dm/uuid:LVM-ab", ConfirmedBackup: ref(generation)}
	c.MigrationRefs[0] = ref(generation)
	c.setSlots(scope, backupSlots{ref(uuid.NewString()), pending})
	c.setSlots(other, backupSlots{ref(uuid.NewString()), ref(generation)})
	claims := blockClaims{"source": c}
	policy := blockPolicy{Pools: map[string]string{"fast": c.Target}}
	q := BlockRequest{Name: c.Name, ID: c.ID, Block: c.Block, Action: "snapshot"}
	b := backupRequest{snapshotBlocksRequest{c.Name, []BlockRequest{q}}, generation, nil, scope}
	ctx := t.Context()
	// A matching local or migration generation is not an offsite parent.
	d := backupDisk{request: q, parent: generation, scope: scope}
	if err := d.compare(ctx, policy, claims); err != nil || d.delta {
		t.Fatalf("used foreign parent: %v", err)
	}
	for range 2 {
		if err := b.confirm(ctx, policy, claims, registry); err != nil {
			t.Fatal(err)
		}
		if err := claims.releaseBackup(ctx, releaseBackupRequest{c.Name, generation, false, scope}, registry); err != nil {
			t.Fatal(err)
		}
	}
	got := claims["source"]
	if got.slots(scope) != (backupSlots{Confirmed: pending}) || got.slots(other) != c.slots(other) || got.ConfirmedBackup != c.ConfirmedBackup || got.MigrationRefs != c.MigrationRefs || c.slots(scope).Pending != pending {
		t.Fatal("confirmation or release crossed scopes or mutated original claim")
	}
	if err := claims.releaseBackup(ctx, releaseBackupRequest{c.Name, generation, true, scope}, registry); err == nil {
		t.Fatal("allowed offsite invalidation")
	}
	if err := claims.releaseBackup(ctx, releaseBackupRequest{c.Name, generation, false, other}, registry); err != nil {
		t.Fatal(err)
	}
	got = claims["source"]
	if got.slots(other) != (backupSlots{Confirmed: c.slots(other).Confirmed}) || got.slots(scope).Confirmed != pending {
		t.Fatal("failed to release just the pending candidate")
	}
	// Recover across independent registry reads, leaving all parents intact.
	got.setSlots(other, c.slots(other))
	claims["source"] = got
	data, err := json.Marshal(claims)
	var reloaded blockClaims
	if err != nil || json.Unmarshal(data, &reloaded) != nil {
		t.Fatal("registry round trip failed")
	}
	for range 2 {
		if err := claims.recoverSnapshot(ctx, "source", reloaded["source"], registry); err != nil {
			t.Fatal(err)
		}
	}
	got = claims["source"]
	if got.slots(other) != c.slots(other) || got.slots(scope) != (backupSlots{Confirmed: pending}) {
		t.Fatal("runner restart disturbed a pending upload or confirmed parent")
	}
	got.setSlots(scope, backupSlots{pending, ref("")}) // retired, unlike the upload in other
	claims["source"] = got
	s := &Server{log: slog.Default(), config: ServerConfig{JailerBaseDir: t.TempDir()}}
	r := blockRegistry{dir, func(bool) (blockPolicy, blockClaims, error) { return policy, claims, nil }}
	seen := s.checkBackupPools(ctx, r, map[string]time.Time{got.slots(other).Pending.Token: time.Now().Add(-time.Hour)})
	got = claims["source"]
	if len(seen) != 0 || got.slots(other) != c.slots(other) || got.slots(scope) != (backupSlots{Confirmed: pending}) {
		t.Fatal("watchdog should reap only the retired parent during a long upload")
	}
	got.PendingBackup = ref(uuid.NewString())
	got.setSlots(scope, backupSlots{pending, ref(uuid.NewString())})
	claims["source"] = got
	for range 2 {
		if err := r.pruneOffsite(ctx, c.Name, []string{other}); err != nil {
			t.Fatal(err)
		}
	}
	pruned := claims["source"]
	if pruned.slots(scope) != (backupSlots{}) || pruned.slots(other) != (backupSlots{Confirmed: c.slots(other).Confirmed}) || pruned.slots("") != got.slots("") || pruned.MigrationRefs != got.MigrationRefs {
		t.Fatal("prune did not isolate removed stores and orphan candidates")
	}
	claims["source"] = got
	t.Setenv("USAGE", "90")
	s.checkBackupPools(ctx, r, nil)
	if got := claims["source"]; got.Offsite != nil || got.MigrationRefs != c.MigrationRefs {
		t.Fatal("pool pressure did not remove offsite references independently")
	}
}

func TestPruneOffsiteWithoutBlocks(t *testing.T) {
	r := blockRegistry{dir: t.TempDir() + "/missing"}
	if err := r.pruneOffsite(t.Context(), "vm", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(r.dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected absent registry, got %v", err)
	}
}
