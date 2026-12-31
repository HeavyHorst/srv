package vmrunner

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"srv/internal/storage"
)

func TestBlockCommandSurvivesRunnerDeath(t *testing.T) {
	paths := []string{"vm", "registry"}
	if dir := os.Getenv("SRV_TEST_BLOCK_LOCKS"); dir != "" {
		ctx := t.Context()
		for _, path := range paths {
			f, err := os.Create(filepath.Join(dir, path))
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			if err := flockContext(ctx, f, unix.LOCK_EX); err != nil {
				t.Fatal(err)
			}
			ctx = storage.WithInheritedLock(ctx, f)
		}
		_, err := blockCommand(ctx, filepath.Join(dir, "lvcreate"), filepath.Join(dir, "ready"))
		t.Fatalf("unexpected tool exit: %v", err)
	}
	// Like LVM, close both inherited locks before starting the real work.
	dir := t.TempDir()
	script := `#!/bin/sh
exec 3>&- 4>&-
: > "$1"
while test -f "$1"; do sleep 0.01; done
`
	if err := os.WriteFile(filepath.Join(dir, "lvcreate"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	child := startCrashChild(t, t.Name(), "SRV_TEST_BLOCK_LOCKS="+dir)
	ready := filepath.Join(dir, "ready")
	child.waitReady(t, ready)
	child.killAndWait(t)
	var locks []*os.File
	for _, path := range paths {
		f, err := os.Open(filepath.Join(dir, path))
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		locks = append(locks, f)
		ctx, cancel := context.WithTimeout(t.Context(), 25*time.Millisecond)
		err = flockContext(ctx, f, unix.LOCK_SH)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("%s not held after runner death: %v", path, err)
		}
	}
	if err := os.Remove(ready); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	for _, f := range locks {
		if err := flockContext(ctx, f, unix.LOCK_EX); err != nil {
			t.Fatal(err)
		}
	}
}

func TestBlockThinZeroing(t *testing.T) {
	dir := t.TempDir()
	installAdmissionLVM(t, dir, 1<<20, 0, 512, "")
	t.Setenv("GROUP", captureVG)
	t.Setenv("POOL", captureID)
	script := `#!/bin/sh
case "$*" in
*metadata_lv_uuid*) echo "$GROUP:$POOL:Meta01-0000-1111-2222-3333-4444-555555:$REPORT:0:0:65536:104857600:67108864";;
*lv_kernel_major,lv_kernel_minor,lv_tags,pool_lv,lv_attr\ vg/srv-test) echo "$IDENTITY:$REPORT";;
*lv_kernel_major,lv_kernel_minor,lv_tags\ vg/srv-test) echo "253:1:srv.test";;
*) exit 1;;
esac`
	if err := os.WriteFile(filepath.Join(dir, "lvs"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	c := blockClaim{Target: "vg/pool", Block: BlockVolume{Token: "test", Storage: "thin"}}
	ctx := withPoolPolicy(t.Context(), blockPolicy{Pools: map[string]string{"thin": c.Target}})
	dev := unix.Mkdev(253, 1)
	t.Setenv("IDENTITY", "253:1:srv.test")
	for _, tc := range []struct {
		report       string
		create, open bool
	}{
		{"pool:twi-a-tz--", true, false}, {"pool:Vwi-a-tz--", false, true},
		{"pool:twi-a-t---", false, false}, {"pool:Vwi-a-t---", false, false},
		{"other:Vwi-a-tz--", false, false}, {"", false, false},
	} {
		t.Setenv("REPORT", tc.report)
		if err := c.admitLV(ctx, dir, 512); (err == nil) != tc.create {
			t.Fatalf("create: report %q: %v", tc.report, err)
		}
		if err := c.verifyLV(t.Context(), dev, true); (err == nil) != tc.open {
			t.Fatalf("write: report %q: %v", tc.report, err)
		}
		if err := c.verifyLV(t.Context(), dev, false); err != nil {
			t.Fatal("read-only recovery", err)
		}
	}
	t.Setenv("REPORT", "pool:Vwi-a-tz--")
	for _, identity := range []string{"253:2:srv.test", "253:1:srv.other"} {
		t.Setenv("IDENTITY", identity)
		if c.verifyLV(t.Context(), dev, true) == nil {
			t.Fatal("accepted wrong thin LV", identity)
		}
	}
}

// Run in the disposable life-volumes guest before the runner claims /dev/vdb.
func TestBlockJailIntegration(t *testing.T) {
	cmdline, err := os.ReadFile("/proc/cmdline")
	if err != nil || !strings.Contains(string(cmdline), "srv.mode=life-volumes") {
		t.Skip("requires disposable volume host")
	}
	if serial, err := os.ReadFile("/sys/block/vdb/serial"); err != nil || strings.TrimSpace(string(serial)) != "srv-test-raw" {
		t.Fatal("missing disposable RAW disk")
	}
	drive := blockDrive{blockClaim: blockClaim{Target: "/dev/vdb", Block: BlockVolume{Device: "db"}}}
	root := t.TempDir()
	if err := drive.jail(t.Context(), root, "drive-1", 0, 0); err != nil {
		t.Fatal(err)
	}
	defer drive.pin.Close()
	if f, err := os.OpenFile(drive.Target, os.O_RDONLY|unix.O_EXCL, 0); !errors.Is(err, unix.EBUSY) {
		if f != nil {
			f.Close()
		}
		t.Fatalf("expected exclusive pin: %v", err)
	}
	f, err := os.OpenFile(filepath.Join(root, "drive-1"), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	child := exec.CommandContext(t.Context(), "/bin/sh", "-c", "read line")
	child.ExtraFiles = []*os.File{f}
	in, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer child.Wait()
	defer in.Close()
	if err := drive.verifyAttached(t.Context(), child.Process.Pid); err != nil {
		t.Fatal(err)
	}
	drive.seq++
	if err := drive.verifyAttached(t.Context(), child.Process.Pid); err == nil || !strings.Contains(err.Error(), "disk changed") {
		t.Fatalf("expected disk sequence mismatch: %v", err)
	}
}
