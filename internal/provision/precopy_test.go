package provision

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"srv/internal/model"
)

func TestPreCopyTransitions(t *testing.T) {
	for _, tc := range []struct {
		job     model.PreCopy
		phase   model.PreCopyPhase
		allowed string
	}{
		{model.PreCopy{}, model.PreCopyInitializing, "create sync pause abort"},
		{model.PreCopy{Pending: "a"}, model.PreCopySyncing, "sync confirm pause abort"},
		{model.PreCopy{Confirmed: "a", Pending: "b"}, model.PreCopySyncing, "sync confirm pause abort"},
		{model.PreCopy{Confirmed: "b", Retired: "a"}, model.PreCopyPruning, "prune pause abort cutover"},
		{model.PreCopy{Confirmed: "b"}, model.PreCopyReady, "sync pause abort cutover"},
		{model.PreCopy{Aborting: true, Pending: "b"}, model.PreCopyAborting, "abort remove"},
		{model.PreCopy{Aborting: true, Completed: true, Confirmed: "a"}, model.PreCopyCompleted, "abort remove"},
		{model.PreCopy{Completed: true}, model.PreCopyInvalid, "abort"},
		{model.PreCopy{Pending: "a", Confirmed: "a"}, model.PreCopyInvalid, "abort"},
		{model.PreCopy{Retired: "a", Confirmed: "a"}, model.PreCopyInvalid, "abort"},
		{model.PreCopy{Retired: "a", Confirmed: "b", Pending: "c"}, model.PreCopyInvalid, "abort"},
	} {
		phase := tc.job.Phase()
		if phase != tc.phase {
			t.Fatalf("%+v: got %s, want %s", tc.job, phase, tc.phase)
		}
		for _, action := range strings.Fields("create sync confirm prune pause abort remove cutover unknown") {
			allowed := preCopyAllowed(phase, "pre-"+action)
			if action == "cutover" {
				allowed = phase.CanCutover()
			}
			if allowed != strings.Contains(tc.allowed, action) {
				t.Errorf("%s: %s allowed=%t", phase, action, allowed)
			}
		}
	}
}

func TestIndexedCutoverWindow(t *testing.T) {
	ctx := t.Context()
	cfg := loadProvisionTestConfig(t, nil)
	p := &Provisioner{cfg: cfg, store: newProvisionTestStore(t, cfg)}
	now := time.Now().UTC()
	inst := provisionTestInstance(cfg, "source", model.StateReady, now)
	inst.LogPath = filepath.Join(t.TempDir(), "guest.log")
	if err := p.store.CreateInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	j := model.PreCopy{ID: "job", InstanceID: inst.ID, Confirmed: "snapshot", Generation: 2, Inventory: "set", BlockVerify: "incremental",
		ConfirmedAt: now.Add(-20 * time.Second).Format(time.RFC3339Nano), RoundStarted: now.Add(-25 * time.Second).UnixNano(), LastStarted: now.Add(-35 * time.Second).UnixNano(),
		Sample: model.PreCopySample{Bytes: 1 << 20, Transfer: time.Second, Elapsed: 5 * time.Second}}
	j.Sample.SourceIndex.IndexTime = time.Second
	j.Sample.TargetIndex = model.IndexWork{IndexTime: time.Second, DeltaTime: time.Second}
	j.Estimate, _ = estimateDowntime(j, 0, now.Add(-20*time.Second))
	if err := os.WriteFile(inst.LogPath, make([]byte, 1<<20), 0600); err != nil {
		t.Fatal(err)
	}
	for _, budget := range []time.Duration{0, 2 * time.Minute} {
		j.Budget, j.Storage = budget, "btrfs"
		if budget == 0 {
			j.Storage = "thin" // No root rates recorded without a budget.
		}
		if err := p.store.SavePreCopy(ctx, j); err != nil {
			t.Fatal(err)
		}
		fresh, err := p.AdvancePreCopy(ctx, inst, "pre-window", j, nil)
		// Two extra dirty intervals cost 21s, the additional MiB costs 7.5s.
		if err != nil || fresh.VerifyWindow() < j.VerifyWindow()+28500*time.Millisecond {
			t.Fatalf("budget=%s: confirmed=%s fresh=%s: %v", j.Budget, j.VerifyWindow(), fresh.VerifyWindow(), err)
		}
		if got, err := p.store.PreCopy(ctx, inst.ID); err != nil || got != j {
			t.Fatalf("window query changed journal: %+v, %v", got, err)
		}
	}
}

func TestIndexedDowntimeEstimate(t *testing.T) {
	start := time.Unix(100, 0)
	j := model.PreCopy{Generation: 2, Inventory: "set", BlockVerify: "incremental", RoundStarted: start.UnixNano(), LastStarted: start.Add(-10 * time.Second).UnixNano(),
		Sample: model.PreCopySample{Bytes: 1 << 20, Transfer: time.Second, Elapsed: 5 * time.Second}}
	now := start.Add(5 * time.Second)
	if est, _ := estimateDowntime(j, 0, now); est != 0 {
		t.Fatal("accepted missing delta costs")
	}
	j.Sample.SourceIndex.IndexTime = time.Second
	j.Sample.TargetIndex = model.IndexWork{IndexTime: time.Second, DeltaTime: time.Second}
	// Two dirty intervals: reserve 15, non-stream 4, transfer (1+5)*1.5,
	// publish 5 and an additional 3 seconds of local verification.
	if est, _ := estimateDowntime(j, 0, now); est != 36*time.Second {
		t.Fatal(est)
	}
	j.Sample.Bytes--
	if est, _ := estimateDowntime(j, 0, now); est != 0 {
		t.Fatal("extrapolated a small sample")
	}
}

func TestDowntimeEstimate(t *testing.T) {
	start := time.Unix(100, 0)
	j := model.PreCopy{Generation: 2, RoundStarted: start.UnixNano(), LastStarted: start.Add(-30 * time.Second).UnixNano(), RemainingBytes: 300,
		Sample: model.PreCopySample{Bytes: 100, Transfer: 2 * time.Second, Elapsed: 5 * time.Second}}
	// 15s fixed, 3s non-stream, 2s stream plus 300 extra bytes at the
	// acknowledged 20 B/s with 50% reserve, and 5s for publish verification.
	if got, _ := estimateDowntime(j, 0, start.Add(5*time.Second)); got != 48500*time.Millisecond {
		t.Fatal(got)
	}
	// Only the three seconds through receiver acknowledgement scale with
	// extra bytes. Impossible timings must keep the legacy whole-round cost.
	for ack, want := range map[time.Duration]time.Duration{
		3 * time.Second: 39500 * time.Millisecond,
		time.Second:     48500 * time.Millisecond,
		6 * time.Second: 48500 * time.Millisecond,
	} {
		j.Sample.Acknowledged = ack
		if got, _ := estimateDowntime(j, 0, start.Add(5*time.Second)); got != want {
			t.Fatalf("ack %v: got %v, want %v", ack, got, want)
		}
	}
	j.Sample.Acknowledged = 0
	// 45s plus shutdown now spans two snapshot intervals.
	if got, _ := estimateDowntime(j, 0, start.Add(45*time.Second)); got != 56*time.Second {
		t.Fatal(got)
	}
	if got, _ := estimateDowntime(j, 0, start.Add(-time.Second)); got != 0 {
		t.Fatal(got)
	}
	// A 4 KiB delta with 100ms overhead must not multiply setup by 256
	// when the preceding bulk transfer already measured 5 MiB/s end to end.
	j.Sample = model.PreCopySample{Bytes: 4096, Transfer: time.Millisecond, Elapsed: 101 * time.Millisecond}
	j.BulkSample = model.PreCopySample{Bytes: 10 << 20, Transfer: time.Second, Elapsed: 2 * time.Second}
	j.BulkConfirmedAt = start.Add(-30 * time.Second).Format(time.RFC3339Nano)
	j.RemainingBytes = 1 << 20
	if got, _ := estimateDowntime(j, 0, start); got != 15502500*time.Microsecond {
		t.Fatal(got)
	}
	if got, why := estimateDowntime(j, 0, start.Add(31*time.Second)); got != 0 || !strings.Contains(why, "1 MiB") {
		t.Fatal("stale bulk measurement", got)
	}
	j.RemainingBytes = 4096
	if got, _ := estimateDowntime(j, 0, start.Add(31*time.Second)); got <= 0 {
		t.Fatal("small logs should not require a bulk measurement")
	}
	j.Sample.Bytes = 0
	if got, _ := estimateDowntime(j, 0, start); got != 0 {
		t.Fatal(got)
	}
}

func TestDowntimeTargetLV(t *testing.T) {
	now := time.Unix(100, 0)
	j := model.PreCopy{Inventory: "set", Storage: "thin", Generation: 2, RoundStarted: now.UnixNano(), LastStarted: now.Add(-time.Minute).UnixNano(),
		Sample: model.PreCopySample{Bytes: 512, Transfer: time.Second, Elapsed: 2 * time.Second, SlowestDisk: "volume-data", DiskElapsed: time.Second}}
	const size = 16 << 20
	if got, err := (&Provisioner{}).cutoverBytes(model.Instance{RootFSSizeBytes: size}, j); err != nil || got != 0 {
		t.Fatal(got, err)
	}
	for _, rates := range []model.MigrationRootRates{
		{StagingRead: 8 << 20, PoolWrite: 4 << 20, PoolRead: 2 << 20},
		{StagingRead: 4 << 20, PoolWrite: 8 << 20, PoolRead: 2 << 20},
	} {
		j.RootRates = rates
		// 19.5s stream and reserve + (4s copy + 8s readback) * 1.5.
		if got, detail := estimateDowntime(j, size, now); got != 37500*time.Millisecond || !strings.Contains(detail, "limiting-disk=rootfs pool=thin root-copy=4s root-readback=8s") {
			t.Fatal(got, detail)
		}
		j.Sample.Bytes = 1 << 30 // Faster network must not reduce local I/O time.
	}
	for _, rates := range []model.MigrationRootRates{
		{PoolWrite: 1, PoolRead: 1}, {StagingRead: 1, PoolWrite: -1, PoolRead: 1}, {StagingRead: 1, PoolWrite: 1},
	} {
		j.RootRates = rates
		if got, why := estimateDowntime(j, size, now); got != 0 || !strings.Contains(why, "unknown target") {
			t.Fatal(got, why)
		}
	}
	j.Storage = "btrfs"
	if got, detail := estimateDowntime(j, size, now); got != 19500*time.Millisecond || !strings.Contains(detail, "limiting-disk=volume-data") {
		t.Fatal(got, detail)
	}
}

func TestRetirePendingKeepsConfirmedParent(t *testing.T) {
	ctx := t.Context()
	cfg := loadProvisionTestConfig(t, nil)
	p := &Provisioner{cfg: cfg, store: newProvisionTestStore(t, cfg)}
	inst := provisionTestInstance(cfg, "source", model.StateReady, time.Now().UTC())
	j := model.PreCopy{ID: "job", InstanceID: inst.ID, Inventory: "set", BlockVerify: "incremental", Generation: 4, Confirmed: "parent", Pending: "expired", RoundStarted: 123}
	if err := p.store.SavePreCopy(ctx, j); err != nil {
		t.Fatal(err)
	}
	retired, err := p.AdvancePreCopy(ctx, inst, "pre-retire-pending", j, nil)
	if err != nil || retired.Confirmed != j.Confirmed || retired.Retired != j.Pending || retired.Pending != "" || retired.RoundStarted != 0 {
		t.Fatal(retired, err)
	}
	if _, err := p.AdvancePreCopy(ctx, inst, "pre-confirm", j, nil); err == nil {
		t.Fatal("accepted stale confirmation")
	}
	stored, err := p.store.PreCopy(ctx, inst.ID)
	if err != nil || stored != retired {
		t.Fatal(stored, err)
	}
	ready, err := p.AdvancePreCopy(ctx, inst, "pre-prune", stored, nil)
	if err != nil || ready.Phase() != model.PreCopyReady || ready.Generation != 4 || ready.Confirmed != j.Confirmed {
		t.Fatal(ready, err)
	}
}

func TestPreCopyConfirmationWithoutBudget(t *testing.T) {
	ctx := t.Context()
	cfg := loadProvisionTestConfig(t, nil)
	p := &Provisioner{cfg: cfg, store: newProvisionTestStore(t, cfg)}
	inst := provisionTestInstance(cfg, "source", model.StateReady, time.Now().UTC())
	inst.StartRequestID = "boot"
	if err := p.store.CreateInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(cfg.InstancesDir(), inst.Name)
	writeVolumeFixture(t, dir, "serial.log", "a")
	j := model.PreCopy{InstanceID: inst.ID, Target: "b", Coordinator: "front", CoordinatorLogin: "user"}
	advance := func(action string, sample *model.PreCopySample) {
		t.Helper()
		var err error
		j, err = p.AdvancePreCopy(ctx, inst, action, j, sample)
		if err != nil {
			t.Fatal(err)
		}
	}
	advance("pre-create", nil)
	bulk := model.PreCopySample{Bytes: 1 << 20, Transfer: time.Millisecond, Acknowledged: time.Second, Elapsed: time.Minute}
	advance("pre-confirm", &bulk)
	bulk.Acknowledged = 0
	if j.Sample != bulk || j.BulkSample != bulk {
		t.Fatal("trusted acknowledgement outside source round", j)
	}
	if j.RemainingBytes != 512 || j.BulkConfirmedAt == "" || j.BulkConfirmedAt != j.ConfirmedAt || j.Coordinator != "front" || j.CoordinatorLogin != "user" {
		t.Fatal(j)
	}
	first := j.ConfirmedAt
	advance("pre-sync", nil)
	writeVolumeFixture(t, dir, "volumes/db/data.img", "ab")
	advance("pre-confirm", &model.PreCopySample{Bytes: 512, Transfer: time.Millisecond, Elapsed: time.Second})
	if j.RemainingBytes != 1536 || j.BulkSample != bulk || j.BulkConfirmedAt != first {
		t.Fatal(j)
	}
	advance("pre-prune", nil)
	j.BulkConfirmedAt = time.Now().Add(-2 * time.Minute).Format(time.RFC3339Nano)
	j.Budget = time.Hour
	if err := p.store.SavePreCopy(ctx, j); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(filepath.Join(dir, "volumes/db/data.img"), 2<<20); err != nil {
		t.Fatal(err)
	}
	advance("pre-sync", nil)
	advance("pre-sync", nil) // Retry after a lost acknowledgement.
	advance("pre-confirm", &model.PreCopySample{Bytes: 1 << 20, Transfer: time.Millisecond, Elapsed: time.Millisecond})
	for round := range 2 {
		advance("pre-prune", nil)
		advance("pre-sync", nil)
		advance("pre-confirm", &model.PreCopySample{Bytes: 512, Transfer: time.Millisecond, Elapsed: time.Second})
		if round == 0 && j.LastStarted != 0 {
			t.Fatal("reused snapshot timing after retry", j)
		}
	}
	if j.LastStarted <= 0 || j.RemainingBytes < 2<<20 || j.Estimate != 0 || j.BulkSample != bulk {
		t.Fatal("duplicate receive refreshed expired throughput", j)
	}
}

func TestPreCopyLVRateJournal(t *testing.T) {
	ctx := t.Context()
	cfg := loadProvisionTestConfig(t, nil)
	p := &Provisioner{cfg: cfg, store: newProvisionTestStore(t, cfg)}
	inst := provisionTestInstance(cfg, "source", model.StateReady, time.Now().UTC())
	inst.StartRequestID = "boot"
	if err := p.store.CreateInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	j := model.PreCopy{InstanceID: inst.ID, Target: "b", DiskSets: true, Storage: "thin", Budget: time.Minute}
	if _, err := p.AdvancePreCopy(ctx, inst, "pre-create", j, nil); err == nil || !strings.Contains(err.Error(), "staging read") {
		t.Fatal(err)
	}
	rates := model.MigrationRootRates{StagingRead: 128 << 20, PoolWrite: 32 << 20, PoolRead: 64 << 20}
	j.RootRates = rates
	sample := model.PreCopySample{Bytes: 512, Transfer: time.Second, Elapsed: 2 * time.Second}
	for _, action := range []string{"pre-create", "pre-confirm", "pre-sync", "pre-confirm"} {
		if _, err := p.AdvancePreCopy(ctx, inst, action, j, &sample); err != nil {
			t.Fatal(action, err)
		}
		var err error
		j, err = p.store.PreCopy(ctx, inst.ID)
		if err != nil || j.RootRates != rates || j.RemainingBytes != 0 {
			t.Fatal(action, j, err)
		}
	}
	if err := p.checkDowntime(inst, &j); err == nil || !strings.Contains(err.Error(), "limiting-disk=rootfs") {
		t.Fatal(j, err)
	}
}

func TestPreCopyBudgetDependsOnDirtyRate(t *testing.T) {
	// Admission delayed the first snapshot by 60s in both cases. Only the
	// interval over which the guests dirtied 1 MiB differs.
	for _, tc := range []struct {
		name    string
		gap     time.Duration
		cutover bool
		ack     time.Duration
	}{{"quiet", time.Minute, true, 0}, {"busy", 2 * time.Second, false, 0},
		{"long transfer", 2 * time.Second, true, 20 * time.Second},
		{"impossible transfer", 2 * time.Second, false, time.Minute}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			cfg := loadProvisionTestConfig(t, nil)
			p := &Provisioner{cfg: cfg, store: newProvisionTestStore(t, cfg), vmRunner: migrationRunner{}, networkHelper: noopNetworkHelper{}}
			now := time.Now().UTC()
			i := provisionTestInstance(cfg, "source", model.StateReady, now)
			i.StartRequestID = "running"
			if err := os.MkdirAll(filepath.Dir(i.RootFSPath), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(i.RootFSPath, []byte("disk"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := p.store.CreateInstance(ctx, i); err != nil {
				t.Fatal(err)
			}
			start := now.Add(-2 * time.Second)
			first := start.Add(-tc.gap)
			j := model.PreCopy{ID: "job", Name: i.Name, InstanceID: i.ID, StartID: i.StartRequestID, Target: "b",
				Generation: 1, Confirmed: "base", ConfirmedAt: first.Format(time.RFC3339Nano),
				Sample:       model.PreCopySample{Bytes: 1 << 20, Transfer: time.Second, Acknowledged: tc.ack, Elapsed: tc.ack + time.Second},
				RoundStarted: first.Add(-time.Minute).UnixNano(), Budget: 25 * time.Second}
			if err := p.store.SavePreCopy(ctx, j); err != nil {
				t.Fatal(err)
			}
			j, err := p.AdvancePreCopy(ctx, i, "pre-sync", j, nil)
			if err != nil {
				t.Fatal(err)
			}
			j.RoundStarted = start.UnixNano() // Simulate the round without sleeping.
			if err := p.store.SavePreCopy(ctx, j); err != nil {
				t.Fatal(err)
			}
			sample := model.PreCopySample{Bytes: 1 << 20, Transfer: time.Second, Elapsed: 2 * time.Second}
			j, err = p.AdvancePreCopy(ctx, i, "pre-confirm", j, &sample)
			if err != nil {
				t.Fatal(err)
			}
			j, err = p.AdvancePreCopy(ctx, i, "pre-prune", j, nil)
			if err != nil {
				t.Fatal(err)
			}
			m, err := p.PreparePreCopy(ctx, i.Name, j.Target, j.ID, j.Confirmed, ImportOptions{})
			if tc.cutover {
				if err != nil || m.Phase != "prepared" || !m.WasRunning {
					t.Fatal(m, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "exceeds 25s") {
				t.Fatal("high dirty rate allowed cutover", m, err)
			}
			if j.Estimate <= j.Budget || j.LastStarted != first.UnixNano() {
				t.Fatal("expected over-budget estimate from the previous confirmation", j)
			}
			if _, err := p.MigrationStatus(ctx, i.Name); !errors.Is(err, sql.ErrNoRows) {
				t.Fatal("unexpected source fence", err)
			}
			if current, err := p.store.GetInstance(ctx, i.Name); err != nil || current.State != model.StateReady || current.StartRequestID != i.StartRequestID {
				t.Fatal("source changed", current, err)
			}
		})
	}
}

func TestPreparePreCopyRechecksDowntimeBeforeFence(t *testing.T) {
	for _, tc := range []struct{ name, path string }{
		{"stale", ""},
		{"missing sample", ""},
		{"buffered delta", ""},
		{"delayed bulk acknowledgement", ""},
		{"expired bulk", ""},
		{"serial log", "serial.log"},
		{"growth during capacity check", "serial.log"},
		{"runtime log", "firecracker.log"},
		{"attached", "volumes/db/data.img"},
		{"detached", "volumes/archive/data.img"},
		{"volume backup", "volumes/db/backup.img"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			cfg := loadProvisionTestConfig(t, nil)
			p := &Provisioner{cfg: cfg, store: newProvisionTestStore(t, cfg), vmRunner: panicVMRunner{t}}
			now := time.Now().UTC()
			inst := provisionTestInstance(cfg, "source", model.StateReady, now)
			inst.StartRequestID = "boot"
			if err := p.store.CreateInstance(ctx, inst); err != nil {
				t.Fatal(err)
			}
			dir := filepath.Join(cfg.InstancesDir(), inst.Name)
			if tc.name == "attached" {
				writeVolumeFixture(t, dir, "volumes/db/attached", "")
			}
			if tc.name == "volume backup" {
				writeVolumeFixture(t, dir, "volumes/db/data.img", "a")
			} else if tc.path != "" {
				writeVolumeFixture(t, dir, tc.path, "a")
			}
			// A 512-byte payload fits (22.5s); another 512 bytes costs 3s.
			j := model.PreCopy{
				ID: "job", InstanceID: inst.ID, StartID: inst.StartRequestID, Target: "b",
				Generation: 2, Confirmed: "second", ConfirmedAt: now.Format(time.RFC3339Nano),
				LastStarted: now.Add(-time.Minute).UnixNano(), RoundStarted: now.Add(-2 * time.Second).UnixNano(),
				Budget: 23 * time.Second, Sample: model.PreCopySample{Bytes: 512, Transfer: time.Second, Elapsed: 2 * time.Second},
			}
			if tc.path != "" {
				j.RemainingBytes = 512
			}
			j.Estimate, j.EstimateDetail = estimateDowntime(j, inst.RootFSSizeBytes, now)
			if err := p.checkDowntime(inst, &j); err != nil {
				t.Fatalf("initial estimate should fit: %v", err)
			}
			want := "downtime estimate 25.5s"
			switch tc.name {
			case "growth during capacity check":
				writeVolumeFixture(t, dir, "volumes/db/data.img", "a")
				j.DiskSets = true
				plan, err := p.migrationPlan(inst, j)
				if err != nil {
					t.Fatal(err)
				}
				j.Inventory = plan.Identity()
				p.vmRunner = cutoverRunner{ready: func() {
					writeVolumeFixture(t, dir, tc.path, "ab")
				}}
			case "buffered delta", "delayed bulk acknowledgement", "expired bulk":
				writeVolumeFixture(t, dir, "volumes/db/data.img", "a")
				if err := os.Truncate(filepath.Join(dir, "volumes/db/data.img"), 16<<20); err != nil {
					t.Fatal(err)
				}
				j.Sample = model.PreCopySample{Bytes: 4096, Transfer: time.Microsecond, Elapsed: time.Second}
				want = "downtime estimate 0s"
				if tc.name != "buffered delta" {
					j.BulkSample = model.PreCopySample{Bytes: 1 << 20, Transfer: time.Millisecond, Elapsed: time.Second}
					j.BulkConfirmedAt = now.Add(-2 * time.Minute).Format(time.RFC3339Nano)
					if tc.name == "delayed bulk acknowledgement" {
						j.BulkConfirmedAt = now.Add(-10 * time.Second).Format(time.RFC3339Nano)
						want = "downtime estimate 41.0000005s"
					}
				}
			case "stale":
				j.ConfirmedAt = now.Add(-2 * time.Minute).Format(time.RFC3339Nano)
				want = "stale downtime estimate"
			case "missing sample":
				j.Sample = model.PreCopySample{}
				want = "downtime estimate 0s"
			case "volume backup":
				writeVolumeFixture(t, dir, tc.path, "b")
			default:
				writeVolumeFixture(t, dir, tc.path, "ab")
			}
			if err := p.store.SavePreCopy(ctx, j); err != nil {
				t.Fatal(err)
			}
			if _, err := p.PreparePreCopy(ctx, inst.Name, j.Target, j.ID, j.Confirmed, ImportOptions{}); err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("want %q, got %v", want, err)
			}
			if _, err := p.store.GetMigration(ctx, inst.ID); !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("expected no migration fence, got %v", err)
			}
		})
	}
}
