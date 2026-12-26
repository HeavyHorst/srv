package offsite

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/folbricht/desync"
)

func maintenanceGeneration(t testing.TB, s *Store, name, series, policy string, age int, value byte) Info {
	t.Helper()
	i := generation(t, s, name, bytes.Repeat([]byte{value}, 512))
	m, err := s.read(t.Context(), i.ID)
	if err != nil {
		t.Fatal(err)
	}
	m.SeriesID, m.PolicyHash = series, policy
	m.CreatedAt = time.Now().UTC().AddDate(0, 0, -age)
	if err := s.publish(t.Context(), m); err != nil {
		t.Fatal(err)
	}
	return m.Info
}

type maintenanceCounts struct {
	*directoryObjects
	lists                      map[string]int
	manifests, receipts, locks int
}

func (c *maintenanceCounts) Lock(ctx context.Context) (func() error, error) {
	c.locks++
	return c.directoryObjects.Lock(ctx)
}

func (c *maintenanceCounts) List(ctx context.Context, prefix string) ([]string, error) {
	c.lists[prefix]++
	return c.directoryObjects.List(ctx, prefix)
}

func (c *maintenanceCounts) Get(ctx context.Context, key string, limit int64) ([]byte, error) {
	if strings.HasPrefix(key, "manifests/") {
		c.manifests++
	} else if strings.HasPrefix(key, "restore-tests/") {
		c.receipts++
	}
	return c.directoryObjects.Get(ctx, key, limit)
}

func TestObserveScheduleS3(t *testing.T) {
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
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /bucket/srv-store-v1", "GET /bucket/srv-series-v1":
			b, err := local.Get(ctx, strings.TrimPrefix(r.URL.Path, "/bucket/"), 256)
			if err != nil {
				t.Error(err)
			}
			w.Header().Set("Last-Modified", "Mon, 02 Jan 2006 15:04:05 GMT")
			w.Write(b)
		case "GET /bucket/":
			if r.URL.Query().Get("prefix") != "manifests/" {
				t.Errorf("unexpected listing: %s", r.URL)
			}
			fmt.Fprint(w, "<ListBucketResult/>")
		default:
			t.Errorf("unexpected observer request: %s %s", r.Method, r.URL)
			w.WriteHeader(403)
		}
	}))
	defer server.Close()
	cfg := Config{Endpoint: server.URL, Region: "us-east-1", Bucket: "bucket", AccessKey: "access", SecretKey: "secret", EncryptionKey: key, StoreID: id}
	status, err := ObserveSchedule(ctx, cfg, []string{gcVM(1), gcVM(2)})
	if err != nil || len(status) != 2 {
		t.Fatal(status, err)
	}
}

func TestMaintenanceBatch(t *testing.T) {
	ctx := t.Context()
	cfg := Config{Directory: t.TempDir()}
	s, err := Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	peer, err := Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	counts := &maintenanceCounts{directoryObjects: s.objects.(*directoryObjects), lists: map[string]int{}}
	s.objects = counts
	check := func(locks, manifests, receipts int, lists map[string]int) {
		t.Helper()
		if counts.locks != locks || counts.manifests != manifests || counts.receipts != receipts || !maps.Equal(counts.lists, lists) {
			t.Fatalf("unexpected batch IO: %+v", counts)
		}
		counts.locks, counts.manifests, counts.receipts = 0, 0, 0
		clear(counts.lists)
	}
	ids := []string{gcVM(1), gcVM(2), gcVM(3), gcVM(4), gcVM(5)}
	var requests []Maintenance
	var old []Info
	for i, name := range []string{"first", "second", "blocked", "conflict", "failed"} {
		id := ids[i]
		old = append(old, maintenanceGeneration(t, peer, name, id, "daily", 31, 1))
		maintenanceGeneration(t, peer, name, id, "daily", 1, byte(2+i))
		requests = append(requests, Maintenance{Series: id, PolicyHash: "daily", KeepDays: 30, TestInterval: time.Hour})
	}
	requests[2].TestOnly = true
	requests[3].PolicyHash = "other"
	failed := errors.New("replacement rejected")
	validate := func(raw json.RawMessage) error {
		if bytes.Contains(raw, []byte(`"failed"`)) {
			return failed
		}
		return validateFixture(raw)
	}
	status, err := s.SeriesStatuses(ctx, ids)
	if err != nil || len(status) != len(ids) {
		t.Fatal(status, err)
	}
	check(1, 10, 5, map[string]int{"manifests/": 1})
	if observed, err := s.observeSchedule(ctx, ids); err != nil || len(observed) != len(ids) {
		t.Fatal(observed, err)
	}
	check(0, 10, 5, map[string]int{"manifests/": 1})
	// Another host publishes after status. Neither preview nor execution may
	// reuse an earlier lock's inventory or replacement decision.
	latest := maintenanceGeneration(t, peer, "first", ids[0], "daily", 0, 9)
	for _, dry := range []bool{true, false} {
		results, err := s.MaintainBatch(ctx, requests, dry, validate)
		if err != nil || results[ids[0]].Latest.ID != latest.ID {
			t.Fatal(results, err)
		}
		check(1, 11, 5, map[string]int{"manifests/": 1, "indexes/": 1, "chunks/": 1, "parts/": 1})
		for i, id := range ids {
			r := results[id]
			if !errors.Is(r.Err, map[int]error{3: ErrPolicyConflict, 4: failed}[i]) || r.LastTest.IsZero() != (dry || i == 4) {
				t.Fatal(i, r)
			}
			if i < 2 {
				if !slices.Equal(r.Report.Expired, []string{old[i].ID}) || r.Report.Chunks != 0 {
					t.Fatal("retention or shared chunk mismatch", i, r)
				}
			} else if len(r.Report.Expired) != 0 {
				t.Fatal("unauthorized expiration", i, r)
			}
			if ok, err := peer.Has(ctx, manifestKey(old[i].ID)); err != nil || ok != (dry || i >= 2) {
				t.Fatal(i, ok, err)
			}
		}
		present, err := s.ReceiptPresence(ctx)
		if err != nil || len(present) != map[bool]int{true: 0, false: 4}[dry] || present[ids[4]] {
			t.Fatal(present, err)
		}
		check(1, 0, 0, map[string]int{"restore-tests/": 1})
	}
	if err := peer.Verify(ctx, old[4].ID, validateFixture); err != nil {
		t.Fatal("failed series lost shared fallback", err)
	}
}

func TestBatchRecheck(t *testing.T) {
	ctx := t.Context()
	s, err := Open(Config{Directory: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	changed := errors.New("owner changed")
	counts := &maintenanceCounts{directoryObjects: s.objects.(*directoryObjects), lists: map[string]int{}}
	var requests []Maintenance
	var old []Info
	var checks, receiptChecks int
	for i := range 2 {
		id := gcVM(i)
		old = append(old, maintenanceGeneration(t, s, "vm", id, "daily", 31, 1))
		maintenanceGeneration(t, s, "vm", id, "daily", 0, 2)
		requests = append(requests, Maintenance{Series: id, PolicyHash: "daily", KeepDays: 30, TestInterval: time.Hour, Recheck: func() error {
			if counts.lists["parts/"] == 0 {
				receiptChecks++
				return nil
			}
			if counts.lists["parts/"] != 1 {
				t.Fatal("recheck ran before the sweep finished listing objects")
			}
			checks++
			if i == 1 {
				return changed
			}
			return nil
		}})
	}
	s.objects = counts
	results, err := s.MaintainBatch(ctx, requests, false, validateFixture)
	if err != nil || checks != 2 || receiptChecks != 2 {
		t.Fatal(results, err, checks, receiptChecks, counts)
	}
	for _, m := range old {
		r := results[m.Series()]
		if !errors.Is(r.Err, changed) || r.LastTest.IsZero() {
			t.Fatal(r)
		}
		if err := s.Verify(ctx, m.ID, validateFixture); err != nil {
			t.Fatal("unpublished after failed recheck", err)
		}
	}
}

type guardedDeletes struct {
	*directoryObjects
	allowed bool
	deleted []string
}

func (d *guardedDeletes) Delete(ctx context.Context, key string) error {
	if !d.allowed {
		return errors.New("delete without fresh approval")
	}
	d.allowed = false
	d.deleted = append(d.deleted, key)
	return d.directoryObjects.Delete(ctx, key)
}

func TestBatchRecheckEveryDelete(t *testing.T) {
	ctx := t.Context()
	s, err := Open(Config{Directory: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	id := gcVM(0)
	for i, age := range []int{40, 31, 0} {
		maintenanceGeneration(t, s, "vm", id, "daily", age, byte(i+1))
	}
	d := &guardedDeletes{directoryObjects: s.objects.(*directoryObjects)}
	s.objects = d
	changed := errors.New("ownership lost after unpublish")
	blocked := true
	checks := 0
	m := Maintenance{Series: id, PolicyHash: "daily", KeepDays: 30, TestInterval: time.Hour, Recheck: func() error {
		checks++
		d.allowed = true
		return nil
	}, BeforeDelete: func() error {
		if blocked && len(d.deleted) == 3 { // receipt and two manifests
			return changed
		}
		d.allowed = true
		return nil
	}}
	for range 2 {
		results, err := s.MaintainBatch(ctx, []Maintenance{m}, false, validateFixture)
		if err != nil || !errors.Is(results[id].Err, changed) || len(d.deleted) != 3 {
			t.Fatal(results, err, d.deleted)
		}
	}
	blocked = false
	checks = 0
	results, err := s.MaintainBatch(ctx, []Maintenance{m}, false, validateFixture)
	if err != nil || results[id].Err != nil || len(d.deleted) < 5 || checks != 1 {
		t.Fatal(results, err, d.deleted, checks)
	}
}

func BenchmarkMaintenanceBatch(b *testing.B) {
	s, err := Open(Config{Directory: b.TempDir()})
	if err != nil {
		b.Fatal(err)
	}
	var requests []Maintenance
	for i := range 16 {
		id := gcVM(i)
		maintenanceGeneration(b, s, "vm", id, "daily", 31, 1)
		maintenanceGeneration(b, s, "vm", id, "daily", 0, 2)
		requests = append(requests, Maintenance{Series: id, PolicyHash: "daily", KeepDays: 30, TestInterval: time.Hour})
	}
	counts := &maintenanceCounts{directoryObjects: s.objects.(*directoryObjects), lists: map[string]int{}}
	s.objects = counts
	for b.Loop() {
		results, err := s.MaintainBatch(b.Context(), requests, true, validateFixture)
		if err != nil {
			b.Fatal(err)
		}
		for _, r := range results {
			if r.Err != nil || len(r.Report.Expired) != 1 {
				b.Fatal(r)
			}
		}
	}
	b.ReportMetric(float64(counts.manifests)/float64(b.N), "manifest-gets/op")
	b.ReportMetric(float64(counts.lists["manifests/"])/float64(b.N), "inventories/op")
	b.ReportMetric(float64(counts.lists["chunks/"])/float64(b.N), "sweeps/op")
}

func TestSeriesMaintenance(t *testing.T) {
	ctx := t.Context()
	cfg := Config{Directory: t.TempDir(), EncryptionKey: base64.StdEncoding.EncodeToString(make([]byte, 32))}
	a, err := Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	b, err := Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if latest, last, err := b.SeriesStatus(ctx, gcVM(1)); err != nil || latest.ID != "" || !last.IsZero() {
		t.Fatal(latest, last, err)
	}
	seed := func(name, series, policy string, age int, value byte) Info {
		t.Helper()
		return maintenanceGeneration(t, a, name, series, policy, age, value)
	}
	legacy := seed("source", "", "", 90, 1)
	series := legacy.InstanceID
	unknown := seed("source", "", "", 80, 1)
	conflict := seed("source", series, "long", 70, 1)
	old := seed("source", series, "short", 31, 2)
	other := seed("other", gcVM(2), "long", 31, 2)
	latest := seed("destination", series, "short", 1, 3)
	if r, err := b.Vacuum(ctx, 7, false, validateFixture); err != nil || len(r.Expired) != 0 {
		t.Fatal("blanket vacuum shortened managed history", r, err)
	}
	if _, err := b.Maintain(ctx, series, "long", 7, time.Hour, false, validateFixture); err == nil {
		t.Fatal("accepted conflicting replacement policy")
	}
	status := func(want string) time.Time {
		t.Helper()
		i, last, err := b.SeriesStatus(ctx, series)
		if err != nil || i.ID != want {
			t.Fatal(i, last, err)
		}
		return last
	}
	// A competing host cannot prune during validation, and a dry run must
	// neither unpublish a manifest nor advance the next test deadline.
	validate := func(meta json.RawMessage) error {
		if _, err := b.Vacuum(ctx, 7, false, validateFixture); err == nil {
			t.Fatal("concurrent vacuum acquired the lock")
		}
		return validateFixture(meta)
	}
	if r, err := a.Maintain(ctx, series, "short", 30, time.Hour, true, validate); err != nil || !slices.Equal(r.Expired, []string{old.ID}) || !status(latest.ID).IsZero() {
		t.Fatal(r, err)
	}
	if err := b.Verify(ctx, old.ID, validateFixture); err != nil {
		t.Fatal(err)
	}
	// A missing foreign object blocks the entire sweep, even after a
	// successful drill. The next attempt must still recheck the replacement.
	key := a.chunkKey(desync.Digest.Sum(bytes.Repeat([]byte{2}, 512)))
	data, err := a.Get(ctx, key, 1024)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Delete(ctx, key); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Maintain(ctx, series, "short", 30, time.Hour, false, validate); err == nil || status(latest.ID).IsZero() {
		t.Fatal("ignored missing shared object or lost successful drill", err)
	}
	if err := a.Put(ctx, key, data); err != nil {
		t.Fatal(err)
	}
	badKey := a.chunkKey(desync.Digest.Sum(bytes.Repeat([]byte{3}, 512)))
	good, err := a.Get(ctx, badKey, 1024)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Put(ctx, badKey, []byte("bad")); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Maintain(ctx, series, "short", 30, time.Hour, false, validateFixture); err == nil || !status(latest.ID).IsZero() {
		t.Fatal("accepted corruption or kept stale test", err)
	}
	if err := a.Put(ctx, badKey, good); err != nil {
		t.Fatal(err)
	}
	if r, err := b.Maintain(ctx, series, "short", 30, time.Hour, false, validateFixture); err != nil || !slices.Equal(r.Expired, []string{old.ID}) || r.Chunks != 0 {
		t.Fatal(r, err)
	}
	for _, i := range []Info{legacy, unknown, conflict, other, latest} {
		if err := a.Verify(ctx, i.ID, validateFixture); err != nil {
			t.Fatal(i, err)
		}
	}
	last := status(latest.ID)
	newer := seed("destination", series, "short", 0, 4)
	fail := errors.New("unexpected validation")
	reject := func(json.RawMessage) error { return fail }
	for range 2 {
		if _, err := a.Maintain(ctx, series, "short", 30, time.Hour, false, reject); err != nil || last.IsZero() || !status(newer.ID).Equal(last) {
			t.Fatal("upload or retry changed drill schedule", err)
		}
	}
	if _, err := a.Maintain(ctx, series, "short", 30, time.Nanosecond, false, reject); !errors.Is(err, fail) || !status(newer.ID).IsZero() {
		t.Fatal("failed scheduled test left stale success", err)
	}
	if _, err := b.Maintain(ctx, series, "short", 30, time.Hour, false, validateFixture); err != nil || status(newer.ID).IsZero() {
		t.Fatal("missing recovery test", err)
	}
	// Explicit purge targets the instance, not its inherited series. A
	// receipt for the purged generation cannot stand in for its predecessor.
	if r, err := a.Purge(ctx, newer.InstanceID, false); err != nil || !slices.Equal(r.Expired, []string{newer.ID, latest.ID}) || !status(conflict.ID).IsZero() {
		t.Fatal("purge crossed hosts or retained stale success", r, err)
	}
}

func TestInitializedStoreProtectsLegacyHistory(t *testing.T) {
	ctx := t.Context()
	s, err := Open(Config{Directory: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	m, err := s.read(ctx, generation(t, s, "vm", make([]byte, 512)).ID)
	if err != nil {
		t.Fatal(err)
	}
	m.CreatedAt = time.Now().AddDate(0, 0, -31)
	if err := s.publish(ctx, m); err != nil {
		t.Fatal(err)
	}
	generation(t, s, "vm", make([]byte, 512))
	if _, err := s.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	if r, err := s.Vacuum(ctx, 7, false, validateFixture); err != nil || len(r.Expired) != 0 {
		t.Fatal("legacy timer raced first managed upload", r, err)
	}
}

type restrictedObjects struct{ objects }

func (restrictedObjects) canMaintain() bool { return false }

func TestExplicitRestoreTestReceipt(t *testing.T) {
	ctx, series := t.Context(), gcVM(2)
	s, err := Open(Config{Directory: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	old := maintenanceGeneration(t, s, "source", series, "daily", 31, 1)
	latest := maintenanceGeneration(t, s, "destination", series, "daily", 0, 2)
	last := func() time.Time {
		t.Helper()
		_, tested, err := s.SeriesStatus(ctx, series)
		if err != nil {
			t.Fatal(err)
		}
		return tested
	}
	if err := s.RestoreTest(ctx, latest.ID, validateFixture); err != nil || last().IsZero() {
		t.Fatal("explicit test did not record success", err)
	}
	before := last()
	full := s.objects
	s.objects = restrictedObjects{full}
	if err := s.RestoreTest(ctx, latest.ID, validateFixture); err != nil || !last().Equal(before) {
		t.Fatal("restricted test replaced receipt", err)
	}
	reject := func(json.RawMessage) error { return io.ErrUnexpectedEOF }
	if err := s.RestoreTest(ctx, latest.ID, reject); !errors.Is(err, io.ErrUnexpectedEOF) || !last().Equal(before) {
		t.Fatal("restricted test revoked receipt", err)
	}
	s.objects = full
	interrupted, cancel := context.WithCancel(ctx)
	defer cancel()
	err = s.RestoreTest(interrupted, latest.ID, func(json.RawMessage) error {
		if exists, err := s.Has(ctx, receiptKey(series)); err != nil || exists {
			t.Fatal("receipt still visible during validation", err)
		}
		cancel()
		return interrupted.Err()
	})
	if !errors.Is(err, context.Canceled) || !last().IsZero() {
		t.Fatal("interrupted test retained success", err)
	}
	if err := s.RestoreTest(ctx, old.ID, validateFixture); err != nil || !last().IsZero() {
		t.Fatal("historical drill advanced schedule", err)
	}
	if err := s.Verify(ctx, latest.ID, validateFixture); err != nil || !last().IsZero() {
		t.Fatal("verify counted as restore test", err)
	}
	// Verification would succeed; only a real drill needs temporary space.
	t.Setenv("TMPDIR", t.TempDir()+"/missing")
	for range 2 {
		if _, err := s.Maintain(ctx, series, "daily", 30, time.Hour, false, validateFixture); err == nil || !last().IsZero() {
			t.Fatal("failed drill permitted deletion", err)
		}
		if err := s.Verify(ctx, old.ID, validateFixture); err != nil {
			t.Fatal("lost fallback", err)
		}
	}
}

func TestDueManualGeneration(t *testing.T) {
	ctx := t.Context()
	cfg := Config{Directory: t.TempDir()}
	s, err := Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	old := maintenanceGeneration(t, s, "vm", "", "", 31, 1)
	latest := maintenanceGeneration(t, s, "vm", "", "", 0, 2)
	series := latest.Series()
	if err := s.RestoreTest(ctx, latest.ID, validateFixture); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.Has(ctx, receiptKey(series)); err != nil || ok {
		t.Fatal("legacy restore-test changed the store", err)
	}
	if err := s.TestDue(ctx, series, time.Hour, validateFixture); err != nil {
		t.Fatal(err)
	}
	peer, err := Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	fail := errors.New("validation failed")
	reject := func(json.RawMessage) error { return fail }
	for range 2 {
		if err := peer.TestDue(ctx, series, time.Hour, reject); err != nil {
			t.Fatal("repeated a fresh drill", err)
		}
	}
	if i, last, err := peer.SeriesStatus(ctx, series); err != nil || last.IsZero() || i.ID != latest.ID {
		t.Fatal(i, last, err)
	}
	if err := peer.TestDue(ctx, series, time.Nanosecond, reject); !errors.Is(err, fail) {
		t.Fatal(err)
	}
	if _, last, err := s.SeriesStatus(ctx, series); err != nil || !last.IsZero() {
		t.Fatal("failed test retained success", last, err)
	}
	if _, err := s.Maintain(ctx, series, "daily", 7, time.Hour, false, validateFixture); err == nil {
		t.Fatal("manual generation authorized retention")
	}
	if err := s.Verify(ctx, old.ID, validateFixture); err != nil {
		t.Fatal(err)
	}
}

func TestMaintainSweepReplay(t *testing.T) {
	ctx, series := t.Context(), gcVM(2)
	cfg := Config{Directory: t.TempDir()}
	s, err := Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	old := maintenanceGeneration(t, s, "source", series, "daily", 31, 1)
	latest := maintenanceGeneration(t, s, "destination", series, "daily", 0, 2)
	// Start with a clean receipt so the interrupted prune is verification
	// only, not a new drill that would already have requested a sweep.
	if _, err := s.Maintain(ctx, series, "daily", 60, time.Hour, false, validateFixture); err != nil {
		t.Fatal(err)
	}
	stop := errors.New("interrupted after unlink")
	s.objects = gcInterrupted{s.objects.(*directoryObjects), stop}
	r, err := s.Maintain(ctx, series, "daily", 30, time.Hour, false, validateFixture)
	if !errors.Is(err, stop) || !slices.Equal(r.Expired, []string{old.ID}) {
		t.Fatal(r, err)
	}
	peer, err := Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := peer.List(ctx, ""); err != nil || len(got) != 1 || got[0].ID != latest.ID {
		t.Fatal(got, err)
	}
	reject := func(json.RawMessage) error { return errors.New("unexpected payload recheck") }
	for i, dry := range []bool{true, false, false} {
		r, err := peer.Maintain(ctx, series, "daily", 30, time.Hour, dry, reject)
		want := 1
		if i == 2 {
			want = 0
		}
		if err != nil || len(r.Expired) != 0 || r.Indexes != 2*want || r.Chunks != want {
			t.Fatal(i, r, err)
		}
	}
	// An aborted capture has no manifest to trigger retention. It should
	// survive an idle tick, but not the next scheduled drill.
	_, err = peer.Create(ctx, "aborted", func(save SaveDisk) (json.RawMessage, error) {
		if err := save("rootfs", 4, func(_ context.Context, w io.Writer) error {
			_, err := io.WriteString(w, "lost")
			return err
		}); err != nil {
			return nil, err
		}
		return nil, stop
	})
	if !errors.Is(err, stop) {
		t.Fatal(err)
	}
	if r, err := peer.Maintain(ctx, series, "daily", 30, time.Hour, false, reject); err != nil || r.Chunks != 0 {
		t.Fatal("idle tick swept the store", r, err)
	}
	if r, err := peer.Maintain(ctx, series, "daily", 30, time.Nanosecond, false, validateFixture); err != nil || r.Chunks != 1 {
		t.Fatal("missed abandoned upload", r, err)
	}
	if err := peer.Verify(ctx, latest.ID, validateFixture); err != nil {
		t.Fatal(err)
	}
}
