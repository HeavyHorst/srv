package vmrunner

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/bits"
	"os"
	"path/filepath"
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
			rows = append(rows, fmt.Sprintf("%s:2:%s:%s:thin:67108864:Vri-a-tz--:%s:%s:", captureVG, o.Snapshot, id, o.UUID, tags))
			maps += "\nvg-" + strings.ReplaceAll(o.Snapshot, "-", "--") + ":LVM-" + o.VG + strings.ReplaceAll(id, "-", "") + ":L--r"
		}
		t.Setenv("INV"+strconv.Itoa(mask), strings.ReplaceAll(strings.Join(rows, "\n"), ":2:", ":"+strconv.Itoa(len(rows))+":"))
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
    *pool_lv_uuid,thin_id,lv_size*) echo "${STATUS%:67108864:}:lv:${THIN_ID:-7}:67108864"; exit;;
    *metadata_lv_uuid*) echo "` + captureVG + `:lv:meta:thin:twi-aotz--:$DATA:$META:65536"; exit;;
    info*uuid\ vg-thin-tpool) echo "$POOL_UUID-tpool"; exit;;
    info*uuid\ vg-thin_tmeta) echo "${POOL_UUID%lv}meta"; exit;;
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
	ref := haReference{}
	pool := "LVM-" + b.Origins[0].VG + "lv"
	t.Setenv("POOL_UUID", pool)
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
		must(os.WriteFile(lvs, []byte("#!/bin/sh\necho scan >>\"$SCANS\"\necho \"$INVENTORY\" | /bin/sed 's/$/:lv:7/'\n"), 0700))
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
	other := b.HALiveBackup
	other.StoreID = uuid.NewString()
	if client.ConfirmHAReference(ctx, other, []string{strings.Repeat("a", 64), strings.Repeat("b", 64)}) == nil {
		t.Fatal("accepted another store")
	}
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
