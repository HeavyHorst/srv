package store

import (
	"testing"
	"time"

	"srv/internal/model"
)

func TestHasLiveMigrationStart(t *testing.T) {
	s, ctx := newTestStore(t), t.Context()
	i := testInstance("fresh", model.StateStopped, time.Now().UTC())
	check := func(inst model.Instance, want bool) {
		t.Helper()
		if got, err := s.HasLiveMigrationStart(ctx, inst); err != nil || got != want {
			t.Fatalf("live = %v, %v; want %v", got, err, want)
		}
	}
	check(i, false)
	if err := s.GrantMigrationStart(ctx, i, "token", "peer", "login"); err != nil {
		t.Fatal(err)
	}
	check(i, false)
	for _, r := range []model.ImportReceipt{
		{InstanceID: i.ID, Token: "token", Phase: "importing"},
		{InstanceID: i.ID, Token: "other", Phase: "imported"},
		{InstanceID: i.ID, Token: "token", Phase: "imported"},
	} {
		if err := s.PutImportReceipt(ctx, r); err != nil {
			t.Fatal(err)
		}
		check(i, r.Token == "token" && r.Phase == "imported")
	}
	changed := i
	changed.ID = "replacement"
	check(changed, false)
	changed = i
	changed.UpdatedAt = i.UpdatedAt.Add(time.Second)
	check(changed, false)
	check(i, true)
	if err := s.ConsumeMigrationStart(ctx, i, "token", "peer", "login"); err != nil {
		t.Fatal(err)
	}
	check(i, false)
	if err := s.GrantMigrationStart(ctx, i, "token", "peer", "login"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE migration_starts SET expires=?`, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	check(i, false)
}

func TestMigrationBackupSeriesConfirmation(t *testing.T) {
	s := newTestStore(t)
	ctx := t.Context()
	i := testInstance("import", model.StateProvisioning, time.Now().UTC())
	r := model.ImportReceipt{InstanceID: i.ID, Token: "token", SourceInstanceID: "source", Phase: "importing", BackupSeriesID: "original", MigrationPeer: "peer", OffsiteBinding: "policy"}
	if err := s.ReserveImportReceipt(ctx, r); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateInstance(ctx, i); err != nil {
		t.Fatal(err)
	}
	confirm := func(r model.ImportReceipt) error {
		return s.ConfirmBackupSeries(ctx, r.InstanceID, r.SourceInstanceID, r.Token, r.MigrationPeer, r.OffsiteBinding)
	}
	if confirm(r) == nil {
		t.Fatal("confirmed incomplete import")
	}
	if err := s.FinalizeImport(ctx, i.ID, i.UpdatedAt); err != nil {
		t.Fatal(err)
	}
	r.Phase = "imported"
	if got, err := s.GetImportReceipt(ctx, i.ID); err != nil || got != r {
		t.Fatalf("receipt = %+v, %v", got, err)
	}
	for _, mutate := range []func(*model.ImportReceipt){
		func(r *model.ImportReceipt) { r.InstanceID = "replacement" },
		func(r *model.ImportReceipt) { r.SourceInstanceID = "other" },
		func(r *model.ImportReceipt) { r.Token = "other" },
		func(r *model.ImportReceipt) { r.MigrationPeer = "other" },
		func(r *model.ImportReceipt) { r.OffsiteBinding = "other" },
	} {
		bad := r
		mutate(&bad)
		if confirm(bad) == nil {
			t.Fatalf("accepted %+v", bad)
		}
	}
	if got, err := s.GetInstance(ctx, i.Name); err != nil || got.BackupSeries() != i.ID {
		t.Fatal("premature handoff", got, err)
	}
	for range 2 {
		if err := confirm(r); err != nil {
			t.Fatal(err)
		}
		if got, err := s.GetInstance(ctx, i.Name); err != nil || got.ID != i.ID || got.BackupSeries() != r.BackupSeriesID {
			t.Fatal("handoff", got, err)
		}
	}
}

func TestPreCopyCutoverJournal(t *testing.T) {
	s := newTestStore(t)
	ctx := t.Context()
	for _, phase := range []string{"preparing", "stopping"} {
		j := model.PreCopy{ID: phase, InstanceID: "source", Sparse: true, Inventory: "set", Confirmed: "parent"}
		if err := s.SavePreCopy(ctx, j); err != nil {
			t.Fatal(err)
		}
		m := model.Migration{InstanceID: j.InstanceID, Token: j.ID, Phase: phase}
		if err := s.PutMigration(ctx, m); err != nil {
			t.Fatal(err)
		}
		j.SparseCutover = phase == "stopping"
		if got, err := s.PreCopy(ctx, j.InstanceID); err != nil || got != j {
			t.Fatalf("%s: got %+v, %v", phase, got, err)
		}
		if err := s.TransitionMigration(ctx, j.InstanceID, j.ID, phase, "aborted"); err != nil {
			t.Fatal(err)
		}
		j.Aborting = true
		if got, err := s.PreCopyByID(ctx, j.ID); err != nil || got != j {
			t.Fatalf("%s after recovery: got %+v, %v", phase, got, err)
		}
	}
}

func TestStoppingRollsBackSparseCutover(t *testing.T) {
	s := newTestStore(t)
	ctx := t.Context()
	j := model.PreCopy{ID: "job", InstanceID: "source", Sparse: true, Inventory: "set"}
	if err := s.SavePreCopy(ctx, j); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `CREATE TRIGGER fail_stop BEFORE INSERT ON migrations BEGIN SELECT RAISE(ABORT,'stop failed'); END`); err != nil {
		t.Fatal(err)
	}
	if err := s.PutMigration(ctx, model.Migration{InstanceID: j.InstanceID, Token: j.ID, Phase: "stopping"}); err == nil {
		t.Fatal("expected stopping to fail")
	}
	if got, err := s.PreCopy(ctx, j.InstanceID); err != nil || got != j {
		t.Fatalf("failed stop changed journal: %+v, %v", got, err)
	}
}

func TestTransitionMigration(t *testing.T) {
	s := newTestStore(t)
	ctx := t.Context()
	m := model.Migration{InstanceID: "source", Token: "job", Phase: "sealed", Target: "peer", WasRunning: true}
	if err := s.PutMigration(ctx, m); err != nil {
		t.Fatal(err)
	}
	if s.TransitionMigration(ctx, m.InstanceID, "old", m.Phase, "released") == nil ||
		s.TransitionMigration(ctx, "other", m.Token, m.Phase, "returning") == nil {
		t.Fatal("accepted stale migration identity")
	}
	results := make(chan string, 2)
	for _, next := range []string{"returning", "released"} {
		go func() {
			if s.TransitionMigration(ctx, m.InstanceID, m.Token, m.Phase, next) != nil {
				results <- ""
			} else {
				results <- next
			}
		}()
	}
	a, b := <-results, <-results
	if (a == "") == (b == "") {
		t.Fatalf("expected one winner, got %q and %q", a, b)
	}
	m.Phase = a + b
	if got, err := s.GetMigration(ctx, m.InstanceID); err != nil || got != m {
		t.Fatalf("migration = %+v, %v; want %+v", got, err, m)
	}
}
