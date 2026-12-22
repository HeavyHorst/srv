package service

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	gssh "github.com/gliderlabs/ssh"

	"srv/internal/front"
	"srv/internal/model"
	"srv/internal/offsite"
	"srv/internal/storage"
	"srv/internal/transfer"
	"srv/internal/vmrunner"
)

type migrationTicket struct {
	peer chan gssh.Session
	done chan struct{}
}

// The direct connection cannot choose a name, action, or actor. A ticket is
// valid for one pending command and is consumed before any payload is read.
func (a *App) acceptMigrationStream(sess gssh.Session) {
	var key [32]byte
	if _, err := io.ReadFull(sess, key[:]); err != nil {
		_ = sess.Exit(1)
		return
	}
	v, ok := a.migrationTickets.LoadAndDelete(key)
	if !ok {
		_ = sess.Exit(1)
		return
	}
	t := v.(migrationTicket)
	select {
	case t.peer <- sess:
		select {
		case <-t.done:
			_ = sess.Exit(0)
		case <-sess.Context().Done():
		}
	case <-t.done:
		_ = sess.Exit(1)
	case <-sess.Context().Done():
	}
}

type migrationInput struct {
	gssh.Session
	peer io.Reader
}

func (s migrationInput) Read(b []byte) (int, error)  { return s.peer.Read(b) }
func (s migrationInput) Write(b []byte) (int, error) { return len(b), nil }

func (a *App) receiveMigration(sess gssh.Session, receive func(gssh.Session) (int, error)) (int, error) {
	var key [32]byte
	rand.Read(key[:])
	t := migrationTicket{make(chan gssh.Session), make(chan struct{})}
	a.migrationTickets.Store(key, t)
	defer a.migrationTickets.Delete(key)
	defer close(t.done)
	if _, err := sess.Write(key[:]); err != nil {
		return 1, err
	}
	select {
	case peer := <-t.peer:
		stop := context.AfterFunc(sess.Context(), func() { peer.Close() })
		defer stop()
		return receive(migrationInput{sess, peer})
	case <-sess.Context().Done():
		return 1, sess.Context().Err()
	case <-time.After(30 * time.Second):
		return 1, errors.New("direct migration connection timed out")
	}
}

func (a *App) sendMigration(ctx context.Context, in io.Reader, produce func(io.Writer) error) (int, error) {
	r := bufio.NewReader(io.LimitReader(in, 16384))
	header, err := r.ReadBytes('\n')
	var target front.Host
	if err != nil || json.Unmarshal(header, &target) != nil || a.migrationDial == nil {
		return 1, errors.New("invalid direct migration destination")
	}
	var key [32]byte
	if _, err := io.ReadFull(r, key[:]); err != nil {
		return 1, err
	}
	rd, wr := io.Pipe()
	done := make(chan error, 1)
	go func() {
		transport := front.SSHTransport{Dial: a.migrationDial}
		err := transport.SendMigration(ctx, target, io.MultiReader(bytes.NewReader(key[:]), rd))
		rd.CloseWithError(err)
		done <- err
	}()
	err = produce(transfer.Writer(ctx, wr, transfer.Send, ""))
	wr.CloseWithError(err)
	if err = errors.Join(err, <-done); err != nil {
		return 1, err
	}
	return 0, nil
}

func (a *App) migrationRootRates(ctx context.Context, pool string) (model.MigrationRootRates, error) {
	probe, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	budget, err := vmrunner.NewClient(a.cfg.VMRunnerSocketPath).TransferBudget(probe, &a.cfg.Transfers)
	if err != nil {
		return model.MigrationRootRates{}, err
	}
	// Match transfer's fallback for pools without a dedicated I/O group.
	staging := budget.Rates[""]
	target, ok := budget.Rates[pool]
	if !ok {
		target = staging
	}
	return model.MigrationRootRates{StagingRead: staging[transfer.Read], PoolWrite: target[transfer.Write], PoolRead: target[transfer.Read]}, nil
}

// Network callers have already passed the trusted-node forwarding checks.
func (a *App) handleMigrationDisk(sess gssh.Session, actor model.Actor, args []string, via string) (int, error) {
	if err := rejectPTY(sess, "migration-disk"); err != nil {
		return 1, err
	}
	if len(args) == 5 && args[1] == "check-storage" {
		if !a.isAdmin(actor) {
			return 1, errBlockAdmin
		}
		size, err := strconv.ParseInt(args[4], 10, 64)
		if err != nil {
			return 2, err
		}
		if err := a.provisioner.CheckMigrationStorage(sess.Context(), args[2], args[3], size); err != nil {
			return 1, err
		}
		rates, err := a.migrationRootRates(sess.Context(), args[3])
		if err != nil {
			return 1, err
		}
		err = json.NewEncoder(sess).Encode(struct {
			PortableRoot bool                     `json:"portable_root"`
			RootRates    model.MigrationRootRates `json:"root_rates"`
		}{true, rates})
		return 0, err
	}
	if len(args) >= 2 && args[1] == "import" {
		policy := args[2:]
		grantStart := len(policy) > 0 && policy[0] == "--grant-start"
		if grantStart {
			policy = policy[1:]
		}
		ctx := transfer.WithPriority(a.transferContext(sess.Context()), transfer.Cutover)
		if len(policy) >= 2 && policy[0] == "--bandwidth" {
			n, err := transfer.ParseRate(policy[1])
			if err != nil || n <= 0 {
				return 2, errors.New("invalid migration bandwidth")
			}
			ctx = transfer.WithBandwidth(ctx, n)
			policy = policy[2:]
		}
		return a.receiveMigration(sess, func(input gssh.Session) (int, error) {
			return a.handleImportSessionMode(ctx, input, actor, append([]string{"import"}, policy...), via, grantStart)
		})
	}
	q, err := decodeMigrationDisk(args)
	if err != nil {
		return 2, err
	}
	if q.Action == "receive-probe" || q.Action == "receive-base" || q.Action == "receive-disk" {
		// Only the authenticated forwarding node and actor can bind a stage.
		// Neither the migration command nor the source journal supplies them.
		q.ReceiverLogin, q.ReceiverPeer, q.ReceiverAdmin = actor.UserLogin, via, a.isAdmin(actor)
		unlock := a.lockMigrationDisk(q.Name, q.Action)
		err := a.authorizeReplacement(sess.Context(), actor, q.Name, actor.UserLogin)
		if q.PreCopy {
			// Live receives can only stage private objects, never publish a VM.
			unlock()
		} else {
			defer unlock()
		}
		if err != nil {
			return 1, err
		}
		return a.receiveMigration(sess, func(input gssh.Session) (int, error) {
			if q.Action == "receive-probe" {
				return 0, nil
			}
			defer a.migrationMetrics.beginTransfer()()
			ctx := a.migrationContext(sess.Context(), q)
			payload := transfer.Reader(ctx, input, transfer.Receive, "")
			_, err := a.provisioner.TransferMigrationDisk(ctx, q, migrationReader{payload, &a.migrationMetrics}, nil)
			if err != nil {
				return 1, err
			}
			return 0, nil
		})
	}
	q.ReceiverPeer = via
	ctx := context.Context(sess.Context())
	if q.Action == "reserve-cutover" || q.Action == "reserve-source" {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		defer cancel()
		go watchCutover(ctx, cancel, sess)
	}
	return a.migrationDisk(ctx, actor, q, sess, sess)
}

// A partition can hide the coordinator's disconnect until the SSH idle
// timeout. Release admission independently of buffered TCP writes. Even a
// negative channel reply proves that the coordinator is still reachable.
func watchCutover(ctx context.Context, cancel context.CancelFunc, sess gssh.Session) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			timer := time.AfterFunc(10*time.Second, cancel)
			_, err := sess.SendRequest("keepalive@openssh.com", true, nil)
			if !timer.Stop() || err != nil {
				cancel()
				return
			}
		}
	}
}

func decodeMigrationDisk(args []string) (vmrunner.MigrationDiskRequest, error) {
	var q vmrunner.MigrationDiskRequest
	if len(args) != 2 || len(args[1]) > 16384 {
		return q, errors.New("invalid internal migration command")
	}
	data, err := base64.RawURLEncoding.DecodeString(args[1])
	if err != nil || json.Unmarshal(data, &q) != nil || q.Bandwidth < 0 || q.Plan != nil || q.ReleaseKey != "" {
		return q, errors.New("invalid migration request")
	}
	q.ReceiverLogin, q.ReceiverPeer, q.ReceiverAdmin = "", "", false
	return q, nil
}

func checkCoordinator(j model.PreCopy, peer, login string) error {
	if j.Coordinator != peer || !strings.EqualFold(j.CoordinatorLogin, login) {
		return errors.New("resume pre-copy through the original coordinator with the original login")
	}
	return nil
}

func (a *App) migrationContext(ctx context.Context, q vmrunner.MigrationDiskRequest) context.Context {
	ctx = transfer.WithBandwidth(a.transferContext(ctx), q.Bandwidth)
	if !q.PreCopy || q.Action == "metadata" {
		return transfer.WithPriority(ctx, transfer.Cutover)
	}
	if q.Scheduled {
		return transfer.WithPriority(ctx, transfer.Sync)
	}
	return ctx
}

func (a *App) migrationDisk(ctx context.Context, actor model.Actor, q vmrunner.MigrationDiskRequest, in io.Reader, reply io.Writer) (int, error) {
	ctx = a.migrationContext(ctx, q)
	// Refuse an old relaying frontend before it stops the source.
	if q.Action == "check" && (!q.DirectBtrfs || !q.BoundReceipts || a.migrationDial == nil) {
		return 1, errors.New("upgrade frontend and backend for direct Btrfs migration")
	}
	unlock := sync.OnceFunc(a.lockMigrationDisk(q.Name, q.Action))
	defer unlock()
	if q.Action == "cutover-report" {
		inst, err := a.lookupVisibleInstance(ctx, actor, q.Name)
		if err != nil {
			return 1, err
		}
		if inst.ID != q.InstanceID || q.Sample == nil {
			return 1, errors.New("invalid cutover report")
		}
		if err := a.store.RecordMigrationCutover(ctx, inst.ID, q.Token, q.Sample.Elapsed); err != nil {
			return 1, err
		}
		if err := json.NewEncoder(reply).Encode(struct{}{}); err != nil {
			return 1, err
		}
		return 0, nil
	}
	if q.Action == "pre-list" {
		jobs, err := a.store.ListPreCopies(ctx, q.Name)
		unlock()
		if err != nil {
			return 1, err
		}
		visible := jobs[:0]
		for _, j := range jobs {
			if a.canAccessInstance(actor, model.Instance{ID: j.InstanceID, Name: j.Name, CreatedByUser: j.Owner}) {
				visible = append(visible, j)
			}
		}
		if len(visible) == 0 {
			return 1, errors.New("no pre-copy job")
		}
		if err := json.NewEncoder(reply).Encode(visible); err != nil {
			return 1, err
		}
		return 0, nil
	}
	// A local command has no forwarding peer. Never trust a coordinator
	// supplied in the request: use the authenticated connection on each step.
	if q.Job != nil {
		if q.Action == "pre-create" {
			q.Job.Coordinator, q.Job.CoordinatorLogin = q.ReceiverPeer, actor.UserLogin
		} else if q.Action != "pre-status" {
			job, err := a.store.PreCopyByID(ctx, q.Job.ID)
			if err != nil {
				return 1, err
			}
			if err := checkCoordinator(job, q.ReceiverPeer, actor.UserLogin); err != nil {
				return 1, err
			}
		}
	}
	// An aborted job can outlive its VM. Authorize against the recorded
	// owner, never against a replacement that now has the same name.
	lookupSource := func() (model.Instance, error) {
		if q.Job == nil || !q.Job.Aborting {
			return a.lookupVisibleInstance(ctx, actor, q.Name)
		}
		j, err := a.store.PreCopyByID(ctx, q.Job.ID)
		original := model.Instance{ID: j.InstanceID, Name: j.Name, CreatedByUser: j.Owner}
		if err != nil || !j.Aborting || j.Name != q.Name || !a.canAccessInstance(actor, original) {
			return model.Instance{}, errors.New("no matching pre-copy cleanup")
		}
		switch q.Action {
		case "pre-status", "pre-abort", "pre-remove":
			return original, nil
		case "cleanup":
			if q.PreCopy && q.InstanceID == j.InstanceID && *q.Job == j && q.Token != "" && (q.Token == j.Pending || q.Token == j.Retired || q.Token == j.Confirmed) {
				return original, nil
			}
		}
		return model.Instance{}, errors.New("invalid pre-copy cleanup request")
	}
	if strings.HasPrefix(q.Action, "pre-") && q.Job != nil {
		inst, err := lookupSource()
		if err != nil {
			return 1, err
		}
		if q.Action == "pre-create" && (q.Job.Storage != "" || inst.RootFSBinding.Managed()) && !a.isAdmin(actor) {
			return 1, errBlockAdmin
		}
		job, err := a.provisioner.AdvancePreCopy(ctx, inst, q.Action, *q.Job, q.Sample)
		unlock()
		if err != nil {
			return 1, err
		}
		if q.Action == "pre-status" {
			if err := checkCoordinator(job, q.ReceiverPeer, actor.UserLogin); err != nil {
				return 1, err
			}
		}
		if err := json.NewEncoder(reply).Encode(job); err != nil {
			return 1, err
		}
		return 0, nil
	}
	if q.Action == "sparse-release" {
		inst, err := a.lookupVisibleInstance(ctx, actor, q.Name)
		if err != nil {
			return 1, err
		}
		job, err := a.store.PreCopy(ctx, inst.ID)
		if err != nil {
			return 1, err
		}
		if err := checkCoordinator(job, q.ReceiverPeer, actor.UserLogin); err != nil {
			return 1, err
		}
		if err := a.provisioner.ReleaseSparseMigration(ctx, q); err != nil {
			return 1, err
		}
		return 0, json.NewEncoder(reply).Encode(struct{}{})
	}
	if q.Action == "remaining-bytes" {
		inst, err := a.lookupVisibleInstance(ctx, actor, q.Name)
		if err != nil {
			return 1, err
		}
		if inst.ID != q.InstanceID {
			return 1, errors.New("migration source changed")
		}
		var remaining int64
		if q.SparseLive || q.SparseCutover {
			remaining, err = a.provisioner.PackedAdmissionBytes(inst)
		} else {
			remaining, err = a.provisioner.MigrationAdmissionBytes(inst)
		}
		unlock()
		if err != nil {
			return 1, err
		}
		if err := json.NewEncoder(reply).Encode(remaining); err != nil {
			return 1, err
		}
		return 0, nil
	}
	var startRequestID string
	if q.Action == "prepare" || q.Action == "send-probe" || q.Action == "send-base" || q.Action == "send-disk" || q.Action == "metadata" || q.Action == "portable" || q.Action == "cleanup" {
		inst, err := lookupSource()
		if err != nil {
			return 1, err
		}
		if q.Action == "portable" && (!a.isAdmin(actor) || q.PreCopy) {
			return 1, errBlockAdmin
		}
		if q.PreCopy && inst.ID != q.InstanceID {
			return 1, errors.New("pre-copy source changed")
		}
		if q.Action == "prepare" && !inst.RootFSBinding.Managed() {
			// Bind the disk while the authorized incarnation still owns the name.
			q.ExpectedDisk, err = storage.ValidateDiskSubvolume(ctx, filepath.Dir(inst.RootFSPath))
			if err != nil {
				return 1, err
			}
		}
		if q.PreCopy && q.Action == "prepare" {
			startRequestID = inst.StartRequestID
			if startRequestID == "" {
				return 1, errors.New("pre-copy requires a bound VM start")
			}
		}
	} else if q.Action == "index-status" || q.Action == "index-refresh" || q.Action == "index-check" || q.Action == "index-confirmed" {
		if !q.PreCopy {
			return 1, errors.New("verification requires a live generation")
		}
		if q.TargetIndex {
			q.ReceiverLogin, q.ReceiverAdmin = actor.UserLogin, a.isAdmin(actor)
		} else {
			inst, err := a.lookupVisibleInstance(ctx, actor, q.Name)
			if err != nil {
				return 1, err
			}
			if inst.ID != q.InstanceID {
				return 1, errors.New("verification source changed")
			}
		}
	} else if q.Action == "reserve-source" || q.Action == "check" && q.Binding != "" && !q.TargetIndex {
		inst, err := a.lookupVisibleInstance(ctx, actor, q.Name)
		if err != nil {
			return 1, err
		}
		if inst.ID != q.InstanceID {
			return 1, errors.New("migration source changed")
		}
	} else if q.Action == "check" && q.Binding != "" {
		q.ReceiverLogin, q.ReceiverAdmin = actor.UserLogin, a.isAdmin(actor)
	} else if q.Action == "stage-ready" {
		if err := a.authorizeReplacement(ctx, actor, q.Name, actor.UserLogin); err != nil {
			return 1, err
		}
		q.ReceiverLogin, q.SourceID = actor.UserLogin, q.InstanceID
	} else if q.Action == "drop-precopy" && q.PreCopy {
		// A new VM may own the name. The runner authorizes against the
		// original receive binding under the same lock as deletion.
		q.ReceiverLogin, q.ReceiverAdmin = actor.UserLogin, a.isAdmin(actor)
	} else if err := a.authorizeReplacement(ctx, actor, q.Name, actor.UserLogin); err != nil {
		return 1, err
	}
	// The runner binds a live snapshot to the expected disk under its name
	// lock and serializes hashing, sends and cleanup independently. Never
	// wait for a peer or a previous generation while blocking VM lifecycle.
	if q.PreCopy && q.Action != "metadata" {
		unlock()
	}
	// A ticket alone proves the source reached this receiver. Neither runner
	// should touch a disk or require an idle VM during preflight.
	if q.Action == "send-probe" {
		return a.sendMigration(ctx, in, func(io.Writer) error { return nil })
	}
	if q.Action == "reserve-cutover" || q.Action == "reserve-source" {
		unlock()
		if !a.cutoverMu.TryLock() {
			return 1, errors.New("migration cutover in progress")
		}
		defer a.cutoverMu.Unlock()
		_, err := a.provisioner.TransferMigrationDisk(ctx, q, nil, reply)
		if err != nil {
			return 1, err
		}
		return 0, nil
	}
	if q.Action == "metadata" || q.Action == "portable" {
		m, err := a.provisioner.MigrationStatus(ctx, q.Name)
		if err != nil {
			return 1, err
		}
		released := m.Phase == "released" && q.Action == "metadata" && q.Transfer.ReleaseHash != ""
		if m.Phase != "prepared" && !released || m.Token != q.Token || m.InstanceID != q.InstanceID {
			return 1, fmt.Errorf("migration token mismatch")
		}
		if released {
			job, err := a.store.PreCopy(ctx, m.InstanceID)
			if err != nil {
				return 1, err
			}
			if err := checkCoordinator(job, q.ReceiverPeer, actor.UserLogin); err != nil {
				return 1, err
			}
		}
		return a.sendMigration(ctx, in, func(out io.Writer) error {
			if q.Action == "portable" {
				_, err := a.provisioner.ExportInstance(ctx, q.Name, out)
				return err
			}
			_, err := a.provisioner.ExportNativeMetadata(ctx, q.Name, out, q.Transfer)
			return err
		})
	}
	if q.Action == "send-base" || q.Action == "send-disk" {
		var sample model.PreCopySample
		code, err := a.sendMigration(ctx, in, func(out io.Writer) error {
			defer a.migrationMetrics.beginTransfer()()
			stream := &migrationStreamMeter{out: out}
			_, err := a.provisioner.TransferMigrationDisk(ctx, q, nil, stream)
			sample = stream.sample
			a.migrationMetrics.sent.Add(uint64(sample.Bytes))
			return err
		})
		if err == nil && q.Action == "send-disk" {
			if err := json.NewEncoder(reply).Encode(sample); err != nil {
				return 1, err
			}
		}
		return code, err
	}
	result, err := a.provisioner.TransferMigrationDisk(ctx, q, nil, nil)
	if err != nil {
		return 1, err
	}
	if result.ScannedBytes > 0 {
		a.migrationMetrics.fullScan(result.ScannedBytes)
	}
	if q.Action == "check" && q.CheckVolumes && result.SparsePacks {
		inst, err := a.lookupVisibleInstance(ctx, actor, q.Name)
		if err != nil || inst.ID != q.InstanceID {
			return 1, errors.New("migration source changed")
		}
		volumes, err := a.provisioner.ListVolumes(inst.Name)
		if err != nil {
			return 1, err
		}
		result.SparsePacks = len(volumes) > 0
	}
	result.StartRequestID = startRequestID
	result.BudgetSupport = q.Action == "check" && result.Generations
	result.BandwidthSupport = q.Action == "check"
	result.PeerMigration = q.Action == "check"
	if q.Action == "check" && q.Binding == "" {
		binding, err := offsite.BindingFor(ctx, q.Name)
		if err != nil {
			return 1, err
		}
		if binding == "" {
			binding = "disabled" // Distinguish an explicit opt-out from an old backend.
		}
		return 0, json.NewEncoder(reply).Encode(struct {
			vmrunner.MigrationDiskResult
			Binding string `json:"offsite_binding"`
		}{result, binding})
	}
	if err = json.NewEncoder(reply).Encode(result); err != nil {
		return 1, err
	}
	return 0, nil
}

// Time only the span from first write to last, excluding runner setup and
// destination verification. The coordinator measures those once per round.
type migrationStreamMeter struct {
	out    io.Writer
	start  time.Time
	sample model.PreCopySample
}

func (m *migrationStreamMeter) Write(b []byte) (int, error) {
	if m.start.IsZero() {
		m.start = time.Now()
	}
	n, err := m.out.Write(b)
	m.sample.Bytes += int64(n)
	m.sample.Transfer = time.Since(m.start)
	return n, err
}

// Under the instance lock a direct retry can reuse the coordinator's admission,
// never an aborted attempt. Provision rechecks the live assignment and options.
func (a *App) directPrepareBinding(ctx context.Context, id, target, token string) (string, error) {
	m, err := a.store.GetMigration(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if m.Token == token && m.Target == target && (m.Phase == "preparing" || m.Phase == "prepared" || m.Phase == "completed") {
		return m.OffsiteBinding, nil
	}
	return "", nil
}

// cmdMigration takes the full command argv, including "migration". Responses
// are JSON regardless of output mode, for reconnect-safe frontend orchestration.
func (a *App) cmdMigration(ctx context.Context, actor model.Actor, args []string, via string) (commandResult, error) {
	fail := func(err error) (commandResult, error) {
		return commandResult{stderr: err.Error() + "\n", exitCode: 1}, err
	}
	if len(args) < 3 {
		return fail(fmt.Errorf("usage: migration prepare NAME TARGET TOKEN | complete NAME TOKEN | status NAME | receipt NAME | cancel-precopy NAME JOB_ID | return NAME TOKEN [--repair] | discard-target NAME TOKEN UUID --confirm-source-not-completed | abort NAME TOKEN --confirm-destination-destroyed"))
	}
	unlock := a.lockInstance(args[2])
	defer func() { unlock(); a.syncManagedGatewaysBestEffort() }()
	inst, err := a.lookupVisibleInstance(ctx, actor, args[2])
	if err != nil {
		return fail(err)
	}
	var m model.Migration
	switch {
	case args[1] == "prepare" && len(args) >= 5:
		// Pin frontend prepares to the inspected VM before fencing or stopping it.
		// Direct recovery commands may still omit the expectation.
		policy := args[5:]
		if len(policy) > 0 && policy[0] == "--expect" {
			if len(policy) < 2 || policy[1] == "" || policy[1] != inst.ID {
				return fail(errors.New("migration source instance ID mismatch; source not prepared"))
			}
			policy = policy[2:]
		}
		var generation string
		if len(policy) > 0 && policy[0] == "--expect-start" {
			// The guest may have halted while the live send held the instance
			// lock. Refresh its runner outcome before persisting WasRunning.
			current, err := a.provisioner.ReconcileInstanceRuntime(ctx, inst.Name)
			if err != nil {
				return fail(fmt.Errorf("verify pre-copy runtime (source not prepared): %w", err))
			}
			if len(policy) < 2 || policy[1] == "" || current.ID != inst.ID || policy[1] != current.StartRequestID || current.State != model.StateReady {
				return fail(errors.New("VM stopped or restarted during pre-copy; source not prepared"))
			}
			policy = policy[2:]
			if len(policy) >= 2 && policy[0] == "--expect-generation" {
				generation, policy = policy[1], policy[2:]
			}
		}
		sparse := len(policy) > 0 && policy[0] == "--sparse"
		if sparse {
			if generation == "" || via == "" && ctx.Value(localMigrationKey{}) != true {
				return fail(errors.New("use migrate commit NAME --sparse"))
			}
			policy = policy[1:]
		}
		var binding string
		if len(policy) >= 2 && policy[0] == "--expect-offsite" {
			if via == "" && ctx.Value(localMigrationKey{}) != true {
				return fail(errors.New("offsite handoff requires a migration coordinator"))
			}
			binding, policy = policy[1], policy[2:]
			if binding == "disabled" {
				binding = ""
			}
		} else if via != "" || ctx.Value(localMigrationKey{}) == true {
			return fail(errors.New("missing offsite preflight; upgrade migration coordinator"))
		} else {
			binding, err = a.directPrepareBinding(ctx, inst.ID, args[3], args[4])
			if err != nil {
				return fail(err)
			}
		}
		opts, parseErr := parseImportOptions(append([]string{"import"}, policy...))
		opts.OffsiteBinding = binding
		opts.MigrationPeer = via
		opts.SparseCutover = sparse
		if parseErr != nil {
			return fail(parseErr)
		}
		if (opts.Storage != "" || inst.RootFSBinding.Managed()) && !a.isAdmin(actor) {
			return fail(errBlockAdmin)
		}
		if generation != "" {
			job, lookupErr := a.store.PreCopy(ctx, inst.ID)
			if lookupErr != nil {
				return fail(lookupErr)
			}
			if err := checkCoordinator(job, via, actor.UserLogin); err != nil {
				return fail(err)
			}
			// Direct recovery and the local coordinator share an empty peer,
			// but only the coordinator checks the target before stopping.
			if job.Inventory != "" && via == "" && ctx.Value(localMigrationKey{}) != true {
				return fail(errors.New("packed pre-copy requires target verification via migrate commit; source not prepared"))
			}
			m, err = a.provisioner.PreparePreCopy(ctx, args[2], args[3], args[4], generation, opts)
		} else {
			m, err = a.provisioner.PrepareMigration(ctx, args[2], args[3], args[4], opts)
		}
	case args[1] == "return" && len(args) == 5 && args[4] == "--repair":
		if via != "" || !a.isAdmin(actor) {
			return fail(errors.New("return --repair requires direct admin access on the source"))
		}
		m, err = a.provisioner.RepairSparseReturn(ctx, inst.Name, args[3])
	case args[1] == "return" && len(args) == 4:
		job, lookupErr := a.store.PreCopyByID(ctx, args[3])
		if lookupErr != nil || job.ID == "" || job.InstanceID != inst.ID || !job.Sparse {
			return fail(errors.New("no matching sparse cutover"))
		}
		if via != "" || !a.isAdmin(actor) {
			if err := checkCoordinator(job, via, actor.UserLogin); err != nil {
				return fail(err)
			}
		}
		m, err = a.provisioner.ReturnSparseMigration(ctx, inst.Name, args[3])
	case args[1] == "complete" && len(args) == 4:
		m, err = a.provisioner.FinishMigration(ctx, args[2], args[3], false)
	case args[1] == "discard-target":
		if via != "" || ctx.Value(localMigrationKey{}) == true || !a.isAdmin(actor) {
			return fail(errors.New("discard-target requires direct admin access on the destination"))
		}
		if len(args) != 6 || args[5] != "--confirm-source-not-completed" {
			return fail(errors.New("usage: migration discard-target NAME TOKEN UUID --confirm-source-not-completed"))
		}
		proof, err := a.provisioner.DiscardMigrationTarget(ctx, inst.Name, args[3], args[4])
		if err != nil {
			return fail(err)
		}
		return jsonResult(proof)
	case args[1] == "confirm-series" && len(args) == 6:
		if via == "" || inst.ID != args[5] {
			return fail(errors.New("backup series confirmation requires the importing peer and incarnation"))
		}
		binding, err := offsite.BindingFor(ctx, inst.Name)
		if err != nil {
			return fail(err)
		}
		if err := a.store.ConfirmBackupSeries(ctx, inst.ID, args[4], args[3], via, binding); err != nil {
			return fail(err)
		}
		return jsonResult(struct{}{})
	case args[1] == "status" && len(args) == 3:
		m, err = a.provisioner.MigrationStatus(ctx, args[2])
	case args[1] == "receipt" && (len(args) == 3 || len(args) == 4):
		receipt, receiptErr := a.store.GetImportReceipt(ctx, inst.ID)
		if receiptErr != nil {
			return fail(receiptErr)
		}
		if len(args) == 4 && args[3] != receipt.Token {
			return fail(errors.New("migration receipt token mismatch"))
		}
		return jsonResult(receipt)
	case args[1] == "cancel-precopy":
		if via != "" || !a.isAdmin(actor) {
			return fail(errors.New("cancel-precopy requires direct admin access on the source"))
		}
		if len(args) != 4 || args[3] == "" {
			return fail(errors.New("usage: migration cancel-precopy NAME JOB_ID"))
		}
		job, err := a.store.PreCopy(ctx, inst.ID)
		if err != nil {
			return fail(err)
		}
		if job.ID != args[3] {
			return fail(errors.New("no matching active pre-copy job"))
		}
		job, err = a.provisioner.AdvancePreCopy(ctx, inst, "pre-abort", job, nil)
		if err != nil {
			return fail(err)
		}
		if err := a.store.RecordEvent(context.WithoutCancel(ctx), model.InstanceEvent{
			InstanceID: inst.ID, CreatedAt: time.Now().UTC(), Type: "migration-cancel-precopy",
			Message: fmt.Sprintf("source admin %s cancelled pre-copy; remote cleanup pending", actor.UserLogin),
		}); err != nil {
			return fail(fmt.Errorf("pre-copy cancelled but recording audit event failed: %w", err))
		}
		return jsonResult(job)
	case args[1] == "abort" && len(args) == 5 && args[4] == "--confirm-destination-destroyed":
		if !a.isAdmin(actor) {
			return fail(fmt.Errorf("migration recovery requires admin access"))
		}
		m, err = a.provisioner.FinishMigration(ctx, args[2], args[3], true)
	default:
		return fail(fmt.Errorf("invalid migration command; abort requires admin and --confirm-destination-destroyed (including all imported identity copies)"))
	}
	if err != nil {
		return fail(err)
	}
	if args[1] == "prepare" || args[1] == "status" && m.Phase == "completed" {
		return jsonResult(struct {
			model.Migration
			BackupSeriesID string `json:"backup_series_id"`
		}{m, inst.BackupSeries()})
	}
	return jsonResult(m)
}
