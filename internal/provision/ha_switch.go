package provision

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"srv/internal/model"
	"srv/internal/storage"
	"srv/internal/store"
	"srv/internal/vmrunner"
)

var verifyHASwitchStore = verifyHABackupPolicy

func (p *Provisioner) CheckHASwitch(ctx context.Context, data []byte, disks []vmrunner.HADisk) error {
	var c haTarget
	if err := p.checkHASwitch(ctx, data, disks, &c, nil); err != nil {
		return err
	}
	// Verify the remote archive before admission. Never hold admissionMu
	// across remote I/O or depend on the archive after the owner releases.
	return verifyHASwitchStore(ctx, c.Name, c.Boot.BackupPolicy)
}

// CheckHATakeover checks the local policy binding even when the archive is
// unreachable. Only an interrupted promotion may reuse a published tree.
func (p *Provisioner) CheckHATakeover(ctx context.Context, op store.HAOperation, data []byte, disks []vmrunner.HADisk) error {
	if op.Phase == "completed" && op.Step == "standby" || op.Action == "takeover" && op.Phase == "awaiting_proof" {
		return p.checkHASwitch(ctx, data, disks, &haTarget{}, nil)
	}
	if op.Action != "takeover" || op.Phase != "recovery_required" || op.Step != "promoting" {
		return errors.New("no interrupted HA takeover")
	}
	return p.checkHAMaterialization(ctx, op, data, disks, &haTarget{})
}

// PrepareHASwitch serializes the final capacity check and the caller's
// durable prepared receipt with other admissions on this host.
func (p *Provisioner) PrepareHASwitch(ctx context.Context, data []byte, disks []vmrunner.HADisk, commit func() error) error {
	p.admissionMu.Lock()
	defer p.admissionMu.Unlock()
	if err := p.checkHASwitch(ctx, data, disks, &haTarget{}, nil); err != nil {
		return err
	}
	return commit()
}

func (p *Provisioner) checkHASwitch(ctx context.Context, data []byte, disks []vmrunner.HADisk, c *haTarget, op *store.HAOperation) error {
	if err := p.checkHATarget(ctx, data, false, c); err != nil {
		return err
	}
	if len(disks) == 0 || disks[0].ID != vmrunner.RootClaimID(c.ID) || !disks[0].Attached || disks[0].Block.SizeBytes != c.RootBytes {
		return errors.New("invalid HA switch root")
	}
	attached := 0
	for i, d := range disks {
		if c.local == nil && d.Block != (vmrunner.BlockVolume{SizeBytes: d.Block.SizeBytes}) {
			return errors.New("unexpected host-local HA disk binding")
		}
		if i == 0 {
			continue
		}
		if d.Attached {
			attached++
		}
		if !volumeID.MatchString(d.ID) || i > 1 && disks[i-1].ID >= d.ID || d.Block.SizeBytes <= 0 || d.Block.SizeBytes%512 != 0 || attached > maxAttachedVolumes {
			return fmt.Errorf("invalid HA switch volume at index %d", i)
		}
	}
	if err := p.checkDiskBudget(0); err != nil {
		return err
	}
	if c.local != nil {
		// The original source may have managed LVs. Never replace its local
		// storage with the peer's image layout on the way back.
		return nil
	}
	if err := storage.RequireBtrfs(p.cfg.InstancesDir()); err != nil {
		return err
	}
	dir, err := p.instanceDir(c.Name)
	if err != nil {
		return err
	}
	if op != nil && op.Action == "takeover" {
		_, err := publishedHATakeover(ctx, dir, *op)
		return err
	}
	return absentPath(dir)
}

func (p *Provisioner) requireHASwitch(ctx context.Context, op store.HAOperation, step, host string) error {
	if op.Action != "switch" || op.Step != step || op.Phase != "running" {
		return errors.New("no matching active HA switch")
	}
	return p.requireHAReceipt(ctx, op, host)
}

func (p *Provisioner) requireHAReceipt(ctx context.Context, op store.HAOperation, host string) error {
	current, err := p.store.HAForName(ctx, op.Name)
	if err != nil {
		return err
	}
	if current != op || host != p.cfg.Hostname || p.cfg.HA == nil || op.Topology != p.cfg.HA.Digest() {
		return errors.New("no matching active HA operation")
	}
	return nil
}

// Switch receipts already name the new owner as Source and the releasing
// host as Target. Only that host can stop the previous owner's runtime.
func (p *Provisioner) StopHASwitch(ctx context.Context, op store.HAOperation) (model.Instance, error) {
	if err := p.requireHASwitch(ctx, op, "releasing", op.Target); err != nil {
		return model.Instance{}, err
	}
	inst, err := p.store.GetInstance(ctx, op.Name)
	if err != nil {
		return inst, err
	}
	if inst.ID != op.InstanceID || inst.State != model.StateReady || inst.FirecrackerPID <= 1 {
		return inst, errors.New("HA switch source is not the running owner")
	}
	return p.stopInstance(ctx, inst, StopOptions{})
}

// Only the acquiring call may start the guest before the switch completes.
func (p *Provisioner) StartHASwitch(ctx context.Context, op store.HAOperation) error {
	_, err := p.StartWithOptions(ctx, op.Name, StartOptions{switchReceipt: &op})
	return err
}

func (p *Provisioner) checkHAMaterialization(ctx context.Context, op store.HAOperation, data []byte, disks []vmrunner.HADisk, c *haTarget) error {
	if err := p.requireHAReceipt(ctx, op, op.Source); err != nil {
		return err
	}
	var envelope haEnvelope
	if json.Unmarshal([]byte(op.Payload), &envelope) != nil || !bytes.Equal(envelope.Config, data) || !slices.Equal(envelope.Request.Disks, disks) {
		return errors.New("HA switch payload changed")
	}
	if err := p.checkHASwitch(ctx, data, disks, c, &op); err != nil {
		return err
	}
	if c.ID != op.InstanceID || c.Name != op.Name {
		return errors.New("HA switch identity mismatch")
	}
	return nil
}

// MaterializeHA runs under the caller's instance lock. The persistent HA
// fence stays in place through filesystem publication and the SQLite commit.
func (p *Provisioner) MaterializeHA(ctx context.Context, op store.HAOperation, data []byte, disks []vmrunner.HADisk) error {
	p.admissionMu.Lock()
	defer p.admissionMu.Unlock()
	if !op.CanMaterializeHA() {
		return errors.New("HA operation does not permit materialization")
	}
	var c haTarget
	if err := p.checkHAMaterialization(ctx, op, data, disks, &c); err != nil {
		return err
	}
	if c.local != nil {
		return nil
	}
	dir, err := p.instanceDir(c.Name)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	inst := model.Instance{
		ID: c.ID, Name: c.Name, Kind: model.KindVM, Image: c.Image, State: model.StateStopped,
		CreatedAt: now, UpdatedAt: now, CreatedByUser: c.Owner, CreatedByNode: op.Target, BackupSeriesID: c.BackupSeries,
		VCPUCount: c.VCPUs, MemoryMiB: c.MemoryMiB, MemoryMode: model.MemoryModeFixed,
		KernelPath: c.image.Kernel, InitrdPath: c.image.Initrd,
		RootFSPath: filepath.Join(dir, "disk", "rootfs.img"), RootFSSizeBytes: c.RootBytes,
		SocketPath: filepath.Join(dir, "firecracker.sock"), LogPath: filepath.Join(dir, "firecracker.log"), SerialLogPath: filepath.Join(dir, "serial.log"),
		GuestNetwork: c.GuestNetwork, TapDevice: tapName(c.Name), GuestMAC: c.MAC,
		NetworkCIDR: c.CIDR, HostAddr: c.Host, GuestAddr: c.Guest, GatewayAddr: c.Gateway,
		TailnetNodeID: c.TailnetNode, TailscaleName: c.TailscaleName, TailscaleIP: c.TailscaleIP,
	}
	if op.Action == "takeover" {
		err = publishHATakeover(ctx, dir, op, disks)
	} else if err = os.Mkdir(dir, 0770); err == nil {
		err = createHAReturnImages(ctx, dir, disks)
	}
	if err != nil {
		return err
	}
	return p.store.MaterializeHA(ctx, op, inst, c.Policy)
}

// These are empty destinations for disable, never boot media while HA is
// active. The caller exclusively created dir.
func createHAReturnImages(ctx context.Context, dir string, disks []vmrunner.HADisk) error {
	volumes := filepath.Join(dir, "volumes")
	if err := os.Mkdir(volumes, 0770); err != nil {
		return err
	}
	if err := os.Chmod(volumes, 0770); err != nil {
		return err
	}
	for i, d := range disks {
		if err := ctx.Err(); err != nil {
			return err
		}
		parent, image := filepath.Join(dir, "disk"), "rootfs.img"
		if i == 0 {
			if err := storage.CreateSubvolume(ctx, parent); err != nil {
				return err
			}
		} else {
			parent, image = filepath.Join(volumes, d.ID), "data.img"
			if err := os.Mkdir(parent, 0770); err != nil {
				return err
			}
			if d.Attached {
				f, err := os.OpenFile(filepath.Join(parent, "attached"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
				if err != nil {
					return err
				}
				if err := errors.Join(f.Sync(), f.Close()); err != nil {
					return err
				}
			}
		}
		if err := os.Chmod(parent, 0770); err != nil {
			return err
		}
		f, err := os.OpenFile(filepath.Join(parent, image), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0660)
		if err != nil {
			return err
		}
		if err := errors.Join(f.Truncate(d.Block.SizeBytes), f.Chmod(0660), f.Sync(), f.Close(), storage.SyncPath(parent)); err != nil {
			return err
		}
	}
	if err := os.Chmod(dir, 0770); err != nil {
		return err
	}
	return errors.Join(storage.SyncPath(volumes), storage.SyncPath(dir), storage.SyncPath(filepath.Dir(dir)))
}
