package offsite

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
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
			opts := CreateOptions{SeriesID: uuid.NewString(), Slot: tc.slot, PolicyHash: "daily", Incremental: true, ImageMode: "delta"}
			opts.Live = &LivePublication{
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
			if i != approved || i.ID == "" || d.writes != 1 {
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
	if _, err := os.Stat(filepath.Join(w.dir, "manifests")); err == nil {
		return 0, io.ErrClosedPipe
	}
	return w.Writer.Write(p)
}

func TestLiveSSHManifestReconnect(t *testing.T) {
	for _, role := range []string{"append", "read"} {
		t.Run(role, func(t *testing.T) {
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
			var sessions atomic.Int32
			s.objects = testSSHClient(t, func(sess gssh.Session) {
				if sessions.Add(1) == 1 {
					serveSSH(ctx, "vault", dir, "append", sess.RawCommand(), sess, dropManifestAck{sess, dir})
					sess.Exit(1)
					return
				}
				// Both roles can read the exact bytes. Only append can sync.
				var requests bytes.Buffer
				err := serveSSH(ctx, "vault", dir, role, sess.RawCommand(), io.TeeReader(sess, &requests), sess)
				if !strings.Contains(requests.String(), "\nsync\n") || strings.Contains(requests.String(), "put ") {
					t.Errorf("unexpected reconciliation: %q", requests.String())
				}
				if err != nil {
					sess.Exit(1)
				}
			})
			opts := CreateOptions{Live: &LivePublication{CapturedAt: time.Now, BeforePublish: func(context.Context, Info) error { return nil }}}
			i, err := s.CreateFullSeries(ctx, "vm", s.storeID, opts, liveDisk)
			if sessions.Load() != 2 || i.ID == "" || role == "append" && err != nil || role == "read" && !errors.Is(err, ErrPublishUnknown) {
				t.Fatal(sessions.Load(), i, err)
			}
		})
	}
}

func TestLiveS3ManifestResponse(t *testing.T) {
	for _, outcome := range []string{"visible", "missing"} {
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
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				k := strings.TrimPrefix(r.URL.Path, "/bucket/")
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
