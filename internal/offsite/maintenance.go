package offsite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"strings"
	"time"

	"srv/internal/transfer"
)

type testReceipt struct {
	Series       string    `json:"series"`
	Generation   string    `json:"generation"`
	TestedAt     time.Time `json:"tested_at"`
	SweepPending bool      `json:"sweep_pending,omitempty"`
	createdAt    time.Time // Derived from the tested manifest, never from the receipt itself.
}

func receiptKey(series string) string { return "restore-tests/" + series + ".json" }

// ReceiptPresence is a polling hint for noticing revocations on other hosts.
// Existence alone never proves freshness or authorizes retention.
func (s *Store) ReceiptPresence(ctx context.Context) (map[string]bool, error) {
	present := make(map[string]bool)
	err := s.locked(ctx, false, func() error {
		keys, err := s.objects.List(ctx, "restore-tests/")
		if err != nil {
			return err
		}
		for _, key := range keys {
			id := strings.TrimSuffix(strings.TrimPrefix(key, "restore-tests/"), ".json")
			if !validGenerationID(id) || key != receiptKey(id) {
				return fmt.Errorf("unexpected restore-test receipt %q", key)
			}
			present[id] = true
		}
		return nil
	})
	return present, err
}

func (s *Store) putReceipt(ctx context.Context, receipt testReceipt) error {
	b, err := json.Marshal(receipt)
	if err != nil {
		return err
	}
	key := receiptKey(receipt.Series)
	return s.Put(ctx, key, s.encode(key, b))
}

type Maintenance struct {
	Series, PolicyHash string
	KeepDays           int
	TestInterval       time.Duration
	TestOnly           bool         // A blocked capture authorizes a due drill, never retention.
	Recheck            func() error // Revalidate expiration authority just before deletion.
	BeforeDelete       func() error // Local revocation check while holding the HA instance lock.
}

type SeriesResult struct {
	Latest       Info
	LastTest     time.Time
	TestedBackup time.Time
	Report       Report // Expired is per series; object counts describe the shared sweep.
	Err          error
	slots        map[int64]string
}

var ErrPolicyConflict = errors.New("latest backup has a missing or conflicting policy")

// SlotCovered reports scheduled coverage from a status or preview, independent
// of a newer manual generation. Conflicting publications never count as success.
func (r SeriesResult) SlotCovered(slot int64, policy string) (bool, error) {
	if errors.Is(r.Err, ErrSlotConflict) {
		return false, ErrSlotConflict
	}
	hash, found := r.slots[slot]
	if found && (hash == "" || hash != policy) {
		return false, ErrSlotConflict
	}
	return found, nil
}

// PublishedSlot checks a handover without starting a dump or capture. Unlike
// ObserveSchedule it checks the referenced objects under the publication lock.
// A blocked capture may request a due drill from the same inventory, never GC.
func (s *Store) PublishedSlot(ctx context.Context, series string, slot int64, policy string, drill *Maintenance, validate func(json.RawMessage) error) (Info, error) {
	if !validGenerationID(series) || slot <= 0 {
		return Info{}, errors.New("invalid backup series or slot")
	}
	var found Info
	err := s.locked(ctx, false, func() error {
		all, err := s.inventory(ctx)
		if err != nil {
			return err
		}
		history := bySeries(all)[series]
		found, err = s.publishedSlotLocked(ctx, history, slot, policy)
		if err != nil || found.ID != "" || drill == nil {
			return err
		}
		if !drill.TestOnly || drill.Series != series || drill.TestInterval <= 0 || drill.Recheck == nil || validate == nil {
			return errors.New("invalid backup slot drill")
		}
		var result SeriesResult
		s.prepareSeries(ctx, history, *drill, false, validate, &result)
		return result.Err
	})
	return found, err
}

// A visible manifest can be the result of a rename followed by a failed
// directory sync. Confirm uniqueness first, then fence the visible generation.
func (s *Store) publishedSlotLocked(ctx context.Context, history []*manifest, slot int64, policy string) (Info, error) {
	var found *manifest
	for _, m := range history {
		if m.Slot != slot {
			continue
		}
		if found != nil || m.PolicyHash != policy {
			return Info{}, ErrSlotConflict
		}
		found = m
	}
	if found == nil {
		return Info{}, ctx.Err()
	}
	if err := s.checkPresence(ctx, *found); err != nil {
		return Info{}, err
	}
	if err := s.syncFiles(); err != nil {
		return Info{}, err
	}
	return found.Info, ctx.Err()
}

func scheduledSlots(history []*manifest) (map[int64]string, error) {
	slots := make(map[int64]string)
	for _, m := range history {
		if m.Slot == 0 {
			continue
		}
		if _, ok := slots[m.Slot]; ok {
			return nil, ErrSlotConflict
		}
		slots[m.Slot] = m.PolicyHash
	}
	return slots, nil
}

// Preserve newest-first order within this inventory only.
func bySeries(all []manifest) map[string][]*manifest {
	groups := make(map[string][]*manifest)
	for i := range all {
		id := all[i].Series()
		groups[id] = append(groups[id], &all[i])
	}
	return groups
}

// The schedule follows the series across hosts, not each new upload. Only
// count a test while its exact generation is still in the same series.
func (s *Store) seriesState(ctx context.Context, history []*manifest) (manifest, testReceipt, error) {
	var receipt testReceipt
	if len(history) == 0 {
		return manifest{}, receipt, nil
	}
	latest := *history[0]
	series := latest.Series()
	key := receiptKey(series)
	b, err := s.Get(ctx, key, 1024)
	if errors.Is(err, fs.ErrNotExist) {
		return latest, receipt, nil
	}
	if err != nil {
		return latest, receipt, err
	}
	b, err = s.decode(key, b)
	if err != nil {
		return latest, receipt, err
	}
	if err := json.Unmarshal(b, &receipt); err != nil {
		return latest, testReceipt{}, err
	}
	if receipt.Series != series || receipt.TestedAt.After(time.Now()) {
		return latest, testReceipt{}, errors.New("invalid restore-test receipt")
	}
	for _, m := range history {
		if m.ID == receipt.Generation && !receipt.TestedAt.Before(m.CreatedAt) {
			receipt.createdAt = m.CreatedAt
			return latest, receipt, nil
		}
	}
	return latest, testReceipt{}, nil
}

func (s *Store) SeriesStatus(ctx context.Context, series string) (Info, time.Time, error) {
	results, err := s.SeriesStatuses(ctx, []string{series})
	r := results[series]
	return r.Latest, r.LastTest, errors.Join(err, r.Err)
}

// SeriesStatuses does not initialize an unused store. Missing objects during
// inventory, unlike a missing initial store marker, are errors.
func (s *Store) SeriesStatuses(ctx context.Context, series []string) (map[string]SeriesResult, error) {
	results := statusResults(series)
	opened := false
	err := s.locked(ctx, false, func() error {
		opened = true
		return s.readStatuses(ctx, results)
	})
	if !opened && s.storeID == "" && errors.Is(err, fs.ErrNotExist) && !errors.Is(err, ErrUnlock) {
		err = nil
	}
	return results, err
}

// ObserveSchedule reads published metadata on a fresh connection without a
// publication lock. This is not a snapshot and must never authorize mutation.
func ObserveSchedule(ctx context.Context, c Config, series []string) (map[string]SeriesResult, error) {
	s, err := openStore(c, false)
	if err != nil {
		return nil, err
	}
	if dir, ok := s.objects.(*directoryObjects); ok {
		defer dir.root.Close()
	}
	return s.observeSchedule(ctx, series)
}

func (s *Store) observeSchedule(ctx context.Context, series []string) (results map[string]SeriesResult, err error) {
	if remote, ok := s.objects.(*sshObjects); ok {
		closeSession, openErr := remote.connect(ctx, sshCommand+remote.name+" observe")
		if openErr != nil {
			return nil, openErr
		}
		defer func() { err = errors.Join(err, closeSession()) }()
	}
	if err := s.checkMarkers(ctx, false); err != nil {
		return nil, err
	}
	results = statusResults(series)
	return results, s.readStatuses(ctx, results)
}

func statusResults(series []string) map[string]SeriesResult {
	results := make(map[string]SeriesResult, len(series))
	for _, id := range series {
		var r SeriesResult
		if !validGenerationID(id) {
			r.Err = errors.New("invalid backup series UUID")
		}
		results[id] = r
	}
	return results
}

func (s *Store) readStatuses(ctx context.Context, results map[string]SeriesResult) error {
	all, err := s.inventory(ctx)
	if err != nil {
		return err
	}
	groups := bySeries(all)
	for id, r := range results {
		if r.Err != nil {
			continue
		}
		m, receipt, err := s.seriesState(ctx, groups[id])
		slots, slotErr := scheduledSlots(groups[id])
		results[id] = SeriesResult{Latest: m.Info, LastTest: receipt.TestedAt, TestedBackup: receipt.createdAt, Err: errors.Join(err, slotErr), slots: slots}
	}
	return ctx.Err()
}

// TestDue can test a manual generation or a series whose next capture is
// blocked. It never runs retention or removes any backup objects.
func (s *Store) TestDue(ctx context.Context, series string, interval time.Duration, validate func(json.RawMessage) error) error {
	p := Maintenance{Series: series, TestInterval: interval, TestOnly: true}
	results, err := s.MaintainBatch(ctx, []Maintenance{p}, false, validate)
	return errors.Join(err, results[series].Err)
}

// Maintain tests and retires generations of one series under the publication
// lock. A missing or different policy never authorizes expiring a generation.
func (s *Store) Maintain(ctx context.Context, series, policyHash string, keepDays int, testInterval time.Duration, dryRun bool, validate func(json.RawMessage) error) (Report, error) {
	p := Maintenance{Series: series, PolicyHash: policyHash, KeepDays: keepDays, TestInterval: testInterval}
	// Single-series callers decide separately whether to test on conflict.
	results, err := s.maintainBatch(ctx, []Maintenance{p}, dryRun, false, validate)
	r := results[series]
	return r.Report, errors.Join(err, r.Err)
}

type pendingSweep struct {
	receipt  testReceipt
	deadline time.Time
}

// MaintainBatch checks each replacement independently, then collects only the
// union of authorized expirations. Inventory and lock errors affect the whole
// batch. A failed drill protects its entire series, including shared chunks.
// A conflicting policy still allows a due drill, but never retention.
func (s *Store) MaintainBatch(ctx context.Context, requests []Maintenance, dryRun bool, validate func(json.RawMessage) error) (map[string]SeriesResult, error) {
	return s.maintainBatch(ctx, requests, dryRun, true, validate)
}

func (s *Store) maintainBatch(ctx context.Context, requests []Maintenance, dryRun, drillConflicts bool, validate func(json.RawMessage) error) (map[string]SeriesResult, error) {
	results := make(map[string]SeriesResult, len(requests))
	for _, p := range requests {
		r := SeriesResult{Report: Report{DryRun: dryRun, Expired: []string{}}}
		if _, duplicate := results[p.Series]; duplicate {
			r.Err = errors.New("duplicate backup series")
		} else if !validGenerationID(p.Series) || p.TestInterval <= 0 || validate == nil ||
			!p.TestOnly && (p.PolicyHash == "" || p.KeepDays < 7 || p.KeepDays > 365000) {
			r.Err = errors.New("invalid backup maintenance policy")
		}
		results[p.Series] = r
	}
	err := s.locked(ctx, false, func() error {
		all, err := s.inventory(ctx)
		if err != nil {
			return err
		}
		groups := bySeries(all)
		pending := make(map[string]pendingSweep)
		shared := Report{DryRun: dryRun}
		for _, p := range requests {
			r := results[p.Series]
			if r.Err != nil {
				continue
			}
			if plan := s.prepareSeries(ctx, groups[p.Series], p, drillConflicts, validate, &r); plan != nil {
				pending[p.Series] = *plan
				shared.Expired = append(shared.Expired, r.Report.Expired...)
			}
			results[p.Series] = r
		}
		if len(pending) == 0 {
			return nil
		}
		recheck := func() error {
			for _, p := range requests {
				// A resumed sweep can have orphaned objects but no remaining
				// expired manifests. Its authority still has to be current.
				if _, ok := pending[p.Series]; ok && !dryRun && p.Recheck != nil {
					if err := p.Recheck(); err != nil {
						return err
					}
				}
			}
			now := time.Now()
			for _, plan := range pending {
				if !plan.deadline.IsZero() && !now.Before(plan.deadline) {
					return errors.New("restore-test became due during replacement verification")
				}
			}
			return ctx.Err()
		}
		var beforeDelete func() error
		for _, p := range requests {
			if plan, ok := pending[p.Series]; ok && p.BeforeDelete != nil {
				// HA maintenance holds exactly one guest lock. Never batch
				// other series under its deletion authority.
				if len(requests) != 1 {
					return errors.New("per-object maintenance requires a single series")
				}
				beforeDelete = func() error {
					if !plan.deadline.IsZero() && !time.Now().Before(plan.deadline) {
						return errors.New("restore-test became due during sweep")
					}
					return p.BeforeDelete()
				}
			}
		}
		err = s.sweepBatch(ctx, all, &shared, recheck, beforeDelete)
		for id, plan := range pending {
			r := results[id]
			r.Report.Indexes, r.Report.Chunks = shared.Indexes, shared.Chunks
			r.Err = err
			if err == nil && !dryRun {
				plan.receipt.SweepPending = false
				r.Err = s.putReceipt(ctx, plan.receipt)
			}
			results[id] = r
		}
		return nil
	})
	return results, err
}

func (s *Store) prepareSeries(ctx context.Context, history []*manifest, p Maintenance, drillConflicts bool, validate func(json.RawMessage) error, r *SeriesResult) *pendingSweep {
	latest, receipt, err := s.seriesState(ctx, history)
	r.Latest, r.LastTest, r.Err = latest.Info, receipt.TestedAt, err
	r.TestedBackup = receipt.createdAt
	if err != nil || latest.ID == "" {
		return nil
	}
	r.slots, r.Err = scheduledSlots(history)
	if r.Err != nil {
		return nil
	}
	if !p.TestOnly && latest.PolicyHash != p.PolicyHash {
		r.Err = ErrPolicyConflict
		if !drillConflicts || r.Report.DryRun {
			return nil
		}
		p.TestOnly = true
	}
	now := time.Now().UTC()
	expired := []string{}
	if !p.TestOnly {
		cutoff := now.AddDate(0, 0, -p.KeepDays)
		for _, m := range history {
			if m.PolicyHash == p.PolicyHash && m.CreatedAt.Before(latest.CreatedAt) && m.CreatedAt.Before(cutoff) {
				expired = append(expired, m.ID)
			}
		}
	}
	due := receipt.TestedAt.IsZero() || now.Sub(receipt.TestedAt) >= p.TestInterval || slices.Contains(expired, receipt.Generation)
	if due || len(expired) > 0 {
		var record *testReceipt
		if !r.Report.DryRun {
			// checkLocked first deletes the prior restore receipt.
			if p.Recheck != nil {
				if err := p.Recheck(); err != nil {
					r.Err = err
					return nil
				}
			}
			record = &receipt
			r.LastTest = time.Time{} // No confirmed receipt until checkLocked succeeds.
			r.TestedBackup = time.Time{}
		}
		if err := s.checkLocked(ctx, latest, due, validate, record); err != nil {
			r.Err = fmt.Errorf("check replacement %s: %w", latest.ID, err)
			return nil
		}
		r.LastTest = receipt.TestedAt
		r.TestedBackup = receipt.createdAt
	} else if !receipt.SweepPending {
		return nil
	}
	if p.TestOnly {
		return nil
	}
	r.Report.Expired = expired
	plan := &pendingSweep{receipt: receipt}
	if !due {
		plan.deadline = receipt.TestedAt.Add(p.TestInterval)
	}
	return plan
}

// A nil receipt keeps previews, verification and non-authoritative drills read-only.
// Otherwise revoke success before validation:
// cancellation or a crash must not let another host reuse an old test.
func (s *Store) checkLocked(ctx context.Context, m manifest, drill bool, validate func(json.RawMessage) error, receipt *testReceipt) error {
	if receipt != nil {
		if err := s.Delete(ctx, receiptKey(m.Series())); err != nil {
			return err
		}
	}
	if err := validate(m.VM); err != nil {
		return err
	}
	if drill {
		if err := s.restoreTestLocked(ctx, m); err != nil {
			return err
		}
		if receipt != nil {
			*receipt = testReceipt{Series: m.Series(), Generation: m.ID, TestedAt: time.Now().UTC(), createdAt: m.CreatedAt}
		}
	} else if err := s.verifyDisks(ctx, m); err != nil {
		return err
	}
	if receipt == nil {
		return nil
	}
	// Verification alone preserves the original test time and generation.
	// Persist the retry obligation before unpublishing any manifest.
	receipt.SweepPending = true
	return s.putReceipt(ctx, *receipt)
}

func (s *Store) restoreTestLocked(ctx context.Context, m manifest) error {
	for key, d := range m.Disks {
		f, err := os.CreateTemp("", "srv-restore-test-")
		if err != nil {
			return err
		}
		if err := os.Remove(f.Name()); err != nil {
			f.Close()
			return err
		}
		err = s.extract(ctx, m, key, transfer.Writer(ctx, f, transfer.Write, ""))
		if err == nil {
			err = ctx.Err()
		}
		if err == nil {
			err = f.Sync()
		}
		if err == nil {
			err = d.checkReadback(ctx, key, transfer.Reader(ctx, io.NewSectionReader(f, 0, d.Size), transfer.Read, ""))
		}
		if err = errors.Join(err, f.Close()); err != nil {
			return err
		}
	}
	return ctx.Err()
}
