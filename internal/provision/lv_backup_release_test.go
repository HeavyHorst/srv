package provision

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"srv/internal/vmrunner"
)

type releaseTestRunner struct {
	offsiteRunner
	stage, generation, abandoned, invalidated string
	confirmErr, releaseErr                    error
}

func (r *releaseTestRunner) BackupBlocks(ctx context.Context, name, generation string, qs []vmrunner.BlockRequest, parents map[string]string, consume func(string, int64, int64, io.Reader) error) error {
	r.generation = generation
	if err := r.offsiteRunner.BackupBlocks(ctx, name, generation, qs, parents, consume); err != nil {
		return err
	}
	if r.stage != "" {
		// Block publication after the stream succeeds.
		return os.Mkdir(filepath.Join(r.stage, backupManifestName), 0700)
	}
	return nil
}

func (r *releaseTestRunner) ConfirmBackup(context.Context, string, string, []vmrunner.BlockRequest) error {
	return r.confirmErr
}

func (r *releaseTestRunner) ReleaseBackup(ctx context.Context, name, generation string, invalidate bool) error {
	if name != "demo" || ctx.Err() != nil {
		return errors.New("wrong VM or canceled cleanup")
	}
	if invalidate {
		r.invalidated = generation
	} else {
		r.abandoned = generation
	}
	return r.releaseErr
}

func TestLocalLVBackupRelease(t *testing.T) {
	p, dir := volumeBackupFixture(t)
	r := &releaseTestRunner{offsiteRunner: offsiteRunner{&volumeTestRunner{cleanupRunner: p.vmRunner.(cleanupRunner)}}}
	p.vmRunner = r
	vol := filepath.Join(dir, "volumes/live")
	if err := os.MkdirAll(vol, 0770); err != nil {
		t.Fatal(err)
	}
	if err := writeBinding(vol, vmrunner.BlockVolume{Token: "claim-live", Storage: "fast", SizeBytes: 512}); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	r.stage = filepath.Join(p.cfg.BackupsDir(), "demo", backupStageName)
	if _, err := p.CreateBackup(ctx, "demo"); err == nil || r.generation == "" || r.abandoned != r.generation || r.invalidated != "" {
		t.Fatalf("publication failure did not abandon generation: %+v, %v", r, err)
	}
	r.stage, r.abandoned, r.confirmErr = "", "", errors.New("lost reply")
	if _, err := p.CreateBackup(ctx, "demo"); err != nil || r.abandoned != r.generation || r.invalidated != "" {
		t.Fatalf("lost confirmation: %+v, %v", r, err)
	}
	r.abandoned, r.confirmErr = "", nil
	b, err := p.CreateBackup(ctx, "demo")
	if err != nil || r.abandoned != "" || r.invalidated != "" {
		t.Fatalf("confirmed backup: %+v, %v", r, err)
	}
	r.releaseErr = errors.New("runner unavailable")
	if _, err := p.DeleteBackup(ctx, "demo", b.ID); !errors.Is(err, r.releaseErr) {
		t.Fatalf("delete despite failed release: %v", err)
	}
	r.invalidated, r.releaseErr = "", nil
	if _, err := p.DeleteBackup(ctx, "demo", b.ID); err != nil || r.invalidated != r.generation {
		t.Fatalf("delete retry: %+v, %v", r, err)
	}
}
