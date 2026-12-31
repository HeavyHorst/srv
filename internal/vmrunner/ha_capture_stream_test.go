package vmrunner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"
	"srv/internal/transfer"
)

func TestHAReadWindow(t *testing.T) {
	const mib = 1 << 20
	const tib = 1 << 40
	for _, tc := range []struct {
		name                               string
		bytes, measured, read, write, send int64
		remote, legacy                     bool
		minutes                            int64 // zero means refuse before freeze
	}{
		{"unknown", tib, 0, 0, 0, 0, false, false, 30},
		{"unmeasured limit", tib, 0, 256, 0, 0, false, false, 0},
		{"detached included", tib, 256, 0, 0, 1, false, false, 86},
		{"read group", tib, 512, 256, 0, 0, true, false, 86},
		{"directory write", tib, 512, 0, 256, 1, false, false, 86},
		{"network send", tib, 512, 0, 1, 128, true, false, 0},
		{"legacy overrun", tib, 256, 0, 0, 0, false, true, 0},
		{"legacy fits", 1440 * mib, 1, 0, 0, 0, true, true, 30},
		{"round up", 1440*mib + 512, 1, 0, 0, 0, true, false, 31},
		{"exact ceiling", 5760 * mib, 1, 0, 0, 0, false, false, 120},
		{"one more sector", 5760*mib + 512, 1, 0, 0, 0, false, false, 0},
		{"large quotient", 1 << 62, 1, 0, 0, 0, false, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var group transfer.Group
			if tc.read > 0 {
				group.Read = fmt.Sprintf("%dMiB/s", tc.read)
			}
			s, err := transfer.New(transfer.Limits{Rates: [4]int64{0, tc.write * mib, tc.send * mib}, Concurrency: 1},
				map[string]transfer.Group{"data": group}, map[string]string{"fast": "data"})
			if err != nil {
				t.Fatal(err)
			}
			window, err := PlanHARead(s.Budget.Context(t.Context(), ""), "fast", []int64{mib, tc.bytes - mib}, tc.remote, tc.measured*mib, !tc.legacy)
			if tc.minutes == 0 {
				if err == nil || !strings.Contains(err.Error(), "requires at least") {
					t.Fatal(window, err)
				}
			} else if err != nil || (window == nil) != tc.legacy || window != nil && window.Duration != time.Duration(tc.minutes)*time.Minute {
				t.Fatal(window, err)
			}
		})
	}
}

func TestHACaptureWindowAdmission(t *testing.T) {
	d := testDRBD(t, 0)
	d.h.Data[0].Name, d.h.Data[0].Pool = "owner", "fast"
	s := NewServer(nil, ServerConfig{JailerBaseDir: d.dir, HA: d.h, HAHost: "owner"})
	q := haCopyFixture()
	q.Set.ResourceID, q.Generation = d.set.ResourceID, 1
	q.Set.Sizes[0], q.Disks[0].Block.SizeBytes = 1<<40, 1<<40
	b := HALiveBackup{Binding: q, Owner: HALiveOwner{RequestID: uuid.NewString(), BootID: uuid.NewString(), PID: 77, Ticks: 91},
		JobID: uuid.NewString(), SeriesID: uuid.NewString(), StoreID: uuid.NewString(), ManifestID: uuid.NewString(),
		Window: &HAReadWindow{MeasuredBPS: 256 << 20, Duration: 86 * time.Minute}}
	// Stop the admitted request at the first liveBackup lock, before device access.
	dir := filepath.Join(s.haRoot(), q.Set.ResourceID)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	lock, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ read, want string }{{"256MiB/s", "HA resource busy"}, {"224MiB/s", "HA read window rejected"}} {
		t.Run(tc.read, func(t *testing.T) {
			scheduler, err := transfer.New(transfer.Limits{Concurrency: 1}, map[string]transfer.Group{"data": {Read: tc.read}}, map[string]string{"fast": "data"})
			if err != nil {
				t.Fatal(err)
			}
			s.transfers = scheduler
			c := receiptHTTPClient(t, s.Handler())
			for _, delta := range []*HADeltaRequest{nil, {}} {
				b.Delta = delta
				_, err = c.CaptureHA(t.Context(), b, func(context.Context) (func() error, error) {
					t.Fatal("unexpected freeze")
					return nil, nil
				}, func(time.Time, time.Time, io.Reader) error { return errors.New("unexpected consumer") })
				if !errors.Is(err, ErrBlockRejected) || !strings.Contains(err.Error(), tc.want) {
					t.Fatal(delta, err)
				}
			}
		})
	}
}

func TestHACaptureFailedWindowCut(t *testing.T) {
	d := testDRBD(t, 0) // No valid DRBD config: inspection after freeze fails.
	q := haCopyFixture()
	q.Set.ResourceID, q.Generation = d.set.ResourceID, 1
	b := HALiveBackup{Binding: q, Owner: HALiveOwner{RequestID: uuid.NewString(), BootID: uuid.NewString(), PID: 77, Ticks: 91},
		JobID: uuid.NewString(), SeriesID: uuid.NewString(), StoreID: uuid.NewString(), ManifestID: uuid.NewString(),
		Window: &HAReadWindow{MeasuredBPS: 256 << 20, Duration: 86 * time.Minute}}
	journal := filepath.Join(d.dir, "backup-v1.json")
	done := make(chan struct{})
	var acknowledged bool
	c := receiptHTTPClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		rc := http.NewResponseController(w)
		dec, enc := json.NewDecoder(r.Body), json.NewEncoder(w)
		var req haCaptureRequest
		if rc.EnableFullDuplex() != nil || dec.Decode(&req) != nil || !req.Stream || req.Window == nil {
			t.Error("missing window request")
			return
		}
		intent := haBackupIntent{HALiveBackup: req.HALiveBackup, guard: &d, Phase: "reserved"}
		cut := haCut{Manifest: b.ManifestID, JobID: b.JobID, Nonce: req.Nonce}
		err := withHAPoolFence(d.dir, "vg/thin", journal, &intent, func() error {
			return captureSet(r.Context(), &intent, nil, &cut, func(step, reply string) error {
				cut.Step = step
				if enc.Encode(cut) != nil || rc.Flush() != nil {
					return errors.New("send failed")
				}
				cut.Step = reply
				var got haCut
				if dec.Decode(&got) != nil || got != cut {
					return fmt.Errorf("missing %s", reply)
				}
				acknowledged = got.Step == "thawed" && got.Captured.IsZero() && got.ReadUntil.IsZero()
				return nil
			}, time.Now().Add(haCutWindow), nil)
		})
		if err == nil || !intent.Cleared {
			t.Error("failed capture not cleared", err)
		}
	}))
	thawed, consumed := false, false
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	at, err := c.CaptureHA(ctx, b, func(context.Context) (func() error, error) {
		return func() error { thawed = true; return nil }, nil
	}, func(time.Time, time.Time, io.Reader) error { consumed = true; return nil })
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("capture cleanup timed out", err)
	}
	if err == nil || !at.IsZero() || !thawed || !acknowledged || consumed || ctx.Err() != nil {
		t.Fatal(at, err, thawed, acknowledged, consumed, ctx.Err())
	}
	if files := recoveryEvidence(t, journal, haPoolFence(d.dir, "vg/thin")); len(files) != 0 {
		t.Fatal("retained capture state", files)
	}
}

func TestHACapturePrivateCleanup(t *testing.T) {
	for _, cleanup := range []time.Duration{time.Minute, time.Minute + 2*time.Second} {
		t.Run(cleanup.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				q := haCopyFixture()
				q.Set.ResourceID, q.Generation, q.PreCopy = uuid.NewString(), 1, &HAPreCopy{Direction: "disable"}
				b := HALiveBackup{Binding: q, Owner: HALiveOwner{RequestID: uuid.NewString(), BootID: uuid.NewString(), PID: 77, Ticks: 91},
					JobID: uuid.NewString(), SeriesID: uuid.NewString(), StoreID: uuid.NewString(), ManifestID: uuid.NewString()}
				captured := time.Now().UTC()
				transport := offsiteTransport(func(r *http.Request) (*http.Response, error) {
					reader, writer := io.Pipe()
					go func() {
						defer writer.Close()
						defer r.Body.Close()
						d, e := json.NewDecoder(r.Body), json.NewEncoder(writer)
						var req haCaptureRequest
						if d.Decode(&req) != nil || req.Stream || req.Binding.PreCopy == nil {
							t.Error("missing private capture request")
							return
						}
						cut := haCut{Step: "freeze", Manifest: b.ManifestID, JobID: b.JobID, Nonce: req.Nonce, Expires: captured.Add(haCutWindow)}
						for range 2 {
							if e.Encode(cut) != nil || d.Decode(new(haCut)) != nil {
								t.Error("capture exchange failed")
								return
							}
							cut.Step, cut.Captured = "thaw", captured
						}
						// The private copy finishes one second before its cut-based limit.
						time.Sleep(HAStreamTimeout - time.Second)
						select {
						case <-time.After(cleanup):
							cut.Step = "released"
							e.Encode(cut)
						case <-r.Context().Done():
						}
					}()
					return &http.Response{StatusCode: http.StatusOK, Body: reader}, nil
				})
				c := Client{httpClient: &http.Client{Transport: transport}, baseURL: "http://runner"}
				at, err := c.CaptureHA(t.Context(), b, func(context.Context) (func() error, error) {
					return func() error { return nil }, nil
				}, nil)
				if cleanup == time.Minute {
					if err != nil || at != captured {
						t.Fatal(at, err)
					}
				} else if err == nil || time.Since(captured) != HAStreamTimeout+time.Minute {
					t.Fatal("wrong cleanup limit", time.Since(captured), err)
				}
			})
		})
	}
}

func TestHACaptureStream(t *testing.T) {
	t.Run("v1", func(t *testing.T) { testHACaptureStream(t, false) })
	t.Run("v2", func(t *testing.T) { testHACaptureStream(t, true) })
}

func testHACaptureStream(t *testing.T, v2 bool) {
	q := haCopyFixture()
	q.Set.ResourceID, q.Generation = uuid.NewString(), 1
	q.Set.Sizes[0], q.Disks[0].Block.SizeBytes = 512, 512
	b := HALiveBackup{Binding: q, Owner: HALiveOwner{RequestID: uuid.NewString(), BootID: uuid.NewString(), PID: 77, Ticks: 91},
		JobID: uuid.NewString(), SeriesID: uuid.NewString(), StoreID: uuid.NewString(), ManifestID: uuid.NewString()}
	root, data := strings.Repeat("\n", 512), strings.Repeat("\x00", 1024)
	endpoint := haCaptureEndpoint
	if v2 {
		endpoint = haCaptureV2Endpoint
		b.Delta = &HADeltaRequest{}
	}
	for _, mode := range []string{"ok", "extended", "extended-late", "short", "wrong-start", "wrong-job", "wrong-nonce", "missing-release", "extra", "trailing", "unread", "consumer-failure", "final-check"} {
		t.Run(mode, func(t *testing.T) {
			b := b
			duration := HAStreamTimeout
			if strings.HasPrefix(mode, "extended") {
				duration = 86 * time.Minute
				b.Window = &HAReadWindow{MeasuredBPS: 256 << 20, Duration: duration}
			}
			var pins []pinnedSnapshot
			for _, payload := range []string{root, data} {
				f, err := os.CreateTemp(t.TempDir(), "pin")
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { f.Close() })
				payload += "DRBD metadata"
				if mode == "short" && len(pins) == 1 {
					payload = payload[:1023]
				}
				if _, err := f.WriteString(payload); err != nil {
					t.Fatal(err)
				}
				pins = append(pins, pinnedSnapshot{file: f}) // offset is at EOF
			}
			captured := time.Now().UTC()
			empty := v2 && mode == "final-check"
			if empty {
				b.Delta = &HADeltaRequest{Parent: uuid.NewString(), IndexHashes: []string{strings.Repeat("a", 64), strings.Repeat("b", 64)}, FullReadAt: []int64{captured.Unix(), captured.Unix()}}
			}
			c := receiptHTTPClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				rc := http.NewResponseController(w)
				d, e := json.NewDecoder(r.Body), json.NewEncoder(w)
				var req haCaptureRequestV2
				d.DisallowUnknownFields()
				if rc.EnableFullDuplex() != nil || d.Decode(&req) != nil || !req.Stream || !canonicalColdUUID(req.Nonce) ||
					r.URL.Path != endpoint || !reflect.DeepEqual(req.Delta, b.Delta) || req.HALiveBackup.Delta != nil {
					t.Error("missing stream request")
					return
				}
				cut := haCut{Step: "freeze", Manifest: b.ManifestID, JobID: b.JobID, Nonce: req.Nonce, Expires: captured.Add(haCutWindow)}
				for _, reply := range []string{"frozen", "thawed"} {
					e.Encode(cut)
					rc.Flush()
					cut.Step = reply
					var got haCut
					if d.Decode(&got) != nil || got != cut {
						t.Error("wrong guest receipt", got)
						return
					}
					cut.Step, cut.Captured = "thaw", captured
					if req.Window != nil {
						cut.ReadUntil = captured.Add(req.Window.Duration)
					}
				}
				if d.Decode(new(any)) != io.EOF {
					t.Error("incomplete request")
					return
				}
				cut.Step = "streaming"
				if mode == "extended-late" {
					cut.ReadUntil = cut.ReadUntil.Add(time.Second)
				}
				if mode == "wrong-start" {
					cut.JobID = uuid.NewString()
				}
				checks := 0
				check := func(context.Context) error {
					checks++
					if checks > 1 && mode == "final-check" {
						return errors.New("lost ownership")
					}
					return nil
				}
				var plans []haDiskPlan
				if empty {
					plans = []haDiskPlan{{"delta", nil}, {"delta", nil}}
				} else if v2 {
					plans = []haDiskPlan{{"full", []backupRange{{0, 512}}}, {"base", []backupRange{{0, 1024}}}}
				}
				err := monitorHACapture(r.Context(), w, check, func(ctx context.Context) error {
					return sendHADisks(ctx, w, cut, pins, "fast", b, plans)
				})
				if err != nil || mode == "missing-release" {
					return
				}
				cut.Step = "released"
				switch mode {
				case "wrong-job":
					cut.JobID = uuid.NewString()
				case "wrong-nonce":
					cut.Nonce = uuid.NewString()
				case "extra":
					io.WriteString(w, " ")
				}
				e.Encode(cut)
				if mode == "trailing" {
					io.WriteString(w, " ")
				}
			}))
			thawed, consumed := false, false
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			at, err := c.CaptureHA(ctx, b, func(context.Context) (func() error, error) {
				return func() error { thawed = true; return nil }, nil
			}, func(at, until time.Time, r io.Reader) error {
				consumed = true
				if !thawed || at != captured || until != captured.Add(duration) {
					t.Fatal("premature or foreign stream", at)
				}
				if mode == "unread" {
					return nil
				}
				var got strings.Builder
				var err error
				if v2 {
					err = ReadHADisks(r, b, at, func(i int, diskMode string) error {
						if empty && diskMode != "delta" || !empty && diskMode != []string{"full", "base"}[i] {
							t.Fatal("wrong disk mode", i, diskMode)
						}
						return nil
					}, func(i int, offset, length int64, src io.Reader) error {
						if offset != 0 || length != q.Set.Sizes[i] {
							t.Fatal("wrong disk range", i, offset, length)
						}
						_, err := io.Copy(&got, src)
						return err
					})
				} else {
					_, err = io.Copy(&got, r)
				}
				want := root + data
				if empty {
					want = ""
				}
				if mode != "short" && (got.String() != want || err != nil) {
					t.Fatal("wrong payload", got.Len(), err)
				}
				if mode == "consumer-failure" {
					return errors.New("store failed")
				}
				return err
			})
			wantOK := mode == "ok" || mode == "extended"
			if !wantOK && err == nil {
				t.Fatal("accepted HA stream:", mode)
			}
			if (err == nil) != wantOK || at.IsZero() != (err != nil) || err == nil && at != captured || consumed != (mode != "wrong-start" && mode != "extended-late") || ctx.Err() != nil {
				t.Fatal(at, err, consumed, ctx.Err())
			}
		})
	}
}

type stalledHAWriter struct {
	*httptest.ResponseRecorder
	interrupt chan struct{}
}

func (w stalledHAWriter) SetWriteDeadline(deadline time.Time) error {
	if !deadline.After(time.Now()) {
		close(w.interrupt)
	}
	return nil
}

func (w stalledHAWriter) Write(p []byte) (int, error) {
	if !w.Flushed {
		return w.ResponseRecorder.Write(p)
	}
	<-w.interrupt
	return 0, os.ErrDeadlineExceeded
}

type haTestPin struct{ *strings.Reader }

func (haTestPin) Close() error { return nil }

type progressingHAWriter struct {
	stalledHAWriter
	lastWrite time.Time
}

func (w *progressingHAWriter) Write(p []byte) (int, error) {
	if !w.Flushed {
		return w.ResponseRecorder.Write(p)
	}
	select {
	case <-time.After(45 * time.Second):
		w.lastWrite = time.Now().UTC()
		return len(p), nil
	case <-w.interrupt:
		return 0, os.ErrDeadlineExceeded
	}
}

func writeHAStream(ctx context.Context, w http.ResponseWriter, cut haCut, pins []pinnedSnapshot, sizes []int64, pool string, check func(context.Context) error) error {
	return monitorHACapture(ctx, w, check, func(ctx context.Context) error {
		b := HALiveBackup{Binding: HARequest{Set: HASet{Sizes: sizes}}}
		return sendHADisks(ctx, w, cut, pins, pool, b, nil)
	})
}

func TestHACaptureStreamWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		journal := filepath.Join(t.TempDir(), "backup-v1.json")
		var b haBackupIntent
		b.Window = &HAReadWindow{MeasuredBPS: 1 << 20, Duration: 31 * time.Minute}
		captured := time.Now().UTC()
		cut := haCut{Step: "streaming", Captured: captured, ReadUntil: captured.Add(b.Window.Duration)}
		time.Sleep(time.Second) // Streaming starts after the cut.
		ctx, stop, err := b.startHAStream(t.Context(), journal, cut)
		if err != nil {
			t.Fatal(err)
		}
		defer stop()
		checkJournal := func() {
			t.Helper()
			var got haBackupIntent
			data, err := os.ReadFile(journal)
			if err != nil || json.Unmarshal(data, &got) != nil || got.Phase != "streaming" || got.Expires != cut.ReadUntil {
				t.Fatal(got.Phase, got.Expires, err)
			}
		}
		checkJournal()
		w := &progressingHAWriter{stalledHAWriter: stalledHAWriter{httptest.NewRecorder(), make(chan struct{})}}
		payload := strings.Repeat("x", 12<<20)
		pins := []pinnedSnapshot{{file: haTestPin{strings.NewReader(payload)}}}
		err = writeHAStream(ctx, w, cut, pins, []int64{int64(len(payload))}, "fast", func(ctx context.Context) error {
			if deadline, _ := ctx.Deadline(); deadline != cut.ReadUntil {
				return fmt.Errorf("changed stream deadline: %v", deadline)
			}
			return nil
		})
		if !errors.Is(err, context.DeadlineExceeded) || time.Now().UTC() != cut.ReadUntil || !w.lastWrite.After(captured.Add(HAStreamTimeout)) {
			t.Fatal(err, time.Now(), w.lastWrite)
		}
		checkJournal()
	})
}

func TestHACaptureBlockedComparison(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		w := haFrameRecorder{httptest.NewRecorder()}
		lost := errors.New("lost quorum")
		start := time.Now()
		err := monitorHACapture(ctx, w, func(context.Context) error {
			if time.Now().After(start) {
				return lost
			}
			return nil
		}, func(ctx context.Context) error {
			// No disk header or range has reached the waiting reader yet.
			<-ctx.Done()
			return ctx.Err()
		})
		if !errors.Is(err, lost) || ctx.Err() != nil || w.Body.Len() != 0 {
			t.Fatal(err, ctx.Err(), w.Body.String())
		}
	})
}

func TestHACaptureStalledWriter(t *testing.T) {
	for _, mode := range []string{"danger", "deadline", "stuck-check"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
				defer cancel()
				w := stalledHAWriter{httptest.NewRecorder(), make(chan struct{})}
				pins := []pinnedSnapshot{{file: haTestPin{strings.NewReader("bytes")}}}
				start := time.Now()
				danger := errors.New("unsafe pool")
				err := writeHAStream(ctx, w, haCut{}, pins, []int64{5}, "fast", func(ctx context.Context) error {
					if time.Now().After(start) {
						switch mode {
						case "danger":
							return danger
						case "stuck-check":
							<-ctx.Done()
						}
					}
					return nil
				})
				want := map[string]time.Duration{"danger": 2, "deadline": 20, "stuck-check": 17}[mode] * time.Second
				if time.Since(start) != want || !errors.Is(err, os.ErrDeadlineExceeded) || mode == "danger" && !errors.Is(err, danger) {
					t.Fatal(time.Since(start), err)
				}
			})
		})
	}
}

func TestHACaptureStreamCapacity(t *testing.T) {
	for _, pool := range []string{"", "thin"} {
		t.Run("vg"+pool, func(t *testing.T) {
			_, disks := captureLVMFixture(t, pool)
			root := t.TempDir()
			check := func() error { return checkHACapacity(capturePolicy(t, disks), root, HASet{RequestID: "test"}, disks) }
			if err := check(); err != nil {
				t.Fatal(err)
			}
			rows := strings.Split(os.Getenv("INVENTORY"), "\n")
			count, attr := len(rows)+len(disks), "Vri-aotz--"
			if pool == "" {
				attr = "sri-aos---"
			}
			for i := range rows {
				rows[i] = strings.Replace(rows[i], fmt.Sprintf(":%d:", len(rows)), fmt.Sprintf(":%d:", count), 1)
			}
			for i, d := range disks {
				o := d.receipt
				o.SnapshotUUID = fmt.Sprintf("Snap0%d-0000-1111-2222-3333-4444-555555", i)
				rows[i] = strings.Replace(rows[i], ":-wi-", ":owi-", 1) + o.Snapshot
				rows = append(rows, fmt.Sprintf("%s:%d:%s:%s:%s:67108864:%s:%s:%s,srv.%s:", captureVG, count, o.Snapshot, o.SnapshotUUID, pool, attr, o.UUID, o.Tag, d.origin.SnapshotToken))
			}
			inventory := strings.Join(rows, "\n")
			t.Setenv("INVENTORY", inventory)
			t.Setenv("EXTENTS", "5")
			if err := check(); err != nil {
				t.Fatal("charged COW twice", err)
			}
			for _, bad := range []string{"srv.request.test", disks[1].receipt.SnapshotUUID, disks[0].receipt.Snapshot, disks[0].receipt.Tag} {
				t.Setenv("INVENTORY", strings.Replace(inventory, bad, "foreign", 1))
				if check() == nil {
					t.Fatal("ignored changed binding", bad)
				}
			}
			t.Setenv("INVENTORY", inventory)
			if pool == "" {
				t.Setenv("COW", "90")
				if check() == nil {
					t.Fatal("ignored classic snapshot pressure")
				}
				t.Setenv("COW", "1")
			}
			t.Setenv("EXTENTS", "4")
			t.Setenv("META", "90")
			if check() == nil {
				t.Fatal("ignored lost reserve")
			}
		})
	}
}
