package provision

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"srv/internal/vmrunner"
)

type volumeTestRunner struct {
	cleanupRunner
	data       string
	released   []string
	releaseErr error
}

func (r *volumeTestRunner) BlockVolume(_ context.Context, q vmrunner.BlockRequest) (vmrunner.BlockVolume, error) {
	switch q.Action {
	case "claim":
		return vmrunner.BlockVolume{Token: "claim-" + q.ID, Device: q.Device, SizeBytes: 512}, nil
	case "release":
		if r.releaseErr != nil {
			return vmrunner.BlockVolume{}, r.releaseErr
		}
		r.released = append(r.released, q.ID)
		return q.Block, nil
	default:
		return vmrunner.BlockVolume{}, errors.New("unexpected block operation")
	}
}

func (r *volumeTestRunner) CopyBlock(_ context.Context, q vmrunner.BlockRequest, w io.Writer) error {
	if q.Name != "demo" || q.Block.Token != "claim-"+q.ID {
		return errors.New("wrong claim")
	}
	_, err := io.WriteString(w, r.data)
	return err
}

func TestBlockVolumeBackupRestore(t *testing.T) {
	ctx := t.Context()
	p, dir := volumeBackupFixture(t)
	runner := &volumeTestRunner{cleanupRunner: p.vmRunner.(cleanupRunner), data: strings.Repeat("a", 512)}
	p.vmRunner = runner
	claim := func(id string) {
		t.Helper()
		if err := p.ChangeVolume(ctx, "demo", "attach", id, 0, VolumeOptions{Device: id}); err != nil {
			t.Fatal(err)
		}
	}
	claim("db")
	if err := p.ChangeVolume(ctx, "demo", "backup", "db", 0); err != nil {
		t.Fatal(err)
	}
	runner.data = "truncated"
	if _, err := p.CreateBackup(ctx, "demo"); err == nil {
		t.Fatal("published short VM backup")
	}
	runner.data = strings.Repeat("b", 512)
	backup, err := p.CreateBackup(ctx, "demo")
	if err != nil {
		t.Fatal(err)
	}
	claim("extra")
	runner.data = strings.Repeat("c", 512)
	if _, _, err := p.RestoreBackup(ctx, "demo", backup.ID); err != nil {
		t.Fatal(err)
	}
	checkVolumeFixture(t, dir, "volumes/db/data.img", "b")
	checkVolumeFixture(t, dir, "volumes/db/backup.img", "a")
	vols, err := p.ListVolumes("demo")
	if err != nil || len(vols) != 2 || vols[0].Block.Token != "" || vols[1].Block.Token != "claim-extra" || !slices.Equal(runner.released, []string{"db"}) {
		t.Fatalf("volumes=%+v released=%v err=%v", vols, runner.released, err)
	}
}

func TestBlockRestoreRecovery(t *testing.T) {
	ctx := t.Context()
	p, dir := volumeBackupFixture(t)
	r := &volumeTestRunner{cleanupRunner: p.vmRunner.(cleanupRunner), data: strings.Repeat("a", 512), releaseErr: io.ErrUnexpectedEOF}
	p.vmRunner = r
	if err := p.ChangeVolume(ctx, "demo", "attach", "db", 0, VolumeOptions{Device: "db"}); err != nil {
		t.Fatal(err)
	}
	if err := p.ChangeVolume(ctx, "demo", "backup", "db", 0); err != nil {
		t.Fatal(err)
	}
	if err := p.ChangeVolume(ctx, "demo", "restore", "db", 0); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatal(err)
	}
	if _, err := p.ListVolumes("demo"); err == nil {
		t.Fatal("pending release did not fence inventory")
	}
	r.releaseErr = nil
	inst, err := p.store.GetInstance(ctx, "demo")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(filepath.Join(dir, "volumes/db/data.img"), 1); err != nil {
		t.Fatal(err)
	}
	if err := p.restoreInstance(ctx, inst); err == nil || len(r.released) != 0 {
		t.Fatalf("released with truncated image: %v, %v", r.released, err)
	}
	writeVolumeFixture(t, dir, "volumes/db/data.img", "a")
	if err := p.restoreInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	if vols, err := p.ListVolumes("demo"); err != nil || len(vols) != 1 || vols[0].Block.Token != "" || !slices.Equal(r.released, []string{"db"}) {
		t.Fatalf("volumes=%+v released=%v err=%v", vols, r.released, err)
	}
}

func TestVMRestoreCommitSurvivesMetadataChanges(t *testing.T) {
	ctx := t.Context()
	p, dir := volumeBackupFixture(t)
	r := &volumeTestRunner{cleanupRunner: p.vmRunner.(cleanupRunner), data: strings.Repeat("a", 512), releaseErr: io.ErrUnexpectedEOF}
	p.vmRunner = r
	if err := p.ChangeVolume(ctx, "demo", "attach", "db", 0, VolumeOptions{Device: "db"}); err != nil {
		t.Fatal(err)
	}
	backup, err := p.CreateBackup(ctx, "demo")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.RestoreBackup(ctx, "demo", backup.ID); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("expected interrupted release, got %v", err)
	}
	root := filepath.Join(dir, "volumes")
	op, err := readBlockOperation(root, "demo")
	if err != nil || op == nil {
		t.Fatalf("pending restore: %v, %v", op, err)
	}
	stage := filepath.Join(dir, ".srv-volumes-"+op.Request.OperationID)
	if _, err := os.Stat(filepath.Join(stage, "db", "device.json")); err != nil {
		t.Fatal("missing exchanged tree while cleanup is pending", err)
	}
	inst, err := p.store.GetInstance(ctx, "demo")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Start(ctx, "demo"); err == nil || !strings.Contains(err.Error(), "pending block operation") {
		t.Fatalf("expected early start fence, got %v", err)
	}
	if got, err := p.store.GetInstance(ctx, "demo"); err != nil || !got.UpdatedAt.Equal(inst.UpdatedAt) || got.State != inst.State {
		t.Fatalf("start changed restore state: %+v, %v", got, err)
	}
	inst.UpdatedAt = inst.UpdatedAt.Add(time.Minute)
	inst.LastError = "unrelated metadata update"
	if err := p.store.UpdateInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	r.releaseErr = nil
	// A different attempt at the very same backup has no SQLite commit.
	other := *op
	other.Request.OperationID = uuid.NewString()
	unrelated := filepath.Join(dir, ".srv-volumes-"+other.Request.OperationID)
	if err := os.Mkdir(unrelated, 0700); err != nil {
		t.Fatal(err)
	}
	if err := other.save(root); err != nil {
		t.Fatal(err)
	}
	if err := p.RestoreInstance(ctx, "demo"); err == nil || !strings.Contains(err.Error(), "cannot confirm") || len(r.released) != 0 {
		t.Fatalf("unconfirmed restore: %v, releases %v", err, r.released)
	}
	if err := op.save(root); err != nil {
		t.Fatal(err)
	}
	if err := p.RestoreInstance(ctx, "demo"); err != nil || !slices.Equal(r.released, []string{"db"}) {
		t.Fatalf("committed restore: %v, releases %v", err, r.released)
	}
	if err := absentPath(stage); err != nil {
		t.Fatal("committed restore left a stage blocking snapshots", err)
	}
	if _, err := os.Stat(unrelated); err != nil {
		t.Fatal("removed unconfirmed stage", err)
	}
	checkVolumeFixture(t, dir, "volumes/db/data.img", "a")
	if err := absentPath(filepath.Join(root, blockMarker)); err != nil {
		t.Fatal(err)
	}
}

func TestStartupReclaimsOnlyUnpublishedBackupStages(t *testing.T) {
	p, dir := volumeBackupFixture(t)
	stage, err := os.MkdirTemp(dir, ".offsite-")
	if err != nil {
		t.Fatal(err)
	}
	writeVolumeFixture(t, stage, "rootfs", "R")
	writeVolumeFixture(t, stage, "volume-db", "D")
	scratch := []string{stage}
	for _, prefix := range []string{".copy-", ".binding-", ".block-intent-", ".policy-"} {
		writeVolumeFixture(t, dir, prefix+"123", "partial")
		scratch = append(scratch, filepath.Join(dir, prefix+"123"))
	}
	keep := []string{"volumes/db/data.img", "volumes/db/backup.img", ".srv-volumes-123/db/data.img", ".offsite-other/rootfs", ".copy-other"}
	for _, path := range keep {
		writeVolumeFixture(t, dir, path, "D")
	}
	for range 2 {
		if err := p.RestoreInstance(t.Context(), "demo"); err != nil {
			t.Fatal(err)
		}
		for _, path := range scratch {
			if err := absentPath(path); err != nil {
				t.Fatal(err)
			}
		}
		for _, path := range keep {
			checkVolumeFixture(t, dir, path, "D")
		}
	}
}

func TestStartupRejectsUnexpectedBackupStageContents(t *testing.T) {
	p, dir := volumeBackupFixture(t)
	writeVolumeFixture(t, dir, ".offsite-123/rootfs", "R")
	writeVolumeFixture(t, dir, "volumes/db/data.img", "D")
	if err := os.Symlink(filepath.Join(dir, "volumes/db"), filepath.Join(dir, ".offsite-123/volume-db")); err != nil {
		t.Fatal(err)
	}
	if err := p.RestoreInstance(t.Context(), "demo"); err == nil {
		t.Fatal("accepted unexpected symlink")
	}
	checkVolumeFixture(t, dir, ".offsite-123/rootfs", "R")
	checkVolumeFixture(t, dir, "volumes/db/data.img", "D")
}

func TestHostBindingsAreNotPortable(t *testing.T) {
	p, dir := volumeFixture(t)
	root := filepath.Join(dir, "volumes")
	writeVolumeFixture(t, dir, "volumes/db/attached", "")
	if err := writeBinding(filepath.Join(root, "db"), vmrunner.BlockVolume{Device: "raw", SizeBytes: 512, Token: "local"}); err != nil {
		t.Fatal(err)
	}
	if _, err := p.ListVolumes("demo"); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadVolumes(root); err == nil {
		t.Fatal("accepted host binding in recovered tree")
	}
	writeVolumeFixture(t, dir, "volumes/db/data.img", "d")
	if _, err := p.ListVolumes("demo"); err == nil {
		t.Fatal("accepted two backing stores")
	}
	if err := os.Remove(filepath.Join(root, "db", "data.img")); err != nil {
		t.Fatal(err)
	}
	if err := p.ChangeVolume(t.Context(), "demo", "grow", "db", 1024); err == nil || !strings.Contains(err.Error(), "LVM") {
		t.Fatal(err)
	}
}
