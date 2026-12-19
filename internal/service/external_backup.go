package service

import (
	"context"
	"fmt"
	"io"
	"time"

	gssh "github.com/gliderlabs/ssh"

	"srv/internal/hostbackup"
	"srv/internal/model"
	"srv/internal/transfer"
)

func (a *App) externalBackup(sess gssh.Session, actor model.Actor, args []string, lease *commandGateLease) error {
	if err := rejectPTY(sess, "external-backup"); err != nil {
		return err
	}
	ctx := a.transferContext(sess.Context())
	if len(args) < 4 || args[0] != "restore-vm" {
		// run calls snapshot create back on this host. Holding our lease
		// would make the snapshot wait for its own caller.
		lease.Release()
		var out io.Writer = sess
		if len(args) > 0 && args[0] == "export-vm" {
			out = transfer.Writer(ctx, out, transfer.Send, "")
		}
		return hostbackup.Remote(ctx, args, out, sess.Stderr())
	}
	targets, rest, err := parseVolumeTargets(args[4:], "")
	if err != nil {
		return err
	}
	opts, err := parseImportOptions(append([]string{"import"}, rest...))
	if err != nil {
		return err
	}
	opts.RestoreVM = args[3]
	unlock := a.lockInstance(opts.RestoreVM)
	defer a.syncManagedGatewaysBestEffort()
	defer unlock()
	if existing, found, err := a.store.FindInstance(sess.Context(), opts.RestoreVM); err != nil {
		return err
	} else if found && existing.State != model.StateDeleted {
		return fmt.Errorf("restore refuses to replace existing instance %q", opts.RestoreVM)
	}
	ctx, cancel := context.WithCancel(transfer.WithPriority(ctx, transfer.Restore))
	r, w := io.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.CloseWithError(hostbackup.Remote(ctx, []string{"export-vm", args[1], args[2], args[3]}, w, sess.Stderr()))
	}()
	defer func() { cancel(); r.Close(); <-done }()
	reporter := newImportProgressReporter(sess.Stderr(), 350*time.Millisecond)
	inst, _, err := a.provisioner.ImportInstanceWithOptions(ctx, actor, r, opts, reporter.Update)
	reporter.Close(err == nil)
	if err != nil {
		return fmt.Errorf("restore-vm: %w", err)
	}
	if err := a.applyRestoredVolumeTargets(ctx, inst, targets, "restore-vm: imported "+inst.Name, "restore-vm: restored "+inst.Name); err != nil {
		return err
	}
	_, err = fmt.Fprintf(sess, "restored: %s\nstate: %s\n", inst.Name, inst.State)
	return err
}

func (a *App) applyRestoredVolumeTargets(ctx context.Context, inst model.Instance, targets map[string]string, stateLabel, retryLabel string) error {
	if len(targets) == 0 {
		return nil
	}
	if inst.State != model.StateStopped {
		return fmt.Errorf("%s is not stopped; volume targets not applied", stateLabel)
	}
	if err := a.provisioner.ApplyVolumeTargets(ctx, inst.Name, targets); err != nil {
		return fmt.Errorf("%s stopped; retry remaining conversions with volume move: %w", retryLabel, err)
	}
	return nil
}
