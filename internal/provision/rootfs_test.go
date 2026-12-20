package provision

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"srv/internal/model"
	"srv/internal/storage"
	"srv/internal/vmrunner"
)

type rootRunner struct {
	cleanupRunner
	requests []vmrunner.BlockRequest
	lose     string
	token    string
}

func (r *rootRunner) BlockVolume(_ context.Context, q vmrunner.BlockRequest) (vmrunner.BlockVolume, error) {
	r.requests = append(r.requests, q)
	if q.Action == r.lose {
		return vmrunner.BlockVolume{}, io.ErrUnexpectedEOF
	}
	switch q.Action {
	case "create":
		return vmrunner.BlockVolume{Storage: q.Storage, Token: r.token, SizeBytes: q.SizeBytes, FS: "ext4"}, nil
	case "grow":
		q.Block.SizeBytes = q.SizeBytes
	}
	return q.Block, nil
}

func rootFixture(t *testing.T) (*Provisioner, *rootRunner, model.RootFSBinding) {
	t.Helper()
	p, _ := volumeFixture(t)
	r := &rootRunner{cleanupRunner: p.vmRunner.(cleanupRunner), token: uuid.NewString()}
	p.vmRunner = r
	i, err := p.store.GetInstance(t.Context(), "demo")
	if err != nil {
		t.Fatal(err)
	}
	b := model.RootFSBinding{Pool: "thin", Token: uuid.NewString()}
	if err := p.store.UpdateRootFS(t.Context(), &i, b, "", i.RootFSSizeBytes); err != nil {
		t.Fatal(err)
	}
	return p, r, b
}

func TestRootMoveDecision(t *testing.T) {
	from := model.RootFSBinding{Pool: "thin", Token: uuid.NewString()}
	for _, to := range []model.RootFSBinding{{Pool: "fast", Token: uuid.NewString()}, {}} {
		m := rootMove{From: from, To: to, Target: to.Pool}
		for _, tc := range []struct {
			active model.RootFSBinding
			target string
			want   rootMoveStep
		}{
			{from, to.Pool, rootCopy}, {from, from.Pool, rootCancel}, {from, "other", 0},
			{to, to.Pool, rootCleanup}, {to, from.Pool, 0}, {to, "other", 0},
			{model.RootFSBinding{Pool: from.Pool, Token: uuid.NewString()}, to.Pool, 0},
		} {
			if got, err := m.decide(tc.active, tc.target); got != tc.want || (err != nil) != (tc.want == 0) {
				t.Fatalf("%+v: got %d, %v", tc, got, err)
			}
		}
	}
}

func TestRootMoveLostReplies(t *testing.T) {
	ctx := t.Context()
	p, r, src := rootFixture(t)
	move := func(pool string) (model.Instance, error) { return p.MoveRootFS(ctx, "demo", pool) }
	for _, action := range []string{"create", "copy-root", "release"} {
		r.lose = action
		if _, err := move("fast"); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("%s: %v", action, err)
		}
		i, err := p.store.GetInstance(ctx, "demo")
		if err != nil || i.RootFSMove == "" || (i.RootFSBinding == src) != (action != "release") {
			t.Fatalf("%s: wrong active disk: %+v, %v", action, i, err)
		}
		if _, err := p.Start(ctx, "demo"); !errors.Is(err, errRootMove) {
			t.Fatalf("start: %v", err)
		}
		if _, err := move("other"); !errors.Is(err, errRootMove) {
			t.Fatalf("wrong target: %v", err)
		}
		if _, err := p.SnapshotInstances(ctx); !errors.Is(err, errRootMove) {
			t.Fatal(err)
		}
	}
	r.lose = ""
	for range 2 {
		i, err := move("fast")
		if err != nil || i.RootFSMove != "" || i.RootFSBinding.Token != r.token {
			t.Fatal(i, err)
		}
	}
	if len(r.requests) == 0 || r.requests[0].Action != "root-capacity" {
		t.Fatal("missing pool preflight", r.requests)
	}
	qs := r.requests[1:]
	if len(qs) != 7 || qs[0].OperationID == "" || qs[0] != qs[1] || qs[1] != qs[3] || qs[2].Source.Token != src.Token || qs[4].Block.Token != r.token || qs[5] != qs[6] || qs[5].Block.Token != src.Token {
		t.Fatalf("unexpected replay: %+v", qs)
	}
}

func TestRootGrowLostReply(t *testing.T) {
	p, r, src := rootFixture(t)
	before, err := p.store.GetInstance(t.Context(), "demo")
	if err != nil {
		t.Fatal(err)
	}
	resize := func(size int64) (model.Instance, error) {
		return p.Resize(t.Context(), "demo", CreateOptions{RootFSSizeBytes: size})
	}
	r.lose = "grow"
	if _, err := resize(6 << 30); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatal(err)
	}
	r.lose = ""
	if _, err := resize(7 << 30); err == nil || !strings.HasSuffix(err.Error(), "resize demo --rootfs-size 6442450944B") {
		t.Fatal("wrong recovery command", err)
	}
	if _, err := p.MoveRootFS(t.Context(), "demo", "fast"); err == nil {
		t.Fatal("moved during grow")
	}
	if _, err := resize(6 << 30); err != nil {
		t.Fatal(err)
	}
	i, err := p.store.GetInstance(t.Context(), "demo")
	if err != nil || i.RootFSMove != "" || i.RootFSBinding != src || i.RootFSSizeBytes != 6<<30 || len(r.requests) != 2 || r.requests[0] != r.requests[1] {
		t.Fatal(i, r.requests, err)
	}
	if err := p.store.UpdateInstance(t.Context(), before); err == nil {
		t.Fatal("stale writer undid grow")
	}
}

func TestRootImageCrashRecovery(t *testing.T) {
	for _, cut := range []string{"empty", "unidentified-data", "verified", "renamed"} {
		t.Run(cut, func(t *testing.T) {
			ctx := t.Context()
			p, dir := volumeFixture(t)
			r := &rootRunner{cleanupRunner: p.vmRunner.(cleanupRunner)}
			p.vmRunner = r
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			i, err := p.store.GetInstance(ctx, "demo")
			must(err)
			data := bytes.Repeat([]byte{0xa5}, 4096)
			i.RootFSSizeBytes = int64(len(data))
			must(p.store.UpdateInstance(ctx, i))
			m := rootMove{Instance: i.ID, Operation: uuid.NewString(), From: model.RootFSBinding{Pool: "thin", Token: uuid.NewString()}, Size: i.RootFSSizeBytes}
			must(p.saveRootMove(ctx, &i, m, m.From))
			disk := filepath.Join(dir, "disk")
			stage := disk + "-" + m.Operation
			must(storage.CreateSubvolume(ctx, stage))
			if cut == "empty" || cut == "unidentified-data" {
				original := storage.DeleteSubvolume
				t.Cleanup(func() { storage.DeleteSubvolume = original })
				storage.DeleteSubvolume = func(ctx context.Context, path string, id storage.SubvolumeIdentity) error {
					got, err := storage.InspectSubvolume(ctx, path)
					if err != nil || path != stage || got != id {
						t.Fatal("wrong deletion", path, id, err)
					}
					return os.Remove(path)
				}
				if cut == "unidentified-data" {
					must(os.WriteFile(filepath.Join(stage, "other"), data, 0600))
					if _, err := p.MoveRootFS(ctx, "demo", "thin"); err == nil {
						t.Fatal("adopted nonempty stage")
					}
					return
				}
				for range 2 {
					got, err := p.MoveRootFS(ctx, "demo", "thin")
					must(err)
					if got.RootFSMove != "" || got.RootFSBinding != m.From {
						t.Fatal(got)
					}
				}
				must(absentPath(stage))
				return
			}
			m.Image, err = storage.InspectSubvolume(ctx, stage)
			must(err)
			digest := sha256.Sum256(data)
			m.Digest = digest[:]
			must(os.WriteFile(filepath.Join(stage, "rootfs.img"), data, 0600))
			must(p.saveRootMove(ctx, &i, m, m.From))
			image := filepath.Join(stage, "rootfs.img")
			if cut == "renamed" {
				must(os.Rename(stage, disk))
				image = i.RootFSPath
			}
			for _, bad := range [][]byte{data[:512], make([]byte, len(data)), append(bytes.Clone(data), 0)} {
				must(os.WriteFile(image, bad, 0600))
				if _, err := p.MoveRootFS(ctx, "demo", "btrfs"); err == nil || len(r.requests) > 0 {
					t.Fatal("accepted corrupt image", err, r.requests)
				}
			}
			must(os.WriteFile(image, data, 0600))
			source := rootVolume(i, m.From)
			claims := &volumeMachineRunner{cleanupRunner: r.cleanupRunner, name: i.Name, loseAck: true,
				claims: map[string]vmrunner.BlockVolume{source.ID: source.Block, "rootfs": {Token: "data"}}}
			p.vmRunner = claims
			if _, err := p.MoveRootFS(ctx, "demo", "btrfs"); !errors.Is(err, io.ErrUnexpectedEOF) || claims.unacked == nil {
				t.Fatal("expected lost release reply", err)
			}
			got, err := os.ReadFile(i.RootFSPath)
			if err != nil || !bytes.Equal(got, data) {
				t.Fatal("missing or corrupt published image", err)
			}
			for range 2 {
				got, err := p.MoveRootFS(ctx, "demo", "btrfs")
				must(err)
				if got.RootFSMove != "" || got.RootFSBinding.Token != "" {
					t.Fatal(got)
				}
			}
			if claims.unacked != nil || len(claims.claims) != 1 || claims.claims["rootfs"].Token != "data" {
				t.Fatal("release retry changed the wrong claim", claims.claims, claims.unacked)
			}
		})
	}
}

func TestRootLVBackupScope(t *testing.T) {
	p, dir := volumeBackupFixture(t)
	ctx := t.Context()
	i, err := p.store.GetInstance(ctx, "demo")
	if err != nil {
		t.Fatal(err)
	}
	if err := p.store.UpdateRootFS(ctx, &i, model.RootFSBinding{Pool: "thin", Token: uuid.NewString()}, "", i.RootFSSizeBytes); err != nil {
		t.Fatal(err)
	}
	if _, err := p.ListBackups(ctx, "demo"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.CreateBackup(ctx, "demo"); err == nil || !strings.Contains(err.Error(), "grouped LV backup") {
		t.Fatal(err)
	}
	writeVolumeFixture(t, dir, "volumes/data/data.img", "X")
	if err := p.ChangeVolume(ctx, "demo", "backup", "data", 0); err != nil {
		t.Fatal(err)
	}
	checkVolumeFixture(t, dir, "volumes/data/backup.img", "X")
}
