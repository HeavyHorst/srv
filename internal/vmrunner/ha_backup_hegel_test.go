package vmrunner

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"
	"hegel.dev/go/hegel"
	"srv/test/lifecycle"
)

// Crash between durable writes. A journaled snapshot may already be gone,
// but even an empty inventory cannot prove a guest thaw.
func TestHABackupStateMachine(t *testing.T) {
	base, d, q := backupRecoveryFixture(t)
	limit, opts := lifecycle.Profile(t, 64, 3, 6)
	hegel.Test(t, func(t *hegel.T) {
		must := func(err error) {
			if err != nil {
				t.Fatal(err)
			}
		}
		ctx := t.Context()
		cfg := ServerConfig{JailerBaseDir: t.TempDir(), HA: d.h, HAHost: "owner"}
		s := NewServer(nil, cfg)
		dir := filepath.Join(s.haRoot(), q.Set.ResourceID)
		must(os.MkdirAll(dir, 0700))
		boot, err := hostBootID()
		must(err)
		owner, err := ObserveHALiveOwner(uuid.NewString(), boot, os.Getpid())
		must(err)
		reboot := hegel.Draw(t, hegel.Booleans())
		if reboot {
			owner.BootID = uuid.NewString()
		}
		b := *base
		b.Origins = slices.Clone(base.Origins)
		must(writeRecoveryOwner(s, &b, q, owner, "started"))
		r := haRecord{Request: q, BootID: owner.BootID, Step: "owned", LVs: d.lvs}
		must(r.write(dir))
		const target = "vg/thin"
		registry := blockRegistry{t.TempDir(), func(bool) (blockPolicy, blockClaims, error) {
			return blockPolicy{Pools: map[string]string{"fast": target}}, blockClaims{}, nil
		}}
		path, fence := filepath.Join(dir, "backup-v1.json"), haPoolFence(registry.dir, target)
		steps := []string{"empty", "reserved", "fenced", "capturing", "partial", "complete", "streaming", "cleanup_pending", "cleared", "unfenced", "removed"}
		cut := hegel.Draw(t, hegel.Integers(0, len(steps)-1))
		t.Event("ha-backup-cut/" + steps[cut])
		retain := cut >= slices.Index(steps, "cleanup_pending") && hegel.Draw(t, hegel.Booleans())
		refPath := filepath.Join(dir, haReferenceFile)
		var ref *haReference
		for _, step := range steps[:cut+1] {
			switch step {
			case "empty":
				continue
			case "reserved":
				b.Phase = step
			case "fenced":
				must(atomicColdJSON(fence, haPoolReservation{target, path, b.JobID}, 0600))
				continue
			case "capturing", "streaming":
				b.Phase, b.Expires = step, b.Started.Add(time.Minute)
			case "partial":
				b.Origins[0].SnapshotUUID = captureID
			case "complete":
				b.Origins[1].SnapshotUUID = recoveryIDs[1]
			case "cleanup_pending", "cleared":
				b.Cleared = step == "cleared"
				must(b.markCleanup(path))
				if retain && !b.Cleared {
					// Setenv on hegel.T lasts until the outer Go test ends.
					for _, key := range []string{"STATUS0", "STATUS1", "POOL_UUID"} {
						defer t.Setenv(key, os.Getenv(key))
					}
					candidate := recoveryReference(t, &b, d)
					ref = &candidate
					must(atomicColdJSON(refPath, ref, 0600))
				}
				continue
			case "unfenced":
				must(os.Remove(fence))
				continue
			case "removed":
				must(os.Remove(path))
				continue
			}
			must(atomicColdJSON(path, b, 0600))
		}
		present := 0
		switch steps[cut] {
		case "capturing":
			present = hegel.Draw(t, hegel.Integers(0, 1))
		case "partial":
			present = hegel.Draw(t, hegel.SampledFrom([]int{0, 1, 3}))
		case "complete", "streaming", "cleanup_pending":
			present = hegel.Draw(t, hegel.Integers(0, 3))
		}
		// lvcreate may have completed before its UUID reached the journal.
		unjournaled := steps[cut] == "capturing" && present == 1 || steps[cut] == "partial" && present == 3
		var saved []byte
		hashes := []string{strings.Repeat("a", 64), strings.Repeat("b", 64)}
		if retain {
			present = 3
			if steps[cut] == "removed" && hegel.Draw(t, hegel.Booleans()) {
				t.Event("ha-reference/confirmed")
				ref.IndexHashes = hashes
				must(atomicColdJSON(refPath, ref, 0600))
			} else {
				t.Event("ha-reference/candidate")
			}
			saved, err = os.ReadFile(refPath)
			must(err)
		} else {
			setRecoveryLVs(t, present)
		}
		lock, err := lockHADir(ctx, dir)
		must(err)
		defer lock.Close()
		if err := s.liveBackup(ctx, b.HALiveBackup, nil); !errors.Is(err, unix.EWOULDBLOCK) {
			t.Fatal("duplicate HA request bypassed resource lock")
		}
		must(lock.Close())
		pending := steps[cut] != "empty" && steps[cut] != "removed"
		stale := pending && hegel.Draw(t, hegel.Booleans())
		if stale {
			r.BootID = uuid.NewString()
			must(r.write(dir))
		}
		blocked := stale || unjournaled || !reboot && b.Phase == "capturing" && pending
		remaining := 0
		if blocked || retain {
			remaining = present
		}
		t.Event("ha-backup-lvs/" + strconv.Itoa(present) + "->" + strconv.Itoa(remaining))
		var evidence map[string]string
		if blocked {
			evidence = recoveryEvidence(t, path, fence)
		}
		for range hegel.Draw(t, hegel.Integers(2, limit)) {
			s = NewServer(nil, cfg)
			s.haRecoveryRegistry = registry
			err := s.recoverHABackups(ctx)
			if stale && err == nil {
				t.Fatal("recovered backup against another owner boot")
			}
			if unjournaled && err == nil {
				t.Fatal("recovered HA snapshot without journaled UUID")
			}
			if blocked && err == nil {
				t.Fatal("recovered live guest without thaw")
			}
			checkRecoveryRemovals(t, present&^remaining)
			mapped := remaining
			if retain {
				mapped = 0 // inactive reference LVs
				data, err := os.ReadFile(refPath)
				must(err)
				if !slices.Equal(saved, data) {
					t.Fatal("recovery changed reference receipt")
				}
				if !stale {
					got, err := s.readHAReference(dir, r)
					must(err)
					next := b.HALiveBackup
					next.JobID, next.ManifestID = uuid.NewString(), uuid.NewString()
					next.Delta = &HADeltaRequest{Parent: b.ManifestID, IndexHashes: hashes}
					if next.matchesParent(got) != (ref.IndexHashes != nil) {
						t.Fatal("wrong parent eligibility after recovery")
					}
				}
			}
			disk := haCaptureDisk{origin: blockClaim{Target: target}, receipt: &b.Origins[0]}
			volumes, inventoryErr := disk.inventory(ctx)
			must(inventoryErr)
			for i, o := range b.Origins {
				want := ""
				if remaining&(1<<i) != 0 {
					want = recoveryIDs[i]
				}
				if volumes[o.Snapshot].id != want || volumes[filepath.Base(d.lvs[i].Path)].id != o.UUID {
					t.Fatal("wrong HA recovery LV inventory", volumes)
				}
			}
			report, mapErr := haMapperReport(ctx)
			must(mapErr)
			if report != os.Getenv("MAPS"+strconv.Itoa(mapped)) {
				t.Fatal("wrong HA recovery mapper set", report)
			}
			if !blocked {
				must(err)
			}
			if !maps.Equal(recoveryEvidence(t, path, fence), evidence) {
				t.Fatal("unexpected HA recovery journal or fence after replay")
			}
		}
	}, opts...)
}
