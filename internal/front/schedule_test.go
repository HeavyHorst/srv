package front

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"srv/internal/model"
	"srv/internal/vmrunner"
)

func TestSyncSchedulePausesWithoutAuthorization(t *testing.T) {
	s, err := openSchedules(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.db.Close()
	s.admit = func(string) error { return errors.New("no longer authorized") }
	h := Host{Name: "a", HostKey: "original"}
	r := Router{Hosts: []Host{h}, schedules: s}
	j := model.PreCopy{ID: "job", Interval: time.Minute}
	s.lookup = func(context.Context, string) (model.PreCopy, error) { return j, nil }
	session := &preCopySession{source: h, name: "demo", actor: model.Actor{UserLogin: "alice"}, job: j}
	session.job.Scheduler = s.binding(session)
	if err := s.schedule(session); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		if _, err := s.db.Exec(`UPDATE schedules SET next=0`); err != nil {
			t.Fatal(err)
		}
		want := "no longer authorized"
		if i == 0 {
			r.Hosts[0].HostKey = "replacement"
			want = "host key changed"
		}
		before := time.Now()
		if err := r.runDue(context.Background()); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatal(err)
		}
		r.Hosts[0] = h
		var next int64
		if err := s.db.QueryRow(`SELECT next FROM schedules`).Scan(&next); err != nil || next < before.Add(30*time.Second<<i).UnixNano() {
			t.Fatal(next, err)
		}
	}
	if !strings.Contains(s.status(j.ID), "paused") {
		t.Fatal(s.status(j.ID))
	}
	if err := s.schedule(session); err != nil || !strings.Contains(s.status(j.ID), "failures=0") {
		t.Fatal(err, s.status(j.ID))
	}
	if err := s.remove(j.ID); err != nil || !strings.Contains(s.status(j.ID), "unknown") {
		t.Fatal(err, s.status(j.ID))
	}
	s.hostname = "other"
	if err := s.schedule(session); err == nil {
		t.Fatal("other frontend claimed timer")
	}
	s.hostname = ""
	if err := s.schedule(session); err != nil || !strings.Contains(s.status(j.ID), "failures=0") {
		t.Fatal("missing timer not restored", err)
	}
	if _, err := s.db.Exec(`UPDATE schedules SET next=0; INSERT INTO schedules VALUES('busy','a','original','busy','alice',-1,0)`); err != nil {
		t.Fatal(err)
	}
	unlock, err := r.lockMigration(t.Context(), "a/busy", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if err := r.runDue(t.Context()); err == nil || !strings.Contains(err.Error(), "a/demo") {
		t.Fatal("busy timer delayed another VM", err)
	}
}

func TestSyncJournalFailureDoesNotStarveNextJob(t *testing.T) {
	s, err := openSchedules(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.db.Close()
	if _, err := s.db.Exec(`INSERT INTO schedules VALUES('bad','a','key','demo','alice',0,0),('later','a','key','other','alice',1,0)`); err != nil {
		t.Fatal(err)
	}
	failure := errors.New("journal unavailable")
	s.lookup = func(_ context.Context, id string) (model.PreCopy, error) {
		if id == "bad" {
			return model.PreCopy{}, failure
		}
		return model.PreCopy{}, nil // later timer is an orphan
	}
	r := Router{schedules: s}
	before := time.Now()
	if err := r.runDue(t.Context()); !errors.Is(err, failure) {
		t.Fatal(err)
	}
	var next int64
	if err := s.db.QueryRow(`SELECT next FROM schedules WHERE id='bad' AND failures=1`).Scan(&next); err != nil || next < before.Add(30*time.Second).UnixNano() {
		t.Fatal(next, err)
	}
	if err := r.runDue(t.Context()); err != nil || s.status("later") != "next=unknown" {
		t.Fatal("later timer not processed", err)
	}
}

type scheduleTransport func([]string, io.Writer) error

func (f scheduleTransport) Run(_ context.Context, _ Host, _ model.Actor, args []string, _ io.Reader, out, _ io.Writer) error {
	return f(args, out)
}

func TestTransferLostCutoverReservation(t *testing.T) {
	for _, failure := range []error{nil, io.ErrClosedPipe} {
		drop := make(chan struct{})
		r := Router{Transport: scheduleTransport(func(_ []string, out io.Writer) error {
			if _, err := io.WriteString(out, "ready\n"); err != nil {
				return err
			}
			<-drop
			return failure
		})}
		ctx, cancelTransfer := context.WithCancelCause(t.Context())
		release, err := r.reserveCutover(t.Context(), Host{Name: "target"}, model.Actor{}, vmrunner.MigrationDiskRequest{}, "reserve-cutover", cancelTransfer)
		if err != nil {
			t.Fatal(err)
		}
		importCtx, cancel := context.WithCancel(ctx)
		close(drop)
		select {
		case <-importCtx.Done():
			if !strings.Contains(context.Cause(importCtx).Error(), "lost cutover reservation on target") {
				t.Error(context.Cause(importCtx))
			}
		case <-time.After(time.Second):
			t.Error("metadata import still running after losing admission")
		}
		cancel()
		release()
	}
}

func TestScheduledRoundUsesJournalPolicy(t *testing.T) {
	job := model.PreCopy{ID: "job", InstanceID: "vm", StartID: "boot", Target: "b", Pending: "next", Interval: time.Minute, Bandwidth: 1 << 20, Storage: "thin", DiskSets: true}
	stop := errors.New("stop at receiver")
	for _, scheduled := range []bool{true, false} {
		r := Router{Transport: scheduleTransport(func(args []string, out io.Writer) error {
			data, err := base64.RawURLEncoding.DecodeString(args[1])
			var q vmrunner.MigrationDiskRequest
			if err != nil || json.Unmarshal(data, &q) != nil {
				t.Fatal(args)
			}
			if q.Action == "pre-status" || q.Action == "pre-sync" {
				return json.NewEncoder(out).Encode(job)
			}
			if !q.PreCopy || q.Scheduled != scheduled || q.Bandwidth != job.Bandwidth {
				t.Fatalf("scheduled=%t: %+v", scheduled, q)
			}
			if q.Action == "prepare" {
				if q.Job == nil || q.Job.Storage != job.Storage || !q.Job.DiskSets {
					t.Fatalf("missing disk policy: %+v", q.Job)
				}
				_, err := io.WriteString(out, `{"start_request_id":"boot","transfer":{"disk":{"id":"next"}}}`)
				return err
			}
			if q.Action != "base-present" || q.Job != nil {
				t.Fatalf("unexpected receiver request: %+v", q)
			}
			return stop
		})}
		s := preCopySession{router: &r, scheduled: scheduled}
		if err := s.advance(t.Context(), "pre-status"); err != nil {
			t.Fatal(err)
		}
		if err := s.sync(t.Context(), io.Discard); !errors.Is(err, stop) {
			t.Fatal(err)
		}
	}
}

func TestSyncInvalidStartStaysPaused(t *testing.T) {
	for _, inst := range []model.Instance{
		{ID: "vm", State: model.StateStopped, StartRequestID: "original"},
		{ID: "vm", State: model.StateReady, StartRequestID: "replacement"},
	} {
		t.Run(inst.State, func(t *testing.T) {
			dir := t.TempDir()
			s, err := openSchedules(dir)
			if err != nil {
				t.Fatal(err)
			}
			s.hostname = "a"
			h := Host{Name: "a", HostKey: "key"}
			session := &preCopySession{source: h, actor: model.Actor{UserLogin: "alice"}, name: "demo"}
			session.job = model.PreCopy{ID: "job", InstanceID: inst.ID, StartID: "original", Target: "b", Interval: time.Minute, Scheduler: s.binding(session)}
			if err := s.schedule(session); err != nil {
				t.Fatal(err)
			}
			if _, err := s.db.Exec(`UPDATE schedules SET next=0`); err != nil {
				t.Fatal(err)
			}
			s.lookup = func(context.Context, string) (model.PreCopy, error) { return session.job, nil }
			s.admit = func(string) error { return nil }
			r := Router{LocalHost: "a", Hosts: []Host{h}, schedules: s}
			r.Transport = scheduleTransport(func(_ []string, out io.Writer) error {
				return json.NewEncoder(out).Encode(session.job)
			})
			r.LocalInstance = func(context.Context, model.Actor, string) (model.Instance, error) { return inst, nil }
			if err := r.Run(t.Context(), model.Actor{UserLogin: "bob"}, []string{"migrate", "sync", "demo"}, nil, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "original login") || !strings.Contains(s.status("job"), "failures=0") {
				t.Fatal("wrong login changed timer", err, s.status("job"))
			}
			if err := r.runDue(t.Context()); err == nil || !strings.Contains(err.Error(), "migrate abort") {
				t.Fatal(err)
			}
			if err := s.db.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := openSchedules(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.db.Close()
			status := reopened.status("job")
			if !strings.Contains(status, "paused") || !strings.Contains(status, "migrate abort") || !strings.Contains(status, "--prepare") || strings.Contains(status, "migrate sync") {
				t.Fatal(status)
			}
			reopened.lookup = func(context.Context, string) (model.PreCopy, error) {
				return model.PreCopy{}, errors.New("retried invalid start")
			}
			if err := (&Router{schedules: reopened}).runDue(t.Context()); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestFrontendHeldSyncSerializesMutations(t *testing.T) {
	for _, op := range []string{"sync", "commit", "abort"} {
		for _, nextID := range []string{"original", "replacement", "delayed-replacement"} {
			t.Run(op+"/"+nextID, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					job := model.PreCopy{ID: "original", InstanceID: "vm", StartID: "boot", Target: "b", Generation: 1}
					stop := errors.New("end test round")
					reads, continued := 0, false
					release := make(chan struct{})
					reply := make(chan struct{})
					r := Router{Hosts: []Host{{Name: "a"}, {Name: "b"}}}
					r.Transport = scheduleTransport(func(args []string, out io.Writer) error {
						if args[0] == "migration-disk" {
							data, err := base64.RawURLEncoding.DecodeString(args[1])
							var q vmrunner.MigrationDiskRequest
							if err != nil || json.Unmarshal(data, &q) != nil || q.Name == "other" {
								return stop
							}
							if q.Action == "pre-status" {
								reads++
								if reads == 1 {
									<-release // Hold the first sync until the waiter has observed its job.
									return stop
								}
								if reads == 2 && nextID == "delayed-replacement" {
									<-reply
								}
								return json.NewEncoder(out).Encode(job)
							}
							if q.Action != "pre-abort" || q.Job == nil || *q.Job != job {
								t.Errorf("expected abort with refreshed journal, got %+v", q)
							}
						}
						continued = true
						return stop
					})
					run := func(op, name string) error {
						return r.Run(t.Context(), model.Actor{}, []string{"migrate", op, "a/" + name}, nil, io.Discard, io.Discard)
					}
					go run("sync", "demo")
					synctest.Wait()
					if err := run("sync", "other"); !errors.Is(err, stop) {
						t.Error(err)
					}
					result := make(chan error, 1)
					go func() { result <- run(op, "demo") }()
					synctest.Wait()
					if reads != 2 || continued || len(result) != 0 {
						t.Error("waiter must only read the current job while sync holds the lock")
					}
					if nextID == "delayed-replacement" {
						close(release)
						synctest.Wait()
						job.ID = nextID
						close(reply)
						if err := <-result; err == nil || !strings.Contains(err.Error(), "changed during status lookup") || continued || reads != 2 {
							t.Fatalf("late reply bound replacement: reads=%d continued=%t err=%v", reads, continued, err)
						}
						return
					}
					job.ID, job.Generation = nextID, 2
					close(release)
					err := <-result
					same := nextID == "original"
					if reads != 3 || continued != same || err == nil || errors.Is(err, stop) != same {
						t.Fatalf("reads=%d continued=%t err=%v", reads, continued, err)
					}
				})
			})
		}
	}
}

func TestSyncOrphanAfterAbort(t *testing.T) {
	dir := t.TempDir()
	s, err := openSchedules(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO schedules VALUES('retired','a','key','demo','alice',0,0),('gone','a','key','demo','alice',0,0),('new','a','key','demo','alice',?,0)`, time.Now().Add(time.Hour).UnixNano()); err != nil {
		t.Fatal(err)
	}
	if err := s.db.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = openSchedules(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.db.Close()
	s.lookup = func(_ context.Context, id string) (model.PreCopy, error) {
		if id == "retired" {
			return model.PreCopy{ID: id, Aborting: true}, nil
		}
		return model.PreCopy{}, nil
	}
	r := Router{schedules: s}
	for range 3 {
		if err := r.runDue(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	var ids string
	if err := s.db.QueryRow(`SELECT group_concat(id) FROM schedules`).Scan(&ids); err != nil || ids != "new" {
		t.Fatalf("remaining schedules %q: %v", ids, err)
	}
}

func TestSyncInvalidOptions(t *testing.T) {
	for _, flags := range []string{"--sync-interval 5m", "--prepare --sync-interval 999ms", "--prepare --sync-interval 721h", "--cold --max-downtime 1m", "--max-downtime 0s", "--max-downtime 1m --max-downtime 2m", "--pre-copy --prepare"} {
		r := Router{}
		err := r.Run(context.Background(), model.Actor{}, strings.Fields("migrate a/demo --to b "+flags), nil, io.Discard, io.Discard)
		if err == nil || strings.Contains(err.Error(), "unknown host") {
			t.Errorf("%s: %v", flags, err)
		}
	}
}
