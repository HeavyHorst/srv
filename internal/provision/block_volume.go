package provision

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/google/uuid"
	"srv/internal/storage"
	"srv/internal/vmrunner"
)

type VolumeOptions struct{ Storage, Device, FS, BackupPolicy string }

func (v VolumeInfo) blockRequest(name, action string) vmrunner.BlockRequest {
	return vmrunner.BlockRequest{Name: name, ID: v.ID, Action: action, Block: v.Block}
}

func (p *Provisioner) blockRequest(ctx context.Context, req vmrunner.BlockRequest) (vmrunner.BlockVolume, error) {
	runner, ok := p.vmRunner.(interface {
		BlockVolume(context.Context, vmrunner.BlockRequest) (vmrunner.BlockVolume, error)
	})
	if !ok {
		return vmrunner.BlockVolume{}, errors.New("runner does not support block volumes")
	}
	return runner.BlockVolume(ctx, req)
}

func (p *Provisioner) releaseBlock(ctx context.Context, name string, v VolumeInfo) error {
	if v.Block.Token == "" {
		return nil
	}
	_, err := p.blockRequest(ctx, v.blockRequest(name, "release"))
	if err != nil {
		return fmt.Errorf("release block volume %s/%s: %w", name, v.ID, err)
	}
	return nil
}

func writeBinding(dir string, b vmrunner.BlockVolume) error {
	return publishVolumeJSON(filepath.Dir(dir), filepath.Join(dir, "device.json"), ".binding-", b)
}

func publishVolumeJSON(root, dest, prefix string, value any) error {
	return publishVolumeFile(root, dest, prefix, func(f *os.File) error {
		return json.NewEncoder(f).Encode(value)
	})
}

// Keep interrupted writes outside the strictly inventoried volume tree.
// Publish only after the complete replacement is durable.
func publishVolumeFile(root, dest, prefix string, write func(*os.File) error) error {
	f, err := os.CreateTemp(filepath.Dir(root), prefix)
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := write(f); err != nil {
		return errors.Join(err, f.Close())
	}
	if err := errors.Join(f.Sync(), f.Close()); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), dest); err != nil {
		return err
	}
	return storage.SyncPath(filepath.Dir(dest))
}

func (p *Provisioner) streamBlock(ctx context.Context, name string, v VolumeInfo, w io.Writer) error {
	runner, ok := p.vmRunner.(interface {
		CopyBlock(context.Context, vmrunner.BlockRequest, io.Writer) error
	})
	if !ok {
		return errors.New("runner cannot copy block volumes")
	}
	return runner.CopyBlock(ctx, v.blockRequest(name, "copy"), w)
}

func (p *Provisioner) backupBlockSlot(ctx context.Context, name, dir string, v VolumeInfo) error {
	ctx, release, err := storage.AcquirePayload(ctx, p.cfg.DataDirAbs())
	if err != nil {
		return err
	}
	defer release()
	return p.copyBlockImage(ctx, name, v, filepath.Join(dir, "backup.img"))
}

// Replace the whole directory so a failed restore cannot leave a partially
// written device. In particular, never write a backup onto a raw device.
func (p *Provisioner) restoreBlock(ctx context.Context, name, dir string, v VolumeInfo) error {
	if !v.Backup {
		return errors.New("no volume backup available")
	}
	root := filepath.Dir(dir)
	op := blockOperation{
		Request:    vmrunner.BlockRequest{Name: name, ID: v.ID, Action: "restore", OperationID: uuid.NewString()},
		Releases:   map[string]vmrunner.BlockVolume{v.ID: v.Block},
		ImageSizes: map[string]int64{v.ID: v.SizeBytes},
	}
	if err := op.save(root); err != nil {
		return err
	}
	stage := op.stage(root)
	if err := os.Mkdir(stage, 0770); err != nil {
		return err
	}
	r := volumeRestore{root: dir, stage: stage}
	defer func() {
		if !r.published {
			_ = op.clear(root)
		}
	}()
	if err := initVolumeStage(stage, v.Attached, v.BackupPolicy); err != nil {
		return err
	}
	for _, file := range v.images() {
		if err := cloneVolumeImage(ctx, filepath.Join(dir, "backup.img"), filepath.Join(stage, file), v.SizeBytes); err != nil {
			return err
		}
	}
	if err := storage.SyncPath(stage); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := r.exchange(); err != nil {
		if r.published {
			return errors.Join(err, r.exchange())
		}
		return err
	}
	return p.finishRestore(context.WithoutCancel(ctx), root, op)
}

func (p *Provisioner) deleteBlock(ctx context.Context, root, name string, v VolumeInfo) error {
	op := blockOperation{Request: v.blockRequest(name, "delete")}
	op.Request.OperationID = uuid.NewString()
	if err := op.save(root); err != nil {
		return err
	}
	return p.finishDelete(ctx, root, op)
}

// MaterializeSnapshotVolumes runs only on a private writable root snapshot
// under the service snapshot barrier. No device references may leave the host.
func (p *Provisioner) MaterializeSnapshotVolumes(ctx context.Context, root, name string) error {
	dir := filepath.Join(root, "instances", name, "volumes")
	volumes, err := readVolumes(dir, true)
	if err != nil {
		return err
	}
	for _, v := range volumes {
		dest := filepath.Join(dir, v.ID)
		if v.BackupPolicy == "exclude" {
			if err := os.RemoveAll(dest); err != nil {
				return err
			}
			continue
		}
		if v.BackupPolicy != "" {
			if err := os.Remove(filepath.Join(dest, "backup-policy")); err != nil {
				return err
			}
		}
		if v.Block.Token == "" {
			continue
		}
		if err := p.copyBlockImage(ctx, name, v, filepath.Join(dest, "data.img")); err != nil {
			return fmt.Errorf("snapshot %s/%s: %w", name, v.ID, err)
		}
		// Older hosts may have left scratch files in the source subvolume.
		if err := os.Remove(filepath.Join(dest, ".backup-mirror")); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := os.Remove(filepath.Join(dest, "device.json")); err != nil {
			return err
		}
	}
	_, err = ReadVolumes(dir)
	return err
}
