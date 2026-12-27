package provision

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"
	"srv/internal/config"
	"srv/internal/diskhash"
	"srv/internal/store"
	"srv/internal/transfer"
	"srv/internal/vmrunner"
)

func TestHABackupPurgeVerification(t *testing.T) {
	ctx := t.Context()
	p, dir := volumeBackupFixture(t)
	p.cfg.Hostname, p.cfg.HA = "a", &config.HA{}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	const block = diskhash.BlockSize
	const size = 4*block + 512
	const rel = "volumes/db/data.img"
	writeVolumeFixture(t, dir, rel, "D")
	must(writeVolumePolicy(filepath.Join(dir, "volumes/db"), "offline"))
	data, err := os.OpenFile(filepath.Join(dir, rel), os.O_RDWR, 0)
	must(err)
	for _, off := range []int64{2 * block, 4*block + 511} {
		_, err = data.WriteAt([]byte{1}, off)
		must(err)
	}
	must(data.Close())
	inst, err := p.store.GetInstance(ctx, "demo")
	must(err)
	disks := []vmrunner.HADisk{{ID: vmrunner.RootClaimID(inst.ID), Block: vmrunner.BlockVolume{SizeBytes: 512}}, {ID: "db", Block: vmrunner.BlockVolume{SizeBytes: size}}}
	other, err := p.CreateBackup(ctx, inst.Name)
	must(err)
	owner := bindPolicyHA(t, p, inst, `{}`, false)
	disable, _, err := p.store.BeginHAFollowup(ctx, owner.ResourceID, owner.Generation, uuid.NewString(), "admin", "disable")
	must(err)
	retired := advancePolicyHA(t, p, disable, `{}`, "returning", "restored", "demoted", "down", "retired")
	purge, _, err := p.store.BeginHAFollowup(ctx, retired.ResourceID, retired.Generation, uuid.NewString(), "admin", "purge")
	must(err)
	b, err := p.CreateHABackup(ctx, purge)
	must(err)
	if p.VerifyHABackup(ctx, purge, b.ID, disks) == nil {
		t.Fatal("accepted backup before recording its ID")
	}
	payload, err := json.Marshal(map[string]string{"backup": b.ID})
	must(err)
	purge, err = p.store.AdvanceHA(ctx, purge, purge.Step, "pending", string(payload))
	must(err)
	if p.VerifyHABackup(ctx, purge, other.ID, disks) == nil {
		t.Fatal("accepted a different backup of the same disks")
	}
	for _, bad := range []vmrunner.HADisk{{ID: "db", Block: vmrunner.BlockVolume{SizeBytes: 512}}, {ID: "other", Block: disks[1].Block}} {
		if p.VerifyHABackup(ctx, purge, b.ID, []vmrunner.HADisk{disks[0], bad}) == nil {
			t.Fatal("wrong disk accepted", bad)
		}
	}
	if p.VerifyHABackup(ctx, purge, b.ID, append(disks, vmrunner.HADisk{ID: "missing"})) == nil {
		t.Fatal("incomplete backup accepted")
	}

	// The test clone writes dense files. Punch two zero blocks in the backup itself.
	base, err := p.backupDir(inst.Name, b.ID)
	must(err)
	f, err := os.OpenFile(filepath.Join(base, rel), os.O_RDWR, 0)
	must(err)
	defer f.Close()
	for _, off := range []int64{block, 3 * block} {
		err := unix.Fallocate(int(f.Fd()), unix.FALLOC_FL_PUNCH_HOLE|unix.FALLOC_FL_KEEP_SIZE, off, block)
		if errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EINVAL) {
			t.Log("hole punching unavailable; checking full readback on dense image")
			break
		}
		must(err)
		next, err := f.Seek(off, unix.SEEK_DATA)
		if errors.Is(err, unix.EINVAL) || errors.Is(err, unix.EOPNOTSUPP) || err == nil && next == off {
			t.Log("filesystem does not expose holes; checking full readback")
			break
		}
		must(err)
		if next != off+block {
			t.Fatalf("expected a full block hole at %d, next data at %d", off, next)
		}
	}
	read := 0
	meter := transfer.WithGrant(ctx, func(_ context.Context, r transfer.Request) error {
		if r.Priority != transfer.Backup || r.Direction != transfer.Read {
			t.Fatalf("unexpected HA verification I/O: %+v", r)
		}
		read += r.Bytes
		return nil
	}, "")
	must(p.VerifyHABackup(meter, purge, b.ID, disks))
	if read != size+512 {
		t.Fatalf("HA verification read %d of %d logical bytes", read, size+512)
	}
	completed := advancePolicyHA(t, p, purge, purge.Payload, "purged")
	if p.VerifyHABackup(ctx, purge, b.ID, disks) == nil || p.VerifyHABackup(ctx, completed, b.ID, disks) == nil {
		t.Fatal("accepted stale or completed purge")
	}
}

func TestHABackupReservation(t *testing.T) {
	ctx := t.Context()
	p, _ := volumeBackupFixture(t)
	p.cfg.Hostname = "a"
	inst, err := p.store.GetInstance(ctx, "demo")
	if err != nil {
		t.Fatal(err)
	}
	b, err := p.CreateBackup(ctx, inst.Name)
	if err != nil {
		t.Fatal(err)
	}
	q := store.HAEnableRequest{ID: uuid.NewString(), Name: inst.Name, InstanceID: inst.ID, Source: "a", Target: "b", Actor: "ops", Topology: "pair"}
	op, fresh, err := p.store.BeginHAEnable(ctx, q)
	if err != nil || !fresh {
		t.Fatal(op, err)
	}
	if _, err := p.CreateBackup(ctx, inst.Name); err == nil {
		t.Fatal("ordinary backup admitted under HA reservation")
	}
	if _, err := p.CreateHABackup(ctx, op); err == nil || p.VerifyBackup(ctx, inst.Name, b.ID) == nil {
		t.Fatal("enable bypassed the backup fence")
	}
	if _, err := p.store.AdvanceHA(ctx, op, op.Step, "failed", op.Payload); err == nil {
		t.Fatal("enable released its fence via a backup failure")
	}
	if err := p.store.InterruptHA(ctx); err != nil {
		t.Fatal(err)
	}
	if got, fresh, err := p.store.BeginHAEnable(ctx, q); err != nil || fresh || got.Phase != "recovery_required" {
		t.Fatal(got, fresh, err)
	}
	if _, err := p.CreateHABackup(ctx, op); err == nil {
		t.Fatal("stale request created another backup")
	}
	if backups, err := p.ListBackups(ctx, inst.Name); err != nil || len(backups) != 1 || backups[0].ID != b.ID {
		t.Fatal(backups, err)
	}
}
