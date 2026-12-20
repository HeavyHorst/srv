package front

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"srv/internal/model"
	"srv/internal/vmrunner"
)

type preCopySession struct {
	router         *Router
	actor          model.Actor
	source, target Host
	name           string
	job            model.PreCopy
	sample         model.PreCopySample
	scheduled      bool
}

func (s *preCopySession) advance(ctx context.Context, action string) error {
	q := vmrunner.MigrationDiskRequest{Name: s.name, Action: action, Job: &s.job}
	if action == "pre-confirm" {
		q.Sample = &s.sample
	}
	data, err := s.router.commandJSON(ctx, s.source, s.actor, migrationDiskArgs(q))
	if err != nil {
		return err
	}
	var next model.PreCopy
	if err := json.Unmarshal(data, &next); err != nil {
		return err
	}
	if action != "pre-remove" && (next.ID == "" || next.InstanceID == "" || next.StartID == "" || next.Target == "" || (s.job.ID != "" && s.job.ID != next.ID)) {
		return errors.New("invalid pre-copy journal response")
	}
	if next.Bandwidth < 0 || (action != "pre-status" && action != "pre-remove" && next.Bandwidth != s.job.Bandwidth) {
		return errors.New("invalid or changed pre-copy bandwidth")
	}
	s.job = next
	return nil
}

func (s *preCopySession) list(ctx context.Context, out io.Writer) error {
	q := vmrunner.MigrationDiskRequest{Name: s.name, Action: "pre-list"}
	data, err := s.router.commandJSON(ctx, s.source, s.actor, migrationDiskArgs(q))
	if err != nil {
		return err
	}
	var jobs []model.PreCopy
	if err := json.Unmarshal(data, &jobs); err != nil {
		return err
	}
	for _, j := range jobs {
		if j.Aborting {
			fmt.Fprintf(out, "cleanup pending on %s: migrate abort %s/%s --job-id %s\n", j.Target, s.source.Name, s.name, j.ID)
		} else {
			s.job = j
			s.status(out)
		}
	}
	return nil
}

func (s *preCopySession) status(out io.Writer) {
	j := s.job
	fmt.Fprintf(out, "pre-copy %s/%s -> %s token=%s generation=%d confirmed=%s at=%s pending=%s retired=%s aborting=%t\n", s.source.Name, s.name, j.Target, j.ID, j.Generation, j.Confirmed, j.ConfirmedAt, j.Pending, j.Retired, j.Aborting)
	fmt.Fprintf(out, "last-stream=%d bytes elapsed=%s remaining=%d bytes max-downtime=%s estimate=%s\n", j.Sample.Bytes, j.Sample.Elapsed, j.RemainingBytes, j.Budget, j.Estimate)
	if j.Bandwidth > 0 {
		fmt.Fprintf(out, "bandwidth=%dB/s\n", j.Bandwidth)
	}
	if j.Interval > 0 {
		fmt.Fprintf(out, "sync-interval=%s %s\n", j.Interval, s.router.schedules.status(j.ID))
	}
}

func (s *preCopySession) drop(ctx context.Context, token string) error {
	if token == "" {
		return nil
	}
	cleanup := func(h Host, action string) error {
		deadline, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		q := vmrunner.MigrationDiskRequest{Name: s.name, InstanceID: s.job.InstanceID, Token: token, PreCopy: true, Action: action}
		if action == "cleanup" {
			q.Job = &s.job
		}
		_, err := s.router.commandJSON(deadline, h, s.actor, migrationDiskArgs(q))
		if err != nil {
			return fmt.Errorf("pre-copy cleanup host=%s token=%s: %w", h.Name, token, err)
		}
		return nil
	}
	localErr := cleanup(s.source, "cleanup")
	target, err := s.router.host(s.job.Target)
	if err != nil || target.HostKey != s.job.HostKey || target.Name == s.source.Name {
		return errors.Join(localErr, errors.New("original pre-copy target unavailable or host key changed"))
	}
	return errors.Join(localErr, cleanup(target, "drop-precopy"))
}

func (s *preCopySession) remove(ctx context.Context) error {
	if err := s.advance(ctx, "pre-abort"); err != nil {
		return err
	}
	var cleanupErr error
	if s.router.schedules != nil {
		cleanupErr = s.router.schedules.remove(s.job.ID)
	}
	for _, token := range []string{s.job.Pending, s.job.Retired, s.job.Confirmed} {
		cleanupErr = errors.Join(cleanupErr, s.drop(ctx, token))
	}
	if cleanupErr != nil {
		return fmt.Errorf("pre-copy cancelled; cleanup pending, retry migrate abort %s/%s --job-id %s: %w", s.source.Name, s.name, s.job.ID, cleanupErr)
	}
	return s.advance(ctx, "pre-remove")
}

func (s *preCopySession) prune(ctx context.Context) error {
	if s.job.Phase() != model.PreCopyPruning {
		return nil
	}
	if err := s.drop(ctx, s.job.Retired); err != nil {
		return err
	}
	return s.advance(ctx, "pre-prune")
}

func (s *preCopySession) runRounds(ctx context.Context, operation string, stderr io.Writer) error {
	if operation == "prepare" || operation == "auto" {
		interval, budget := s.job.Interval, s.job.Budget
		if err := s.sync(ctx, stderr); err != nil {
			return err
		}
		if s.job.Interval != interval || s.job.Budget != budget {
			return errors.New("source did not retain pre-copy options")
		}
		if operation == "prepare" || budget == 0 {
			return nil
		}
	}
	for round := 1; round <= 5; round++ {
		budget := s.job.Budget
		if err := s.sync(ctx, stderr); err != nil {
			return err
		}
		if budget != s.job.Budget {
			return errors.New("downtime budget changed")
		}
		if operation == "sync" || budget == 0 {
			return nil
		}
		if s.job.LastStarted == 0 && round < 5 {
			continue // A resumed parent lacks reliable snapshot timing.
		}
		if s.job.Estimate <= 0 {
			return errors.New("no usable downtime estimate; source remains online")
		}
		fmt.Fprintf(stderr, "migration: estimated downtime %s, budget %s, remaining payload %d bytes\n", s.job.Estimate, budget, s.job.RemainingBytes)
		if s.job.Estimate <= budget {
			return nil
		}
	}
	return errors.New("downtime budget not met after five deltas; source remains online")
}

func (s *preCopySession) sync(ctx context.Context, stderr io.Writer) error {
	if err := s.prune(ctx); err != nil {
		return err
	}
	action := "pre-sync"
	if s.job.ID == "" {
		action = "pre-create"
	}
	if err := s.advance(ctx, action); err != nil {
		return err
	}
	j := s.job
	if j.Interval > 0 && s.router.schedules != nil && action == "pre-create" {
		if err := s.router.schedules.schedule(s); err != nil {
			return err
		}
	}
	if j.Phase() != model.PreCopySyncing {
		return errors.New("missing pending pre-copy generation")
	}
	fmt.Fprintf(stderr, "migration: pre-copy rootfs generation=%d token=%s\n", j.Generation+1, j.Pending)
	q := vmrunner.MigrationDiskRequest{Name: s.name, InstanceID: j.InstanceID, Token: j.Pending, Previous: j.Confirmed, PreCopy: true, Job: &j, DirectBtrfs: true, Bandwidth: j.Bandwidth, Scheduled: s.scheduled}
	result, err := s.router.copyMigrationDisk(ctx, s.actor, s.source, s.target, q, stderr)
	if err != nil {
		return err
	}
	if result.StartRequestID != j.StartID {
		return errors.New("pre-copy start changed")
	}
	s.sample = result.Sample
	if err := s.advance(ctx, "pre-confirm"); err != nil {
		return err
	}
	if err := s.prune(ctx); err != nil {
		return err
	}
	if s.job.Interval > 0 && s.router.schedules != nil {
		return s.router.schedules.schedule(s)
	}
	return nil
}
