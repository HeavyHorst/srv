package offsite

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/folbricht/desync"
	"github.com/google/uuid"
	"hegel.dev/go/hegel"

	"srv/test/lifecycle"
)

type gcGeneration struct {
	id, vm  string
	data    byte
	old     bool
	managed bool
}

type gcMachine struct {
	ctx     context.Context
	store   *Store
	peer    *Store
	receipt bool
	live    []gcGeneration // newest first; never draw from random generation IDs
	seq     int
}

func gcVM(n int) string {
	return uuid.NewSHA1(uuid.NameSpaceDNS, []byte{byte(n)}).String()
}

func (m *gcMachine) create(tc hegel.TestCase, vm int, data byte, old bool) {
	g := gcGeneration{vm: gcVM(vm), data: data, old: old, managed: vm >= 2}
	var opts CreateOptions
	host := m.store
	if g.managed {
		opts = CreateOptions{SeriesID: gcVM(2), PolicyHash: "weekly", Slot: int64(m.seq + 1), Incremental: true}
		if vm == 3 {
			host = m.peer
		}
	}
	// Different instances reuse the same display name. Each disk fits in
	// one object, so reachability follows directly from the input bytes.
	capture := func(save SaveDisk, delta *DeltaWriter) (json.RawMessage, error) {
		meta := fmt.Sprintf(`{"instance":{"name":"vm","id":%q,"rootfs_size_bytes":4},"volumes":[{"id":"db","size_bytes":512}]}`, g.vm)
		if delta != nil {
			inc := delta.Parents["rootfs"] != ""
			if err := delta.Begin("rootfs", 4, inc); err != nil {
				return nil, err
			}
			if !inc {
				if err := delta.Write("rootfs", 0, 4, bytes.NewReader([]byte("root"))); err != nil {
					return nil, err
				}
			}
		} else if err := save("rootfs", 4, func(_ context.Context, w io.Writer) error {
			_, err := io.WriteString(w, "root")
			return err
		}); err != nil {
			return nil, err
		}
		if delta != nil {
			inc := delta.Parents["volume-db"] != ""
			if err := delta.Begin("volume-db", 512, inc); err != nil {
				return nil, err
			}
			for _, prior := range m.live {
				if inc && prior.id == delta.Parents["volume-db"] && prior.data == data {
					return json.RawMessage(meta), nil
				}
			}
			return json.RawMessage(meta), delta.Write("volume-db", 0, 512, bytes.NewReader(bytes.Repeat([]byte{data}, 512)))
		}
		return json.RawMessage(meta), save("volume-db", 512, func(_ context.Context, w io.Writer) error {
			_, err := w.Write(bytes.Repeat([]byte{data}, 512))
			return err
		})
	}
	if g.managed {
		d := host.objects.(*directoryObjects)
		host.objects = &publicationCut{directoryObjects: d, before: vm == 2}
		_, err := host.CreateSeries(m.ctx, "vm", opts, capture)
		host.objects = d
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			tc.Errorf("missed publication cut: %v", err)
		}
	}
	info, err := host.CreateSeries(m.ctx, "vm", opts, capture)
	if err != nil {
		tc.Errorf("create: %v", err)
	}
	if g.managed {
		// A lost response is retried from the other host, without capture.
		for _, peer := range []*Store{m.store, m.peer} {
			retry, err := peer.CreateSeries(m.ctx, "vm", opts, func(SaveDisk, *DeltaWriter) (json.RawMessage, error) {
				return nil, errors.New("duplicate slot")
			})
			if err != nil || retry.ID != info.ID {
				tc.Errorf("retry: %+v, %v; want %s", retry, err, info.ID)
			}
		}
		if vm == 2 {
			if _, err := host.Vacuum(m.ctx, 365000, false, validateFixture); err != nil {
				tc.Errorf("collect aborted upload: %v", err)
			}
		}
	}
	g.id = info.ID
	if old {
		manifest, err := m.store.read(m.ctx, g.id)
		if err != nil {
			tc.Errorf("read seed: %v", err)
		}
		manifest.CreatedAt = time.Unix(1_600_000_000+int64(m.seq), 0).UTC()
		if err := m.store.publish(m.ctx, manifest); err != nil {
			tc.Errorf("age seed: %v", err)
		}
	}
	m.seq++
	m.live = append([]gcGeneration{g}, m.live...)
}

type publicationCut struct {
	*directoryObjects
	before bool
}

func (d *publicationCut) Put(ctx context.Context, key string, b []byte) error {
	if len(key) > 10 && key[:10] == "manifests/" {
		if !d.before {
			if err := d.directoryObjects.Put(ctx, key, b); err != nil {
				return err
			}
		}
		return io.ErrUnexpectedEOF
	}
	return d.directoryObjects.Put(ctx, key, b)
}

func (m *gcMachine) RuleCreate(tc hegel.TestCase) {
	m.create(tc, hegel.Draw(tc, hegel.Integers(0, 3)), byte(hegel.Draw(tc, hegel.Integers(0, 3))), false)
}

func (m *gcMachine) RuleMaintain(tc hegel.TestCase) {
	seen := false
	var expired []string
	m.live = slices.DeleteFunc(m.live, func(g gcGeneration) bool {
		if !g.managed {
			return false
		}
		if seen && g.old {
			expired = append(expired, g.id)
			return true
		}
		seen = true
		return false
	})
	for _, dry := range []bool{true, false} {
		r, err := m.peer.Maintain(m.ctx, gcVM(2), "weekly", 30, 7*24*time.Hour, dry, validateFixture)
		if err != nil || !slices.Equal(r.Expired, expired) {
			tc.Errorf("maintain: %+v, %v; want expired %v", r, err, expired)
		}
	}
	m.receipt = m.receipt || seen
}

func (m *gcMachine) RuleVacuum(tc hegel.TestCase) {
	seen := map[string]bool{}
	var expired []string
	m.live = slices.DeleteFunc(m.live, func(g gcGeneration) bool {
		if !g.managed && seen[g.vm] && g.old {
			expired = append(expired, g.id)
			return true
		}
		seen[g.vm] = true
		return false
	})
	r, err := m.store.Vacuum(m.ctx, 7, false, validateFixture)
	if err != nil || !slices.Equal(r.Expired, expired) {
		tc.Errorf("vacuum: %+v, %v; want expired %v", r, err, expired)
	}
}

type gcInterrupted struct {
	*directoryObjects
	err error
}

func (d gcInterrupted) fenceManifests() error { return d.err }

func (m *gcMachine) RulePurgeRetry(tc hegel.TestCase) {
	if len(m.live) == 0 {
		return
	}
	vm := m.live[hegel.Draw(tc, hegel.Integers(0, len(m.live)-1))].vm
	removed := make(map[byte]bool)
	m.live = slices.DeleteFunc(m.live, func(g gcGeneration) bool {
		if g.vm == vm {
			removed[g.data] = true
		}
		return g.vm == vm
	})
	// Stop after unpublishing but before collecting the now-orphaned indexes.
	d := m.store.objects.(*directoryObjects)
	stop := errors.New("interrupted GC")
	m.store.objects = gcInterrupted{d, stop}
	_, err := m.store.Purge(m.ctx, vm, false)
	m.store.objects = d
	if !errors.Is(err, stop) {
		tc.Errorf("expected interrupted purge, got %v", err)
	}
	m.checkLive(tc)
	r, err := m.store.Purge(m.ctx, vm, false)
	if err != nil || len(r.Expired) != 0 || r.Indexes == 0 {
		tc.Errorf("retry purge: %+v, %v", r, err)
	}
	if slices.ContainsFunc(m.live, func(g gcGeneration) bool { return removed[g.data] }) {
		tc.Event("gc-shared-purge")
	}
}

func (m *gcMachine) checkLive(tc hegel.TestCase) {
	got, err := m.store.List(m.ctx, "")
	if err != nil || len(got) != len(m.live) {
		tc.Errorf("list: %v, %v; want %v", got, err, m.live)
	}
	for i, g := range m.live {
		if got[i].ID != g.id || got[i].InstanceID != g.vm {
			tc.Errorf("generation %d: got %+v, want %+v", i, got[i], g)
		}
		if err := m.store.Verify(m.ctx, g.id, validateFixture); err != nil {
			tc.Errorf("verify %+v: %v", g, err)
		}
	}
}

func (m *gcMachine) InvariantReachability(tc hegel.TestCase) {
	m.checkLive(tc)
	want := map[string]bool{"srv-store-v1": true}
	if m.receipt {
		want[receiptKey(gcVM(2))] = true
	}
	for _, g := range m.live {
		want[manifestKey(g.id)] = true
		want[indexKey(g.id, "volume-db")] = true
		want[indexKey(g.id, "rootfs")] = true
		want[m.store.chunkKey(desync.Digest.Sum([]byte("root")))] = true
		want[m.store.chunkKey(desync.Digest.Sum(bytes.Repeat([]byte{g.data}, 512)))] = true
	}
	keys, err := m.store.objects.List(m.ctx, "")
	slices.Sort(keys)
	if err != nil || !slices.Equal(keys, slices.Sorted(maps.Keys(want))) {
		tc.Errorf("objects: %v, %v; want %v", keys, err, want)
	}
}

func TestBackupGCStateMachine(t *testing.T) {
	steps, opts := lifecycle.Profile(t, 12, 8, 24)
	hegel.Test(t, func(ht *hegel.T) {
		cfg := Config{Directory: ht.TempDir()}
		s, err := Open(cfg)
		if err != nil {
			ht.Fatal(err)
		}
		peer, err := Open(cfg)
		if err != nil {
			ht.Fatal(err)
		}
		m := &gcMachine{ctx: t.Context(), store: s, peer: peer}
		m.create(ht, 0, 1, true)
		m.create(ht, 1, 1, true)
		m.create(ht, 0, 1, true)
		m.create(ht, 2, 1, true)
		m.create(ht, 3, 2, true)
		m.create(ht, 0, 2, false)
		hegel.RunStateful(ht, m, hegel.WithStatefulStepCount(steps), hegel.WithAlwaysCheckInvariants("InvariantReachability"))
		m.RuleVacuum(ht)
		m.RuleMaintain(ht)
		m.InvariantReachability(ht)
	}, opts...)
}
