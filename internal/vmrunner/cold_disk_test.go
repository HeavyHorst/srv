package vmrunner

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"
	"srv/internal/coldstore"
	"srv/internal/storage"
)

func TestColdTransitions(t *testing.T) {
	// Each row lists all allowed events. Empty cells must fail without moving.
	events := []coldEvent{coldBegin, coldUploadAck, coldEvicted, coldRestore, coldLocal, coldLocalPurge, coldPurge, coldDelete, "unknown"}
	matrix := map[coldPhase]map[coldEvent]coldPhase{
		"":             {coldBegin: coldOffloading},
		coldOffloading: {coldUploadAck: coldEvicting, coldLocal: coldHot, coldLocalPurge: coldHot, coldDelete: coldPurged},
		coldEvicting:   {coldEvicted: coldStored, coldRestore: coldRestoring, coldLocal: coldHot, coldLocalPurge: coldHot, coldDelete: coldPurged},
		coldStored:     {coldEvicted: coldStored, coldRestore: coldRestoring, coldLocalPurge: coldHot, coldDelete: coldPurged},
		coldRestoring:  {coldRestore: coldRestoring, coldLocal: coldHot, coldLocalPurge: coldHot, coldDelete: coldPurged},
		coldHot:        {coldLocal: coldHot, coldLocalPurge: coldHot, coldPurge: coldPurged, coldDelete: coldPurged},
		coldPurged:     {coldDelete: coldPurged},
		"unknown":      {},
	}
	for phase, row := range matrix {
		for _, event := range events {
			for _, remote := range []bool{false, true} {
				want, allowed := row[event]
				if remote && event == coldBegin || !remote && (event == coldUploadAck || event == coldEvicted || event == coldRestore) {
					allowed = false
				}
				if !allowed {
					want = phase
				}
				got, err := phase.next(event, remote)
				if (err == nil) != allowed || got != want {
					t.Errorf("%q + %q (remote=%t): got %q, %v; want %q, allowed=%t", phase, event, remote, got, err, want, allowed)
				}
			}
		}
	}
}

// Only the btrfs kernel boundary and remote transport are substituted. These
// tests use the public Unix RPC, real journals, renames, contents and fsyncs.
type coldFixture struct {
	t                            *testing.T
	s                            *Server
	c                            *Client
	q                            ColdRequest
	disk                         string
	idsMu                        sync.Mutex
	ids                          map[uint64]storage.SubvolumeIdentity
	objects                      map[string][]byte
	bases                        map[string]storage.ImageBase
	manifests                    map[string]coldstore.Object
	getParent                    string
	failPut, failGet, failDelete bool
	putWait                      func(context.Context) error
}

func newColdFixture(t *testing.T) *coldFixture {
	t.Helper()
	s, root, _ := newRunnerShutdownTestServer(t)
	cfg := s.config
	cfg.CgroupRoot = root
	cfg.ColdStorage = coldstore.Config{Host: "storage.example"}
	s = NewServer(nil, cfg)
	f := &coldFixture{t: t, s: s, q: ColdRequest{Name: "demo", InstanceID: uuid.NewString()}, ids: make(map[uint64]storage.SubvolumeIdentity), objects: make(map[string][]byte), bases: make(map[string]storage.ImageBase), manifests: make(map[string]coldstore.Object)}
	f.disk = filepath.Join(s.config.InstancesDir, "demo", "disk")
	oldInspect, oldSnapshot, oldDelete, oldReadonly, oldRemote := storage.InspectSubvolume, storage.SnapshotSubvolume, storage.DeleteSubvolume, storage.RequireReadonly, newColdRemote
	oldLoop := coldNoLoop
	oldPayload, oldFS, oldPrivate := storage.AcquirePayload, storage.FilesystemUUID, coldPrivateDir
	t.Cleanup(func() {
		storage.InspectSubvolume, storage.SnapshotSubvolume, storage.DeleteSubvolume, storage.RequireReadonly, newColdRemote = oldInspect, oldSnapshot, oldDelete, oldReadonly, oldRemote
		coldNoLoop = oldLoop
		storage.AcquirePayload, storage.FilesystemUUID, coldPrivateDir = oldPayload, oldFS, oldPrivate
	})
	storage.FilesystemUUID = func(string) (string, error) { return "fixture-filesystem", nil }
	coldPrivateDir = func(path string, _ bool) error { return storage.ValidatePath(path) }
	storage.AcquirePayload = func(ctx context.Context, dataDir string) (context.Context, func(), error) {
		file, err := os.OpenFile(filepath.Join(dataDir, ".test-payload-lock"), os.O_CREATE|os.O_RDWR, 0600)
		if err != nil {
			return ctx, nil, err
		}
		for {
			if err := ctx.Err(); err != nil {
				file.Close()
				return ctx, nil, err
			}
			if err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB); err == nil {
				return storage.WithInheritedLock(ctx, file), func() { file.Close() }, nil
			} else if !errors.Is(err, unix.EWOULDBLOCK) {
				file.Close()
				return ctx, nil, err
			}
			time.Sleep(time.Millisecond)
		}
	}
	coldNoLoop = func(context.Context, string) error { return nil }
	storage.InspectSubvolume = func(ctx context.Context, path string) (storage.SubvolumeIdentity, error) {
		st, err := os.Stat(path)
		if err != nil {
			return storage.SubvolumeIdentity{}, err
		}
		f.idsMu.Lock()
		id, ok := f.ids[st.Sys().(*syscall.Stat_t).Ino]
		f.idsMu.Unlock()
		if !ok {
			return id, errors.New("not a fake subvolume")
		}
		return id, nil
	}
	storage.RequireReadonly = func(context.Context, string) error { return nil }
	storage.SnapshotSubvolume = func(ctx context.Context, source, dest string, readonly bool) error {
		id, err := storage.InspectSubvolume(ctx, source)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(filepath.Join(source, "rootfs.img"))
		if err != nil {
			return err
		}
		// Like btrfs snapshot, require the destination's parent to exist.
		// volume's MkdirAll is only fixture setup, not snapshot behavior.
		if _, err := os.Stat(filepath.Dir(dest)); err != nil {
			return err
		}
		f.volume(dest, data, id.UUID, "")
		base, err := storage.ReadImageBase(source)
		if err != nil {
			return err
		}
		if base.Digest != "" {
			return storage.WriteImageBase(dest, base)
		}
		return nil
	}
	storage.DeleteSubvolume = func(ctx context.Context, path string, want storage.SubvolumeIdentity) error {
		got, err := storage.InspectSubvolume(ctx, path)
		if err != nil {
			return err
		}
		if got != want {
			return errors.New("identity mismatch")
		}
		return os.RemoveAll(path)
	}
	newColdRemote = func(coldstore.Config) coldRemote { return f }
	f.volume(f.disk, []byte("unique guest data, not the base"), "", "")
	f.c = receiptHTTPClient(t, s.Handler())
	return f
}

func (f *coldFixture) volume(path string, data []byte, parent, received string) storage.SubvolumeIdentity {
	f.t.Helper()
	if err := os.MkdirAll(path, 0700); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, "rootfs.img"), data, 0600); err != nil {
		f.t.Fatal(err)
	}
	st, err := os.Stat(path)
	if err != nil {
		f.t.Fatal(err)
	}
	ino := st.Sys().(*syscall.Stat_t).Ino
	id := storage.SubvolumeIdentity{UUID: uuid.NewString(), ID: fmt.Sprint(ino), ParentUUID: parent, ReceivedUUID: received}
	f.idsMu.Lock()
	f.ids[ino] = id
	f.idsMu.Unlock()
	return id
}

func (f *coldFixture) Put(ctx context.Context, o coldstore.Object, path, parent string) error {
	b, err := os.ReadFile(filepath.Join(path, "rootfs.img"))
	if err != nil {
		return err
	}
	f.objects[o.ID] = b
	f.manifests[o.ID] = o
	f.bases[o.ID], err = storage.ReadImageBase(path)
	if err != nil {
		return err
	}
	if f.putWait != nil {
		if err := f.putWait(ctx); err != nil {
			return err
		}
	}
	if f.failPut {
		return errors.New("lost upload acknowledgement")
	}
	return nil
}
func (f *coldFixture) Get(ctx context.Context, o coldstore.Object, dest, parent string) (string, error) {
	f.getParent = parent
	if f.failGet {
		return "", errors.New("remote unavailable")
	}
	b, ok := f.objects[o.ID]
	if !ok {
		return "", os.ErrNotExist
	}
	path := filepath.Join(dest, o.ID, "disk")
	f.volume(path, b, "", o.UUID)
	if base := f.bases[o.ID]; base.Digest != "" {
		if err := storage.WriteImageBase(path, base); err != nil {
			return "", err
		}
	}
	return path, nil
}
func (f *coldFixture) Delete(ctx context.Context, id string) error {
	if f.failDelete {
		return errors.New("remote unavailable")
	}
	delete(f.objects, id)
	delete(f.manifests, id)
	delete(f.bases, id)
	return nil
}
func (f *coldFixture) call(action string) (ColdStatus, error) {
	q := f.q
	q.Action = action
	if action == "offload" {
		q.ExpectedDisk, _ = storage.InspectSubvolume(context.Background(), f.disk)
	}
	return f.c.ColdDisk(context.Background(), q)
}
func (f *coldFixture) must(action, phase string) {
	f.t.Helper()
	status, err := f.call(action)
	if err != nil || status.Phase != phase {
		f.t.Fatalf("%s: %+v %v", action, status, err)
	}
}
func (f *coldFixture) contents() string {
	f.t.Helper()
	b, err := os.ReadFile(filepath.Join(f.disk, "rootfs.img"))
	if err != nil {
		f.t.Fatal(err)
	}
	return string(b)
}

func TestColdHydrateCutoverAdmission(t *testing.T) {
	for _, action := range []string{"reserve-cutover", "reserve-source"} {
		t.Run(action, func(t *testing.T) { testColdHydrateCutoverAdmission(t, action) })
	}
}

func testColdHydrateCutoverAdmission(t *testing.T, action string) {
	f := newColdFixture(t)
	f.s.config.MigrationStoreDir = t.TempDir()
	f.must("offload", "cold")
	q := MigrationDiskRequest{Action: action, Name: f.q.Name, InstanceID: f.q.InstanceID, Token: uuid.NewString()}
	if action == "reserve-cutover" {
		q.ReceiverPeer = "frontend"
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	// Hold the reservation after the runner has released its probe flock.
	metadata, _ := json.Marshal(q)
	req := httptest.NewRequestWithContext(ctx, q.method(), "/vm/migration-disk-v1", nil)
	req.Header.Set("X-Srv-Migration", string(metadata))
	w := &cutoverResponse{httptest.NewRecorder(), make(chan struct{})}
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.s.Handler().ServeHTTP(w, req)
	}()
	defer func() { cancel(); <-done }()
	select {
	case <-w.ready:
	case <-done:
		t.Fatalf("reservation failed: %s", w.Body)
	}
	_, release, err := storage.AcquirePayload(ctx, filepath.Dir(f.s.config.InstancesDir))
	if err != nil {
		t.Fatalf("reservation retained the payload flock: %v", err)
	}
	release()
	pack := q
	pack.Action = "prepare"
	finish, err := pack.admitReceive(ctx, &f.s.receives, nil)
	if action == "reserve-source" {
		if err != nil {
			t.Fatalf("matching source pack: %v", err)
		}
		finish()
		pack.ReceiverPeer = "different"
		if _, err := pack.admitReceive(ctx, &f.s.receives, nil); err == nil {
			t.Fatal("different coordinator admitted after final pack")
		}
	} else if err == nil {
		t.Fatal("target reservation admitted source pack with same identity")
	}
	for _, action := range []string{"base-present", "receive-base", "receive-disk"} {
		other := q
		other.Action, other.ReceiverPeer = action, "different"
		if _, err := f.c.MigrationDisk(ctx, other, nil, nil); err == nil || !strings.Contains(err.Error(), "cutover in progress") {
			t.Fatalf("unrelated %s during reservation: %v", action, err)
		}
	}
	if _, err := f.call("hydrate"); err == nil || !strings.Contains(err.Error(), "cutover in progress") {
		t.Fatalf("hydrate during reservation: %v", err)
	}
	f.must("status", "cold")
	key := q.Cutover()
	key.Source = true
	hydrate := f.q
	hydrate.Action, hydrate.Cutover = "hydrate", &key
	key.Token = uuid.NewString()
	if _, err := f.c.ColdDisk(ctx, hydrate); err == nil || !strings.Contains(err.Error(), "cutover in progress") {
		t.Fatalf("wrong migration token: %v", err)
	}
	key.Token = q.Token
	status, err := f.c.ColdDisk(ctx, hydrate)
	if action == "reserve-source" {
		if err != nil || status.Phase != "hot" {
			t.Fatalf("source hydration: %+v, %v", status, err)
		}
	} else if err == nil || !strings.Contains(err.Error(), "cutover in progress") {
		t.Fatalf("target admitted source hydration: %v", err)
	}
	cancel()
	<-done
	f.must("hydrate", "hot")
}

type cutoverResponse struct {
	*httptest.ResponseRecorder
	ready chan struct{}
}

func (w *cutoverResponse) Flush() {
	w.ResponseRecorder.Flush()
	close(w.ready)
}

func TestPayloadWaitDoesNotBlockRunnerDrain(t *testing.T) {
	for _, action := range []string{"hydrate", "receive-base", "receive-disk"} {
		t.Run(action, func(t *testing.T) {
			f := newColdFixture(t)
			f.s.config.MigrationStoreDir = t.TempDir()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			// Deletion owns payload while it still needs runner admission.
			_, release, err := storage.AcquirePayload(ctx, filepath.Dir(f.s.config.InstancesDir))
			if err != nil {
				t.Fatal(err)
			}
			acquire := storage.AcquirePayload
			waiting := make(chan struct{})
			storage.AcquirePayload = func(ctx context.Context, dir string) (context.Context, func(), error) {
				close(waiting)
				return acquire(ctx, dir)
			}
			operationDone, drainDone := make(chan struct{}), make(chan struct{})
			t.Cleanup(func() {
				cancel()
				release()
				<-operationDone
				<-drainDone
				storage.AcquirePayload = acquire
			})
			q := f.q
			q.Action = action
			data, _ := json.Marshal(q)
			req := httptest.NewRequest(http.MethodPost, "/vm/cold-disk-v1", strings.NewReader(string(data)))
			if action != "hydrate" {
				metadata, _ := json.Marshal(MigrationDiskRequest{Action: action, Name: q.Name, InstanceID: q.InstanceID, Token: uuid.NewString()})
				req = httptest.NewRequest(http.MethodPost, "/vm/migration-disk-v1", nil)
				req.Header.Set("X-Srv-Migration", string(metadata))
			}
			w := httptest.NewRecorder()
			go func() {
				defer close(operationDone)
				f.s.Handler().ServeHTTP(w, req.WithContext(ctx))
			}()
			drainResult := make(chan error, 1)
			go func() {
				defer close(drainDone)
				select {
				case <-waiting:
					q := MigrationDiskRequest{Action: "reserve-cutover", Name: "other", InstanceID: uuid.NewString(), Token: uuid.NewString(), ReceiverPeer: "frontend"}
					if _, err := f.c.MigrationDisk(ctx, q, nil, nil); err == nil || !strings.Contains(err.Error(), "target busy") {
						drainResult <- fmt.Errorf("cutover during %s: %v", action, err)
						return
					}
					drainResult <- f.c.Drain(ctx)
				case <-ctx.Done():
					drainResult <- ctx.Err()
				}
			}()
			select {
			case err := <-drainResult:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(time.Second):
				t.Fatal("runner drain blocked behind a payload waiter")
			}
			release()
			<-operationDone
			if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "runner is draining") {
				t.Fatalf("unadmitted storage operation: HTTP %d: %s", w.Code, w.Body.String())
			}
			if f.contents() != "unique guest data, not the base" {
				t.Fatal("unadmitted storage operation changed the disk")
			}
		})
	}
}

func TestColdHydrateReclaimsPartialDiskBeforeSpaceCheck(t *testing.T) {
	f := newColdFixture(t)
	want := f.contents()
	f.must("offload", "cold")
	r, err := f.s.readCold(f.q)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a crash during receive, before a candidate is journaled.
	partial := filepath.Join(f.s.coldStageDir(f.q.Name), "receive", r.Object.ID, "disk")
	f.volume(partial, []byte("incomplete"), "", "")
	r.Phase, r.Object.Size = "restoring", math.MaxInt64
	if err := f.s.writeCold(f.q, r); err != nil {
		t.Fatal(err)
	}
	if _, err := f.call("hydrate"); err == nil || !strings.Contains(err.Error(), "available disk space") {
		t.Fatalf("expected insufficient space: %v", err)
	}
	if _, err := os.Stat(partial); !os.IsNotExist(err) {
		t.Fatalf("partial disk still consumes space: %v", err)
	}
	r.Object.Size = int64(len(want))
	if err := f.s.writeCold(f.q, r); err != nil {
		t.Fatal(err)
	}
	f.must("hydrate", "hot")
	if f.contents() != want {
		t.Fatal("restored partial disk")
	}
}

func TestColdDiskRoundtripAndNextGeneration(t *testing.T) {
	f := newColdFixture(t)
	want := f.contents()
	f.must("offload", "cold")
	if _, err := os.Stat(f.disk); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("offload retained live disk", err)
	}
	if err := f.s.coldStartFence(f.q); err == nil {
		t.Fatal("cold disk admitted start")
	}
	f.failGet = true
	if _, err := f.call("hydrate"); err == nil {
		t.Fatal("unreachable remote hydrated")
	}
	if _, err := os.Stat(f.disk); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("failed hydration published disk", err)
	}
	f.failGet = false
	f.must("hydrate", "hot")
	if got := f.contents(); got != want {
		t.Fatalf("restored %q want %q", got, want)
	}
	if err := f.s.coldStartFence(f.q); err != nil {
		t.Fatal(err)
	}
	// A second stop must offload the current content, never reuse the old copy.
	if err := os.WriteFile(filepath.Join(f.disk, "rootfs.img"), []byte("second generation changes"), 0600); err != nil {
		t.Fatal(err)
	}
	f.must("offload", "cold")
	if len(f.objects) != 1 {
		t.Fatalf("old instance generations retained: %d", len(f.objects))
	}
	f.must("hydrate", "hot")
	if f.contents() != "second generation changes" {
		t.Fatal("restored stale generation")
	}
	f.must("purge", "hot")
	if len(f.objects) != 0 {
		t.Fatal("purge left remote object")
	}
	if _, err := os.Stat(f.s.coldMarker(f.q.Name)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("purge left fence", err)
	}
}

func FuzzColdDiskSequence(f *testing.F) {
	f.Add([]byte{0, 6, 2})
	f.Add([]byte{0, 1, 1, 2, 3, 4, 0, 3, 2, 5})
	f.Add([]byte{4, 3, 0, 6, 6, 2, 0, 2})
	f.Fuzz(func(t *testing.T, steps []byte) {
		fixture := newColdFixture(t)
		want := fixture.contents()
		for i, b := range steps[:min(len(steps), 16)] {
			r, err := fixture.s.readCold(fixture.q)
			if err != nil {
				t.Fatal(err)
			}
			_, statErr := os.Stat(fixture.disk)
			op := b % 7
			action := [...]string{"offload", "hydrate", "hydrate", "purge", "offload", "unknown", "hydrate"}[op]
			fixture.failGet, fixture.failPut = op == 1, op == 4
			fail := false
			inspect := storage.InspectSubvolume
			switch op {
			case 0, 4:
				fail = r != nil && r.Phase == coldRestoring || fixture.failPut && statErr == nil
			case 1, 3:
				fail = statErr != nil
			case 5:
				fail = true
			case 6:
				// Stop after rename, before the hot journal. Repeating this
				// also interrupts recovery of the already published candidate.
				fail = r != nil
				storage.InspectSubvolume = func(ctx context.Context, path string) (storage.SubvolumeIdentity, error) {
					if path == fixture.disk {
						return storage.SubvolumeIdentity{}, errors.New("interrupted publication")
					}
					return inspect(ctx, path)
				}
			}
			_, err = fixture.call(action)
			storage.InspectSubvolume = inspect
			if (err != nil) != fail {
				t.Fatalf("step %d (%d): %s: %v, want failure=%t", i, op, action, err, fail)
			}
			r, err = fixture.s.readCold(fixture.q)
			if err != nil {
				t.Fatal(err)
			}
			startable := r == nil || r.Phase == coldHot || r.Phase == coldPurged
			if err := fixture.s.coldStartFence(fixture.q); (err == nil) != startable {
				t.Fatalf("step %d: want startable=%t, fence: %v", i, startable, err)
			}
			if startable {
				if fixture.contents() != want {
					t.Fatal("lost local changes")
				}
				want += "!"
				if err := os.WriteFile(filepath.Join(fixture.disk, "rootfs.img"), []byte(want), 0600); err != nil {
					t.Fatal(err)
				}
			}
		}
		fixture.failGet, fixture.failPut = false, false
		fixture.must("hydrate", "hot")
		fixture.must("purge", "hot")
		if fixture.contents() != want || len(fixture.objects) != 0 {
			t.Fatal("lost guest changes or leaked generation after recovery")
		}
	})
}

func TestColdDiskOffloadRestart(t *testing.T) {
	for _, point := range []string{"initial-journal", "put-without-reply", "before-disk-removal", "disk-removed"} {
		t.Run(point, func(t *testing.T) {
			f := newColdFixture(t)
			want := f.contents()
			// Abort the HTTP handler, bypassing the ordinary error recovery path.
			interrupted := make(chan struct{})
			abort := func() error {
				close(interrupted)
				panic(http.ErrAbortHandler)
			}
			snapshot, remove := storage.SnapshotSubvolume, storage.DeleteSubvolume
			switch point {
			case "initial-journal":
				storage.SnapshotSubvolume = func(context.Context, string, string, bool) error { return abort() }
			case "put-without-reply":
				f.putWait = func(context.Context) error { return abort() }
			case "before-disk-removal":
				storage.DeleteSubvolume = func(context.Context, string, storage.SubvolumeIdentity) error { return abort() }
			case "disk-removed":
				storage.DeleteSubvolume = func(ctx context.Context, path string, id storage.SubvolumeIdentity) error {
					if err := remove(ctx, path, id); err != nil {
						return err
					}
					return abort()
				}
			}
			if _, err := f.call("offload"); err == nil {
				t.Fatal("interrupted offload acknowledged")
			}
			select {
			case <-interrupted:
			default:
				t.Fatal("offload failed before reaching interruption point")
			}
			storage.SnapshotSubvolume, storage.DeleteSubvolume, f.putWait = snapshot, remove, nil
			f.s = NewServer(nil, f.s.config)
			f.c = receiptHTTPClient(t, f.s.Handler())
			phase := "offloading"
			if point == "before-disk-removal" || point == "disk-removed" {
				phase = "evicting"
			}
			if point == "disk-removed" {
				if _, err := os.Stat(f.disk); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("expected evicted disk, got %v", err)
				}
			} else {
				if f.contents() != want {
					t.Fatal("local copy changed before eviction")
				}
				f.failGet = true // Local recovery must not require remote storage.
			}
			status, err := f.call("status")
			if err != nil || status.Phase != phase || !status.JournalPresent || status.Remote != (point != "initial-journal") {
				t.Fatalf("restart status: %+v, %v", status, err)
			}
			f.must("hydrate", "hot")
			if f.contents() != want {
				t.Fatal("recovered the wrong disk contents")
			}
			f.must("purge", "hot")
			if len(f.objects) != 0 {
				t.Fatal("remote generation leaked after recovery")
			}
		})
	}
}

func TestColdDiskUploadFailureRetainsLocalAndTracksRemote(t *testing.T) {
	f := newColdFixture(t)
	want := f.contents()
	f.failPut = true
	if _, err := f.call("offload"); err == nil {
		t.Fatal("lost ack reported success")
	}
	if f.contents() != want {
		t.Fatal("upload failure changed local disk")
	}
	status, err := f.call("status")
	if err != nil || status.Phase != "hot" || !status.Remote {
		t.Fatal(status, err)
	}
	f.failGet = true
	f.must("hydrate", "hot")
	if err := f.s.coldStartFence(f.q); err != nil {
		t.Fatal(err)
	}
	f.failDelete = true
	if _, err := f.call("purge"); err == nil {
		t.Fatal("remote absence assumed after error")
	}
	if _, err := os.Stat(f.s.coldMarker(f.q.Name)); err != nil {
		t.Fatal("lost remote ownership", err)
	}
	// Local loss must not promote an old remote generation to authority.
	if err := os.RemoveAll(f.disk); err != nil {
		t.Fatal(err)
	}
	f.failGet = false
	if _, err := f.call("hydrate"); err == nil {
		t.Fatal("used stale remote fallback")
	}
}

func TestColdDiskRecoveryPublicationAndPurge(t *testing.T) {
	for _, point := range []string{"eviction-intent", "receive-candidate", "published", "purge-marker"} {
		t.Run(point, func(t *testing.T) {
			f := newColdFixture(t)
			want := f.contents()
			f.must("offload", "cold")
			r, err := f.s.readCold(f.q)
			if err != nil {
				t.Fatal(err)
			}
			switch point {
			case "eviction-intent":
				// The live disk was removed, but the final cold phase was not synced.
				r.Phase = "evicting"
			case "receive-candidate", "published":
				r.Phase = "restoring"
				path := filepath.Join(f.s.coldStageDir(f.q.Name), "candidate")
				r.Candidate = f.volume(path, []byte(want), "", "")
				if point == "published" {
					if err := os.Rename(path, f.disk); err != nil {
						t.Fatal(err)
					}
				}
			case "purge-marker":
				f.must("hydrate", "hot")
				r, err = f.s.readCold(f.q)
				if err != nil {
					t.Fatal(err)
				}
				delete(f.objects, r.Object.ID)
				r.Remote = false
				r.Phase = "purged"
			}
			if err := f.s.writeCold(f.q, r); err != nil {
				t.Fatal(err)
			}
			if point == "purge-marker" {
				if err := os.Remove(f.s.coldMarker(f.q.Name)); err != nil {
					t.Fatal(err)
				}
			}
			f.must("hydrate", "hot")
			if f.contents() != want {
				t.Fatal("recovery lost disk contents")
			}
		})
	}
}

func TestColdDiskIncarnationAndLocalIdentityFence(t *testing.T) {
	f := newColdFixture(t)
	old := f.q
	old.Action = "offload"
	old.ExpectedDisk = storage.SubvolumeIdentity{UUID: uuid.NewString(), ID: "old-subvolume"}
	if _, err := f.c.ColdDisk(context.Background(), old); err == nil {
		t.Fatal("old disk incarnation evicted replacement disk")
	}
	if len(f.objects) != 0 || f.contents() != "unique guest data, not the base" {
		t.Fatal("rejected stale offload changed local or remote data")
	}
	f.must("offload", "cold")
	other := f.q
	other.InstanceID = uuid.NewString()
	other.Action = "delete"
	if _, err := f.c.ColdDisk(context.Background(), other); err == nil {
		t.Fatal("different incarnation deleted remote")
	}
	f.must("hydrate", "hot")
	if err := os.RemoveAll(f.disk); err != nil {
		t.Fatal(err)
	}
	f.volume(f.disk, []byte("unrelated replacement"), "", "")
	if _, err := f.call("hydrate"); err == nil {
		t.Fatal("accepted unrelated local disk")
	}
	if err := f.s.coldStartFence(f.q); err == nil {
		t.Fatal("replacement disk admitted start")
	}
}

func TestDiskAdmissionRejectsStaleIncarnationBehindHAFence(t *testing.T) {
	f := newColdFixture(t)
	f.s.config.MigrationStoreDir = t.TempDir()
	if err := f.s.installHAStartFence(t.Context(), testHAFence()); err != nil {
		t.Fatal(err)
	}
	f.must("status", "hot")
	for _, action := range []string{"offload", "hydrate", "purge", "delete", "fence-delete"} {
		if _, err := f.call(action); err == nil || !strings.Contains(err.Error(), "HA binding") {
			t.Errorf("cold %s: expected HA rejection, got %v", action, err)
		}
	}
	if _, err := os.Lstat(f.s.coldDeletedPath(f.q)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected deletion tombstone: %v", err)
	}
	for _, action := range []string{"prepare", "cleanup", "discard", "publish", "drop-precopy", "index-refresh", "index-confirmed"} {
		q := MigrationDiskRequest{Name: f.q.Name, InstanceID: f.q.InstanceID, Token: uuid.NewString(), Action: action, PreCopy: action == "drop-precopy"}
		if _, err := f.c.MigrationDisk(t.Context(), q, nil, nil); err == nil || !strings.Contains(err.Error(), "HA binding") {
			t.Errorf("migration %s: expected HA rejection, got %v", action, err)
		}
	}
}

func TestDeletionProofBlockedByLaterHAFence(t *testing.T) {
	f := newColdFixture(t)
	q := resultRequest(receiptRequest(t))
	q.InstanceID = f.q.InstanceID
	if _, err := f.c.ResolveInstanceStart(t.Context(), q); err != nil {
		t.Fatal(err)
	}
	f.must("fence-delete", "hot")
	for _, fenced := range []bool{false, true} {
		if fenced {
			if err := f.s.installHAStartFence(t.Context(), testHAFence()); err != nil {
				t.Fatal(err)
			}
		}
		for proof, err := range map[string]error{
			"storage-idle": f.c.VerifyInstanceIdle(t.Context(), q.Name),
			"cleanup-v1":   VerifyCleanup(t.Context(), f.s.config, q),
			"cleanup-v2":   f.c.VerifyInstanceAbsent(t.Context(), q),
		} {
			if (err != nil) != fenced || err != nil && !strings.Contains(err.Error(), "HA binding") {
				t.Errorf("%s fenced=%t: %v", proof, fenced, err)
			}
		}
	}
}

func TestColdDiskDeleteFencesLateOffload(t *testing.T) {
	for _, action := range []string{"delete", "fence-delete"} {
		t.Run(action, func(t *testing.T) {
			f := newColdFixture(t)
			late := f.q
			late.Action = "offload"
			late.ExpectedDisk, _ = storage.InspectSubvolume(context.Background(), f.disk)
			f.must(action, "hot")
			if _, err := f.c.ColdDisk(context.Background(), late); err == nil {
				t.Fatal("late offload recreated remote state after acknowledged deletion")
			}
			if len(f.objects) != 0 {
				t.Fatal("late offload uploaded deleted incarnation")
			}
			// The service can now remove the old directory and create a new incarnation.
			if err := os.RemoveAll(f.disk); err != nil {
				t.Fatal(err)
			}
			f.volume(f.disk, []byte("replacement instance"), "", "")
			f.q.InstanceID = uuid.NewString()
			f.must("offload", "cold")
			f.s.stop = func(context.Context, StopRequest) error {
				t.Error("late stop reached successor runtime")
				return errors.New("unexpected stop")
			}
			if err := f.c.StopInstanceVM(context.Background(), StopRequest{Name: late.Name, InstanceID: late.InstanceID}); err != nil {
				t.Fatal("late legacy stop", err)
			}
		})
	}
}

func TestColdDiskDeletedIncarnationReplaysClosedStart(t *testing.T) {
	f := newColdFixture(t)
	req := receiptRequest(t)
	req.InstanceID = f.q.InstanceID
	ctx := context.Background()
	result, err := f.c.ResolveInstanceStart(ctx, resultRequest(req))
	if err != nil || result.Outcome != StartAbsent {
		t.Fatalf("close attempt: %+v %v", result, err)
	}
	f.must("fence-delete", "hot")
	result, err = f.c.StartInstanceVM(ctx, req)
	if err != nil || result.Outcome != StartAbsent {
		t.Fatalf("replay closed attempt after deletion: %+v %v", result, err)
	}
	req.RequestID = uuid.NewString()
	if _, err := f.c.StartInstanceVM(ctx, req); err == nil {
		t.Fatal("new start bypassed deletion fence")
	}
}

func TestColdDiskOldRunnerFailsWithUpgradeAdvice(t *testing.T) {
	c := receiptHTTPClient(t, http.NotFoundHandler())
	_, err := c.ColdDisk(context.Background(), ColdRequest{Name: "demo", InstanceID: uuid.NewString(), Action: "delete"})
	if err == nil || !strings.Contains(err.Error(), "upgrade srv-vm-runner") {
		t.Fatalf("old runner: %v", err)
	}
}

func TestColdDiskProofFenceRefusesHiddenJournal(t *testing.T) {
	f := newColdFixture(t)
	f.must("offload", "cold")
	if err := os.Remove(f.s.coldMarker(f.q.Name)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.call("fence-delete"); err == nil {
		t.Fatal("hidden root journal accepted by proof fence")
	}
	if len(f.objects) != 1 {
		t.Fatal("proof fence erased remote data")
	}
	f.must("hydrate", "hot")
}

func TestColdDiskSerializesLateStart(t *testing.T) {
	f := newColdFixture(t)
	entered, release := make(chan struct{}), make(chan struct{})
	f.putWait = func(ctx context.Context) error {
		close(entered)
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	offload := make(chan error, 1)
	go func() { _, err := f.call("offload"); offload <- err }()
	<-entered
	statusCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	statusReq := f.q
	statusReq.Action = "status"
	status, statusErr := f.c.ColdDisk(statusCtx, statusReq)
	cancel()
	if statusErr != nil || status.Phase != "offloading" || !status.Remote {
		close(release)
		<-offload
		t.Fatalf("status blocked or lost in-flight phase: %+v %v", status, statusErr)
	}
	req := receiptRequest(t)
	req.InstanceID = f.q.InstanceID
	started := make(chan error, 1)
	go func() { _, err := f.c.StartInstanceVM(context.Background(), req); started <- err }()
	select {
	case err := <-started:
		close(release)
		<-offload
		t.Fatalf("start crossed active transfer: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	if err := <-offload; err != nil {
		t.Fatal(err)
	}
	if err := <-started; err == nil {
		t.Fatal("late start admitted after disk eviction")
	}
	f.must("hydrate", "hot")
}

func TestColdDiskSkipsBrokenUnrelatedBase(t *testing.T) {
	f := newColdFixture(t)
	broken := filepath.Join(filepath.Dir(f.s.config.InstancesDir), "image-bases", strings.Repeat("0", 64), "disk")
	if err := os.MkdirAll(broken, 0700); err != nil {
		t.Fatal(err)
	}
	want := f.contents()
	f.must("offload", "cold")
	f.must("hydrate", "hot")
	if f.contents() != want {
		t.Fatal("full-send fallback changed disk contents")
	}
}

func TestNativeMigrationSnapshotAndIncarnation(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("private migration store trust requires root")
	}
	f := newColdFixture(t)
	root, err := os.MkdirTemp("/root", "srv-migration-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	f.s.config.MigrationStoreDir = root
	oldRequire, oldFS := storage.RequireBtrfs, storage.FilesystemUUID
	t.Cleanup(func() { storage.RequireBtrfs, storage.FilesystemUUID = oldRequire, oldFS })
	storage.RequireBtrfs = storage.ValidatePath
	storage.FilesystemUUID = func(string) (string, error) { return "same-filesystem", nil }
	ctx := context.Background()
	basePath := filepath.Join(filepath.Dir(f.s.config.InstancesDir), "image-bases", strings.Repeat("a", 64), "disk")
	base := f.volume(basePath, []byte("common base"), "", "")
	st, err := os.Stat(f.disk)
	if err != nil {
		t.Fatal(err)
	}
	ino := st.Sys().(*syscall.Stat_t).Ino
	f.idsMu.Lock()
	id := f.ids[ino]
	id.ParentUUID = base.UUID
	f.ids[ino] = id
	f.idsMu.Unlock()
	q := MigrationDiskRequest{Action: "prepare", Name: f.q.Name, InstanceID: f.q.InstanceID, Token: uuid.NewString(), ExpectedDisk: id}
	check := q
	check.Action = "check"
	check.DirectBtrfs = true
	// An incoming transfer owns this namespace flock until its stream ends.
	// The real runner's sender/preflight path must not wait for that stream.
	receiveLock, err := os.OpenFile(filepath.Join(root, ".lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer receiveLock.Close()
	if err := syscall.Flock(int(receiveLock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	checkCtx, cancel := context.WithTimeout(ctx, time.Second)
	_, err = f.c.MigrationDisk(checkCtx, check, nil, nil)
	cancel()
	if err != nil {
		t.Fatal("runner preflight waited for an incoming transfer", err)
	}
	if err := syscall.Flock(int(receiveLock.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	// Publication's provenance must coexist with the real lifecycle scanner;
	// otherwise a migrated guest cannot start or migrate onward.
	if err := atomicColdJSON(f.s.migrationImportPath(q.Name), migrationDiskReceipt{InstanceID: q.InstanceID, LocalDisk: id}, 0600); err != nil {
		t.Fatal(err)
	}
	if err := f.s.storageIdleLocked(q.Name); err != nil {
		t.Fatal("migration provenance blocked lifecycle admission", err)
	}
	prepared, err := f.c.MigrationDisk(ctx, q, nil, nil)
	if err != nil || prepared.Transfer.Base == nil || prepared.Transfer.Base.UUID != base.UUID || prepared.Transfer.Disk.Parent != base.UUID {
		t.Fatalf("prepare shared base: %+v %v", prepared, err)
	}
	retry, err := f.c.MigrationDisk(ctx, q, nil, nil)
	if err != nil || retry.Transfer.Disk != prepared.Transfer.Disk || *retry.Transfer.Base != *prepared.Transfer.Base {
		t.Fatalf("prepare retry changed snapshot: %+v %v", retry, err)
	}
	other := q
	other.InstanceID = uuid.NewString()
	if _, err := f.c.MigrationDisk(ctx, other, nil, nil); err == nil {
		t.Fatal("adopted another incarnation's prepared snapshot")
	}
	q.Action = "cleanup"
	if _, err := f.c.MigrationDisk(ctx, q, nil, nil); err != nil {
		t.Fatal(err)
	}
	if f.contents() != "unique guest data, not the base" {
		t.Fatal("cleanup changed live source disk")
	}
	if _, err := os.Stat(basePath); err != nil {
		t.Fatal("cleanup removed shared image base", err)
	}
}

func TestPreCopySourceRuntimeFloor(t *testing.T) {
	f := newColdFixture(t)
	f.s.config.MigrationStoreDir = t.TempDir()
	id := f.volume(f.disk, []byte("live"), "", "")
	q := MigrationDiskRequest{Action: "prepare", Name: f.q.Name, InstanceID: f.q.InstanceID, Token: uuid.NewString(), ExpectedDisk: id, PreCopy: true}
	old := checkPreCopySpace
	t.Cleanup(func() { checkPreCopySpace = old })
	available := storage.DiskRuntimeFloorBytes - 1
	checkPreCopySpace = func(path string, payload int64) error {
		if path != f.disk || payload != 0 {
			t.Fatalf("snapshot admission: path=%s payload=%d", path, payload)
		}
		return storage.CheckAvailableSpace(available, payload)
	}
	prepare := func(req MigrationDiskRequest) (MigrationDiskResult, error) {
		result, _, err := f.s.migrationDiskLocked(t.Context(), req, nil, t.Context)
		return result, err
	}
	denied := func(req MigrationDiskRequest) {
		t.Helper()
		if _, err := prepare(req); err == nil || !strings.Contains(err.Error(), "available disk") {
			t.Fatalf("low-space prepare: %v", err)
		}
		if _, err := os.Lstat(f.s.migrationSource(req)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("denied generation staged: %v", err)
		}
	}
	denied(q)
	t.Run("packed generations", func(t *testing.T) {
		previous := checkPreCopySpace
		defer func() { checkPreCopySpace = previous }()
		packed := q
		packed.Plan = &MigrationPlan{Layout: strings.Repeat("a", 64), Job: uuid.NewString(), Start: "boot", Size: 2 << 20, Parts: []MigrationPart{{Size: 1 << 20}, {ID: "db", Size: 1 << 20}}}
		free := storage.DiskRuntimeFloorBytes + packed.Plan.Size
		dir := f.s.migrationSource(packed)
		checkPreCopySpace = func(path string, payload int64) error {
			if path != f.s.config.MigrationStoreDir {
				t.Fatalf("wrong staging path %s", path)
			}
			if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("interrupted candidate still present at capacity check: %v", err)
			}
			return storage.CheckAvailableSpace(free, payload)
		}
		interrupt := func() {
			t.Helper()
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, ".cold-state-tmp"), []byte("partial"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		interrupt()
		denied(packed)
		if err := packed.Plan.checkCutover(t.Context(), packed, f.s.config.MigrationStoreDir); err != nil {
			t.Fatal(err)
		}
		free--
		packed.Previous = uuid.NewString()
		interrupt()
		denied(packed)
		if err := packed.Plan.checkCutover(t.Context(), packed, f.s.config.MigrationStoreDir); err == nil {
			t.Fatal("accepted cutover without space for the final generation")
		}
	})
	available++
	parent, err := prepare(q)
	if err != nil {
		t.Fatal(err)
	}
	available--
	next := q
	next.Previous, next.Token = q.Token, uuid.NewString()
	denied(next)
	if retry, err := prepare(q); err != nil || retry.Transfer.Disk != parent.Transfer.Disk {
		t.Fatalf("parent retry changed: %+v %v", retry, err)
	}
	snap, err := storage.ValidateDiskSubvolume(t.Context(), filepath.Join(f.s.migrationSource(q), "disk"))
	if err != nil || snap.UUID != parent.Transfer.Disk.UUID {
		t.Fatalf("parent snapshot changed: %+v %v", snap, err)
	}
}

func TestPreCopyCancelledBeforeManifest(t *testing.T) {
	f := newColdFixture(t)
	f.s.config.MigrationStoreDir = t.TempDir()
	id := f.volume(f.disk, []byte("live"), "", "")
	q := MigrationDiskRequest{Action: "prepare", Name: f.q.Name, InstanceID: f.q.InstanceID, Token: uuid.NewString(), ExpectedDisk: id, PreCopy: true}
	ctx, release, err := f.s.lockMigrationSource(t.Context(), q.Name)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	storage.RequireReadonly = func(context.Context, string) error {
		checkPreCopyLocks(t, f.s, q.Name)
		cancel()
		return ctx.Err()
	}
	w := httptest.NewRecorder()
	f.s.withDiskAdmission(ctx, w, q.Name, false, func(locked context.Context, releaseName func() context.Context) {
		if _, _, err := f.s.migrationDiskLocked(locked, q, nil, releaseName); !errors.Is(err, context.Canceled) {
			t.Fatalf("prepare: %v", err)
		}
	})
	if w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	if _, err := os.Stat(f.s.migrationSource(q)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("live snapshot left behind: %v", err)
	}
}

func checkPreCopyLocks(t *testing.T, s *Server, name string) {
	t.Helper()
	for file, want := range map[string]error{"lock": nil, "migration-source.lock": unix.EWOULDBLOCK} {
		f, err := os.Open(filepath.Join(s.receiptDir(name), file))
		if err != nil {
			t.Error(err)
			continue
		}
		err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		f.Close()
		if !errors.Is(err, want) {
			t.Errorf("live transfer lock %s: got %v, want %v", file, err, want)
		}
	}
}

type preCopyResponse struct {
	*httptest.ResponseRecorder
	check func()
}

func (w preCopyResponse) Write(p []byte) (int, error) {
	if w.Body.Len() == 0 {
		w.check()
	}
	return w.ResponseRecorder.Write(p)
}

func TestColdOffloadOriginalImageBase(t *testing.T) {
	for _, scenario := range []string{"template-collected", "base-missing", "base-replaced", "base-writable", "base-received", "base-received-local", "legacy"} {
		t.Run(scenario, func(t *testing.T) {
			f := newColdFixture(t)
			digest := strings.Repeat("a", 64)
			path := filepath.Join(filepath.Dir(f.s.config.InstancesDir), "image-bases", digest, "disk")
			base := f.volume(path, []byte("original immutable image"), "", "")
			identity := storage.ImageBase{Digest: digest, UUID: base.UUID}
			// The template's UUID is deliberately not the image's UUID. Its
			// subvolume has already been collected; only provenance survives.
			id := f.volume(f.disk, []byte("prepared template plus guest changes"), uuid.NewString(), "")
			if scenario == "legacy" {
				st, _ := os.Stat(f.disk)
				id.ParentUUID = base.UUID
				f.idsMu.Lock()
				f.ids[st.Sys().(*syscall.Stat_t).Ino] = id
				f.idsMu.Unlock()
			} else if err := storage.WriteImageBase(f.disk, identity); err != nil {
				t.Fatal(err)
			}
			switch scenario {
			case "base-missing":
				if err := os.RemoveAll(path); err != nil {
					t.Fatal(err)
				}
			case "base-replaced":
				f.volume(path, []byte("different image at same pathname"), "", "")
			case "base-received":
				// Btrfs send emits the received UUID, not the local UUID.
				// The SSH uploader does not support such image parents yet.
				f.volume(path, []byte("original immutable image"), "", identity.UUID)
			case "base-received-local":
				received := f.volume(path, []byte("original immutable image"), "", uuid.NewString())
				identity.UUID = received.UUID
				if err := storage.WriteImageBase(f.disk, identity); err != nil {
					t.Fatal(err)
				}
			case "base-writable":
				storage.RequireReadonly = func(_ context.Context, p string) error {
					if p == path {
						return errors.New("writable base")
					}
					return nil
				}
			}
			wantParent := ""
			if scenario == "template-collected" || scenario == "legacy" {
				wantParent = base.UUID
			}
			for round := 0; round < 2; round++ {
				f.must("offload", "cold")
				found := false
				for objectID, data := range f.objects {
					if string(data) == "prepared template plus guest changes" {
						found = true
						if got := f.manifests[objectID].Parent; got != wantParent {
							t.Fatalf("round %d: remote parent %q, want %q", round, got, wantParent)
						}
					}
				}
				if !found {
					t.Fatal("guest object not published")
				}
				f.must("hydrate", "hot")
				if f.getParent != wantParent {
					t.Fatalf("round %d: hydration parent %q, want %q", round, f.getParent, wantParent)
				}
				if f.contents() != "prepared template plus guest changes" {
					t.Fatal("roundtrip lost template or guest changes")
				}
				if scenario != "legacy" {
					if got, err := storage.ReadImageBase(f.disk); err != nil || got != identity {
						t.Fatalf("roundtrip lost image identity: %+v %v", got, err)
					}
				}
				if round == 0 && scenario != "legacy" {
					// Explicit purge drops the journal's remembered base; the
					// next offload must rediscover it from the hydrated disk.
					f.must("purge", "hot")
				}
			}
		})
	}
}

func TestIndexedPublicationExpiry(t *testing.T) {
	root := t.TempDir()
	s := NewServer(nil, ServerConfig{MigrationStoreDir: root})
	q := MigrationDiskRequest{Action: "publish", Name: "demo", Token: uuid.NewString(), SourceID: uuid.NewString(), ReceiverLogin: "alice", ReceiverPeer: "source"}
	q.Transfer = MigrationDisk{Disk: coldstore.Object{ID: q.Token}, Index: &coldstore.IndexSpec{}}
	bound := migrationDiskReceipt{Name: q.Name, InstanceID: q.SourceID, ReceiverLogin: q.ReceiverLogin, ReceiverPeer: q.ReceiverPeer, Transfer: q.Transfer}
	path := filepath.Join(root, ".incoming-"+q.Token)
	for _, stamp := range []time.Time{{}, time.Now().Add(time.Hour), time.Now().Add(-time.Minute)} {
		receipt := bound
		receipt.ReceivedAt = stamp
		if err := atomicColdJSON(path, receipt, 0600); err != nil {
			t.Fatal(err)
		}
		if complete, err := beginMigrationReceive(root, path, bound); err != nil || !complete {
			t.Fatal(complete, err)
		}
		if _, _, err := s.migrationDiskLocked(t.Context(), q, nil, nil); err == nil || !strings.Contains(err.Error(), "grant expired") {
			t.Fatalf("stamp %v: %v", stamp, err)
		}
	}
}

func TestPreCopyReceiveOwner(t *testing.T) {
	root := t.TempDir()
	q := MigrationDiskRequest{Action: "drop-precopy", Name: "demo", PreCopy: true, InstanceID: uuid.NewString(), Token: uuid.NewString(), ReceiverPeer: "source", ReceiverLogin: "alice@example.com"}
	path := filepath.Join(root, ".precopy-"+q.Token)
	bound := migrationDiskReceipt{Name: q.Name, InstanceID: q.InstanceID, ReceiverPeer: q.ReceiverPeer, ReceiverLogin: q.ReceiverLogin, Transfer: MigrationDisk{Disk: coldstore.Object{ID: q.Token}}}
	if _, err := beginMigrationReceive(root, path, bound); err != nil {
		t.Fatal(err)
	}
	s := NewServer(nil, ServerConfig{MigrationStoreDir: root})
	for _, complete := range []bool{false, true} {
		if complete {
			if err := os.Rename(path+".intent", path); err != nil {
				t.Fatal(err)
			}
		}
		for _, change := range []func(*MigrationDiskRequest){
			func(r *MigrationDiskRequest) { r.ReceiverLogin = "bob@example.com" },
			func(r *MigrationDiskRequest) { r.ReceiverPeer = "other" },
			func(r *MigrationDiskRequest) { r.ReceiverPeer, r.ReceiverAdmin = "other", true },
		} {
			other := q
			change(&other)
			if _, _, err := s.migrationDiskLocked(t.Context(), other, nil, nil); err == nil || !strings.Contains(err.Error(), "cleanup receipt mismatch") {
				t.Fatalf("foreign cleanup (complete=%t): %v", complete, err)
			}
			forged := bound
			forged.ReceiverLogin, forged.ReceiverPeer = other.ReceiverLogin, other.ReceiverPeer
			if _, err := beginMigrationReceive(root, path, forged); err == nil {
				t.Fatal("foreign retry rebound the receiver")
			}
		}
		stopped := q
		stopped.Action, stopped.PreCopy = "receive-disk", false
		if _, _, err := s.migrationDiskLocked(t.Context(), stopped, nil, nil); err == nil || !strings.Contains(err.Error(), "reserved") {
			t.Fatalf("stopped receive claimed live token: %v", err)
		}
		retry := bound
		retry.ReceiverLogin = strings.ToUpper(bound.ReceiverLogin)
		if ready, err := beginMigrationReceive(root, path, retry); err != nil || ready != complete {
			t.Fatalf("owner retry: ready=%t err=%v", ready, err)
		}
	}
	q.ReceiverLogin = "ALICE@example.com"
	if !bound.permitsReceiver(q) {
		t.Fatal("rejected original login")
	}
	q.ReceiverLogin, q.ReceiverAdmin = "admin@example.com", true
	if !bound.permitsReceiver(q) || (migrationDiskReceipt{}).permitsReceiver(q) {
		t.Fatal("admin must still have a bound receipt")
	}
}

func TestNativeMigrationRejectsLegacyCheck(t *testing.T) {
	s := NewServer(nil, ServerConfig{})
	q := MigrationDiskRequest{Action: "check", Name: "legacy", InstanceID: uuid.NewString(), Token: uuid.NewString()}
	// The direct-Btrfs backend already advertised direct_btrfs, but did not
	// bind receipts. Send its wire request without the current client.
	for _, direct := range []bool{false, true} {
		q.DirectBtrfs = direct
		metadata, err := json.Marshal(q)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/vm/migration-disk-v1", nil)
		req.Header.Set("X-Srv-Migration", string(metadata))
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, req)
		if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "upgrade backend") {
			t.Fatalf("legacy check direct=%t: HTTP %d: %s", direct, w.Code, w.Body.String())
		}
	}
	for _, bound := range []bool{false, true} {
		c := receiptHTTPClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req MigrationDiskRequest
			if json.Unmarshal([]byte(r.Header.Get("X-Srv-Migration")), &req) != nil || !req.BoundReceipts {
				t.Error("client omitted bound receipts request")
			}
			_ = json.NewEncoder(w).Encode(MigrationDiskResult{SerializedPayload: true, DirectBtrfs: true, BoundReceipts: bound})
		}))
		_, err := c.MigrationDisk(t.Context(), q, nil, nil)
		if bound && err != nil || !bound && (err == nil || !strings.Contains(err.Error(), "upgrade runner")) {
			t.Fatalf("runner check bound=%t: %v", bound, err)
		}
	}
}

func TestNativeMigrationFilesystemIntegration(t *testing.T) {
	source, other := os.Getenv("COLDSTORE_TEST_SOURCE"), os.Getenv("COLDSTORE_TEST_REMOTE")
	if source == "" || other == "" || os.Geteuid() != 0 {
		t.Skip("requires root and two disposable Btrfs filesystems via COLDSTORE_TEST_SOURCE/REMOTE")
	}
	root, err := os.MkdirTemp(source, "runner-filesystem-")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	t.Cleanup(func() {
		if err := storage.RemoveTree(ctx, root); err != nil {
			t.Error(err)
		}
	})
	instances := filepath.Join(root, "instances")
	if err := storage.CreateSubvolume(ctx, instances); err != nil {
		t.Fatal(err)
	}
	s := NewServer(nil, ServerConfig{InstancesDir: instances, JailerBaseDir: filepath.Join(root, "jailer")})
	// The source directory and instances live in different subvolumes of one
	// filesystem. The other directory must belong to a separate filesystem.
	for _, tc := range []struct {
		store string
		code  int
	}{{source, http.StatusOK}, {other, http.StatusConflict}} {
		s.config.MigrationStoreDir = tc.store
		q := MigrationDiskRequest{Action: "check", DirectBtrfs: true, BoundReceipts: true, Name: "filesystem-check", InstanceID: uuid.NewString(), Token: uuid.NewString()}
		metadata, err := json.Marshal(q)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/vm/migration-disk-v1", nil)
		req.Header.Set("X-Srv-Migration", string(metadata))
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, req)
		if w.Code != tc.code || tc.code == http.StatusConflict && !strings.Contains(w.Body.String(), "same btrfs filesystem") {
			t.Fatalf("store %s: HTTP %d: %s", tc.store, w.Code, w.Body.String())
		}
	}
	t.Run("pre-copy", func(t *testing.T) {
		preCopyBetweenFilesystems(t, source, other)
	})
}

func preCopyBetweenFilesystems(t *testing.T, source, other string) {
	ctx := context.Background()
	host := func(fs string) *Server {
		dir, err := os.MkdirTemp(fs, "pre-copy-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := storage.RemoveTree(ctx, dir); err != nil {
				t.Error(err)
			}
		})
		for _, sub := range []string{"instances/demo", "migration", ".host-locks", "jailer"} {
			if err := os.MkdirAll(filepath.Join(dir, sub), 0700); err != nil {
				t.Fatal(err)
			}
		}
		lock := filepath.Join(dir, ".host-locks/payload.lock")
		if err := os.WriteFile(lock, nil, 0660); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(lock, 0660); err != nil {
			t.Fatal(err)
		}
		s, _, _ := newRunnerShutdownTestServer(t)
		s.config.InstancesDir = filepath.Join(dir, "instances")
		s.config.MigrationStoreDir = filepath.Join(dir, "migration")
		s.config.JailerBaseDir = filepath.Join(dir, "jailer")
		return s
	}
	src, dst := host(source), host(other)
	disk := filepath.Join(src.config.InstancesDir, "demo/disk")
	if err := storage.CreateSubvolume(ctx, disk); err != nil {
		t.Fatal(err)
	}
	want := make([]byte, 4<<20)
	rand.Read(want)
	image := filepath.Join(disk, "rootfs.img")
	if err := os.WriteFile(image, want, 0600); err != nil {
		t.Fatal(err)
	}
	id, err := storage.ValidateDiskSubvolume(ctx, disk)
	if err != nil {
		t.Fatal(err)
	}
	call := func(s *Server, q MigrationDiskRequest, action string, body []byte, status int) []byte {
		t.Helper()
		q.Action = action
		wire, _ := json.Marshal(q)
		req := httptest.NewRequest(q.method(), "/vm/migration-disk-v1", bytes.NewReader(body))
		req.Header.Set("X-Srv-Migration", string(wire))
		w := httptest.NewRecorder()
		if q.PreCopy && action == "send-disk" && status == 200 {
			s.handleMigrationDisk(preCopyResponse{w, func() { checkPreCopyLocks(t, s, q.Name) }}, req)
		} else {
			s.handleMigrationDisk(w, req)
		}
		if w.Code != status {
			t.Fatalf("%s: HTTP %d: %.256s", action, w.Code, w.Body.Bytes())
		}
		return w.Body.Bytes()
	}
	prepare := func(q MigrationDiskRequest) MigrationDiskRequest {
		var result MigrationDiskResult
		if err := json.Unmarshal(call(src, q, "prepare", nil, 200), &result); err != nil {
			t.Fatal(err)
		}
		q.Transfer = result.Transfer
		return q
	}
	live := MigrationDiskRequest{Name: "demo", InstanceID: uuid.NewString(), Token: uuid.NewString(), ExpectedDisk: id, PreCopy: true, ReceiverLogin: "alice@example.com", ReceiverPeer: "source"}
	t.Run("final cleanup before intent", func(t *testing.T) {
		q := live
		q.PreCopy, q.PackedCleanup, q.Token = false, true, uuid.NewString()
		dir := src.migrationSource(q)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			call(src, q, "cleanup", nil, 200)
			if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("final staging survived cleanup: %v", err)
			}
		}
	})
	t.Run("interrupted pack creation", func(t *testing.T) {
		for step := range 3 {
			q := live
			q.Token, q.PackedCleanup = uuid.NewString(), true
			dir := src.migrationSource(q)
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			intent := preCopyIntent{InstanceID: q.InstanceID, Disk: id, Token: q.Token, Scratch: uuid.NewString()}
			path := filepath.Join(dir, intent.Scratch)
			if err := storage.CreateSubvolume(ctx, path); err != nil {
				t.Fatal(err)
			}
			if step > 0 {
				created, err := storage.InspectSubvolume(ctx, path)
				if err != nil {
					t.Fatal(err)
				}
				intent.Pack = created.UUID
			}
			if err := atomicColdJSON(filepath.Join(dir, "intent"), intent, 0600); err != nil {
				t.Fatal(err)
			}
			if step == 2 {
				if err := os.Rename(path, filepath.Join(dir, "disk")); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				call(src, q, "cleanup", nil, 200)
				if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("step %d: staging survived cleanup: %v", step, err)
				}
			}
		}
	})
	stage := src.migrationSource(live)
	if err := os.MkdirAll(stage, 0700); err != nil {
		t.Fatal(err)
	}
	call(src, live, "cleanup", nil, 200)
	call(src, live, "prepare", nil, 409) // cleanup won against a delayed prepare
	live.Token = uuid.NewString()
	stage = src.migrationSource(live)
	live = prepare(live)
	// Crash after snapshot but before manifest publication.
	if err := os.Remove(filepath.Join(stage, "manifest.json")); err != nil {
		t.Fatal(err)
	}
	foreign := live
	foreign.InstanceID = uuid.NewString()
	call(src, foreign, "cleanup", nil, 409)
	oldUUID := live.Transfer.Disk.UUID
	live = prepare(live)
	if live.Transfer.Disk.UUID == oldUUID {
		t.Fatal("adopted incomplete snapshot")
	}
	full := call(src, live, "send-disk", nil, 200)
	late := live
	late.Token = uuid.NewString()
	late.Transfer.Disk.ID = late.Token
	call(dst, late, "drop-precopy", nil, 200)
	call(dst, late, "receive-disk", full, 409)
	if _, err := os.Stat(filepath.Join(dst.config.MigrationStoreDir, ".precopy-"+late.Token+".intent")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("late receive created intent", err)
	}
	call(dst, live, "receive-disk", full, 200)
	// No binding is not authority to delete a published object. Once the
	// receipt is restored, the original login can resume the next round.
	receipt := filepath.Join(dst.config.MigrationStoreDir, ".precopy-"+live.Token)
	if err := os.Rename(receipt, receipt+".lost"); err != nil {
		t.Fatal(err)
	}
	call(dst, live, "drop-precopy", nil, 409)
	if err := os.Rename(receipt+".lost", receipt); err != nil {
		t.Fatal(err)
	}
	foreign = live
	foreign.ReceiverLogin = "replacement@example.com"
	call(dst, foreign, "drop-precopy", nil, 409)
	call(dst, foreign, "receive-disk", full, 409)
	foreign.ReceiverLogin, foreign.ReceiverPeer = live.ReceiverLogin, "different-source"
	call(dst, foreign, "drop-precopy", nil, 409)
	forged := live
	forged.PreCopy, forged.SourceID = false, live.InstanceID
	call(dst, forged, "publish", nil, 409)
	f, err := os.OpenFile(image, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, off := range []int{0, len(want) / 2, len(want) - 1} {
		want[off] ^= 0xff
		if _, err := f.WriteAt(want[off:off+1], int64(off)); err != nil {
			t.Fatal(err)
		}
	}
	// Existing random bytes must not survive a newly punched hole or a
	// truncate followed by sparse extension, even with a populated parent.
	if err := unix.Fallocate(int(f.Fd()), unix.FALLOC_FL_PUNCH_HOLE|unix.FALLOC_FL_KEEP_SIZE, 1<<20, 128<<10); err != nil {
		t.Fatal(err)
	}
	clear(want[1<<20 : 1<<20+128<<10])
	if err := f.Truncate(int64(len(want) - 65536)); err != nil {
		t.Fatal(err)
	}
	want = want[:len(want)-65536]
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	next := prepare(MigrationDiskRequest{Name: live.Name, InstanceID: live.InstanceID, Token: uuid.NewString(), ExpectedDisk: id, PreCopy: true, Previous: live.Token, ReceiverLogin: live.ReceiverLogin, ReceiverPeer: live.ReceiverPeer})
	round := call(src, next, "send-disk", nil, 200)
	if len(round) >= len(full)/2 {
		t.Fatal("live round did not reuse the confirmed snapshot")
	}
	call(dst, next, "receive-disk", round, 200)
	got, err := os.ReadFile(filepath.Join(dst.config.MigrationStoreDir, "objects", next.Token, "disk/rootfs.img"))
	if err != nil || !bytes.Equal(got, want) {
		t.Fatal("live rootfs differs after hole punch and truncate", err)
	}
	// Lost confirmation: replay the same immutable generation after restart.
	src, dst = NewServer(nil, src.config), NewServer(nil, dst.config)
	call(dst, next, "receive-disk", call(src, prepare(next), "send-disk", nil, 200), 200)
	live.Transfer = MigrationDisk{}
	for range 2 {
		call(src, live, "cleanup", nil, 200)
		call(dst, live, "drop-precopy", nil, 200)
	}
	live = next
	live.Previous = ""
	want[4096] ^= 0xff
	f, err = os.OpenFile(image, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt(want[4096:4097], 4096); err != nil {
		t.Fatal(err)
	}
	want = append(want, make([]byte, 65536)...)
	want[len(want)-1] = 0x5a
	if _, err := f.WriteAt(want[len(want)-1:], int64(len(want)-1)); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	final := prepare(MigrationDiskRequest{Name: live.Name, InstanceID: live.InstanceID, Token: uuid.NewString(), ExpectedDisk: id, Previous: live.Token, ReceiverLogin: live.ReceiverLogin, ReceiverPeer: live.ReceiverPeer})
	wrong := final
	wrong.Previous = uuid.NewString()
	call(src, wrong, "send-disk", nil, 409)
	delta := call(src, final, "send-disk", nil, 200)
	t.Logf("full=%d live=%d delta=%d bytes", len(full), len(round), len(delta))
	if len(delta) >= len(full)/2 {
		t.Fatal("final send did not reuse pre-copy")
	}
	call(dst, wrong, "receive-disk", delta, 409)
	call(dst, final, "receive-disk", delta, 200)
	for _, change := range []func(*MigrationDiskRequest){
		func(q *MigrationDiskRequest) { q.ReceiverPeer = "other" },
		func(q *MigrationDiskRequest) { q.ReceiverLogin = "other@example.com" },
	} {
		foreign := final
		change(&foreign)
		foreign.Previous = "" // Exercise the final receipt without checking the live parent first.
		call(dst, foreign, "receive-disk", delta, 409)
		foreign.SourceID, foreign.InstanceID = live.InstanceID, uuid.NewString()
		call(dst, foreign, "publish", nil, 409)
		call(dst, foreign, "discard", nil, 409)
	}
	call(src, live, "cleanup", nil, 200)
	live.ReceiverLogin, live.ReceiverAdmin = "admin@example.com", true
	call(dst, live, "drop-precopy", nil, 200)
	final.SourceID, final.InstanceID = live.InstanceID, uuid.NewString()
	call(dst, final, "publish", nil, 200)
	got, err = os.ReadFile(filepath.Join(dst.config.InstancesDir, "demo/disk/rootfs.img"))
	if err != nil || !bytes.Equal(got, want) {
		t.Fatal("final rootfs differs after pre-copy removal", err)
	}
}
