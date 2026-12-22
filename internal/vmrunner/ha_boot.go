package vmrunner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"

	"golang.org/x/sys/unix"
	"srv/internal/storage"
)

const haStartEndpoint = "/vm/start-ha-v1"
const drbdMajor = 147

// DRBD volume numbers include detached disks. Firecracker drive indices do not.
func haBootDrives(req StartRequest, q HARequest) (ramDrives, error) {
	if q.Set.Source < 0 || q.Set.Source >= 2 || len(q.Disks) == 0 || len(q.Set.Sizes) != len(q.Disks) {
		return nil, errors.New("invalid HA disk placement")
	}
	minors := q.Set.Nodes[q.Set.Source].Minors
	if len(minors) != len(q.Disks) || q.Disks[0].ID != RootClaimID(req.InstanceID) {
		return nil, errors.New("HA root or minor assignment mismatch")
	}
	drives := make(ramDrives)
	seen := make(map[int]bool)
	for n, disk := range q.Disks {
		minor, size := minors[n], q.Set.Sizes[n]
		if minor < 0 || minor >= 1<<20 || seen[minor] || size <= 0 || size%512 != 0 {
			return nil, errors.New("invalid DRBD minor or size")
		}
		seen[minor] = true
		if n != 0 {
			if !disk.Attached {
				continue
			}
			if len(drives) > len(req.Volumes) || req.Volumes[len(drives)-1] != disk.ID {
				return nil, errors.New("HA data drive ID mismatch")
			}
		}
		drives[len(drives)] = &blockDrive{drbd: true, blockClaim: blockClaim{
			ID: disk.ID, Rdev: unix.Mkdev(drbdMajor, uint32(minor)), Block: BlockVolume{SizeBytes: size},
		}}
	}
	if len(drives) != len(req.Volumes)+1 {
		return nil, errors.New("unexpected HA data drives")
	}
	return drives, nil
}

func (s *Server) pinHABootLocked(ctx context.Context, req StartRequest) (ramDrives, error) {
	if _, err := os.Lstat(s.ramStateDir(req.Name)); !errors.Is(err, os.ErrNotExist) {
		return nil, errors.New("HA boot requires absent RAM state")
	}
	q, err := s.haOwned(ctx, req, false)
	if err != nil {
		return nil, err
	}
	drives, err := haBootDrives(req, q)
	if err != nil {
		return nil, err
	}
	for i := range len(drives) {
		if err := drives[i].pinDRBD(); err != nil {
			drives.close()
			return nil, fmt.Errorf("pin HA drive %s: %w", drives[i].ID, err)
		}
	}
	// Close the observation/open race: the pinned minors must still belong
	// to the same synchronized resource and original placement.
	current, err := s.haOwned(ctx, req, true)
	if err == nil && !reflect.DeepEqual(current, q) {
		err = errors.New("HA ownership changed while pinning drives")
	}
	if err != nil {
		drives.close()
		return nil, err
	}
	return drives, nil
}

func (c *blockDrive) pinDRBD() error {
	path := fmt.Sprintf("/dev/drbd%d", unix.Minor(c.Rdev))
	f, err := storage.OpenNoSymlinks(path, unix.O_RDWR|unix.O_EXCL|unix.O_NONBLOCK)
	if err != nil {
		return err
	}
	c.pin = f
	if err := haCheckDRBD(f, int(unix.Minor(c.Rdev)), c.Block.SizeBytes); err != nil {
		return err
	}
	c.seq, err = unix.IoctlGetUint64(int(f.Fd()), unix.BLKGETDISKSEQ)
	if err != nil || c.seq == 0 {
		return errors.New("cannot verify DRBD disk sequence")
	}
	return nil
}

func (c *blockDrive) inspectDRBD(fd int) error {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFBLK || unix.Major(st.Rdev) != drbdMajor || st.Rdev != c.Rdev {
		return errors.New("unexpected DRBD device")
	}
	size, err := unix.IoctlGetUint64(fd, unix.BLKGETSIZE64)
	if err != nil || size != uint64(c.Block.SizeBytes) {
		return errors.New("DRBD device size mismatch")
	}
	return nil
}
