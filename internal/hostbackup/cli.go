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

	"srv/internal/offsite"
	"srv/internal/storage"
	"srv/internal/transfer"
)

const usage = `usage: srv backup
  run [--automatic] [--full-every 7] [--hook PATH] STATE_DIR DATA_DIR ADMIN_ALIAS VAULT_ALIAS_OR_ARCHIVE
  status STATE_DIR
  store DIRECTORY
  import-bundle STORE_JSON BUNDLE MANIFEST
  prune-orphans STORE_JSON
  list ARCHIVE
  verify ARCHIVE ID RECEIPT
  restore ARCHIVE ID RECEIPT NEW_TARGET
  export-vm ARCHIVE ID RECEIPT SCRATCH NAME > vm.tar.zst
  restore-test ARCHIVE ID RECEIPT SCRATCH
  maintain [--automatic] [--keep-daily 7 --keep-weekly 4 --keep-monthly 12] [--apply] ARCHIVE SCRATCH
  admin-source [run options] STATE_DIR DATA_DIR ADMIN_ALIAS VAULT_ALIAS_OR_ARCHIVE
  admin-recovery ARCHIVE SCRATCH
  admin-maintenance [retention options] ARCHIVE SCRATCH
ARCHIVE is an absolute directory or private store JSON file.`

// Run is a local administrative command. The daemon stays unprivileged and
// retains its existing SSH authorization and snapshot barrier.
func Run(ctx context.Context, args []string, in io.Reader, out io.Writer) error {
	if len(args) == 0 || args[0] == "--help" {
		fmt.Fprintln(out, usage)
		return nil
	}
	var err error
	action := args[0]
	forced := strings.HasPrefix(action, "admin-")
	if forced {
		request := strings.Fields(os.Getenv("SSH_ORIGINAL_COMMAND"))
		if len(request) == 5 && request[0] == "export-vm" && request[4] == "--restore" {
			request = request[:4]
			ctx = transfer.WithPriority(ctx, transfer.Restore)
		}
		args, err = forcedCommand(args, request)
		if err != nil {
			return err
		}
		action = args[0]
	}
	if action != "status" {
		ctx, err = transfer.StandaloneContext(ctx)
		if err != nil {
			return err
		}
	}
	if forced && action == "export-vm" {
		out = transfer.Writer(ctx, out, transfer.Send, "")
	}
	fs := flag.NewFlagSet(action, flag.ContinueOnError)
	var automatic bool
	if action == "store" {
		// The vault key fixes the directory. Only a scheduled upload can
		// lower its priority; legacy clients send just "store".
		automatic = os.Getenv("SSH_ORIGINAL_COMMAND") == "store --automatic"
	}
	if action == "run" || action == "maintain" {
		fs.BoolVar(&automatic, "automatic", false, "use scheduled backup priority")
	}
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
	if action == "restore" {
		ctx = transfer.WithPriority(ctx, transfer.Restore)
	} else if automatic {
		ctx = transfer.WithPriority(ctx, transfer.Backup)
	}
	a := fs.Args()
	n := map[string]int{"run": 4, "status": 1, "store": 1, "list": 1, "verify": 3, "restore": 4, "restore-test": 4, "export-vm": 5, "maintain": 2, "import-bundle": 3, "prune-orphans": 1}[action]
	if n == 0 || len(a) != n || a[n-1] == "" {
		return errors.New(usage)
	}
	dir := a[0]
	if action == "import-bundle" {
		return importBundle(ctx, dir, a[1], a[2], out)
	}
	if action != "run" && action != "status" && action != "store" {
		st, err := os.Lstat(dir)
		if err != nil {
			return err
		}
		if !st.IsDir() {
			s, err := openArchive(dir)
			if err != nil {
				return err
			}
			return s.WithHost(ctx, false, func(store *offsite.HostArchive) error {
				return (archive{store: store}).command(ctx, action, a, r, apply, out)
			})
		}
	}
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
		if err := cp.Last.validateInventory(cp.Last.ID); err != nil {
			return err
		}
		fmt.Fprintln(out, cp.Host, cp.Last.ID, cp.Last.receipt())
		return nil
	}
	if _, err := os.Lstat(filepath.Join(dir, "srv-store-v1")); !errors.Is(err, os.ErrNotExist) {
		return errors.New("use a private JSON file for an object store")
	}
	if action == "store" {
		return store(ctx, dir, in, out)
	}
	return (archive{dir: dir}).command(ctx, action, a, r, apply, out)
}

func (ar archive) command(ctx context.Context, action string, a []string, r retention, apply bool, out io.Writer) error {
	switch action {
	case "prune-orphans":
		if ar.store == nil {
			return errors.New("prune-orphans requires an object store")
		}
		all, err := ar.inventory()
		if err != nil {
			return err
		}
		return ar.prune(all, nil)
	case "list":
		all, err := ar.inventory()
		if err != nil {
			return err
		}
		for _, g := range all {
			fmt.Fprintf(out, "%s %s depth=%d parent=%s\n", g.ID, g.receipt(), g.Depth, g.Parent)
		}
		return nil
	case "maintain":
		return ar.maintain(ctx, a[1], r, apply, out)
	case "export-vm":
		if !alias.MatchString(a[4]) || a[3] == "" {
			return errors.New(usage)
		}
		return ar.recoverBackup(ctx, a[1], a[2], restoreTarget{path: a[3], vm: a[4], out: out})
	default:
		var target restoreTarget
		if action != "verify" {
			target.path = a[3]
			target.drill = action == "restore-test"
		}
		if err := ar.recoverBackup(ctx, a[1], a[2], target); err != nil {
			return err
		}
		fmt.Fprintln(out, action, "ok", a[1])
		return nil
	}
}
