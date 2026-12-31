package vmrunner

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"

	"srv/internal/model"
)

// RootClaimID keeps drive zero separate from even a data volume named rootfs.
func RootClaimID(instanceID string) string { return "@rootfs:" + instanceID }

// Older instance IDs aren't necessarily UUIDs. They are opaque registry keys,
// never path components or LVM command arguments.
var rootInstance = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.:-]*$`)

func rootID(id string) bool {
	instance, ok := strings.CutPrefix(id, RootClaimID(""))
	return ok && rootInstance.MatchString(instance)
}

func (b BlockVolume) validRoot() bool {
	return b.Device == "" && b.FS == "ext4" && b.SizeBytes > 0 && b.SizeBytes%512 == 0 && b.Token != "" &&
		(model.RootFSBinding{Pool: b.Storage, Token: b.Token}).Valid()
}

func (q BlockRequest) validBlockRequest() bool {
	if !validName.MatchString(q.Name) {
		return false
	}
	if q.Action == "root-capacity" {
		return q.ID == "" && q.Source == nil && q.Device == "" && q.Block == (BlockVolume{}) && validName.MatchString(q.Storage) && q.Storage != "btrfs" && q.SizeBytes > 0
	}
	if dataVolumeID.MatchString(q.ID) {
		return q.Source == nil && q.Action != "check" && q.Action != "copy-root" &&
			(q.Action != "verify-root" || q.Block.Device == "" && q.Block.Storage != "")
	}
	if !rootID(q.ID) || q.Device != "" || q.FS != "" && q.FS != "ext4" || (q.Source != nil) != (q.Action == "copy-root") {
		return false
	}
	if q.Action == "create" || q.Action == "cancel" {
		return q.Image && q.Storage != "btrfs" && validName.MatchString(q.Storage) && q.SizeBytes > 0 && q.SizeBytes%512 == 0 &&
			canonicalColdUUID(q.OperationID) && q.Block == (BlockVolume{})
	}
	if !q.Block.validRoot() {
		return false
	}
	switch q.Action {
	case "target", "copy-root":
		return q.Storage == q.Block.Storage && q.SizeBytes == q.Block.SizeBytes && canonicalColdUUID(q.OperationID) &&
			(q.Source == nil || q.Source.validRoot() && q.Source.SizeBytes == q.SizeBytes && q.Source.Token != q.Block.Token)
	case "check", "release", "copy", "grow", "verify-root", "snapshot":
		return q.Storage == "" || q.Storage == q.Block.Storage
	}
	return false
}

// Do not let LVM silently round an image up: the journal, stream and LV must
// all agree about the exact number of bytes. For thin LVs check the pool's
// physical data and metadata space, not the VG space outside the pool.
func (c blockClaim) rootCapacity(ctx context.Context, dir string, need int64) error {
	vg, _, _ := strings.Cut(c.Target, "/")
	g, err := readVG(ctx, vg)
	if err != nil {
		return err
	}
	if need <= 0 || need%g.Extent != 0 {
		return fmt.Errorf("root size not aligned to %d-byte extents", g.Extent)
	}
	return admitAllocation(ctx, dir, c.Target, false, &c, need)
}

func (c blockClaim) pinRoot(ctx context.Context) (*os.File, error) {
	exclusive, err := openGrowLV(&c, ctx, true)
	if err != nil {
		return nil, err
	}
	// e2fsprogs takes its own exclusive open. Keep an ordinary pin on the
	// verified device across that handoff and in the waiting shell. Never
	// resolve the /dev name again or let a guest select a host journal.
	pin, err := os.OpenFile(fmt.Sprintf("/proc/self/fd/%d", exclusive.Fd()), os.O_RDWR, 0)
	closeErr := exclusive.Close()
	if err != nil {
		return nil, err
	}
	if closeErr != nil {
		pin.Close()
		return nil, closeErr
	}
	return pin, nil
}

func rootFilesystem(ctx context.Context, pin *os.File, grow bool) error {
	var sb [232]byte
	if _, err := pin.ReadAt(sb[:], 1024); err != nil {
		return err
	}
	if binary.LittleEndian.Uint16(sb[56:]) != 0xef53 || [16]byte(sb[208:224]) != [16]byte{} || binary.LittleEndian.Uint32(sb[228:]) != 0 {
		return errors.New("expected an ext4 filesystem without an external journal")
	}
	if _, err := blockCommandFD(ctx, pin, "e2fsck", "-f", "-p"); err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode()&^3 != 0 {
			return err
		}
	}
	if grow {
		if _, err := blockCommandFD(ctx, pin, "resize2fs"); err != nil {
			return err
		}
	}
	return pin.Sync()
}
