// Package transfer meters administrative payloads, never guest traffic.
package transfer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"time"

	"github.com/google/uuid"
	"golang.org/x/time/rate"
)

type Direction uint8

const (
	Read Direction = iota
	Write
	Send
	Receive
)

type Priority uint8

const (
	Cutover Priority = iota
	Restore
	Manual
	Sync
	Backup
)

type Request struct {
	Job       string
	Priority  Priority
	Direction Direction
	Pool      string
	Bytes     int
}

type Grant func(context.Context, Request) error

// Rates includes the tighter of the host and pool limits. Zero bypasses
// metering, -1 means only the concurrency limit applies.
type Budget struct {
	Acquire func(context.Context, Request) (time.Time, error) `json:"-"`
	Rates   map[string][4]int64
}

func (b Budget) Context(ctx context.Context, id string) context.Context {
	if b.Acquire == nil {
		return ctx
	}
	j := current(ctx)
	if id != "" {
		j.id = id
	} else if j.id == "" {
		j.id = uuid.NewString()
	}
	j.Budget = b
	return context.WithValue(ctx, key{}, j)
}

type job struct {
	id       string
	priority Priority
	Budget
	cap *rate.Limiter
}

type key struct{}

func current(ctx context.Context) job {
	j, ok := ctx.Value(key{}).(job)
	if !ok {
		j.priority = Manual
	}
	return j
}

func WithGrant(ctx context.Context, grant Grant, id string) context.Context {
	return Budget{Acquire: func(ctx context.Context, r Request) (time.Time, error) {
		if grant == nil {
			return time.Now(), nil
		}
		err := grant(ctx, r)
		return time.Now(), err
	}}.Context(ctx, id)
}

func Identity(ctx context.Context) (string, Priority) {
	j := current(ctx)
	return j.id, j.priority
}

func WithPriority(ctx context.Context, p Priority) context.Context {
	j := current(ctx)
	j.priority = p
	return context.WithValue(ctx, key{}, j)
}

func WithBandwidth(ctx context.Context, bytesPerSecond int64) context.Context {
	if bytesPerSecond <= 0 {
		return ctx
	}
	j := current(ctx)
	j.cap = localLimiter(bytesPerSecond)
	return context.WithValue(ctx, key{}, j)
}

const Chunk = 128 << 10
const window = 100 * time.Millisecond
const maxQuota = 4 << 20

// Start with at most one chunk. At high rates retain up to 5 ms of
// earned credit so timer granularity doesn't impose a second throughput cap.
func localLimiter(n int64) *rate.Limiter {
	initial := min(Chunk, burst(n))
	b := rate.NewLimiter(rate.Limit(n), initial)
	b.SetBurst(max(initial, min(maxQuota, int(n/200))))
	return b
}

type meter struct {
	ctx               context.Context
	acquire           func(context.Context, Request) (time.Time, error)
	req               Request
	cap, pace         *rate.Limiter
	size              int
	quota, next, left int
	until             time.Time
}

// Rate returns the configured host/group ceiling, not measured throughput.
func Rate(ctx context.Context, d Direction, pool string) int64 {
	return current(ctx).rate(d, pool)
}

func (b Budget) rate(d Direction, pool string) int64 {
	rates, ok := b.Rates[pool]
	if !ok {
		rates = b.Rates[""]
	}
	return rates[d]
}

func newMeter(ctx context.Context, d Direction, pool string) *meter {
	j := current(ctx)
	if d == Read || d == Write {
		j.cap = nil
	}
	n := j.rate(d, pool)
	if j.Rates != nil && n == 0 {
		j.Acquire = nil
	}
	if j.Acquire == nil && j.cap == nil {
		return nil
	}
	m := &meter{ctx: ctx, acquire: j.Acquire, req: Request{j.id, j.priority, d, pool, 0}, cap: j.cap, size: Chunk}
	if n < 0 {
		m.quota = maxQuota
	}
	if n > 0 {
		m.size = min(m.size, burst(n))
		m.quota = min(maxQuota, int(n/40))
		// A quota shorter than the local burst already paces the stream.
		if m.quota > max(Chunk, int(n/200)) && (j.cap == nil || j.cap.Limit() > rate.Limit(n)) {
			m.pace = localLimiter(n)
		}
	}
	if j.cap != nil {
		m.size = min(m.size, j.cap.Burst())
		m.quota = min(m.quota, int(j.cap.Limit()/40))
	}
	return m
}

func (m *meter) wait(n int) error {
	if n == 0 {
		return nil
	}
	if m.cap != nil {
		if err := m.cap.WaitN(m.ctx, n); err != nil {
			return err
		}
	}
	if m.acquire == nil {
		return nil
	}
	if m.pace != nil {
		if err := m.pace.WaitN(m.ctx, n); err != nil {
			return err
		}
	}
	if err := m.ctx.Err(); err != nil {
		return err
	}
	if time.Now().Before(m.until) {
		if m.left >= n {
			m.left -= n
			return nil
		}
	} else {
		m.next = 0
	}
	// Start at actual demand. Only busy streams grow their next request,
	// up to 25 ms of traffic. Never carry credit into a later window.
	r := m.req
	r.Bytes = max(1, m.next/n) * n
	issued, err := m.acquire(m.ctx, r)
	if err != nil {
		return err
	}
	m.until = issued.Add(window)
	if !time.Now().Before(m.until) {
		return context.DeadlineExceeded
	}
	m.next = min(m.quota, 2*r.Bytes)
	if n >= m.quota {
		m.next = 0
	}
	m.left = r.Bytes - n
	return m.ctx.Err()
}

type reader struct {
	*meter
	src io.Reader
}
type writer struct {
	*meter
	dst io.Writer
}

// VerifyReadback charges the destination pool for reading the synced image.
func VerifyReadback(ctx context.Context, dst io.ReaderAt, size int64, pool string, digest []byte) error {
	got := sha256.New()
	src := Reader(ctx, io.NewSectionReader(dst, 0, size), Read, pool)
	if _, err := io.CopyN(got, src, size); err != nil {
		return err
	}
	if !bytes.Equal(got.Sum(nil), digest) {
		return errors.New("volume target verification failed")
	}
	return nil
}

func Reader(ctx context.Context, src io.Reader, d Direction, pool string) io.Reader {
	m := newMeter(ctx, d, pool)
	if m == nil {
		return src
	}
	return reader{m, src}
}

func Writer(ctx context.Context, dst io.Writer, d Direction, pool string) io.Writer {
	m := newMeter(ctx, d, pool)
	if m == nil {
		return dst
	}
	return writer{m, dst}
}

func (r reader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := r.src.Read(p[:min(len(p), r.size)])
	if e := r.wait(n); e != nil {
		return 0, e
	}
	return n, err
}

func (w writer) Write(p []byte) (int, error) {
	total := 0
	for len(p) > 0 {
		size := min(len(p), w.size)
		if err := w.wait(size); err != nil {
			return total, err
		}
		n, err := w.dst.Write(p[:size])
		total += n
		if err != nil {
			return total, err
		}
		if n != size {
			return total, io.ErrShortWrite
		}
		p = p[n:]
	}
	return total, nil
}
