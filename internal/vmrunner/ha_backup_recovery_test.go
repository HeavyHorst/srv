package vmrunner

import (
	"context"
	"errors"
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

func TestHABackupReconcile(t *testing.T) {
	for _, mode := range []string{"previous-boot", "streaming", "dead", "live", "reader", "foreign", "mapper", "uuid-missing", "claimed", "fence", "journal", "start-fence", "locked", "removed", "cleared", "reserved",
		"inactive", "inactive-name", "inactive-id", "inactive-reader", "inactive-claim", "inactive-tag", "inactive-uuid", "inactive-write", "inactive-status", "inactive-no-skip", "inactive-size", "stop", "resolved", "replay", "stale-stop"} {
		t.Run(mode, func(t *testing.T) {
			b, disks := captureLVMFixture(t, "thin")
			d := testDRBD(t, 0)
			d.h.Data[0].Name, d.h.Data[0].Pool = "owner", "fast"
			d.h.PortMin, d.h.PortMax, d.h.MinorMax = 7789, 7791, 5
			s := NewServer(nil, ServerConfig{JailerBaseDir: d.dir, HA: d.h, HAHost: "owner"})
			if mode == "stop" || mode == "resolved" {
				s, _, _ = newRunnerShutdownTestServer(t)
				s.config.HA, s.config.HAHost = d.h, "owner"
			}
			q := haCopyFixture()
			d.set.Sizes, d.set.Topology, d.set.ConfigHash = q.Set.Sizes, d.h.Digest(), strings.Repeat("a", 64)
			q.Set, q.Action, q.OperationID, q.Generation = d.set, "acquire", uuid.NewString(), 2
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			dir := filepath.Join(s.haRoot(), q.Set.ResourceID)
			must(os.MkdirAll(dir, 0700))
			must(os.MkdirAll(s.receiptDir(q.Name), 0700))
			must(atomicColdJSON(s.haFencePath(q.Name), q.fence(), 0600))
			boot, err := hostBootID()
			must(err)
			pid := os.Getpid()
			if mode == "stop" {
				pid, _ = startReceiptSocketProcess(t, s.config, q.Name)
			}
			owner, err := ObserveHALiveOwner(uuid.NewString(), boot, pid)
			must(err)
			inactive := strings.HasPrefix(mode, "inactive")
			if mode == "previous-boot" || inactive {
				owner.BootID = uuid.NewString()
			}
			if mode == "dead" || mode == "resolved" || mode == "replay" {
				owner.Ticks++ // PID reused
			}
			state := "started"
			if mode == "replay" {
				state = "closed"
			}
			must(s.writeReceipt(startReceipt{StartResultRequest: StartResultRequest{q.Name, q.InstanceID, owner.RequestID, owner.BootID}, State: state, Digest: strings.Repeat("a", 64), PID: owner.PID, Ticks: owner.Ticks, HAResource: q.Set.ResourceID, HAGeneration: q.Generation}))
			b.Binding, b.Owner = q, owner
			b.SeriesID, b.ManifestID, b.StoreID = uuid.NewString(), uuid.NewString(), uuid.NewString()
			b.Started, b.Expires, b.ReserveBytes = time.Now().UTC().Add(-time.Hour), time.Now().UTC().Add(-time.Minute), 42<<20
			b.Phase = "cleanup_pending"
			b.Origins[0].SnapshotUUID = captureID
			switch mode {
			case "previous-boot", "live", "dead", "stop", "resolved", "replay", "inactive":
				b.Phase = "capturing"
			case "streaming":
				b.Phase = "streaming"
				b.Origins[1].SnapshotUUID = "Snap02" + captureID[6:]
			case "cleared":
				b.Cleared = true
			case "reserved":
				b.Phase, b.Expires, b.Origins[0].SnapshotUUID = "reserved", time.Time{}, ""
			case "uuid-missing":
				b.Origins[0].SnapshotUUID = ""
			case "start-fence":
				must(os.Remove(s.haFencePath(q.Name)))
			}
			for i, disk := range disks {
				token := "ha-" + q.Set.ResourceID + "-" + strconv.Itoa(i)
				for _, key := range []string{"INVENTORY", "STATUS"} {
					t.Setenv(key, strings.ReplaceAll(os.Getenv(key), disk.origin.Block.Token, token))
				}
				t.Setenv("MAPS", strings.ReplaceAll(os.Getenv("MAPS"), strings.ReplaceAll(disk.origin.Block.Token, "-", "--"), strings.ReplaceAll(token, "-", "--")))
				d.lvs[i] = haLV{Path: "/dev/vg/srv-" + token, UUID: disk.receipt.UUID, Size: disk.origin.Block.SizeBytes}
			}
			r := haRecord{Request: q, BootID: owner.BootID, Step: "owned", LVs: d.lvs}
			if mode == "journal" {
				r.Request.Generation++
			}
			must(r.write(dir))
			path := filepath.Join(dir, "backup-v1.json")
			must(atomicColdJSON(path, b, 0600))
			obs := s.observeHAReceipts([]HAResource{{Name: "srv-" + q.Set.ResourceID}})[q.Set.ResourceID]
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
			if mode == "mapper" {
				id += "-foreign"
			}
			inv := strings.ReplaceAll(os.Getenv("INVENTORY"), "srv.request.test", "srv.request."+q.Set.RequestID)
			t.Setenv("AFTER", inv)
			t.Setenv("AFTER_MAPS", os.Getenv("MAPS"))
			absent := mode == "cleared" || mode == "removed" || mode == "reserved"
			if !absent {
				inv = strings.ReplaceAll(inv, ":2:", ":3:")
				inv = strings.Replace(inv, ":\n", ":"+o.Snapshot+"\n", 1) + "\n" + captureVG + ":3:" + o.Snapshot + ":" + captureID + ":thin:67108864:Vri-a-tz--:" + o.UUID + ":" + o.Tag + ",srv." + disks[0].origin.SnapshotToken + ":"
				t.Setenv("MAPS", os.Getenv("MAPS")+"\nvg-"+strings.ReplaceAll(o.Snapshot, "-", "--")+":"+id+":L--r")
			}
			if mode == "reader" {
				inv = strings.Replace(inv, "Vri-a-tz--", "Vri-aotz--", 1)
			}
			if mode == "foreign" {
				inv = strings.Replace(inv, captureID, "Snap03"+captureID[6:], 1)
			}
			if inactive {
				maps, attr := os.Getenv("AFTER_MAPS"), "Vri---tz-k"
				status := os.Getenv("STATUS")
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
				t.Setenv("STATUS", status)
			}
			t.Setenv("INVENTORY", inv)
			for _, tool := range []string{"lvs", "dmsetup"} {
				file := filepath.Join(os.Getenv("PATH"), tool)
				script, err := os.ReadFile(file)
				must(err)
				must(os.WriteFile(file, []byte("#!/bin/sh\nif [ -f \"$LOG\" ]; then INVENTORY=$AFTER; MAPS=$AFTER_MAPS; fi\n"+string(script)), 0700))
			}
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
			ok := absent || mode == "streaming" || mode == "previous-boot" || mode == "dead" || mode == "inactive" || mode == "stop" || mode == "resolved" || mode == "replay"
			for range 2 {
				err := s.reconcileBackup(ctx, dir, stopped)
				if (err == nil) != ok || mode == "locked" && !errors.Is(err, context.DeadlineExceeded) {
					t.Fatal(err)
				}
				for _, file := range []string{path, haPoolFence(registry.dir, target)} {
					if _, err := os.Stat(file); os.IsNotExist(err) != ok {
						t.Fatal(file, err)
					}
				}
			}
			log, _ := os.ReadFile(os.Getenv("LOG"))
			if ok && !absent {
				if strings.Count(string(log), "remove ") != 1 || !strings.Contains(string(log), "lv_uuid="+captureID) {
					t.Fatal(string(log))
				}
				if inactive && !strings.Contains(string(log), "lv_active_locally=0 && lv_attr=Vri---tz-k && pool_lv=thin") {
					t.Fatal(string(log))
				}
			} else if len(log) != 0 {
				t.Fatal(string(log))
			}
		})
	}
}
