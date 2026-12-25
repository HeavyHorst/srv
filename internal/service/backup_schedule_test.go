package service

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"srv/internal/model"
	"srv/internal/offsite"
	"srv/internal/provision"
	"srv/internal/store"
)

func TestBackupScheduleInventory(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	a := &App{store: st, log: slog.Default()}
	a.cfg.AdminUsers = []string{"admin"}
	defer a.backupJobs.shutdown()
	path := filepath.Join(dir, "stores.json")
	write := func(path, text string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	command := func(cmd string) (commandResult, error) {
		return a.cmdOffsiteBackup(ctx, model.Actor{UserLogin: "admin"}, strings.Fields("backup "+cmd), outputFormatJSON, path)
	}
	write(path, fmt.Sprintf(`{"s":{"directory":%q}}`, filepath.Join(dir, "archive")))
	res, err := command("init --store s")
	var result struct {
		ID string `json:"store_id"`
	}
	if err != nil || json.Unmarshal([]byte(res.stdout), &result) != nil || result.ID == "" {
		t.Fatal(res, err)
	}
	write(path, fmt.Sprintf(`{"s":{"directory":%q,"store_id":%q}}`, filepath.Join(dir, "archive"), result.ID))
	write(filepath.Join(dir, "backup-policies.json"), `{"default":"normal","overrides":{"ignored":"exclude"},"policies":{"normal":{"store":"s","every_hours":24,"keep_days":30,"restore_test_days":7}}}`)
	for _, name := range []string{"busy", "ignored", "orb"} {
		vm := serviceTestInstance(name, model.StateStopped, time.Now())
		vm.ID = uuid.NewString()
		if name == "orb" {
			vm.Kind = model.KindOrb
		}
		if err := st.CreateInstance(ctx, vm); err != nil {
			t.Fatal(err)
		}
	}
	defer a.lockInstance("busy")()
	if err := a.backupTick(ctx, path); err != nil {
		t.Fatal(err)
	}
	res, err = command("schedule")
	var report struct{ Instances []scheduleRow }
	if err != nil || json.Unmarshal([]byte(res.stdout), &report) != nil || len(report.Instances) != 2 || len(a.backupJobs.jobs) != 1 {
		t.Fatal(res, err)
	}
	for _, row := range report.Instances {
		switch row.Name {
		case "ignored":
			if row.Policy != "exclude" || row.Job != "" {
				t.Fatal(row)
			}
		case "busy":
			if row.Job == "" || !strings.Contains(row.Problem, "busy") || row.Next.IsZero() {
				t.Fatal(row)
			}
		default:
			t.Fatal(row)
		}
	}
	for _, cmd := range []string{"vacuum --store s --keep-days 7 --wait", "create busy --store s --automatic --wait"} {
		if _, err := command(cmd); err == nil || !strings.Contains(err.Error(), "legacy") {
			t.Fatal(cmd, err)
		}
	}
	// A queued VM may be excluded while a preceding VM is uploading.
	plan, err := offsite.ReadSchedule(path)
	if err != nil {
		t.Fatal(err)
	}
	p, err := plan.Resolve(path, "queued")
	if err != nil {
		t.Fatal(err)
	}
	vm := serviceTestInstance("queued", model.StateStopping, time.Now())
	vm.ID = uuid.NewString()
	if err = st.CreateInstance(ctx, vm); err != nil {
		t.Fatal(err)
	}
	s, err := offsite.Open(p.Config)
	if err != nil {
		t.Fatal(err)
	}
	cfg := loadServiceTestConfig(t, nil)
	cfg.VMRunnerSocketPath = serviceTestColdRunner(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/vm/ha-unbound-v1/queued" {
			t.Errorf("unexpected runner request %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	a.provisioner, err = provision.New(cfg, a.log, st)
	if err != nil {
		t.Fatal(err)
	}
	create := func(opts offsite.CreateOptions) offsite.Info {
		t.Helper()
		i, err := s.CreateSeries(ctx, vm.Name, opts, func(save offsite.SaveDisk, _ *offsite.DeltaWriter) (json.RawMessage, error) {
			if opts.Slot != 0 {
				// The writer has the publication lock but hasn't committed this slot.
				rows := []scheduleRow{{Series: vm.ID}}
				scheduleStatus(ctx, []statusRequest{{p: p}}, false, rows)
				if row := rows[0]; row.Problem != "" || row.Next.Unix() != opts.Slot || row.Test.IsZero() {
					t.Fatal("watcher during capture", row)
				}
			}
			meta := fmt.Sprintf(`{"version":6,"exported_at":"2026-01-02T00:00:00Z","files":{"rootfs":"rootfs.img"},"instance":{"id":%q,"name":"queued","created_at":"2026-01-01T00:00:00Z","rootfs_size_bytes":4}}`, vm.ID)
			return json.RawMessage(meta), save("rootfs", 4, func(_ context.Context, w io.Writer) error { _, err := io.WriteString(w, "disk"); return err })
		})
		if err != nil {
			t.Fatal(err)
		}
		return i
	}
	create(offsite.CreateOptions{})
	policyFile := filepath.Join(dir, "backup-policies.json")
	data, err := os.ReadFile(policyFile)
	if err != nil {
		t.Fatal(err)
	}
	write(policyFile, strings.Replace(string(data), "ignored", "queued", 1))
	var run scheduledRun
	if err = a.runScheduled(ctx, path, vm, p, time.Now(), &run); err == nil || !strings.Contains(err.Error(), "policy changed") {
		t.Fatal(err)
	}
	if _, last, err := s.SeriesStatus(ctx, vm.ID); err != nil || !last.IsZero() {
		t.Fatal("ran an excluded drill", last, err)
	}
	write(policyFile, string(data))
	receipt := model.ImportReceipt{InstanceID: vm.ID, Token: "token", Phase: "imported", SourceInstanceID: uuid.NewString(), MigrationPeer: "peer", BackupSeriesID: vm.ID, OffsiteBinding: p.Hash}
	if err := st.PutImportReceipt(ctx, receipt); err != nil {
		t.Fatal(err)
	}
	if err := st.GrantMigrationStart(ctx, vm, "token", "peer", "login"); err != nil {
		t.Fatal(err)
	}
	if err := st.ConfirmBackupSeries(ctx, vm.ID, receipt.SourceInstanceID, "token", "peer", p.Hash); err != nil {
		t.Fatal(err)
	}
	if err := a.runScheduled(ctx, path, vm, p, time.Now(), &run); err == nil || !strings.Contains(err.Error(), "migration start pending") {
		t.Fatal("scheduler took the migration start window", err)
	}
	if _, last, err := s.SeriesStatus(ctx, vm.ID); err != nil || !last.IsZero() {
		t.Fatal("ran a drill before migration start", last, err)
	}
	if err := st.ConsumeMigrationStart(ctx, vm, "token", "peer", "login"); err != nil {
		t.Fatal(err)
	}
	if err = a.runScheduled(ctx, path, vm, p, time.Now(), &run); err == nil || !strings.Contains(err.Error(), "ready or stopped") {
		t.Fatal(err)
	}
	if _, last, err := s.SeriesStatus(ctx, vm.ID); err != nil || last.IsZero() {
		t.Fatal("blocked capture suppressed drill", last, err)
	}

	// The slot has already been published. A second client fails a drill
	// after the local scheduler cached success. Repair the receipt, without
	// another capture (the VM still cannot supply live disks).
	slot := p.Slot(time.Now())
	i := create(offsite.CreateOptions{SeriesID: vm.ID, Slot: slot, PolicyHash: p.Hash})
	next := time.Unix(slot+int64(p.EveryHours)*3600, 0)
	status := func(policy offsite.Assignment, dry bool) scheduleRow {
		rows := []scheduleRow{{Series: vm.ID}}
		scheduleStatus(ctx, []statusRequest{{p: policy, runningHA: true}}, dry, rows)
		return rows[0]
	}
	cached := scheduledRun{store: result.ID, hash: p.Hash, job: "published", slot: slot, next: time.Now().Add(time.Hour)}
	a.backupSchedule.set(vm.ID, cached)
	other, err := offsite.Open(p.Config)
	if err != nil {
		t.Fatal(err)
	}
	if err := other.RestoreTest(ctx, i.ID, func(json.RawMessage) error {
		// The drill holds the lock and has already revoked its receipt.
		if row := status(p, false); row.Problem != "" || !row.Next.Equal(next) || !row.Test.IsZero() {
			t.Fatal("watcher missed revocation", row)
		}
		return context.Canceled
	}); err == nil {
		t.Fatal("unexpected drill success")
	}
	if _, last, err := s.SeriesStatus(ctx, vm.ID); err != nil || !last.IsZero() {
		t.Fatal("stale receipt", last, err)
	}
	if err := a.backupTick(ctx, path); err != nil {
		t.Fatal(err)
	}
	if _, last, err := s.SeriesStatus(ctx, vm.ID); err != nil || last.IsZero() {
		t.Fatal("ignored remote revocation", last, err)
	}
	if _, err := command("restore-test " + i.ID + " --store s --wait"); err != nil {
		t.Fatal(err)
	}
	if !a.backupSchedule.get(vm.ID).next.IsZero() {
		t.Fatal("explicit drill left stale cache")
	}
	manual := create(offsite.CreateOptions{SeriesID: vm.ID})
	for _, dry := range []bool{false, true} {
		row := status(p, dry)
		if !row.Last.Equal(manual.CreatedAt) || !row.Next.Equal(next) || row.Test.IsZero() {
			t.Fatal("manual backup hid scheduled slot", row)
		}
		if !dry && row.Problem != "" || dry && (row.Preview != nil || row.Problem != offsite.ErrPolicyConflict.Error()) {
			t.Fatal("unexpected retention status", row)
		}
		changed := p
		changed.Hash = "different"
		if row := status(changed, dry); row.Problem != offsite.ErrSlotConflict.Error() || !row.Next.IsZero() || !row.Last.Equal(manual.CreatedAt) || row.Test.IsZero() {
			t.Fatal("same slot under a different policy", row)
		}
	}
	missing := p
	missing.Config.Directory = filepath.Join(dir, "unavailable")
	if row := status(missing, false); row.Problem == "" || !row.Next.IsZero() {
		t.Fatal("reported coverage for unreachable store", row)
	}
	if _, err := os.Stat(missing.Config.Directory); !os.IsNotExist(err) {
		t.Fatal("observer created a directory", err)
	}
	for range 3 {
		if err := a.backupTick(ctx, path); err != nil {
			t.Fatal(err)
		}
		got := a.backupSchedule.get(vm.ID)
		if got.job != cached.job || !strings.Contains(got.problem, "conflicting policy") || !got.next.After(time.Now()) {
			t.Fatal("manual generation caused capture replay", got)
		}
	}
	if all, err := s.List(ctx, vm.Name); err != nil || len(all) != 3 {
		t.Fatal(all, err)
	}
	// A wall-clock jump can start a new slot before the monotonic retry
	// deadline of the previous slot. The current backup is already published.
	cached.slot -= int64(p.EveryHours) * 3600
	cached.problem = "previous maintenance failed"
	a.backupSchedule.set(vm.ID, cached)
	if err := a.backupTick(ctx, path); err != nil {
		t.Fatal(err)
	}
	if got := a.backupSchedule.get(vm.ID); got.job == cached.job {
		t.Fatal("previous maintenance retry blocked the next backup slot", got)
	}
}
