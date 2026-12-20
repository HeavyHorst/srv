package provision

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
	"srv/internal/model"
)

func TestSnapshotRejectsSuspendedManagedRoot(t *testing.T) {
	p, dir := volumeFixture(t)
	writeVolumeFixture(t, dir, "ram-state/state.json", "saved")
	inst := model.Instance{Name: "demo", State: model.StateStopped, RootFSBinding: model.RootFSBinding{Pool: "thin", Token: "root"}}
	if err := p.MaterializeSnapshotInstance(t.Context(), t.TempDir(), inst); err == nil || !strings.Contains(err.Error(), "saved RAM") {
		t.Fatal("expected saved RAM fence before snapshot", err)
	}
}

func TestReapSnapshotBackupStages(t *testing.T) {
	p, _ := volumeFixture(t)
	base := p.cfg.BackupsDir()
	owners := []model.Instance{{Name: "demo"}}
	stage := filepath.Join(base, "demo/.pending")
	keep := []string{"demo/published/rootfs.img", "demo/.pending-other/rootfs.img", "unknown/.pending/serial.log"}
	for _, path := range keep {
		writeVolumeFixture(t, base, path, "K")
	}
	writeVolumeFixture(t, stage, "serial.log", "S")
	writeVolumeFixture(t, stage, "volumes/db/data.img", "D")
	link := filepath.Join(stage, "volumes/db/attached")
	if err := os.Symlink(base, link); err != nil {
		t.Fatal(err)
	}
	if err := p.ReapSnapshotBackupStages(t.Context(), owners); err == nil {
		t.Fatal("accepted a symlink inside the private stage")
	}
	checkVolumeFixture(t, stage, "serial.log", "S")
	checkVolumeFixture(t, stage, "volumes/db/data.img", "D")
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := p.ReapSnapshotBackupStages(t.Context(), owners); err != nil {
			t.Fatal(err)
		}
		if err := absentPath(stage); err != nil {
			t.Fatal(err)
		}
		for _, path := range keep {
			checkVolumeFixture(t, base, path, "K")
		}
	}
}

func TestSnapshotBackupStageSubvolumes(t *testing.T) {
	subvol := unix.Statx_t{Mode: unix.S_IFDIR, Ino: 256}
	for _, path := range []string{"disk.work", "volumes.work", "writable", "disk", "volumes"} {
		if !backupStageEntry(path, subvol) {
			t.Errorf("rejected private subvolume %s", path)
		}
	}
	for _, path := range []string{"unknown", "disk.work/rootfs.img", "volumes.work/db", "volumes/db/data.img"} {
		if backupStageEntry(path, subvol) {
			t.Errorf("accepted unexpected subvolume %s", path)
		}
	}
	for _, path := range []string{"disk.work/rootfs.img", "volumes.work/.lv-db", "volumes.work/.copy-123", "volumes.work/db/data.img"} {
		if !backupStageEntry(path, unix.Statx_t{Mode: unix.S_IFREG}) {
			t.Errorf("rejected private file %s", path)
		}
	}
	if _, err := backupStageStat("/proc"); err == nil {
		t.Fatal("accepted mount root")
	}
}
