package vmrunner

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
)

func TestHAUnboundBackupFence(t *testing.T) {
	s, _, _ := newRunnerShutdownTestServer(t)
	s.config.HA = nil
	c := receiptHTTPClient(t, s.Handler())
	if err := c.CheckHAUnbound(t.Context(), "ordinary"); err != nil {
		t.Fatal(err)
	}
	if err := s.installHAStartFence(t.Context(), haStartFence{"ordinary", uuid.NewString(), uuid.NewString(), uuid.NewString()}); err != nil {
		t.Fatal(err)
	}
	if err := c.CheckHAUnbound(t.Context(), "ordinary"); err == nil {
		t.Fatal("old SQLite state could back up the retained local image")
	}
}

func TestHALiveBackupRecovery(t *testing.T) {
	s, _, _ := newRunnerShutdownTestServer(t)
	d := testDRBD(t, 0)
	d.h.PortMin, d.h.PortMax, d.h.MinorMax = 7789, 7791, 5
	d.h.Data[0].Name = "a"
	s.config.HA, s.config.HAHost = d.h, "a"
	q := haCopyFixture()
	d.set.Sizes, d.set.Topology, d.set.ConfigHash = q.Set.Sizes, d.h.Digest(), strings.Repeat("b", 64)
	q.Set, q.Action, q.OperationID, q.Generation = d.set, "acquire", uuid.NewString(), 3
	dir := filepath.Join(t.TempDir(), q.Set.ResourceID)
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "backup-v1.json")
	b := haBackupIntent{Phase: "reserved", HALiveBackup: HALiveBackup{
		Binding: q, Owner: HALiveOwner{RequestID: uuid.NewString(), BootID: uuid.NewString(), PID: 77, Ticks: 91},
		JobID: uuid.NewString(), SeriesID: uuid.NewString(), StoreID: uuid.NewString(), ManifestID: uuid.NewString(),
		PolicyHash: strings.Repeat("a", 64), Slot: 42,
	}}
	for i, lv := range d.lvs {
		b.addOrigin(i, strings.Repeat("d", 32), lv.UUID)
	}
	raw, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	for from, to := range map[string]string{
		`"Phase":"reserved"`: `"Phase":"creating","Phase":"reserved"`,
		q.OperationID:        "", q.Set.RequestID: "", q.Set.Topology: "", q.Set.ConfigHash: "",
		`"attached":true`: `"attached":false`, `"port":7789`: `"port":0`,
		`"action":"acquire"`: `"action":"release"`,
	} {
		bad := strings.Replace(string(raw), from, to, 1)
		if err := os.WriteFile(path, []byte(bad), 0600); err != nil {
			t.Fatal(err)
		}
		for _, probe := range []bool{true, false, false} {
			if s.recoverBackupIntent(dir, probe) == nil {
				t.Fatal("accepted corrupt receipt", from)
			}
			if got, err := os.ReadFile(path); err != nil || string(got) != bad {
				t.Fatal("changed corrupt receipt", from, err)
			}
		}
	}
	for _, phase := range []string{"creating", "", "reserved"} {
		b.Phase = phase
		if err := atomicColdJSON(path, b, 0600); err != nil {
			t.Fatal(err)
		}
		if err := s.recoverBackupIntent(dir, true); (err == nil) != (phase == "reserved") {
			t.Fatal("wrong probe verdict", phase, err)
		}
		if _, err := os.Stat(path); err != nil {
			t.Fatal("probe changed intent", err)
		}
		for range 2 {
			err := s.recoverBackupIntent(dir, false)
			_, stat := os.Stat(path)
			if phase == "reserved" && (err != nil || !os.IsNotExist(stat)) || phase != "reserved" && (err == nil || stat != nil) {
				t.Fatal(phase, err, stat)
			}
		}
	}
}

func TestHALiveBackupRunnerLoss(t *testing.T) {
	q := haCopyFixture()
	q.Set.ResourceID, q.Generation = uuid.NewString(), 1
	b := HALiveBackup{Binding: q, Owner: HALiveOwner{RequestID: uuid.NewString(), BootID: uuid.NewString(), PID: 77, Ticks: 91},
		JobID: uuid.NewString(), SeriesID: uuid.NewString(), StoreID: uuid.NewString(), ManifestID: uuid.NewString()}
	started := make(chan struct{})
	c := receiptHTTPClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != haLiveBackupEndpoint {
			t.Error("unexpected downgrade", r.URL.Path)
		}
		_, _ = io.WriteString(w, b.ManifestID)
		w.(http.Flusher).Flush()
		select {
		case <-started:
		case <-r.Context().Done():
		}
	}))
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	err := c.LiveBackup(ctx, b, func(lease context.Context) error {
		close(started)
		<-lease.Done()
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "lost HA backup reservation") || ctx.Err() != nil {
		t.Fatal("runner loss did not abort reservation", err)
	}
	synctest.Test(t, func(t *testing.T) {
		transport := offsiteTransport(func(r *http.Request) (*http.Response, error) {
			r.Body.Close()
			reader, writer := io.Pipe()
			go func() {
				defer writer.Close()
				io.WriteString(writer, b.ManifestID)
				<-r.Context().Done()
			}()
			return &http.Response{StatusCode: 200, Body: reader, ContentLength: -1}, nil
		})
		client := Client{httpClient: &http.Client{Transport: transport}}
		start := time.Now()
		err := client.LiveBackup(t.Context(), b, func(lease context.Context) error {
			<-lease.Done()
			return lease.Err()
		})
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != time.Minute {
			t.Fatal("wrong reservation lifetime", time.Since(start), err)
		}
	})
}

func TestHABackupCommit(t *testing.T) {
	q := haCopyFixture()
	q.Generation = 2
	q.Set.Sizes[0], q.Disks[0].Block.SizeBytes = 512, 512
	for _, mode := range []string{"full", "probe", "short", "missing-proof", "extra"} {
		t.Run(mode, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var b haBackupRequest
				if r.URL.Path != haBackupEndpoint || json.NewDecoder(r.Body).Decode(&b) != nil || b.Binding.Generation != 2 || b.Probe != (mode == "probe") {
					t.Error("incorrect HA backup request")
					return
				}
				if !b.Probe {
					_, _ = io.WriteString(w, strings.Repeat("R", 512))
					if mode == "short" {
						return
					}
					_, _ = io.WriteString(w, strings.Repeat("D", 1024))
				}
				if mode == "missing-proof" {
					return
				}
				_, _ = io.WriteString(w, b.Nonce)
				if mode == "extra" {
					_, _ = io.WriteString(w, "x")
				}
			}))
			defer s.Close()
			c := &Client{httpClient: s.Client(), baseURL: s.URL}
			var consume func(io.Reader) error
			if mode != "probe" {
				consume = func(src io.Reader) error {
					_, err := io.CopyN(io.Discard, src, 1536)
					return err
				}
			}
			if err := c.BackupHA(t.Context(), q, consume); (err == nil) != (mode == "full" || mode == "probe") {
				t.Fatal(err)
			}
		})
	}
}
