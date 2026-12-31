package vmrunner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"
)

const (
	captureVG   = "GrOuP1-0000-1111-2222-3333-4444-555555"
	captureID   = "Snap01-0000-1111-2222-3333-4444-555555"
	capturePool = "Thin01-0000-1111-2222-3333-4444-555555"
	captureMeta = "Meta01-0000-1111-2222-3333-4444-555555"
)

func withHAPoolFence(dir, target, journal string, intent *haBackupIntent, use func() error) error {
	f := haPoolReservation{target, journal, intent.JobID}
	if err := f.publish(dir); err != nil {
		return err
	}
	return errors.Join(use(), f.release(dir, intent))
}

func capturePolicy(t *testing.T, disks []haCaptureDisk) context.Context {
	return withPoolPolicy(t.Context(), blockPolicy{Pools: map[string]string{"fast": disks[0].origin.Target}})
}

func captureLVMFixture(t *testing.T, pool string) (*haBackupIntent, []haCaptureDisk) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("LOG", filepath.Join(dir, "log"))
	for name, script := range map[string]string{
		"lvm": `echo "4194304:$EXTENTS:49:` + captureVG + `"`,
		"lvs": `case "$*" in
            *lv_descendants,data_percent*) echo "$INVENTORY" | /bin/sed "s/$/:${COW:-1}/" ;;
            *vg_uuid,lv_count*) echo "$INVENTORY" ;;
            *lv_descendants*) echo "$STATUS" ;;
            *metadata_lv_uuid*) echo "` + captureVG + `:` + capturePool + `:` + captureMeta + `:thin:twi-aotz--:$DATA:$META:65536:536870912:4194304" ;;
            *) exit 4 ;; esac`,
		"lvcreate": `echo "$*" >> "$LOG"; case "$*" in *srv-ha-${FAIL_DISK:-1}) exit 5;; esac`,
		"lvremove": `echo "remove $*" >> "$LOG"`,
		"dmsetup": `case "$*" in
            info*name,uuid,attr) echo "$MAPS" ;;
            status*--0) echo "$TARGET0" ;;
            status*--1) echo "$TARGET1" ;;
            *) exit 5 ;; esac`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	b := &haBackupIntent{Phase: "capturing", HALiveBackup: HALiveBackup{JobID: uuid.NewString()}}
	var disks []haCaptureDisk
	var inventory, maps []string
	vg := strings.ReplaceAll(captureVG, "-", "")
	target, attr := "vg", "-wi-ao----"
	if pool != "" {
		target, attr = "vg/"+pool, "Vwi-aotz--"
	}
	for i := range 2 {
		id := fmt.Sprintf("Root0%d-0000-1111-2222-3333-4444-555555", i)
		b.addOrigin(i, vg, id)
		identity := "LVM-" + vg + strings.ReplaceAll(id, "-", "")
		c := blockClaim{Target: target, Identity: "dm/uuid:" + identity, SnapshotToken: strings.TrimPrefix(b.Origins[i].Snapshot, "srv-"), Block: BlockVolume{Storage: "fast", SizeBytes: 64 << 20, Token: fmt.Sprintf("ha-%d", i)}}
		disks = append(disks, haCaptureDisk{origin: c, registry: dir})
		inventory = append(inventory, fmt.Sprintf("%s:2:srv-ha-%d:%s:%s:67108864:%s::srv.ha-%d,srv.request.test:", captureVG, i, id, pool, attr, i))
		maps = append(maps, fmt.Sprintf("vg-srv--ha--%d:%s:L--w", i, identity))
		status := "0 131072 linear"
		if pool != "" {
			status = "0 131072 thin 0 -"
		}
		t.Setenv(fmt.Sprintf("TARGET%d", i), status)
	}
	for i := range disks {
		disks[i].receipt = &b.Origins[i]
	}
	if pool != "" {
		inventory = append(inventory, captureVG+":2:thin:"+capturePool+"::536870912:twi-aotz--:::")
	}
	t.Setenv("INVENTORY", strings.ReplaceAll(strings.Join(inventory, "\n"), ":2:", fmt.Sprintf(":%d:", len(inventory))))
	t.Setenv("MAPS", strings.Join(maps, "\n"))
	t.Setenv("DATA", "20")
	t.Setenv("META", "10")
	t.Setenv("EXTENTS", "47")
	o := b.Origins[0]
	t.Setenv("STATUS", fmt.Sprintf("%s:%s:%s:srv-ha-0:%s,srv.%s:thin:Vri-a-tz--:0:67108864:", captureVG, captureID, o.UUID, o.Tag, disks[0].origin.SnapshotToken))
	return b, disks
}

func TestHACaptureCapacity(t *testing.T) {
	for _, pool := range []string{"", "thin"} {
		t.Run("vg"+pool, func(t *testing.T) {
			_, disks := captureLVMFixture(t, pool)
			root := t.TempDir()
			check := func() error { return checkHACapacity(capturePolicy(t, disks), root, HASet{}, disks) }
			if err := check(); err != nil {
				t.Fatal(err)
			}
			if pool == "" {
				if disks[0].cow != 84<<20 || disks[1].cow != 84<<20 {
					t.Fatal("COW not sized for full backing + overhead")
				}
				t.Setenv("EXTENTS", "46")
				if check() == nil {
					t.Fatal("ignored operating reserve")
				}
				t.Setenv("EXTENTS", "47")
			} else {
				for key, value := range map[string]string{
					"DATA": "38", "META": "94",
					"INVENTORY": strings.ReplaceAll(os.Getenv("INVENTORY"), ":3:", ":4:") + "\n" + captureVG + ":4:resync:" + captureID + ":thin:134217728:Vwi-aotz--:::",
				} {
					old := os.Getenv(key)
					t.Setenv(key, value)
					if check() == nil {
						t.Fatal("ignored", key)
					}
					t.Setenv(key, old)
				}
			}
			r := haRecord{Step: "reserved", Request: HARequest{Set: HASet{ResourceID: uuid.NewString(), Sizes: []int64{96 << 20}}}}
			target := disks[0].origin.Target
			holds := haPoolHolds{haSpaceKey(r.Request.Set): {Pool: target, Replica: 116 << 20, Sources: map[string]int64{}}}
			if err := atomicColdJSON(poolHoldsPath(disks[0].registry), holds, 0600); err != nil {
				t.Fatal(err)
			}
			if err := check(); !errors.Is(err, errHAReserve) {
				t.Fatal("orphan replica hold not charged", err)
			}
			dir := filepath.Join(root, r.Request.Set.ResourceID)
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
			if err := r.write(dir); err != nil {
				t.Fatal(err)
			}
			if check() == nil {
				t.Fatal("ignored earlier HA reservation")
			}
			name := "srv-ha-" + r.Request.Set.ResourceID + "-0"
			r.LVs = []haLV{{Path: "/dev/vg/" + name, UUID: captureID, Size: 116 << 20}}
			if err := r.write(dir); err != nil {
				t.Fatal(err)
			}
			if check() == nil {
				t.Fatal("trusted allocation receipt without LV")
			}
			if pool == "" {
				t.Setenv("INVENTORY", strings.ReplaceAll(os.Getenv("INVENTORY"), ":2:", ":3:")+"\n"+captureVG+":3:"+name+":"+captureID+"::121634816:-wi-ao----:::")
				if err := check(); err != nil {
					t.Fatal("double-charged allocated extents", err)
				}
				holds[haSpaceKey(r.Request.Set)].Sources[target] = 4 << 20
				if err := atomicColdJSON(poolHoldsPath(disks[0].registry), holds, 0600); err != nil {
					t.Fatal(err)
				}
				if err := check(); !errors.Is(err, errHAReserve) {
					t.Fatal("replica receipt discharged source hold", err)
				}
			}
		})
	}
}

func TestHACaptureLimits(t *testing.T) {
	_, disks := captureLVMFixture(t, "thin")
	root := t.TempDir()
	// 296 MiB of writes into a 512 MiB pool. At 32.2% the writes would
	// exceed 90% even though the independent 10% operating margin fits.
	for _, tc := range []struct {
		data, meta string
		minimum    minimumBytes
		allow      bool
	}{
		{"32", "10", 0, true}, {"32.2", "10", 0, false},
		{"20", "82", 0, true}, {"20", "83", 0, false},
		{"20", "10", 112 << 20, true}, {"20", "10", 114 << 20, false},
	} {
		t.Setenv("DATA", tc.data)
		t.Setenv("META", tc.meta)
		p := blockPolicy{Pools: map[string]string{"fast": "vg/thin"}, Options: map[string]poolOptions{"fast": {MinData: tc.minimum}}}
		err := checkHACapacity(withPoolPolicy(t.Context(), p), root, HASet{}, disks)
		if (err == nil) != tc.allow || err != nil && !errors.Is(err, errHAReserve) {
			t.Fatalf("%+v: %v", tc, err)
		}
	}
}

func TestHACapturePartial(t *testing.T) {
	for _, pool := range []string{"", "thin"} {
		t.Run("vg"+pool, func(t *testing.T) {
			b, disks := captureLVMFixture(t, pool)
			path := filepath.Join(t.TempDir(), "backup-v1.json")
			if err := checkHACapacity(capturePolicy(t, disks), t.TempDir(), HASet{}, disks); err != nil {
				t.Fatal(err)
			}
			if pool == "" {
				t.Setenv("STATUS", strings.Replace(os.Getenv("STATUS"), "thin:Vri-a-tz--:0:67108864", ":sri-a-s---:0.1:71303168", 1))
			}
			if err := atomicColdJSON(path, b, 0600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			pins, err := b.pinHALVs(ctx, disks, nil, path, func() error { return b.removeCut(t.Context(), disks, nil, filepath.Dir(path)) })
			cancel()
			if err == nil || len(pins) != 2 {
				t.Fatal(len(pins), err)
			}
			journal, err := os.ReadFile(path)
			if err != nil || !strings.Contains(string(journal), captureID) || !strings.Contains(string(journal), b.Origins[1].Snapshot) {
				t.Fatal(string(journal), err)
			}
			log, err := os.ReadFile(os.Getenv("LOG"))
			option := "-K"
			if pool == "" {
				option = "-c 64K -L 88080384B"
			}
			if err != nil || !strings.Contains(string(log), option+" vg/srv-ha-0\n") || strings.Contains(string(log), "remove") {
				t.Fatal(string(log), err)
			}
			if err := closeHASnapshots(pins); err != nil {
				t.Fatal(err)
			}
			log, err = os.ReadFile(os.Getenv("LOG"))
			if err != nil || strings.Count(string(log), "remove") != 1 || !strings.Contains(string(log), "lv_uuid="+captureID) || !strings.Contains(string(log), "lv_device_open=0") {
				t.Fatal(string(log), err)
			}
		})
	}
}

func TestHACaptureRefusesUnsafeCleanup(t *testing.T) {
	b, disks := captureLVMFixture(t, "thin")
	d := disks[0]
	o := &b.Origins[0]
	o.SnapshotUUID = captureID
	valid := os.Getenv("STATUS")
	for from, to := range map[string]string{
		captureID: "F" + captureID[1:], captureVG: "F" + captureVG[1:], o.UUID: "F" + o.UUID[1:],
		"srv-ha-0": "other", "thin": "other", o.Tag: "foreign", "67108864": "4096",
		"Vri-a-tz--": "Vri-aotz--", "Vri-a-": "Vwi-a-", "Vri-a": "Vri-I",
	} {
		t.Setenv("STATUS", strings.Replace(valid, from, to, 1))
		if err := d.remove(t.Context(), nil); err == nil {
			t.Fatal("removed unsafe snapshot", from)
		}
	}
	o.SnapshotUUID = ""
	t.Setenv("STATUS", valid)
	maps := os.Getenv("MAPS")
	t.Setenv("MAPS", maps+"\nvg-"+strings.ReplaceAll(o.Snapshot, "-", "--")+"-cow:unknown:L--w")
	if err := verifyHAOrigins(t.Context(), disks); err == nil {
		t.Fatal("ignored leftover COW mapper")
	}
	t.Setenv("MAPS", maps)
	t.Setenv("INVENTORY", strings.ReplaceAll(os.Getenv("INVENTORY"), ":3:", ":4:")+"\n"+captureVG+":4:"+o.Snapshot+":"+captureID+":thin:67108864:Vri-a-tz--:::")
	if err := verifyHAOrigins(t.Context(), disks); err == nil {
		t.Fatal("adopted ambiguous creation")
	}
	if _, err := os.Stat(os.Getenv("LOG")); !os.IsNotExist(err) {
		t.Fatal("attempted unsafe removal", err)
	}
}

func TestHACaptureOriginRestoration(t *testing.T) {
	for _, pool := range []string{"", "thin"} {
		t.Run("vg"+pool, func(t *testing.T) {
			b, disks := captureLVMFixture(t, pool)
			inventory, maps := os.Getenv("INVENTORY"), os.Getenv("MAPS")
			id := strings.TrimPrefix(disks[1].origin.Identity, "dm/uuid:")
			for _, tc := range []struct{ key, value string }{
				{"INVENTORY", strings.Replace(inventory, b.Origins[1].UUID, captureID, 1)},
				{"INVENTORY", strings.Replace(inventory, "wi-ao", "wi-so", 1)},
				{"INVENTORY", strings.Replace(inventory, "wi-ao", "ri-ao", 1)},
				{"INVENTORY", strings.Replace(inventory, "srv.request.test:", "srv.request.test:child", 1)},
				{"MAPS", maps + "\nvg-srv--ha--1-real:foreign:L--w"},
				{"MAPS", maps + "\nrenamed:" + id + "-real:L--w"},
				{"MAPS", strings.Replace(maps, "L--w", "L-sw", 1)},
				{"MAPS", strings.Replace(maps, "L--w", "LI-w", 1)},
				{"MAPS", strings.Replace(maps, "vg-srv--ha--1", "foreign", 1)},
				{"TARGET1", "0 131072 snapshot-origin"},
				{"TARGET1", "0 131072 error"},
				{"TARGET1", "0 131072 thin Fail"},
				{"TARGET1", "0 131072 thin Error -"},
				{"TARGET1", strings.Replace(os.Getenv("TARGET1"), "131072", "65536", 1)},
			} {
				old := os.Getenv(tc.key)
				t.Setenv(tc.key, tc.value)
				if err := verifyHAOrigins(t.Context(), disks); err == nil {
					t.Fatalf("accepted %s=%s", tc.key, tc.value)
				}
				t.Setenv(tc.key, old)
			}
			// The first lvcreate fails. Even the unattempted second origin
			// must be intact before the intent may disappear.
			t.Setenv("FAIL_DISK", "0")
			pins, err := b.pinHALVs(t.Context(), disks, nil, "", func() error { return b.removeCut(t.Context(), disks, nil, "") })
			if err == nil || len(pins) != 1 {
				t.Fatal(err, len(pins))
			}
			t.Setenv("TARGET1", "0 131072 snapshot-origin")
			if err := closeHASnapshots(pins); err == nil || !strings.Contains(err.Error(), "srv-ha-1") {
				t.Fatal("missed damaged second origin", err)
			}
		})
	}
}

type haCaptureReader struct {
	io.Reader
	closed chan struct{}
}

func (p haCaptureReader) Close() error { close(p.closed); return nil }

func TestHAReplicaCapacity(t *testing.T) {
	_, disks := captureLVMFixture(t, "thin")
	d := testDRBD(t, 0)
	d.h.Data[0].Pool = "fast"
	target := disks[0].origin.Target
	r := blockRegistry{t.TempDir(), func(bool) (blockPolicy, blockClaims, error) {
		return blockPolicy{Pools: map[string]string{"fast": target}}, nil, nil
	}}
	for _, staged := range []bool{false, true} {
		if staged {
			if r.checkReplicaCapacity(t.Context(), d, true) == nil {
				t.Fatal("missing staging hold accepted")
			}
			holds := haPoolHolds{haSpaceKey(d.set): {Pool: target, Replica: 128 << 20, Sources: map[string]int64{}}}
			if err := atomicColdJSON(poolHoldsPath(r.dir), holds, 0600); err != nil {
				t.Fatal(err)
			}
		}
		// Two 64 MiB devices in a 512 MiB pool fit at 64%, but not twice.
		t.Setenv("DATA", "64")
		t.Setenv("META", "10")
		if err := r.checkReplicaCapacity(t.Context(), d, staged); err != nil {
			t.Fatal(err)
		}
		t.Setenv("DATA", "65")
		if err := r.checkReplicaCapacity(t.Context(), d, staged); err == nil || !strings.Contains(err.Error(), "data needs") {
			t.Fatal(err)
		}
		t.Setenv("DATA", "20")
		t.Setenv("META", "89")
		if err := r.checkReplicaCapacity(t.Context(), d, staged); err == nil || !strings.Contains(err.Error(), "metadata needs") {
			t.Fatal(err)
		}
	}
}

func TestHACaptureConcurrentPools(t *testing.T) {
	for _, mode := range []string{"ok", "cancel", "claimed", "foreign-fence", "reserve-lost", "peer-refused"} {
		t.Run(mode, func(t *testing.T) {
			b, disks := captureLVMFixture(t, "thin")
			d := testDRBD(t, 0)
			d.live, d.h.Data[0].Pool = true, "fast"
			d.lvs, d.set.Sizes = d.lvs[:1], []int64{32 << 20} // leave room for DRBD metadata
			b.Phase, b.Binding.Set = "reserved", d.set
			b.guard, b.Origins = &d, b.Origins[:1]
			disk := disks[0]
			disk.origin.Block.Token = "ha-" + d.set.ResourceID + "-0"
			d.lvs[0] = haLV{Path: "/dev/" + disk.origin.lv(), UUID: disk.receipt.UUID, Size: disk.origin.Block.SizeBytes}
			for _, key := range []string{"INVENTORY", "STATUS"} {
				t.Setenv(key, strings.ReplaceAll(os.Getenv(key), "srv-ha-0", "srv-"+disk.origin.Block.Token))
			}
			t.Setenv("MAPS", strings.ReplaceAll(os.Getenv("MAPS"), "srv--ha--0", "srv--"+strings.ReplaceAll(disk.origin.Block.Token, "-", "--")))
			root := t.TempDir()
			journal := filepath.Join(d.dir, "backup-v1.json")
			const target = "vg/thin"
			policy := blockPolicy{Pools: map[string]string{"fast": target, "alias": target, "bulk": "other"}}
			dir := t.TempDir()
			claimsPath := filepath.Join(dir, "claims.json")
			if err := atomicColdJSON(claimsPath, blockClaims{}, 0600); err != nil {
				t.Fatal(err)
			}
			r := blockRegistry{dir, func(bool) (blockPolicy, blockClaims, error) {
				var claims blockClaims
				data, err := os.ReadFile(claimsPath)
				if err == nil {
					err = json.Unmarshal(data, &claims)
				}
				return policy, claims, err
			}}
			if mode == "reserve-lost" {
				err := r.withHACapacity(t.Context(), root, b, func(ctx context.Context, pin func(context.Context) ([]pinnedSnapshot, error)) error {
					b.Phase = "capturing"
					t.Setenv("DATA", "50") // Fits physically, but projected usage now exceeds 90%.
					pins, err := pin(ctx)
					if len(pins) != 0 {
						t.Fatal("created snapshots after reserve loss")
					}
					b.Cleared = true // confirmed thaw, no devices to remove
					return err
				})
				if !errors.Is(err, errHAReserve) || checkHAPoolFence(dir, target) != nil {
					t.Fatal("failed to recheck or release after thaw", err)
				}
				return
			}
			reader := haCaptureReader{strings.NewReader("data"), make(chan struct{})}
			refused := errors.New("peer refused before freeze")
			cut := func(ctx context.Context, _ func(context.Context) ([]pinnedSnapshot, error)) error {
				// Freeze and thaw must not wait on a peer with either global
				// lock held, but the pool must already be durably fenced.
				lock, err := lockHADir(ctx, root)
				if err != nil {
					return err
				}
				defer lock.Close()
				if err := r.reserveCapacity(ctx, "alias", &HAInventory{}); err == nil || !strings.Contains(err.Error(), "HA capture fence") {
					return fmt.Errorf("missing fence during cut: %v", err)
				}
				if err := r.reserveCapacity(ctx, "bulk", &HAInventory{}); err != nil {
					return err
				}
				if mode == "peer-refused" {
					return refused
				}
				disk.receipt.SnapshotUUID = captureID
				b.disks = []haCaptureDisk{disk}
				b.pins = []pinnedSnapshot{{file: reader}}
				return atomicColdJSON(journal, b, 0600)
			}
			ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
			defer stop()
			if mode == "peer-refused" {
				err := r.runHACapture(ctx, root, b, cut, func() error { return errors.New("unexpected stream") })
				if _, stat := os.Stat(journal); !errors.Is(stat, os.ErrNotExist) || !errors.Is(err, refused) || checkHAPoolFence(dir, target) != nil || b.Phase != "reserved" {
					t.Fatal("peer rejection leaked capture state", stat, err, b.Phase)
				}
				return
			}
			upload, cancel := context.WithCancel(ctx)
			defer cancel()
			streaming, resume := make(chan struct{}), make(chan struct{})
			done := make(chan error, 1)
			go func() {
				done <- r.runHACapture(upload, root, b, cut, func() error {
					close(streaming)
					select {
					case <-resume:
						return nil
					case <-upload.Done():
						return upload.Err()
					}
				})
			}()
			select {
			case <-streaming:
			case err := <-done:
				t.Fatal("no stream", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			lock, err := lockHADir(ctx, root)
			if err != nil {
				t.Fatal("HA root locked during upload", err)
			}
			defer lock.Close()
			if err := r.reserveCapacity(ctx, "bulk", &HAInventory{}); err != nil {
				t.Fatal("independent pool blocked", err)
			}
			if err := r.reserveCapacity(ctx, "alias", &HAInventory{}); err == nil || !strings.Contains(err.Error(), "HA capture fence") {
				t.Fatal("same pool not fenced", err)
			}
			// Another cleanup holds the registry as the stream ends. Readers
			// must close now, but removal must wait and reload the new claims.
			err = r.withLock(ctx, unix.LOCK_EX, false, func(context.Context, blockPolicy, blockClaims) error {
				if mode == "cancel" {
					cancel()
				} else {
					close(resume)
				}
				select {
				case <-reader.closed:
				case <-ctx.Done():
					return ctx.Err()
				}
				if _, err := os.Stat(os.Getenv("LOG")); !os.IsNotExist(err) || checkHAPoolFence(r.dir, target) == nil {
					return errors.New("premature teardown")
				}
				switch mode {
				case "claimed":
					id := "dm/uuid:LVM-" + disk.receipt.VG + strings.ReplaceAll(captureID, "-", "")
					return atomicColdJSON(claimsPath, blockClaims{"other": {Name: "other", Identity: id}}, 0600)
				case "foreign-fence":
					return atomicColdJSON(haPoolFence(r.dir, target), haPoolReservation{target, journal, uuid.NewString()}, 0600)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			select {
			case err = <-done:
			case <-ctx.Done():
				t.Fatal("teardown blocked", ctx.Err())
			}
			log, readErr := os.ReadFile(os.Getenv("LOG"))
			_, journalErr := os.Stat(journal)
			fenced := checkHAPoolFence(r.dir, target) != nil
			if mode == "claimed" || mode == "foreign-fence" {
				if err == nil || !os.IsNotExist(readErr) || !fenced || journalErr != nil {
					t.Fatal("unsafe cleanup", err, string(log), fenced, journalErr)
				}
			} else if (err == nil) != (mode == "ok") || mode == "cancel" && !errors.Is(err, context.Canceled) || strings.Count(string(log), "remove") != 1 || fenced || !os.IsNotExist(journalErr) {
				t.Fatal("incomplete cleanup", err, string(log), fenced, journalErr)
			}
		})
	}
}

func TestHACapturePoolFence(t *testing.T) {
	const target = "vg/thin"
	load := func(bool) (blockPolicy, blockClaims, error) {
		c := blockClaim{Target: target, Name: "vm", ID: "data", Identity: "dm/uuid:LVM-test", Block: BlockVolume{Storage: "alias", SizeBytes: 512, Token: "test"}}
		return blockPolicy{Pools: map[string]string{"alias": target, "fast": target, "bulk": "vg"}}, blockClaims{"test": c}, nil
	}
	if dir := os.Getenv("SRV_TEST_CAPTURE_CRASH"); dir != "" {
		r := blockRegistry{dir, load}
		b := &haBackupIntent{Phase: "reserved"}
		path := filepath.Join(dir, "backup-v1.json")
		err := r.withLock(t.Context(), unix.LOCK_EX, true, func(context.Context, blockPolicy, blockClaims) error {
			return withHAPoolFence(dir, target, path, b, func() error {
				b.Phase = "capturing"
				if err := atomicColdJSON(path, b, 0600); err != nil {
					return err
				}
				<-t.Context().Done()
				return t.Context().Err()
			})
		})
		t.Fatal(err)
	}
	for _, phase := range []string{"capturing", "cleanup_pending", "missing-journal", "released"} {
		dir := t.TempDir()
		path := filepath.Join(dir, "backup-v1.json")
		if phase == "capturing" {
			child := startCrashChild(t, t.Name(), "SRV_TEST_CAPTURE_CRASH="+dir)
			child.waitReady(t, path)
			child.killAndWait(t)
		} else {
			b := &haBackupIntent{Phase: "reserved"}
			err := withHAPoolFence(dir, target, path, b, func() error {
				b.Phase = "capturing"
				if phase == "missing-journal" {
					return nil
				}
				b.Phase = phase
				if phase == "released" {
					b.Phase, b.Cleared = "cleanup_pending", true
				}
				return atomicColdJSON(path, b, 0600)
			})
			if phase == "released" {
				if err != nil || checkHAPoolFence(dir, target) != nil {
					t.Fatal("clean capture left fence", err)
				}
				continue
			}
			if err == nil {
				t.Fatal("ignored pending cleanup")
			}
		}
		r := blockRegistry{dir, load}
		blocked := func(err error) {
			t.Helper()
			if err == nil || !strings.Contains(err.Error(), "HA capture fence") {
				t.Fatal(phase, err)
			}
		}
		blocked(r.reserveCapacity(t.Context(), "fast", &HAInventory{}))
		_, err := r.allocateReplica(t.Context(), "alias", HASet{RequestID: uuid.NewString(), ResourceID: uuid.NewString(), Sizes: []int64{512}}, 0)
		blocked(err)
		_, claims, _ := load(true)
		for _, req := range []BlockRequest{
			{Name: "vm", ID: "new", Action: "create", Storage: "alias", FS: "ext4", OperationID: uuid.NewString(), SizeBytes: 512},
			{Name: "vm", ID: "data", Action: "grow", Block: claims["test"].Block, SizeBytes: 1024},
		} {
			_, _, err := r.apply(t.Context(), req)
			blocked(err)
		}
		var cow thinWrite
		_, err = claims.createSnapshot(t.Context(), claims["test"], filepath.Join(dir, "claims.json"), true, &cow)
		blocked(err)
		captureLVMFixture(t, "thin")
		if err := r.reserveCapacity(t.Context(), "bulk", &HAInventory{}); err != nil || checkHAPoolFence(dir, "vg/other") != nil {
			t.Fatal("fenced independent pool", err)
		}
	}
}
