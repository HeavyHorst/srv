package provision

import (
	"bytes"
	"context"
	"database/sql"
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

type restoreRunner struct {
	cleanupRunner
	requests []vmrunner.BlockRequest
	writes   map[string][]byte
	fail     string
}

func (r *restoreRunner) BlockVolume(_ context.Context, q vmrunner.BlockRequest) (vmrunner.BlockVolume, error) {
	r.requests = append(r.requests, q)
	if q.Action == r.fail {
		return vmrunner.BlockVolume{}, io.ErrUnexpectedEOF
	}
	if q.Action == "create" {
		return vmrunner.BlockVolume{Token: uuid.NewString(), Storage: q.Storage, FS: q.FS, SizeBytes: q.SizeBytes}, nil
	}
	return q.Block, nil
}

func (r *restoreRunner) WriteVolumeTarget(_ context.Context, q vmrunner.BlockRequest, src io.Reader) error {
	if q.Action != "target" || q.OperationID != r.requests[len(r.requests)-1].OperationID || q.Block.Token == "" {
		return errors.New("unbound target")
	}
	data, err := io.ReadAll(src)
	r.writes[q.Block.Token] = data
	if r.fail == "cancel" && q.ID == "db" {
		return io.ErrShortWrite
	}
	return err
}

func TestBackupAfterInterruptionAndLostVolumeMapping(t *testing.T) {
	p, dir := volumeBackupFixture(t)
	ctx := t.Context()
	base, err := p.instanceBackupsDir("demo")
	if err != nil {
		t.Fatal(err)
	}
	writeVolumeFixture(t, base, ".pending/volumes.work/partial", "X")
	p.vmRunner = offsiteRunner{&volumeTestRunner{cleanupRunner: p.vmRunner.(cleanupRunner)}}
	live := filepath.Join(dir, "volumes/live")
	if err := os.MkdirAll(live, 0770); err != nil {
		t.Fatal(err)
	}
	if err := writeBinding(live, vmrunner.BlockVolume{Storage: "fast", Token: "claim-live", SizeBytes: 512}); err != nil {
		t.Fatal(err)
	}
	b, err := p.CreateBackup(ctx, "demo")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(base, ".pending")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("private backup stage remains", err)
	}
	if err := os.RemoveAll(live); err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.RestoreBackup(ctx, "demo", b.ID); err == nil || !strings.Contains(err.Error(), "--volume-storage live=") {
		t.Fatal("missing explicit target check", err)
	}
	if _, _, err := p.RestoreBackupWithTargets(ctx, "demo", b.ID, map[string]string{"live": "btrfs"}); err != nil {
		t.Fatal(err)
	}
	checkVolumeFixture(t, live, "data.img", "L")
}

func TestRestoreManagedTargets(t *testing.T) {
	for _, fail := range []string{"create", "cancel", "release", "database", "same-pool", "btrfs"} {
		t.Run(fail, func(t *testing.T) {
			ctx := t.Context()
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			p, dir := volumeBackupFixture(t)
			inst, err := p.store.GetInstance(ctx, "demo")
			must(err)
			image := make([]byte, 4096)
			image[1080], image[1081], image[1120] = 0x53, 0xef, 0x40
			must(os.WriteFile(inst.RootFSPath, image, 0660))
			inst.RootFSSizeBytes = int64(len(image))
			must(p.store.UpdateInstance(ctx, inst))
			writeVolumeFixture(t, dir, "volumes/db/data.img", "A")
			backup, err := p.CreateBackup(ctx, inst.Name)
			must(err)
			must(os.RemoveAll(filepath.Dir(inst.RootFSPath)))
			inst.RootFSSizeBytes *= 2
			must(p.store.UpdateInstance(ctx, inst))
			old := model.RootFSBinding{Pool: "thin", Token: uuid.NewString()}
			must(p.store.UpdateRootFS(ctx, &inst, old, "", inst.RootFSSizeBytes))
			admin, err := p.RestoreNeedsAdmin(inst.Name, backup.ID)
			must(err)
			if !admin {
				t.Fatal("managed root did not require admin")
			}
			db := filepath.Join(dir, "volumes/db")
			must(os.Remove(filepath.Join(db, "data.img")))
			data := vmrunner.BlockVolume{Storage: "fast", Token: uuid.NewString(), SizeBytes: 1024, FS: "xfs"}
			must(writeBinding(db, data))
			r := &restoreRunner{cleanupRunner: p.vmRunner.(cleanupRunner), writes: make(map[string][]byte), fail: fail}
			p.vmRunner = r
			var targets map[string]string
			if fail == "btrfs" {
				targets = map[string]string{"@rootfs": "btrfs", "db": "btrfs"}
			}
			if fail == "database" {
				db, err := sql.Open("sqlite", p.cfg.DatabasePath())
				must(err)
				defer db.Close()
				_, err = db.Exec(`CREATE TRIGGER fail_restore BEFORE UPDATE OF restore_operation ON instances BEGIN SELECT RAISE(ABORT, 'restore failed'); END`)
				must(err)
			}
			_, _, err = p.RestoreBackupWithTargets(ctx, inst.Name, backup.ID, targets)
			if fail == "same-pool" || fail == "btrfs" {
				must(err)
			} else if fail == "database" {
				if err == nil || !strings.Contains(err.Error(), "restore failed") || len(r.writes) != 2 {
					t.Fatal("expected SQLite failure after both target writes", err)
				}
			} else if !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatal("expected lost runner reply", err)
			}
			if fail == "release" {
				if _, err := p.Resize(ctx, inst.Name, CreateOptions{RootFSSizeBytes: 8 << 20}); err == nil || !strings.Contains(err.Error(), "pending volume operation") {
					t.Fatal("expected resize fence after committed restore", err)
				}
			}
			r.fail = ""
			must(p.RestoreInstance(ctx, inst.Name))
			got, err := p.store.GetInstance(ctx, inst.Name)
			must(err)
			vols, err := p.ListVolumes(inst.Name)
			must(err)
			rollback := fail == "create" || fail == "cancel" || fail == "database"
			for _, q := range r.requests {
				if q.Action == "release" && (rollback || q.Block.Token != old.Token && q.Block.Token != data.Token) || q.Action == "cancel" && !rollback {
					t.Fatalf("unsafe cleanup: %+v", q)
				}
			}
			switch {
			case rollback:
				if got.RootFSBinding != old || got.RootFSSizeBytes != inst.RootFSSizeBytes || vols[0].Block != data || r.requests[len(r.requests)-1].Action != "cancel" {
					t.Fatal("lost original authority", got, vols, r.requests)
				}
			case fail == "btrfs":
				b, err := os.ReadFile(inst.RootFSPath)
				must(err)
				if got.RootFSBinding.Managed() || !bytes.Equal(b, image) || vols[0].Block.Token != "" {
					t.Fatal("missing restored images")
				}
			default:
				if len(r.writes) != 2 || got.RootFSBinding.Pool != old.Pool || got.RootFSSizeBytes != int64(len(image)) || !bytes.Equal(r.writes[got.RootFSBinding.Token], image) || vols[0].Block.Storage != data.Storage || !bytes.Equal(r.writes[vols[0].Block.Token], bytes.Repeat([]byte("A"), 512)) {
					t.Fatal("wrong restored generation", got, vols, r.requests)
				}
			}
		})
	}
}

func TestRestoreImageToManagedDataVerification(t *testing.T) {
	ctx := t.Context()
	p, dir := volumeBackupFixture(t)
	writeVolumeFixture(t, dir, "volumes/db/data.img", "A")
	backup, err := p.CreateBackup(ctx, "demo")
	if err != nil {
		t.Fatal(err)
	}
	writeVolumeFixture(t, dir, "volumes/db/data.img", "B")
	r := &restoreRunner{cleanupRunner: p.vmRunner.(cleanupRunner), writes: make(map[string][]byte), fail: "verify-root"}
	p.vmRunner = r
	if _, _, err := p.RestoreBackupWithTargets(ctx, "demo", backup.ID, map[string]string{"db": "fast"}); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatal("expected failed successor verification", err)
	}
	root := filepath.Join(dir, "volumes")
	op, err := readBlockOperation(root, "demo")
	if err != nil || op == nil {
		t.Fatal("missing recovery journal", err)
	}
	checkVolumeFixture(t, op.stage(root), "db/data.img", "B")
	alloc := op.Restore.Allocations["db"]
	if got := r.requests[len(r.requests)-1]; got.ID != "db" || got.Block != alloc.Block || got.OperationID != alloc.OperationID || alloc.Replaces != nil {
		t.Fatal("wrong successor verification", got)
	}
	r.fail = ""
	if err := p.RestoreInstance(ctx, "demo"); err != nil {
		t.Fatal(err)
	}
	if err := absentPath(op.stage(root)); err != nil {
		t.Fatal(err)
	}
}

func TestRestoreImageToManagedRoot(t *testing.T) {
	ctx := t.Context()
	p, dir := volumeBackupFixture(t)
	inst, err := p.store.GetInstance(ctx, "demo")
	if err != nil {
		t.Fatal(err)
	}
	image := make([]byte, 4096)
	image[1080], image[1081], image[1120] = 0x53, 0xef, 0x40
	inst.RootFSSizeBytes = int64(len(image))
	if err := errors.Join(os.WriteFile(inst.RootFSPath, image, 0660), p.store.UpdateInstance(ctx, inst)); err != nil {
		t.Fatal(err)
	}
	backup, err := p.CreateBackup(ctx, inst.Name)
	if err != nil {
		t.Fatal(err)
	}
	r := &restoreRunner{cleanupRunner: p.vmRunner.(cleanupRunner), writes: make(map[string][]byte)}
	p.vmRunner = r
	remove := storage.DeleteSubvolume
	t.Cleanup(func() { storage.DeleteSubvolume = remove })
	storage.DeleteSubvolume = func(ctx context.Context, path string, id storage.SubvolumeIdentity) error {
		live, err := p.store.GetInstance(ctx, inst.Name)
		got, inspectErr := storage.InspectSubvolume(ctx, path)
		if err != nil || inspectErr != nil || id != got || path != filepath.Join(dir, "disk") || live.RootFSBinding.Pool != "fast" || !bytes.Equal(r.writes[live.RootFSBinding.Token], image) {
			t.Fatal("premature or wrong disk deletion", live, path, err, inspectErr)
		}
		return os.RemoveAll(path)
	}
	if _, _, err := p.RestoreBackupWithTargets(ctx, inst.Name, backup.ID, map[string]string{"@rootfs": "fast"}); err != nil {
		t.Fatal(err)
	}
	if err := absentPath(filepath.Dir(inst.RootFSPath)); err != nil {
		t.Fatal(err)
	}
}
