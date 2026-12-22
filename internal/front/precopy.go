package front

import (
	"cmp"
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
	needsThinDelta bool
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
	if action != "pre-status" && action != "pre-remove" && (next.Sparse != s.job.Sparse || next.Storage != s.job.Storage || next.DiskSets != s.job.DiskSets || next.RootRates != s.job.RootRates || next.BlockVerify != s.job.BlockVerify) {
		return errors.New("pre-copy disk policy changed")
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
			s.status(ctx, out)
			if s.indexed() && j.Confirmed != "" {
				target, err := s.router.host(j.Target)
				if err != nil || target.HostKey != j.HostKey {
					fmt.Fprintln(out, "verification target unavailable or host key changed")
					continue
				}
				s.target = target
				if err := s.verify(ctx, "index-status", j.Confirmed, 0, out); err != nil {
					fmt.Fprintln(out, err)
				}
			}
		}
	}
	return nil
}

func (s *preCopySession) indexed() bool { return s.job.Inventory != "" && s.job.BlockVerify != "" }

func (s *preCopySession) verify(ctx context.Context, action, token string, reserve time.Duration, out io.Writer) error {
	for _, host := range []Host{s.source, s.target} {
		q := vmrunner.MigrationDiskRequest{Action: action, PreCopy: true, Name: s.name, InstanceID: s.job.InstanceID, Token: token, Binding: s.job.Inventory, TargetIndex: host.Name == s.target.Name, VerifyReserve: reserve}
		data, err := s.router.commandJSON(ctx, host, s.actor, migrationDiskArgs(q))
		if err != nil {
			return fmt.Errorf("%s verification: %w", host.Name, err)
		}
		var result vmrunner.MigrationDiskResult
		if json.Unmarshal(data, &result) != nil || result.Verification == "" {
			return fmt.Errorf("missing verification result from %s", host.Name)
		}
		m := result.IndexWork
		if action == "index-check" && token == s.job.Pending {
			if q.TargetIndex {
				s.sample.TargetIndex = m
			} else {
				s.sample.SourceIndex = m
			}
		}
		if action != "index-confirmed" {
			fmt.Fprintf(out, "verification host=%s mode=%s %s index-read=%d index-time=%s local-send=%d local-time=%s shadow-read=%d shadow-time=%s\n", host.Name, s.job.BlockVerify, result.Verification, m.ReadBytes, m.IndexTime, m.DeltaBytes, m.DeltaTime, m.ShadowBytes, m.ShadowTime)
		}
	}
	return nil
}

func (s *preCopySession) status(ctx context.Context, out io.Writer) {
	j := s.job
	fmt.Fprintf(out, "pre-copy %s/%s -> %s token=%s generation=%d confirmed=%s at=%s pending=%s retired=%s aborting=%t\n", s.source.Name, s.name, j.Target, j.ID, j.Generation, j.Confirmed, j.ConfirmedAt, j.Pending, j.Retired, j.Aborting)
	fmt.Fprintf(out, "last-stream=%d bytes elapsed=%s remaining=%d bytes max-downtime=%s estimate=%s\n", j.Sample.Bytes, j.Sample.Elapsed, j.RemainingBytes, j.Budget, j.Estimate)
	if j.EstimateDetail != "" {
		fmt.Fprintln(out, j.EstimateDetail)
	}
	if j.Sparse && j.Inventory != "" {
		fmt.Fprintf(out, "sparse-live=true last-pack-writes=%d bytes cutover=full-reserve (commit --sparse allows local reboot)\n", j.Sample.PackWrites)
		if j.Confirmed != "" && !s.scheduled {
			s.showPackCapacity(ctx, out)
		}
	}
	if j.Storage != "" {
		fmt.Fprintf(out, "storage=%s\n", j.Storage)
	}
	if j.Bandwidth > 0 {
		fmt.Fprintf(out, "bandwidth=%dB/s\n", j.Bandwidth)
	}
	if j.Interval > 0 {
		fmt.Fprintf(out, "sync-interval=%s %s\n", j.Interval, s.router.schedules.status(j.ID))
	}
}

func (s *preCopySession) showPackCapacity(ctx context.Context, out io.Writer) {
	j := s.job
	target, err := s.router.host(j.Target)
	if err != nil || target.HostKey != j.HostKey || target.Name == s.source.Name {
		fmt.Fprintln(out, "pack capacity unknown: original target unavailable")
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	q := vmrunner.MigrationDiskRequest{Action: "check", Name: s.name, InstanceID: j.InstanceID, Token: j.ID, Previous: j.Confirmed, Binding: j.Inventory, DirectBtrfs: true, BoundReceipts: true}
	for _, h := range []Host{s.source, target} {
		q.TargetIndex = h.Name == target.Name
		if q.TargetIndex {
			logs := q
			logs.Action, logs.SparseLive = "remaining-bytes", true
			data, err := s.router.commandJSON(ctx, s.source, s.actor, migrationDiskArgs(logs))
			if err != nil || json.Unmarshal(data, &q.OfflineBytes) != nil || q.OfflineBytes < 0 {
				fmt.Fprintln(out, "target capacity unknown: missing offline bytes")
				return
			}
		}
		data, err := s.router.commandJSON(ctx, h, s.actor, migrationDiskArgs(q))
		var result vmrunner.MigrationDiskResult
		if err != nil {
			fmt.Fprintf(out, "full-cutover host=%s blocked: %v\n", h.Name, err)
		} else if json.Unmarshal(data, &result) == nil && result.PackSpace != "" {
			fmt.Fprintf(out, "full-cutover host=%s %s\n", h.Name, result.PackSpace)
		}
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

func (s *preCopySession) returnSource(ctx context.Context, stderr io.Writer) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Minute)
	defer cancel()
	data, err := s.router.commandJSON(ctx, s.source, s.actor, []string{"--json", "migration", "return", s.name, s.job.ID})
	if err != nil {
		return fmt.Errorf("source return not confirmed: %w", err)
	}
	var m model.Migration
	if json.Unmarshal(data, &m) != nil || m.Phase != "aborted" || m.InstanceID != s.job.InstanceID || m.Token != s.job.ID {
		return errors.New("invalid source return response")
	}
	fmt.Fprintf(stderr, "migration: %s\n", m.ReturnOutcome)
	if err := s.remove(ctx); err != nil {
		fmt.Fprintf(stderr, "source retained; cleanup pending: %v\n", err)
	}
	return nil
}

func (s *preCopySession) remove(ctx context.Context) error {
	if err := s.advance(ctx, "pre-abort"); err != nil {
		return err
	}
	var cleanupErr error
	if s.router.schedules != nil {
		cleanupErr = s.router.schedules.remove(s.job.ID)
	}
	if s.job.SparseCutover && !s.job.Completed {
		// Full-reserve cutover uses .incoming even after sparse live rounds.
		target, err := s.router.host(s.job.Target)
		if err != nil || target.HostKey != s.job.HostKey || target.Name == s.source.Name {
			return errors.New("original sparse target unavailable or host key changed")
		}
		q := vmrunner.MigrationDiskRequest{Name: s.name, InstanceID: s.job.InstanceID, Token: s.job.ID, PreCopy: true, Action: "drop-precopy"}
		_, err = s.router.commandJSON(ctx, target, s.actor, migrationDiskArgs(q))
		cleanupErr = errors.Join(cleanupErr, err)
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
		if operation == "prepare" || budget == 0 && !s.needsThinDelta {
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
			return fmt.Errorf("no usable downtime estimate: %s; source remains online", cmp.Or(s.job.EstimateDetail, "source did not provide a measurement"))
		}
		fmt.Fprintf(stderr, "migration: estimated downtime %s, budget %s, remaining payload %d bytes\n", s.job.Estimate, budget, s.job.RemainingBytes)
		if s.job.EstimateDetail != "" {
			fmt.Fprintln(stderr, "migration:", s.job.EstimateDetail)
		}
		if s.job.Estimate <= budget {
			return nil
		}
	}
	return errors.New("downtime budget not met after five deltas; source remains online")
}

func (s *preCopySession) sync(ctx context.Context, stderr io.Writer) error {
	if s.indexed() && s.job.Confirmed != "" {
		// Replay a lost confirmation before retiring its parent.
		if err := s.verify(ctx, "index-confirmed", s.job.Confirmed, 0, stderr); err != nil {
			return err
		}
	}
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
	label := "rootfs"
	if j.Inventory != "" {
		label = "disk set"
	}
	fmt.Fprintf(stderr, "migration: pre-copy %s generation=%d token=%s\n", label, j.Generation+1, j.Pending)
	q := vmrunner.MigrationDiskRequest{Name: s.name, InstanceID: j.InstanceID, Token: j.Pending, Previous: j.Confirmed, PreCopy: true, Job: &j, DirectBtrfs: true, Bandwidth: j.Bandwidth, Scheduled: s.scheduled}
	q.SparseLive = j.Sparse && j.Inventory != ""
	result, err := s.router.copyMigrationDisk(ctx, s.actor, s.source, s.target, q, stderr)
	if err != nil {
		return err
	}
	if result.StartRequestID != j.StartID {
		return errors.New("pre-copy start changed")
	}
	s.sample = result.Sample
	s.needsThinDelta = false
	for _, disk := range result.Disks {
		s.sample.PackWrites += disk.Written
		if s.indexed() && disk.Method == "thin-full" {
			s.needsThinDelta = true
		}
		if disk.Elapsed > s.sample.DiskElapsed {
			s.sample.SlowestDisk, s.sample.DiskElapsed = disk.ID, disk.Elapsed
		}
	}
	if s.indexed() {
		if err := s.verify(ctx, "index-check", j.Pending, 0, stderr); err != nil {
			return err
		}
	}
	if err := s.advance(ctx, "pre-confirm"); err != nil {
		return err
	}
	if s.indexed() {
		if err := s.verify(ctx, "index-confirmed", s.job.Confirmed, 0, stderr); err != nil {
			return err
		}
	}
	if err := s.prune(ctx); err != nil {
		return err
	}
	if s.job.Interval > 0 && s.router.schedules != nil {
		return s.router.schedules.schedule(s)
	}
	return nil
}
