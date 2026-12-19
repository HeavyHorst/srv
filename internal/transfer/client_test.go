package transfer

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"testing/synctest"
	"time"
)

func TestTransferStandaloneRequiresRunner(t *testing.T) {
	t.Setenv("SRV_TRANSFER_STANDALONE", "")
	dir := t.TempDir()
	t.Setenv("SRV_VM_RUNNER_SOCKET", dir+"/missing")
	if _, err := StandaloneContext(t.Context()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing runner: %v", err)
	}
	if os.Geteuid() != 0 {
		if err := os.Chmod(dir, 0); err != nil {
			t.Fatal(err)
		}
		defer os.Chmod(dir, 0700)
		if _, err := StandaloneContext(t.Context()); !errors.Is(err, os.ErrPermission) {
			t.Fatalf("inaccessible runner: %v", err)
		}
	}
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	if _, err := RunnerBudget(t.Context(), server.Client(), server.URL, nil); err == nil {
		t.Fatal("accepted runner without transfer support")
	}
	t.Setenv("SRV_TRANSFER_STANDALONE", "1")
	if _, err := StandaloneContext(t.Context()); err == nil {
		t.Fatal("ignored explicit socket")
	}
	t.Setenv("SRV_VM_RUNNER_SOCKET", "")
	t.Setenv("SRV_TRANSFER_NETWORK_SEND", "1B/s")
	ctx, err := StandaloneContext(t.Context())
	if err != nil || Writer(ctx, io.Discard, Send, "") == io.Discard {
		t.Fatalf("standalone send limit: %v", err)
	}
}

func TestTransferLateResponse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := Budget{Rates: map[string][4]int64{"": {Send: 1 << 30}}}
		b.Acquire = func(_ context.Context, _ Request) (time.Time, error) {
			issued := time.Now()
			time.Sleep(100 * time.Millisecond)
			return issued, nil
		}
		w := Writer(b.Context(t.Context(), "late"), io.Discard, Send, "")
		if n, err := w.Write([]byte{1}); n != 0 || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("late grant: %d %v", n, err)
		}
	})
}
