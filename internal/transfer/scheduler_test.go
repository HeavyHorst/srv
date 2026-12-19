package transfer

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"
	"testing/synctest"
	"time"
)

func TestTransferQuotaLifetime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, err := New(Limits{Rates: [4]int64{Send: 100 << 20}}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		var calls int
		b := s.Budget
		b.Acquire = func(ctx context.Context, r Request) (time.Time, error) {
			calls++
			if calls > 2 {
				return time.Time{}, io.ErrClosedPipe
			}
			return s.Acquire(ctx, r)
		}
		ctx := b.Context(t.Context(), "job")
		if Writer(ctx, io.Discard, Receive, "") != io.Discard {
			t.Fatal("wrapped unlimited direction")
		}
		w := Writer(ctx, io.Discard, Send, "")
		for range 2 {
			if _, err := w.Write(make([]byte, 32768)); err != nil {
				t.Fatal(err)
			}
		}
		time.Sleep(99 * time.Millisecond)
		if _, err := w.Write([]byte{1}); err != nil || calls != 2 {
			t.Fatalf("unused quota: calls=%d err=%v", calls, err)
		}
		time.Sleep(time.Millisecond)
		if n, err := w.Write([]byte{1}); n != 0 || !errors.Is(err, io.ErrClosedPipe) {
			t.Fatalf("spent expired quota: %d %v", n, err)
		}
	})
}

func TestTransferJobBurst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := WithBandwidth(t.Context(), 1<<30)
		w := Writer(ctx, io.Discard, Send, "")
		start := time.Now()
		// At 1 GiB/s, the 64 KiB beyond the initial credit take 61 µs.
		if _, err := w.Write(make([]byte, 192<<10)); err != nil || time.Since(start).Microseconds() != 61 {
			t.Fatalf("initial credit: %v after %s", err, time.Since(start))
		}
		time.Sleep(time.Second)
		start = time.Now()
		if _, err := w.Write(make([]byte, 4<<20)); err != nil || time.Since(start) != 0 {
			t.Fatalf("lost earned credit: %v after %s", err, time.Since(start))
		}
		if _, err := w.Write(make([]byte, 64<<10)); err != nil || time.Since(start).Microseconds() != 61 {
			t.Fatalf("job exceeded burst: %v after %s", err, time.Since(start))
		}
	})
}

func TestTransferQuotaThroughput(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, err := New(Limits{Rates: [4]int64{Send: 128 << 20}}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		var calls int
		b := s.Budget
		b.Acquire = func(ctx context.Context, r Request) (time.Time, error) {
			calls++
			return s.Acquire(ctx, r)
		}
		w := Writer(b.Context(t.Context(), "job"), io.Discard, Send, "")
		buf := make([]byte, 32<<10)
		start := time.Now()
		for range 4096 {
			if _, err := w.Write(buf); err != nil {
				t.Fatal(err)
			}
		}
		if d := time.Since(start); d < 975*time.Millisecond || d > 1050*time.Millisecond || calls > 55 {
			t.Fatalf("128 MiB: %v, %d grants", d, calls)
		}
	})
}

func TestTransferPoolSharing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, err := New(Limits{Rates: [4]int64{Read: 2000, Write: 500}}, map[string]Group{"default": {Read: "400B/s"}, "ssd": {Read: "1000B/s"}}, map[string]string{"fast": "ssd", "thin": "ssd"})
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		consume := func(pool string, d Direction, n int, want time.Duration) {
			t.Helper()
			ctx := s.Budget.Context(t.Context(), pool+"-job")
			if _, err := Writer(ctx, io.Discard, d, pool).Write(make([]byte, n)); err != nil {
				t.Fatal(err)
			}
			if elapsed := time.Since(start); elapsed != want {
				t.Fatalf("%q direction %d after %v, want %v", pool, d, elapsed, want)
			}
		}
		consume("fast", Read, 100, 0)
		consume("", Read, 40, 0)
		consume("thin", Write, 50, 0)
		consume("thin", Read, 100, 100*time.Millisecond)
		consume("other", Read, 40, 100*time.Millisecond)
		consume("fast", Read, 100, 200*time.Millisecond)
		consume("", Write, 51, 202*time.Millisecond)
	})
}

func TestTransferConcurrentGroups(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, err := New(Limits{Rates: [4]int64{Read: 2000}}, map[string]Group{"ssd": {Read: "1000B/s"}, "default": {Read: "1000B/s"}}, map[string]string{"fast": "ssd", "thin": "ssd"})
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		done := make(chan time.Duration, 3)
		for pool, n := range map[string]int{"fast": 400, "thin": 600, "": 1000} {
			go func() {
				ctx := s.Budget.Context(t.Context(), pool+"-job")
				if _, err := Writer(ctx, io.Discard, Read, pool).Write(make([]byte, n)); err != nil {
					t.Error(err)
				}
				done <- time.Since(start)
			}()
		}
		// Both groups have 100 bytes of initial credit. A private bucket
		// per pool would let the second SSD job finish early.
		var full int
		for range 3 {
			if elapsed := <-done; elapsed == 900*time.Millisecond {
				full++
			} else if elapsed > 900*time.Millisecond {
				t.Errorf("unexpected serialization: %v", elapsed)
			}
		}
		if full != 2 {
			t.Errorf("%d groups reached the shared ceiling", full)
		}
	})
}

func TestTransferHostCeilingAcrossGroups(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, err := New(Limits{Rates: [4]int64{Read: 1000}}, map[string]Group{"a": {Read: "2KiB/s"}}, map[string]string{"thin": "a"})
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		for _, pool := range []string{"thin", ""} {
			if _, err := io.Copy(io.Discard, Reader(s.Budget.Context(t.Context(), ""), bytes.NewReader(make([]byte, 500)), Read, pool)); err != nil {
				t.Fatal(err)
			}
		}
		if elapsed := time.Since(start); elapsed != 900*time.Millisecond {
			t.Fatalf("host read budget elapsed %s", elapsed)
		}
	})
}

func TestTransferPreemptsRunningJobs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, err := New(Limits{Rates: [4]int64{Send: 1000}, Concurrency: 2}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		order := make(chan string, 4)
		run := func(name string, p Priority, n int) {
			ctx := WithPriority(s.Budget.Context(t.Context(), name), p)
			if _, err := Writer(ctx, io.Discard, Send, "").Write(make([]byte, n)); err != nil {
				t.Error(err)
			}
			order <- name
		}
		go run("backup", Backup, 300)
		synctest.Wait()
		go run("timer", Sync, 100)
		synctest.Wait()
		go run("restore", Restore, 100)
		synctest.Wait()
		go run("cutover", Cutover, 100)
		for _, want := range []string{"cutover", "restore", "timer", "backup"} {
			if got := <-order; got != want {
				t.Fatalf("got %s, want %s", got, want)
			}
		}
		if elapsed := time.Since(start); elapsed != 500*time.Millisecond {
			t.Fatalf("shared budget elapsed %s", elapsed)
		}
	})
}

func TestTransferSlotAndAge(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, err := New(Limits{Concurrency: 1}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		grant := func(id string, p Priority) {
			if _, err := s.Acquire(t.Context(), Request{Job: id, Priority: p, Bytes: 1}); err != nil {
				t.Error(err)
			}
		}
		start := time.Now()
		grant("backup", Backup)
		grant("cutover", Cutover)
		if time.Since(start) != 0 {
			t.Fatal("cutover blocked on a lower priority job")
		}
		finished := make(chan time.Duration, 1)
		go func() { grant("backup", Backup); finished <- time.Since(start) }()
		for range 105 {
			time.Sleep(50 * time.Millisecond)
			grant("cutover", Cutover)
		}
		if elapsed := <-finished; elapsed < 5*time.Second || elapsed > 5100*time.Millisecond {
			t.Fatalf("backup acquired a busy slot after %s", elapsed)
		}
	})
}

func TestTransferCancelDoesNotReserveCredit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, err := New(Limits{Rates: [4]int64{Write: 10}}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(s.Budget.Context(t.Context(), ""))
		defer cancel()
		time.AfterFunc(time.Millisecond, cancel)
		start := time.Now()
		var dst bytes.Buffer
		n, err := Writer(ctx, &dst, Write, "").Write([]byte("abc"))
		if n != 1 || dst.String() != "a" || !errors.Is(err, context.Canceled) {
			t.Fatalf("partial write: %d %q %v", n, dst.String(), err)
		}
		if _, err := s.Acquire(t.Context(), Request{Job: "next", Direction: Write, Bytes: 1}); err != nil {
			t.Fatal(err)
		}
		if time.Since(start) != 100*time.Millisecond {
			t.Fatal("cancelled write consumed tokens")
		}
	})
}
