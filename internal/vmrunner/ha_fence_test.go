package vmrunner

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func testHAFence() haStartFence {
	return haStartFence{Name: "demo", InstanceID: uuid.NewString(), ResourceID: uuid.NewString(), RequestID: uuid.NewString()}
}

func TestHAStartFenceRestartAndStaleDatabase(t *testing.T) {
	s, _, _ := newRunnerShutdownTestServer(t)
	f := testHAFence()
	if err := s.installHAStartFence(t.Context(), f); err != nil {
		t.Fatal(err)
	}
	s = NewServer(s.log, s.config)
	if err := s.verifyHASource(t.Context(), haSourceRequest{Name: f.Name, Blocks: map[string]BlockVolume{}}); err == nil || !strings.Contains(err.Error(), "HA start fence") {
		t.Fatal("stale database could plan a second binding", err)
	}
	s.start = func(context.Context, StartRequest) (StartResponse, error) {
		t.Error("fenced start reached launch")
		return StartResponse{}, errors.New("unexpected launch")
	}
	c := receiptHTTPClient(t, s.Handler())
	if _, err := c.BlockVolume(t.Context(), BlockRequest{Name: f.Name, ID: "data", Action: "release"}); err == nil || !strings.Contains(err.Error(), "HA binding") {
		t.Fatalf("stale database could operate on original disks: %v", err)
	}
	blocked := func(q StartRequest) {
		t.Helper()
		if _, err := c.StartInstanceVM(t.Context(), q); err == nil || !strings.Contains(err.Error(), "HA start fence") {
			t.Fatalf("expected HA start fence, got %v", err)
		}
	}
	q := receiptRequest(t)
	q.InstanceID = f.InstanceID
	blocked(q)
	// A restored DB sends a new attempt for an earlier incarnation, or a
	// legacy start without any identity other than the name.
	q.InstanceID, q.RequestID = uuid.NewString(), uuid.NewString()
	q.ShutdownTimeoutSeconds = 10
	blocked(q)
	q.InstanceID, q.RequestID, q.HostBootID = "", "", ""
	q.ShutdownTimeoutSeconds = 0
	blocked(q)
	if err := s.installHAStartFence(t.Context(), f); err != nil {
		t.Fatalf("retry after restart: %v", err)
	}
	if err := os.WriteFile(s.haFencePath(f.Name), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	blocked(q)
	if err := s.installHAStartFence(t.Context(), f); err == nil {
		t.Fatal("replaced corrupt fence")
	}
}

func TestHAStartFenceCollisionAfterUncertainWrite(t *testing.T) {
	s, _, _ := newRunnerShutdownTestServer(t)
	f := testHAFence()
	syncDir := syncColdStateDir
	t.Cleanup(func() { syncColdStateDir = syncDir })
	failure := errors.New("directory sync failed")
	syncColdStateDir = func(string) error { return failure }
	if err := s.installHAStartFence(t.Context(), f); !errors.Is(err, failure) {
		t.Fatalf("expected sync failure, got %v", err)
	}
	syncColdStateDir = syncDir
	instance, resource, request := f, f, f
	instance.InstanceID = uuid.NewString()
	resource.ResourceID = uuid.NewString()
	request.RequestID = uuid.NewString()
	for _, other := range []haStartFence{instance, resource, request} {
		if err := s.installHAStartFence(t.Context(), other); err == nil {
			t.Fatal("conflicting binding accepted")
		}
	}
	if err := s.installHAStartFence(t.Context(), f); err != nil {
		t.Fatalf("original binding lost: %v", err)
	}
}

func TestHAStartFenceRequiresLockedIdleName(t *testing.T) {
	s, _, _ := newRunnerShutdownTestServer(t)
	f := testHAFence()
	unlock, err := s.lockName(f.Name)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	err = s.installHAStartFence(ctx, f)
	unlock()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected to wait for start lock, got %v", err)
	}
	receiptRuntime(t, s.config, f.Name)
	if err := s.installHAStartFence(t.Context(), f); err == nil {
		t.Fatal("installed fence on live runtime")
	}
	if _, err := os.Lstat(s.haFencePath(f.Name)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected absent fence, got %v", err)
	}
}
