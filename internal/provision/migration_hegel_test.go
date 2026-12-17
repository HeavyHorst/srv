package provision

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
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
		return &Provisioner{cfg: cfg, store: st, vmRunner: noopVMRunner{}}
	}
	m.src = open("source", m.srcCfg, m.src)
	m.dst = open("destination", m.dstCfg, m.dst)
}

func (m *migrationMachine) begin(tc hegel.TestCase) {
	m.attempt++
	m.stale, m.token = m.token, fmt.Sprintf("transfer-%d", m.attempt)
	m.owner = ""
	// Interrupt after the durable fence but before the disk is available.
	interrupted := errors.New("disk unavailable")
	if hegel.Draw(tc, hegel.Booleans()) {
		m.src.vmRunner = coldTestRunner{call: func(vmrunner.ColdRequest) (vmrunner.ColdStatus, error) {
			return vmrunner.ColdStatus{}, interrupted
		}}
		_, err := m.src.PrepareMigration(m.ctx, m.inst.Name, "destination", m.token)
		m.src.vmRunner = noopVMRunner{}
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
	default:
		if _, err := m.src.FinishMigration(m.ctx, m.inst.Name, m.token, false); err != nil {
			tc.Errorf("commit: %v", err)
		}
		m.committed = true
	}
}

func (m *migrationMachine) RuleRetry(tc hegel.TestCase) {
	if m.owner == "source" || m.committed {
		if _, err := m.src.FinishMigration(m.ctx, m.inst.Name, m.token, !m.committed); err != nil {
			tc.Errorf("repeat finish: %v", err)
		}
	} else {
		m.prepare(tc)
	}
	tc.Event("migration-retry")
}

func (m *migrationMachine) RuleStale(tc hegel.TestCase) {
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
	want := "preparing"
	switch {
	case m.owner == "source":
		want = "aborted"
	case m.committed:
		want = "completed"
	case m.prepared:
		want = "prepared"
	}
	if err != nil || journal.Token != m.token || journal.Phase != want || journal.Target != "destination" {
		tc.Errorf("want %s %s, got %+v: %v", m.token, want, journal, err)
	}
	srcErr := m.src.migrationFence(m.ctx, m.inst.Name)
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
	hegel.Test(t, func(ht *hegel.T) {
		m := &migrationMachine{ctx: t.Context(), dir: ht.TempDir(), srcCfg: srcCfg, dstCfg: dstCfg, inst: inst, token: "obsolete"}
		m.RuleReopen(ht)
		defer func() { m.src.store.Close(); m.dst.store.Close() }()
		if err := m.src.store.CreateInstance(m.ctx, inst); err != nil {
			ht.Fatal(err)
		}
		m.begin(ht)
		hegel.RunStateful(ht, m, hegel.WithStatefulStepCount(steps), hegel.WithAlwaysCheckInvariants("InvariantOwnership", "InvariantDestination"))
	}, opts...)
}
