//go:build srv_qemu_lifecycle && linux

package provision

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
	"srv/internal/model"
	"srv/internal/vmrunner"
)

// Drop a successful RPC reply after the real runner has committed. On retry
// use the normal client, so recovery has only the on-disk evidence.
type lostBlockReply struct {
	*vmrunner.Client
	action string
}

func (r lostBlockReply) BlockVolume(ctx context.Context, q vmrunner.BlockRequest) (vmrunner.BlockVolume, error) {
	b, err := r.Client.BlockVolume(ctx, q)
	if err == nil && r.action == q.Action {
		return vmrunner.BlockVolume{}, io.ErrUnexpectedEOF
	}
	return b, err
}

type lostTargetReply struct{ *vmrunner.Client }

func (r lostTargetReply) WriteVolumeTarget(ctx context.Context, q vmrunner.BlockRequest, image io.Reader) error {
	if err := r.Client.WriteVolumeTarget(ctx, q, image); err != nil {
		return err
	}
	return io.ErrUnexpectedEOF
}

type killOnWrite struct{ runner *os.Process }

func (w *killOnWrite) Write(b []byte) (int, error) {
	if w.runner != nil {
		if err := w.runner.Kill(); err != nil {
			return 0, err
		}
		w.runner = nil
	}
	return len(b), nil
}

func interruptSnapshot(t *testing.T, p *Provisioner, name, id string) {
	cmdline, err := os.ReadFile("/proc/cmdline")
	if err != nil || !strings.Contains(string(cmdline), "srv.mode=life-volumes") {
		t.Fatal("requires disposable volume host")
	}
	pid, err := strconv.Atoi(os.Getenv("RUNNER_PID"))
	if err != nil || pid <= 1 {
		t.Fatal("invalid runner PID")
	}
	runner, err := os.FindProcess(pid)
	if err != nil {
		t.Fatal(err)
	}
	defer runner.Release()
	vols, err := p.ListVolumes(name)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range vols {
		if v.ID == id {
			w := &killOnWrite{runner}
			err := p.vmRunner.(*vmrunner.Client).SnapshotBlock(t.Context(), vmrunner.BlockRequest{Name: name, ID: id, Block: v.Block}, w)
			if err == nil || w.runner != nil {
				t.Fatal("expected interrupted snapshot", err)
			}
			return
		}
	}
	t.Fatal("missing volume", id)
}

func rawDigest(t *testing.T) string {
	t.Helper()
	f, err := os.Open("/dev/vdb")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		t.Fatal(err)
	}
	return string(h.Sum(nil))
}

func testMixedVolumes(t *testing.T, p *Provisioner, name string, boot func(string)) {
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	checkPoolOnly := func() {
		t.Helper()
		output, err := exec.Command("lvs", "--noheadings", "-o", "lv_name", "vg").Output()
		must(err)
		if strings.TrimSpace(string(output)) != "pool" {
			t.Fatalf("expected only the thin pool, got %s", output)
		}
	}
	interrupt := func(action string, fn func() error) {
		t.Helper()
		client := p.vmRunner.(*vmrunner.Client)
		p.vmRunner = lostBlockReply{client, action}
		err := fn()
		p.vmRunner = client
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("expected lost %s response: %v", action, err)
		}
		if _, err := p.AttachedVolumes(name); err == nil {
			t.Fatal("pending operation did not fence boot")
		}
	}
	volume := func(id string) VolumeInfo {
		t.Helper()
		volumes, err := p.ListVolumes(name)
		must(err)
		for _, v := range volumes {
			if v.ID == id {
				return v
			}
		}
		t.Fatal("missing volume", id)
		return VolumeInfo{}
	}
	if err := p.ChangeVolume(ctx, name, "attach", "unknown", 0, VolumeOptions{Device: "unlisted"}); err == nil || !strings.Contains(err.Error(), "alias") {
		t.Fatal("expected rejection of unlisted device alias", err)
	}
	xfs := VolumeOptions{Storage: "fast", FS: "xfs", BackupPolicy: "snapshot"}
	for _, pool := range []string{"missing", "badthin"} {
		if err := p.ChangeVolume(ctx, name, "create", "bad", 32<<20, VolumeOptions{Storage: pool}); err == nil {
			t.Fatal("accepted missing pool", pool)
		}
		_, err := p.ListVolumes(name)
		must(err)
	}
	// Large enough for an LV, too small for XFS. The final lvs checks rollback.
	if err := p.ChangeVolume(ctx, name, "create", "small", 32<<20, xfs); err == nil || !strings.Contains(err.Error(), "mkfs.xfs") {
		t.Fatal("expected XFS formatting failure", err)
	}
	// The guest expects sorted IDs db, log, raw, thin, not creation order.
	interrupt("create", func() error {
		return p.ChangeVolume(ctx, name, "create", "thin", 32<<20, VolumeOptions{Storage: "thin"})
	})
	must(p.ChangeVolume(ctx, name, "create", "thin", 32<<20, VolumeOptions{Storage: "thin"}))
	must(p.ChangeVolume(ctx, name, "create", "log", 16<<20))
	must(p.ChangeVolume(ctx, name, "create", "db", 320<<20, xfs))
	raw := VolumeOptions{Device: "db"}
	original := rawDigest(t)
	interrupt("claim", func() error { return p.ChangeVolume(ctx, name, "attach", "raw", 0, raw) })
	must(p.ChangeVolume(ctx, name, "attach", "raw", 0, raw))
	must(p.ChangeVolume(ctx, name, "detach", "raw", 0))
	if err := p.ChangeVolume(ctx, name, "attach", "other", 0, raw); err == nil || !strings.Contains(err.Error(), "already claimed") {
		t.Fatal("detached RAW must remain exclusive", err)
	}
	must(p.ChangeVolume(ctx, name, "attach", "raw", 0))
	if rawDigest(t) != original {
		t.Fatal("claim modified preformatted RAW")
	}
	if volume("db").Block.FS != "xfs" || volume("thin").Block.Storage != "thin" || volume("raw").Block.Device != "db" {
		t.Fatal("incorrect mixed volume descriptors")
	}
	boot("seed")
	interrupt("grow", func() error { return p.ChangeVolume(ctx, name, "grow", "db", 384<<20) })
	must(p.ChangeVolume(ctx, name, "grow", "db", 384<<20))
	if volume("db").SizeBytes != 384<<20 {
		t.Fatal("grow did not update volume size")
	}
	if err := p.ChangeVolume(ctx, name, "policy", "raw", 0, VolumeOptions{BackupPolicy: "snapshot"}); err == nil {
		t.Fatal("RAW cannot provide a live snapshot")
	}
	must(p.ChangeVolume(ctx, name, "policy", "raw", 0, VolumeOptions{BackupPolicy: "exclude"}))
	boot("update")
	// The update boot already captured the first online group. Reuse the
	// same LVs: each group needs only one temporary 96 MiB thick snapshot.
	first, err := p.ListBackups(ctx, name)
	must(err)
	if len(first) != 1 {
		t.Fatalf("expected one mixed live backup, got %d", len(first))
	}
	p.cfg.ExtraKernelArgs = "quiet mixed lvdelta"
	vm, err := p.Start(ctx, name)
	must(err)
	text, err := serialTail(vm.SerialLogPath)
	must(err)
	if vm.State != model.StateReady || vm.FirecrackerPID <= 1 || !strings.Contains(text, "mixed-lv-delta "+vm.StartRequestID) {
		t.Fatal("missing guest writes to both LVs", text)
	}
	second, err := p.CreateBackup(ctx, name)
	must(err)
	_, err = p.Stop(ctx, name)
	must(err)
	previous := make(map[string][sha256.Size]byte)
	for i, b := range []BackupInfo{first[0], second} {
		m, _, err := p.readBackupManifest(name, b.ID)
		must(err)
		if m.Instance.FirecrackerPID <= 1 || len(m.Volumes) != 3 || m.Volumes[0].ID != "db" || m.Volumes[1].ID != "log" || m.Volumes[2].ID != "thin" {
			t.Fatalf("unexpected live capture %s: %+v", b.ID, m.Volumes)
		}
		for _, id := range []string{"db", "thin"} {
			size := volume(id).SizeBytes
			s := checkLVSnapshot(t, m.Generation, id, filepath.Join(b.Path, "volumes", id, "data.img"), size)
			if i == 1 && s.SHA256 == previous[id] {
				t.Fatal("guest changes missing from second generation", id)
			}
			previous[id] = s.SHA256
			if i == 1 && id == "thin" {
				if s.Read < 1<<20 || s.Read >= size || s.Delta <= 0 || s.Registry < s.Delta {
					t.Fatalf("expected incremental thin data read: %+v", s)
				}
			} else if s.Read != size || s.Delta != 0 {
				t.Fatalf("expected full read for %s: %+v", id, s)
			}
			fmt.Printf("LV-MIXED stage=live-%d disk=%s read=%d size=%d digest=%x\n", i+1, id, s.Read, size, s.SHA256)
		}
	}
	must(p.ChangeVolume(ctx, name, "policy", "raw", 0, VolumeOptions{BackupPolicy: "default"}))
	must(p.ChangeVolume(ctx, name, "policy", "db", 0, VolumeOptions{BackupPolicy: "offline"}))
	backup, err := p.CreateBackup(ctx, name)
	must(err)
	m, _, err := p.readBackupManifest(name, backup.ID)
	must(err)
	if m.Instance.FirecrackerPID != 0 {
		t.Fatal("expected offline capture")
	}
	// Only thin still uses a snapshot. Compare the offline XFS and RAW
	// images against their idle devices before any later guest writes.
	for _, id := range []string{"db", "thin", "raw"} {
		v := volume(id)
		path := filepath.Join(backup.Path, "volumes", id, "data.img")
		if id == "thin" {
			checkLVSnapshot(t, m.Generation, id, path, v.SizeBytes)
		} else {
			h := sha256.New()
			must(p.streamBlock(ctx, name, v, h))
			must(checkImageSize(path, v.SizeBytes))
			got, err := diskDigest(ctx, path)
			must(err)
			if got != fmt.Sprintf("%x", h.Sum(nil)) {
				t.Fatal("offline backup differs from origin", id)
			}
		}
		fmt.Printf("LV-MIXED stage=offline disk=%s size=%d\n", id, v.SizeBytes)
	}
	must(p.ChangeVolume(ctx, name, "policy", "db", 0, VolumeOptions{BackupPolicy: "default"}))
	archive, err := os.Create("/disk/mixed.zst")
	must(err)
	_, err = p.ExportInstance(ctx, name, archive)
	must(err)
	must(archive.Close())
	for _, id := range []string{"raw", "thin"} {
		must(p.ChangeVolume(ctx, name, "backup", id, 0))
	}
	before := rawDigest(t)
	boot("overwrite-blocks")
	mutated := rawDigest(t)
	if before == mutated {
		t.Fatal("guest did not mutate RAW")
	}
	for _, id := range []string{"raw", "thin"} {
		interrupt("release", func() error { return p.ChangeVolume(ctx, name, "restore", id, 0) })
		must(p.ChangeVolume(ctx, name, "restore", id, 0))
		if v := volume(id); v.Block != (vmrunner.BlockVolume{}) || !v.Backup || !v.Attached {
			t.Fatal("restore did not replace block with attached image", id)
		}
	}
	boot("verify")
	must(p.ChangeVolume(ctx, name, "attach", "other", 0, raw))
	must(p.ChangeVolume(ctx, name, "detach", "other", 0))
	// A missing device mapping must not strand the claim.
	const config = "/etc/srv/volumes.json"
	must(os.Rename(config, config+".offline"))
	err = p.ChangeVolume(ctx, name, "delete", "other", 0)
	must(os.Rename(config+".offline", config))
	must(err)
	for _, id := range []string{"raw", "db"} {
		must(p.ChangeVolume(ctx, name, "detach", id, 0))
		if id == "db" {
			interrupt("grow", func() error { return p.ChangeVolume(ctx, name, "grow", id, 400<<20) })
			interrupt("release", func() error { return p.ChangeVolume(ctx, name, "delete", id, 0) })
		}
		must(p.ChangeVolume(ctx, name, "delete", id, 0))
	}
	if rawDigest(t) != mutated {
		t.Fatal("restore or delete overwrote RAW")
	}
	checkPoolOnly()
	// Restore over different live backing devices under the original IDs.
	must(p.ChangeVolume(ctx, name, "create", "db", 32<<20, VolumeOptions{Storage: "fast"}))
	must(p.ChangeVolume(ctx, name, "attach", "raw", 0, raw))
	if volume("db").Block.Storage != "fast" || volume("raw").Block.Device != "db" {
		t.Fatal("missing block bindings before VM restore")
	}
	interrupt("grow", func() error { return p.ChangeVolume(ctx, name, "grow", "db", 48<<20) })
	interrupt("release", func() error { _, _, err := p.RestoreBackup(ctx, name, backup.ID); return err })
	root, err := p.volumesDir(name)
	must(err)
	op, err := readBlockOperation(root, name)
	must(err)
	if op == nil || op.Request.Action != "restore-vm" {
		t.Fatal("missing committed volume restore marker")
	}
	if _, err := p.DeleteBackup(ctx, name, backup.ID); err == nil {
		t.Fatal("deleted backup required for restore retry")
	}
	_, err = os.Stat(op.stage(root))
	must(err)
	_, _, err = p.RestoreBackup(ctx, name, backup.ID)
	must(err)
	must(absentPath(op.stage(root)))
	if v := volume("db"); v.Block.Storage != "fast" || v.Block.FS != "xfs" || !v.Attached {
		t.Fatal("default restore did not preserve live pool and backup filesystem", v)
	}
	for _, id := range []string{"log", "raw", "thin"} {
		if v := volume(id); v.Block != (vmrunner.BlockVolume{}) || !v.Attached {
			t.Fatal("VM restore did not materialize attached image", id)
		}
	}
	boot("verify")
	// No guest writes between restoring the live group and checking its LVs.
	_, err = p.DeleteBackup(ctx, name, first[0].ID)
	must(err)
	_, _, err = p.RestoreBackupWithTargets(ctx, name, second.ID, map[string]string{"db": "fast", "thin": "thin"})
	must(err)
	for _, id := range []string{"db", "thin"} {
		h := sha256.New()
		must(p.streamBlock(ctx, name, volume(id), h))
		if [sha256.Size]byte(h.Sum(nil)) != previous[id] {
			t.Fatal("restored live LV differs after base deletion", id)
		}
		fmt.Printf("LV-MIXED stage=restore disk=%s digest=%x\n", id, previous[id])
	}
	// Explicit restore placement must preserve actual guest contents, including XFS.
	_, _, err = p.RestoreBackupWithTargets(ctx, name, backup.ID, map[string]string{"db": "fast", "thin": "thin", "raw": "raw:db"})
	must(err)
	if volume("db").Block.Storage != "fast" || volume("db").Block.FS != "xfs" || volume("thin").Block.Storage != "thin" || volume("thin").Block.FS != "ext4" || volume("raw").Block.Device != "db" || rawDigest(t) == mutated {
		t.Fatal("wrong restore placement")
	}
	// Simulate a guest adding a partition table to its claimed whole disk.
	// ext4 reserves the first KiB, so the guest can still verify its data.
	serial, err := os.ReadFile("/sys/block/vdb/serial")
	must(err)
	if strings.TrimSpace(string(serial)) != "srv-test-raw" {
		t.Fatal("expected disposable RAW disk")
	}
	rescan := func(sector [512]byte) {
		t.Helper()
		f, err := os.OpenFile("/dev/vdb", os.O_RDWR|unix.O_EXCL, 0)
		must(err)
		defer f.Close()
		_, err = f.WriteAt(sector[:], 0)
		must(err)
		must(f.Sync())
		must(unix.IoctlSetInt(int(f.Fd()), unix.BLKRRPART, 0))
	}
	var mbr [512]byte
	mbr[450], mbr[510], mbr[511] = 0x83, 0x55, 0xaa
	binary.LittleEndian.PutUint32(mbr[454:], 2048)
	binary.LittleEndian.PutUint32(mbr[458:], 4096)
	rescan(mbr)
	for _, flags := range []int{os.O_RDONLY, os.O_RDONLY | unix.O_EXCL} {
		child, err := os.OpenFile("/dev/vdb1", flags, 0)
		must(err)
		err = p.ChangeVolume(ctx, name, "backup", "raw", 0)
		must(child.Close())
		if err == nil {
			t.Fatal("copied whole disk while its partition was in use")
		}
	}
	if err := p.ChangeVolume(ctx, name, "attach", "child", 0, VolumeOptions{Device: "child"}); err == nil || !strings.Contains(err.Error(), "overlapping") {
		t.Fatal("expected overlapping partition claim rejection", err)
	}
	boot("verify")
	must(p.ChangeVolume(ctx, name, "backup", "raw", 0))
	rescan([512]byte{}) // Later tests require a fresh whole-disk claim.
	must(p.ChangeVolume(ctx, name, "backup", "raw", 0))
	must(p.ChangeVolume(ctx, name, "restore", "raw", 0))
	mutated = rawDigest(t)
	client := p.vmRunner.(*vmrunner.Client)
	p.vmRunner = lostTargetReply{client}
	targets := map[string]string{"raw": "raw:db"}
	err = p.ApplyVolumeTargets(ctx, name, targets)
	p.vmRunner = client
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatal("expected failed conversion", err)
	}
	// Recreate the crash window after verification but before device.json.
	op, err = readBlockOperation(root, name)
	must(err)
	op.Request.Action = "target-verified"
	must(op.save(root))
	must(os.Rename(config, config+".offline"))
	if err := p.ApplyVolumeTargets(ctx, name, targets); err == nil {
		t.Fatal("published unavailable device")
	}
	// A later crash can leave both files while the marker still fences boot.
	must(writeBinding(root+"/raw", op.Request.Block))
	must(p.ApplyVolumeTargets(ctx, name, map[string]string{"raw": "btrfs"}))
	must(os.Rename(config+".offline", config))
	boot("verify")
	backups, err := p.ListBackups(ctx, name)
	must(err)
	for _, b := range backups {
		_, err := p.DeleteBackup(ctx, name, b.ID)
		must(err)
	}
	must(p.ChangeVolume(ctx, name, "create", "scratch", 16<<20, VolumeOptions{BackupPolicy: "exclude"}))
	// TestLifecycleSnapshot materializes this binding alongside both live LVs.
	must(p.ChangeVolume(ctx, name, "attach", "raw-source", 0, raw))
	must(p.ChangeVolume(ctx, name, "detach", "raw-source", 0))
	if rawDigest(t) != mutated {
		t.Fatal("VM restore or reclaim overwrote RAW")
	}
}
