package provision

import (
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"srv/internal/store"
	"srv/internal/vmrunner"
)

func TestHABackupReservation(t *testing.T) {
	ctx := t.Context()
	p, dir := volumeBackupFixture(t)
	p.cfg.Hostname = "a"
	writeVolumeFixture(t, dir, "volumes/db/data.img", "DB")
	if err := writeVolumePolicy(filepath.Join(dir, "volumes/db"), "offline"); err != nil {
		t.Fatal(err)
	}
	inst, err := p.store.GetInstance(ctx, "demo")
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
	b, err := p.CreateHABackup(ctx, op)
	if err != nil {
		t.Fatal(err)
	}
	disks := []vmrunner.HADisk{{ID: vmrunner.RootClaimID(inst.ID), Block: vmrunner.BlockVolume{SizeBytes: 512}}, {ID: "db", Block: vmrunner.BlockVolume{SizeBytes: 1024}}}
	if err := p.VerifyHABackup(ctx, op, b.ID, disks); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []vmrunner.HADisk{{ID: "db", Block: vmrunner.BlockVolume{SizeBytes: 512}}, {ID: "other", Block: disks[1].Block}} {
		if p.VerifyHABackup(ctx, op, b.ID, []vmrunner.HADisk{disks[0], bad}) == nil {
			t.Fatal("wrong disk accepted", bad)
		}
	}
	if p.VerifyHABackup(ctx, op, b.ID, append(disks, vmrunner.HADisk{ID: "missing"})) == nil {
		t.Fatal("incomplete backup accepted")
	}
	// Simulate a crash after publication but before recording the backup ID.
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
