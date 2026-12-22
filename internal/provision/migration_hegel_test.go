package provision

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"hegel.dev/go/hegel"

	"srv/internal/config"
	"srv/internal/model"
	"srv/internal/store"
	"srv/internal/vmrunner"
	"srv/test/lifecycle"
)

type migrationMachine struct {
	ctx            context.Context
	dir            string
	srcCfg, dstCfg config.Config
	src, dst       *Provisioner
	inst           model.Instance
	dstID          string

	// Ownership is permission to start, not a running VM. Neither host
	// owns the guest between relinquishing the source and finishing import.
	owner                         string // source, destination, or empty
	attempt                       int
	token, stale                  string
	prepared, reserved, committed bool
	job                           model.PreCopy
}

// At cutover the runner can already prove the online guest has exited.
type migrationRunner struct {
	noopVMRunner
	diskErr error
}

func (r migrationRunner) ColdDisk(context.Context, vmrunner.ColdRequest) (vmrunner.ColdStatus, error) {
	return vmrunner.ColdStatus{Phase: "hot"}, r.diskErr
}

const fixtureReleaseKey = "2db85271-2849-4e73-a089-e2ed190e7453"

func (r migrationRunner) MigrationDisk(_ context.Context, q vmrunner.MigrationDiskRequest, _ io.Reader, _ io.Writer) (vmrunner.MigrationDiskResult, error) {
	if q.Action == "release-key" {
		return vmrunner.MigrationDiskResult{ReleaseKey: fixtureReleaseKey}, r.diskErr
	}
	if q.Action == "index-check" && q.PreCopy && len(q.Binding) == 64 && q.Token != "" && (q.VerifyReserve == 0 || q.VerifyReserve >= 15*time.Second) {
		return vmrunner.MigrationDiskResult{Verification: "ok"}, r.diskErr
	}
	if q.Action == "check" && q.Plan != nil && q.Plan.Job == q.Token {
		return vmrunner.MigrationDiskResult{DiskSets: true}, r.diskErr
	}
	if q.Action != "cleanup" || q.PreCopy || q.Token == "" || q.InstanceID == "" {
		return vmrunner.MigrationDiskResult{}, errors.New("expected final snapshot cleanup")
	}
	return vmrunner.MigrationDiskResult{}, r.diskErr
}

func (migrationRunner) ResolveInstanceStart(context.Context, vmrunner.StartResultRequest) (vmrunner.StartResponse, error) {
	return vmrunner.StartResponse{Outcome: vmrunner.StartAbsent}, nil
}

func (m *migrationMachine) RuleReopen(tc hegel.TestCase) {
	open := func(name string, cfg config.Config, p *Provisioner) *Provisioner {
		if p != nil {
			if err := p.store.Close(); err != nil {
				tc.Errorf("close %s: %v", name, err)
			}
		}
		st, err := store.Open(filepath.Join(m.dir, name+".db"))
		if err != nil {
			tc.Errorf("open %s: %v", name, err)
		}
		return &Provisioner{cfg: cfg, store: st, vmRunner: migrationRunner{}, networkHelper: noopNetworkHelper{}}
	}
	m.src = open("source", m.srcCfg, m.src)
	m.dst = open("destination", m.dstCfg, m.dst)
	if m.job.ID != "" {
		m.checkJob(tc)
		tc.Event("migration-live-reopen")
	}
}

func (m *migrationMachine) checkJob(tc hegel.TestCase) {
	if got, err := m.src.store.PreCopy(m.ctx, m.inst.ID); err != nil || got != m.job {
		tc.Errorf("want pre-copy %+v, got %+v: %v", m.job, got, err)
	}
}

func (m *migrationMachine) liveRound(tc hegel.TestCase) {
	j := m.job
	if j.Retired != "" {
		got, err := m.src.AdvancePreCopy(m.ctx, m.inst, "pre-prune", j, nil)
		j.Retired = ""
		if err != nil || got != j {
			tc.Errorf("prune changed live parent: %+v: %v", got, err)
		}
	}
	if j.Pending == "" {
		got, err := m.src.AdvancePreCopy(m.ctx, m.inst, "pre-sync", j, nil)
		if err != nil || got.Pending == "" || got.Pending == j.Confirmed || got.Confirmed != j.Confirmed || got.Generation != j.Generation {
			tc.Errorf("invalid live round: %+v: %v", got, err)
		}
		m.job = got
		return
	}
	// Lose the confirmation response, then recover solely from durable status.
	sample := model.PreCopySample{Bytes: 1 << 20, Transfer: time.Microsecond, Acknowledged: time.Microsecond, Elapsed: time.Microsecond}
	if _, err := m.src.AdvancePreCopy(m.ctx, m.inst, "pre-confirm", j, &sample); err != nil {
		tc.Errorf("confirm: %v", err)
	}
	got, err := m.src.AdvancePreCopy(m.ctx, m.inst, "pre-status", model.PreCopy{}, nil)
	if err != nil || got.Generation != j.Generation+1 || got.Confirmed != j.Pending || got.Pending != "" || got.Retired != j.Confirmed || got.Sample != sample || got.Inventory != j.Inventory {
		tc.Errorf("wrong generation after lost acknowledgement")
	}
	if _, err := m.src.AdvancePreCopy(m.ctx, m.inst, "pre-confirm", j, &sample); err == nil {
		tc.Errorf("replayed confirmation succeeded")
	}
	m.job = got
	m.checkJob(tc)
	tc.Event("migration-live-lost-ack")
	if got.Generation > 1 {
		tc.Event("migration-live-delta")
	}
}

func (m *migrationMachine) cleanupJob(tc hegel.TestCase) {
	if m.job.ID == "" {
		return
	}
	// Lose the terminal reply and crash before the coordinator can clean up.
	// The active fence must already be gone, independently of pre-abort.
	old := m.job
	m.job = model.PreCopy{}
	for range 2 {
		m.RuleReopen(tc)
		m.checkJob(tc)
		got, err := m.src.store.PreCopyByID(m.ctx, old.ID)
		if err != nil || !got.Aborting || got.Completed != m.committed || got.Confirmed != old.Confirmed || got.Pending != old.Pending {
			tc.Errorf("lost cleanup journal after terminal transition: %+v: %v", got, err)
		}
	}
	tc.Event("migration-live-terminal-recovery")
	j, err := m.src.AdvancePreCopy(m.ctx, m.inst, "pre-abort", old, nil)
	if err != nil || !j.Aborting {
		tc.Errorf("cancel: %v", err)
	}
	if m.committed || j.Inventory != "" {
		interrupted := errors.New("runner interrupted during final cleanup")
		m.src.vmRunner = migrationRunner{diskErr: interrupted}
		if _, err := m.src.AdvancePreCopy(m.ctx, m.inst, "pre-remove", j, nil); !errors.Is(err, interrupted) {
			tc.Errorf("lost final cleanup failure: %v", err)
		}
		m.RuleReopen(tc)
		if got, err := m.src.store.PreCopyByID(m.ctx, old.ID); err != nil || got != j {
			tc.Errorf("lost final cleanup identity: %+v %v", got, err)
		}
	}
	if _, err := m.src.AdvancePreCopy(m.ctx, m.inst, "pre-remove", j, nil); err != nil {
		tc.Errorf("remove: %v", err)
	}
	m.checkJob(tc)
}

// The service serializes competing commands. Exercise both possible orders.
func (m *migrationMachine) liveCutover(tc hegel.TestCase) {
	j := m.job
	if j.Pending != "" || j.Generation < 2 {
		m.liveRound(tc)
		return
	}
	if hegel.Draw(tc, hegel.Booleans()) {
		cancelled, err := m.src.AdvancePreCopy(m.ctx, m.inst, "pre-abort", j, nil)
		if err != nil || !cancelled.Aborting {
			tc.Errorf("abort before commit: %v", err)
		}
		if _, err := m.src.PreparePreCopy(m.ctx, m.inst.Name, j.Target, j.ID, j.Confirmed, ImportOptions{}); err == nil {
			tc.Errorf("commit won after abort")
		}
		// Replan before delayed cleanup, which must not remove the new job.
		m.startJob(tc)
		m.RuleReopen(tc)
		if _, err := m.src.AdvancePreCopy(m.ctx, m.inst, "pre-remove", cancelled, nil); err != nil {
			tc.Errorf("delayed cleanup: %v", err)
		}
		m.checkJob(tc)
		tc.Event("migration-live-abort-first")
		return
	}
	journal, err := m.src.PreparePreCopy(m.ctx, m.inst.Name, j.Target, j.ID, j.Confirmed, ImportOptions{SparseCutover: j.Sparse})
	if j.Budget != 0 {
		if err == nil || !strings.Contains(err.Error(), "downtime estimate") {
			tc.Errorf("cutover ignored downtime budget")
		}
		tc.Event("migration-live-budget")
		return
	}
	if j.Sparse && err == nil {
		m.job.SparseCutover = true
		if journal.Phase != "sealed" {
			tc.Errorf("missing private stage: %s", journal.Phase)
		}
		q := vmrunner.MigrationDiskRequest{Name: j.Name, InstanceID: j.InstanceID, Token: j.ID}
		q.Transfer.SetID, q.Transfer.Previous, q.Transfer.Disk.ID = j.Inventory, j.Confirmed, j.ID
		q.Transfer.Layout, q.Transfer.ReleaseHash = j.Inventory, fmt.Sprintf("%x", sha256.Sum256([]byte(fixtureReleaseKey)))
		for range 2 {
			m.RuleReopen(tc)
			if _, err := m.src.FinishMigration(m.ctx, j.Name, j.ID, true); err == nil {
				tc.Errorf("ordinary recovery bypassed sealed stage")
			}
			m.checkFencedStart(tc, m.src, "fenced by migration")
		}
		if err := m.src.ReleaseSparseMigration(m.ctx, q); err != nil {
			tc.Errorf("release: %v", err)
		}
		for range 2 {
			m.RuleReopen(tc)
			if _, err := m.src.ReturnSparseMigration(m.ctx, j.Name, j.ID); err == nil || m.src.ReleaseSparseMigration(m.ctx, q) == nil {
				tc.Errorf("replayed decision after release")
			}
		}
		tc.Event("migration-sparse-lost-release")
	} else if err != nil || journal.Phase != "prepared" || !journal.WasRunning {
		tc.Errorf("live cutover: %+v: %v", journal, err)
	}
	if _, err := m.src.AdvancePreCopy(m.ctx, m.inst, "pre-abort", j, nil); err == nil {
		tc.Errorf("abort won after cutover")
	}
	m.stale, m.token, m.prepared, m.owner = m.token, j.ID, true, ""
	tc.Event("migration-live-commit-first")
}

func (m *migrationMachine) startJob(tc hegel.TestCase) {
	plan := model.PreCopy{InstanceID: m.inst.ID, Target: "destination", DiskSets: hegel.Draw(tc, hegel.Booleans())}
	plan.Sparse = plan.DiskSets && hegel.Draw(tc, hegel.Booleans())
	if plan.DiskSets && hegel.Draw(tc, hegel.Booleans()) {
		plan.BlockVerify = "incremental"
	}
	if hegel.Draw(tc, hegel.Booleans()) {
		plan.Budget = time.Second // less than the fixed shutdown allowance
	}
	j, err := m.src.AdvancePreCopy(m.ctx, m.inst, "pre-create", plan, nil)
	if err != nil || j.ID == "" || j.Generation != 0 || j.Pending == "" || j.Confirmed != "" || j.StartID != m.inst.StartRequestID || j.Budget != plan.Budget || (j.Inventory != "") != plan.DiskSets || j.BlockVerify != plan.BlockVerify {
		tc.Errorf("create live job: %+v: %v", j, err)
	}
	m.job, m.owner = j, "source"
}

func (m *migrationMachine) begin(tc hegel.TestCase) {
	m.attempt++
	m.stale, m.token = m.token, fmt.Sprintf("transfer-%d", m.attempt)
	m.owner = ""
	// Interrupt after the durable fence but before the disk is available.
	interrupted := errors.New("disk unavailable")
	if hegel.Draw(tc, hegel.Booleans()) {
		m.src.vmRunner = migrationRunner{diskErr: interrupted}
		_, err := m.src.PrepareMigration(m.ctx, m.inst.Name, "destination", m.token)
		m.src.vmRunner = migrationRunner{}
		if !errors.Is(err, interrupted) {
			tc.Errorf("expected interrupted preparation: %v", err)
		}
		return
	}
	m.prepare(tc)
}

func (m *migrationMachine) prepare(tc hegel.TestCase) {
	if _, err := m.src.PrepareMigration(m.ctx, m.inst.Name, "destination", m.token); err != nil {
		tc.Errorf("prepare %s: %v", m.token, err)
	}
	m.prepared = true
}

func (m *migrationMachine) RuleAdvance(tc hegel.TestCase) {
	switch {
	case m.job.ID != "" && !m.prepared:
		m.liveRound(tc)
	case m.owner == "source":
		m.begin(tc)
	case !m.prepared:
		if _, err := m.src.FinishMigration(m.ctx, m.inst.Name, m.token, false); err == nil {
			tc.Errorf("committed interrupted preparation")
		}
	case m.committed:
		m.RuleRetry(tc)
	case !m.reserved:
		inst := provisionTestInstance(m.dstCfg, m.inst.Name, model.StateProvisioning, m.inst.CreatedAt)
		m.dstID = fmt.Sprintf("destination-%d", m.attempt)
		inst.ID = m.dstID
		r := model.ImportReceipt{InstanceID: inst.ID, Token: m.token, SourceInstanceID: m.inst.ID, Phase: "importing"}
		if err := m.dst.store.ReserveImportReceipt(m.ctx, r); err != nil {
			tc.Errorf("reserve: %v", err)
		}
		if err := m.dst.store.CreateInstance(m.ctx, inst); err != nil {
			tc.Errorf("create destination: %v", err)
		}
		m.reserved = true
	case m.owner == "":
		if err := m.dst.store.FinalizeImport(m.ctx, m.dstID, m.inst.UpdatedAt); err != nil {
			tc.Errorf("finalize: %v", err)
		}
		m.owner = "destination"
		m.checkStartGrant(tc)
	default:
		if _, err := m.src.FinishMigration(m.ctx, m.inst.Name, m.token, false); err != nil {
			tc.Errorf("commit: %v", err)
		}
		m.committed = true
		m.cleanupJob(tc)
	}
}

func (m *migrationMachine) checkStartGrant(tc hegel.TestCase) {
	inst, err := m.dst.store.GetInstance(m.ctx, m.inst.Name)
	if err != nil {
		tc.Errorf("imported guest: %v", err)
	}
	if err := m.dst.store.GrantMigrationStart(m.ctx, inst, m.token, "source", inst.CreatedByUser); err != nil {
		tc.Errorf("grant: %v", err)
	}
	m.RuleReopen(tc)
	consume := func(peer string) error {
		return m.dst.store.ConsumeMigrationStart(m.ctx, inst, m.token, peer, inst.CreatedByUser)
	}
	if consume("other") == nil {
		tc.Errorf("foreign peer consumed start grant")
	}
	if err := consume("source"); err != nil {
		tc.Errorf("consume: %v", err)
	}
	if consume("source") == nil {
		tc.Errorf("reused start grant")
	}
	tc.Event("migration-start-grant")
}

func (m *migrationMachine) RuleRetry(tc hegel.TestCase) {
	if m.job.ID != "" && !m.prepared {
		m.liveCutover(tc)
		return
	} else if m.owner == "source" || m.committed {
		if _, err := m.src.FinishMigration(m.ctx, m.inst.Name, m.token, !m.committed); err != nil {
			tc.Errorf("repeat finish: %v", err)
		}
	} else if m.job.Sparse {
		if _, err := m.src.PrepareMigration(m.ctx, m.inst.Name, "destination", m.token); err == nil {
			tc.Errorf("reopened released migration")
		}
	} else {
		m.prepare(tc)
	}
	tc.Event("migration-retry")
}

func (m *migrationMachine) RuleStale(tc hegel.TestCase) {
	if m.job.ID != "" && !m.prepared {
		if _, err := m.src.PreparePreCopy(m.ctx, m.inst.Name, m.job.Target, m.job.ID, "obsolete", ImportOptions{}); err == nil {
			tc.Errorf("cutover accepted obsolete generation")
		}
		return
	}
	token := m.stale
	if m.owner == "source" {
		token = m.token // Cannot restart an aborted attempt.
	}
	if _, err := m.src.PrepareMigration(m.ctx, m.inst.Name, "destination", token); err == nil {
		tc.Errorf("accepted stale prepare %s", token)
	}
	if _, err := m.src.FinishMigration(m.ctx, m.inst.Name, m.stale, hegel.Draw(tc, hegel.Booleans())); err == nil {
		tc.Errorf("accepted stale finish %s", m.stale)
	}
}

func (m *migrationMachine) RuleAbort(tc hegel.TestCase) {
	if m.job.ID != "" && !m.prepared {
		m.liveCutover(tc)
		return
	}
	// The caller must establish absence independently of the source journal.
	if m.reserved {
		if err := m.dst.store.DeleteInstance(m.ctx, m.inst.Name); err != nil {
			tc.Errorf("destroy destination: %v", err)
		}
		m.reserved, m.owner = false, ""
		return // Check the fence even in the gap before recovery.
	}
	if m.owner == "source" {
		m.RuleRetry(tc)
		return
	}
	_, err := m.src.FinishMigration(m.ctx, m.inst.Name, m.token, true)
	if m.committed {
		if err == nil {
			tc.Errorf("recovered a committed source")
		}
		return
	}
	if err != nil {
		tc.Errorf("abort: %v", err)
	}
	m.owner, m.prepared = "source", false
	m.cleanupJob(tc)
}

func (m *migrationMachine) checkFencedStart(tc hegel.TestCase, p *Provisioner, reason string) {
	runner := &recordingVMRunner{}
	previous := p.vmRunner
	p.vmRunner = runner
	_, err := p.Start(m.ctx, m.inst.Name)
	p.vmRunner = previous
	if len(runner.started) != 0 || err == nil || !strings.Contains(err.Error(), reason) {
		tc.Errorf("expected Start rejection (%s), got %v, runner starts=%d", reason, err, len(runner.started))
	}
}

func (m *migrationMachine) InvariantDestination(tc hegel.TestCase) {
	inst, err := m.dst.store.GetInstance(m.ctx, m.inst.Name)
	receipt, receiptErr := m.dst.store.GetImportReceipt(m.ctx, m.dstID)
	if !m.reserved {
		if !errors.Is(err, sql.ErrNoRows) || !errors.Is(receiptErr, sql.ErrNoRows) {
			tc.Errorf("expected absent destination: instance=%v receipt=%v", err, receiptErr)
		}
		return
	}
	state, phase := model.StateProvisioning, "importing"
	if m.owner == "destination" {
		state, phase = model.StateStopped, "imported"
	}
	if err != nil || inst.ID != m.dstID || inst.State != state || inst.FirecrackerPID != 0 || inst.StartRequestID != "" {
		tc.Errorf("want destination %s %s, got %+v: %v", m.dstID, state, inst, err)
	}
	if receiptErr != nil || receipt.InstanceID != m.dstID || receipt.SourceInstanceID != m.inst.ID || receipt.Token != m.token || receipt.Phase != phase {
		tc.Errorf("want %s receipt for %s, got %+v: %v", phase, m.token, receipt, receiptErr)
	}
}

func (m *migrationMachine) InvariantOwnership(tc hegel.TestCase) {
	journal, err := m.src.MigrationStatus(m.ctx, m.inst.Name)
	if m.job.ID != "" {
		m.checkJob(tc)
		if !m.prepared {
			inst, readErr := m.src.store.GetInstance(m.ctx, m.inst.Name)
			if !errors.Is(err, sql.ErrNoRows) || readErr != nil || inst.State != model.StateReady || inst.StartRequestID != m.inst.StartRequestID || m.src.liveMigrationFence(m.ctx, inst) != nil {
				tc.Errorf("live round lost running source: %+v: %v journal=%+v: %v", inst, readErr, journal, err)
			}
			if m.src.store.CheckPreCopyFence(m.ctx, inst.ID) == nil || m.reserved {
				tc.Errorf("live round lost exclusive migration fence")
			}
			return
		}
	}
	want := "preparing"
	switch {
	case m.owner == "source":
		want = "aborted"
	case m.committed:
		want = "completed"
	case m.prepared && m.job.Sparse:
		want = "released"
	case m.prepared:
		want = "prepared"
	}
	if err != nil || journal.Token != m.token || journal.Phase != want || journal.Target != "destination" {
		tc.Errorf("want %s %s, got %+v: %v", m.token, want, journal, err)
	}
	srcErr := m.src.liveMigrationFence(m.ctx, m.inst)
	if srcErr != nil && !strings.Contains(srcErr.Error(), "fenced by migration") {
		tc.Errorf("unexpected source error: %v", srcErr)
	}
	dstErr := m.dst.migrationFence(m.ctx, m.inst.Name)
	if !m.reserved && !errors.Is(dstErr, sql.ErrNoRows) {
		tc.Errorf("destination not destroyed: %v", dstErr)
	}
	if m.reserved && dstErr != nil && !strings.Contains(dstErr.Error(), "fenced by incomplete import") {
		tc.Errorf("unexpected destination error: %v", dstErr)
	}
	if srcErr == nil && dstErr == nil {
		tc.Errorf("both hosts runnable for %s", m.token)
	}
	if (srcErr == nil) != (m.owner == "source") || (dstErr == nil) != (m.owner == "destination") {
		tc.Errorf("owner %q: source=%v destination=%v", m.owner, srcErr, dstErr)
	}
	if m.owner != "source" {
		m.checkFencedStart(tc, m.src, "fenced by migration")
	}
	if m.reserved && m.owner != "destination" {
		m.checkFencedStart(tc, m.dst, "fenced by incomplete import")
	}
}

func TestMigrationStateMachine(t *testing.T) {
	steps, opts := lifecycle.Profile(t, 40, 20, 50)
	srcCfg, dstCfg := loadProvisionConfig(t, nil), loadProvisionConfig(t, nil)
	inst := provisionTestInstance(srcCfg, "guest", model.StateStopped, time.Unix(1700000000, 0).UTC())
	if err := os.MkdirAll(filepath.Dir(inst.RootFSPath), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(inst.RootFSPath, []byte("disk"), 0600); err != nil {
		t.Fatal(err)
	}
	writeVolumeFixture(t, filepath.Join(srcCfg.InstancesDir(), inst.Name), "volumes/db/data.img", "D")
	hegel.Test(t, func(ht *hegel.T) {
		m := &migrationMachine{ctx: t.Context(), dir: ht.TempDir(), srcCfg: srcCfg, dstCfg: dstCfg, inst: inst, token: "obsolete"}
		m.RuleReopen(ht)
		defer func() { m.src.store.Close(); m.dst.store.Close() }()
		live := hegel.Draw(ht, hegel.Booleans())
		if live {
			m.inst.State, m.inst.StartRequestID = model.StateReady, "running"
			m.inst.GuestNetwork = model.GuestNetworkHost
		}
		if err := m.src.store.CreateInstance(m.ctx, m.inst); err != nil {
			ht.Fatal(err)
		}
		if live {
			m.startJob(ht)
		} else {
			m.begin(ht)
		}
		hegel.RunStateful(ht, m, hegel.WithStatefulStepCount(steps), hegel.WithAlwaysCheckInvariants("InvariantOwnership", "InvariantDestination"))
	}, opts...)
}
