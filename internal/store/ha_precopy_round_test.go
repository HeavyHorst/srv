package store

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
)

func runningHARoundSource(t *testing.T, s *Store) HAOperation {
	t.Helper()
	ctx := t.Context()
	op, inst := testHAPreCopy()
	if err := s.CreateInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	if err := s.BeginHAPreCopy(ctx, op, "", &inst, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.SetHAPreCopyPhase(ctx, op, "running"); err != nil {
		t.Fatal(err)
	}
	op.Phase = "running"
	return op
}

func TestHARoundSchedule(t *testing.T) {
	ctx := t.Context()
	s := newTestStore(t)
	op, inst := testHAPreCopy()
	op.Payload = `{"sync_interval":1000000000}`
	if err := s.CreateInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	if err := s.BeginHAPreCopy(ctx, op, "", &inst, nil); err != nil {
		t.Fatal(err)
	}
	check := func(host string, count int) {
		t.Helper()
		jobs, err := s.ScheduledHARounds(ctx, host)
		if err != nil || len(jobs) != count || count == 1 && jobs[0] != op {
			t.Fatal(host, jobs, err)
		}
	}
	check(op.Source, 0)
	if err := s.SetHAPreCopyPhase(ctx, op, "running"); err != nil {
		t.Fatal(err)
	}
	op.Phase = "running"
	check(op.Source, 1)
	check(op.Target, 0)
	if err := s.InterruptHA(ctx); err != nil {
		t.Fatal(err)
	}
	check(op.Source, 0)
}

func TestHARoundReceipts(t *testing.T) {
	ctx := t.Context()
	s := newTestStore(t)
	op := runningHARoundSource(t, s)
	original := op
	var first HAOperation
	for round, data := range []string{`{"set":"a","bytes":1024}`, `{"set":"a","bytes":42}`} {
		id := uuid.NewString()
		if got, err := s.BeginHARound(ctx, op, id, "ops", op.Round+1); err == nil || got != op {
			t.Fatal("accepted wrong round", got, err)
		}
		var err error
		op, err = s.BeginHARound(ctx, op, id, "ops", int64(round))
		if err != nil || op.Step != "copying" || op.Round != int64(round) {
			t.Fatal(op, err)
		}
		if round == 0 {
			if got, err := s.SaveHARound(ctx, op, id, "dirty", ""); err == nil || got != op {
				t.Fatal("missing placement", got, err)
			}
		} else if got, err := s.SaveHARound(ctx, op, first.ID, "recovery_required", ""); err == nil || got != op {
			t.Fatal("accepted earlier receipt", got, err)
		}
		for _, invalid := range []struct{ step, data string }{{"prepared", data}, {"copying", "{"}} {
			if got, err := s.SaveHARound(ctx, op, id, invalid.step, invalid.data); err == nil || got != op {
				t.Fatal("accepted invalid progress", got, err)
			}
		}
		op, err = s.SaveHARound(ctx, op, id, "copying", `{"set":"a"}`)
		if err != nil {
			t.Fatal(err)
		}
		op, err = s.SaveHARound(ctx, op, id, "dirty", "")
		if err != nil || op.Step != "dirty" || op.RoundData != `{"set":"a"}` {
			t.Fatal(op, err)
		}
		op, err = s.SaveHARound(ctx, op, id, "prepared", data)
		if err != nil || op.Step != "prepared" || op.Phase != "running" || op.Round != int64(round+1) || op.RoundData != data || op.Payload != original.Payload {
			t.Fatal(op, err)
		}
		if got, err := s.HAForName(ctx, op.Name); err != nil || got != op || s.CheckHAFence(ctx, op.Name) == nil {
			t.Fatal(got, err)
		}
		receipt, err := s.HAOperation(ctx, id)
		if err != nil || receipt.Phase != "completed" || receipt.Step != "prepared" || receipt.Round != op.Round || receipt.RoundData != data || receipt.Actor != "ops" || receipt.Action != "precopy-sync" {
			t.Fatal(receipt, err)
		}
		if round == 0 {
			first = receipt
		}
		if got, err := s.BeginHARound(ctx, op, id, "ops", op.Round); err == nil || got != op {
			t.Fatal("reused sync ID", got, err)
		}
	}
	commit, abort := uuid.NewString(), uuid.NewString()
	for range 2 {
		if err := s.RecordHAPreCopyRejection(ctx, op, commit, "ops", "commit", 2); err != nil {
			t.Fatal(err)
		}
		if err := s.BeginHAPreCopyAbort(ctx, op, abort, "ops"); err != nil {
			t.Fatal(err)
		}
		if err := s.FinishHAPreCopyAbort(ctx, op, abort, "ops"); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := s.HAOperation(ctx, first.ID); err != nil || got != first {
		t.Fatal("changed confirmed round", got, err)
	}
	if got, err := s.HAOperation(ctx, commit); err != nil || got.Round != 2 || got.Phase != "blocked" {
		t.Fatal(got, err)
	}
}

func TestHARoundConcurrentRestart(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "ha.db")
	open := func() *Store {
		s, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	a, b := open(), open()
	op := runningHARoundSource(t, a)
	type result struct {
		id  string
		job HAOperation
		err error
	}
	results := make(chan result, 2)
	for _, s := range []*Store{a, b} {
		go func() {
			id := uuid.NewString()
			job, err := s.BeginHARound(ctx, op, id, op.Actor, 0)
			results <- result{id, job, err}
		}()
	}
	win, lose := <-results, <-results
	if win.err != nil {
		win, lose = lose, win
	}
	if win.err != nil || lose.err == nil || lose.job != op {
		t.Fatal(win, lose)
	}
	if _, err := a.HAOperation(ctx, lose.id); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("leaked losing receipt", err)
	}
	job, err := a.SaveHARound(ctx, win.job, win.id, "copying", `{"set":"a"}`)
	if err != nil {
		t.Fatal(err)
	}
	job, err = a.SaveHARound(ctx, job, win.id, "dirty", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(a.Close(), b.Close()); err != nil {
		t.Fatal(err)
	}
	s := open()
	defer s.Close()
	if err := s.InterruptHA(ctx); err != nil {
		t.Fatal(err)
	}
	if got, err := s.SaveHARound(ctx, job, win.id, "prepared", `{}`); err == nil || got != job {
		t.Fatal("resumed interrupted round", got, err)
	}
	job.Phase = "recovery_required"
	if got, err := s.HAForName(ctx, op.Name); err != nil || got != job {
		t.Fatal(got, err)
	}
	abort := uuid.NewString()
	if err := s.BeginHAPreCopyAbort(ctx, job, abort, "ops"); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishHAPreCopyAbort(ctx, job, abort, "ops"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{op.ID, abort, win.id} {
		if got, err := s.HAOperation(ctx, id); err != nil || got.Phase != "aborted" || got.RoundData != job.RoundData {
			t.Fatal(got, err)
		}
	}
}

func TestHARoundLostStart(t *testing.T) {
	ctx := t.Context()
	s := newTestStore(t)
	op := runningHARoundSource(t, s)
	id := uuid.NewString()
	op, err := s.BeginHARound(ctx, op, id, op.Actor, 0)
	if err != nil {
		t.Fatal(err)
	}
	op, err = s.SaveHARound(ctx, op, id, "copying", `{"set":"a"}`)
	if err != nil {
		t.Fatal(err)
	}
	inst, err := s.GetInstance(ctx, op.Name)
	if err != nil {
		t.Fatal(err)
	}
	inst.StartRequestID = uuid.NewString()
	if err := s.UpdateInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	if got, err := s.SaveHARound(ctx, op, id, "dirty", ""); err == nil || got != op {
		t.Fatal("accepted changed start", got, err)
	}
	want := op
	want.Phase = "recovery_required"
	if got, err := s.SaveHARound(ctx, op, id, "recovery_required", ""); err != nil || got != want {
		t.Fatal(got, err)
	}
	if got, err := s.HAOperation(ctx, id); err != nil || got.Phase != want.Phase || got.Step != want.Step || got.RoundData != want.RoundData {
		t.Fatal(got, err)
	}
}
