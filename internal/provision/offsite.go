package provision

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"srv/internal/model"
	"srv/internal/offsite"
	"srv/internal/transfer"
	"srv/internal/vmrunner"
)

var ErrThawUnconfirmed = errors.New("guest filesystem thaw not confirmed; check the guest before retrying")

// The guest has its own thaw watchdog. Require a positive acknowledgement:
// a lost connection or early watchdog expiry invalidates the entire capture.
func freezeGuest(ctx context.Context, name string, argv []string) (func() error, error) {
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Env = append(os.Environ(), "SRV_BACKUP_VM="+name)
	in, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		in.Close()
		return nil, err
	}
	cmd.Cancel = func() error {
		in.Close()
		out.Close()
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	if err := cmd.Start(); err != nil {
		cancel()
		return nil, err
	}
	expect := func(line string) error {
		b := make([]byte, len(line))
		if _, err := io.ReadFull(out, b); err != nil || string(b) != line {
			return errors.New("guest did not acknowledge filesystem freeze or thaw")
		}
		return nil
	}
	if err := expect("FROZEN\n"); err != nil {
		in.Close()
		cancel()
		cmd.Wait()
		// The guest may already have frozen a subset of its mounts.
		return nil, errors.Join(ErrThawUnconfirmed, err)
	}
	return sync.OnceValue(func() error {
		defer cancel()
		_, writeErr := io.WriteString(in, "THAW\n")
		in.Close()
		err := expect("THAWED\n")
		out.Close()
		if err != nil {
			err = errors.Join(ErrThawUnconfirmed, err)
		}
		return errors.Join(writeErr, err, cmd.Wait())
	}), nil
}

// CaptureOffsite runs under the caller's instance lock. Each save must consume
// its stream synchronously. Without freeze, live captures are per disk only.
func (p *Provisioner) CaptureOffsite(ctx context.Context, name string, freeze []string, save offsite.SaveDisk) (_ json.RawMessage, retErr error) {
	vm, err := p.requireBackupVM(ctx, name)
	if err != nil {
		return nil, err
	}
	if err := p.liveMigrationFence(ctx, vm); err != nil {
		return nil, err
	}
	if err := p.checkDiskBudget(0); err != nil {
		return nil, err
	}
	inst, err := p.requireExistingInstance(ctx, name)
	if err != nil {
		return nil, err
	}
	if len(freeze) > 0 && (inst.State != model.StateReady || inst.FirecrackerPID <= 1) {
		return nil, errors.New("--freeze requires a running VM")
	}
	root, err := p.volumesDir(name)
	if err != nil {
		return nil, err
	}
	dir := filepath.Dir(root)
	if _, err := p.backupLayout(ctx, &inst); err != nil {
		return nil, err
	}
	volumes, err := p.backupSources(ctx, name, root)
	if err != nil {
		return nil, err
	}
	m := portableManifestFromInstance(time.Now().UTC(), inst)
	// Retention groups generations by VM incarnation, even after name reuse.
	m.Instance.ID = inst.ID
	requests := snapshotRequests(inst, volumes)
	for _, v := range volumes {
		// Rollback slots, policy and device claims are local to this host.
		m.Version = max(m.Version, 6)
		m.Volumes = append(m.Volumes, VolumeInfo{ID: v.ID, Attached: v.Attached, SizeBytes: v.SizeBytes})
	}
	if err := m.validate(); err != nil {
		return nil, err
	}
	metadata, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	if len(metadata) > portableManifestMaxSize {
		return nil, errors.New("offsite manifest exceeds size limit")
	}

	// Pin all image disks before the first potentially slow upload. Block
	// snapshots are owned and released by the runner during their streams.
	stage, err := os.MkdirTemp(dir, ".offsite-")
	if err != nil {
		return nil, err
	}
	defer func() {
		if err := os.RemoveAll(stage); err != nil {
			retErr = errors.Join(retErr, err)
		}
	}()
	clone := func(id, path string, size int64) error {
		dest := filepath.Join(stage, id)
		if err := reflinkCloneFile(ctx, path, dest); err != nil {
			return err
		}
		return checkImageSize(dest, size)
	}
	var thaw func() error
	if len(freeze) > 0 {
		thaw, err = freezeGuest(ctx, name, freeze)
		if err != nil {
			return nil, err
		}
		defer func() {
			if err := thaw(); err != nil && !errors.Is(retErr, err) {
				retErr = errors.Join(retErr, err)
			}
		}()
	}
	if !m.ManagedRoot {
		if err := clone("rootfs", inst.RootFSPath, inst.RootFSSizeBytes); err != nil {
			return nil, err
		}
	}
	for _, v := range volumes {
		if v.Block.Token == "" {
			if err := clone("volume-"+v.ID, filepath.Join(root, v.ID, "data.img"), v.SizeBytes); err != nil {
				return nil, err
			}
		}
	}
	if thaw != nil || len(requests) > 0 {
		if len(requests) == 0 {
			err = thaw()
		} else {
			if thaw == nil {
				thaw = func() error { return nil }
			}
			runner, ok := p.vmRunner.(interface {
				SnapshotBlocks(context.Context, string, []vmrunner.BlockRequest, func() error, func(string, int64, io.Reader) error) error
			})
			if !ok {
				return nil, errors.New("runner lacks grouped LVM snapshots")
			}
			group, cancel := context.WithCancel(ctx)
			defer cancel()
			err = runner.SnapshotBlocks(group, name, requests, thaw, func(id string, size int64, r io.Reader) error {
				key := "volume-" + id
				if id == vmrunner.RootClaimID(inst.ID) {
					key = "rootfs"
				}
				return save(key, size, true, func(work context.Context, w io.Writer) error {
					stop := context.AfterFunc(work, cancel)
					defer stop()
					_, err := io.CopyN(w, r, size)
					return err
				})
			})
		}
		if err != nil {
			return nil, err
		}
	}
	saveImage := func(id string, size int64) error {
		return save(id, size, false, func(work context.Context, w io.Writer) error {
			f, err := os.Open(filepath.Join(stage, id))
			if err != nil {
				return err
			}
			defer f.Close()
			_, err = io.CopyN(w, transfer.Reader(work, f, transfer.Read, ""), size)
			return err
		})
	}
	if !m.ManagedRoot {
		if err := saveImage("rootfs", inst.RootFSSizeBytes); err != nil {
			return nil, err
		}
	}
	for _, v := range volumes {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		id := "volume-" + v.ID
		if v.Block.Token == "" {
			err = saveImage(id, v.SizeBytes)
		} else if !snapshotLV(v) {
			err = save(id, v.SizeBytes, true, func(ctx context.Context, w io.Writer) error {
				return p.captureBlock(ctx, name, v, w)
			})
		}
		if err != nil {
			return nil, fmt.Errorf("capture %s: %w", id, err)
		}
	}
	return metadata, ctx.Err()
}

// ValidateOffsite checks the same metadata as restore before retention can
// retire an older generation. It does not require a destination VM.
func ValidateOffsite(metadata json.RawMessage) error {
	_, err := parseOffsiteManifest(metadata)
	return err
}

func parseOffsiteManifest(metadata json.RawMessage) (portableManifest, error) {
	var m portableManifest
	if len(metadata) > portableManifestMaxSize {
		return m, errors.New("invalid offsite manifest size")
	}
	if err := json.Unmarshal(metadata, &m); err != nil {
		return m, err
	}
	if err := m.validate(); err != nil {
		return m, err
	}
	if m.Instance.Kind == model.KindOrb || m.NativeDisk != nil || m.MigrationToken != "" || m.Files.SerialLog != "" || m.Files.FirecrackerLog != "" {
		return m, errors.New("expected an offsite VM disk backup")
	}
	for _, v := range m.Volumes {
		if v.Backup || v.BackupPolicy != "" {
			return m, errors.New("unexpected local volume metadata in offsite backup")
		}
	}
	return m, nil
}

// RestoreOffsite reuses the portable importer's admission, reservation and
// rollback. The caller holds the destination instance lock throughout.
func (p *Provisioner) RestoreOffsite(ctx context.Context, actor model.Actor, name, pool string, metadata json.RawMessage, load func(id string, size int64, w io.Writer) error) (model.Instance, error) {
	if !validName.MatchString(name) {
		return model.Instance{}, errors.New("invalid offsite destination name")
	}
	m, err := parseOffsiteManifest(metadata)
	if err != nil {
		return model.Instance{}, err
	}
	if m.Instance.Name != name {
		m.Instance.Name = name
		m.Instance.TailscaleName, m.Instance.TailscaleIP = "", ""
		// The disk still holds tailscaled's state. A renamed clone must
		// bootstrap without starting it, even with empty host metadata.
		if m.Instance.GuestNetwork == model.GuestNetworkTailnet {
			m.Instance.GuestNetwork = model.GuestNetworkHost
			m.Version = max(m.Version, 5)
		}
	}
	opts := ImportOptions{RestoreVM: name, FixedMemory: true, Storage: pool}
	inst, _, err := p.importManifest(ctx, actor, m, opts, func(ctx context.Context, stage stageImportFile) error {
		for hdr, v := range m.diskHeaders {
			if err := ctx.Err(); err != nil {
				return err
			}
			id := "rootfs"
			if v.ID != "" {
				id = "volume-" + v.ID
			}
			if err := stage(hdr.Name, func(tmp *os.File) error {
				return writeBlockImage(ctx, tmp, id, hdr.Size, func(w io.Writer) error { return load(id, hdr.Size, w) })
			}); err != nil {
				return fmt.Errorf("load %s: %w", id, err)
			}
		}
		return ctx.Err()
	})
	return inst, err
}
