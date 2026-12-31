package vmrunner

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/google/uuid"
	"srv/internal/storage"
)

func TestHAReservationStatusReceipts(t *testing.T) {
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	s := newColdFixture(t).s
	s.config.HA = testDRBD(t, 0).h
	s.config.HA.Data[0].Pool = "replica"
	s.config.HA.PortMin, s.config.HA.PortMax, s.config.HA.MinorMax = 7789, 7791, 5
	job := haCopyFixture()
	job.Action, job.Generation, job.OperationID = "precopy-reserve", 1, uuid.NewString()
	job.Set.RequestID, job.Set.ResourceID, job.Set.Topology = job.OperationID, uuid.NewString(), s.config.HA.Digest()
	job.Set.ConfigHash = receiptKey("config")
	job.PreCopy = &HAPreCopy{Direction: "enable", Version: 1}
	d := job.Disks[1]
	registry := blockRegistry{t.TempDir(), func(bool) (blockPolicy, blockClaims, error) {
		claims := blockClaims{d.Block.Token: {Name: job.Name, ID: d.ID, Block: d.Block, Identity: "dm/uuid:LVM-" + d.Block.Token, Target: "vg"}}
		return blockPolicy{Pools: map[string]string{"replica": "vg", "thin": "vg"}}, claims, nil
	}}
	installAdmissionLVM(t, registry.dir, 1048576, 80, 100, "")
	data := filepath.Dir(s.config.InstancesDir)
	diskPath, poolPath := storage.DiskReservationPath(data), poolHoldsPath(registry.dir)
	must(os.MkdirAll(filepath.Dir(diskPath), 0700))
	must(os.MkdirAll(s.haRoot(), 0700))
	root, err := lockHADir(ctx, s.haRoot())
	must(err)
	defer root.Close()
	unlock, err := s.lockName(job.Name)
	must(err)
	must(atomicColdJSON(s.preCopyPath(job.Name), preCopyJournal{Version: 1, Name: job.Name, Active: &job, Aborted: map[string]preCopyAbort{}}, 0600))
	unlock()
	q := job
	q.Action, q.PreCopy = "reserve", nil
	q.Set.Nodes[0] = HAPlacement{Port: 7789, Minors: []int{0, 1}}
	dir := filepath.Join(s.haRoot(), q.Set.ResourceID)
	r := haRecord{Request: q, Step: "reserved", RoundTarget: &haTargetState{Capacity: true}, BootID: receiptRequest(t).HostBootID}
	must(r.publishLocked(dir))
	q.Action, q.Set.Nodes = "reserve-status", job.Set.Nodes
	key := haSpaceKey(q.Set)
	syncDir := syncColdStateDir
	t.Cleanup(func() { syncColdStateDir = syncDir })
	failure := errors.New("directory sync after rename")
	failAt := registry.dir
	syncColdStateDir = func(path string) error {
		if path == failAt {
			return failure
		}
		return syncDir(path)
	}
	if err := s.updateRoundSpace(ctx, registry, 0, job, false); !errors.Is(err, failure) {
		t.Fatal("expected ambiguous pool publication", err)
	}
	s = NewServer(s.log, s.config)
	s.haRecoveryRegistry = registry
	status := func() error {
		t.Helper()
		before := recoveryEvidence(t, poolPath, diskPath)
		result, err := s.readHAReservation(ctx, 0, q, dir, &job)
		if !maps.Equal(before, recoveryEvidence(t, poolPath, diskPath)) {
			t.Fatal("status rewrote a hold")
		}
		if err == nil && !reflect.DeepEqual(result, r.result()) {
			t.Fatal("wrong placement", result)
		}
		return err
	}
	for _, path := range []string{dir, s.haRoot(), s.receiptDir(q.Name), filepath.Dir(diskPath)} {
		failAt = path
		if err := status(); !errors.Is(err, failure) {
			t.Fatal("confirmed despite failed sync", path, err)
		}
	}
	syncColdStateDir = syncDir
	must(status())
	must(status())
	holds, err := readPoolHolds(registry.dir)
	must(err)
	h := holds[key]
	for _, invalid := range []haPoolHolds{
		{},
		{key: {Pool: "other", Replica: h.Replica, Sources: h.Sources}},
		{key: {Pool: h.Pool, Replica: h.Replica - 1, Sources: h.Sources}},
		{key: {Pool: h.Pool, Replica: h.Replica, Sources: map[string]int64{}}},
	} {
		must(atomicColdJSON(poolPath, invalid, 0600))
		if status() == nil {
			t.Fatal("confirmed unmatched pool hold", invalid)
		}
	}
	must(atomicColdJSON(poolPath, holds, 0600))
	jobs, err := storage.ReadDiskReservations(data)
	must(err)
	for _, invalid := range []storage.DiskReservations{{}, {key: {"wrong-filesystem": 1}}} {
		must(atomicColdJSON(diskPath, invalid, 0644))
		if status() == nil {
			t.Fatal("confirmed unmatched disk hold", invalid)
		}
	}
	must(atomicColdJSON(diskPath, jobs, 0644))
	must(status())
	stale := r
	stale.BootID = uuid.NewString()
	must(stale.write(dir))
	if status() == nil {
		t.Fatal("confirmed reservation from a previous boot")
	}
}

func TestHAPreCopyStatusAfterSyncFailure(t *testing.T) {
	s, q := preCopyFixture(t, 1, "disable")
	old := syncColdStateDir
	t.Cleanup(func() { syncColdStateDir = old })
	failure := errors.New("name journal sync failed")
	syncColdStateDir = func(string) error { return failure }
	q.Action = "precopy-reserve"
	if _, err := s.applyHA(t.Context(), q); !errors.Is(err, failure) {
		t.Fatal(err)
	}
	s = NewServer(s.log, s.config)
	q.Action = "precopy-status"
	if _, err := s.applyHA(t.Context(), q); !errors.Is(err, failure) {
		t.Fatal("confirmed an unsynced reservation", err)
	}
	syncColdStateDir = old
	for range 2 {
		requirePreCopy(t, s, q, "reservation-confirmed")
	}
	// Stop between sealing the resource and replacing Active in the name journal.
	if err := s.sealDisable(1, q, preCopyAbort{AbortID: uuid.NewString(), Verified: receiptKey("verified")}); err != nil {
		t.Fatal(err)
	}
	s = NewServer(s.log, s.config)
	if _, err := s.applyHA(t.Context(), q); err == nil {
		t.Fatal("confirmed an already sealed disable")
	}
}
