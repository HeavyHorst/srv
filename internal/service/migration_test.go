package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"srv/internal/front"
	"srv/internal/model"
	"srv/internal/provision"
	"srv/internal/store"
	"srv/internal/transfer"
)

func TestMigrationRootRates(t *testing.T) {
	s, err := transfer.New(transfer.Limits{Rates: [4]int64{transfer.Read: 2000, transfer.Write: 500, transfer.Receive: 10}},
		map[string]transfer.Group{"default": {Read: "400B/s"}, "ssd": {Read: "1000B/s", Write: "800B/s"}}, map[string]string{"thin": "ssd"})
	if err != nil {
		t.Fatal(err)
	}
	var a App
	policy := make(chan transfer.Status, 1)
	a.cfg.VMRunnerSocketPath = serviceTestColdRunner(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(<-policy)
	})
	policy <- transfer.Status{Budget: s.Budget}
	if got, err := a.migrationRootRates(t.Context(), "thin"); err != nil || got != (model.MigrationRootRates{StagingRead: 400, PoolWrite: 500, PoolRead: 1000}) {
		t.Fatal(got, err)
	}
	policy <- transfer.Status{Budget: transfer.Budget{Rates: map[string][4]int64{"": {transfer.Read: 300, transfer.Write: 200}}}}
	if got, err := a.migrationRootRates(t.Context(), "thin"); err != nil || got != (model.MigrationRootRates{StagingRead: 300, PoolWrite: 200, PoolRead: 300}) {
		t.Fatal(got, err)
	}
	policy <- transfer.Status{Limits: transfer.Limits{Rates: [4]int64{transfer.Read: 1}}}
	if _, err := a.migrationRootRates(t.Context(), "thin"); err == nil {
		t.Fatal("accepted incompatible runner limits")
	}
}

func TestMigrationStorageOptions(t *testing.T) {
	for _, args := range []string{"import --storage thin --pool memory", "import --pool memory --storage thin"} {
		opts, err := parseImportOptions(strings.Fields(args))
		if err != nil || opts.Storage != "thin" || opts.MemoryPoolName != "memory" {
			t.Fatal(opts, err)
		}
	}
	for _, args := range []string{"import --storage", "import --storage raw:disk", "import --storage thin --storage thick", "import --pool --storage thin memory"} {
		if err := parseImportArgs(strings.Fields(args)); err == nil {
			t.Fatalf("accepted %s", args)
		}
	}
}

func TestMigrationFenceSurvivesReopenAndRejectsRestart(t *testing.T) {
	ctx := context.Background()
	cfg := loadServiceTestConfig(t, nil)
	cfg.VMRunnerSocketPath = serviceTestHotColdDiskSocket(t)
	path := filepath.Join(t.TempDir(), "state.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	inst := serviceTestInstance("cold", model.StateStopped, time.Now().UTC())
	inst.RootFSPath = filepath.Join(cfg.InstancesDir(), inst.Name, "rootfs.img")
	if err := os.MkdirAll(filepath.Dir(inst.RootFSPath), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(inst.RootFSPath, []byte("rootfs"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	actor := model.Actor{UserLogin: inst.CreatedByUser}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	makeApp := func() *App {
		p, err := provision.New(cfg, logger, st)
		if err != nil {
			t.Fatal(err)
		}
		return &App{cfg: cfg, store: st, provisioner: p, log: logger}
	}
	a := makeApp()
	if _, err := a.cmdIntegration(ctx, actor, []string{"integration", "add", "http", "api", "--target", "https://example.com"}, outputFormatJSON); err != nil {
		t.Fatal(err)
	}
	if _, err := a.cmdIntegration(ctx, actor, []string{"integration", "enable", inst.Name, "api"}, outputFormatJSON); err != nil {
		t.Fatal(err)
	}
	if _, err := a.cmdMigration(ctx, actor, []string{"migration", "prepare", inst.Name, "destination", "token"}, ""); err == nil {
		t.Fatal("migration must not drop enabled integrations")
	}
	if _, err := a.cmdIntegration(ctx, actor, []string{"integration", "disable", inst.Name, "api"}, outputFormatJSON); err != nil {
		t.Fatal(err)
	}
	if _, err := a.cmdMigration(ctx, actor, []string{"migration", "prepare", inst.Name, "destination", "token", "--storage", "thin"}, ""); !errors.Is(err, errBlockAdmin) {
		t.Fatalf("non-admin migration with storage: %v", err)
	}
	for _, expectation := range [][]string{{"--expect"}, {"--expect", ""}, {"--expect", "previous-instance"}} {
		args := append([]string{"migration", "prepare", inst.Name, "destination", "token"}, expectation...)
		if _, err := a.cmdMigration(ctx, actor, args, ""); err == nil || !strings.Contains(err.Error(), "source not prepared") {
			t.Fatalf("prepare with %q: %v", expectation, err)
		}
		if _, err := st.GetMigration(ctx, inst.ID); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("prepare with %q fenced replacement: %v", expectation, err)
		}
	}
	r, err := a.cmdMigration(ctx, actor, []string{"migration", "prepare", inst.Name, "destination", "token"}, "")
	if err != nil {
		t.Fatal(err)
	}
	var m model.Migration
	if err := json.Unmarshal([]byte(r.stdout), &m); err != nil || m.Phase != "prepared" || m.WasRunning {
		t.Fatalf("prepare: %s, %v", r.stdout, err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st, err = store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	a = makeApp()
	for _, phase := range []string{"prepared", "completed"} {
		if phase == "completed" {
			if _, err := a.cmdMigration(ctx, actor, []string{"migration", "complete", inst.Name, "token"}, ""); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := a.cmdIntegration(ctx, actor, []string{"integration", "enable", inst.Name, "api"}, outputFormatJSON); err == nil {
			t.Fatal("integration added after source fenced")
		}
		if bindings, err := st.ListInstanceIntegrations(ctx, inst.ID); err != nil || len(bindings) != 0 {
			t.Fatalf("fenced source bindings changed: %+v %v", bindings, err)
		}
		if _, err := a.provisioner.Start(ctx, inst.Name); err == nil || !strings.Contains(err.Error(), "fenced") {
			t.Fatalf("%s start: %v", phase, err)
		}
		if _, err := a.cmdRestart(ctx, actor, []string{"restart", inst.Name}, outputFormatJSON); err == nil || !strings.Contains(err.Error(), "fenced") {
			t.Fatalf("%s restart: %v", phase, err)
		}
		if err := a.provisioner.RestoreInstance(ctx, inst.Name); err == nil || !strings.Contains(err.Error(), "fenced") {
			t.Fatalf("%s recovery: %v", phase, err)
		}
		if _, err := a.provisioner.Resize(ctx, inst.Name, provision.CreateOptions{}); err == nil || !strings.Contains(err.Error(), "fenced") {
			t.Fatalf("%s resize: %v", phase, err)
		}
		if _, err := a.provisioner.CheckRootFS(ctx, inst.Name); err == nil || !strings.Contains(err.Error(), "fenced") {
			t.Fatalf("%s fsck: %v", phase, err)
		}
		if _, _, err := a.provisioner.RestoreBackup(ctx, inst.Name, "anything"); err == nil || !strings.Contains(err.Error(), "fenced") {
			t.Fatalf("%s restore: %v", phase, err)
		}
		if _, err := a.cmdMigration(ctx, actor, []string{"migration", "abort", inst.Name, "token"}, ""); err == nil {
			t.Fatal("unconfirmed abort succeeded")
		}
		if _, err := a.cmdMigration(ctx, actor, []string{"migration", "abort", inst.Name, "token", "--confirm-destination-destroyed"}, ""); err == nil {
			t.Fatal("non-admin abort succeeded")
		}
	}
	if _, err := a.provisioner.FinishMigration(ctx, inst.Name, "token", true); err == nil {
		t.Fatal("completed source recovery succeeded")
	}
	stored, err := st.GetInstance(ctx, inst.Name)
	if err != nil || stored.State != model.StateStopped || stored.FirecrackerPID != 0 {
		t.Fatalf("runtime changed: %+v, %v", stored, err)
	}
}

func TestMigrationDirectPrepareBinding(t *testing.T) {
	ctx := t.Context()
	f := newCacheStopReconcileFixture(t, ctx)
	i := serviceTestInstance("demo", model.StateStopped, time.Now().UTC())
	if err := f.st.CreateInstance(ctx, i); err != nil {
		t.Fatal(err)
	}
	m := model.Migration{InstanceID: i.ID, Target: "target", Token: "token", OffsiteBinding: "scheduled"}
	check := func(id, target, token, want string) {
		t.Helper()
		if got, err := f.a.directPrepareBinding(ctx, id, target, token); err != nil || got != want {
			t.Fatalf("direct binding: %q, %v; want %q", got, err, want)
		}
	}
	check(i.ID, m.Target, m.Token, "")
	for _, phase := range []string{"aborted", "preparing", "prepared"} {
		m.Phase = phase
		if err := f.st.PutMigration(ctx, m); err != nil {
			t.Fatal(err)
		}
		if phase == "aborted" {
			check(i.ID, m.Target, m.Token, "")
			continue
		}
		check(i.ID, m.Target, m.Token, m.OffsiteBinding)
		check("replacement", m.Target, m.Token, "")
		check(i.ID, "other", m.Token, "")
		check(i.ID, m.Target, "fresh", "")
	}
	args := []string{"migration", "prepare", i.Name, m.Target, m.Token}
	// The scheduled policy is now absent. Direct recovery must revalidate it;
	// neither kind of coordinator may rely on the saved preflight.
	for _, tc := range []struct{ via, flag, want string }{
		{"", "", "offsite store or policy mismatch"},
		{"", "scheduled", "requires a migration coordinator"},
		{"front", "", "missing offsite preflight"},
		{"front", "scheduled", "offsite store or policy mismatch"},
		{"front", "disabled", "migration already exists"},
	} {
		cmd := args
		if tc.flag != "" {
			cmd = append(cmd, "--expect-offsite", tc.flag)
		}
		if _, err := f.a.cmdMigration(ctx, f.actor, cmd, tc.via); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%+v: %v", tc, err)
		}
	}
	if got, err := f.st.GetMigration(ctx, i.ID); err != nil || got != m {
		t.Fatal("rejected retries changed fence", got, err)
	}
}

func TestIndexedPrepareRequiresCoordinator(t *testing.T) {
	ctx := t.Context()
	f := newCacheStopReconcileFixture(t, ctx)
	i := serviceTestInstance("demo", model.StateReady, time.Now().UTC())
	i.ID, i.StartRequestID, i.StartBootID, i.FirecrackerPID = uuid.NewString(), uuid.NewString(), uuid.NewString(), os.Getpid()
	if err := f.st.CreateInstance(ctx, i); err != nil {
		t.Fatal(err)
	}
	j := model.PreCopy{ID: uuid.NewString(), InstanceID: i.ID, Name: i.Name, StartID: i.StartRequestID, Target: "target", CoordinatorLogin: f.actor.UserLogin,
		Confirmed: uuid.NewString(), Inventory: strings.Repeat("a", 64), DiskSets: true}
	args := []string{"migration", "prepare", i.Name, j.Target, j.ID, "--expect", i.ID, "--expect-start", j.StartID, "--expect-generation", j.Confirmed}
	for _, verify := range []string{"incremental", ""} { // Full verification has no index mode.
		j.BlockVerify = verify
		if err := f.st.SavePreCopy(ctx, j); err != nil {
			t.Fatal(err)
		}
		if _, err := f.a.cmdMigration(ctx, f.actor, args, ""); err == nil || !strings.Contains(err.Error(), "target verification") {
			t.Fatalf("manual prepare (block verify %q): %v", verify, err)
		}
	}
	// Both coordinators must reach the provisioner's generation check.
	args[len(args)-1] = "stale"
	args = append(args, "--expect-offsite", "disabled")
	local := front.Host{Name: f.a.cfg.Hostname}
	if err := (migrationTransport{f.a}).Run(ctx, local, f.actor, args, nil, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "pre-copy changed before cutover") {
		t.Fatalf("local prepare: %v", err)
	}
	j.Coordinator = "srv-front"
	if err := f.st.SavePreCopy(ctx, j); err != nil {
		t.Fatal(err)
	}
	if _, err := f.a.cmdMigration(ctx, f.actor, args, j.Coordinator); err == nil || !strings.Contains(err.Error(), "pre-copy changed before cutover") {
		t.Fatalf("forwarded prepare: %v", err)
	}
	if _, err := f.st.GetMigration(ctx, i.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("source fenced: %v", err)
	}
}

func TestMigrationDiscardTargetRequiresDirectAdmin(t *testing.T) {
	ctx := t.Context()
	f := newCacheStopReconcileFixture(t, ctx)
	admin := model.Actor{UserLogin: "ops@example.com"}
	f.a.cfg.AdminUsers = []string{admin.UserLogin}
	args := []string{"migration", "discard-target", f.i.Name, "token", uuid.NewString(), "--confirm-source-not-completed"}
	if _, err := f.a.cmdMigration(ctx, f.actor, args, ""); err == nil || !strings.Contains(err.Error(), "direct admin") {
		t.Fatalf("owner discard: %v", err)
	}
	if _, err := f.a.cmdMigration(ctx, admin, args, "frontend"); err == nil || !strings.Contains(err.Error(), "direct admin") {
		t.Fatalf("forwarded discard: %v", err)
	}
	if _, err := f.a.cmdMigration(ctx, admin, args[:5], ""); err == nil || !strings.Contains(err.Error(), "usage:") {
		t.Fatalf("missing confirmation: %v", err)
	}
	if _, err := f.a.cmdMigration(ctx, admin, args, ""); err == nil || !strings.Contains(err.Error(), "UUID mismatch") {
		t.Fatalf("stale admin discard: %v", err)
	}
}

func TestMigrationReturnRepairRequiresDirectAdmin(t *testing.T) {
	ctx := t.Context()
	f := newCacheStopReconcileFixture(t, ctx)
	admin := model.Actor{UserLogin: "ops@example.com"}
	f.a.cfg.AdminUsers = []string{admin.UserLogin}
	args := []string{"migration", "return", f.i.Name, "token", "--repair"}
	if _, err := f.a.cmdMigration(ctx, f.actor, args, ""); err == nil || !strings.Contains(err.Error(), "direct admin") {
		t.Fatalf("owner repair: %v", err)
	}
	if _, err := f.a.cmdMigration(ctx, admin, args, "frontend"); err == nil || !strings.Contains(err.Error(), "direct admin") {
		t.Fatalf("forwarded repair: %v", err)
	}
	if _, err := f.a.cmdMigration(ctx, admin, args, ""); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("direct admin did not reach migration lookup: %v", err)
	}
}

func TestMigrationCancelPreCopy(t *testing.T) {
	ctx := t.Context()
	st := newServiceTestStore(t)
	cfg := loadServiceTestConfig(t, nil)
	admin := model.Actor{UserLogin: "ops@example.com"}
	cfg.AdminUsers = []string{admin.UserLogin}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	p, err := provision.New(cfg, logger, st)
	if err != nil {
		t.Fatal(err)
	}
	a := &App{cfg: cfg, store: st, log: logger, provisioner: p}
	inst := serviceTestInstance("source", model.StateStopped, time.Now().UTC())
	if err := st.CreateInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	job := model.PreCopy{
		ID: "secret-job", Name: inst.Name, InstanceID: inst.ID, Owner: inst.CreatedByUser, Target: "destination",
		Coordinator: "lost-peer", CoordinatorLogin: "departed@example.com", Scheduler: "old-timer", Interval: time.Minute,
		Confirmed: "secret-parent", Pending: "secret-pending", Retired: "secret-retired",
	}
	if err := st.SavePreCopy(ctx, job); err != nil {
		t.Fatal(err)
	}
	cancel := func(actor model.Actor, via, id string) (commandResult, error) {
		return a.cmdMigration(ctx, actor, []string{"migration", "cancel-precopy", inst.Name, id}, via)
	}
	for _, tc := range []struct {
		actor model.Actor
		via   string
		id    string
	}{
		{model.Actor{UserLogin: inst.CreatedByUser}, "", job.ID},
		{admin, "frontend", job.ID},
		{admin, "", "stale-job"},
	} {
		if _, err := cancel(tc.actor, tc.via, tc.id); err == nil {
			t.Fatalf("unexpected cancellation: %+v", tc)
		}
	}
	if got, err := st.PreCopy(ctx, inst.ID); err != nil || got != job {
		t.Fatalf("active job changed: %+v, %v", got, err)
	}
	r, err := cancel(admin, "", job.ID)
	if err != nil {
		t.Fatal(err)
	}
	next := job
	next.ID = "secret-next"
	job.Aborting, job.Interval = true, 0
	var reply model.PreCopy
	if err := json.Unmarshal([]byte(r.stdout), &reply); err != nil || reply != job {
		t.Fatalf("cancel reply: %s, %v", r.stdout, err)
	}
	if err := st.CheckPreCopyFence(ctx, inst.ID); err != nil {
		t.Fatal(err)
	}
	if got, err := st.PreCopyByID(ctx, job.ID); err != nil || got != job {
		t.Fatalf("cleanup journal: %+v, %v", got, err)
	}
	if _, err := cancel(admin, "", job.ID); err == nil {
		t.Fatal("cancelled an inactive job")
	}
	if err := st.SavePreCopy(ctx, next); err != nil {
		t.Fatal(err)
	}
	m := model.Migration{InstanceID: inst.ID, Token: next.ID, Target: next.Target, Phase: "prepared"}
	if err := st.PutMigration(ctx, m); err != nil {
		t.Fatal(err)
	}
	if _, err := cancel(admin, "", next.ID); err == nil || !strings.Contains(err.Error(), "cutover in progress") {
		t.Fatalf("cancel during cutover: %v", err)
	}
	if got, err := st.GetMigration(ctx, inst.ID); err != nil || got != m {
		t.Fatalf("cutover changed: %+v, %v", got, err)
	}
	if got, err := st.PreCopy(ctx, inst.ID); err != nil || got != next {
		t.Fatalf("cutover job changed: %+v, %v", got, err)
	}
	events, err := st.ListEvents(ctx, inst.ID, 10)
	if err != nil || len(events) != 1 || events[0].Type != "migration-cancel-precopy" {
		t.Fatalf("cancellation audit: %+v, %v", events, err)
	}
	if !strings.Contains(events[0].Message, admin.UserLogin) || strings.Contains(events[0].Message+events[0].Payload, "secret-") {
		t.Fatalf("missing actor or leaked token: %+v", events[0])
	}
}

func TestAdminMigrationAbortRequiresConfirmation(t *testing.T) {
	ctx := context.Background()
	st := newServiceTestStore(t)
	cfg := loadServiceTestConfig(t, nil)
	admin := model.Actor{UserLogin: "ops@example.com"}
	cfg.AdminUsers = []string{admin.UserLogin}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	p, err := provision.New(cfg, logger, st)
	if err != nil {
		t.Fatal(err)
	}
	a := &App{cfg: cfg, store: st, log: logger, provisioner: p}
	inst := serviceTestInstance("source", model.StateStopped, time.Now().UTC())
	if err := st.CreateInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	m := model.Migration{InstanceID: inst.ID, Token: "transfer", Target: "target", Phase: "prepared"}
	if err := st.PutMigration(ctx, m); err != nil {
		t.Fatal(err)
	}
	for _, flag := range []string{"", "--confirm", "--confirm-destination-destroyed"} {
		args := []string{"migration", "abort", inst.Name, m.Token}
		if flag != "" {
			args = append(args, flag)
		}
		_, err := a.cmdMigration(ctx, admin, args, "")
		confirmed := flag == "--confirm-destination-destroyed"
		if (err == nil) != confirmed {
			t.Fatalf("abort %q: %v", flag, err)
		}
		if confirmed {
			m.Phase = "aborted"
		}
		if got, err := st.GetMigration(ctx, inst.ID); err != nil || got != m {
			t.Fatalf("journal after abort %q: %+v, %v; want %+v", flag, got, err, m)
		}
	}
}

func TestIncompleteImportCannotStartAfterReopen(t *testing.T) {
	ctx := context.Background()
	cfg := loadServiceTestConfig(t, nil)
	path := filepath.Join(t.TempDir(), "state.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	inst := serviceTestInstance("partial", model.StateProvisioning, time.Now().UTC())
	inst.TailscaleName = "partial"
	if err := st.PutImportReceipt(ctx, model.ImportReceipt{InstanceID: inst.ID, SourceInstanceID: inst.ID, Phase: "importing"}); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st, err = store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	p, err := provision.New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), st)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Start(ctx, inst.Name); err == nil || !strings.Contains(err.Error(), "incomplete import") {
		t.Fatalf("start: %v", err)
	}
	if err := p.RestoreInstance(ctx, inst.Name); err == nil || !strings.Contains(err.Error(), "incomplete import") {
		t.Fatalf("recovery: %v", err)
	}
}
