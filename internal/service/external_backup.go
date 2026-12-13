package service

import (
	"context"
	"fmt"
	"io"
	"time"

	gssh "github.com/gliderlabs/ssh"

	"srv/internal/hostbackup"
	"srv/internal/model"
)

func (a *App) externalBackup(sess gssh.Session, actor model.Actor, args []string, lease *commandGateLease) error {
	if err := rejectPTY(sess, "external-backup"); err != nil {
		return err
	}
	if len(args) < 4 || args[0] != "restore-vm" {
		// run calls snapshot create back on this host. Holding our lease
		// would make the snapshot wait for its own caller.
		lease.Release()
		return hostbackup.Remote(sess.Context(), args, sess, sess.Stderr())
	}
	opts, err := parseImportOptions(append([]string{"import"}, args[4:]...))
	if err != nil {
		return err
	}
	opts.RestoreVM = args[3]
	unlock := a.lockInstance(opts.RestoreVM)
	defer func() { unlock(); a.syncManagedGatewaysBestEffort() }()
	if existing, found, err := a.store.FindInstance(sess.Context(), opts.RestoreVM); err != nil {
		return err
	} else if found && existing.State != model.StateDeleted {
		return fmt.Errorf("restore refuses to replace existing instance %q", opts.RestoreVM)
	}
	ctx, cancel := context.WithCancel(sess.Context())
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
	_, err = fmt.Fprintf(sess, "restored: %s\nstate: %s\n", inst.Name, inst.State)
	return err
}
