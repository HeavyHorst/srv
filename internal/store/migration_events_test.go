package store

import (
	"strings"
	"testing"
	"time"

	"srv/internal/model"
)

func TestMigrationAbortRetiresPreCopy(t *testing.T) {
	s := newTestStore(t)
	ctx := t.Context()
	j := model.PreCopy{ID: "job", InstanceID: "source", Confirmed: "parent", Interval: time.Hour}
	if err := s.SavePreCopy(ctx, j); err != nil {
		t.Fatal(err)
	}
	m := model.Migration{InstanceID: j.InstanceID, Token: j.ID, Phase: "prepared"}
	if err := s.PutMigration(ctx, m); err != nil {
		t.Fatal(err)
	}
	if s.CheckPreCopyFence(ctx, j.InstanceID) == nil {
		t.Fatal("lost live fence before recovery")
	}
	m.Phase = "aborted"
	if err := s.PutMigration(ctx, m); err != nil {
		t.Fatal(err)
	}
	if err := s.CheckPreCopyFence(ctx, j.InstanceID); err != nil {
		t.Fatalf("abort left live fence: %v", err)
	}
	if got, err := s.PreCopyByID(ctx, j.ID); err != nil || !got.Aborting || got.Interval != 0 || got.Confirmed != j.Confirmed {
		t.Fatal("missing cleanup after recovery", got, err)
	}
}

func TestMigrationEvents(t *testing.T) {
	s := newTestStore(t)
	ctx := t.Context()
	if err := s.CreateInstance(ctx, model.Instance{ID: "source", Name: "example", State: model.StateReady}); err != nil {
		t.Fatal(err)
	}
	j := model.PreCopy{ID: "secret-job", InstanceID: "source", Pending: "secret-snapshot", Bandwidth: 2 << 20}
	if err := s.SavePreCopy(ctx, j); err != nil {
		t.Fatal(err)
	}
	if got, err := s.PreCopy(ctx, j.InstanceID); err != nil || got.Bandwidth != j.Bandwidth {
		t.Fatalf("pending bandwidth=%d err=%v", got.Bandwidth, err)
	}
	at := time.Now().UTC().Add(-time.Minute)
	j.Confirmed, j.Pending, j.Generation = j.Pending, "", 1
	j.ConfirmedAt, j.Estimate = at.Format(time.RFC3339Nano), time.Second
	j.Sample = model.PreCopySample{Bytes: 11, Elapsed: 2 * time.Second}
	if err := s.ConfirmPreCopy(ctx, j); err != nil {
		t.Fatal(err)
	}
	if got, err := s.PreCopyByID(ctx, j.ID); err != nil || got.Bandwidth != j.Bandwidth {
		t.Fatalf("confirmed bandwidth=%d err=%v", got.Bandwidth, err)
	}
	if s.ConfirmPreCopy(ctx, j) == nil {
		t.Fatal("confirmed the same round twice")
	}
	if jobs, oldest, err := s.MigrationSnapshotStats(ctx); err != nil || jobs != 1 || !oldest.Equal(at) {
		t.Fatalf("snapshot stats: %d %s %v", jobs, oldest, err)
	}
	m := model.Migration{InstanceID: j.InstanceID, Token: j.ID, WasRunning: true, Phase: "prepared"}
	if err := s.PutMigration(ctx, m); err != nil {
		t.Fatal(err)
	}
	if s.RecordMigrationCutover(ctx, m.InstanceID, m.Token, time.Second) == nil {
		t.Fatal("accepted cutover before completion")
	}
	m.Phase = "completed"
	if err := s.PutMigration(ctx, m); err != nil {
		t.Fatal(err)
	}
	if jobs, oldest, err := s.MigrationSnapshotStats(ctx); err != nil || jobs != 0 || !oldest.IsZero() {
		t.Fatalf("retired snapshot stats: %d %s %v", jobs, oldest, err)
	}
	if s.RecordMigrationCutover(ctx, m.InstanceID, "wrong", time.Second) == nil || s.RecordMigrationCutover(ctx, m.InstanceID, m.Token, 0) == nil {
		t.Fatal("accepted invalid cutover")
	}
	if err := s.RecordMigrationCutover(ctx, m.InstanceID, m.Token, 250*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if s.RecordMigrationCutover(ctx, m.InstanceID, m.Token, time.Second) == nil {
		t.Fatal("accepted replacement measurement")
	}
	events, err := s.ListEvents(ctx, m.InstanceID, 10)
	if err != nil || len(events) != 2 || events[0].Type != "migration-cutover" || !strings.Contains(events[0].Message, "250ms") ||
		events[1].Type != "migration-round" || !strings.Contains(events[1].Message, "estimated downtime 1s") {
		t.Fatalf("events: %+v %v", events, err)
	}
	for _, e := range events {
		if strings.Contains(e.Message+e.Payload, "secret") {
			t.Fatal("event exposed a token")
		}
	}
}
