package provision

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"hegel.dev/go/hegel"
	"srv/internal/offsite"
	"srv/test/lifecycle"
)

// Lose the coordinator at either side of the journal link, PUT and unlink.
// Recovery must decide from the store and journal, not the caller's reply.
func TestHAPublicationStateMachine(t *testing.T) {
	p := &Provisioner{cfg: loadProvisionConfig(t, nil)}
	if err := os.MkdirAll(p.cfg.StateDir(), 0700); err != nil {
		t.Fatal(err)
	}
	limit, profile := lifecycle.Profile(t, 24, 3, 8)
	hegel.Test(t, func(t *hegel.T) {
		must := func(err error) {
			if err != nil {
				t.Fatal(err)
			}
		}
		ctx := t.Context()
		s, cfg, stores := haPublicationStore(t, offsite.Config{})
		cut := hegel.Draw(t, hegel.SampledFrom([]string{"missing-release", "before-record", "publishing", "before-unlink", "published"}))
		t.Event("ha-publication-cut/" + cut)
		opts := offsite.CreateOptions{SeriesID: uuid.NewString(), Incremental: hegel.Draw(t, hegel.Booleans())}
		meta := json.RawMessage(fmt.Sprintf(`{"instance":{"id":%q,"name":"vm","rootfs_size_bytes":512}}`, opts.SeriesID))
		var base offsite.Info
		if opts.Incremental {
			t.Event("ha-publication-delta")
			var err error
			base, err = s.CreateHASeries(ctx, "vm", cfg.StoreID, opts, func(_ offsite.Info, _ offsite.SaveDisk, w *offsite.DeltaWriter) (json.RawMessage, error) {
				must(w.Begin("rootfs", 512, false))
				return meta, w.Write("rootfs", 0, 512, bytes.NewReader(make([]byte, 512)))
			})
			must(err)
		}
		if hegel.Draw(t, hegel.Booleans()) {
			opts.Slot, opts.PolicyHash = 42, "daily"
		}
		path := p.haPublishReceipt(cfg.StoreID, opts.SeriesID)
		defer os.Remove(path)
		pending := func() bool { return p.HAPublicationPending(cfg.StoreID, opts.SeriesID) }
		interrupted := errors.New("interrupted live backup")
		var writer *os.File
		var recorded offsite.Info
		at := time.Now().UTC()
		confirmations := 0
		opts.Live = &offsite.LivePublication{
			CapturedAt: func() time.Time { return at },
			Confirmed: func(_ time.Time, hashes map[string]string) {
				confirmations++
				index, err := os.ReadFile(filepath.Join(cfg.Directory, "indexes", recorded.ID, "rootfs.caibx"))
				must(err)
				if len(hashes) != 1 || hashes["rootfs"] != fmt.Sprintf("%x", sha256.Sum256(index)) {
					t.Fatal("confirmation does not match published disk index")
				}
			},
			Record: func(i offsite.Info, digest string) error {
				if cut == "before-record" {
					return interrupted
				}
				recorded = i
				var err error
				writer, err = writeHAJournal(path, haPublication{cfg.StoreID, uuid.NewString(), digest, i})
				return err
			},
			BeforePublish: func(context.Context, offsite.Info) error {
				if cut == "publishing" {
					return interrupted
				}
				return nil
			},
		}
		captures := 0
		capture := func(_ offsite.Info, save offsite.SaveDisk, w *offsite.DeltaWriter) (json.RawMessage, error) {
			captures++
			if captures > 1 {
				t.Fatal("duplicate HA slot triggered another capture")
			}
			if opts.Incremental {
				if w.Parents["rootfs"] != base.ID {
					t.Fatal("unavailable delta parent")
				}
				must(w.Begin("rootfs", 512, true)) // no changed ranges
			} else {
				must(save("rootfs", 512, func(_ context.Context, dst io.Writer) error {
					_, err := dst.Write(make([]byte, 512))
					return err
				}))
			}
			if cut == "missing-release" {
				return meta, interrupted // all bytes arrived, but no completion proof
			}
			return meta, nil
		}
		info, err := s.CreateHASeries(ctx, "vm", cfg.StoreID, opts, capture)
		published := cut == "before-unlink" || cut == "published"
		if writer != nil {
			defer writer.Close()
		}
		if published {
			must(err)
			if info.ID == "" || info != recorded {
				t.Fatal("unrecorded HA publication")
			}
		} else if !errors.Is(err, interrupted) || info.ID != "" {
			t.Fatal("published interrupted HA backup")
		}
		if pending() != (published || cut == "publishing") {
			t.Fatal("wrong HA publication checkpoint")
		}
		if writer != nil {
			if p.RecoverHAPublications(ctx, stores) == nil || !pending() {
				t.Fatal("recovery displaced active HA writer")
			}
			if cut == "published" {
				must(removeHAJournal(path, writer))
			}
			must(writer.Close())
		}
		if cut == "before-unlink" {
			// Still valid JSON with identical metadata, but not the bytes sent.
			key := filepath.Join(cfg.Directory, "manifests", recorded.ID+".json")
			original, err := os.ReadFile(key)
			must(err)
			must(os.WriteFile(key, append(original, '\n'), 0600))
			for range 2 {
				if p.RecoverHAPublications(ctx, stores) == nil || !pending() {
					t.Fatal("resolved changed HA manifest after crash")
				}
			}
			must(os.WriteFile(key, original, 0600))
			// An intact child index can still point at a lost parent chunk.
			chunks, err := filepath.Glob(filepath.Join(cfg.Directory, "chunks", "*", "*"))
			must(err)
			if len(chunks) != 1 {
				t.Fatal("expected one shared chunk", chunks)
			}
			t.Event("ha-publication-missing-chunk")
			must(os.Rename(chunks[0], chunks[0]+".lost"))
			for range 2 {
				if p.RecoverHAPublications(ctx, stores) == nil || !pending() {
					t.Fatal("resolved HA publication with missing chunk")
				}
			}
			must(os.Rename(chunks[0]+".lost", chunks[0]))
		}
		for range hegel.Draw(t, hegel.Integers(2, limit)) {
			must(p.RecoverHAPublications(ctx, stores))
			if pending() {
				t.Fatal("resolved HA publication still fenced")
			}
			if published && opts.Slot != 0 {
				got, err := s.CreateHASeries(ctx, "vm", cfg.StoreID, opts, capture)
				must(err)
				if got != recorded {
					t.Fatal("wrong HA slot replay")
				}
				other := opts
				other.PolicyHash = "changed"
				if _, err := s.CreateHASeries(ctx, "vm", cfg.StoreID, other, capture); !errors.Is(err, offsite.ErrSlotConflict) {
					t.Fatal("HA slot accepted changed policy")
				}
			}
			all, err := s.List(ctx, "")
			must(err)
			if opts.Incremental {
				if len(all) == 0 || all[len(all)-1] != base {
					t.Fatal("previous generation lost")
				}
				all = all[:len(all)-1]
			}
			if published && confirmations != 1 || !published && confirmations != 0 {
				t.Fatal("unexpected confirmation after recovery", confirmations)
			}
			if published && (len(all) != 1 || all[0] != recorded) || !published && len(all) != 0 {
				t.Fatal("HA recovery changed manifest set")
			}
		}
	}, profile...)
}
