package offsite

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	gssh "github.com/gliderlabs/ssh"
	"github.com/google/uuid"

	"srv/internal/transfer"
)

func liveStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(Config{Directory: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	s.storeID, err = s.Initialize(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func liveDisk(_ Info, save SaveDisk) (json.RawMessage, error) {
	return json.RawMessage(deltaMeta), save("rootfs", 512, func(_ context.Context, dst io.Writer) error {
		_, err := dst.Write(make([]byte, 512))
		return err
	})
}

func TestLiveDeltaCut(t *testing.T) {
	s := liveStore(t)
	ctx := t.Context()
	base := time.Now().UTC().Add(-167 * time.Hour).Truncate(time.Second)
	cut := base
	opts := CreateOptions{SeriesID: uuid.NewString(), Slot: 1, PolicyHash: "daily", Incremental: true,
		Live: &LivePublication{CapturedAt: func() time.Time { return cut }, BeforePublish: func(context.Context, Info) error { return nil }}}
	first, err := s.CreateHASeries(ctx, "vm", s.storeID, opts, func(info Info, _ SaveDisk, w *DeltaWriter) (json.RawMessage, error) {
		if w == nil || w.Generation != info.ID || len(w.Parents) != 0 {
			t.Fatal("unexpected initial writer", w)
		}
		if err := w.Begin("rootfs", 512, false); err != nil {
			return nil, err
		}
		return json.RawMessage(deltaMeta), w.Write("rootfs", 0, 512, bytes.NewReader(make([]byte, 512)))
	})
	if err != nil || !first.CreatedAt.Equal(base) {
		t.Fatal(first, err)
	}
	if replay, err := s.CreateHASeries(ctx, "vm", s.storeID, opts, nil); err != nil || replay != first {
		t.Fatal("slot replay", replay, err)
	}
	opts.Slot++
	inherit := func(_ Info, _ SaveDisk, w *DeltaWriter) (json.RawMessage, error) {
		hash, full := w.ParentIndex("rootfs", 512)
		if hash == "" || full != base.Unix() || w.Parents["rootfs"] != first.ID {
			t.Fatal("missing parent or wrong cut", hash, full)
		}
		if hash, _ := w.ParentIndex("rootfs", 1024); hash != "" {
			t.Fatal("offered changed geometry")
		}
		return json.RawMessage(deltaMeta), w.Begin("rootfs", 512, true)
	}
	// Simulate crossing the age limit between preflight and Begin.
	cut = base.Add(168*time.Hour - time.Nanosecond)
	if !freshParent(cut, base.Unix()) {
		t.Fatal("parent expired before seven days")
	}
	for _, offset := range []time.Duration{0, time.Nanosecond} {
		cut = base.Add(168*time.Hour + offset)
		if _, err := s.CreateHASeries(ctx, "vm", s.storeID, opts, inherit); err == nil || !strings.Contains(err.Error(), "delta parent") {
			t.Fatal("expired parent accepted at Begin", err)
		}
	}
	cut = time.Now().UTC()
	child, err := s.CreateHASeries(ctx, "vm", s.storeID, opts, inherit)
	if err != nil || child.SourceBytes != 0 || !child.CreatedAt.Equal(cut) {
		t.Fatal(child, err)
	}
	m, err := s.read(ctx, child.ID)
	if err != nil || m.Disks["rootfs"].FullReadAt != base.Unix() {
		t.Fatal("delta reset the full-read time", m, err)
	}
}

func TestLivePublicationOptions(t *testing.T) {
	s := liveStore(t)
	gate := func(context.Context, Info) error { return nil }
	for _, live := range []*LivePublication{{}, {CapturedAt: time.Now}, {BeforePublish: gate}} {
		if _, err := s.CreateFullSeries(t.Context(), "vm", s.storeID, CreateOptions{Live: live}, nil); err == nil {
			t.Fatal("accepted incomplete publication callbacks")
		}
	}
	opts := CreateOptions{Live: &LivePublication{CapturedAt: time.Now, BeforePublish: gate}}
	if _, err := s.CreateSeries(t.Context(), "vm", opts, nil); err == nil {
		t.Fatal("accepted live callbacks outside CreateFullSeries")
	}
	s.storeID = ""
	if _, err := s.CreateFullSeries(t.Context(), "vm", "", opts, nil); err == nil {
		t.Fatal("accepted live callbacks without a pinned store")
	}
}

type lostManifestResponse struct {
	*directoryObjects
	wrongPolicy bool
	writes      int
	syncErr     error
}

func (d *lostManifestResponse) syncFiles() error {
	if d.writes != 0 && d.syncErr != nil {
		return d.syncErr
	}
	return d.directoryObjects.syncFiles()
}

func (d *lostManifestResponse) Put(ctx context.Context, key string, b []byte) error {
	if !strings.HasPrefix(key, "manifests/") {
		return d.directoryObjects.Put(ctx, key, b)
	}
	d.writes++
	if d.wrongPolicy {
		b = bytes.Replace(b, []byte(`"daily"`), []byte(`"weekly"`), 1)
	}
	if err := d.directoryObjects.Put(ctx, key, b); err != nil {
		return err
	}
	return io.ErrUnexpectedEOF
}

func TestLiveManifestResponse(t *testing.T) {
	for _, tc := range []struct {
		name        string
		slot        int64
		wrongPolicy bool
	}{
		{"manual", 0, false},
		{"scheduled", 123, false},
		{"wrong binding", 123, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := liveStore(t)
			d := &lostManifestResponse{directoryObjects: s.objects.(*directoryObjects), wrongPolicy: tc.wrongPolicy}
			s.objects = d
			at := time.Now().Add(-time.Minute).UTC()
			var allocated string
			var approved Info
			var confirmed time.Time
			var indexes map[string]string
			opts := CreateOptions{SeriesID: uuid.NewString(), Slot: tc.slot, PolicyHash: "daily", Incremental: true, ImageMode: "delta"}
			opts.Live = &LivePublication{
				Confirmed: func(when time.Time, hashes map[string]string) {
					if d.lock == nil || !confirmed.IsZero() || d.writes != 1 || !when.After(at) {
						t.Fatal("late or duplicate confirmation", when)
					}
					confirmed, indexes = when, hashes
				},
				CapturedAt: func() time.Time {
					if allocated == "" || approved.ID != "" {
						t.Fatal("unexpected capture time request")
					}
					return at
				},
				BeforePublish: func(ctx context.Context, i Info) error {
					if d.lock == nil || len(d.pending) != 0 || d.writes != 0 || i.ID != allocated || i.InstanceID == "" || i.CreatedAt != at || i.SizeBytes != 512 {
						t.Fatalf("unexpected publication gate: %+v", i)
					}
					approved = i
					return nil
				},
			}
			i, err := s.CreateFullSeries(t.Context(), "vm", s.storeID, opts, func(i Info, save SaveDisk) (json.RawMessage, error) {
				allocated = i.ID
				return liveDisk(i, save)
			})
			if i != approved || i.ID == "" || d.writes != 1 || confirmed.IsZero() != tc.wrongPolicy {
				t.Fatal(i, approved, d.writes, err)
			}
			if tc.wrongPolicy {
				if !errors.Is(err, ErrPublishUnknown) || !errors.Is(err, io.ErrUnexpectedEOF) {
					t.Fatal(err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			m, err := s.read(t.Context(), i.ID)
			if err != nil || m.Info != approved || m.Version != 1 {
				t.Fatal(m, err)
			}
			if len(indexes) != 1 || indexes["rootfs"] != m.Disks["rootfs"].IndexHash {
				t.Fatal("wrong confirmed index", indexes)
			}
			if tc.slot != 0 {
				replay, err := s.CreateFullSeries(t.Context(), "vm", s.storeID, opts, nil)
				if err != nil || replay != i || d.writes != 1 {
					t.Fatal(replay, err)
				}
			}
		})
	}
}

func TestLiveManifestSyncFailure(t *testing.T) {
	s := liveStore(t)
	d := &lostManifestResponse{directoryObjects: s.objects.(*directoryObjects), syncErr: errors.New("manifest directory sync failed")}
	s.objects = d
	opts := CreateOptions{Live: &LivePublication{CapturedAt: time.Now, BeforePublish: func(context.Context, Info) error { return nil }}}
	i, err := s.CreateFullSeries(t.Context(), "vm", s.storeID, opts, liveDisk)
	if i.ID == "" || d.writes != 1 || !errors.Is(err, ErrPublishUnknown) || !errors.Is(err, d.syncErr) {
		t.Fatalf("unexpected publication: id=%q writes=%d err=%v", i.ID, d.writes, err)
	}
}

type dropManifestAck struct {
	io.Writer
	dir string
}

func (w dropManifestAck) Write(p []byte) (int, error) {
	if entries, err := os.ReadDir(filepath.Join(w.dir, "manifests")); err == nil && len(entries) == 2 {
		return 0, io.ErrClosedPipe
	}
	return w.Writer.Write(p)
}

func TestLiveSSHManifestReconnect(t *testing.T) {
	for _, scenario := range []string{"append", "read", "missing inherited chunk"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, dir := t.Context(), t.TempDir()
			if err := os.Chmod(dir, 0700); err != nil {
				t.Fatal(err)
			}
			s, err := Open(Config{Directory: dir, EncryptionKey: base64.StdEncoding.EncodeToString(make([]byte, 32))})
			if err != nil {
				t.Fatal(err)
			}
			s.storeID, err = s.Initialize(ctx)
			if err != nil {
				t.Fatal(err)
			}
			opts := CreateOptions{SeriesID: uuid.NewString(), Incremental: true, Slot: 1, PolicyHash: "daily"}
			base, err := s.CreateHASeries(ctx, "vm", s.storeID, opts, func(_ Info, _ SaveDisk, w *DeltaWriter) (json.RawMessage, error) {
				if err := w.Begin("rootfs", 512, false); err != nil {
					return nil, err
				}
				return json.RawMessage(deltaMeta), w.Write("rootfs", 0, 512, bytes.NewReader(make([]byte, 512)))
			})
			if err != nil {
				t.Fatal(err)
			}
			var sessions atomic.Int32
			s.objects = testSSHClient(t, func(sess gssh.Session) {
				if sessions.Add(1) == 1 {
					serveSSH(ctx, "vault", dir, "append", sess.RawCommand(), sess, dropManifestAck{sess, dir})
					sess.Exit(1)
					return
				}
				// Both roles can read the exact bytes. Only append can sync.
				role := scenario
				if scenario == "missing inherited chunk" {
					role = "append"
					if err := os.Rename(filepath.Join(dir, "chunks"), filepath.Join(dir, "lost")); err != nil {
						t.Error(err)
					}
				}
				var requests bytes.Buffer
				err := serveSSH(ctx, "vault", dir, role, sess.RawCommand(), io.TeeReader(sess, &requests), sess)
				if !strings.Contains(requests.String(), "\nsync\n") || strings.Contains(requests.String(), "put ") {
					t.Errorf("unexpected reconciliation: %q", requests.String())
				}
				if err != nil {
					sess.Exit(1)
				}
			})
			var confirmed string
			opts.Slot++
			cut := time.Now().UTC()
			opts.Live = &LivePublication{CapturedAt: func() time.Time { return cut }, BeforePublish: func(context.Context, Info) error { return nil },
				Confirmed: func(_ time.Time, hashes map[string]string) {
					if !digestPattern.MatchString(hashes["rootfs"]) || confirmed != "" {
						t.Fatal("missing or duplicate reconciled index", hashes)
					}
					confirmed = hashes["rootfs"]
				}}
			i, err := s.CreateHASeries(ctx, "vm", s.storeID, opts, func(_ Info, _ SaveDisk, w *DeltaWriter) (json.RawMessage, error) {
				if w.Parents["rootfs"] != base.ID {
					t.Fatal("missing baseline")
				}
				if err := w.Begin("rootfs", 512, true); err != nil {
					return nil, err
				}
				if scenario == "append" {
					return json.RawMessage(deltaMeta), w.Write("rootfs", 0, 512, bytes.NewReader(bytes.Repeat([]byte{1}, 512)))
				}
				return json.RawMessage(deltaMeta), nil
			})
			if sessions.Load() != 2 || i.ID == "" {
				t.Fatal(sessions.Load(), i, err)
			}
			if scenario != "append" {
				if i.SourceBytes != 0 || confirmed != "" || !errors.Is(err, ErrPublishUnknown) {
					t.Fatal(i, confirmed, err)
				}
				return
			}
			indexHash := func(id string) string {
				data, err := os.ReadFile(filepath.Join(dir, indexKey(id, "rootfs")))
				if err != nil {
					t.Fatal(err)
				}
				return fmt.Sprintf("%x", sha256.Sum256(data))
			}
			if err != nil || i.SourceBytes != 512 || confirmed != indexHash(i.ID) || confirmed == indexHash(base.ID) {
				t.Fatal(i, confirmed, err)
			}
		})
	}
}

func checkLivePutDeadline(t *testing.T, s, local *Store) error {
	t.Helper()
	if !s.Remote() || local.Remote() {
		t.Fatalf("remote classification: %T=%t, directory=%t", s.objects, s.Remote(), local.Remote())
	}
	// The encrypted chunk exceeds the initial send burst. It must obtain
	// more credit before the server can receive the complete PUT.
	scheduler, err := transfer.New(transfer.Limits{Rates: [4]int64{transfer.Send: 400}}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var sent atomic.Int64
	budget := scheduler.Budget
	start := time.Now()
	budget.Acquire = func(ctx context.Context, r transfer.Request) (time.Time, error) {
		issued, err := scheduler.Acquire(ctx, r)
		if err == nil && r.Direction == transfer.Send {
			if n := sent.Add(int64(r.Bytes)); n > 40+issued.Sub(start).Nanoseconds()*400/int64(time.Second) {
				t.Errorf("granted %d bytes after %s at 400 B/s", n, issued.Sub(start))
			}
		}
		return issued, err
	}
	ctx, cancel := context.WithTimeout(budget.Context(t.Context(), "live"), 500*time.Millisecond)
	defer cancel()
	opts := CreateOptions{Live: &LivePublication{CapturedAt: time.Now, BeforePublish: func(context.Context, Info) error {
		t.Error("reached publication gate after stalled PUT")
		return nil
	}}}
	i, err := s.CreateFullSeries(ctx, "vm", s.storeID, opts, liveDisk)
	if sent.Load() <= 40 || !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrPublishUnknown) || i.ID != "" {
		t.Fatalf("send bytes=%d, generation=%q, err=%v", sent.Load(), i.ID, err)
	}
	if ids, err := local.manifestIDs(t.Context()); err != nil || len(ids) != 0 {
		t.Fatal(ids, err)
	}
	return err
}

func TestLiveSSHPutDeadline(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	cfg := Config{Directory: dir, EncryptionKey: base64.StdEncoding.EncodeToString(make([]byte, 32))}
	local, err := Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	cfg.StoreID, err = local.Initialize(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	s, err := Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	s.objects = testSSHClient(t, func(sess gssh.Session) {
		defer close(done)
		var requests bytes.Buffer
		blocked := false
		ctx := transfer.WithGrant(sess.Context(), func(ctx context.Context, r transfer.Request) error {
			if r.Direction == transfer.Write {
				blocked = true
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(3 * time.Second):
					t.Error("SSH PUT outlived deadline")
				}
			}
			return nil
		}, "vault")
		serveSSH(ctx, "vault", dir, "append", sess.RawCommand(), io.TeeReader(sess, &requests), sess)
		if !blocked || !strings.Contains(requests.String(), "\nput chunks/") {
			t.Error("no blocked SSH chunk PUT")
		}
	})
	checkLivePutDeadline(t, s, local)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("SSH session still active")
	}
	if _, err := local.List(t.Context(), "vm"); err != nil {
		t.Fatal("SSH directory lock not released", err)
	}
}

func TestLiveS3ManifestResponse(t *testing.T) {
	for _, outcome := range []string{"visible", "missing", "chunk deadline"} {
		t.Run(outcome, func(t *testing.T) {
			ctx := t.Context()
			key := base64.StdEncoding.EncodeToString(make([]byte, 32))
			local, err := Open(Config{Directory: t.TempDir(), EncryptionKey: key})
			if err != nil {
				t.Fatal(err)
			}
			id, err := local.Initialize(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var locked atomic.Bool
			var writes, reads atomic.Int32
			canceled := make(chan struct{}, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				k := strings.TrimPrefix(r.URL.Path, "/bucket/")
				if k == lockKey && r.Method == "DELETE" {
					locked.Store(false)
					w.WriteHeader(http.StatusNoContent)
					return
				}
				if k == lockKey && r.Method == "PUT" {
					if locked.Swap(true) {
						w.WriteHeader(412)
						io.WriteString(w, "<Error><Code>PreconditionFailed</Code></Error>")
					}
					return
				}
				manifest := strings.HasPrefix(k, "manifests/")
				switch r.Method {
				case "PUT":
					var src io.Reader = r.Body
					if r.Header.Get("X-Amz-Decoded-Content-Length") != "" {
						src = httputil.NewChunkedReader(src)
					}
					b, err := io.ReadAll(src)
					if outcome == "chunk deadline" && strings.HasPrefix(k, "chunks/") && err == nil {
						io.Copy(io.Discard, r.Body)
						select {
						case <-r.Context().Done():
							canceled <- struct{}{}
						case <-time.After(3 * time.Second):
							t.Error("S3 PUT outlived deadline")
						}
						return
					}
					if err == nil && (!manifest || outcome == "visible") {
						err = local.Put(ctx, k, b)
					}
					if err != nil {
						t.Error(err)
					}
					if manifest {
						writes.Add(1)
						panic(http.ErrAbortHandler) // lose the response after receiving the entire PUT
					}
				case "GET", "HEAD":
					if manifest && r.Method == "GET" {
						reads.Add(1)
					}
					b, err := local.Get(ctx, k, maxVMManifest)
					if errors.Is(err, os.ErrNotExist) {
						w.WriteHeader(404)
						io.WriteString(w, "<Error><Code>NoSuchKey</Code></Error>")
						return
					}
					if err != nil {
						t.Error(err)
					}
					w.Header().Set("Last-Modified", "Mon, 02 Jan 2006 15:04:05 GMT")
					w.Write(b)
				default:
					t.Errorf("unexpected request: %s %s", r.Method, k)
					w.WriteHeader(400)
				}
			}))
			defer server.Close()
			s, err := Open(Config{Endpoint: server.URL, Region: "us-east-1", Bucket: "bucket", AccessKey: "access", SecretKey: "secret", EncryptionKey: key, StoreID: id})
			if err != nil {
				t.Fatal(err)
			}
			if outcome == "chunk deadline" {
				err := checkLivePutDeadline(t, s, local)
				select {
				case <-canceled:
				case <-time.After(time.Second):
					t.Fatal("S3 chunk PUT not canceled")
				}
				if writes.Load() != 0 || !locked.Load() || !errors.Is(err, ErrUnlock) || !strings.Contains(err.Error(), "manual recovery") {
					t.Fatal("expected no publication and retained S3 lock", writes.Load(), locked.Load(), err)
				}
				return
			}
			opts := CreateOptions{Live: &LivePublication{CapturedAt: time.Now, BeforePublish: func(context.Context, Info) error { return nil }}}
			i, err := s.CreateFullSeries(ctx, "vm", id, opts, liveDisk)
			if i.ID == "" || writes.Load() != 1 || reads.Load() != 1 || !locked.Load() || !errors.Is(err, ErrUnlock) || errors.Is(err, ErrPublishUnknown) != (outcome == "missing") {
				t.Fatal(i, writes.Load(), reads.Load(), locked.Load(), err)
			}
		})
	}
}

func TestLivePublicationGate(t *testing.T) {
	for _, test := range []string{"zero time", "future time", "store changed", "denied", "canceled", "readback failed"} {
		t.Run(test, func(t *testing.T) {
			s := liveStore(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			at := time.Now()
			switch test {
			case "zero time":
				at = time.Time{}
			case "future time":
				at = at.Add(time.Hour)
			case "readback failed":
				s.objects = lostManifestReadback{s.objects.(*directoryObjects)}
			}
			denied := errors.New("owner changed")
			var gated string
			opts := CreateOptions{Live: &LivePublication{
				CapturedAt: func() time.Time { return at },
				BeforePublish: func(_ context.Context, i Info) error {
					gated = i.ID
					switch test {
					case "denied":
						return denied
					case "canceled":
						cancel()
					case "readback failed":
					default:
						t.Fatal("gate called for invalid capture")
					}
					return nil
				},
			}}
			i, err := s.CreateFullSeries(ctx, "vm", s.storeID, opts, func(i Info, save SaveDisk) (json.RawMessage, error) {
				if test == "store changed" {
					if err := s.Put(ctx, identityKey, []byte(uuid.NewString())); err != nil {
						t.Fatal(err)
					}
				}
				return liveDisk(i, save)
			})
			if test == "readback failed" {
				if !errors.Is(err, ErrPublishUnknown) || !errors.Is(err, io.ErrUnexpectedEOF) || i.ID == "" || i.ID != gated {
					t.Fatal(i, err)
				}
				return
			}
			ids, listErr := s.manifestIDs(t.Context())
			if err == nil || errors.Is(err, ErrPublishUnknown) || i.ID != "" || listErr != nil || len(ids) != 0 ||
				test == "denied" && !errors.Is(err, denied) || test == "canceled" && !errors.Is(err, context.Canceled) {
				t.Fatal(i, err, ids, listErr)
			}
		})
	}
}
