package vmrunner

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"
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

func vgCapacity(ctx context.Context, vg string) (int64, int64, error) {
	group, err := blockCommand(ctx, "lvm", "vgs", "--noheadings", "--units", "b", "--nosuffix", "--separator", ":", "-o", "vg_extent_size,vg_free_count", vg)
	if err != nil {
		return 0, 0, err
	}
	a, b, _ := strings.Cut(group, ":")
	extent, e1 := strconv.ParseInt(strings.TrimSpace(a), 10, 64)
	free, e2 := strconv.ParseInt(strings.TrimSpace(b), 10, 64)
	if e1 != nil || e2 != nil || extent <= 0 || free < 0 {
		return 0, 0, errors.New("invalid VG capacity")
	}
	return extent, free, nil
}

// Do not let LVM silently round an image up: the journal, stream and LV must
// all agree about the exact number of bytes. For thin LVs check the pool's
// physical data and metadata space, not the VG space outside the pool.
func (c blockClaim) rootCapacity(ctx context.Context, need int64) error {
	vg, _, thin := strings.Cut(c.Target, "/")
	extent, free, err := vgCapacity(ctx, vg)
	if err != nil {
		return err
	}
	if need <= 0 || need%extent != 0 {
		return fmt.Errorf("root size not aligned to %d-byte extents", extent)
	}
	if !thin {
		if need/extent > free {
			return errors.New("insufficient free VG extents for root LV")
		}
		return nil
	}
	available, _, err := c.thinCapacity(ctx)
	if err != nil {
		return err
	}
	if need > available {
		return errors.New("invalid or insufficient thin pool data or metadata capacity")
	}
	return nil
}

func (c blockClaim) thinCapacity(ctx context.Context) (int64, int64, error) {
	report, err := blockCommand(ctx, "lvs", "--noheadings", "--units", "b", "--nosuffix", "--separator", ":", "-o", "lv_size,data_percent,lv_metadata_size,metadata_percent,chunk_size,lv_name,lv_attr", c.Target)
	if err != nil {
		return 0, 0, err
	}
	fields := strings.SplitN(report, ":", 6)
	if len(fields) != 6 {
		return 0, 0, errors.New("invalid thin capacity report")
	}
	if err := c.checkThinZeroing(fields[5], 't'); err != nil {
		return 0, 0, err
	}
	_, attr, _ := strings.Cut(fields[5], ":")
	if attr[1] != 'w' || attr[4] != 'a' || attr[8] != '-' {
		return 0, 0, errors.New("thin pool must be writable, active and healthy")
	}
	chunk, err := strconv.ParseInt(strings.TrimSpace(fields[4]), 10, 64)
	if err != nil || chunk < 64<<10 || chunk%(64<<10) != 0 || chunk > 1<<30 {
		return 0, 0, errors.New("invalid thin chunk size")
	}
	var chunks int64
	// Budget 64 bytes of metadata per mapped chunk and leave headroom for
	// percentage rounding. This is a preflight, not a reservation.
	for i, unit := range []int64{chunk, 64} {
		size, err := strconv.ParseInt(strings.TrimSpace(fields[2*i]), 10, 64)
		used, parseErr := strconv.ParseFloat(strings.TrimSpace(fields[2*i+1]), 64)
		if err != nil || parseErr != nil || size <= 0 || !(used >= 0 && used <= 100) {
			return 0, 0, errors.New("invalid thin pool data or metadata capacity")
		}
		available := int64(float64(size/unit) * max(0, 99.99-used) / 100)
		if i == 0 || available < chunks {
			chunks = available
		}
	}
	return chunks * chunk, chunk, nil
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
