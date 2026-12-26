package offsite

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"testing"
	"time"
)

func TestSlotReplayDurability(t *testing.T) {
	ctx, s := t.Context(), liveStore(t)
	d := &lostManifestResponse{directoryObjects: s.objects.(*directoryObjects), syncErr: errors.New("sync failed")}
	s.objects = d
	opts := CreateOptions{SeriesID: gcVM(1), Slot: 1, PolicyHash: "daily", Live: &LivePublication{
		CapturedAt: time.Now, BeforePublish: func(context.Context, Info) error { return nil },
	}}
	want, err := s.CreateFullSeries(ctx, "vm", s.storeID, opts, liveDisk)
	if !errors.Is(err, ErrPublishUnknown) || !errors.Is(err, d.syncErr) || want.ID == "" {
		t.Fatal(want, err)
	}
	check := func(expected Info, failure error) {
		t.Helper()
		for _, replay := range []func() (Info, error){
			func() (Info, error) { return s.PublishedSlot(ctx, opts.SeriesID, opts.Slot, opts.PolicyHash, nil, nil) },
			func() (Info, error) { return s.CreateFullSeries(ctx, "vm", s.storeID, opts, nil) },
		} {
			got, err := replay()
			if got != expected || !errors.Is(err, failure) || d.writes != 1 {
				t.Fatal(got, err, d.writes)
			}
		}
	}
	check(Info{}, d.syncErr)
	d.syncErr = nil
	check(want, nil)
	if err := s.Delete(ctx, indexKey(want.ID, "rootfs")); err != nil {
		t.Fatal(err)
	}
	check(Info{}, fs.ErrNotExist)
}

func TestSlotConflictHistory(t *testing.T) {
	for _, policies := range [][2]string{{"daily", "weekly"}, {"weekly", "daily"}, {"daily", "daily"}} {
		t.Run(policies[0]+"-then-"+policies[1], func(t *testing.T) {
			ctx, s := t.Context(), liveStore(t)
			series := gcVM(1)
			for i, policy := range policies {
				info := maintenanceGeneration(t, s, "vm", series, policy, 31-30*i, byte(i))
				m, err := s.read(ctx, info.ID)
				if err != nil {
					t.Fatal(err)
				}
				m.Slot = 1
				if err := s.publish(ctx, m); err != nil {
					t.Fatal(err)
				}
			}
			opts := CreateOptions{SeriesID: series, Slot: 1, PolicyHash: "daily"}
			if i, err := s.CreateSeries(ctx, "vm", opts, nil); !errors.Is(err, ErrSlotConflict) || i.ID != "" {
				t.Fatal("replay", i, err)
			}
			if i, err := s.PublishedSlot(ctx, series, 1, "daily", nil, nil); !errors.Is(err, ErrSlotConflict) || i.ID != "" {
				t.Fatal("handover", i, err)
			}
			status, err := s.SeriesStatuses(ctx, []string{series})
			if err != nil {
				t.Fatal(err)
			}
			if covered, err := status[series].SlotCovered(1, "daily"); covered || !errors.Is(err, ErrSlotConflict) {
				t.Fatal("status", covered, err)
			}
			for _, dry := range []bool{true, false} {
				if report, err := s.Maintain(ctx, series, policies[1], 7, time.Hour, dry, validateFixture); !errors.Is(err, ErrSlotConflict) || len(report.Expired) != 0 {
					t.Fatal("retention", report, err)
				}
			}
			if all, err := s.List(ctx, ""); err != nil || len(all) != 2 {
				t.Fatal(all, err)
			}
		})
	}
}

func TestPublishedSlotDrill(t *testing.T) {
	ctx, s := t.Context(), liveStore(t)
	series := gcVM(1)
	old := maintenanceGeneration(t, s, "vm", series, "daily", 31, 1)
	opts := CreateOptions{SeriesID: series, Slot: 1, PolicyHash: "daily"}
	latest, err := s.CreateFullSeries(ctx, "vm", s.storeID, opts, liveDisk)
	if err != nil {
		t.Fatal(err)
	}
	counts := &maintenanceCounts{directoryObjects: s.objects.(*directoryObjects), lists: map[string]int{}}
	s.objects = counts
	denied := errors.New("owner changed")
	checks, tests := 0, 0
	drill := &Maintenance{Series: series, PolicyHash: "daily", KeepDays: 7, TestOnly: true, TestInterval: time.Hour, Recheck: func() error {
		checks++
		if counts.lock == nil {
			t.Fatal("recheck without store lock")
		}
		if checks == 1 {
			return denied
		}
		return nil
	}}
	validate := func(data json.RawMessage) error {
		tests++
		return validateFixture(data)
	}
	if got, err := s.PublishedSlot(ctx, series, 1, "daily", drill, validate); err != nil || got != latest || checks != 0 {
		t.Fatal(got, err, checks)
	}
	for _, want := range []error{denied, nil, nil} {
		counts.locks, counts.manifests = 0, 0
		clear(counts.lists)
		got, err := s.PublishedSlot(ctx, series, 2, "daily", drill, validate)
		if !errors.Is(err, want) || got.ID != "" || counts.locks != 1 || counts.manifests != 2 || counts.lists["manifests/"] != 1 {
			t.Fatal(got, err, counts)
		}
	}
	if _, err := s.read(ctx, old.ID); err != nil || checks != 2 || tests != 1 {
		t.Fatal("unexpected retention or drill count", err, checks, tests)
	}
}
