package service

import (
	"io"
	"sync/atomic"
	"time"
)

type migrationMetrics struct {
	queued, active atomic.Int64
	sent, received atomic.Uint64
	scans, scanned atomic.Uint64
}

// Count only requests waiting for service admission, not scheduled jobs,
// probes or the runner's private payload queue.
func (a *App) lockMigrationDisk(name, action string) func() {
	switch action {
	case "send-base", "send-disk", "receive-base", "receive-disk":
		if unlock := a.acquireInstance(name, false); unlock != nil {
			return unlock
		}
		a.migrationMetrics.queued.Add(1)
		defer a.migrationMetrics.queued.Add(-1)
	}
	return a.lockInstance(name)
}

func (m *migrationMetrics) beginTransfer() func() {
	m.active.Add(1)
	return func() { m.active.Add(-1) }
}

type migrationReader struct {
	in io.Reader
	m  *migrationMetrics
}

func (r migrationReader) Read(p []byte) (int, error) {
	n, err := r.in.Read(p)
	r.m.received.Add(uint64(n))
	return n, err
}

// Call only for a fresh runner-reported rootfs hash, never a cached manifest.
func (m *migrationMetrics) fullScan(bytes int64) {
	m.scans.Add(1)
	m.scanned.Add(uint64(bytes))
}

func (m *migrationMetrics) collect(out metricFamilies, jobs int, oldest time.Time) {
	out.add("migration_transfers_active", "", m.active.Load())
	out.add("migration_transfers_queued", "", m.queued.Load())
	out.add("migration_sent_bytes_total", "", m.sent.Load())
	out.add("migration_received_bytes_total", "", m.received.Load())
	if scans := m.scans.Load(); scans > 0 {
		out.add("migration_full_scans_total", `reason="source_snapshot"`, scans)
		out.add("migration_full_scan_bytes_total", `reason="source_snapshot"`, m.scanned.Load())
	}
	out.add("migration_precopy_jobs", "", jobs)
	if !oldest.IsZero() {
		out.add("migration_oldest_confirmed_snapshot_age_seconds", "", max(0, time.Since(oldest).Seconds()))
	}
}
