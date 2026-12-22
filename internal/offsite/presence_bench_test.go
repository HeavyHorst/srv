package offsite

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/folbricht/desync"
)

// Serve a real v2 index, but only metadata for its synthetic 1 MiB chunks.
func presenceFixture(t testing.TB, count, distinct int, delay time.Duration, missing int) (*Store, manifest, *atomic.Int64) {
	t.Helper()
	idx := newIndex()
	for i := range count {
		id := sha256.Sum256(fmt.Append(nil, i%distinct))
		idx.Chunks = append(idx.Chunks, desync.IndexChunk{ID: id, Start: uint64(i) * chunkSize, Size: chunkSize})
	}
	var buf bytes.Buffer
	if _, err := idx.WriteTo(&buf); err != nil {
		t.Fatal(err)
	}
	size := int64(count) * chunkSize
	blocks := make([]byte, blockBytes(size))
	digest, err := blockDigest("rootfs", size, blocks)
	if err != nil {
		t.Fatal(err)
	}
	buf.Write(blocks)
	m := manifest{Info: Info{ID: "bench"}, Version: 2, Disks: map[string]disk{"rootfs": {
		Size: size, IndexHash: fmt.Sprintf("%x", sha256.Sum256(buf.Bytes())), BlockDigest: digest,
	}}}
	index := "/bucket/" + indexKey(m.ID, "rootfs")
	present := map[string]bool{index: true}
	var heads atomic.Int64
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(delay)
		w.Header().Set("Last-Modified", "Mon, 02 Jan 2006 15:04:05 GMT")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == index:
			w.Write(buf.Bytes())
		case r.Method == http.MethodHead:
			heads.Add(1)
			if !present[r.URL.Path] {
				w.WriteHeader(http.StatusNotFound)
			}
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(server.Close)
	s, err := Open(Config{Endpoint: "http://" + server.Listener.Addr().String(), Bucket: "bucket", Region: "us-east-1",
		AccessKey: "access", SecretKey: "secret", EncryptionKey: base64.StdEncoding.EncodeToString(make([]byte, 32))})
	if err != nil {
		t.Fatal(err)
	}
	for i, c := range idx.Chunks[:distinct] {
		if i != missing {
			present["/bucket/"+s.chunkKey(c.ID)] = true
		}
	}
	server.Start()
	return s, m, &heads
}

// GOMAXPROCS=2 go test ./internal/offsite -run '^$' -bench '^BenchmarkS3Presence$' -benchtime=1x -benchmem
func BenchmarkS3Presence(b *testing.B) {
	const dense = 100 << 30 / chunkSize
	for _, tc := range []struct {
		name            string
		count, distinct int
		delay           time.Duration
	}{
		{"100GiB/distinct", dense, dense, 0},
		{"100GiB/cycle512", dense, 512, 0},
		{"2GiB/20ms/distinct", 2048, 2048, 20 * time.Millisecond},
		{"2GiB/20ms/cycle512", 2048, 512, 20 * time.Millisecond},
	} {
		b.Run(tc.name, func(b *testing.B) {
			s, m, heads := presenceFixture(b, tc.count, tc.distinct, tc.delay, -1)
			for b.Loop() {
				if err := s.checkPresence(b.Context(), m); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(heads.Load())/float64(b.N), "HEADs/op")
		})
	}
}

func TestS3PresenceDedupPerCheck(t *testing.T) {
	s, m, heads := presenceFixture(t, 4*presenceBatch, 2*presenceBatch, 0, -1)
	for range 2 {
		if err := s.checkPresence(t.Context(), m); err != nil {
			t.Fatal(err)
		}
		if got := heads.Swap(0); got != 2*presenceBatch+1 {
			t.Fatalf("got %d HEADs, want one per distinct chunk plus the index", got)
		}
	}
}

func TestS3PresenceMissingAfterWindow(t *testing.T) {
	s, m, _ := presenceFixture(t, dedupWindow+1, dedupWindow+1, 0, dedupWindow)
	missing := s.chunkKey(sha256.Sum256(fmt.Append(nil, dedupWindow)))
	if err := s.checkPresence(t.Context(), m); err == nil || !strings.Contains(err.Error(), "missing backup object "+missing) {
		t.Fatalf("missing final chunk: %v", err)
	}
}
