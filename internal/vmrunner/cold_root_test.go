package vmrunner

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"srv/internal/storage"
)

type testColdLV struct {
	target string
	data   []byte
	fail   string
	writes int
}

func (d *testColdLV) local(context.Context, ColdRequest, *coldDiskRecord) (string, bool, error) {
	return d.target, d.data != nil, nil
}

func (d *testColdLV) copyTo(_ context.Context, _ ColdRequest, f *os.File) error {
	_, err := f.Write(d.data)
	return err
}

func (d *testColdLV) release(context.Context, ColdRequest) error {
	if d.fail == "before-release" {
		return io.ErrUnexpectedEOF
	}
	d.data = nil
	if d.fail == "release" {
		return io.ErrUnexpectedEOF
	}
	return nil
}

func (d *testColdLV) restore(_ context.Context, q ColdRequest, r *coldDiskRecord, f *os.File) error {
	d.writes++
	if d.fail == "write" || d.target != r.Target || *q.Root != *r.Root {
		return errors.New("invalid or failed destination")
	}
	b, err := io.ReadAll(f)
	if err != nil {
		return err
	}
	d.data = b
	if d.fail == "publish" {
		return io.ErrUnexpectedEOF
	}
	return nil
}

func TestColdRootRecovery(t *testing.T) {
	for _, pool := range []string{"vg", "vg/thin"} {
		t.Run(pool, func(t *testing.T) {
			f := newColdFixture(t)
			if err := os.RemoveAll(f.disk); err != nil {
				t.Fatal(err)
			}
			oldCreate := storage.CreateSubvolume
			t.Cleanup(func() { storage.CreateSubvolume = oldCreate })
			storage.CreateSubvolume = func(_ context.Context, path string) error {
				f.volume(path, nil, "", "")
				return os.Remove(filepath.Join(path, "rootfs.img"))
			}
			data := bytes.Repeat([]byte{1, 0, 2, 3}, 256)
			d := &testColdLV{target: pool, data: data}
			f.q.Root = &BlockVolume{Token: uuid.NewString(), Storage: "fast", SizeBytes: int64(len(data)), FS: "ext4"}
			call := func(action, phase string, fail bool) {
				t.Helper()
				q := f.q
				q.Action = action
				if err := os.MkdirAll(f.s.coldStageDir(q.Name), 0700); err != nil {
					t.Fatal(err)
				}
				r, err := f.s.readCold(q)
				if err != nil {
					t.Fatal(err)
				}
				_, err = f.s.coldRootLocked(t.Context(), q, r, d)
				if (err != nil) != fail {
					t.Fatalf("%s: %v", action, err)
				}
				f.must("status", phase)
				if err := f.s.coldStartFence(q); (err == nil) != (phase == "hot") {
					t.Fatalf("start after %s: %v", action, err)
				}
			}
			f.failPut = true
			call("offload", "hot", true)
			if !bytes.Equal(d.data, data) || len(f.objects) != 1 {
				t.Fatal("lost upload reply lost local authority or remote tracking")
			}
			f.failPut, d.fail = false, "before-release"
			call("offload", "evicting", true)
			f.failGet = true
			call("hydrate", "hot", false)
			f.failGet, d.fail = false, "release"
			call("offload", "evicting", true)
			call("offload", "cold", false)
			call("purge", "cold", true)
			if d.data != nil || len(f.objects) != 1 {
				t.Fatal("cold object not authoritative")
			}
			wrong := *f.q.Root
			wrong.Storage = "other"
			if _, err := f.c.ColdDisk(t.Context(), ColdRequest{Name: f.q.Name, InstanceID: f.q.InstanceID, Root: &wrong, Action: "status"}); err == nil {
				t.Fatal("accepted replacement pool")
			}
			f.failGet = true
			call("hydrate", "restoring", true)
			call("offload", "restoring", true)
			f.failGet, d.fail = false, "write"
			call("hydrate", "restoring", true)
			call("purge", "restoring", true)
			d.fail = "publish"
			call("hydrate", "restoring", true)
			f.failGet = true
			call("hydrate", "hot", false)
			call("hydrate", "hot", false)
			if d.writes != 2 || !bytes.Equal(d.data, data) {
				t.Fatal("hydration replay rewrote or lost the verified LV")
			}
			f.failGet, d.data = false, nil
			call("hydrate", "hot", true)
			call("purge", "hot", true)
			d.data = data
			call("purge", "hot", false)
			if len(f.objects) != 0 {
				t.Fatal("remote generation retained after purge")
			}
		})
	}
}

func TestColdRootRegistryFences(t *testing.T) {
	q := ColdRequest{Name: "demo", InstanceID: uuid.NewString(), Root: &BlockVolume{Storage: "fast", FS: "ext4", Token: uuid.NewString(), SizeBytes: 512}}
	r := &coldDiskRecord{Root: q.Root, Phase: "restoring", Target: "vg/thin"}
	r.Object.ID = uuid.NewString()
	p := blockPolicy{Pools: map[string]string{"fast": "vg/other"}}
	claims := blockClaims{}
	d := coldRootRegistry{blockRegistry{t.TempDir(), func(bool) (blockPolicy, blockClaims, error) { return p, claims, nil }}}
	if _, _, err := d.local(t.Context(), q, r); err == nil {
		t.Fatal("accepted remapped pool")
	}
	p.Pools["fast"] = r.Target
	if _, present, err := d.local(t.Context(), q, r); err != nil || present {
		t.Fatal("expected missing claim", err)
	}
	claims[q.Root.Token] = blockClaim{Block: *q.Root, Name: q.Name, ID: RootClaimID(q.InstanceID), Target: r.Target, OperationID: uuid.NewString(), State: "creating"}
	if _, _, err := d.local(t.Context(), q, r); err == nil {
		t.Fatal("accepted interrupted allocation for another operation")
	}
}
