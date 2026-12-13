package hostbackup

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"

	"srv/internal/storage"
)

const usage = `usage: srv backup
  run [--full-every 7] [--hook PATH] STATE_DIR DATA_DIR ADMIN_ALIAS VAULT_ALIAS
  status STATE_DIR
  store ARCHIVE
  list ARCHIVE
  verify ARCHIVE ID RECEIPT
  restore ARCHIVE ID RECEIPT NEW_TARGET
  export-vm ARCHIVE ID RECEIPT SCRATCH NAME > vm.tar.zst
  restore-test ARCHIVE ID RECEIPT SCRATCH
  maintain [--keep-daily 7 --keep-weekly 4 --keep-monthly 12] [--apply] ARCHIVE SCRATCH
  admin-source [run options] STATE_DIR DATA_DIR ADMIN_ALIAS VAULT_ALIAS
  admin-recovery ARCHIVE SCRATCH
  admin-maintenance [retention options] ARCHIVE SCRATCH`

// Run is a local administrative command. The daemon stays unprivileged and
// retains its existing SSH authorization and snapshot barrier.
func Run(ctx context.Context, args []string, in io.Reader, out io.Writer) error {
	if len(args) == 0 || args[0] == "--help" {
		fmt.Fprintln(out, usage)
		return nil
	}
	action := args[0]
	if strings.HasPrefix(action, "admin-") {
		var err error
		args, err = forcedCommand(args, strings.Fields(os.Getenv("SSH_ORIGINAL_COMMAND")))
		if err != nil {
			return err
		}
		action = args[0]
	}
	fs := flag.NewFlagSet(action, flag.ContinueOnError)
	var interval int
	var hook string
	var r retention
	var apply bool
	switch action {
	case "run":
		fs.IntVar(&interval, "full-every", 7, "generations per full backup")
		fs.StringVar(&hook, "hook", "", "absolute dump executable")
	case "maintain":
		fs.IntVar(&r.daily, "keep-daily", 7, "days")
		fs.IntVar(&r.weekly, "keep-weekly", 4, "ISO weeks")
		fs.IntVar(&r.monthly, "keep-monthly", 12, "months")
		fs.BoolVar(&apply, "apply", false, "test latest restore, then prune expired generations")
	}
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	a := fs.Args()
	n := map[string]int{"run": 4, "status": 1, "store": 1, "list": 1, "verify": 3, "restore": 4, "restore-test": 4, "export-vm": 5, "maintain": 2}[action]
	if n == 0 || len(a) != n || a[n-1] == "" {
		return errors.New(usage)
	}
	dir := a[0]
	lock, err := storage.OpenNoSymlinks(dir, unix.O_DIRECTORY|unix.O_RDONLY)
	if err != nil {
		return err
	}
	defer lock.Close()
	mode := unix.LOCK_SH
	if action == "run" || action == "store" || action == "maintain" || action == "restore" || action == "restore-test" || action == "export-vm" {
		mode = unix.LOCK_EX
	}
	if err := unix.Flock(int(lock.Fd()), mode|unix.LOCK_NB); err != nil {
		return fmt.Errorf("backup directory busy: %w", err)
	}
	switch action {
	case "run":
		return run(ctx, dir, a[1], a[2], a[3], hook, interval, out)
	case "status":
		var cp checkpoint
		if err := readJSON(filepath.Join(dir, "last.json"), &cp); err != nil {
			return err
		}
		fmt.Fprintln(out, cp.Host, cp.Last.ID, cp.Last.receipt())
		return nil
	case "store":
		return store(ctx, dir, in, out)
	case "list":
		all, err := inventory(dir)
		if err != nil {
			return err
		}
		for _, g := range all {
			fmt.Fprintf(out, "%s %s depth=%d parent=%s\n", g.ID, g.receipt(), g.Depth, g.Parent)
		}
		return nil
	case "maintain":
		return maintain(ctx, dir, a[1], r, apply, out)
	case "export-vm":
		if !alias.MatchString(a[4]) || a[3] == "" {
			return errors.New(usage)
		}
		return recoverBackup(ctx, dir, a[1], a[2], restoreTarget{path: a[3], vm: a[4], out: out})
	default:
		var target restoreTarget
		if action != "verify" {
			target.path = a[3]
			target.drill = action == "restore-test"
		}
		if err := recoverBackup(ctx, dir, a[1], a[2], target); err != nil {
			return err
		}
		fmt.Fprintln(out, action, "ok", a[1])
		return nil
	}
}
