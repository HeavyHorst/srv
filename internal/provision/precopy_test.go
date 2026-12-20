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

func TestDowntimeEstimate(t *testing.T) {
	start := time.Unix(100, 0)
	j := model.PreCopy{Generation: 2, RoundStarted: start.UnixNano(), LastStarted: start.Add(-30 * time.Second).UnixNano(), RemainingBytes: 300,
		Sample: model.PreCopySample{Bytes: 100, Transfer: 2 * time.Second, Elapsed: 5 * time.Second}}
	// 15s fixed, 3s non-stream, 2s stream plus 300 extra bytes at the
	// acknowledged 20 B/s with 50% reserve, and 5s for publish verification.
	if got := estimateDowntime(j, start.Add(5*time.Second)); got != 48500*time.Millisecond {
		t.Fatal(got)
	}
	// 45s plus shutdown now spans two snapshot intervals.
	if got := estimateDowntime(j, start.Add(45*time.Second)); got != 56*time.Second {
		t.Fatal(got)
	}
	if got := estimateDowntime(j, start.Add(-time.Second)); got != 0 {
		t.Fatal(got)
	}
	// A 4 KiB delta with 100ms overhead must not multiply setup by 256
	// when the preceding bulk transfer already measured 5 MiB/s end to end.
	j.Sample = model.PreCopySample{Bytes: 4096, Transfer: time.Millisecond, Elapsed: 101 * time.Millisecond}
	j.BulkSample = model.PreCopySample{Bytes: 10 << 20, Transfer: time.Second, Elapsed: 2 * time.Second}
	j.BulkConfirmedAt = start.Add(-30 * time.Second).Format(time.RFC3339Nano)
	j.RemainingBytes = 1 << 20
	if got := estimateDowntime(j, start); got != 15502500*time.Microsecond {
		t.Fatal(got)
	}
	if got := estimateDowntime(j, start.Add(31*time.Second)); got != 0 {
		t.Fatal("stale bulk measurement", got)
	}
	j.RemainingBytes = 4096
	if got := estimateDowntime(j, start.Add(31*time.Second)); got <= 0 {
		t.Fatal("small logs should not require a bulk measurement")
	}
	j.Sample.Bytes = 0
	if got := estimateDowntime(j, start); got != 0 {
		t.Fatal(got)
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
	bulk := model.PreCopySample{Bytes: 1 << 20, Transfer: time.Millisecond, Elapsed: time.Second}
	advance("pre-confirm", &bulk)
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

func TestPreCopyBudgetDependsOnDirtyRate(t *testing.T) {
	// Admission delayed the first snapshot by 60s in both cases. Only the
	// interval over which the guests dirtied 1 MiB differs.
	for _, tc := range []struct {
		name    string
		gap     time.Duration
		cutover bool
	}{{"quiet", time.Minute, true}, {"busy", 2 * time.Second, false}} {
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
			j.Estimate = estimateDowntime(j, now)
			if err := p.checkDowntime(inst, j); err != nil {
				t.Fatalf("initial estimate should fit: %v", err)
			}
			want := "downtime estimate 25.5s"
			switch tc.name {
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
