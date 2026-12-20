package front

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
	"srv/internal/identity"
	"srv/internal/model"
)

// Only the source host owns the timer. The source journal remains
// authoritative for the generation, target pin and whether sync is allowed.
type syncSchedules struct {
	hostname string
	admit    func(string) (func(), error)
	lookup   func(context.Context, string) (model.PreCopy, error)
	db       *sql.DB
}

type syncTask struct {
	ID, Source, Pin, Name, Login string
	Next                         int64
	Failures                     int
}

func openSchedules(dir string) (*syncSchedules, error) {
	db, err := sql.Open("sqlite", filepath.Join(dir, "precopy.db"))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err = db.Exec(`CREATE TABLE IF NOT EXISTS schedules (
		id TEXT PRIMARY KEY, source TEXT NOT NULL, pin TEXT NOT NULL, name TEXT NOT NULL,
		login TEXT NOT NULL, next INTEGER NOT NULL, failures INTEGER NOT NULL DEFAULT 0)`); err != nil {
		db.Close()
		return nil, err
	}
	return &syncSchedules{db: db}, nil
}

// Serialize a whole round with commit/abort, without holding a backend
// lifecycle lock between commands. Never queue a stale timer behind a sync.
func (r *Router) lockMigration(ctx context.Context, key string, bind *preCopySession) (func(), error) {
	done := make(chan struct{})
	for {
		previous, loaded := r.activeMigrations.LoadOrStore(key, done)
		if !loaded {
			return func() { r.activeMigrations.Delete(key); close(done) }, nil
		}
		// Pin the job once, even if several commands overtake this waiter.
		// After acquisition advance checks the ID and refreshes the generation.
		if bind != nil && bind.job.ID == "" {
			if err := bind.advance(ctx, "pre-status"); err != nil {
				return nil, err
			}
			// A slow status RPC may already have observed a replacement job.
			if current, _ := r.activeMigrations.Load(key); current != previous {
				return nil, errors.New("migration changed during status lookup; check status and retry")
			}
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-previous.(chan struct{}):
		}
	}
}

func (s *syncSchedules) binding(session *preCopySession) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join([]string{s.hostname, session.source.Name, session.source.HostKey, session.actor.UserLogin}, "\x00"))))
}

// A manual sync can repair a crash between pre-create and local registration.
func (s *syncSchedules) schedule(session *preCopySession) error {
	j := session.job
	if j.Scheduler != s.binding(session) {
		return errors.New("resume periodic sync on the source host with the original login")
	}
	_, err := s.db.Exec(`INSERT INTO schedules(id,source,pin,name,login,next) VALUES(?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET next=excluded.next, failures=0`, j.ID, session.source.Name, session.source.HostKey, session.name, session.actor.UserLogin, time.Now().Add(j.Interval).UnixNano())
	return err
}

func (s *syncSchedules) remove(id string) error {
	_, err := s.db.Exec(`DELETE FROM schedules WHERE id=?`, id)
	return err
}

const (
	maxSyncFailures = 5
	// Ordinary retries stop at the limit. Reserve the next value for a
	// permanently stale generation in the existing timer database.
	invalidStart       = maxSyncFailures + 1
	invalidStartAdvice = "VM stopped or start changed; run migrate abort and prepare again with --prepare"
)

// Only inspect a local incarnation after pre-status has authorized the
// coordinator and the journal binding has matched the source and login.
func (r *Router) checkScheduledStart(ctx context.Context, session *preCopySession) error {
	if r.LocalInstance == nil {
		return errors.New("scheduled sync requires local instance lookup")
	}
	inst, err := r.LocalInstance(ctx, session.actor, session.name)
	if err != nil {
		return err
	}
	j := session.job
	if inst.ID == j.InstanceID && inst.StartRequestID == j.StartID && inst.State != model.StateStopped {
		return nil
	}
	_, err = r.schedules.db.Exec(`UPDATE schedules SET failures=? WHERE id=?`, invalidStart, j.ID)
	return errors.Join(errors.New(invalidStartAdvice), err)
}

func (s *syncSchedules) status(id string) string {
	var next int64
	var failures int
	if s == nil || s.db.QueryRow(`SELECT next,failures FROM schedules WHERE id=?`, id).Scan(&next, &failures) != nil {
		return "next=unknown"
	}
	if failures == invalidStart {
		return "paused: " + invalidStartAdvice
	}
	if failures >= maxSyncFailures {
		return "paused after repeated failures; run migrate sync to resume"
	}
	return fmt.Sprintf("next=%s failures=%d", time.Unix(0, next).UTC().Format(time.RFC3339Nano), failures)
}

func (r *Router) runDue(ctx context.Context) error {
	s := r.schedules
	rows, err := s.db.QueryContext(ctx, `SELECT id,source,pin,name,login,next,failures FROM schedules WHERE next<=? AND failures<? ORDER BY next`, time.Now().UnixNano(), maxSyncFailures)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var t syncTask
		if err := rows.Scan(&t.ID, &t.Source, &t.Pin, &t.Name, &t.Login, &t.Next, &t.Failures); err != nil {
			return err
		}
		key := t.Source + "/" + t.Name
		done := make(chan struct{})
		if _, busy := r.activeMigrations.LoadOrStore(key, done); busy {
			continue
		}
		defer func() { r.activeMigrations.Delete(key); close(done) }()
		// Release the single SQLite connection before running the transfer.
		if err := rows.Close(); err != nil {
			return err
		}
		return r.runScheduled(ctx, t)
	}
	return rows.Err()
}

func (r *Router) runScheduled(ctx context.Context, t syncTask) error {
	s := r.schedules
	// The job can disappear between the app.db transaction and the timer
	// delete. Never resolve a stale timer against a replacement by name.
	job, err := s.lookup(ctx, t.ID)
	if err != nil {
		return s.backoff(ctx, t, err)
	}
	if job.ID == "" || !job.Phase().Active() || job.Interval == 0 {
		return s.remove(t.ID)
	}
	source, err := r.host(t.Source)
	if err == nil && source.HostKey != t.Pin {
		err = errors.New("source host key changed")
	}
	if err == nil {
		var release func()
		release, err = s.admit(t.Login)
		if err == nil {
			defer release()
		}
	}
	if err == nil {
		actor := model.Actor{UserLogin: t.Login, NodeName: r.LocalHost}
		err = r.migrate(ctx, actor, []string{"migrate", "sync", t.Source + "/" + t.Name}, "", io.Discard, io.Discard, &t)
	}
	return s.backoff(ctx, t, err)
}

func (s *syncSchedules) backoff(ctx context.Context, t syncTask, err error) error {
	if err == nil || ctx.Err() != nil {
		return err
	}
	next := time.Now().Add((30 * time.Second) << t.Failures)
	_, saveErr := s.db.Exec(`UPDATE schedules SET next=?, failures=failures+1 WHERE id=? AND next=? AND failures=?`, next.UnixNano(), t.ID, t.Next, t.Failures)
	return errors.Join(fmt.Errorf("scheduled sync %s/%s: %w", t.Source, t.Name, err), saveErr)
}

func (c Config) allowed(login string) bool {
	if identity.IsService(login) && !c.ProviderNodes.AllowsForwarded(login) {
		return false
	}
	for _, u := range c.AllowedUsers {
		if strings.EqualFold(u, login) {
			return true
		}
	}
	return false
}

// StartSchedules must run before accepting commands. One background stream
// per source bounds load; interactive migrations of other VMs remain free.
func (r *Router) StartSchedules(ctx context.Context, dir string, admit func(string) (func(), error), lookup func(context.Context, string) (model.PreCopy, error)) (func(), error) {
	s, err := openSchedules(dir)
	if err != nil {
		return nil, err
	}
	s.hostname, s.admit, s.lookup = r.LocalHost, admit, lookup
	r.schedules = s
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := r.runDue(ctx); err != nil && ctx.Err() == nil {
					log.Print(err)
				}
			}
		}
	}()
	return func() { cancel(); <-done; s.db.Close() }, nil
}
