//go:build linux

package vmrunner

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

// Run before the first reference exists, so the pool watcher cannot recover
// the journal before we inspect it. Only the crash point replaces thin_delta;
// the kernel reservation, registry lock and durable marker are real.
func TestQEMUReservationCrash(t *testing.T) {
	cmdline, err := os.ReadFile("/proc/cmdline")
	if err != nil || !strings.Contains(string(cmdline), "srv.mode=life-volumes") {
		t.Skip("requires disposable volume host")
	}
	serial, err := os.ReadFile("/sys/block/vdc/serial")
	if err != nil || strings.TrimSpace(string(serial)) != "srv-test-pv" {
		t.Fatal("missing disposable PV")
	}
	child := os.Getenv("SRV_RESERVATION_CUT") == "1"
	if child {
		dir := os.Getenv("SRV_CUT_DIR")
		cut := fmt.Sprintf("#!/bin/sh\nkill -KILL %d\n", os.Getpid())
		if err := os.WriteFile(dir+"/thin_delta", []byte(cut), 0700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	} else {
		cmd := exec.CommandContext(t.Context(), "/proc/self/exe", "-test.run=^TestQEMUReservationCrash$")
		cmd.Env = append(os.Environ(), "SRV_RESERVATION_CUT=1", "SRV_CUT_DIR="+t.TempDir())
		out, err := cmd.CombinedOutput()
		if cmd.ProcessState == nil || cmd.ProcessState.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
			t.Fatalf("missing crash at thin_delta: %v %s", err, out)
		}
	}
	err = withBlockRegistry(t.Context(), unix.LOCK_EX, true, func(ctx context.Context, policy blockPolicy, _ blockClaims) error {
		if policy.Pools["thin"] != "vg/pool" {
			return fmt.Errorf("unexpected test pool")
		}
		c := blockClaim{Target: "vg/pool"}
		if child {
			pool, err := c.backupPool(ctx)
			if err != nil {
				return err
			}
			_, _, err = pool.delta(ctx, blockDir, backupRef{}, backupRef{}, &backupProbe{})
			return fmt.Errorf("survived reservation: %v", err)
		}
		// Inspect the actual held root before the usual backupPool recovery.
		before, err := blockCommand(ctx, "dmsetup", "status", "--noflush", "vg-pool-tpool")
		fields := strings.Fields(before)
		if err != nil || len(fields) < 8 || fields[6] == "-" {
			return fmt.Errorf("missing held root: %s %v", before, err)
		}
		for range 2 {
			pool, err := c.backupPool(ctx)
			if err != nil {
				return err
			}
			if current, err := pool.reservation(ctx); err != nil || current.Root != "-" {
				return fmt.Errorf("reservation survived recovery: %+v %v", current, err)
			}
			if _, err := os.Stat(pool.reservationPath(blockDir)); !os.IsNotExist(err) {
				return fmt.Errorf("reservation marker survived recovery: %v", err)
			}
		}
		fmt.Printf("LV-RESERVATION recovered root=%s\n", fields[6])
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
