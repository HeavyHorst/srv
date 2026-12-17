package vmrunner

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
)

func TestCreateSnapshotOnlyAllowsBundleComponents(t *testing.T) {
	const stage = ".incomplete-20260703T014501.000000000Z-321"
	for _, req := range []createSnapshotRequest{
		{stage, ".", "root", true},
		{stage, ".", "root", false},
		{stage, "instances/demo/disk", "disk-000000", false},
		{stage, "backups/demo/backup/disk", "disk-000001", false},
	} {
		if !req.valid() {
			t.Errorf("rejected %+v", req)
		}
	}
	for _, req := range []createSnapshotRequest{
		{"../" + stage, ".", "root", true},
		{stage, ".", "../root", false},
		{stage, "instances/../disk", "disk-000000", false},
		{stage, "instances/demo/disk", "disk-000000", true},
		{stage, "instances/demo/disk", "root", false},
		{stage, "jailer/demo/disk", "disk-000000", false},
	} {
		if req.valid() {
			t.Errorf("accepted %+v", req)
		}
	}
}

func TestSealSnapshotRequiresPrivateStageAndIdentity(t *testing.T) {
	handler := NewServer(nil, ServerConfig{InstancesDir: t.TempDir()}).Handler()
	const id = "20260703T014501.000000000Z"
	const stage = ".incomplete-" + id + "-321"
	for _, req := range []sealSnapshotRequest{
		{Stage: stage},
		{Stage: id, UUID: uuid.New()},
		{Stage: "../" + stage, UUID: uuid.New()},
		{Stage: stage + "/../instances/demo", UUID: uuid.New()},
		{Stage: stage + "/disk-000000", UUID: uuid.New()},
	} {
		body, err := json.Marshal(req)
		if err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(http.MethodPost, sealSnapshotEndpoint, bytes.NewReader(body)))
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: want bad request, got %d: %s", body, w.Code, w.Body)
		}
	}
}
