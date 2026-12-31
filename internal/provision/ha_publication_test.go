package provision

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"
	"srv/internal/model"
	"srv/internal/offsite"
)

func haPublicationStore(t testing.TB, cfg offsite.Config) (*offsite.Store, offsite.Config, string) {
	t.Helper()
	cfg.Directory = t.TempDir()
	s, err := offsite.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	cfg.StoreID, err = s.Initialize(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	s, err = offsite.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	stores := filepath.Join(t.TempDir(), "stores.json")
	b, err := json.Marshal(map[string]offsite.Config{"archive": cfg})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stores, b, 0600); err != nil {
		t.Fatal(err)
	}
	return s, cfg, stores
}

func TestHAPublicationSlotContention(t *testing.T) {
	ctx := t.Context()
	first, cfg, _ := haPublicationStore(t, offsite.Config{})
	second, err := offsite.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	opts := offsite.CreateOptions{SeriesID: uuid.NewString(), Slot: 42, PolicyHash: "daily", Incremental: true}
	meta := json.RawMessage(fmt.Sprintf(`{"instance":{"id":%q,"name":"vm","rootfs_size_bytes":512}}`, opts.SeriesID))
	captures := 0
	capture := func(_ offsite.Info, _ offsite.SaveDisk, w *offsite.DeltaWriter) (json.RawMessage, error) {
		captures++
		if captures != 1 {
			t.Fatal("competing slot started another capture")
		}
		if err := w.Begin("rootfs", 512, false); err != nil {
			return nil, err
		}
		return meta, w.Write("rootfs", 0, 512, bytes.NewReader(make([]byte, 512)))
	}
	contend := func(policy string) (offsite.Info, error) {
		other := opts
		other.PolicyHash = policy
		other.Live = &offsite.LivePublication{CapturedAt: time.Now, BeforePublish: func(context.Context, offsite.Info) error {
			return errors.New("competing slot reached publication")
		}}
		return second.CreateHASeries(ctx, "vm", cfg.StoreID, other, capture)
	}
	var pending offsite.Info
	cut := time.Now().UTC()
	opts.Live = &offsite.LivePublication{CapturedAt: func() time.Time { return cut }, BeforePublish: func(_ context.Context, i offsite.Info) error {
		// The first writer cannot reach PUT until both contenders return.
		pending = i
		for _, policy := range []string{opts.PolicyHash, "changed"} {
			if got, err := contend(policy); !errors.Is(err, unix.EWOULDBLOCK) || got.ID != "" {
				t.Fatal("contender did not observe store lock", policy, got, err)
			}
		}
		return nil
	}}
	want, err := first.CreateHASeries(ctx, "vm", cfg.StoreID, opts, capture)
	if err != nil || want.ID == "" || want != pending {
		t.Fatal("first publication", want, pending, err)
	}
	if got, err := contend(opts.PolicyHash); err != nil || got != want {
		t.Fatal("same policy did not replay winner", got, err)
	}
	if got, err := contend("changed"); !errors.Is(err, offsite.ErrSlotConflict) || got.ID != "" {
		t.Fatal("different policy did not conflict", got, err)
	}
	if all, err := second.List(ctx, ""); err != nil || len(all) != 1 || all[0] != want || captures != 1 {
		t.Fatal("unexpected slot history", all, captures, err)
	}
}

func TestRecoverHAPublications(t *testing.T) {
	ctx := t.Context()
	p, _ := volumeBackupFixture(t)
	vm := provisionTestInstance(p.cfg, "image", model.StateStopped, time.Now())
	vm.ID, vm.RootFSSizeBytes = uuid.NewString(), 512
	if err := p.store.CreateInstance(ctx, vm); err != nil {
		t.Fatal(err)
	}
	s, cfg, stores := haPublicationStore(t, offsite.Config{EncryptionKey: base64.StdEncoding.EncodeToString(make([]byte, 32))})
	path := p.haPublishReceipt(cfg.StoreID, vm.BackupSeries())
	pending := func() bool { return p.HAPublicationPending(cfg.StoreID, vm.BackupSeries()) }
	recoverPending := func() {
		t.Helper()
		if err := p.RecoverHAPublications(ctx, stores); err == nil || !pending() {
			t.Fatal("lost ambiguous publication", err)
		}
	}
	var pub haPublication
	var writer *os.File
	opts := offsite.CreateOptions{SeriesID: vm.BackupSeries(), Slot: 1, PolicyHash: "daily"}
	opts.Live = &offsite.LivePublication{
		CapturedAt: time.Now,
		Record: func(i offsite.Info, digest string) error {
			pub = haPublication{cfg.StoreID, uuid.NewString(), digest, i}
			var err error
			writer, err = writeHAJournal(path, pub)
			return err
		},
		BeforePublish: func(context.Context, offsite.Info) error { return nil },
	}
	info, err := s.CreateFullSeries(ctx, vm.Name, cfg.StoreID, opts, func(_ offsite.Info, save offsite.SaveDisk) (json.RawMessage, error) {
		meta := fmt.Sprintf(`{"instance":{"id":%q,"name":%q,"rootfs_size_bytes":512}}`, vm.ID, vm.Name)
		return json.RawMessage(meta), save("rootfs", 512, func(_ context.Context, dst io.Writer) error {
			_, err := dst.Write(make([]byte, 512))
			return err
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	// The writer still owns the journal even after dropping its store lock.
	if ids := HAPublicationInstances([]string{path}); !ids[vm.ID] || len(ids) != 1 {
		t.Fatal("active publication invisible to local status", ids)
	}
	recoverPending()
	writer.Close()
	unlock, err := s.Lock(ctx)
	if err != nil {
		t.Fatal(err)
	}
	recoverPending()
	if err := unlock(); err != nil {
		t.Fatal(err)
	}
	key := filepath.Join(cfg.Directory, "manifests", info.ID+".json")
	data, err := os.ReadFile(key)
	if err != nil || os.WriteFile(key, append(data, 0), 0600) != nil {
		t.Fatal("damage manifest", err)
	}
	recoverPending()
	opts.Live = nil
	if _, err := p.CreateOffsite(ctx, vm, nil, s, cfg.StoreID, opts); !errors.As(err, new(OffsiteBlocked)) || !pending() {
		t.Fatal("unresolved publication after HA removal", err)
	}
	if err := os.WriteFile(key, data, 0600); err != nil {
		t.Fatal(err)
	}
	index := filepath.Join(cfg.Directory, "indexes", info.ID, "rootfs.caibx")
	if err := os.Rename(index, index+".lost"); err != nil {
		t.Fatal(err)
	}
	recoverPending() // A missing object is not an absent manifest.
	if err := os.Rename(index+".lost", index); err != nil {
		t.Fatal(err)
	}
	if got, err := p.CreateOffsite(ctx, vm, nil, s, cfg.StoreID, opts); err != nil || got != info || pending() {
		t.Fatal("expected exact slot replay without a local disk", got, err)
	}
	for _, missing := range []bool{false, true} {
		if missing {
			pub.Manifest.ID = uuid.NewString()
		}
		if found, err := s.ResolvePublication(ctx, cfg.StoreID, pub.Manifest, pub.SHA256); err != nil || found == missing {
			t.Fatal("wrong publication outcome", found, missing, err)
		}
		f, err := writeHAJournal(path, pub)
		if err != nil {
			t.Fatal(err)
		}
		f.Close()
		for range 2 {
			if err := p.RecoverHAPublications(ctx, stores); err != nil || pending() {
				t.Fatal("recovery not idempotent", missing, err)
			}
		}
	}
}
