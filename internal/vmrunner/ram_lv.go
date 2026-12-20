package vmrunner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
	"srv/internal/storage"
)

// The name lock and continuous O_EXCL pin exclude managed writers and
// filesystem mounts, not ordinary opens. Only the verified VMM may have
// such an open. Host administrators with raw disk access must not write
// devices or remap LVs behind the runner's back.
type ramDrives map[int]*blockDrive

func (drives ramDrives) close() {
	for _, d := range drives {
		if d.pin != nil {
			d.pin.Close()
		}
	}
}

func (drive *blockDrive) stampRAMLV(ctx context.Context, mounted string, pid int, preflight bool) (fileStamp, error) {
	if mounted == "" {
		return drive.ramStamp(), nil
	}
	// Save: the VMM itself holds the device open. Pin the jailed drive at
	// this index and match its disk sequence against the actual VMM fd.
	f, err := storage.OpenNoSymlinks(mounted, unix.O_RDONLY|unix.O_EXCL|unix.O_NONBLOCK)
	if err != nil {
		return fileStamp{}, err
	}
	drive.pin = f
	fd := int(f.Fd())
	if err := drive.inspect(ctx, fd, 0, false, true); err != nil {
		return fileStamp{}, err
	}
	drive.seq, err = unix.IoctlGetUint64(fd, unix.BLKGETDISKSEQ)
	if err != nil {
		return fileStamp{}, err
	}
	if err := drive.verifyAttached(ctx, pid); err != nil {
		return fileStamp{}, err
	}
	if err := checkBlockOpeners(map[uint64]bool{drive.Rdev: true}, fd, pid); err != nil {
		return fileStamp{}, err
	}
	if preflight {
		return fileStamp{}, nil // No content reads while the guest is running.
	}
	if err := f.Sync(); err != nil {
		return fileStamp{}, err
	}
	return drive.ramStamp(), nil
}

func (c blockClaim) ramStamp() fileStamp {
	b, _ := json.Marshal(c.Block)
	return fileStamp{Size: c.Block.SizeBytes, LVIdentity: c.Identity, Binding: receiptKey(string(b))}
}

const (
	ramSealing = "sealing"
	ramSealed  = "sealed"
	ramOpening = "opening"
)

// Check both LVM's persistent permission and the active kernel device. The
// name lock excludes srv writers across the LV reload and subsequent reopen.
func (c *blockDrive) ramReadOnly(ctx context.Context) (bool, error) {
	if c.Block.Device != "" || c.Block.Storage == "" {
		return false, errors.New("RAM protection requires a managed LV")
	}
	f := c.pin
	if f == nil {
		var err error
		f, err = c.open(ctx, false)
		if err != nil {
			return false, err
		}
		defer f.Close()
	}
	ro, err := unix.IoctlGetInt(int(f.Fd()), unix.BLKROGET)
	if err != nil {
		return false, err
	}
	attr, err := blockCommand(ctx, "lvs", "--noheadings", "-o", "lv_attr", c.lv())
	if err != nil {
		return false, err
	}
	if len(attr) < 2 || (attr[1] != 'r' && attr[1] != 'w') || (attr[1] == 'r') != (ro != 0) {
		return false, fmt.Errorf("inconsistent LV permissions for %s", c.ID)
	}
	return ro != 0, nil
}

func (c *blockDrive) changeRAMProtection(ctx context.Context, protect, resume bool) error {
	perm := "rw"
	if protect {
		perm = "r"
	}
	if _, err := blockCommand(ctx, "lvchange", "-y", "-p", perm, c.lv()); err != nil {
		return err
	}
	if resume {
		if err := c.pinIdle(ctx); err != nil {
			return err
		}
	}
	ro, err := c.ramReadOnly(ctx)
	if err != nil {
		return err
	}
	if ro != protect {
		return fmt.Errorf("LV permission change failed for %s", c.ID)
	}
	return nil
}

// A surviving lvchange must finish before a restarted runner checks the
// permissions. The manifest is replaced atomically, so lock its directory.
func (s *Server) transitionRAMDrives(ctx context.Context, state *ramState, drives ramDrives, phase string) error {
	dir, err := storage.OpenNoSymlinks(s.ramStateDir(state.Attempt.Name), unix.O_RDONLY|unix.O_DIRECTORY)
	if err != nil {
		return err
	}
	defer dir.Close()
	if err := flockContext(ctx, dir, unix.LOCK_EX); err != nil {
		return err
	}
	ctx = storage.WithInheritedLock(ctx, dir)
	protect := phase == ramSealed
	for _, d := range drives {
		// Resume already verified every disk. Seal and discard can retry
		// after a crash with only some permissions changed.
		if state.pins == nil {
			ro, err := d.ramReadOnly(ctx)
			if err != nil {
				return err
			}
			if ro == protect {
				continue
			}
		}
		if err := d.changeRAMProtection(ctx, protect, state.pins != nil); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) ramPhase(state *ramState, phase string) error {
	state.LVPhase = phase
	return atomicColdJSON(filepath.Join(s.ramStateDir(state.Attempt.Name), "state.json"), state, 0600)
}

func (s *Server) savedDrives(r *startReceipt, state *ramState) (ramDrives, error) {
	if r == nil || !r.SaveState || state.Attempt != r.StartResultRequest || len(state.Volumes) != len(r.Volumes) {
		return nil, errors.New("RAM protection does not match saved attempt")
	}
	drives, err := s.blockDrives(StartRequest{Name: r.Name, InstanceID: r.InstanceID, RootFS: r.RootFS, Volumes: r.Volumes})
	if err != nil {
		return nil, err
	}
	if len(drives) == 0 || !state.matchesBlocks(r.Volumes, drives) {
		return nil, errors.New("suspended LV binding changed")
	}
	return drives, nil
}

// Called only after verified VMM exit. A crash leaves the receipt active;
// reconciliation repeats any unfinished changes before closing it.
func (s *Server) sealRAMDrives(r *startReceipt) error {
	if !r.SaveState {
		return nil
	}
	state, err := s.readRAMState(r.Name)
	if err != nil || state == nil || state.LVPhase == "" {
		return err
	}
	drives, err := s.savedDrives(r, state)
	if err != nil {
		return err
	}
	if state.LVPhase != ramSealing && state.LVPhase != ramSealed {
		return errors.New("unexpected RAM protection phase")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := s.transitionRAMDrives(ctx, state, drives, ramSealed); err != nil {
		return err
	}
	return s.ramPhase(state, ramSealed)
}

// Never replay RAM after an interrupted unlock. Explicit discard completes
// the writable transition without letting the abandoned guest run.
func (s *Server) unlockRAMDrives(ctx context.Context, state *ramState) error {
	if len(state.pins) == 0 && state.LVPhase == "" {
		return nil
	}
	if state.LVPhase != ramSealed || len(state.pins) == 0 {
		return errors.New("incomplete RAM protection; use start --discard-state")
	}
	for _, d := range state.pins {
		ro, err := d.ramReadOnly(ctx)
		if err != nil {
			return err
		}
		if !ro {
			return fmt.Errorf("suspended LV %s lost write protection; use start --discard-state", d.ID)
		}
	}
	if err := s.ramPhase(state, ramOpening); err != nil {
		return err
	}
	return s.transitionRAMDrives(ctx, state, state.pins, ramOpening)
}

func (s *Server) discardRAMProtection(state *ramState) error {
	r, err := s.readReceipt(state.Attempt)
	if err != nil {
		return err
	}
	drives, err := s.savedDrives(r, state)
	if err != nil {
		return err
	}
	if state.LVPhase == ramSealing && r.State != "closed" {
		// Cache fallback while the paused VMM still owns its writable disks.
		if r.RAMCache && s.validateRuntime(*r) == nil {
			return nil
		}
		return errors.New("finish stopping the VM before discarding RAM")
	}
	if state.LVPhase != ramSealed && state.LVPhase != ramOpening {
		return errors.New("unexpected RAM protection phase")
	}
	if err := s.ramPhase(state, ramOpening); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	return s.transitionRAMDrives(ctx, state, drives, ramOpening)
}

// The jail must use the exact claims recorded at suspend.
func (state ramState) matchesBlocks(ids []string, blocks map[int]*blockDrive) bool {
	for i := 0; i <= len(ids); i++ {
		stamp := state.Disk
		if i > 0 {
			stamp = state.Volumes[ids[i-1]]
		}
		b := blocks[i]
		if b == nil {
			if stamp.LVIdentity != "" {
				return false
			}
		} else if stamp != b.ramStamp() {
			return false
		}
	}
	return true
}
