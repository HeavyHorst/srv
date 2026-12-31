package transfer

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

// A single runner owns both host and group buckets. Reserve neither until
// both have credit: slow pools must leave spare host capacity for others.
type Scheduler struct {
	Budget      Budget
	host        [4]*rate.Limiter
	pools       map[string][2]*rate.Limiter
	concurrency int
	mu          sync.Mutex
	active      map[string]lease
	queue       []*pending
	timer       *time.Timer
}

type lease struct {
	priority Priority
	until    time.Time
}

type readProbeKey struct{}

// ProbeReadCharges counts actual host bucket debits for one serial HA stream.
// Read the counter only after successful grants have returned.
func ProbeReadCharges(ctx context.Context, charged *int64) context.Context {
	return context.WithValue(ctx, readProbeKey{}, charged)
}

type pending struct {
	Request
	since  time.Time
	group  *rate.Limiter
	ctx    context.Context
	ready  chan struct{}
	issued time.Time
}

func burst(n int64) int {
	return int(min(maxQuota, max(n/40, min(Chunk, max(1, n/10)))))
}

func bucket(n int64) *rate.Limiter {
	if n == 0 {
		return nil
	}
	return rate.NewLimiter(rate.Limit(n), burst(n))
}

func New(l Limits, groups map[string]Group, poolGroups map[string]string) (*Scheduler, error) {
	s := &Scheduler{pools: make(map[string][2]*rate.Limiter), concurrency: l.Concurrency, active: make(map[string]lease)}
	enabled := l != (Limits{})
	for i, n := range l.Rates {
		s.host[i] = bucket(n)
	}
	byName := map[string][2]*rate.Limiter{"default": {}}
	for name, g := range groups {
		var pair [2]*rate.Limiter
		for i, v := range []string{g.Read, g.Write} {
			n, err := ParseRate(v)
			if err != nil {
				return nil, fmt.Errorf("io_groups.%s: %w", name, err)
			}
			pair[i] = bucket(n)
			enabled = enabled || n > 0
		}
		byName[name] = pair
	}
	s.pools[""] = byName["default"]
	for pool, group := range poolGroups {
		pair, ok := byName[group]
		if !ok {
			return nil, fmt.Errorf("pool %q: unknown io_group %q", pool, group)
		}
		s.pools[pool] = pair
	}
	if !enabled {
		return nil, nil
	}
	s.Budget = Budget{Acquire: s.Acquire, Rates: make(map[string][4]int64)}
	for name, pair := range s.pools {
		rates := l.Rates
		for d, n := range rates {
			if d < len(pair) && pair[d] != nil && (n == 0 || pair[d].Limit() < rate.Limit(n)) {
				rates[d] = int64(pair[d].Limit())
			}
			if rates[d] == 0 && l.Concurrency > 0 {
				rates[d] = -1
			}
		}
		s.Budget.Rates[name] = rates
	}
	return s, nil
}

func (s *Scheduler) Acquire(ctx context.Context, r Request) (time.Time, error) {
	if r.Direction > Receive || r.Priority > Backup || r.Bytes <= 0 || r.Bytes > maxQuota || r.Job == "" {
		return time.Time{}, errors.New("invalid transfer grant")
	}
	var group *rate.Limiter
	if r.Direction <= Write {
		pair, ok := s.pools[r.Pool]
		if !ok {
			pair = s.pools[""]
		}
		group = pair[r.Direction]
	}
	host := s.host[r.Direction]
	if host != nil && r.Bytes > host.Burst() || group != nil && r.Bytes > group.Burst() {
		return time.Time{}, errors.New("transfer quota exceeds burst")
	}
	p := &pending{Request: r, since: time.Now(), group: group, ctx: ctx, ready: make(chan struct{})}
	s.mu.Lock()
	s.queue = append(s.queue, p)
	s.dispatch()
	s.mu.Unlock()
	select {
	case <-p.ready:
		return p.issued, ctx.Err()
	case <-ctx.Done():
		s.mu.Lock()
		s.dispatch()
		s.mu.Unlock()
		return time.Time{}, ctx.Err()
	}
}

// Priority ages by one class per second. Equal ranks retain arrival order.
func (p *pending) rank(now time.Time) int {
	return max(0, int(p.Priority)-int(now.Sub(p.since)/time.Second))
}

func delay(b *rate.Limiter, n int, now time.Time) time.Duration {
	if b == nil {
		return 0
	}
	missing := float64(n) - b.TokensAt(now)
	if missing <= 0 {
		return 0
	}
	return time.Duration(math.Ceil(missing * 1e9 / float64(b.Limit())))
}

// Slots represent jobs making progress, not open pipes. A stalled peer
// releases its slot automatically. A cutover can take it immediately.
func (s *Scheduler) slot(p *pending, now time.Time) (string, time.Duration) {
	if s.concurrency == 0 {
		return "", 0
	}
	var victim string
	var preempt string
	var oldest time.Time
	for id, l := range s.active {
		if !now.Before(l.until) {
			delete(s.active, id)
			continue
		}
		if p.rank(now) < int(l.priority) && (preempt == "" || l.priority > s.active[preempt].priority) {
			preempt = id
		}
		if oldest.IsZero() || l.until.Before(oldest) {
			oldest, victim = l.until, id
		}
	}
	if _, ok := s.active[p.Job]; ok || len(s.active) < s.concurrency {
		return "", 0
	}
	if preempt != "" {
		return preempt, 0
	}
	if now.Sub(p.since) >= time.Second*5 {
		return victim, 0
	}
	return "", oldest.Sub(now)
}

// One timer per runner. Wake only requests whose credit was debited.
// A smaller request must not drain a bucket ahead of an older large one.
func (s *Scheduler) dispatch() {
	now := time.Now()
	slices.SortStableFunc(s.queue, func(a, b *pending) int {
		if d := a.rank(now) - b.rank(now); d != 0 {
			return d
		}
		return a.since.Compare(b.since)
	})
	blocked := make(map[*rate.Limiter]bool)
	next := time.Second
	s.queue = slices.DeleteFunc(s.queue, func(p *pending) bool {
		if p.ctx.Err() != nil {
			return true
		}
		victim, slotDelay := s.slot(p, now)
		if slotDelay > 0 {
			next = min(next, slotDelay)
			return false
		}
		host := s.host[p.Direction]
		if blocked[p.group] || blocked[host] {
			return false
		}
		if d := delay(p.group, p.Bytes, now); d > 0 {
			blocked[p.group] = true
			next = min(next, d)
			return false
		}
		if d := delay(host, p.Bytes, now); d > 0 {
			blocked[host] = true
			next = min(next, d)
			return false
		}
		if host != nil {
			debited := host.AllowN(now, p.Bytes)
			if QEMUHAProbe && debited && p.Direction == Read {
				if charged, ok := p.ctx.Value(readProbeKey{}).(*int64); ok {
					*charged += int64(p.Bytes)
				}
			}
		}
		if p.group != nil {
			p.group.AllowN(now, p.Bytes)
		}
		if s.concurrency > 0 {
			delete(s.active, victim)
			s.active[p.Job] = lease{p.Priority, now.Add(window)}
		}
		p.issued = now
		close(p.ready)
		return true
	})
	if len(s.queue) == 0 {
		if s.timer != nil {
			s.timer.Stop()
		}
		return
	}
	if s.timer == nil {
		s.timer = time.AfterFunc(next, func() { s.mu.Lock(); s.dispatch(); s.mu.Unlock() })
	} else {
		s.timer.Reset(next)
	}
}
