package service

import (
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"srv/internal/model"
	"srv/internal/store"
)

func TestMetricsMigration(t *testing.T) {
	cfg := loadServiceTestConfig(t, nil)
	s, err := store.Open(cfg.DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	a := &App{cfg: cfg, store: s}
	scrape := func() string {
		w := httptest.NewRecorder()
		a.metricsHandler().ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
		if w.Code != 200 {
			t.Fatal(w.Code, w.Body)
		}
		return w.Body.String()
	}
	if body := scrape(); strings.Contains(body, "snapshot_age") || strings.Contains(body, "full_scan") {
		t.Fatal(body)
	}
	j := model.PreCopy{ID: "secret-id", InstanceID: "secret-instance", Name: "secret-name", Confirmed: "secret-token", ConfirmedAt: time.Now().UTC().Add(-time.Minute).Format(time.RFC3339Nano)}
	if err := s.SavePreCopy(t.Context(), j); err != nil {
		t.Fatal(err)
	}
	unlock := a.lockInstance(j.Name)
	done := make(chan struct{})
	go func() {
		a.lockMigrationDisk(j.Name, "send-disk")()
		close(done)
	}()
	deadline := time.Now().Add(time.Second)
	for a.migrationMetrics.queued.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	queued := scrape()
	unlock()
	<-done
	if !strings.Contains(queued, "srv_migration_transfers_queued 1\n") {
		t.Fatal(queued)
	}
	finish := a.migrationMetrics.beginTransfer()
	if _, err := io.Copy(io.Discard, migrationReader{strings.NewReader("abc"), &a.migrationMetrics}); err != nil {
		t.Fatal(err)
	}
	a.migrationMetrics.fullScan(500)
	body := scrape()
	finish()
	for _, want := range []string{
		"srv_migration_transfers_active 1\n", "srv_migration_transfers_queued 0\n",
		"srv_migration_precopy_jobs 1\n", "srv_migration_oldest_confirmed_snapshot_age_seconds ",
		"srv_migration_received_bytes_total 3\n", "# TYPE srv_migration_full_scans_total counter\n",
		`srv_migration_full_scans_total{reason="source_snapshot"} 1`,
		`srv_migration_full_scan_bytes_total{reason="source_snapshot"} 500`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q: %s", want, body)
		}
	}
	if strings.Contains(body, "secret") || !strings.Contains(scrape(), "srv_migration_transfers_active 0\n") {
		t.Fatal(body)
	}
}
