package offsite

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/folbricht/desync"
	"github.com/google/uuid"
	"golang.org/x/sys/unix"
)

func (s *Store) publish(ctx context.Context, m manifest) error {
	return s.publishManifest(ctx, m, nil)
}

func validateFixture(data json.RawMessage) error {
	var meta struct{ Instance struct{ Name string } }
	if json.Unmarshal(data, &meta) != nil || meta.Instance.Name == "" {
		return errors.New("invalid fixture")
	}
	return nil
}

func generation(t testing.TB, s *Store, name string, data []byte) Info {
	t.Helper()
	i, err := s.Create(t.Context(), name, func(save SaveDisk) (json.RawMessage, error) {
		meta, err := json.Marshal(map[string]any{"instance": map[string]any{"name": name, "id": uuid.NewSHA1(uuid.NameSpaceDNS, []byte(name)).String(), "rootfs_size_bytes": 4}, "volumes": []any{map[string]any{"id": "db", "size_bytes": len(data)}}})
		if err != nil {
			return nil, err
		}
		if err := save("rootfs", 4, func(_ context.Context, w io.Writer) error { _, err := io.WriteString(w, "root"); return err }); err != nil {
			return nil, err
		}
		return meta, save("volume-db", int64(len(data)), func(_ context.Context, w io.Writer) error { _, err := w.Write(data); return err })
	})
	if err != nil {
		t.Fatal(err)
	}
	return i
}

// Reproduce pre-desync images with real part objects, without a production
// switch for forcing small disks back to that format.
func (w *DeltaWriter) legacyParts(id string, size int64, stream Stream) error {
	d, uploaded, err := w.s.saveStream(w.ctx, size, vmDiskBudget/partEntryBytes, stream)
	if err != nil {
		return err
	}
	w.record(id, d)
	w.m.SourceBytes += d.Size
	w.m.UploadedBytes += uploaded
	return nil
}

func legacyImage(t *testing.T, s *Store, data []byte) Info {
	t.Helper()
	ctx := t.Context()
	m := manifest{Version: 1, Disks: make(map[string]disk), Info: Info{
		ID: uuid.NewString(), Name: "vm", InstanceID: "01d5dbaf-90a3-43c5-a3c3-431590e772fd", CreatedAt: time.Now().UTC(),
	}}
	m.VM = json.RawMessage(fmt.Sprintf(`{"instance":{"name":"vm","id":%q,"rootfs_size_bytes":%d}}`, m.InstanceID, len(data)))
	if err := s.locked(ctx, true, func() error {
		w := s.newDeltaWriter(ctx, &m, nil)
		if err := w.legacyParts("rootfs", int64(len(data)), func(_ context.Context, dst io.Writer) error {
			_, err := dst.Write(data)
			return err
		}); err != nil {
			return err
		}
		return s.publish(ctx, m)
	}); err != nil {
		t.Fatal(err)
	}
	return m.Info
}

type failedShardSync struct {
	*directoryObjects
	writeErr, fenceErr error
}

func (d *failedShardSync) Put(ctx context.Context, key string, b []byte) error {
	if err := d.directoryObjects.Put(ctx, key, b); err != nil {
		return err
	}
	if strings.HasPrefix(key, "chunks/") {
		if err := d.directoryObjects.syncFiles(); err != nil {
			return err
		}
		return d.writeErr // The rename is visible despite the error.
	}
	return nil
}

func (d *failedShardSync) syncFiles() error { return d.fenceErr }

func TestTiBImageManifest(t *testing.T) {
	s, err := Open(Config{Directory: t.TempDir(), EncryptionKey: base64.StdEncoding.EncodeToString(make([]byte, 32))})
	if err != nil {
		t.Fatal(err)
	}
	const size = 1 << 40
	d := disk{Size: size, Hash: strings.Repeat("a", 64), Parts: make([]string, size/partSize)}
	for i := range d.Parts {
		d.Parts[i] = d.Hash
	}
	m := manifest{
		Info:    Info{ID: uuid.NewString(), InstanceID: uuid.NewString(), Name: "vm", CreatedAt: time.Now().UTC(), SizeBytes: 2 * size},
		Version: 1,
		Disks:   map[string]disk{"rootfs": d, "volume-db": d},
	}
	m.VM = json.RawMessage(fmt.Sprintf(`{"instance":{"name":"vm","id":%q,"rootfs_size_bytes":%d},"volumes":[{"id":"db","size_bytes":%d}]}`, m.InstanceID, size, size))
	if err := s.publish(t.Context(), m); err != nil {
		t.Fatal(err)
	}
	got, err := s.read(t.Context(), m.ID)
	if err != nil {
		t.Fatal(err)
	}
	for key := range m.Disks {
		if !slices.Equal(got.Disks[key].Parts, d.Parts) {
			t.Fatalf("lost part references for %s", key)
		}
	}
}

func TestDiskSizePreflight(t *testing.T) {
	s, err := Open(Config{Directory: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	const maxParts = (vmDiskBudget - 2*diskEntryBytes) / partEntryBytes
	started := false
	_, err = s.Create(t.Context(), "vm", func(save SaveDisk) (json.RawMessage, error) {
		if err := save("dump", -1, func(_ context.Context, w io.Writer) error {
			_, err := io.WriteString(w, "dump")
			return err
		}); err != nil {
			return nil, err
		}
		// The dump already used one part from the shared manifest budget.
		return nil, save("rootfs", maxParts*partSize, func(context.Context, io.Writer) error {
			started = true
			return nil
		})
	})
	if err == nil || !strings.Contains(err.Error(), "limit") || started {
		t.Fatalf("expected size rejection before streaming: %v, started %t", err, started)
	}
}

func TestProducerStallsAfterEOF(t *testing.T) {
	// Both the shell and its child close stdout but retain fd 3. EOF on that
	// separate descriptor confirms the timeout stopped the whole group.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.Command("/bin/sh", "-c", "printf dump; exec 1>&-; sleep 30 & wait")
	cmd.ExtraFiles = []*os.File{w}
	var out bytes.Buffer
	cmd.Stdout = &out
	err = runProducer(ctx, cmd)
	w.Close()
	if !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil || out.String() != "dump" {
		t.Fatalf("exit deadline: %v, parent %v, output %q", err, ctx.Err(), out.String())
	}
	if err := r.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("child still holds pipe: %v", err)
	}
}

func TestStalledDumpReleasesLock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, err := Open(Config{Directory: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		joined := false
		_, err = s.Create(t.Context(), "vm", func(save SaveDisk) (json.RawMessage, error) {
			return nil, save("dump", -1, func(work context.Context, w io.Writer) error {
				if _, err := io.WriteString(w, "partial"); err != nil {
					return err
				}
				<-work.Done()
				joined = true
				return work.Err()
			})
		})
		if !errors.Is(err, context.DeadlineExceeded) || !joined {
			t.Fatalf("stalled dump: %v, joined: %t", err, joined)
		}
		if all, err := s.List(t.Context(), "vm"); err != nil || len(all) != 0 {
			t.Fatalf("store locked or backup published: %v, %v", all, err)
		}
	})
}

func TestFailedDumpAfterOutput(t *testing.T) {
	s, err := Open(Config{Directory: t.TempDir(), DumpCommand: []string{"/bin/sh", "-c", "printf partial; exit 17"}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.Create(t.Context(), "vm", func(SaveDisk) (json.RawMessage, error) {
		t.Fatal("captured disks after failed dump")
		return nil, nil
	})
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 17 {
		t.Fatalf("lost dump exit status: %v", err)
	}
	if all, err := s.List(t.Context(), "vm"); err != nil || len(all) != 0 {
		t.Fatalf("store locked or backup published: %v, %v", all, err)
	}
}

type slowPartStore struct{ *directoryObjects }

func (d slowPartStore) Put(ctx context.Context, key string, b []byte) error {
	if strings.HasPrefix(key, "parts/") {
		time.Sleep(6 * time.Second) // Longer than the former post-exit WaitDelay.
	}
	return d.directoryObjects.Put(ctx, key, b)
}

func TestDumpDrainsAfterSlowPut(t *testing.T) {
	// The shared desync encoder must initialize its channel outside the bubble.
	if _, err := desync.Compress([]byte("init")); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		s, err := Open(Config{Directory: t.TempDir(), DumpCommand: []string{"/bin/sh", "-c", `head -c "$1" /dev/zero && printf tail`, "dump", fmt.Sprint(partSize)}})
		if err != nil {
			t.Fatal(err)
		}
		s.objects = slowPartStore{s.objects.(*directoryObjects)}
		info, err := s.Create(t.Context(), "vm", func(save SaveDisk) (json.RawMessage, error) {
			return json.RawMessage(`{"instance":{"name":"vm","id":"01d5dbaf-90a3-43c5-a3c3-431590e772fd","rootfs_size_bytes":4}}`), save("rootfs", 4, func(_ context.Context, w io.Writer) error {
				_, err := io.WriteString(w, "root")
				return err
			})
		})
		if err != nil {
			t.Fatal(err)
		}
		var got bytes.Buffer
		if err := s.ExtractDump(t.Context(), info.ID, &got); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got.Bytes(), append(make([]byte, partSize), "tail"...)) {
			t.Fatal("dump lost data while draining stdout")
		}
	})
}

func TestStalledChunkProducerReleasesLock(t *testing.T) {
	// The shared desync encoder must initialize its channel outside the bubble.
	if _, err := desync.Compress([]byte("init")); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		s, err := Open(Config{Directory: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		data := make([]byte, chunkSize)
		_, err = s.Create(t.Context(), "vm", func(save SaveDisk) (json.RawMessage, error) {
			return nil, save("volume-db", -1, func(work context.Context, w io.Writer) error {
				if _, err := w.Write(data); err != nil {
					return err
				}
				<-work.Done()
				return work.Err()
			})
		})
		if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrUnlock) {
			t.Fatalf("stalled upload: %v", err)
		}
		generation(t, s, "vm", data)
	})
}

func TestManagedRootIndex(t *testing.T) {
	s, err := Open(Config{Directory: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	info, err := s.Create(ctx, "vm", func(save SaveDisk) (json.RawMessage, error) {
		return json.RawMessage(`{"instance":{"name":"vm","id":"01d5dbaf-90a3-43c5-a3c3-431590e772fd","rootfs_size_bytes":4},"managed_root":true}`), save("rootfs", 4, func(_ context.Context, w io.Writer) error { _, err := io.WriteString(w, "root"); return err })
	})
	if err != nil {
		t.Fatal(err)
	}
	var got bytes.Buffer
	err = s.Restore(ctx, info.ID, func(_ json.RawMessage, load func(string, int64, io.Writer) error) error {
		return load("rootfs", 4, &got)
	})
	if err != nil || got.String() != "root" {
		t.Fatal(got.String(), err)
	}
}

func TestImmediatePutErrorCancelsProducerAndFencesReusedChunk(t *testing.T) {
	s, err := Open(Config{Directory: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	d := &failedShardSync{s.objects.(*directoryObjects), errors.New("shard sync"), errors.New("filesystem sync")}
	s.objects = d
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	data := make([]byte, chunkSize)
	_, err = s.Create(ctx, "vm", func(save SaveDisk) (json.RawMessage, error) {
		return nil, save("volume-db", -1, func(work context.Context, w io.Writer) error {
			if _, err := w.Write(data); err != nil {
				return err
			}
			<-work.Done() // A stalled snapshot RPC must not hold the store lock.
			return work.Err()
		})
	})
	if !errors.Is(err, d.writeErr) || ctx.Err() != nil {
		t.Fatalf("failed upload did not interrupt the producer: %v (%v)", err, ctx.Err())
	}
	d.writeErr = nil // Allow the new rootfs chunk; keep the final fence failure.
	_, err = s.Create(ctx, "vm", func(save SaveDisk) (json.RawMessage, error) {
		if err := save("rootfs", 4, func(_ context.Context, w io.Writer) error { _, err := io.WriteString(w, "root"); return err }); err != nil {
			return nil, err
		}
		return json.RawMessage(`{"instance":{"name":"vm","id":"01d5dbaf-90a3-43c5-a3c3-431590e772fd","rootfs_size_bytes":4},"volumes":[{"id":"db","size_bytes":1048576}]}`), save("volume-db", chunkSize, func(_ context.Context, w io.Writer) error { _, err := w.Write(data); return err })
	})
	if !errors.Is(err, d.fenceErr) {
		t.Fatalf("retry did not fence the reused chunk: %v", err)
	}
	if keys, err := d.List(ctx, "manifests/"); err != nil || len(keys) != 0 {
		t.Fatalf("published before sync: %v %v", keys, err)
	}
	s.objects = d.directoryObjects
	if got := generation(t, s, "vm", data); got.UploadedBytes != 0 {
		t.Fatal("retry rewrote the chunk")
	}
}

func TestVMRetentionRejectsForeignStore(t *testing.T) {
	ctx := t.Context()
	s, err := Open(Config{Directory: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Put(ctx, "srv-store-v1", []byte("srv-store-v1:host")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Vacuum(ctx, 7, false, validateFixture); err == nil {
		t.Fatal("vacuum accepted a foreign store")
	}
	if _, err := s.Purge(ctx, uuid.NewString(), false); err == nil {
		t.Fatal("purge accepted a foreign store")
	}
}

func TestEncryptedDesync(t *testing.T) {
	ctx := t.Context()
	key := bytes.Repeat([]byte{7}, 32)
	cfg := Config{Directory: t.TempDir(), EncryptionKey: base64.StdEncoding.EncodeToString(key), DumpCommand: []string{"/bin/sh", "-c", `printf 'dump of %s' "$SRV_BACKUP_VM"`}}
	s, err := Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	data := bytes.Repeat([]byte{42}, 2*chunkSize+512)
	first := generation(t, s, "vm", data)
	if next := generation(t, s, "vm", data); next.UploadedBytes != 0 {
		t.Fatal(next)
	}
	data[chunkSize+1]++
	last := generation(t, s, "vm", data)
	if last.UploadedBytes == 0 || last.UploadedBytes >= first.UploadedBytes {
		t.Fatal(first, last)
	}
	if err := s.RestoreTest(ctx, last.ID, validateFixture); err != nil {
		t.Fatal(err)
	}
	if keys, err := s.objects.List(ctx, "indexes/"+last.ID+"/"); err != nil || !slices.Equal(keys, []string{indexKey(last.ID, "rootfs"), indexKey(last.ID, "volume-db")}) {
		t.Fatal(keys, err)
	}
	reader, err := desync.NewLocalStore(filepath.Join(cfg.Directory, "chunks"), desync.StoreOptions{Encryption: true, EncryptionKey: hex.EncodeToString(key)})
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	var dump bytes.Buffer
	if err := s.ExtractDump(ctx, last.ID, &dump); err != nil || dump.String() != "dump of vm" {
		t.Fatal(dump.String(), err)
	}
	b, err := os.ReadFile(filepath.Join(cfg.Directory, "indexes", last.ID, "volume-db.caibx"))
	if err != nil {
		t.Fatal(err)
	}
	idx, err := desync.IndexFromReader(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	var got bytes.Buffer
	for _, c := range idx.Chunks {
		chunk, err := reader.GetChunk(c.ID)
		if err != nil {
			t.Fatal(err)
		}
		plain, err := chunk.Data()
		if err != nil {
			t.Fatal(err)
		}
		got.Write(plain)
	}
	if !bytes.Equal(got.Bytes(), data) {
		t.Fatal("desync mismatch")
	}
	cfg.EncryptionKey = base64.StdEncoding.EncodeToString(make([]byte, 32))
	wrong, err := Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := wrong.Vacuum(ctx, 7, false, validateFixture); err == nil {
		t.Fatal("accepted wrong key")
	}
	if err := s.Put(ctx, s.chunkKey(desync.Digest.Sum(data[:chunkSize])), []byte("bad")); err != nil {
		t.Fatal(err)
	}
	if err := s.Verify(ctx, last.ID, validateFixture); err == nil {
		t.Fatal("accepted corrupt chunk")
	}
}

func TestPurgeByInstanceID(t *testing.T) {
	ctx := t.Context()
	s, err := Open(Config{Directory: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	data := bytes.Repeat([]byte{5}, chunkSize+512)
	first := generation(t, s, "old", data)
	data[chunkSize]++
	last := generation(t, s, "old", data)
	other := generation(t, s, "new", data[:chunkSize])
	m, err := s.read(ctx, other.ID)
	if err != nil {
		t.Fatal(err)
	}
	m.Name = "old"
	m.VM = bytes.Replace(m.VM, []byte(`"new"`), []byte(`"old"`), 1)
	if err := s.publish(ctx, m); err != nil {
		t.Fatal(err)
	}
	for _, dry := range []bool{true, false} {
		r, err := s.Purge(ctx, first.InstanceID, dry)
		if err != nil || r.DryRun != dry || !slices.Equal(r.Expired, []string{last.ID, first.ID}) || r.Indexes != 4 || r.Chunks != 2 {
			t.Fatal(r, err)
		}
		for _, id := range []string{first.ID, last.ID} {
			if err := s.Verify(ctx, id, validateFixture); (err == nil) != dry {
				t.Fatal(id, dry, err)
			}
		}
		if err := s.RestoreTest(ctx, other.ID, validateFixture); err != nil {
			t.Fatal(err)
		}
	}
	if r, err := s.Purge(ctx, first.InstanceID, false); err != nil || len(r.Expired) != 0 || r.Chunks != 0 {
		t.Fatal(r, err)
	}
	// Simulate interruption between manifest removal and chunk collection.
	interrupted := generation(t, s, "old", data)
	if err := s.Delete(ctx, manifestKey(interrupted.ID)); err != nil {
		t.Fatal(err)
	}
	if r, err := s.Purge(ctx, first.InstanceID, false); err != nil || len(r.Expired) != 0 || r.Chunks != 1 || r.Indexes != 2 {
		t.Fatal(r, err)
	}
	if err := s.RestoreTest(ctx, other.ID, validateFixture); err != nil {
		t.Fatal(err)
	}
	if r, err := s.Purge(ctx, other.InstanceID, false); err != nil || r.Chunks != 2 || r.Indexes != 2 {
		t.Fatal(r, err)
	}
}

func TestVacuumReachability(t *testing.T) {
	ctx := t.Context()
	s, err := Open(Config{Directory: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	data := bytes.Repeat([]byte{5}, chunkSize+512)
	old := generation(t, s, "one", data)
	other := generation(t, s, "two", data[:chunkSize])
	if other.UploadedBytes != 0 {
		t.Fatal(other)
	}
	for _, i := range []Info{old, other} {
		m, err := s.read(ctx, i.ID)
		if err != nil {
			t.Fatal(err)
		}
		m.CreatedAt = time.Now().AddDate(0, 0, -30)
		if i.ID == other.ID {
			// Another host uses the same display name for a different VM.
			m.Name = "one"
			m.VM = bytes.Replace(m.VM, []byte(`"two"`), []byte(`"one"`), 1)
		}
		if err := s.publish(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	changed := bytes.Repeat([]byte{9}, 512)
	latest := generation(t, s, "one", changed)
	// A repeated listing must not make the only backup of the other VM
	// eligible for expiration as its own replacement.
	s.objects = repeatedListing{s.objects.(*directoryObjects), "manifests/"}
	k := s.chunkKey(desync.Digest.Sum(changed))
	b, err := s.Get(ctx, k, 1024)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Put(ctx, k, []byte("truncated")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Vacuum(ctx, 7, false, validateFixture); err == nil {
		t.Fatal("accepted corrupt replacement")
	}
	if err := s.Verify(ctx, old.ID, validateFixture); err != nil {
		t.Fatal(err)
	}
	if err := s.Put(ctx, k, b); err != nil {
		t.Fatal(err)
	}
	for _, dry := range []bool{true, false} {
		r, err := s.Vacuum(ctx, 7, dry, validateFixture)
		if err != nil || !slices.Equal(r.Expired, []string{old.ID}) || r.Chunks != 1 || r.Indexes != 2 {
			t.Fatal(r, err)
		}
		if err := s.Verify(ctx, old.ID, validateFixture); (err == nil) != dry {
			t.Fatal(dry, err)
		}
		for _, id := range []string{other.ID, latest.ID} {
			if err := s.Verify(ctx, id, validateFixture); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := s.Delete(ctx, s.chunkKey(desync.Digest.Sum(data[:chunkSize]))); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Vacuum(ctx, 7, false, validateFixture); err == nil {
		t.Fatal("ignored missing retained chunk")
	}
}

func TestVacuumRejectsInconsistentVMInventory(t *testing.T) {
	ctx := t.Context()
	s, err := Open(Config{Directory: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	put := func(m manifest) {
		t.Helper()
		if err := s.publish(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	old, err := s.read(ctx, generation(t, s, "vm", make([]byte, 512)).ID)
	if err != nil {
		t.Fatal(err)
	}
	old.CreatedAt = time.Now().AddDate(0, 0, -30)
	put(old)
	meta := json.RawMessage(`{"instance":{"name":"vm","id":"` + old.InstanceID + `","rootfs_size_bytes":4},"volumes":[{"id":"data","size_bytes":512}]}`)
	latest, err := s.Create(ctx, "vm", func(save SaveDisk) (json.RawMessage, error) {
		if err := save("rootfs", 4, func(_ context.Context, w io.Writer) error { _, err := io.WriteString(w, "disk"); return err }); err != nil {
			return nil, err
		}
		return meta, save("volume-data", 512, func(_ context.Context, w io.Writer) error { _, err := w.Write(make([]byte, 512)); return err })
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Verify(ctx, latest.ID, validateFixture); err != nil {
		t.Fatal(err)
	}
	for name, corrupt := range map[string]func(*manifest){
		"root size":      func(m *manifest) { m.VM = bytes.Replace(meta, []byte(`:4`), []byte(`:8`), 1) },
		"volume size":    func(m *manifest) { m.VM = bytes.Replace(meta, []byte(`512`), []byte(`1024`), 1) },
		"missing volume": func(m *manifest) { delete(m.Disks, "volume-data"); m.SizeBytes -= 512 },
		"extra volume":   func(m *manifest) { m.VM = bytes.Replace(meta, []byte(`{"id":"data","size_bytes":512}`), nil, 1) },
		"duplicate volume": func(m *manifest) {
			m.VM = bytes.Replace(meta, []byte(`]`), []byte(`,{"id":"data","size_bytes":512}]`), 1)
		},
		"total size": func(m *manifest) { m.SizeBytes++ },
	} {
		t.Run(name, func(t *testing.T) {
			m, err := s.read(ctx, latest.ID)
			if err != nil {
				t.Fatal(err)
			}
			defer put(m)
			m.Disks = maps.Clone(m.Disks)
			corrupt(&m)
			put(m)
			if s.Verify(ctx, latest.ID, validateFixture) == nil || s.RestoreTest(ctx, latest.ID, validateFixture) == nil {
				t.Error("accepted inconsistent inventory")
			}
			if _, err := s.Vacuum(ctx, 7, false, validateFixture); err == nil {
				t.Error("accepted inconsistent replacement")
			}
			if err := s.Verify(ctx, old.ID, validateFixture); err != nil {
				t.Fatal("lost prior backup", err)
			}
		})
	}
}

type repeatedListing struct {
	*directoryObjects
	prefix string
}

func (d repeatedListing) List(ctx context.Context, prefix string) ([]string, error) {
	keys, err := d.directoryObjects.List(ctx, prefix)
	if prefix == d.prefix {
		keys = append(keys, keys...)
	}
	return keys, err
}

func TestImageOnlyStore(t *testing.T) {
	ctx := t.Context()
	s, err := Open(Config{Directory: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	data := make([]byte, partSize+512)
	copy(data, "root")
	copy(data[partSize:], "tail")
	first := legacyImage(t, s, data)
	data[partSize]++
	second := legacyImage(t, s, data)
	for prefix, want := range map[string]int{"parts/": 3, "chunks/": 0, "indexes/": 0} {
		if keys, err := s.objects.List(ctx, prefix); err != nil || len(keys) != want {
			t.Fatal(prefix, keys, err)
		}
	}
	s.objects = repeatedListing{s.objects.(*directoryObjects), "parts/"}
	if report, err := s.Vacuum(ctx, 7, false, validateFixture); err != nil || report.Chunks != 0 {
		t.Fatal("vacuum collected retained parts", report, err)
	}
	var got bytes.Buffer
	if err := s.Restore(ctx, second.ID, func(_ json.RawMessage, load func(string, int64, io.Writer) error) error {
		return load("rootfs", int64(len(data)), &got)
	}); err != nil || !bytes.Equal(got.Bytes(), data) {
		t.Fatal("image restore mismatch", err)
	}
	m, err := s.read(ctx, first.ID)
	if err != nil {
		t.Fatal(err)
	}
	k := partKey(m.Disks["rootfs"].Parts[1])
	if err := s.Put(ctx, k, []byte("bad")); err != nil {
		t.Fatal(err)
	}
	if s.Verify(ctx, first.ID, validateFixture) == nil {
		t.Fatal("accepted corrupt tail")
	}
	if err := s.Verify(ctx, second.ID, validateFixture); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ctx, k); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Vacuum(ctx, 7, false, validateFixture); err == nil {
		t.Fatal("ignored missing image part")
	}
}

func TestCancelDumpProcessGroup(t *testing.T) {
	t.Run("waiting-shell", func(t *testing.T) { cancelDump(t, "wait") })
	t.Run("exited-shell", func(t *testing.T) { cancelDump(t, "exit 0") })
}

func cancelDump(t *testing.T, tail string) {
	// The child signals readiness on its own pipe and keeps it open while
	// blocked. EOF proves it exited, even if the hook's stdout was closed.
	dir := t.TempDir()
	pipe := func(name string, flags int) *os.File {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := unix.Mkfifo(path, 0600); err != nil {
			t.Fatal(err)
		}
		f, err := os.OpenFile(path, flags|unix.O_NONBLOCK, 0)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { f.Close() })
		return f
	}
	ready := pipe("ready", os.O_RDONLY)
	block := pipe("block", os.O_RDWR)
	// Prevent an early EOF before the child opens its end of the FIFO.
	writer, err := os.OpenFile(ready.Name(), os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	hook := []string{"/bin/sh", "-c", `(printf x >&3; read -r line) <"$1" 3>"$2" & ` + tail, "hook", block.Name(), ready.Name()}
	s, err := Open(Config{Directory: t.TempDir(), DumpCommand: hook})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := s.Create(ctx, "vm", func(SaveDisk) (json.RawMessage, error) {
			t.Error("captured disks after cancelled dump")
			return nil, errors.New("unexpected capture")
		})
		done <- err
	}()
	if err := ready.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	var b [1]byte
	if _, err := io.ReadFull(ready, b[:]); err != nil {
		t.Fatal(err)
	}
	writer.Close()
	cancel()
	if err := ready.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := ready.Read(b[:]); err != io.EOF {
		t.Fatalf("dump child still holds pipe: %v", err)
	}
	if err := <-done; err == nil {
		t.Fatal("cancelled dump succeeded")
	}
	if all, err := s.List(t.Context(), "vm"); err != nil || len(all) != 0 {
		t.Fatalf("store locked or backup published: %v, %v", all, err)
	}
}

type cancelReadback struct {
	*bytes.Reader
	cancel context.CancelFunc
}

func (r cancelReadback) Read(b []byte) (int, error) {
	n, err := r.Reader.Read(b)
	r.cancel()
	return n, err
}

func TestCancelRestoreReadback(t *testing.T) {
	for _, size := range []int{512, 2 << 20} {
		ctx, cancel := context.WithCancel(t.Context())
		data := make([]byte, size)
		d := disk{Size: int64(size), Hash: fmt.Sprintf("%x", sha256.Sum256(data))}
		r := cancelReadback{bytes.NewReader(data), cancel}
		err := d.checkReadback(ctx, "rootfs", r)
		cancel()
		if !errors.Is(err, context.Canceled) || size > 1<<20 && r.Len() == 0 {
			t.Fatalf("size %d: %v, %d bytes left", size, err, r.Len())
		}
	}
}

func TestFullScanChecksPresenceBeforePublication(t *testing.T) {
	for _, prefix := range []string{"indexes/", "chunks/"} {
		t.Run(prefix, func(t *testing.T) {
			ctx := t.Context()
			s, err := Open(Config{Directory: t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}
			_, err = s.Create(ctx, "vm", func(save SaveDisk) (json.RawMessage, error) {
				if err := save("rootfs", 512, func(_ context.Context, dst io.Writer) error {
					_, err := dst.Write(make([]byte, 512))
					return err
				}); err != nil {
					t.Fatal(err)
				}
				keys, err := s.objects.List(ctx, prefix)
				if err != nil || len(keys) != 1 {
					t.Fatal(keys, err)
				}
				if err := s.Delete(ctx, keys[0]); err != nil {
					t.Fatal(err)
				}
				return json.RawMessage(deltaMeta), nil
			})
			if err == nil {
				t.Fatal("accepted missing object")
			}
			if ids, err := s.manifestIDs(ctx); err != nil || len(ids) != 0 {
				t.Fatal("published incomplete generation", ids, err)
			}
		})
	}
}

func TestInterruptedPublication(t *testing.T) {
	ctx := t.Context()
	s, err := Open(Config{Directory: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.Create(ctx, "vm", func(save SaveDisk) (json.RawMessage, error) {
		return json.RawMessage(`{}`), save("rootfs", 512, func(_ context.Context, w io.Writer) error { w.Write(make([]byte, 512)); return io.ErrUnexpectedEOF })
	})
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatal(err)
	}
	if all, err := s.List(ctx, "vm"); err != nil || len(all) != 0 {
		t.Fatal(all, err)
	}
	i, err := s.Create(ctx, "vm", func(save SaveDisk) (json.RawMessage, error) {
		return json.RawMessage(`{"instance":{"name":"vm","id":"01d5dbaf-90a3-43c5-a3c3-431590e772fd","rootfs_size_bytes":512}}`), save("rootfs", 512, func(_ context.Context, w io.Writer) error { _, err := w.Write(make([]byte, 512)); return err })
	})
	if err != nil || i.UploadedBytes != 0 {
		t.Fatal("retry failed to reuse chunk", err)
	}
}
