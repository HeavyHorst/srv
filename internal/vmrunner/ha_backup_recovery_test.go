package vmrunner

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/bits"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestHABackupRecoveryRPC(t *testing.T) {
	d := testDRBD(t, 0)
	d.h.Data[0].Name = "owner"
	s := NewServer(nil, ServerConfig{JailerBaseDir: d.dir, HA: d.h, HAHost: "owner"})
	s.haMaintenance = true
	c := receiptHTTPClient(t, s.Handler())
	if err := c.RecoverHABackups(t.Context()); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(s.haRoot(), d.set.ResourceID)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "backup-v1.json")
	if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := c.RecoverHABackups(t.Context()); err == nil || !strings.Contains(err.Error(), d.set.ResourceID) {
			t.Fatal("missed corrupt journal outside SQLite", err)
		}
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "{" {
		t.Fatal("changed corrupt journal", err)
	}
}

var recoveryIDs = [...]string{captureID, "Snap02" + captureID[6:]}

func backupRecoveryFixture(t *testing.T) (*haBackupIntent, haDRBD, HARequest) {
	t.Helper()
	b, disks := captureLVMFixture(t, "thin")
	d := testDRBD(t, 0)
	d.h.Data[0].Name, d.h.Data[0].Pool = "owner", "fast"
	d.h.PortMin, d.h.PortMax, d.h.MinorMax = 7789, 7791, 5
	q := haCopyFixture()
	d.set.Sizes, d.set.Topology, d.set.ConfigHash = q.Set.Sizes, d.h.Digest(), strings.Repeat("a", 64)
	q.Set, q.Action, q.OperationID, q.Generation = d.set, "acquire", uuid.NewString(), 2
	for i, disk := range disks {
		token := "ha-" + q.Set.ResourceID + "-" + strconv.Itoa(i)
		t.Setenv("INVENTORY", strings.ReplaceAll(os.Getenv("INVENTORY"), disk.origin.Block.Token, token))
		t.Setenv("MAPS", strings.ReplaceAll(os.Getenv("MAPS"), strings.ReplaceAll(disk.origin.Block.Token, "-", "--"), strings.ReplaceAll(token, "-", "--")))
		d.lvs[i] = haLV{Path: "/dev/vg/srv-" + token, UUID: disk.receipt.UUID, Size: disk.origin.Block.SizeBytes}
		t.Setenv("STATUS"+strconv.Itoa(i), fmt.Sprintf("%s:%s:%s:srv-%s:%s,srv.%s:thin:Vri-a-tz--:0:67108864:", captureVG, recoveryIDs[i], disk.receipt.UUID, token, disk.receipt.Tag, disk.origin.SnapshotToken))
	}
	t.Setenv("INVENTORY", strings.ReplaceAll(os.Getenv("INVENTORY"), "srv.request.test", "srv.request."+q.Set.RequestID))
	// Keep the origin-only reports and build both single-snapshot reports
	// as well as the complete set. Each bit denotes one surviving LV.
	for mask := range 4 {
		rows := strings.Split(os.Getenv("INVENTORY"), "\n")
		maps := os.Getenv("MAPS")
		for i, o := range b.Origins {
			if mask&(1<<i) == 0 {
				continue
			}
			id := recoveryIDs[i]
			tags := o.Tag + ",srv." + disks[i].origin.SnapshotToken
			rows[i] += o.Snapshot
			rows = append(rows, fmt.Sprintf("%s:3:%s:%s:thin:67108864:Vri-a-tz--:%s:%s:", captureVG, o.Snapshot, id, o.UUID, tags))
			maps += "\nvg-" + strings.ReplaceAll(o.Snapshot, "-", "--") + ":LVM-" + o.VG + strings.ReplaceAll(id, "-", "") + ":L--r"
		}
		t.Setenv("INV"+strconv.Itoa(mask), strings.ReplaceAll(strings.Join(rows, "\n"), ":3:", ":"+strconv.Itoa(len(rows))+":"))
		t.Setenv("MAPS"+strconv.Itoa(mask), maps)
	}
	// Apply only the UUIDs actually selected by the fake lvremove. A single
	// removal must not make the other snapshot disappear from either report.
	prefix := `#!/bin/sh
mask=$PRESENT
if [ -f "$LOG" ]; then
    while read -r cmd; do
        case "$cmd" in
            *"lv_uuid=` + recoveryIDs[0] + ` "*) mask=$((mask & ~1));;
            *"lv_uuid=` + recoveryIDs[1] + ` "*) mask=$((mask & ~2));;
        esac
    done < "$LOG"
    case "$mask" in
        0) INVENTORY=$INV0; MAPS=$MAPS0;;
        1) INVENTORY=$INV1; MAPS=$MAPS1;;
        2) INVENTORY=$INV2; MAPS=$MAPS2;;
    esac
fi
case "$*" in
    *"vg/` + b.Origins[0].Snapshot + `") [ $((mask & 1)) != 0 ] || exit 5; STATUS=$STATUS0;;
    *"vg/` + b.Origins[1].Snapshot + `") [ $((mask & 2)) != 0 ] || exit 5; STATUS=$STATUS1;;
esac
case "$*" in
    *pool_lv_uuid,thin_id,lv_size*) echo "${STATUS%:67108864:}:` + capturePool + `:${THIN_ID:-7}:67108864"; exit;;
    info*uuid\ vg-thin-tpool) echo "$POOL_UUID-tpool"; exit;;
    info*uuid\ vg-thin_tmeta) echo "$META_UUID"; exit;;
    status*vg-thin-tpool) echo "0 1 thin-pool 1 10/100 10/100 ${HOLD:--} rw"; exit;;
esac
`
	for _, tool := range []string{"lvs", "dmsetup"} {
		file := filepath.Join(os.Getenv("PATH"), tool)
		script, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(prefix+string(script)), 0700); err != nil {
			t.Fatal(err)
		}
	}
	return b, d, q
}

func setRecoveryLVs(t testing.TB, mask int) {
	t.Helper()
	t.Setenv("LOG", filepath.Join(t.TempDir(), "log"))
	t.Setenv("PRESENT", strconv.Itoa(mask))
	t.Setenv("INVENTORY", os.Getenv("INV"+strconv.Itoa(mask)))
	t.Setenv("MAPS", os.Getenv("MAPS"+strconv.Itoa(mask)))
}

// A blocked recovery must preserve both files byte for byte, including
// the absence of a fence before reservation or after its release.
func recoveryEvidence(t testing.TB, journal, fence string) map[string]string {
	t.Helper()
	files := make(map[string]string)
	for _, path := range []string{journal, fence} {
		data, err := os.ReadFile(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		files[path] = string(data)
	}
	return files
}

func checkRecoveryRemovals(t testing.TB, removed int) string {
	t.Helper()
	data, err := os.ReadFile(os.Getenv("LOG"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	log := string(data)
	for i, id := range recoveryIDs {
		want := removed >> i & 1
		if strings.Count(log, "lv_uuid="+id+" ") != want {
			t.Fatalf("wrong HA snapshot removal count for %s: want %d, log %q", id, want, log)
		}
	}
	if strings.Count(log, "remove ") != bits.OnesCount(uint(removed)) || removed == 0 && log != "" {
		t.Fatalf("unexpected HA recovery commands: %q", log)
	}
	return log
}

func writeRecoveryOwner(s *Server, b *haBackupIntent, q HARequest, owner HALiveOwner, state string) error {
	b.Binding, b.Owner = q, owner
	b.SeriesID, b.ManifestID, b.StoreID = uuid.NewString(), uuid.NewString(), uuid.NewString()
	b.Started, b.ReserveBytes = time.Now().UTC().Add(-time.Hour), 42<<20
	if err := os.MkdirAll(s.receiptDir(q.Name), 0700); err != nil {
		return err
	}
	if err := atomicColdJSON(s.haFencePath(q.Name), q.fence(), 0600); err != nil {
		return err
	}
	return s.writeReceipt(startReceipt{StartResultRequest: StartResultRequest{q.Name, q.InstanceID, owner.RequestID, owner.BootID}, State: state, Digest: strings.Repeat("a", 64), PID: owner.PID, Ticks: owner.Ticks, HAResource: q.Set.ResourceID, HAGeneration: q.Generation})
}

func recoveryCheck(t *testing.T) func(error) {
	return func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
}

func recoveryReference(t testing.TB, b *haBackupIntent, d haDRBD) haReference {
	t.Helper()
	ref := haReference{}
	pool := "LVM-" + b.Origins[0].VG + strings.ReplaceAll(capturePool, "-", "")
	t.Setenv("POOL_UUID", pool)
	t.Setenv("META_UUID", "LVM-"+b.Origins[0].VG+strings.ReplaceAll(captureMeta, "-", ""))
	setRecoveryLVs(t, 3)
	t.Setenv("MAPS", os.Getenv("MAPS0"))
	t.Setenv("INVENTORY", strings.ReplaceAll(os.Getenv("INV3"), "Vri-a-tz--", inactiveHAThin))
	for i := range b.Origins {
		o := &b.Origins[i]
		o.SnapshotUUID = recoveryIDs[i]
		key := "STATUS" + strconv.Itoa(i)
		t.Setenv(key, strings.ReplaceAll(os.Getenv(key), "Vri-a-tz--", inactiveHAThin))
		ref.Disks = append(ref.Disks, backupRef{b.ManifestID, strings.TrimPrefix(o.Snapshot, "srv-"), "dm/uuid:LVM-" + o.VG + strings.ReplaceAll(o.SnapshotUUID, "-", ""), pool, d.lvs[i].Size, 7})
	}
	ref.Backup = *b
	return ref
}

func TestHAReferenceRecovery(t *testing.T) {
	b, d, q := backupRecoveryFixture(t)
	s := NewServer(nil, ServerConfig{JailerBaseDir: d.dir, HA: d.h, HAHost: "owner"})
	must := recoveryCheck(t)
	boot, err := hostBootID()
	must(err)
	owner, err := ObserveHALiveOwner(uuid.NewString(), boot, os.Getpid())
	must(err)
	must(writeRecoveryOwner(s, b, q, owner, "started"))
	dir := filepath.Join(s.haRoot(), q.Set.ResourceID)
	must(os.MkdirAll(dir, 0700))
	r := haRecord{Request: q, BootID: boot, Step: "owned", LVs: d.lvs}
	must(r.write(dir))
	registry := blockRegistry{t.TempDir(), func(bool) (blockPolicy, blockClaims, error) {
		return blockPolicy{Pools: map[string]string{"fast": "vg/thin"}}, blockClaims{}, nil
	}}
	s.haRecoveryRegistry = registry
	b.Phase, b.Expires = "cleanup_pending", time.Now().UTC()
	ref := recoveryReference(t, b, d)
	path := filepath.Join(dir, haReferenceFile)
	must(atomicColdJSON(path, ref, 0600))
	journal := filepath.Join(dir, "backup-v1.json")
	f := haPoolReservation{"vg/thin", journal, b.JobID}
	must(atomicColdJSON(haPoolFence(registry.dir, f.Target), f, 0600))
	must(atomicColdJSON(journal, b, 0600))
	ctx := t.Context()
	client := receiptHTTPClient(t, s.Handler())
	must(client.RecoverHABackups(ctx))
	if len(recoveryEvidence(t, journal, haPoolFence(registry.dir, f.Target))) != 0 {
		t.Fatal("capture not released")
	}
	must(s.checkHAReference(ctx, dir, r))
	t.Run("comparison", func(t *testing.T) {
		defer func() { must(atomicColdJSON(path, ref, 0600)) }()
		testHAReferencePair(t, s, r, d, dir, ref)
	})
	t.Run("stale capture", func(t *testing.T) {
		before := recoveryEvidence(t, path, journal)
		stale := b.HALiveBackup
		stale.Binding.Generation--
		err := s.liveBackup(ctx, stale, nil)
		if err == nil || !strings.Contains(err.Error(), "ownership not confirmed") || !maps.Equal(before, recoveryEvidence(t, path, journal)) {
			t.Fatal("stale request must preserve the current reference", err)
		}
		checkRecoveryRemovals(t, 0)
	})
	t.Run("owner replay", func(t *testing.T) {
		must := recoveryCheck(t)
		old := inspectHAReplay
		defer func() { inspectHAReplay = old }()
		inspectHAReplay = func(ctx context.Context, r haRecord, d haDRBD, phase string) error {
			if phase != "synced" || d.reference == nil {
				t.Fatal("replay lost the permitted snapshot set")
			}
			return s.checkHAReference(ctx, d.dir, r)
		}
		d := d
		d.dir = dir
		defer func() { must(atomicColdJSON(path, ref, 0600)) }()
		for _, action := range []string{"acquire", "recover-owner"} {
			record, saved := r, ref
			record.Request.Action = action
			saved.Backup.Binding = record.Request
			phase := record.replayPhase(record.Request, d.node)
			must(atomicColdJSON(path, saved, 0600))
			must(s.verifyHAReplay(ctx, record, d, phase, preCopyJournal{}))
			saved.Backup.Binding.Generation++
			must(atomicColdJSON(path, saved, 0600))
			if s.verifyHAReplay(ctx, record, d, phase, preCopyJournal{}) == nil {
				t.Fatal("replayed with another generation's reference")
			}
		}
		checkRecoveryRemovals(t, 0)
	})
	t.Run("inventory", func(t *testing.T) {
		must := recoveryCheck(t)
		id := q.Set.ResourceID
		resources := []HAResource{{Name: d.name()}}
		unknown := func(ctx context.Context) {
			t.Helper()
			obs := s.observeHAReceipts(ctx, resources)[id]
			if !obs.ReferenceUnknown || obs.BackupCleanup || obs.BackupBlocked {
				t.Fatalf("unavailable inventory reported as cleanup: %+v", obs)
			}
		}
		lock, err := lockHADir(ctx, registry.dir)
		must(err)
		unknown(ctx)
		must(lock.Close())
		tools := t.TempDir()
		t.Setenv("PATH", tools+":"+os.Getenv("PATH"))
		lvs := filepath.Join(tools, "lvs")
		must(os.WriteFile(lvs, []byte("#!/bin/sh\nexec /bin/sleep 8\n"), 0700))
		short, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
		defer cancel()
		start := time.Now()
		unknown(short)
		if short.Err() == nil || time.Since(start) > time.Second {
			t.Fatal("inventory did not respect request deadline")
		}
		t.Setenv("SCANS", filepath.Join(tools, "scans"))
		must(os.WriteFile(lvs, []byte("#!/bin/sh\necho scan >>\"$SCANS\"\necho \"$INVENTORY\" | /bin/sed 's/$/:"+capturePool+":7/'\n"), 0700))
		other := uuid.NewString()
		otherDir := filepath.Join(s.haRoot(), other)
		must(os.MkdirAll(otherDir, 0700))
		bad := r
		bad.Request.Set.ResourceID = other
		must(bad.write(otherDir))
		must(os.WriteFile(filepath.Join(otherDir, haReferenceFile), []byte("{"), 0600))
		obs := s.observeHAReceipts(ctx, append(resources, HAResource{Name: "srv-" + other}))
		scans, err := os.ReadFile(os.Getenv("SCANS"))
		if err != nil || string(scans) != "scan\n" || obs[id].ReferenceUnknown || obs[id].BackupBlocked || !obs[other].BackupCleanup {
			t.Fatalf("shared report: %q %v %+v", scans, err, obs)
		}
		must(os.RemoveAll(otherDir))
	})
	t.Run("confirmation", func(t *testing.T) {
		must := recoveryCheck(t)
		defer func() { must(atomicColdJSON(path, ref, 0600)) }()
		hashes := []string{strings.Repeat("a", 64), strings.Repeat("b", 64)}
		reject := func(backup HALiveBackup, indexes []string) {
			t.Helper()
			before := recoveryEvidence(t, path, journal)
			err := client.ConfirmHAReference(ctx, backup, indexes)
			if err == nil || !strings.Contains(err.Error(), "HA confirmation does not match candidate") {
				t.Fatal("confirmation bypassed candidate binding", err)
			}
			if !maps.Equal(before, recoveryEvidence(t, path, journal)) {
				t.Fatal("rejected confirmation changed reference")
			}
		}
		for _, field := range []string{"store", "job", "manifest"} {
			other := b.HALiveBackup
			switch field {
			case "store":
				other.StoreID = uuid.NewString()
			case "job":
				other.JobID = uuid.NewString()
			case "manifest":
				other.ManifestID = uuid.NewString()
			}
			reject(other, hashes)
		}
		// The persisted state after a successful confirmation whose reply
		// was lost. Reopening the runner must not rebind the disks or owner.
		next := b.HALiveBackup
		next.JobID, next.ManifestID = uuid.NewString(), uuid.NewString()
		next.Delta = &HADeltaRequest{Parent: b.ManifestID, IndexHashes: hashes, FullReadAt: []int64{b.Started.Unix(), b.Started.Unix()}}
		if next.matchesParent(&ref) {
			t.Fatal("unconfirmed candidate eligible as parent")
		}
		ownership := recoveryEvidence(t, filepath.Join(dir, "record.json"), s.haFencePath(q.Name))
		// Positive RPCs require a real DRBD owner. Seed its durable result
		// here, without treating a failed ownership check as confirmation.
		confirmed := ref
		confirmed.IndexHashes = hashes
		must(atomicColdJSON(path, confirmed, 0600))
		reject(b.HALiveBackup, []string{hashes[1], hashes[0]})
		for range 2 {
			restarted := NewServer(nil, s.config)
			restarted.haRecoveryRegistry = registry
			must(restarted.recoverHABackups(ctx))
			got, err := restarted.readHAReference(dir, r)
			must(err)
			if got == nil || !slices.Equal(got.IndexHashes, hashes) || !next.matchesParent(got) {
				t.Fatal("recovery lost confirmed parent or disk order")
			}
			guest, err := restarted.activeReceipt(q.Name)
			must(err)
			if !owner.matches(guest, q, boot) || !maps.Equal(ownership, recoveryEvidence(t, filepath.Join(dir, "record.json"), restarted.haFencePath(q.Name))) {
				t.Fatal("recovery changed HA ownership")
			}
			must(restarted.checkHAReference(ctx, dir, r))
			checkRecoveryRemovals(t, 0)
		}
	})
	if got, err := s.readHAReference(dir, r); err != nil || got == nil || got.IndexHashes != nil {
		t.Fatal("lost or promoted candidate", err)
	}
	s.reapHAReferences(ctx)
	t.Setenv("DATA", "91")
	lock, err := lockHADir(ctx, dir)
	must(err)
	s.reapHAReferences(ctx)
	must(lock.Close())
	for _, key := range []string{"THIN_ID", "HOLD"} {
		t.Setenv(key, "42")
		if s.dropHAReference(ctx, dir, false) == nil {
			t.Fatal("unsafe removal", key)
		}
		t.Setenv(key, "")
	}
	checkRecoveryRemovals(t, 0)
	// Simulate a crash after only the second disk was removed. Once the
	// removal decision is durable, retry even after pressure subsides.
	s.reapHAReferences(ctx)
	checkRecoveryRemovals(t, 2)
	if got, err := s.readHAReference(dir, r); err != nil || got == nil || !got.Removing {
		t.Fatal("lost removal intent", err)
	}
	t.Setenv("DATA", "20")
	t.Setenv("MAPS1", os.Getenv("MAPS0"))
	t.Setenv("INV1", strings.ReplaceAll(os.Getenv("INV1"), "Vri-a-tz--", inactiveHAThin))
	s.reapHAReferences(ctx)
	checkRecoveryRemovals(t, 3)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("reference left after pressure", err)
	}
	// A crash after the last lvremove can leave just the removal receipt.
	setRecoveryLVs(t, 0)
	ref.Removing = true
	must(atomicColdJSON(path, ref, 0600))
	s.reapHAReferences(ctx)
	checkRecoveryRemovals(t, 0)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("completed removal still pending", err)
	}
}

func testHAReferencePair(t *testing.T, s *Server, r haRecord, d haDRBD, dir string, ref haReference) {
	t.Helper()
	must := recoveryCheck(t)
	ctx := withPoolPolicy(t.Context(), blockPolicy{Pools: map[string]string{"fast": "vg/thin"}})
	ref.IndexHashes = []string{strings.Repeat("a", 64), strings.Repeat("b", 64)}
	b := haBackupIntent{HALiveBackup: ref.Backup.HALiveBackup, Phase: "streaming", ReferenceJob: ref.Backup.JobID, Expires: time.Now().UTC(), keepReference: true}
	b.JobID, b.ManifestID = uuid.NewString(), uuid.NewString()
	b.Delta = &HADeltaRequest{Parent: ref.Backup.ManifestID, IndexHashes: ref.IndexHashes, FullReadAt: []int64{1, 1}}
	if !b.matchesParent(&ref) {
		t.Fatal("confirmed parent rejected")
	}
	t.Run("removing", func(t *testing.T) {
		pending := ref
		pending.Removing = true
		if b.matchesParent(&pending) {
			t.Fatal("accepted parent pending removal")
		}
	})
	for _, change := range []func(*HALiveBackup){
		func(q *HALiveBackup) { q.JobID = ref.Backup.JobID },
		func(q *HALiveBackup) { q.ManifestID = ref.Backup.ManifestID },
		func(q *HALiveBackup) { q.StoreID = uuid.NewString() },
		func(q *HALiveBackup) { q.SeriesID = uuid.NewString() },
		func(q *HALiveBackup) { q.Owner.Ticks++ },
		func(q *HALiveBackup) { q.Binding.Generation++ },
		func(q *HALiveBackup) { q.Delta.Parent = uuid.NewString() },
		func(q *HALiveBackup) { q.Delta.IndexHashes = []string{ref.IndexHashes[1], ref.IndexHashes[0]} },
	} {
		q, delta := b.HALiveBackup, *b.Delta
		q.Delta = &delta
		change(&q)
		if q.matchesParent(&ref) {
			t.Fatal("accepted mismatched parent")
		}
	}
	d.dir, b.guard = dir, &d
	path := filepath.Join(dir, haReferenceFile)
	f := haPoolReservation{"vg/thin", filepath.Join(dir, "backup-v1.json"), b.JobID}
	fence := haPoolFence(s.haRecoveryRegistry.dir, f.Target)
	// Inventory bits 0/1 are old LVs, 2/3 are new LVs. Recompute the
	// surviving set from the exact UUIDs in every removal command.
	script := "#!/bin/sh\nmask=$PRESENT\nif [ -f \"$LOG\" ]; then while read -r line; do case \"$line\" in\n"
	for i, o := range ref.Backup.Origins {
		b.addOrigin(i, o.VG, o.UUID)
		b.Origins[i].SnapshotUUID = "Next" + o.SnapshotUUID[4:]
		for bit, snap := range map[int]haBackupOrigin{i: o, i + 2: b.Origins[i]} {
			script += fmt.Sprintf("*'lv_uuid=%s '*) mask=$((mask & ~%d));;\n", snap.SnapshotUUID, 1<<bit)
		}
	}
	script += `esac; done < "$LOG"; fi
case "$*" in
*vg_uuid,lv_count*) eval "echo \"\$PAIR$mask\""; exit;;
info*name,uuid,attr) eval "echo \"\$MAPS$((mask >> 2))\""; exit;;
message*reserve_metadata_snap) echo reserve >> "$LOG.metadata"; echo 74 > "$LOG.root"; exit;;
message*release_metadata_snap)
    echo release >> "$LOG.metadata"
    if [ "$CASE" = crash ]; then
        echo release >> "$LOG"
    else
        read pid < "$LOG.pid" || exit 1
        if kill -0 "$pid" 2>/dev/null || [ "$CASE" = release ]; then exit 1; fi
    fi
    echo - > "$LOG.root"; exit;;
status*vg-thin-tpool) if [ -f "$LOG.root" ]; then read HOLD < "$LOG.root"; fi;;
*lv_metadata_size*) if [ -f "$LOG.pressure" ]; then DATA=60; fi;;
esac
`
	must(os.WriteFile(filepath.Join(os.Getenv("PATH"), "thin_delta"), []byte(`#!/bin/sh
echo $$ > "$LOG.pid"
case "$CASE" in
    blocked) : > "$LOG.pressure"; exec /bin/sleep 8;;
    pressure) : > "$LOG.pressure";;
    unsupported) echo unknown; exit;;
esac
echo '<superblock uuid="" time="0" transaction="2" data_block_size="128" nr_data_blocks="1024">'
echo "<diff left=\"$3\" right=\"$5\">"
if [ "$5" = 8 ]; then echo '<left_only begin="1" length="1"/>'; fi
echo '</diff>'
echo '</superblock>'
`), 0700))
	swap := strings.NewReplacer(ref.Backup.JobID, b.JobID, "Snap0", "Next0",
		strings.ReplaceAll(ref.Backup.JobID, "-", "--"), strings.ReplaceAll(b.JobID, "-", "--"))
	for mask := range 16 {
		rows := strings.Split(os.Getenv("INV0"), "\n")
		for i, o := range ref.Backup.Origins {
			var names []string
			row := strings.Split(os.Getenv("INV3"), "\n")[3+i]
			if mask&(1<<i) != 0 {
				names = append(names, o.Snapshot)
				rows = append(rows, strings.ReplaceAll(row, "Vri-a-tz--", inactiveHAThin))
			}
			if mask&(4<<i) != 0 {
				names = append(names, b.Origins[i].Snapshot)
				rows = append(rows, swap.Replace(row))
			}
			rows[i] += strings.Join(names, ",")
		}
		for i := range rows {
			fields := strings.Split(rows[i], ":")
			fields[1] = strconv.Itoa(len(rows))
			rows[i] = strings.Join(fields, ":")
		}
		t.Setenv("PAIR"+strconv.Itoa(mask), strings.Join(rows, "\n"))
	}
	for i := range 4 {
		key := "MAPS" + strconv.Itoa(i)
		t.Setenv(key, swap.Replace(os.Getenv(key)))
	}
	for i, o := range b.Origins {
		status := swap.Replace(strings.ReplaceAll(os.Getenv("STATUS"+strconv.Itoa(i)), inactiveHAThin, "Vri-a-tz--"))
		script += fmt.Sprintf("case \"$*\" in *pool_lv_uuid,thin_id,lv_size*vg/%s) echo '%s:%s:%d:67108864'; exit;; *vg/%s) echo '%s'; exit;; esac\n", o.Snapshot, strings.TrimSuffix(status, ":67108864:"), capturePool, 8+i, o.Snapshot, status)
	}
	for _, tool := range []string{"lvs", "dmsetup"} {
		file := filepath.Join(os.Getenv("PATH"), tool)
		original, err := os.ReadFile(file)
		must(err)
		t.Cleanup(func() { must(os.WriteFile(file, original, 0700)) })
		must(os.WriteFile(file, []byte(script+string(original)), 0700))
	}
	// The 512 MiB pool at 20% usage can cover the origins and a full
	// rewrite, but not another 128 MiB of retained snapshots as well.
	t.Run("reserve fallback before freeze", func(t *testing.T) {
		must := recoveryCheck(t)
		t.Setenv("LOG", filepath.Join(t.TempDir(), "log"))
		t.Setenv("PRESENT", "3")
		must(atomicColdJSON(path, ref, 0600))
		defer os.Remove(f.Journal)
		cut := b
		cut.Phase, cut.Expires, cut.Origins = "reserved", time.Time{}, slices.Clone(b.Origins)
		for i := range cut.Origins {
			cut.Origins[i].SnapshotUUID = ""
		}
		guard := d
		guard.live, guard.reference, cut.guard = true, &ref, &guard
		must(atomicColdJSON(f.Journal, cut, 0600))
		admitted := false
		must(s.haRecoveryRegistry.withHACapacity(ctx, s.haRoot(), &cut, func(context.Context, func(context.Context) ([]pinnedSnapshot, error)) error {
			admitted = cut.ReferenceJob == "" && cut.keepReference
			return nil
		}))
		if !admitted {
			t.Fatal("did not admit a fresh full baseline")
		}
		checkRecoveryRemovals(t, 3)
	})
	for _, tc := range []struct {
		name     string
		mask     int
		removing bool
		want     int
	}{
		{"both", 15, false, 2}, {"partial cut", 7, false, 1}, {"partial parent", 13, true, 3},
		{"both partial", 5, true, 2}, {"parent gone", 12, true, 2}, {"cut gone", 3, false, 0},
		{"missing parent", 13, false, -1}, {"held metadata", 15, false, -1}, {"foreign", 15, false, -1},
		{"wrong old UUID", 15, true, -1}, {"wrong new UUID", 15, true, -1},
		{"owned metadata", 15, false, 2}, {"ambiguous metadata", 15, false, -1},
		{"prepare", 15, false, 2}, {"delta", 15, false, 2}, {"unsupported", 15, false, 2},
		{"blocked", 15, false, 2}, {"pressure", 15, false, 2}, {"release", 15, false, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			must := recoveryCheck(t)
			defer os.Remove(fence)
			defer os.Remove(f.Journal)
			t.Setenv("LOG", filepath.Join(t.TempDir(), "log"))
			t.Setenv("PRESENT", strconv.Itoa(tc.mask))
			ref.Removing = tc.removing
			must(atomicColdJSON(path, ref, 0600))
			must(atomicColdJSON(fence, f, 0600))
			must(atomicColdJSON(f.Journal, b, 0600))
			pool := thinPool{uuid: os.Getenv("POOL_UUID"), mapper: "vg-thin", metadataUUID: os.Getenv("META_UUID")}
			reservation := pool.reservationPath(s.haRecoveryRegistry.dir)
			switch tc.name {
			case "owned metadata", "ambiguous metadata":
				t.Setenv("CASE", "crash")
				t.Setenv("HOLD", "74")
				owned, err := pool.reservation(ctx)
				must(err)
				if tc.name == "ambiguous metadata" {
					owned.Root = "-"
				}
				must(atomicColdJSON(reservation, owned, 0600))
				defer os.Remove(reservation)
			case "held metadata":
				t.Setenv("HOLD", "74")
			case "foreign":
				t.Setenv("PAIR15", strings.Replace(os.Getenv("PAIR15"), ",srv-backup-", ",foreign,srv-backup-", 1))
			case "wrong old UUID", "wrong new UUID":
				id := ref.Backup.Origins[0].SnapshotUUID
				if tc.name == "wrong new UUID" {
					id = b.Origins[0].SnapshotUUID
				}
				t.Setenv("PAIR15", strings.Replace(os.Getenv("PAIR15"), id, "Else"+id[4:], 1))
			case "prepare", "delta", "unsupported", "blocked", "pressure", "release":
				t.Setenv("CASE", tc.name)
				if tc.name != "prepare" {
					now := time.Now().Unix()
					b.Delta.FullReadAt = []int64{now, now}
				}
				var err error
				b.disks, err = b.bindReplicas(s.haRecoveryRegistry.dir, blockPolicy{Pools: map[string]string{"fast": f.Target}}, blockClaims{}, "fast", r.LVs)
				must(err)
				parent, err := s.readHAReference(dir, r)
				must(err)
				b.disks[0].parent, b.disks[0].reserve = &haParentCut{ref: parent}, 16<<20
				b.disks[0].pool, err = b.disks[0].origin.readBackupPool(ctx)
				must(err)
				must(checkHACapacity(ctx, s.haRoot(), d.set, b.disks))
				before := b.disks[0].remaining
				if tc.name == "blocked" || tc.name == "pressure" || tc.name == "release" {
					start := time.Now()
					err := monitorHACapture(ctx, httptest.NewRecorder(), func(ctx context.Context) error {
						return checkHACapacity(ctx, s.haRoot(), d.set, b.disks)
					}, func(ctx context.Context) error {
						_, err := s.prepareHADelta(ctx, &b, time.Now())
						return err
					})
					if tc.name == "release" {
						if err == nil || !strings.Contains(err.Error(), "cannot confirm metadata snapshot release") {
							t.Fatal(err)
						}
					} else if !errors.Is(err, errHAReserve) || time.Since(start) >= 7*time.Second {
						t.Fatalf("reserve loss did not stop comparison after %s: %v", time.Since(start), err)
					} else {
						// A blocked reader stops on the first disk. Pressure can
						// surface after both comparisons. Check before recovery.
						ops, err := os.ReadFile(os.Getenv("LOG") + ".metadata")
						must(err)
						hold, err := pool.reservation(ctx)
						must(err)
						_, err = os.Stat(reservation)
						const pair = "reserve\nrelease\n"
						paired := string(ops) == pair || tc.name == "pressure" && string(ops) == pair+pair
						if !paired || hold.Root != "-" || !os.IsNotExist(err) {
							t.Fatalf("metadata not released before recovery: %q, root %s, receipt: %v", ops, hold.Root, err)
						}
					}
					checkRecoveryRemovals(t, 0)
					break
				}
				stop, monitor := make(chan struct{}), make(chan error, 1)
				go func() {
					for {
						select {
						case <-stop:
							monitor <- nil
							return
						default:
							if err := checkHACapacity(ctx, s.haRoot(), d.set, b.disks); err != nil {
								monitor <- err
								return
							}
						}
					}
				}()
				plans, err := s.prepareHADelta(ctx, &b, time.Now())
				close(stop)
				must(errors.Join(err, <-monitor))
				if len(plans) != 2 || !b.disks[0].parent.gone.Load() {
					t.Fatal("parent not released", plans)
				}
				if tc.name == "delta" {
					if plans[0].mode != "delta" || !slices.Equal(plans[0].ranges, []backupRange{{0, 4 << 20}}) || plans[1].mode != "delta" || len(plans[1].ranges) != 0 {
						t.Fatal("incorrect discard or empty delta", plans)
					}
				} else if plans[0].mode != "base" || plans[1].mode != "base" {
					t.Fatal("expected full scan", plans)
				}
				must(checkHACapacity(ctx, s.haRoot(), d.set, b.disks))
				if b.disks[0].remaining-before != 128<<20 {
					t.Fatal("parent LVs not charged during comparison")
				}
				checkRecoveryRemovals(t, 3)
				for range 2 {
					must(s.recoverHABackups(ctx))
				}
				log, err := os.ReadFile(os.Getenv("LOG"))
				must(err)
				for _, o := range append(slices.Clone(b.Origins), ref.Backup.Origins...) {
					if strings.Count(string(log), "lv_uuid="+o.SnapshotUUID+" ") != 1 {
						t.Fatal("expected exactly one removal per snapshot after parent unlink", string(log))
					}
				}
				return
			}
			for range 2 {
				err := s.recoverHABackups(ctx)
				if (err != nil) != (tc.want < 0) {
					t.Fatal("unexpected recovery result", err)
				}
			}
			log, _ := os.ReadFile(os.Getenv("LOG"))
			if tc.name == "release" {
				ops, err := os.ReadFile(os.Getenv("LOG") + ".metadata")
				must(err)
				if string(ops) != "reserve\nrelease\n" {
					t.Fatalf("recovery retried an unconfirmed release: %q", ops)
				}
			}
			if tc.name == "held metadata" || tc.name == "ambiguous metadata" {
				if _, err := os.Stat(os.Getenv("LOG") + ".metadata"); !os.IsNotExist(err) {
					t.Fatal("attempted to change unowned metadata", err)
				}
			}
			if os.Getenv("CASE") == "crash" {
				_, err := os.Stat(reservation)
				if tc.want > 0 {
					if !os.IsNotExist(err) || !strings.HasPrefix(string(log), "release\n") || strings.Count(string(log), "release\n") != 1 {
						t.Fatal("expected one release before removal", err, string(log))
					}
				} else if err != nil || len(log) != 0 {
					t.Fatal("ambiguous reservation changed", err, string(log))
				}
			}
			if strings.Count(string(log), "remove ") != max(tc.want, 0) || !tc.removing && strings.Contains(string(log), "lv_uuid=Snap") {
				t.Fatal("wrong removals", string(log))
			}
			if _, err := os.Stat(path); os.IsNotExist(err) != (tc.removing && tc.want >= 0) {
				t.Fatal("unexpected parent state", err)
			}
		})
	}
}

func TestHABackupReconcile(t *testing.T) {
	for _, mode := range []string{"previous-boot", "streaming", "streaming-window", "dead", "live", "reader", "foreign", "mapper", "uuid-missing", "claimed", "fence", "journal", "start-fence", "locked", "removed", "cleared", "reserved",
		"foreign-second", "unjournaled-second", "removed-mapper",
		"inactive", "inactive-name", "inactive-id", "inactive-reader", "inactive-claim", "inactive-tag", "inactive-uuid", "inactive-write", "inactive-status", "inactive-no-skip", "inactive-size", "stop", "resolved", "replay", "stale-stop"} {
		t.Run(mode, func(t *testing.T) {
			b, d, q := backupRecoveryFixture(t)
			s := NewServer(nil, ServerConfig{JailerBaseDir: d.dir, HA: d.h, HAHost: "owner"})
			if mode == "stop" || mode == "resolved" {
				s, _, _ = newRunnerShutdownTestServer(t)
				s.config.HA, s.config.HAHost = d.h, "owner"
			}
			must := recoveryCheck(t)
			dir := filepath.Join(s.haRoot(), q.Set.ResourceID)
			must(os.MkdirAll(dir, 0700))
			boot, err := hostBootID()
			must(err)
			pid := os.Getpid()
			if mode == "stop" {
				pid, _ = startReceiptSocketProcess(t, s.config, q.Name)
			}
			owner, err := ObserveHALiveOwner(uuid.NewString(), boot, pid)
			must(err)
			inactive := strings.HasPrefix(mode, "inactive")
			if mode == "previous-boot" || mode == "unjournaled-second" || inactive {
				owner.BootID = uuid.NewString()
			}
			if mode == "dead" || mode == "resolved" || mode == "replay" {
				owner.Ticks++ // PID reused
			}
			state := "started"
			if mode == "replay" {
				state = "closed"
			}
			must(writeRecoveryOwner(s, b, q, owner, state))
			b.Expires = time.Now().UTC().Add(-time.Minute)
			b.Phase = "cleanup_pending"
			b.Origins[0].SnapshotUUID = captureID
			present := 1
			switch mode {
			case "previous-boot", "live", "dead", "stop", "resolved", "replay", "inactive":
				b.Phase = "capturing"
			case "unjournaled-second":
				b.Phase, present = "capturing", 3
			case "foreign-second":
				b.Origins[1].SnapshotUUID, present = recoveryIDs[1], 3
			case "streaming", "streaming-window":
				b.Phase = "streaming"
				if mode == "streaming-window" {
					// Losing the runner ends the stream even with time left.
					b.Window = &HAReadWindow{MeasuredBPS: 256 << 20, Duration: 86 * time.Minute}
					b.Expires = time.Now().UTC().Add(time.Hour)
				}
				b.Origins[1].SnapshotUUID = recoveryIDs[1]
			case "removed", "removed-mapper":
				present = 0
			case "cleared":
				b.Cleared, present = true, 0
			case "reserved":
				present = 0
				b.Phase, b.Expires, b.Origins[0].SnapshotUUID = "reserved", time.Time{}, ""
			case "uuid-missing":
				b.Origins[0].SnapshotUUID = ""
			case "start-fence":
				must(os.Remove(s.haFencePath(q.Name)))
			}
			r := haRecord{Request: q, BootID: owner.BootID, Step: "owned", LVs: d.lvs}
			if mode == "journal" {
				r.Request.Generation++
			}
			must(r.write(dir))
			path := filepath.Join(dir, "backup-v1.json")
			must(atomicColdJSON(path, b, 0600))
			obs := s.observeHAReceipts(t.Context(), []HAResource{{Name: "srv-" + q.Set.ResourceID}})[q.Set.ResourceID]
			if obs.BackupPhase != b.Phase || obs.BackupStarted != b.Started || obs.BackupReserveBytes != b.ReserveBytes || obs.BackupCleanup != (mode != "reserved") {
				t.Fatal(obs)
			}
			const target = "vg/thin"
			claims := blockClaims{}
			registry := blockRegistry{t.TempDir(), func(bool) (blockPolicy, blockClaims, error) {
				return blockPolicy{Pools: map[string]string{"fast": target}}, claims, nil
			}}
			s.haRecoveryRegistry = registry
			f := haPoolReservation{target, path, b.JobID}
			if mode == "fence" {
				f.JobID = uuid.NewString()
			}
			if mode != "cleared" {
				must(atomicColdJSON(haPoolFence(registry.dir, target), f, 0600))
				if unmatchedHAFence(registry.dir, path) == nil || unmatchedHAFence(registry.dir, "other") != nil {
					t.Fatal("wrong pool fence scope")
				}
			}
			o := b.Origins[0]
			id := "LVM-" + o.VG + strings.ReplaceAll(captureID, "-", "")
			if mode == "claimed" || mode == "inactive-claim" {
				claims["other"] = blockClaim{Name: "other", Identity: "dm/uuid:" + id}
			}
			setRecoveryLVs(t, present)
			switch mode {
			case "mapper":
				t.Setenv("MAPS", strings.Replace(os.Getenv("MAPS"), id, id+"-foreign", 1))
			case "removed-mapper":
				t.Setenv("MAPS", os.Getenv("MAPS")+"\nrenamed:"+id+"-cow:L--w")
			case "foreign-second":
				t.Setenv("STATUS1", strings.Replace(os.Getenv("STATUS1"), recoveryIDs[1], "Snap03"+captureID[6:], 1))
			}
			inv := os.Getenv("INVENTORY")
			if mode == "reader" {
				inv = strings.Replace(inv, "Vri-a-tz--", "Vri-aotz--", 1)
			}
			if mode == "foreign" {
				inv = strings.Replace(inv, captureID, "Snap03"+captureID[6:], 1)
			}
			if inactive {
				maps, attr := os.Getenv("MAPS0"), "Vri---tz-k"
				status := os.Getenv("STATUS0")
				switch mode {
				case "inactive-name":
					maps += "\nvg-" + strings.ReplaceAll(o.Snapshot, "-", "--") + ":foreign:L--r"
				case "inactive-id":
					maps += "\nrenamed:" + id + ":L--r"
				case "inactive-reader":
					attr = "Vri--otz-k"
				case "inactive-write":
					attr = "Vwi---tz-k"
				case "inactive-no-skip":
					attr = "Vri---tz--"
				case "inactive-size":
					inv = strings.Replace(inv, ":67108864:Vri-", ":512:Vri-", 1)
				case "inactive-tag":
					status = strings.Replace(status, o.Tag, "foreign", 1)
				case "inactive-uuid":
					status = strings.Replace(status, captureID, "Snap03"+captureID[6:], 1)
				}
				inv = strings.Replace(inv, "Vri-a-tz--", attr, 1)
				if mode != "inactive-status" {
					status = strings.Replace(status, "Vri-a-tz--:0:", attr+"::", 1)
				}
				t.Setenv("MAPS", maps)
				t.Setenv("STATUS0", status)
			}
			t.Setenv("INVENTORY", inv)
			ctx := t.Context()
			lock, err := lockHADir(ctx, dir)
			must(err)
			defer lock.Close()
			if mode == "locked" {
				unlock, err := s.lockName(q.Name)
				must(err)
				defer unlock()
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, 50*time.Millisecond)
				defer cancel()
			}
			if mode == "stop" || mode == "resolved" || mode == "replay" {
				// A real managed stop (or an already exited guest discovered
				// via /start-result) must reply even behind the resource lock.
				ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
				defer cancel()
				c := receiptHTTPClient(t, s.Handler())
				attempt := StartResultRequest{q.Name, q.InstanceID, owner.RequestID, owner.BootID}
				if mode == "stop" {
					if err := s.reconcileBackup(ctx, dir, nil); err == nil || !strings.Contains(err.Error(), "thaw unconfirmed") {
						t.Fatal("live guest not fenced", err)
					}
				}
				if mode != "resolved" {
					must(c.StopInstanceVM(ctx, StopRequest{Name: q.Name, InstanceID: q.InstanceID, RequestID: owner.RequestID, HostBootID: owner.BootID, PID: owner.PID}))
				} else if result, err := c.ResolveInstanceStart(ctx, attempt); err != nil || result.Outcome != StartAbsent {
					t.Fatal(result, err)
				}
				closed, err := s.readReceipt(attempt)
				if err != nil || closed == nil || closed.State != "closed" {
					t.Fatal(closed, err)
				}
				if _, err := os.Stat(path); err != nil {
					t.Fatal("recovery bypassed resource lock", err)
				}
				must(lock.Close())
				for {
					if _, err := os.Stat(path); os.IsNotExist(err) {
						break
					}
					if ctx.Err() != nil {
						t.Fatal("no recovery after confirmed guest exit")
					}
					time.Sleep(5 * time.Millisecond)
				}
				joined, err := lockHADir(ctx, dir)
				must(err)
				defer joined.Close()
			}
			var stopped *startReceipt
			if mode == "stale-stop" {
				stopped = &startReceipt{StartResultRequest: StartResultRequest{q.Name, q.InstanceID, uuid.NewString(), boot}, State: "closed", PID: pid, Ticks: owner.Ticks, HAResource: q.Set.ResourceID, HAGeneration: q.Generation}
			}
			ok := mode == "cleared" || mode == "removed" || mode == "reserved" || mode == "streaming" || mode == "streaming-window" || mode == "previous-boot" || mode == "dead" || mode == "inactive" || mode == "stop" || mode == "resolved" || mode == "replay"
			fence := haPoolFence(registry.dir, target)
			var want map[string]string
			if !ok {
				want = recoveryEvidence(t, path, fence)
				if len(want) != 2 {
					t.Fatal("missing HA recovery journal or fence before replay")
				}
			}
			for range 2 {
				err := s.reconcileBackup(ctx, dir, stopped)
				if (err == nil) != ok || mode == "locked" && !errors.Is(err, context.DeadlineExceeded) {
					t.Fatal(err)
				}
				if !maps.Equal(recoveryEvidence(t, path, fence), want) {
					t.Fatal("unexpected HA recovery journal or fence after replay")
				}
			}
			removed := 0
			if ok {
				removed = present
			}
			log := checkRecoveryRemovals(t, removed)
			if mode == "inactive" && !strings.Contains(log, "lv_active_locally=0 && lv_attr=Vri---tz-k && pool_lv=thin") {
				t.Fatal(log)
			}
		})
	}
}
