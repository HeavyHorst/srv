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

func TestHAWindowNegotiation(t *testing.T) {
	q := haCopyFixture()
	q.Set.ResourceID, q.Generation = uuid.NewString(), 1
	b := HALiveBackup{Binding: q, Owner: HALiveOwner{RequestID: uuid.NewString(), BootID: uuid.NewString(), PID: 77, Ticks: 91},
		JobID: uuid.NewString(), SeriesID: uuid.NewString(), StoreID: uuid.NewString()}
	for _, version := range []string{"legacy", "1", "2", "duplicate", "unknown", "lost"} {
		t.Run(version, func(t *testing.T) {
			c := receiptHTTPClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				data, err := io.ReadAll(r.Body)
				if err != nil || r.URL.Path != haLiveBackupEndpoint || strings.Contains(string(data), "Window") {
					t.Error("probe incompatible with v1", err)
				}
				if version == "lost" {
					return
				}
				if version == "2" || version == "duplicate" {
					w.Header().Set("Srv-HA-Read-Window", "1")
					w.Header().Set("Srv-HA-Capture", "2")
					if version == "duplicate" {
						w.Header().Add("Srv-HA-Capture", "2")
					}
				} else if version != "legacy" {
					w.Header().Set("Srv-HA-Read-Window", version)
				}
				io.WriteString(w, b.JobID)
			}))
			window, delta, err := c.ProbeHALive(t.Context(), b)
			if window != (version == "1" || version == "2") || delta != (version == "2") || (err != nil) != (version == "unknown" || version == "lost" || version == "duplicate") {
				t.Fatal(window, delta, err)
			}
		})
	}
}

func TestHADeltaParentAgeAtCut(t *testing.T) {
	at := time.Unix(1800000000, 0).UTC()
	q := HADeltaRequest{Parent: uuid.NewString(), FullReadAt: []int64{at.Unix(), at.Add(-time.Hour).Unix()}}
	for _, offset := range []time.Duration{-time.Nanosecond, 0, time.Nanosecond} {
		if q.fresh(at.Add(offset)) != (offset >= 0) {
			t.Fatal("incorrect future full-read boundary", offset)
		}
		if q.fresh(at.Add(167*time.Hour+offset)) != (offset < 0) {
			t.Fatal("incorrect oldest disk expiry", offset)
		}
	}
}

func TestHACaptureDeadlines(t *testing.T) {
	for _, offset := range []time.Duration{-time.Nanosecond, 0, time.Nanosecond} {
		t.Run(offset.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				dir := t.TempDir()
				lock, err := lockHADir(t.Context(), dir)
				if err != nil {
					t.Fatal(err)
				}
				defer lock.Close()
				var s Server
				b := haBackupIntent{guard: &haDRBD{dir: dir}, Started: time.Now().UTC()}
				limit := b.Started.Add(12 * time.Second)
				time.Sleep(haCutWindow + offset)
				lost := errors.New("lost freeze reply")
				err = captureSet(t.Context(), &b, nil, &haCut{}, func(step, reply string) error {
					if step != "freeze" || offset >= 0 {
						t.Fatal("freeze authorized at or after deadline")
					}
					return lost
				}, limit, nil)
				if err == nil || errors.Is(err, lost) != (offset < 0) {
					t.Fatal("wrong freeze cutoff", err)
				}
				journal := filepath.Join(dir, "backup-v1.json")
				check := func(phase string) {
					t.Helper()
					var obs HAReceipt
					if s.backupBlocked(dir, &obs) != (offset >= 0) || obs.BackupPhase != phase {
						t.Fatal("wrong locked journal cutoff", phase)
					}
				}
				check("capturing")
				stream, stop, err := b.startHAStream(t.Context(), journal, haCut{Captured: time.Now().UTC()})
				if err != nil {
					t.Fatal(err)
				}
				defer stop()
				time.Sleep(30*time.Minute + offset)
				synctest.Wait()
				if errors.Is(stream.Err(), context.DeadlineExceeded) != (offset >= 0) || offset < 0 && stream.Err() != nil {
					t.Fatal("wrong stream cutoff", stream.Err())
				}
				check("streaming")
				if err := b.markCleanup(journal); err != nil {
					t.Fatal(err)
				}
				time.Sleep(time.Minute + offset)
				check("cleanup_pending")
			})
		})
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

func TestHACaptureExchange(t *testing.T) {
	q := haCopyFixture()
	q.Set.ResourceID, q.Generation = uuid.NewString(), 1
	b := HALiveBackup{Binding: q, Owner: HALiveOwner{RequestID: uuid.NewString(), BootID: uuid.NewString(), PID: 77, Ticks: 91},
		JobID: uuid.NewString(), SeriesID: uuid.NewString(), StoreID: uuid.NewString(), ManifestID: uuid.NewString()}
	for _, mode := range []string{"ok", "reject", "foreign", "expired", "overlong", "changed-limit", "freeze-failed", "cancel", "disconnect", "lost-during-freeze", "wrong-nonce", "thaw-failed", "missing-end"} {
		t.Run(mode, func(t *testing.T) {
			started := make(chan struct{})
			limit := time.Now().UTC().Add(2 * time.Second)
			switch mode {
			case "expired":
				limit = time.Now().UTC()
			case "overlong":
				limit = limit.Add(time.Minute)
			}
			c := receiptHTTPClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				rc := http.NewResponseController(w)
				d := json.NewDecoder(r.Body)
				var req haCaptureRequest
				if rc.EnableFullDuplex() != nil || d.Decode(&req) != nil || req.Stream {
					t.Error("no duplex request")
					return
				}
				w.Header().Set("Connection", "close")
				if mode == "reject" {
					respondError(w, 409, errors.New("busy"))
					return
				}
				cut := haCut{Step: "freeze", JobID: b.JobID, Manifest: b.ManifestID, Nonce: req.Nonce, Expires: limit}
				if mode == "foreign" {
					cut.Manifest = uuid.NewString()
				}
				e := json.NewEncoder(w)
				e.Encode(cut)
				rc.Flush()
				if mode == "lost-during-freeze" {
					select {
					case <-started:
					case <-r.Context().Done():
					}
					return
				}
				var reply haCut
				if d.Decode(&reply) != nil || mode == "disconnect" {
					return
				}
				cut.Step, cut.Captured = "thaw", time.Now().UTC()
				if mode == "wrong-nonce" {
					cut.Nonce = uuid.NewString()
				}
				if mode == "changed-limit" {
					cut.Expires = limit.Add(time.Second)
				}
				e.Encode(cut)
				rc.Flush()
				if d.Decode(&reply) == nil && mode != "missing-end" {
					cut.Step = "released"
					e.Encode(cut)
				}
			}))
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			frozen, thawed := false, false
			at, err := c.CaptureHA(ctx, b, func(cut context.Context) (func() error, error) {
				if deadline, ok := cut.Deadline(); !ok || !deadline.Equal(limit) {
					t.Fatal("wrong freeze deadline", deadline, limit)
				}
				if mode == "freeze-failed" {
					return nil, errors.New("failed freeze")
				}
				frozen = true
				if mode == "lost-during-freeze" {
					close(started)
					<-cut.Done()
					if cut.Err() != context.Canceled {
						t.Fatal("runner disconnect did not interrupt freeze", cut.Err())
					}
				}
				if mode == "cancel" {
					cancel()
				}
				return func() error {
					thawed = true
					if mode == "thaw-failed" {
						return errors.New("missing thaw")
					}
					return nil
				}, nil
			}, nil)
			if frozen != thawed || frozen != (mode != "reject" && mode != "foreign" && mode != "expired" && mode != "overlong" && mode != "freeze-failed") ||
				(err == nil) != (mode == "ok") || at.IsZero() != (err != nil) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
				t.Fatal(at, err, frozen, thawed, ctx.Err())
			}
		})
	}
}

func TestHACaptureJournal(t *testing.T) {
	for _, mode := range []string{"confirmed", "unconfirmed", "persist-failed"} {
		t.Run(mode, func(t *testing.T) {
			d := testDRBD(t, 0)
			intent := haBackupIntent{guard: &d}
			path := filepath.Join(d.dir, "backup-v1.json")
			limit := time.Now().Add(haCutWindow)
			var cut haCut
			read := func() haBackupIntent {
				var got haBackupIntent
				data, err := os.ReadFile(path)
				if err != nil || json.Unmarshal(data, &got) != nil {
					t.Fatal("invalid journal", err)
				}
				return got
			}
			lost := errors.New("missing receipt")
			err := captureSet(t.Context(), &intent, nil, &cut, func(step, reply string) error {
				got := read()
				if step != "freeze" || got.Phase != "capturing" || got.Expires != limit.UTC() || cut.Expires != got.Expires {
					t.Fatal(step, got.Phase, got.Expires, cut.Expires)
				}
				return lost
			}, limit, nil)
			if !errors.Is(err, lost) {
				t.Fatal(err)
			}
			var thawErr error
			journal := path
			switch mode {
			case "unconfirmed":
				thawErr = lost
			case "persist-failed":
				journal = filepath.Join(path, "not-a-directory")
			}
			cleaned := false
			before := time.Now().UTC()
			reader := haCaptureReader{strings.NewReader(""), make(chan struct{})}
			pin := pinnedSnapshot{file: reader, finish: func() error {
				cleaned = true
				got := read()
				if mode == "confirmed" {
					if got.Phase != "cleanup_pending" || got.Expires.Before(before.Add(time.Minute)) || got.Expires.After(time.Now().Add(time.Minute)) {
						t.Fatal(got.Phase, got.Expires)
					}
				} else if got.Phase != "capturing" || got.Expires != limit.UTC() {
					t.Fatal(got.Phase, got.Expires)
				}
				return nil
			}}
			err = intent.releaseCapture(journal, []pinnedSnapshot{pin}, thawErr)
			select {
			case <-reader.closed:
			default:
				t.Fatal("snapshot reader retained")
			}
			if cleaned != (mode != "unconfirmed") || (err == nil) != (mode == "confirmed") || mode == "unconfirmed" && read().Phase != "capturing" {
				t.Fatal(cleaned, err)
			}
		})
	}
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
			ctx := WithHAPeerCheck(t.Context(), func(context.Context, HARequest) error {
				t.Error("stopped backup contacted the fenced peer")
				return errors.New("peer offline")
			})
			if err := c.BackupHA(ctx, q, consume); (err == nil) != (mode == "full" || mode == "probe") {
				t.Fatal(err)
			}
		})
	}
}
