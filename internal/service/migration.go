package service

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	gssh "github.com/gliderlabs/ssh"

	"srv/internal/front"
	"srv/internal/model"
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

func (a *App) sendMigration(sess gssh.Session, produce func(io.Writer) error) (int, error) {
	r := bufio.NewReader(io.LimitReader(sess, 16384))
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
		err := transport.SendMigration(sess.Context(), target, io.MultiReader(bytes.NewReader(key[:]), rd))
		rd.CloseWithError(err)
		done <- err
	}()
	err = produce(wr)
	wr.CloseWithError(err)
	if err = errors.Join(err, <-done); err != nil {
		return 1, err
	}
	return 0, nil
}

// handleMigrationDisk is reachable only after trusted-node forwarding checks.
// The frontend refuses this command from users; only migrate constructs it.
func (a *App) handleMigrationDisk(sess gssh.Session, actor model.Actor, args []string) (int, error) {
	if len(args) >= 2 && args[1] == "import" {
		return a.receiveMigration(sess, func(input gssh.Session) (int, error) {
			return a.handleImportSessionMode(input, actor, append([]string{"import"}, args[2:]...), true)
		})
	}
	if len(args) != 2 || len(args[1]) > 16384 {
		return 2, fmt.Errorf("invalid internal migration command")
	}
	data, err := base64.RawURLEncoding.DecodeString(args[1])
	var q vmrunner.MigrationDiskRequest
	if err != nil || json.Unmarshal(data, &q) != nil {
		return 2, fmt.Errorf("invalid migration request")
	}
	if err := rejectPTY(sess, "migration-disk"); err != nil {
		return 1, err
	}
	// Refuse an old relaying frontend before it stops the source.
	if q.Action == "check" && (!q.DirectBtrfs || a.migrationDial == nil) {
		return 1, errors.New("upgrade frontend and backend for direct Btrfs migration")
	}
	unlock := a.lockInstance(q.Name)
	defer unlock()
	if q.Action == "prepare" || q.Action == "send-probe" || q.Action == "send-base" || q.Action == "send-disk" || q.Action == "metadata" || q.Action == "cleanup" {
		if _, err := a.lookupVisibleInstance(sess.Context(), actor, q.Name); err != nil {
			return 1, err
		}
	} else if err := a.authorizeReplacement(sess.Context(), actor, q.Name, actor.UserLogin); err != nil {
		return 1, err
	}
	// A ticket alone proves the source reached this receiver. Neither runner
	// should touch a disk or require an idle VM during preflight.
	if q.Action == "send-probe" {
		return a.sendMigration(sess, func(io.Writer) error { return nil })
	}
	if q.Action == "receive-probe" {
		return a.receiveMigration(sess, func(gssh.Session) (int, error) { return 0, nil })
	}
	if q.Action == "metadata" {
		m, err := a.provisioner.MigrationStatus(sess.Context(), q.Name)
		if err != nil {
			return 1, err
		}
		if m.Phase != "prepared" || m.Token != q.Token || m.InstanceID != q.InstanceID {
			return 1, fmt.Errorf("migration token mismatch")
		}
		return a.sendMigration(sess, func(out io.Writer) error {
			_, err := a.provisioner.ExportNativeMetadata(sess.Context(), q.Name, out, q.Transfer)
			return err
		})
	}
	if q.Action == "receive-base" || q.Action == "receive-disk" {
		return a.receiveMigration(sess, func(input gssh.Session) (int, error) {
			_, err := a.provisioner.TransferMigrationDisk(sess.Context(), q, input, nil)
			if err != nil {
				return 1, err
			}
			return 0, nil
		})
	}
	if q.Action == "send-base" || q.Action == "send-disk" {
		return a.sendMigration(sess, func(out io.Writer) error {
			_, err := a.provisioner.TransferMigrationDisk(sess.Context(), q, nil, out)
			return err
		})
	}
	result, err := a.provisioner.TransferMigrationDisk(sess.Context(), q, nil, nil)
	if err != nil {
		return 1, err
	}
	if err = json.NewEncoder(sess).Encode(result); err != nil {
		return 1, err
	}
	return 0, nil
}

// cmdMigration takes the full command argv, including "migration". Responses
// are JSON regardless of output mode, for reconnect-safe frontend orchestration.
func (a *App) cmdMigration(ctx context.Context, actor model.Actor, args []string, _ outputFormat) (commandResult, error) {
	fail := func(err error) (commandResult, error) {
		return commandResult{stderr: err.Error() + "\n", exitCode: 1}, err
	}
	if len(args) < 3 {
		return fail(fmt.Errorf("usage: migration prepare NAME TARGET TOKEN | complete NAME TOKEN | status NAME | receipt NAME | abort NAME TOKEN --confirm-destination-destroyed"))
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
		opts, parseErr := parseImportOptions(append([]string{"import"}, policy...))
		if parseErr != nil {
			return fail(parseErr)
		}
		m, err = a.provisioner.PrepareMigration(ctx, args[2], args[3], args[4], opts)
	case args[1] == "complete" && len(args) == 4:
		m, err = a.provisioner.FinishMigration(ctx, args[2], args[3], false)
	case args[1] == "status" && len(args) == 3:
		m, err = a.provisioner.MigrationStatus(ctx, args[2])
	case args[1] == "receipt" && len(args) == 3:
		receipt, receiptErr := a.store.GetImportReceipt(ctx, inst.ID)
		if receiptErr != nil {
			return fail(receiptErr)
		}
		return jsonResult(receipt)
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
	return jsonResult(m)
}
