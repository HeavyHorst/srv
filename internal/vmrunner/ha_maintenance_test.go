package vmrunner

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestHAMaintenanceMux(t *testing.T) {
	s := NewServer(nil, ServerConfig{})
	s.haMaintenance = true
	h := s.Handler()
	check := func(path string, want int) {
		t.Helper()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, path, nil))
		if w.Code != want {
			t.Errorf("%s: got %d, want %d", path, w.Code, want)
		}
	}
	for _, path := range []string{
		"/vm/start", "/vm/start-v2", "/vm/start-state-v1", "/vm/start-managed-v1", "/vm/start-root-lv-v1", haStartEndpoint,
		"/vm/boot-artifacts-v1", "/vm/stop", "/vm/stop-state-v1", "/vm/cache-stop-v1", "/vm/metrics", "/pool/resize",
		"/vm/cold-disk-v1", "/vm/migration-disk-v1", blockEndpoint, transferPath, haSourceEndpoint, haBackupEndpoint, haLiveBackupEndpoint,
		haUnboundEndpoint + "demo", haCaptureEndpoint, haCaptureV2Endpoint, haReferenceEndpoint,
	} {
		check(path, http.StatusNotFound)
	}
	for _, path := range []string{haApplyEndpoint, haInventoryEndpoint, "/vm/start-result"} {
		check(path, http.StatusBadRequest) // empty body reached the decoder
	}
	check(poolReportPath, http.StatusOK)
	check("/vm/drain", http.StatusNoContent)
}
