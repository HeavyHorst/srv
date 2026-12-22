package vmrunner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"srv/internal/coldstore"
	"srv/internal/storage"
	"srv/internal/transfer"
)

// Neither the running status nor the throughput estimate authorizes a round.
// Only the durable proof checked under the generation lock does that.
type migrationVerification struct {
	running sync.Map // receipt path -> verificationRun
	rate    atomic.Int64
}

type verificationRun struct {
	receipt migrationDiskReceipt
	last    time.Time
	age     time.Duration
}

func (s *Server) lockMigrationTarget(ctx context.Context, name string) (context.Context, func(), error) {
	return s.lockMigrationSide(ctx, name, "migration-target.lock")
}

func (s *Server) verificationPaths(q MigrationDiskRequest) (path, dir string) {
	if q.TargetIndex {
		root := s.config.MigrationStoreDir
		return filepath.Join(root, ".precopy-"+q.Token), filepath.Join(root, "objects", q.Token)
	}
	q.PreCopy = true
	dir = s.migrationSource(q)
	return filepath.Join(dir, "manifest.json"), dir
}

func readVerificationReceipt(path string) (migrationDiskReceipt, error) {
	var r migrationDiskReceipt
	b, err := os.ReadFile(path)
	if err == nil {
		err = json.Unmarshal(b, &r)
	}
	return r, err
}

func (r migrationDiskReceipt) matchesVerification(q MigrationDiskRequest) bool {
	return r.Name == q.Name && r.InstanceID == q.InstanceID && r.Transfer.Index != nil &&
		r.Transfer.Disk.ID == q.Token && q.Binding != "" && q.Binding == r.Transfer.SetID &&
		(!q.TargetIndex || r.permitsReceiver(q))
}

func (r migrationDiskReceipt) verificationAge(target bool) (time.Duration, error) {
	if target {
		return FullVerifyAge(r.Transfer.Storage)
	}
	return FullVerifyAge(r.Pools...)
}

func (v verificationRun) status(running bool, err error) string {
	elapsed := time.Since(v.last)
	stamp := "last=unknown age=unknown due=now"
	if !v.last.IsZero() {
		stamp = fmt.Sprintf("last=%s age=%s due=%s", v.last.UTC().Format(time.RFC3339), elapsed.Round(time.Millisecond), v.last.Add(v.age).UTC().Format(time.RFC3339))
	}
	if err == nil && (v.last.IsZero() || elapsed < 0 || elapsed >= v.age) {
		err = errors.New("full verification missing, future or expired")
	}
	text := fmt.Sprintf("%s running=%t", stamp, running)
	if err != nil {
		text += " blocked: " + err.Error()
	}
	return text
}

func (s *Server) verifyGeneration(ctx context.Context, q MigrationDiskRequest) (MigrationDiskResult, error) {
	return s.verifyReceipt(ctx, q, nil)
}

func (s *Server) verifyReceipt(ctx context.Context, q MigrationDiskRequest, candidate *migrationDiskReceipt) (MigrationDiskResult, error) {
	var result MigrationDiskResult
	if !validName.MatchString(q.Name) || !canonicalColdUUID(q.InstanceID) || !canonicalColdUUID(q.Token) || q.VerifyReserve < 0 ||
		(q.Action != "index-status" && q.Action != "index-check" && q.Action != "index-refresh" && q.Action != "index-confirmed") {
		return result, errors.New("invalid migration verification request")
	}
	path, dir := s.verificationPaths(q)
	// Observers can see a long scan without waiting behind its exclusive lock.
	if q.Action == "index-status" {
		if active, ok := s.verification.running.Load(path); ok {
			v := active.(verificationRun)
			if !v.receipt.matchesVerification(q) {
				return result, errors.New("migration verification receipt mismatch")
			}
			result.Verification = v.status(true, nil)
			return result, nil
		}
	}
	lock := s.lockMigrationSource
	if q.TargetIndex {
		lock = s.lockMigrationTarget
	}
	// Admission must not wait behind a full scan, and one busy VM must not
	// stall the whole queue. Stop the timer after admission:
	// the inherited lock context is also used for the actual disk reads.
	var timer *time.Timer
	if candidate != nil || q.Action == "index-check" || q.Action == "index-confirmed" {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		defer cancel()
		timer = time.AfterFunc(150*time.Millisecond, cancel)
	}
	ctx, release, err := lock(ctx, q.Name)
	if release != nil {
		defer release()
	}
	if err == nil && (q.Action == "index-refresh" || q.Action == "index-confirmed") {
		// These writes bypass withDiskAdmission. As for live pre-copy, keep
		// only the generation lock for the potentially long scan.
		var unlock func()
		unlock, err = s.lockNameContext(ctx, q.Name)
		if err == nil {
			err = s.checkLocalDiskLocked(q.Name)
			unlock()
		}
	}
	if timer != nil && !timer.Stop() {
		return result, errors.New("migration generation busy; retry verification")
	}
	if err != nil {
		return result, err
	}
	r, err := readVerificationReceipt(path)
	if err != nil {
		return result, err
	}
	if !r.matchesVerification(q) || candidate != nil && (!r.Confirmed || !reflect.DeepEqual(*candidate, r)) {
		return result, errors.New("migration verification receipt mismatch")
	}
	if err := r.Transfer.ValidateIndex(); err != nil {
		return result, err
	}
	age, err := r.verificationAge(q.TargetIndex)
	if err != nil {
		return result, err
	}
	if q.VerifyReserve >= age {
		return result, errors.New("full verification lifetime does not cover cutover reserve")
	}
	last, _ := coldstore.IndexTime(dir)
	v := verificationRun{receipt: r, last: last, age: age}
	d := r.Transfer
	// LocalStat checks the namespace manifest and permanent deletion fence.
	// It releases the namespace lock before any proof or image scan.
	if q.TargetIndex && (q.Action == "index-check" || q.Action == "index-confirmed") {
		stored, err := coldstore.LocalStat(ctx, s.config.MigrationStoreDir, q.Token)
		if err != nil {
			return result, fmt.Errorf("migration target object unavailable: %w", err)
		}
		if stored != d.Disk {
			return result, errors.New("migration target object differs from receipt")
		}
	}
	if s.transfers != nil {
		ctx = s.transfers.Budget.Context(ctx, "")
	}
	ctx = transfer.WithPriority(ctx, transfer.Backup)
	if q.Action == "index-refresh" {
		// A manual refresh may have completed while discovery waited on a round.
		if candidate != nil && !s.verificationDue(last, age, d.Disk.Size) {
			return result, nil
		}
		// The final source generation pins the verification epoch used by the
		// metadata grant. Its creation and cleanup take this same source lock.
		if !q.TargetIndex && r.Job != "" {
			final := s.migrationSource(MigrationDiskRequest{Name: q.Name, Token: r.Job})
			if _, err := os.Lstat(final); !errors.Is(err, os.ErrNotExist) {
				return result, errors.New("source verification frozen: final generation exists or is inaccessible")
			}
		}
		s.verification.running.Store(path, v)
		defer s.verification.running.Delete(path)
		start := time.Now()
		s.log.Info("migration full verification started", "generation", q.Token, "target", q.TargetIndex, "status", v.status(true, nil))
		err = coldstore.RefreshIndex(ctx, dir, d.Disk, *d.Index)
		if err == nil {
			s.verification.rate.Store(int64(float64(d.Disk.Size) / time.Since(start).Seconds()))
			v.last, err = coldstore.IndexTime(dir)
		}
	}
	if err == nil {
		err = coldstore.CheckIndex(ctx, dir, d.Disk, *d.Index, age-q.VerifyReserve)
	}
	if err == nil && q.Action == "index-confirmed" {
		if r.Confirmed {
			// A prior rename may have succeeded but failed to sync its directory.
			err = storage.SyncPath(filepath.Dir(path))
		} else {
			r.Confirmed = true
			err = atomicColdJSON(path, r, 0600)
		}
	}
	result.Verification = v.status(false, err)
	if err == nil {
		result.IndexWork = coldstore.IndexMetrics(dir)
	}
	if q.Action == "index-status" {
		return result, nil // surface a blocked generation rather than losing its status
	}
	if q.Action == "index-refresh" {
		s.log.Info("migration full verification finished", "generation", q.Token, "target", q.TargetIndex, "status", result.Verification)
	}
	return result, err
}

func (s *Server) verificationDue(last time.Time, age time.Duration, size int64) bool {
	rate := s.verification.rate.Load()
	if rate <= 0 {
		rate = 32 << 20 // conservative initial estimate until the first measured scan
	}
	if s.transfers != nil {
		if limit := s.transfers.Budget.Rates[""][transfer.Read]; limit > 0 {
			rate = min(rate, limit)
		}
	}
	// Allow twice the measured scan time plus one discovery cycle. Leave
	// at least a tenth of the interval idle even for infeasible deadlines.
	elapsed := time.Since(last)
	lead := 2*float64(size)/float64(rate) + min(time.Minute, age/10).Seconds()
	return last.IsZero() || elapsed < 0 || elapsed >= age/10 && (age-elapsed).Seconds() <= lead
}

type verificationCandidate struct {
	request  MigrationDiskRequest
	receipt  migrationDiskReceipt
	deadline time.Time
}

// Discovery only supplies hints. Keep pending intents, stopped generations,
// legacy manifests and misplaced receipts out of the scan queue.
func (s *Server) discoverVerification(ctx context.Context) ([]verificationCandidate, time.Duration) {
	root := s.config.MigrationStoreDir
	var queue []verificationCandidate
	delay := time.Minute
	for _, pattern := range []string{"sources/*/pre-*/manifest.json", ".precopy-*"} {
		paths, _ := fs.Glob(os.DirFS(root), pattern)
		for _, rel := range paths {
			if ctx.Err() != nil {
				return nil, 0
			}
			path := filepath.Join(root, rel)
			token, target := strings.CutPrefix(rel, ".precopy-")
			if target && !canonicalColdUUID(token) {
				continue
			}
			r, err := readVerificationReceipt(path)
			if err != nil || !r.Confirmed || r.Transfer.Index == nil {
				continue
			}
			q := MigrationDiskRequest{Action: "index-refresh", Name: r.Name, InstanceID: r.InstanceID, Token: r.Transfer.Disk.ID,
				Binding: r.Transfer.SetID, TargetIndex: target, ReceiverPeer: r.ReceiverPeer, ReceiverLogin: r.ReceiverLogin}
			want, dir := s.verificationPaths(q)
			if want != path || !r.matchesVerification(q) {
				continue
			}
			age, err := r.verificationAge(target)
			if err != nil {
				s.log.Warn("migration verification policy", "generation", q.Token, "err", err)
				continue
			}
			delay = min(delay, max(time.Second, age/10))
			last, _ := coldstore.IndexTime(dir)
			if s.verificationDue(last, age, r.Transfer.Disk.Size) {
				queue = append(queue, verificationCandidate{q, r, last.Add(age)})
			}
		}
	}
	slices.SortStableFunc(queue, func(a, b verificationCandidate) int { return a.deadline.Compare(b.deadline) })
	return queue, delay
}

func (s *Server) runMigrationVerification(ctx context.Context) {
	if s.config.MigrationStoreDir == "" {
		return
	}
	for ctx.Err() == nil {
		queue, delay := s.discoverVerification(ctx)
		for _, item := range queue {
			if ctx.Err() != nil {
				return
			}
			q := item.request
			if _, err := s.verifyReceipt(ctx, q, &item.receipt); err != nil && ctx.Err() == nil && !errors.Is(err, os.ErrNotExist) {
				s.log.Warn("migration verification blocked", "generation", q.Token, "target", q.TargetIndex, "err", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
}
