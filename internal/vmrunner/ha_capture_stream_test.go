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
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
)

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
	q := haCopyFixture()
	q.Set.ResourceID, q.Generation = uuid.NewString(), 1
	q.Set.Sizes[0], q.Disks[0].Block.SizeBytes = 512, 512
	b := HALiveBackup{Binding: q, Owner: HALiveOwner{RequestID: uuid.NewString(), BootID: uuid.NewString(), PID: 77, Ticks: 91},
		JobID: uuid.NewString(), SeriesID: uuid.NewString(), StoreID: uuid.NewString(), ManifestID: uuid.NewString()}
	root, data := strings.Repeat("\n", 512), strings.Repeat("\x00", 1024)
	for _, mode := range []string{"ok", "short", "wrong-start", "wrong-job", "wrong-nonce", "missing-release", "extra", "unread", "consumer-failure", "final-check"} {
		t.Run(mode, func(t *testing.T) {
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
			c := receiptHTTPClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				rc := http.NewResponseController(w)
				d, e := json.NewDecoder(r.Body), json.NewEncoder(w)
				var req haCaptureRequest
				if rc.EnableFullDuplex() != nil || d.Decode(&req) != nil || !req.Stream || !canonicalColdUUID(req.Nonce) {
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
				}
				if d.Decode(new(any)) != io.EOF {
					t.Error("incomplete request")
					return
				}
				cut.Step = "streaming"
				if mode == "wrong-start" {
					cut.JobID = uuid.NewString()
				}
				checks := 0
				err := writeHAStream(r.Context(), w, cut, pins, q.Set.Sizes, "fast", func(context.Context) error {
					checks++
					if checks > 1 && mode == "final-check" {
						return errors.New("lost ownership")
					}
					return nil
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
			}))
			thawed, consumed := false, false
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			at, err := c.CaptureHA(ctx, b, func(context.Context) (func() error, error) {
				return func() error { thawed = true; return nil }, nil
			}, func(at time.Time, r io.Reader) error {
				consumed = true
				if !thawed || at != captured {
					t.Fatal("premature or foreign stream", at)
				}
				if mode == "unread" {
					return nil
				}
				got, err := io.ReadAll(r)
				if mode != "short" && (string(got) != root+data || err != nil) {
					t.Fatal("wrong payload", len(got), err)
				}
				if mode == "consumer-failure" {
					return errors.New("store failed")
				}
				return err
			})
			if err == nil && mode != "ok" {
				t.Fatal("accepted HA stream:", mode)
			}
			if err != nil && mode == "ok" || at.IsZero() != (err != nil) || err == nil && at != captured || consumed != (mode != "wrong-start") || ctx.Err() != nil {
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
			check := func() error { return checkHACapacity(t.Context(), root, HASet{RequestID: "test"}, disks) }
			if err := check(); err != nil {
				t.Fatal(err)
			}
			rows := strings.Split(strings.ReplaceAll(os.Getenv("INVENTORY"), ":2:", ":4:"), "\n")
			for i, d := range disks {
				o := d.receipt
				o.SnapshotUUID = fmt.Sprintf("Snap0%d-0000-1111-2222-3333-4444-555555", i)
				rows[i] = strings.Replace(rows[i], ":-wi-", ":owi-", 1) + o.Snapshot
				rows = append(rows, fmt.Sprintf("%s:4:%s:%s:%s:67108864:Vri-aotz--:%s::", captureVG, o.Snapshot, o.SnapshotUUID, pool, o.UUID))
			}
			inventory := strings.Join(rows, "\n")
			t.Setenv("INVENTORY", inventory)
			t.Setenv("EXTENTS", "5")
			if err := check(); err != nil {
				t.Fatal("charged COW twice", err)
			}
			for _, bad := range []string{"srv.request.test", disks[1].receipt.SnapshotUUID, disks[0].receipt.Snapshot} {
				t.Setenv("INVENTORY", strings.Replace(inventory, bad, "foreign", 1))
				if check() == nil {
					t.Fatal("ignored changed binding", bad)
				}
			}
			t.Setenv("INVENTORY", inventory)
			t.Setenv("EXTENTS", "4")
			t.Setenv("META", "90")
			if check() == nil {
				t.Fatal("ignored lost reserve")
			}
		})
	}
}
