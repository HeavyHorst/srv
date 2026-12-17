package provision

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"
	"srv/internal/vmrunner"
)

// Keep the production cp --reflink=always on the lifecycle guest's Btrfs.
func useRestoreCrashStorage(t *testing.T, dir string) {
	t.Helper()
	var fs unix.Statfs_t
	if err := unix.Statfs(dir, &fs); err != nil {
		t.Fatal(err)
	}
	if fs.Type != unix.BTRFS_SUPER_MAGIC {
		old := reflinkCloneFile
		t.Cleanup(func() { reflinkCloneFile = old })
		reflinkCloneFile = func(ctx context.Context, src, dst string) error {
			return exec.CommandContext(ctx, "cp", src, dst).Run()
		}
	}
}

// Run in the lifecycle guest on Btrfs as well as on the developer filesystem.
// SIGKILL prevents deferred cleanup from masking a lost recovery record.
func TestRestoreCrashRecovery(t *testing.T) {
	ctx := t.Context()
	if phase := os.Getenv("SRV_TEST_RESTORE_CRASH"); phase != "" {
		cfg := loadProvisionTestConfig(t, map[string]string{"SRV_DATA_DIR": os.Getenv("SRV_DATA_DIR")})
		useRestoreCrashStorage(t, cfg.InstancesDir())
		p := &Provisioner{cfg: cfg, store: newProvisionTestStore(t, cfg), vmRunner: cleanupRunner{verify: func() error { return nil }}}
		restoreCheckpoint = func(point string) {
			if point == phase || phase == "root-only" && point == "cloning" {
				t.Fatal(syscall.Kill(os.Getpid(), syscall.SIGKILL))
			}
		}
		_, _, err := p.RestoreBackup(ctx, "demo", os.Getenv("SRV_TEST_RESTORE_ID"))
		t.Fatalf("restore returned before SIGKILL at %s: %v", phase, err)
	}
	for _, phase := range []string{"root-only", "cloning", "prepared", "partial", "root", "exchange", "committed"} {
		t.Run(phase, func(t *testing.T) {
			p, dir := volumeFixture(t)
			useRestoreCrashStorage(t, dir)
			files := map[string]string{"disk/rootfs.img": "r"}
			if phase != "root-only" {
				files["serial.log"] = "s"
				files["firecracker.log"] = "f"
				files["volumes/db/data.img"] = "d"
			}
			for path, value := range files {
				writeVolumeFixture(t, dir, path, strings.ToUpper(value))
			}
			backup, err := p.CreateBackup(ctx, "demo")
			if err != nil {
				t.Fatal(err)
			}
			inst, err := p.store.GetInstance(ctx, "demo")
			if err != nil {
				t.Fatal(err)
			}
			backupImage := inst.Image
			inst.Image = "live"
			if err := p.store.UpdateInstance(ctx, inst); err != nil {
				t.Fatal(err)
			}
			for path, value := range files {
				writeVolumeFixture(t, dir, path, value)
			}
			cmd := exec.CommandContext(ctx, "/proc/self/exe", "-test.run=^TestRestoreCrashRecovery$")
			// SIGKILL skips the child's TempDir cleanup, so let the parent own it.
			cmd.Env = append(os.Environ(), "TMPDIR="+t.TempDir(), "SRV_TEST_RESTORE_CRASH="+phase, "SRV_TEST_RESTORE_ID="+backup.ID)
			out, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
				t.Fatalf("child: %v: %s", err, out)
			}
			root := filepath.Join(dir, "volumes")
			op, err := readBlockOperation(root, "demo")
			if err != nil || op == nil || op.Restore == nil || op.Request.ID != backup.ID {
				t.Fatalf("restore intent: %+v, %v", op, err)
			}
			prepared := phase != "root-only" && phase != "cloning"
			if len(op.Restore.Files) == 0 || (op.Restore.NewTree != 0) != prepared {
				t.Fatalf("unexpected preparation state: %+v", op.Restore)
			}
			if !prepared {
				first := op.Restore.Files[0].stage(op.Request.OperationID)
				want := "R"
				if phase == "cloning" {
					checkVolumeFixture(t, op.stage(root), "db/data.img", "D")
					want = "S"
				}
				checkVolumeFixture(t, filepath.Dir(first), filepath.Base(first), want)
			}
			committed := phase == "committed"
			if got, err := p.store.RestoreCommitted(ctx, "demo", op.Request.OperationID); err != nil || got != committed {
				t.Fatalf("SQLite commit: %v, %v", got, err)
			}
			checkFiles := func(state string) {
				t.Helper()
				for path, value := range files {
					if state == "committed" || state == "exchange" ||
						state == "root" && !strings.HasPrefix(path, "volumes/") ||
						state == "partial" && path == "serial.log" {
						value = strings.ToUpper(value)
					}
					checkVolumeFixture(t, dir, path, value)
				}
			}
			checkFiles(phase)
			if _, err := p.ListVolumes("demo"); err == nil {
				t.Fatal("no fence after interrupted restore")
			}
			wantState, wantImage := "rolled-back", inst.Image
			if committed {
				wantState, wantImage = "committed", backupImage
			}
			for range 2 {
				if err := p.RestoreInstance(ctx, "demo"); err != nil {
					t.Fatal(err)
				}
				checkFiles(wantState)
			}
			if got, err := p.store.GetInstance(ctx, "demo"); err != nil || got.Image != wantImage {
				t.Fatalf("image: %q, want %q, %v", got.Image, wantImage, err)
			}
			if _, err := p.ListVolumes("demo"); err != nil {
				t.Fatal(err)
			}
			if phase == "root-only" {
				if _, err := os.Stat(root); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("temporary volumes directory: %v", err)
				}
			}
			for _, pattern := range []string{".srv-volumes-*", ".srv-restore-*", "disk/.srv-restore-*", "volumes/" + blockMarker} {
				if matches, err := filepath.Glob(filepath.Join(dir, pattern)); err != nil || len(matches) != 0 {
					t.Fatalf("restore residue: %v, %v", matches, err)
				}
			}
		})
	}
}

func TestOversizedBlockIntentPreservesMarker(t *testing.T) {
	root := t.TempDir()
	op := blockOperation{Request: vmrunner.BlockRequest{Action: "restore-vm", Name: "demo", ID: "backup", OperationID: uuid.NewString()}}
	if err := op.save(root); err != nil {
		t.Fatal(err)
	}
	op.Request.ID = strings.Repeat("x", maxBlockMarker)
	if err := op.save(root); err == nil {
		t.Fatal("saved unreadable intent")
	}
	if saved, err := readBlockOperation(root, "demo"); err != nil || saved == nil || saved.Request.ID != "backup" {
		t.Fatal(saved, err)
	}
}
