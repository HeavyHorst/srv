package offsite

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

func TestLargeObjectSizeHint(t *testing.T) {
	const limit = 3 * chunkSize
	data := strings.Repeat("a", limit)
	if b, err := readObject(strings.NewReader(data+"x"), limit, limit); !errors.Is(err, errOversize) || b != nil {
		t.Fatal("accepted trailing byte", err)
	}
	if b, err := readObject(strings.NewReader(data[:limit-1]), limit, limit); err != nil || len(b) != limit-1 {
		t.Fatal("padded short object", len(b), err)
	}
}

func checkObjectLock(t *testing.T, c Config) {
	t.Helper()
	a, err := openObjects(c)
	if err != nil {
		t.Fatal(err)
	}
	b, err := openObjects(c)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	unlock, err := a.Lock(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Lock(ctx); err == nil {
		t.Fatal("second client acquired a live lock")
	}
	cancel()
	if err := unlock(); err != nil {
		t.Fatal(err)
	}
	release, err := b.Lock(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
}

type interruptedUnlink struct{ *failedShardSync }

func (d interruptedUnlink) Delete(ctx context.Context, key string) error {
	if !strings.HasPrefix(key, "parts/") {
		return d.directoryObjects.Delete(ctx, key)
	}
	// Interrupt the final unlink before its shard directory is synced.
	if err := d.root.Remove(key); err != nil {
		return err
	}
	return d.writeErr
}

func TestEmptyPurgeRetryFencesInterruptedUnlink(t *testing.T) {
	s, err := Open(Config{Directory: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	vm := legacyImage(t, s, make([]byte, 512))
	d := &failedShardSync{s.objects.(*directoryObjects), errors.New("unlink sync"), errors.New("filesystem sync")}
	s.objects = interruptedUnlink{d}
	if _, err := s.Purge(t.Context(), vm.InstanceID, false); !errors.Is(err, d.writeErr) {
		t.Fatalf("expected interrupted unlink: %v", err)
	}
	if _, err := s.Purge(t.Context(), vm.InstanceID, true); err != nil {
		t.Fatalf("dry run attempted a sync: %v", err)
	}
	r, err := s.Purge(t.Context(), vm.InstanceID, false)
	if !errors.Is(err, d.fenceErr) || len(r.Expired) != 0 || r.Indexes != 0 || r.Chunks != 0 {
		t.Fatalf("empty retry did not fence prior deletion: %+v, %v", r, err)
	}
	s.objects = d.directoryObjects
	if _, err := s.Purge(t.Context(), vm.InstanceID, false); err != nil {
		t.Fatal(err)
	}
}

func TestVacuumInterruptedDirectoryUpload(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(Config{Directory: dir})
	if err != nil {
		t.Fatal(err)
	}
	generation(t, s, "demo", make([]byte, 512))
	tmp := filepath.Join(dir, tempPrefix+rand.Text())
	keep := filepath.Join(dir, tempPrefix+"other")
	link := filepath.Join(dir, tempPrefix+rand.Text())
	for _, name := range []string{tmp, keep} {
		if err := os.WriteFile(name, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(keep, link); err != nil {
		t.Fatal(err)
	}
	for _, dry := range []bool{true, false} {
		if _, err := s.Vacuum(t.Context(), 7, dry, validateFixture); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(tmp); dry && err != nil || !dry && !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("dry run %t: %v", dry, err)
		}
		if _, err := os.Stat(link); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDirectoryObjects(t *testing.T) {
	c := Config{Directory: filepath.Join(t.TempDir(), "store")}
	checkObjectLock(t, c)
	o, err := openObjects(c)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	const k = "chunks/aa/abc"
	if keys, err := o.List(ctx, "chunks/"); err != nil || len(keys) != 0 {
		t.Fatalf("list empty: %v, %v", keys, err)
	}
	for _, key := range []string{k, "chunks-other/a", "manifest"} {
		if err := o.Put(ctx, key, []byte("abc")); err != nil {
			t.Fatal(err)
		}
	}
	if keys, err := o.List(ctx, "chunks/"); err != nil || !slices.Equal(keys, []string{k}) {
		t.Fatalf("list: %v, %v", keys, err)
	}
	if b, err := o.Get(ctx, k, 2); err == nil || b != nil {
		t.Fatalf("oversized object: %q, %v", b, err)
	}
	f, err := os.Open(filepath.Join(c.Directory, k))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := o.Put(ctx, k, []byte("xyz")); err != nil {
		t.Fatal(err)
	}
	if b, err := io.ReadAll(f); err != nil || string(b) != "abc" {
		t.Fatalf("replacement changed open file: %q, %v", b, err)
	}
	if b, err := o.Get(ctx, k, 3); err != nil || string(b) != "xyz" {
		t.Fatalf("get: %q, %v", b, err)
	}
	if err := o.Delete(ctx, k); err != nil {
		t.Fatal(err)
	}
	if ok, err := o.Has(ctx, k); err != nil || ok {
		t.Fatalf("has after delete: %v, %v", ok, err)
	}
	if _, err := o.Get(ctx, k, 3); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing: %v", err)
	}
}

func TestChunkBatchWritebackFailure(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(Config{Directory: dir})
	if err != nil {
		t.Fatal(err)
	}
	d := s.objects.(*directoryObjects)
	ctx := t.Context()
	unlock, err := d.Lock(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := unlock(); err != nil {
			t.Error(err)
		}
	}()
	for i := range chunkBatch + 1 {
		if err := d.Put(ctx, fmt.Sprintf("chunks/ab/%d", i), []byte{byte(i)}); err != nil {
			t.Fatal(err)
		}
	}
	key := fmt.Sprintf("chunks/ab/%d", chunkBatch)
	if b, err := d.Get(ctx, key, 1); err != nil || len(b) != 1 || b[0] != chunkBatch {
		t.Fatalf("pending chunk: %x %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(dir, key)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("unsynced chunk visible by digest: %v", err)
	}
	// Force syncfs to fail without dropping the real flock.
	closed, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := closed.Close(); err != nil {
		t.Fatal(err)
	}
	lock := d.lock
	d.lock = closed
	err = d.syncFiles()
	d.lock = lock
	if err == nil {
		t.Fatal("ignored writeback failure")
	}
	if err := d.syncFiles(); err != nil {
		t.Fatal(err)
	}
	if ok, err := d.Has(ctx, key); err != nil || ok {
		t.Fatalf("failed chunk reused on retry: %v %v", ok, err)
	}
	if keys, err := d.List(ctx, "chunks/"); err != nil || len(keys) != chunkBatch {
		t.Fatalf("lost successful batch: %d %v", len(keys), err)
	}
}

func TestObjectPaths(t *testing.T) {
	dir := t.TempDir()
	o, err := openObjects(Config{Directory: dir})
	if err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "file"), []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	for _, k := range []string{"", ".", ".lock", "../file", "x/../file", "x//file", "/file", `x\file`, "link/file"} {
		if err := o.Put(ctx, k, nil); err == nil {
			t.Errorf("put accepted %q", k)
		}
		if _, err := o.Get(ctx, k, 10); err == nil || errors.Is(err, fs.ErrNotExist) {
			t.Errorf("get %q: %v", k, err)
		}
		if err := o.Delete(ctx, k); err == nil {
			t.Errorf("delete accepted %q", k)
		}
	}
	for _, p := range []string{"../", "/", "chunks", "link/"} {
		if _, err := o.List(ctx, p); err == nil {
			t.Errorf("list accepted %q", p)
		}
	}
}

func TestS3Objects(t *testing.T) {
	var locked atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "" || r.Header.Get("X-Amz-Security-Token") != "session" {
			t.Error("missing signed session credentials")
		}
		switch r.Method + " " + r.URL.Path {
		case "PUT /bucket/repo/.lock":
			if r.Header.Get("If-None-Match") != "*" {
				t.Error("unconditional lock write")
			}
			if locked.Swap(true) {
				w.WriteHeader(412)
				fmt.Fprint(w, "<Error><Code>PreconditionFailed</Code></Error>")
			}
		case "DELETE /bucket/repo/.lock":
			locked.Store(false)
			w.WriteHeader(204)
		case "GET /bucket/":
			if r.URL.Query().Get("prefix") != "repo/chunks/" {
				t.Errorf("wrong prefix: %s", r.URL)
			}
			fmt.Fprint(w, "<ListBucketResult><Contents><Key>repo/chunks/ab/c</Key></Contents></ListBucketResult>")
		case "GET /bucket/repo/chunks/ab/c":
			w.Header().Set("Last-Modified", "Mon, 02 Jan 2006 15:04:05 GMT")
			fmt.Fprint(w, "abc")
		case "GET /bucket/repo/missing", "HEAD /bucket/repo/missing":
			w.WriteHeader(404)
			fmt.Fprint(w, "<Error><Code>NoSuchKey</Code></Error>")
		case "HEAD /bucket/repo/denied":
			w.WriteHeader(403)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			w.WriteHeader(400)
		}
	}))
	defer server.Close()
	c := Config{Endpoint: server.URL, Region: "us-east-1", Bucket: "bucket", Prefix: "repo/", AccessKey: "access", SecretKey: "secret", SessionToken: "session"}
	checkObjectLock(t, c)
	o, err := openObjects(c)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if keys, err := o.List(ctx, "chunks/"); err != nil || !slices.Equal(keys, []string{"chunks/ab/c"}) {
		t.Fatalf("list: %v, %v", keys, err)
	}
	if b, err := o.Get(ctx, "chunks/ab/c", 3); err != nil || string(b) != "abc" {
		t.Fatalf("get: %q, %v", b, err)
	}
	if _, err := o.Get(ctx, "missing", 3); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing: %v", err)
	}
	if ok, err := o.Has(ctx, "missing"); err != nil || ok {
		t.Fatalf("missing: %v, %v", ok, err)
	}
	if _, err := o.Has(ctx, "denied"); err == nil {
		t.Fatal("permission failure treated as missing")
	}
	c.Endpoint = "storage.example.org"
	tlsStore, err := openObjects(c)
	if err != nil || tlsStore.(*s3Objects).client.EndpointURL().Scheme != "https" {
		t.Fatalf("expected TLS by default: %v", err)
	}
	c.Prefix = "../other"
	if _, err := openObjects(c); err == nil {
		t.Fatal("accepted invalid prefix")
	}
}

func TestS3MutationOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name, method string
		status       int
	}{
		{"late manifest", "PUT", 0},
		{"late delete", "DELETE", 0},
		{"server error", "PUT", 503},
		{"cancelled", "DELETE", 499},
		{"access denied", "PUT", 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var locked atomic.Bool
			var exists atomic.Bool
			exists.Store(tc.method == "DELETE")
			commit := make(chan struct{})
			settled := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "PUT /bucket/.lock":
					if locked.Swap(true) {
						w.WriteHeader(412)
						fmt.Fprint(w, "<Error><Code>PreconditionFailed</Code></Error>")
					}
				case "DELETE /bucket/.lock":
					locked.Store(false)
					w.WriteHeader(204)
				case tc.method + " /bucket/manifests/test":
					if _, err := io.Copy(io.Discard, r.Body); err != nil {
						t.Error(err)
					}
					switch tc.status {
					case 0:
						// The server accepted the request but loses the connection
						// before committing it. Hold the commit until after unlock.
						defer close(settled)
						conn, _, err := http.NewResponseController(w).Hijack()
						if err != nil {
							t.Error(err)
							return
						}
						conn.Close()
						select {
						case <-commit:
							exists.Store(r.Method == "PUT")
						case <-ctx.Done():
						}
					case 499:
						cancel()
						<-r.Context().Done()
					default:
						w.WriteHeader(tc.status)
						fmt.Fprint(w, "<Error><Code>Rejected</Code></Error>")
					}
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
					w.WriteHeader(400)
				}
			}))
			defer server.Close()
			c := Config{Endpoint: server.URL, Region: "us-east-1", Bucket: "bucket", AccessKey: "access", SecretKey: "secret"}
			o, err := openObjects(c)
			if err != nil {
				t.Fatal(err)
			}
			unlock, err := o.Lock(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if tc.method == "PUT" {
				err = o.Put(ctx, "manifests/test", []byte("data"))
			} else {
				err = o.Delete(ctx, "manifests/test")
			}
			if err == nil {
				t.Fatal("expected mutation failure")
			}
			err = unlock()
			if tc.status == 403 {
				if err != nil || locked.Load() {
					t.Fatalf("definite rejection held the lock: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "manual recovery") || !locked.Load() {
				t.Fatalf("expected retained lock and recovery instructions: %v", err)
			}
			other, err := openObjects(c)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := other.Lock(t.Context()); err == nil {
				t.Fatal("another client acquired the lock before the mutation settled")
			}
			if tc.status == 0 {
				close(commit)
				<-settled
				if exists.Load() != (tc.method == "PUT") || !locked.Load() {
					t.Fatal("late mutation did not commit under the retained lock")
				}
			}
		})
	}
}

func TestS3LockRequiresConditionalWrites(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "PUT" || r.URL.Path != "/bucket/.lock" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
		}
		w.WriteHeader(200) // Ignore If-None-Match even when the key exists.
	}))
	defer server.Close()
	o, err := openObjects(Config{Endpoint: server.URL, Region: "us-east-1", Bucket: "bucket", AccessKey: "access", SecretKey: "secret"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := o.Lock(t.Context()); err == nil || !strings.Contains(err.Error(), "ignored If-None-Match") {
		t.Fatalf("expected conditional write enforcement failure, got %v", err)
	}
}
