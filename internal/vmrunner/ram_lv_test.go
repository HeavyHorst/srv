package vmrunner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestRAMInterruptedUnlockPrecedesAutomaticDiscard(t *testing.T) {
	f := newRAMCacheFixture(t, 64*miBBytes)
	q := f.boot("demo")
	if err := f.stop(q, func(r *StopRequest) { r.CacheState, r.SaveState = false, true }); err != nil {
		t.Fatal(err)
	}
	state := f.cached(q.Name)
	state.LVPhase = ramOpening
	q.RequestID = "next"
	for _, version := range []string{"", "incompatible"} {
		for _, cache := range []bool{false, true} {
			state.SnapshotVersion, state.Cache = version, cache
			if err := atomicColdJSON(filepath.Join(f.s.ramStateDir(q.Name), "state.json"), state, 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := f.s.checkRAMState(t.Context(), q); err == nil || !strings.Contains(err.Error(), "--discard-state") || f.cached(q.Name) == nil {
				t.Fatalf("version %q, cache %v: expected explicit discard, got %v", version, cache, err)
			}
		}
	}
}

func TestRAMInterruptedLVTransitionRefusesResume(t *testing.T) {
	s := &Server{}
	for _, phase := range []string{"", ramSealing, ramOpening, "unknown"} {
		state := ramState{LVPhase: phase, pins: ramDrives{0: {}}}
		if err := s.unlockRAMDrives(t.Context(), &state); err == nil || !strings.Contains(err.Error(), "--discard-state") {
			t.Fatalf("phase %q: %v", phase, err)
		}
	}
}

func TestRAMBudgetRefusalDoesNotTrapPlainStop(t *testing.T) {
	f := newRAMCacheFixture(t, 64*miBBytes)
	f.vmEnv = []string{"SRV_RECEIPT_LARGE_RAM=1"}
	q := f.boot("demo")
	err := f.stop(q, func(r *StopRequest) { r.SaveState, r.CacheState = true, false })
	if err == nil || !strings.Contains(err.Error(), "time budget") {
		t.Fatal("expected preflight refusal", err)
	}
	r, err := f.s.readReceipt(resultRequest(q))
	if err != nil || r == nil || r.SaveState || f.read(q.Name, "vm-state") != "" {
		t.Fatal("budget refusal left intent or paused guest", r, err)
	}
	if err := f.stop(q, func(r *StopRequest) { r.CacheState = false }); err != nil {
		t.Fatal(err)
	}
	f.mustBeDiskOnlyStop(q)
}

func TestRAMResumeJailKeepsDevicePin(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "scan")
	if err != nil {
		t.Fatal(err)
	}
	drives := ramDrives{0: {pin: f, seq: 1}}
	// Using a file as jail root fails at the jail lookup, not a device reopen.
	if err := drives[0].jail(t.Context(), f.Name(), "drive-0", 0, 0); err != unix.ENOTDIR {
		t.Fatalf("unexpected jail failure: %v", err)
	}
	if _, err := f.Stat(); err != nil || drives[0].pin != f {
		t.Fatal("lost the validated pin", err)
	}
	drives.close()
	if _, err := f.Stat(); err == nil {
		t.Fatal("leaked scan pin after failed launch")
	}
}

func TestRAMLVAttachmentIdentity(t *testing.T) {
	root := &blockDrive{blockClaim: blockClaim{Identity: "dm/uuid:LVM-root", Block: BlockVolume{Storage: "thin", Token: "root", SizeBytes: 512}}}
	data := &blockDrive{blockClaim: blockClaim{Identity: "dm/uuid:LVM-data", Block: BlockVolume{Storage: "thick", Token: "data", SizeBytes: 512}}}
	ids := []string{"db", "logs"}
	state := ramState{Disk: root.ramStamp(), Volumes: map[string]fileStamp{"db": {Inode: 5}, "logs": data.ramStamp()}}
	blocks := map[int]*blockDrive{0: root, 2: data}
	if !state.matchesBlocks(ids, blocks) {
		t.Fatal("mixed layout refused")
	}
	if state.matchesBlocks(ids, map[int]*blockDrive{0: data, 2: root}) || state.matchesBlocks(ids, map[int]*blockDrive{0: root}) {
		t.Fatal("swapped or missing device accepted")
	}
	data.Block.Token = "replacement"
	if state.matchesBlocks(ids, blocks) {
		t.Fatal("changed claim accepted")
	}
	data.Block.Token = "data"
	root.Identity = "dm/uuid:LVM-replacement"
	if state.matchesBlocks(ids, blocks) {
		t.Fatal("changed root UUID accepted")
	}
}
