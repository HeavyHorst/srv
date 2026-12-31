package provision

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"srv/internal/config"
	"srv/internal/model"
	"srv/internal/offsite"
	"srv/internal/store"
	"srv/internal/transfer"
	"srv/internal/vmrunner"
)

type haStreamRunner struct {
	cleanupRunner
	captures           int
	truncate           bool
	probeErr, finalErr error
}

func (r *haStreamRunner) BackupHA(_ context.Context, q vmrunner.HARequest, consume func(io.Reader) error) error {
	if consume == nil {
		return r.probeErr
	}
	if len(q.Disks) != 3 || q.Disks[1].Attached || !q.Disks[2].Attached {
		return errors.New("unexpected HA layout")
	}
	r.captures++
	var src io.Reader = strings.NewReader(strings.Repeat("R", 512) + strings.Repeat("C", 512) + strings.Repeat("D", 512))
	if r.truncate {
		src = io.LimitReader(src, 2*512+256)
	}
	return errors.Join(consume(src), r.finalErr)
}

type liveBackupRunner struct {
	*bootReportRunner
	framed   bool
	requests []vmrunner.HALiveBackup
	capture  func(func(time.Time, time.Time, io.Reader) error) error
	confirm  func(context.Context, vmrunner.HALiveBackup, []string) error
}

func (r *liveBackupRunner) ConfirmHAReference(ctx context.Context, b vmrunner.HALiveBackup, hashes []string) error {
	return r.confirm(ctx, b, hashes)
}

func (r *liveBackupRunner) CaptureHA(_ context.Context, b vmrunner.HALiveBackup, _ func(context.Context) (func() error, error), consume func(time.Time, time.Time, io.Reader) error) (time.Time, error) {
	r.requests = append(r.requests, b)
	var cut time.Time
	err := r.capture(func(at, until time.Time, src io.Reader) error {
		cut = at
		return consume(at, until, src)
	})
	return cut, err
}

func (r *liveBackupRunner) ProbeHALive(_ context.Context, b vmrunner.HALiveBackup) (bool, bool, error) {
	if b.Delta != nil || b.ManifestID != "" || b.Window != nil {
		return false, false, errors.New("capture fields on probe")
	}
	r.requests = append(r.requests, b)
	return true, r.framed, nil
}

func testLiveDelta(t *testing.T, p *Provisioner, h *haCapture, freeze []string, runner *bootReportRunner) {
	ctx := t.Context()
	r := &liveBackupRunner{bootReportRunner: runner, framed: true}
	previous := p.vmRunner
	p.vmRunner = r
	defer func() { p.vmRunner = previous }()
	cfg := offsite.Config{Directory: t.TempDir()}
	s, err := offsite.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	cfg.StoreID, err = s.Initialize(ctx)
	if err != nil {
		t.Fatal(err)
	}
	s, err = offsite.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var hashes []string
	var confirmed string
	r.confirm = func(_ context.Context, b vmrunner.HALiveBackup, indexes []string) error {
		if b.Delta != nil || !b.RetainReference || hashes != nil {
			t.Fatal("unexpected reference confirmation", b)
		}
		confirmed, hashes = b.ManifestID, indexes
		return nil
	}
	base := time.Now().UTC().Add(-5 * time.Second)
	cut := base.Add(-time.Second)
	mode := byte(1) // full
	want := &vmrunner.HADeltaRequest{}
	r.capture = func(consume func(time.Time, time.Time, io.Reader) error) error {
		b := r.requests[len(r.requests)-1]
		if !b.RetainReference || !reflect.DeepEqual(b.Delta, want) {
			t.Fatal("wrong delta request", b.Delta, want)
		}
		var stream bytes.Buffer
		for i, disk := range h.q.Disks {
			size := h.q.Set.Sizes[i]
			stream.WriteByte(mode)
			binary.Write(&stream, binary.BigEndian, size)
			stream.WriteString(disk.ID + "\x00" + want.Parent)
			if mode != 3 || i == 0 {
				length := size
				if mode == 3 {
					length = 4 << 20
				}
				binary.Write(&stream, binary.BigEndian, [2]int64{size - length, length})
				stream.Write(bytes.Repeat([]byte{mode}, int(length)))
			}
			binary.Write(&stream, binary.BigEndian, [2]int64{size, 0})
		}
		return consume(cut, cut.Add(30*time.Minute), &stream)
	}
	opts := offsite.CreateOptions{Incremental: true}
	// A full-mode fallback has a classic index, not a usable delta parent.
	full, err := p.createHAOffsite(ctx, h, freeze, s, cfg.StoreID, opts)
	if err != nil || full.SourceBytes != 28<<20 || len(hashes) != 3 {
		t.Fatal(full, hashes, err)
	}
	mode, cut, hashes = 2, base, nil // base
	first, err := p.createHAOffsite(ctx, h, freeze, s, cfg.StoreID, opts)
	if err != nil || first.SourceBytes != 28<<20 || len(hashes) != 3 {
		t.Fatal(first, hashes, err)
	}
	path := p.haReadSamplePath(cfg.StoreID, p.cfg.HA.Data[h.q.Set.Source].Pool, false)
	sample := measuredHARead(path)
	mode, cut = 3, base.Add(2*time.Second) // delta
	want = &vmrunner.HADeltaRequest{Parent: first.ID, IndexHashes: hashes, FullReadAt: []int64{base.Unix(), base.Unix(), base.Unix()}}
	hashes = nil
	child, err := p.createHAOffsite(ctx, h, freeze, s, cfg.StoreID, opts)
	if err != nil || child.SourceBytes != 4<<20 || sample == 0 || measuredHARead(path) != sample {
		t.Fatal(child, sample, err)
	}
	if confirmed != child.ID || len(hashes) != 3 || hashes[0] == want.IndexHashes[0] || !slices.Equal(hashes[1:], want.IndexHashes[1:]) {
		t.Fatal("delta reference not confirmed with the new indexes", confirmed, hashes)
	}
	if err := s.Verify(ctx, child.ID, ValidateOffsite); err != nil {
		t.Fatal(err)
	}
}

func testLiveBackupAfterTakeover(t *testing.T, p *Provisioner, runner *bootReportRunner, name string) {
	ctx := t.Context()
	vm, err := p.store.GetInstance(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	vm.FirecrackerPID = os.Getpid()
	if err := p.store.UpdateInstance(ctx, vm); err != nil {
		t.Fatal(err)
	}
	r := &liveBackupRunner{bootReportRunner: runner}
	p.vmRunner = r
	marker := filepath.Join(t.TempDir(), "dump")
	cfg := offsite.Config{Directory: t.TempDir(), DumpCommand: []string{"/bin/sh", "-c", `echo dump > "$1"; echo data`, "sh", marker}}
	s, err := offsite.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	cfg.StoreID, err = s.Initialize(ctx)
	if err != nil {
		t.Fatal(err)
	}
	s, err = offsite.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	opts := offsite.CreateOptions{JobID: uuid.NewString()}
	freeze := []string{"/bin/false"}
	if _, err := p.CreateOffsite(ctx, vm, freeze, s, cfg.StoreID, opts); err == nil || !strings.Contains(err.Error(), "--ha-v1") {
		t.Fatal("live path not gated", err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) || len(r.requests) != 1 || r.requests[0].ManifestID != "" {
		t.Fatal("probe reached store or reserved")
	}
	freeze = []string{"/bin/sh", "-c", `read op job session rest; echo "READY $job $session"; read command`, "--ha-v1"}
	h, err := p.haBackupOwner(ctx, vm, freeze)
	if err != nil || h == nil || h.owner == nil {
		t.Fatal(err)
	}
	t.Run("delta", func(t *testing.T) { testLiveDelta(t, p, h, freeze, runner) })
	stop := errors.New("stop before freeze")
	r.capture = func(func(time.Time, time.Time, io.Reader) error) error {
		if _, err := os.Stat(marker); err != nil {
			t.Fatal("reservation before dump", err)
		}
		return stop
	}
	if _, err := p.createHAOffsite(ctx, h, freeze, s, uuid.NewString(), opts); err == nil || len(r.requests) != 2 {
		t.Fatal("foreign store accepted", err)
	}
	noDump := func() {
		t.Helper()
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatal("unexpected dump marker", err)
		}
	}
	noDump()
	// Even a partial receipt after a crash blocks a second manual attempt.
	journal := filepath.Join(p.cfg.StateDir(), "ha-publish-"+offsiteScope(cfg.StoreID, vm.BackupSeries())+".json")
	if err := os.WriteFile(journal, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	r.requests = nil
	if _, err := p.CreateOffsite(ctx, vm, freeze, s, cfg.StoreID, opts); !errors.As(err, new(OffsiteBlocked)) || len(r.requests) != 0 {
		t.Fatal("unresolved publication allowed a new attempt", err)
	}
	noDump()
	if err := os.Remove(journal); err != nil {
		t.Fatal(err)
	}
	identity := filepath.Join(cfg.Directory, "srv-series-v1")
	if err := os.WriteFile(identity, []byte(uuid.NewString()), 0600); err != nil {
		t.Fatal(err)
	}
	r.requests = nil
	if _, err := p.createHAOffsite(ctx, h, freeze, s, cfg.StoreID, opts); err == nil || !strings.Contains(err.Error(), "store identity mismatch") || len(r.requests) != 1 || r.requests[0].ManifestID != "" {
		t.Fatal("replaced store marker accepted", err)
	}
	noDump()
	if err := os.WriteFile(identity, []byte(cfg.StoreID), 0600); err != nil {
		t.Fatal(err)
	}
	r.requests = nil
	if _, err := p.createHAOffsite(ctx, h, freeze, s, cfg.StoreID, opts); !errors.Is(err, stop) || len(r.requests) != 2 {
		t.Fatal("reservation missing", err)
	}
	b := r.requests[1]
	if b.Window == nil || b.Window.Duration != 30*time.Minute || b.Window.Remote || b.Window.MeasuredBPS != 0 {
		t.Fatal("wrong initial read window", b.Window)
	}
	if b.JobID != opts.JobID || b.StoreID != cfg.StoreID || b.SeriesID != vm.BackupSeries() || b.ManifestID == "" || b.Owner != *h.owner || b.Binding.Generation != h.q.Generation {
		t.Fatal("lost live backup identity", b)
	}
	// A hard read limit cannot count as evidence for a longer first scan.
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	limited, err := transfer.New(transfer.Limits{Rates: [4]int64{transfer.Read: 8192}}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	r.requests = nil
	if _, err := p.createHAOffsite(limited.Budget.Context(ctx, ""), h, freeze, s, cfg.StoreID, opts); !errors.Is(err, ErrHAReadWindow) || !strings.Contains(err.Error(), "requires at least") || len(r.requests) != 1 || r.requests[0].ManifestID != "" {
		t.Fatal("insufficient rate reached capture", err)
	}
	noDump()
	// The dump contributes five bytes to the store, but not to the guest rate.
	cut := time.Now().UTC().Add(-2 * time.Second)
	r.capture = func(consume func(time.Time, time.Time, io.Reader) error) error {
		f, err := os.Open("/dev/zero")
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		return consume(cut, cut.Add(30*time.Minute), f)
	}
	var confirmations int
	r.confirm = func(ctx context.Context, b vmrunner.HALiveBackup, hashes []string) error {
		confirmations++
		if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > 5*time.Second || ctx.Err() != nil {
			t.Fatal("unbounded or canceled reference confirmation", deadline, ctx.Err())
		}
		if !b.RetainReference || !reflect.DeepEqual(b, r.requests[len(r.requests)-2]) {
			t.Fatal("confirmation does not match capture", b)
		}
		data, err := os.ReadFile(filepath.Join(cfg.Directory, "manifests", b.ManifestID+".json"))
		var m struct {
			Disks map[string]struct {
				IndexHash string `json:"index_sha256"`
			} `json:"disks"`
		}
		if err != nil || json.Unmarshal(data, &m) != nil {
			t.Fatal("missing published manifest", err)
		}
		want := []string{m.Disks["rootfs"].IndexHash, m.Disks["volume-archive"].IndexHash, m.Disks["volume-db"].IndexHash}
		if !slices.Equal(hashes, want) || slices.Contains(want, "") {
			t.Fatal("wrong guest index order", hashes, want)
		}
		return errors.New("reference unavailable")
	}
	full, err := p.createHAOffsite(ctx, h, freeze, s, cfg.StoreID, opts)
	if err != nil || full.Fallback != "ha: incremental disabled" || confirmations != 0 || r.requests[len(r.requests)-2].RetainReference {
		t.Fatal("reference requested despite store opt-out", err, confirmations)
	}
	cut = cut.Add(time.Second)
	opts.Incremental, opts.JobID = true, uuid.NewString()
	saved, err := p.createHAOffsite(ctx, h, freeze, s, cfg.StoreID, opts)
	if err != nil || saved.Fallback != "ha: legacy runner" || saved.SourceBytes != (28<<20)+5 || confirmations != 1 {
		t.Fatal(saved, err, confirmations)
	}
	pool := p.cfg.HA.Data[h.q.Set.Source].Pool
	path := p.haReadSamplePath(cfg.StoreID, pool, false)
	original, err := os.ReadFile(path)
	var sample haReadSample
	if err != nil || json.Unmarshal(original, &sample) != nil || sample.BPS <= 0 || sample.BPS != int64((28<<20)/sample.At.Sub(cut).Seconds()) {
		t.Fatal("wrong guest throughput", sample, err)
	}
	for _, other := range []string{p.haReadSamplePath(cfg.StoreID, pool, true), p.haReadSamplePath(cfg.StoreID, "other", false), p.haReadSamplePath(uuid.NewString(), pool, false)} {
		if measuredHARead(other) != 0 {
			t.Fatal("reused unrelated sample", other)
		}
	}
	unchanged := func() {
		t.Helper()
		if data, err := os.ReadFile(path); err != nil || string(data) != string(original) {
			t.Fatal("changed measurement", string(data), err)
		}
	}
	// Stall a real directory PUT, leaving the runner reader idle. Only the
	// absolute deadline passed to the store can interrupt the transfer grant.
	var started, blocked atomic.Bool
	r.capture = func(consume func(time.Time, time.Time, io.Reader) error) error {
		f, err := os.Open("/dev/urandom")
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		started.Store(true)
		return consume(cut, time.Now().Add(500*time.Millisecond), f)
	}
	parent, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	stalled := transfer.WithGrant(parent, func(work context.Context, req transfer.Request) error {
		if req.Direction == transfer.Write && started.Load() {
			blocked.Store(true)
			<-work.Done()
			return work.Err()
		}
		return nil
	}, "stall")
	if info, err := p.createHAOffsite(stalled, h, freeze, s, cfg.StoreID, opts); err == nil || info.ID != "" || parent.Err() != nil || !blocked.Load() {
		t.Fatal("stalled upload did not abort before publication", info.ID, err, parent.Err())
	}
	unchanged()
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}

	// Seed a published slot without relying on live capture being enabled.
	opts = offsite.CreateOptions{JobID: uuid.NewString(), Slot: 1, PolicyHash: strings.Repeat("a", 64)}
	seed := opts
	seed.SeriesID = vm.BackupSeries()
	first, err := s.CreateFullSeries(ctx, name, cfg.StoreID, seed, func(_ offsite.Info, save offsite.SaveDisk) (json.RawMessage, error) {
		meta := fmt.Sprintf(`{"instance":{"id":%q,"name":%q,"rootfs_size_bytes":512}}`, vm.ID, name)
		return json.RawMessage(meta), save("rootfs", 512, func(_ context.Context, w io.Writer) error {
			_, err := w.Write(make([]byte, 512))
			return err
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	h.policy = opts.PolicyHash
	r.requests = nil
	tooSlow, err := transfer.New(transfer.Limits{Rates: [4]int64{transfer.Read: 1024}}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if replay, err := p.createHAOffsite(tooSlow.Budget.Context(ctx, ""), h, freeze, s, cfg.StoreID, opts); err != nil || replay.ID != first.ID || len(r.requests) != 1 || r.requests[0].ManifestID != "" {
		t.Fatal("live slot replay", replay, err)
	}
	unchanged()
	noDump()
	r.requests = nil
	conflict := opts
	conflict.PolicyHash = strings.Repeat("b", 64)
	if _, err := p.createHAOffsite(ctx, h, freeze, s, cfg.StoreID, conflict); err == nil || len(r.requests) != 0 {
		t.Fatal("changed HA policy reached runner", err)
	}
	noDump()
	h.policy = conflict.PolicyHash
	if _, err := p.createHAOffsite(ctx, h, freeze, s, cfg.StoreID, conflict); !errors.Is(err, offsite.ErrSlotConflict) || len(r.requests) != 1 || r.requests[0].ManifestID != "" {
		t.Fatal("published slot policy conflict", err)
	}
	noDump()
	h.policy = opts.PolicyHash
	opts.Slot++
	r.requests = nil
	// The durable VM binding still has policy "none", unlike the synthetic slot.
	if _, err := p.createHAOffsite(ctx, h, freeze, s, cfg.StoreID, opts); err == nil || !strings.Contains(err.Error(), "policy changed") || len(r.requests) != 1 {
		t.Fatal("fresh slot accepted a stale policy", err)
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	vm.StartRequestID = uuid.NewString()
	if err := p.store.UpdateInstance(ctx, vm); err != nil {
		t.Fatal(err)
	}
	r.requests = nil
	if _, err := p.createHAOffsite(ctx, h, freeze, s, cfg.StoreID, opts); err == nil || len(r.requests) != 1 || r.requests[0].ManifestID != "" {
		t.Fatal("stale start reached reservation", err)
	}
	if rows, err := s.List(ctx, name); err != nil || len(rows) != 3 || rows[0].ID != first.ID || rows[1].ID != saved.ID || rows[2].ID != full.ID {
		t.Fatal("published reservation", rows, err)
	}
	if confirmations != 1 {
		t.Fatal("confirmed failed upload or existing slot", confirmations)
	}
}

func TestHAReadSampleAge(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sample.json")
	for _, tc := range []struct {
		age  time.Duration
		want int64
	}{
		{7*24*time.Hour - time.Minute, 1234}, {7*24*time.Hour + time.Minute, 0}, {-time.Minute, 0},
	} {
		if err := publishVolumeJSON(path, path, ".sample-", haReadSample{At: time.Now().Add(-tc.age), BPS: 1234}); err != nil {
			t.Fatal(err)
		}
		if got := measuredHARead(path); got != tc.want {
			t.Fatal(tc.age, got)
		}
	}
	if err := os.WriteFile(path, []byte(`{"BPS":1234`), 0600); err != nil || measuredHARead(path) != 0 {
		t.Fatal("invalid sample", err)
	}
}

func TestHAOffsiteUnboundWithoutConfig(t *testing.T) {
	p := volumeDestination(t)
	p.cfg.HA = nil
	p.vmRunner = vmrunner.NewClient(filepath.Join(t.TempDir(), "missing.sock"))
	vm := provisionTestInstance(p.cfg, "guest", model.StateStopped, time.Now())
	if err := p.store.CreateInstance(t.Context(), vm); err != nil {
		t.Fatal(err)
	}
	if _, err := p.CaptureOffsite(t.Context(), vm.Name, nil, nil); err == nil || !strings.Contains(err.Error(), "HA backup fence") {
		t.Fatal("unbound VM without runner confirmation", err)
	}
}

func TestHAOffsiteRoundTrip(t *testing.T) {
	ctx := t.Context()
	p := volumeDestination(t)
	p.cfg.Hostname, p.cfg.HA = "a", &config.HA{}
	r := &haStreamRunner{}
	p.vmRunner = r
	vm := provisionTestInstance(p.cfg, "guest", model.StateStopped, time.Now())
	vm.ID, vm.BackupSeriesID, vm.RootFSSizeBytes = uuid.NewString(), uuid.NewString(), 512
	vm.TailscaleName, vm.TailscaleIP = "original", "100.64.0.1"
	if err := p.store.CreateInstance(ctx, vm); err != nil {
		t.Fatal(err)
	}
	op, _, err := p.store.BeginHAEnable(ctx, store.HAEnableRequest{ID: uuid.NewString(), Actor: "admin", Name: vm.Name, InstanceID: vm.ID, Source: "a", Target: "b", Topology: p.cfg.HA.Digest()})
	if err != nil {
		t.Fatal(err)
	}
	c, err := json.Marshal(haConfig{Name: vm.Name, ID: vm.ID, RootBytes: 512, BackupSeries: vm.BackupSeries(), Boot: haBoot{BackupPolicy: "daily"}})
	if err != nil {
		t.Fatal(err)
	}
	q := vmrunner.HARequest{Name: vm.Name, InstanceID: vm.ID, Generation: op.Generation, Set: vmrunner.HASet{ResourceID: op.ResourceID, Topology: op.Topology, ConfigHash: fmt.Sprintf("%x", sha256.Sum256(c))}}
	for _, id := range []string{vmrunner.RootClaimID(vm.ID), "cold", "data"} {
		q.Disks = append(q.Disks, vmrunner.HADisk{ID: id, Attached: id != "cold", Block: vmrunner.BlockVolume{SizeBytes: 512}})
		q.Set.Sizes = append(q.Set.Sizes, 512)
	}
	payload, err := json.Marshal(haEnvelope{Config: c, Request: q})
	if err != nil {
		t.Fatal(err)
	}
	cfg := offsite.Config{Directory: t.TempDir()}
	s, err := offsite.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	create := func(slot int64) (offsite.Info, error) {
		return p.CreateOffsite(ctx, vm, nil, s, "", offsite.CreateOptions{Slot: slot, PolicyHash: "daily", Incremental: true, ImageMode: "delta"})
	}
	if _, err := create(1); err == nil {
		t.Fatal("pending owner authorized")
	}
	for _, step := range []string{"reserved", "allocated", "configured", "ready", "bootstrap", "synced", "copied", "owned"} {
		phase := "running"
		if step == "owned" {
			phase = "completed"
		}
		op, err = p.store.AdvanceHA(ctx, op, step, phase, string(payload))
		if err != nil {
			t.Fatal(err)
		}
	}
	if p.CheckHABackupMaintenance(ctx, vm, "store", "changed") == nil {
		t.Fatal("changed policy accepted")
	}
	first, err := create(1)
	if err != nil || first.SourceBytes != 1536 || first.Series() != vm.BackupSeriesID {
		t.Fatal(first, err)
	}
	r.probeErr = errors.New("ownership lost")
	if _, err := create(1); err == nil {
		t.Fatal("slot replay without ownership")
	}
	r.probeErr = nil
	if replay, err := create(1); err != nil || replay.ID != first.ID || r.captures != 1 {
		t.Fatal(replay, err)
	}
	r.finalErr = errors.New("lost final proof")
	if failed, err := create(2); !errors.Is(err, r.finalErr) || failed.ID != "" {
		t.Fatal(failed, err)
	}
	r.finalErr = nil
	r.truncate = true
	if failed, err := create(2); err == nil || failed.ID != "" {
		t.Fatal(failed, err)
	}
	r.truncate = false
	s, err = offsite.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if rows, err := s.List(ctx, vm.Name); err != nil || len(rows) != 1 || rows[0].ID != first.ID {
		t.Fatal(rows, err)
	}
	second, err := create(2)
	if err != nil || second.SourceBytes != 1536 || second.UploadedBytes != 0 || r.captures != 4 {
		t.Fatal(second, err)
	}
	dst := volumeDestination(t)
	err = s.Restore(ctx, second.ID, func(metadata json.RawMessage, load func(string, int64, io.Writer) error) error {
		if _, err := dst.RestoreOffsite(ctx, model.Actor{}, vm.Name, "", metadata, load); err == nil {
			return errors.New("accepted original name")
		}
		got, err := dst.RestoreOffsite(ctx, model.Actor{}, "copy", "", metadata, load)
		if err != nil {
			return err
		}
		if got.State != model.StateStopped || got.ID == vm.ID || got.BackupSeries() == vm.BackupSeries() || got.GuestNetwork != model.GuestNetworkExternalOnly || got.GuestMAC == vm.GuestMAC || got.TailscaleName != "" || got.TailscaleIP != "" || got.TailnetNodeID != "" {
			return errors.New("not an isolated restored guest")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(dst.cfg.InstancesDir(), "copy")
	checkVolumeFixture(t, root, "disk/rootfs.img", "R")
	checkVolumeFixture(t, root, "volumes/cold/data.img", "C")
	checkVolumeFixture(t, root, "volumes/data/data.img", "D")
	if vs, err := dst.ListVolumes("copy"); err != nil || !slices.Equal(vs, []VolumeInfo{{ID: "cold", SizeBytes: 512}, {ID: "data", SizeBytes: 512, Attached: true}}) {
		t.Fatal(vs, err)
	}
	p.cfg.Hostname = "b"
	if _, err := create(3); err == nil {
		t.Fatal("standby authorized")
	}
	p.cfg.Hostname = "a"
	vm.State = model.StateReady
	if err := p.store.UpdateInstance(ctx, vm); err != nil {
		t.Fatal(err)
	}
	if _, err := create(3); err == nil {
		t.Fatal("running owner authorized")
	}
}
