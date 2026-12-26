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
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/folbricht/desync"
	"github.com/google/uuid"

	"srv/internal/diskhash"
)

func TestDeltaIndependentGeneration(t *testing.T) {
	ctx := t.Context()
	s, err := Open(Config{Directory: t.TempDir(), EncryptionKey: base64.StdEncoding.EncodeToString(make([]byte, 32))})
	if err != nil {
		t.Fatal(err)
	}
	const block = diskhash.BlockSize
	root := bytes.Repeat([]byte{7}, 2*block+512)
	db := bytes.Repeat([]byte{3}, 512)
	opts := CreateOptions{SeriesID: uuid.NewString(), Incremental: true, PolicyHash: "daily"}
	meta := json.RawMessage(fmt.Sprintf(`{"instance":{"name":"vm","id":%q,"rootfs_size_bytes":%d},"volumes":[{"id":"db","size_bytes":512}]}`, uuid.NewString(), len(root)))
	create := func(parent string, changed bool) Info {
		t.Helper()
		var id string
		i, err := s.CreateSeries(ctx, "vm", opts, func(_ SaveDisk, w *DeltaWriter) (json.RawMessage, error) {
			id = w.Generation
			for _, key := range []string{"rootfs", "volume-db"} {
				if w.Parents[key] != parent {
					t.Fatalf("parent for %s: got %q, want %q", key, w.Parents[key], parent)
				}
				data := root
				if key == "volume-db" {
					data = db
				}
				if err := w.Begin(key, int64(len(data)), parent != ""); err != nil {
					return nil, err
				}
				if parent == "" {
					if err := w.Write(key, 0, int64(len(data)), bytes.NewReader(data)); err != nil {
						return nil, err
					}
				} else if changed && key == "rootfs" {
					for _, off := range []int64{0, 2 * block} {
						if err := w.Write(key, off, min(block, int64(len(data))-off), bytes.NewReader(data[off:])); err != nil {
							return nil, err
						}
					}
				}
			}
			return meta, nil
		})
		if err != nil || id != i.ID || i.Series() != opts.SeriesID || i.PolicyHash != opts.PolicyHash {
			t.Fatal(i, err)
		}
		return i
	}
	first := create("", false)
	if first.SourceBytes != int64(len(root)+len(db)) || first.Fallback == "" {
		t.Fatal(first)
	}
	clear(root[:block])
	root[len(root)-1]++
	second := create(first.ID, true)
	if second.SourceBytes != block+512 || second.UploadedBytes == 0 || second.Fallback != "" {
		t.Fatal(second)
	}
	third := create(second.ID, false)
	if third.SourceBytes != 0 || third.UploadedBytes != 0 {
		t.Fatal(third)
	}
	m, err := s.read(ctx, third.ID)
	if err != nil || m.Version != 2 || m.Disks["rootfs"].FullReadAt != first.CreatedAt.Unix() {
		t.Fatal(m, err)
	}
	for _, i := range []Info{first, second} {
		for _, key := range []string{manifestKey(i.ID), indexKey(i.ID, "rootfs"), indexKey(i.ID, "volume-db")} {
			if err := s.Delete(ctx, key); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := s.RestoreTest(ctx, third.ID, validateFixture); err != nil {
		t.Fatal(err)
	}
	if err := s.Restore(ctx, third.ID, func(_ json.RawMessage, extract func(string, int64, io.Writer) error) error {
		for key, data := range map[string][]byte{"rootfs": root, "volume-db": db} {
			var got bytes.Buffer
			if err := extract(key, int64(len(data)), &got); err != nil {
				return err
			}
			if !bytes.Equal(got.Bytes(), data) {
				t.Fatalf("restored %s differs", key)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	root[block]++
	if err := m.Disks["rootfs"].checkReadback(ctx, "rootfs", bytes.NewReader(root)); err == nil {
		t.Fatal("accepted corrupt temporary file")
	}
	if err := s.Put(ctx, s.chunkKey(desync.Digest.Sum(db)), []byte("bad")); err != nil {
		t.Fatal(err)
	}
	if err := s.Verify(ctx, third.ID, validateFixture); err == nil {
		t.Fatal("accepted corrupt inherited chunk")
	}
}

const deltaMeta = `{"instance":{"name":"vm","id":"01d5dbaf-90a3-43c5-a3c3-431590e772fd","rootfs_size_bytes":512}}`

func TestImageModeLimits(t *testing.T) {
	const classic = maxIndexChunks * chunkSize
	if FitsIndex(0, false) || FitsIndex(-1, true) || FitsIndex(1<<63-1, true) ||
		!FitsIndex(classic, false) || FitsIndex(classic+1, false) || FitsIndex(classic, true) || !FitsIndex(5<<40, true) {
		t.Fatal("incorrect index limits")
	}
	for _, mode := range []string{"parts", "full", "delta", "other"} {
		cfg := Config{Directory: t.TempDir()}
		if err := json.Unmarshal([]byte(fmt.Sprintf(`{"image_mode":%q}`, mode)), &cfg); err != nil || cfg.ImageMode != mode {
			t.Fatal(cfg.ImageMode, err)
		}
		if _, err := Open(cfg); (err == nil) != (mode == "full") {
			t.Fatalf("image_mode %q without store ID: %v", mode, err)
		}
	}
	for raw, want := range map[string]CreateOptions{
		`{}`:                     {ImageMode: "full"},
		`{"store_id":"managed"}`: {ImageMode: "delta", Incremental: true},
		`{"store_id":"managed","incremental":false}`: {ImageMode: "delta"},
		`{"store_id":"managed","image_mode":"full"}`: {ImageMode: "full", Incremental: true},
	} {
		var cfg Config
		if err := json.Unmarshal([]byte(raw), &cfg); err != nil || !reflect.DeepEqual(cfg.CaptureOptions(), want) {
			t.Fatal(raw, cfg.CaptureOptions(), err)
		}
	}
}

func TestMixedDiskFormats(t *testing.T) {
	ctx := t.Context()
	cfg := Config{Directory: t.TempDir(), DumpCommand: []string{"/bin/echo", "dump"}}
	s, err := Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	cfg.StoreID, err = s.Initialize(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ImageMode = "delta"
	s, err = Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	const size = diskhash.BlockSize + 512
	data := make([]byte, size)
	for i := range data {
		data[i] = byte(i / chunkSize)
	}
	stream := func(_ context.Context, dst io.Writer) error { _, err := dst.Write(data); return err }
	meta := json.RawMessage(fmt.Sprintf(`{"instance":{"name":"vm","id":%q,"rootfs_size_bytes":%d},"volumes":[{"id":"db","size_bytes":%d},{"id":"old","size_bytes":%d}]}`, uuid.NewString(), size, size, size))
	opts := CreateOptions{SeriesID: uuid.NewString(), ImageMode: cfg.ImageMode}
	i, err := s.CreateSeries(ctx, "vm", opts, func(save SaveDisk, w *DeltaWriter) (json.RawMessage, error) {
		if w == nil {
			t.Fatal("image delta requires a writer even without thin incremental")
		}
		if err := w.Begin("rootfs", size, false); err != nil {
			return nil, err
		}
		r := bytes.NewReader(append(data, 1))
		if err := w.Write("rootfs", 0, size, r); err != nil {
			return nil, err
		}
		if r.Len() != 1 {
			t.Fatal("read beyond range")
		}
		uploaded := w.m.UploadedBytes
		if err := save("volume-db", size, stream); err != nil {
			return nil, err
		}
		if w.m.UploadedBytes != uploaded {
			t.Fatal("identical classic disk uploaded new chunks")
		}
		return meta, w.legacyParts("volume-old", size, stream)
	})
	if err != nil || i.SourceBytes != 3*size+5 || i.SizeBytes != i.SourceBytes {
		t.Fatal(i, err)
	}
	m, err := s.read(ctx, i.ID)
	if err != nil {
		t.Fatal(err)
	}
	// Golden checksums from the separate v1 and v2 writers.
	if m.Disks["rootfs"].IndexHash != "290f0f809a1245d2b24319f857c680427f61b86f2d19c45fd1b2d7c428a2a9df" ||
		m.Disks["volume-db"].IndexHash != "e80626afe7def8ea1272094338388d6e302db5157b18d374b56cc78feb11da40" ||
		m.Disks["volume-db"].Hash != m.Disks["volume-old"].Hash || len(m.Disks["volume-old"].Parts) != 1 {
		t.Fatal(m.Disks)
	}
	var dump bytes.Buffer
	if err := s.ExtractDump(ctx, i.ID, &dump); err != nil || dump.String() != "dump\n" {
		t.Fatal(dump.String(), err)
	}
	if err := s.Restore(ctx, i.ID, func(_ json.RawMessage, load func(string, int64, io.Writer) error) error {
		for _, id := range []string{"rootfs", "volume-db", "volume-old"} {
			var got bytes.Buffer
			if err := load(id, size, &got); err != nil || !bytes.Equal(got.Bytes(), data) {
				t.Fatalf("restore %s: %v", id, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	_, err = s.CreateSeries(ctx, "vm", opts, func(save SaveDisk, w *DeltaWriter) (json.RawMessage, error) {
		if w.Parents["rootfs"] != i.ID {
			t.Fatal("missing image parent")
		}
		return nil, io.ErrUnexpectedEOF
	})
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatal(err)
	}
}

func TestImageIndexFallback(t *testing.T) {
	// 104 + 5,592,403 × 40 + 1,398,101 × 32 = 268,435,456 bytes.
	const delta = 5_592_403 * chunkSize
	const classic = maxIndexChunks * chunkSize
	if !FitsIndex(delta, true) || FitsIndex(delta+1, true) {
		t.Fatal("incorrect delta boundary")
	}
	for _, tc := range []struct {
		size                   int64
		mode, fallback, prefix string
	}{
		{delta + 1, "delta", "rootfs: delta index limit exceeded; using full index", "chunks/"},
		{classic, "delta", "rootfs: delta index limit exceeded; using full index", "chunks/"},
		{classic, "full", "", "chunks/"},
		{classic + 1, "delta", "rootfs: index limit exceeded; using parts", "parts/"},
		{classic + 1, "full", "rootfs: index limit exceeded; using parts", "parts/"},
	} {
		s, err := Open(Config{Directory: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		m := manifest{Disks: make(map[string]disk)}
		w := s.newDeltaWriter(t.Context(), &m, nil)
		w.imageMode = tc.mode
		// Stop after a short payload so we can inspect its actual storage format.
		err = w.save("rootfs", tc.size, func(_ context.Context, dst io.Writer) error {
			_, err := io.WriteString(dst, "partial")
			return err
		})
		if !errors.Is(err, io.ErrUnexpectedEOF) || m.Fallback != tc.fallback {
			t.Fatalf("%+v: %q, %v", tc, m.Fallback, err)
		}
		if keys, err := s.objects.List(t.Context(), tc.prefix); err != nil || len(keys) != 1 {
			t.Fatal(tc, keys, err)
		}
	}
}

func TestDeltaRejectsIncompleteCapture(t *testing.T) {
	s, err := Open(Config{Directory: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	opts := CreateOptions{SeriesID: uuid.NewString(), Incremental: true}
	for _, tc := range []struct {
		name           string
		offset, length int64
	}{
		{"no data", 0, 0},
		{"gap", 1, 511},
		{"unaligned", 0, 511},
		{"short reader", 0, 512},
		{"duplicate", 0, 512},
		{"overflow", 1<<63 - 1, 512},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := s.CreateSeries(t.Context(), "vm", opts, func(_ SaveDisk, w *DeltaWriter) (json.RawMessage, error) {
				if err := w.Begin("rootfs", 512, false); err != nil {
					t.Fatal(err)
				}
				data := make([]byte, 511)
				if tc.name == "duplicate" {
					data = make([]byte, 512)
					if err := w.Write("rootfs", 0, 512, bytes.NewReader(data)); err != nil {
						t.Fatal(err)
					}
				}
				if tc.length > 0 {
					if err := w.Write("rootfs", tc.offset, tc.length, bytes.NewReader(data)); err == nil {
						t.Fatal("accepted invalid range")
					}
				}
				return json.RawMessage(deltaMeta), nil
			})
			if err == nil {
				t.Fatal("published incomplete disk")
			}
		})
	}
}

func TestDeltaParentValidation(t *testing.T) {
	ctx := t.Context()
	s, err := Open(Config{Directory: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	opts := CreateOptions{SeriesID: uuid.NewString(), Incremental: true}
	data := make([]byte, 512)
	create := func() (Info, error) {
		return s.CreateSeries(ctx, "vm", opts, func(_ SaveDisk, w *DeltaWriter) (json.RawMessage, error) {
			inc := w.Parents["rootfs"] != ""
			err := w.Begin("rootfs", 512, inc)
			if err == nil && !inc {
				err = w.Write("rootfs", 0, 512, bytes.NewReader(data))
			}
			return json.RawMessage(deltaMeta), err
		})
	}
	first, err := create()
	if err != nil {
		t.Fatal(err)
	}
	m, err := s.read(ctx, first.ID)
	if err != nil {
		t.Fatal(err)
	}
	d := m.Disks["rootfs"]
	d.FullReadAt = time.Now().Add(-168 * time.Hour).Unix()
	m.Disks["rootfs"] = d
	if err := s.publish(ctx, m); err != nil {
		t.Fatal(err)
	}
	second, err := create()
	if err != nil || second.SourceBytes != 512 || !strings.Contains(second.Fallback, "expired") {
		t.Fatal("expired parent did not trigger full read", second, err)
	}
	key := indexKey(second.ID, "rootfs")
	b, err := s.Get(ctx, key, maxIndex)
	if err != nil {
		t.Fatal(err)
	}
	// The runner has already chosen delta mode. Changing the parent after
	// preflight must fail instead of inheriting the stale decoded index.
	_, err = s.CreateSeries(ctx, "vm", opts, func(_ SaveDisk, w *DeltaWriter) (json.RawMessage, error) {
		if w.Parents["rootfs"] != second.ID {
			t.Fatal("missing parent before corruption")
		}
		b[len(b)-1]++
		if err := s.Put(ctx, key, b); err != nil {
			t.Fatal(err)
		}
		return json.RawMessage(deltaMeta), w.Begin("rootfs", 512, true)
	})
	if err == nil || !strings.Contains(err.Error(), "index checksum mismatch") {
		t.Fatalf("changed parent: %v", err)
	}
	if err := s.Verify(ctx, second.ID, validateFixture); err == nil {
		t.Fatal("accepted corrupt index")
	}
	m, err = s.read(ctx, second.ID)
	if err != nil {
		t.Fatal(err)
	}
	d = m.Disks["rootfs"]
	d.IndexHash = fmt.Sprintf("%x", sha256.Sum256(b))
	m.Disks["rootfs"] = d
	if err := s.publish(ctx, m); err != nil {
		t.Fatal(err)
	}
	if err := s.Verify(ctx, second.ID, validateFixture); err == nil {
		t.Fatal("ignored block digest")
	}
	third, err := create()
	if err != nil || third.SourceBytes != 512 || !strings.Contains(third.Fallback, "index") {
		t.Fatal(third, err)
	}
	if err := s.Delete(ctx, s.chunkKey(desync.Digest.Sum(data))); err != nil {
		t.Fatal(err)
	}
	if _, err := create(); err == nil {
		t.Fatal("published missing inherited object")
	}
	if all, err := s.List(ctx, "vm"); err != nil || len(all) != 3 {
		t.Fatal(all, err)
	}
	m.Version = 1
	if err := s.publish(ctx, m); err != nil {
		t.Fatal(err)
	}
	if _, err := s.read(ctx, m.ID); err == nil {
		t.Fatal("accepted v2 disk in v1 manifest")
	}
}

type presenceProbe struct {
	objects
	missing             string
	gate                chan struct{}
	mu                  sync.Mutex
	calls, active, peak int
}

func (p *presenceProbe) Has(ctx context.Context, key string) (bool, error) {
	p.mu.Lock()
	p.calls++
	p.active++
	p.peak = max(p.peak, p.active)
	if p.gate != nil && p.calls == presenceWorkers {
		close(p.gate)
	}
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		p.active--
		p.mu.Unlock()
	}()
	if p.gate != nil {
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-p.gate:
		}
	}
	return key != p.missing, nil
}

func TestDeltaPresenceBatches(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var parts []string
	for i := range presenceBatch {
		parts = append(parts, fmt.Sprintf("%064x", i))
	}
	// The same key in a later batch must be checked again. The last two
	// equal references within that batch should share a single HEAD.
	parts = append(parts, parts[0], parts[0], strings.Repeat("f", 64))
	m := manifest{Disks: map[string]disk{"dump": {Size: int64(len(parts)) * partSize, Hash: parts[0], Parts: parts}}}
	p := &presenceProbe{gate: make(chan struct{})}
	s := Store{objects: p}
	if err := s.checkPresence(ctx, m); err != nil {
		t.Fatal(err)
	}
	if p.peak != presenceWorkers || p.active != 0 || p.calls != presenceBatch+2 {
		t.Fatalf("peak=%d active=%d calls=%d", p.peak, p.active, p.calls)
	}
	p.missing = partKey(parts[len(parts)-1])
	if err := s.checkPresence(ctx, m); err == nil || !strings.Contains(err.Error(), p.missing) || p.active != 0 {
		t.Fatalf("missing final part: err=%v active=%d", err, p.active)
	}
}

func TestChunkDedupWindow(t *testing.T) {
	p := &presenceProbe{}
	s := Store{objects: p}
	seen := make(map[desync.ChunkID]bool)
	n, err := s.uploadChunks(t.Context(), seen, func(_ context.Context, add func(*desync.Chunk) error) error {
		for i := range dedupWindow + 2 {
			if err := add(desync.NewChunk(fmt.Append(nil, i%(dedupWindow+1)))); err != nil {
				return err
			}
			if len(seen) > dedupWindow {
				t.Fatalf("dedup window grew to %d", len(seen))
			}
		}
		return add(desync.NewChunk([]byte("0")))
	})
	if err != nil || n != 0 || p.calls != dedupWindow+2 {
		t.Fatalf("evicted chunk: err=%v bytes=%d calls=%d", err, n, p.calls)
	}
}

type lostManifestReadback struct{ *directoryObjects }

func (s lostManifestReadback) Get(ctx context.Context, key string, limit int64) ([]byte, error) {
	if strings.HasPrefix(key, "manifests/") {
		return nil, io.ErrUnexpectedEOF
	}
	return s.directoryObjects.Get(ctx, key, limit)
}

func TestSeriesSlotReplay(t *testing.T) {
	ctx := t.Context()
	s, err := Open(Config{Directory: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	dir := s.objects.(*directoryObjects)
	s.objects = lostManifestReadback{dir}
	opts := CreateOptions{SeriesID: uuid.NewString(), Slot: time.Now().Unix()}
	count := 0
	capture := func(save SaveDisk, w *DeltaWriter) (json.RawMessage, error) {
		count++
		if w != nil {
			t.Fatal("unexpected delta writer")
		}
		return json.RawMessage(deltaMeta), save("rootfs", 512, func(_ context.Context, dst io.Writer) error { _, err := dst.Write(make([]byte, 512)); return err })
	}
	if _, err := s.CreateSeries(ctx, "vm", opts, capture); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatal(err)
	}
	s.objects = dir
	for range 2 {
		i, err := s.CreateSeries(ctx, "vm", opts, capture)
		if err != nil || count != 1 || i.Slot != opts.Slot || i.Series() != opts.SeriesID {
			t.Fatal(i, count, err)
		}
	}
	opts.PolicyHash = "changed"
	if _, err := s.CreateSeries(ctx, "vm", opts, capture); !errors.Is(err, ErrSlotConflict) || count != 1 {
		t.Fatal("accepted a different policy for a published slot", err)
	}
	opts.SeriesID = uuid.NewString()
	if _, err := s.CreateSeries(ctx, "vm", opts, capture); err != nil || count != 2 {
		t.Fatal(count, err)
	}
}
