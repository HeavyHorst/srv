package vmrunner

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestHAPeerPressureBeforeFreeze(t *testing.T) {
	q := haCopyFixture()
	q.Set.ResourceID, q.Generation = uuid.NewString(), 1
	b := HALiveBackup{Binding: q, Owner: HALiveOwner{RequestID: uuid.NewString(), BootID: uuid.NewString(), PID: 77, Ticks: 91},
		JobID: uuid.NewString(), SeriesID: uuid.NewString(), StoreID: uuid.NewString(), ManifestID: uuid.NewString()}
	c := receiptHTTPClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rc := http.NewResponseController(w)
		var req haCaptureRequest
		dec := json.NewDecoder(r.Body)
		if rc.EnableFullDuplex() != nil || dec.Decode(&req) != nil || !req.PeerCheck {
			t.Error("missing peer-check negotiation")
			return
		}
		cut := haCut{Step: "peer-check", Manifest: b.ManifestID, JobID: b.JobID, Nonce: req.Nonce}
		if json.NewEncoder(w).Encode(cut) != nil || rc.Flush() != nil || dec.Decode(&cut) == nil {
			t.Error("unexpected peer authorization")
		}
	}))
	checks := 0
	pressure := errors.New("peer under pressure")
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	ctx = WithHAPeerCheck(ctx, func(context.Context, HARequest) error {
		checks++
		if checks == 1 {
			return nil
		}
		return pressure
	})
	_, err := c.CaptureHA(ctx, b, func(context.Context) (func() error, error) {
		t.Fatal("guest frozen despite peer pressure")
		return nil, nil
	}, nil)
	if !errors.Is(err, pressure) || checks != 2 {
		t.Fatal(checks, err)
	}
}

func TestHAPreCopyStatusIsReadOnly(t *testing.T) {
	s, q := preCopyFixture(t, 1, "enable")
	q.Action = "precopy-status"
	if _, err := s.applyHA(t.Context(), q); err == nil {
		t.Fatal("confirmed missing job")
	}
	q.Action = "precopy-reserve"
	requirePreCopy(t, s, q, "reserved")
	q.Action = "precopy-status"
	requirePreCopy(t, s, q, "reservation-confirmed")
	q.PreCopy.Binding = receiptKey("other")
	if _, err := s.applyHA(t.Context(), q); err == nil {
		t.Fatal("confirmed different job")
	}
}
