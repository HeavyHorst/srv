package hostbackup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"

	"srv/internal/transfer"
)

// OpenSSH joins remote arguments with spaces. Validate the exact wire grammar
// both before invoking ssh and independently inside the forced command.
func role(args []string) (string, error) {
	if len(args) == 1 {
		switch args[0] {
		case "run", "status":
			return "source", nil
		case "list":
			return "recovery", nil
		case "maintain":
			return "maintenance", nil
		}
	}
	if slices.Equal(args, []string{"maintain", "--apply"}) {
		return "maintenance", nil
	}
	if len(args) >= 3 && validID(args[1]) && digest.MatchString(args[2]) {
		if len(args) == 3 && (args[0] == "verify" || args[0] == "restore-test") {
			return "recovery", nil
		}
		if len(args) == 4 && args[0] == "export-vm" && alias.MatchString(args[3]) {
			return "recovery", nil
		}
	}
	return "", errors.New("usage: external-backup run|status|list|verify ID RECEIPT|restore-test ID RECEIPT|export-vm ID RECEIPT NAME|restore-vm ID RECEIPT NAME [--pool POOL|--fixed-memory]|maintain [--apply]")
}

func forcedCommand(config, args []string) ([]string, error) {
	r, err := role(args)
	if err != nil {
		return nil, err
	}
	if config[0] != "admin-"+r {
		return nil, errors.New("backup action not allowed by this key")
	}
	fixed := config[1:]
	switch r {
	case "source":
		if len(fixed) < 4 {
			return nil, errors.New(usage)
		}
		if args[0] == "status" {
			return []string{"status", fixed[len(fixed)-4]}, nil
		}
		return append(args, fixed...), nil
	case "maintenance":
		if len(fixed) < 2 || slices.Contains(fixed, "--apply") {
			return nil, errors.New(usage)
		}
		return append(args, fixed...), nil
	default:
		if len(fixed) != 2 {
			return nil, errors.New(usage)
		}
		cmd := []string{args[0], fixed[0]}
		if args[0] == "list" {
			return cmd, nil
		}
		cmd = append(cmd, args[1:3]...)
		if args[0] != "verify" {
			cmd = append(cmd, fixed[1])
		}
		return append(cmd, args[3:]...), nil
	}
}

func Remote(ctx context.Context, args []string, out, stderr io.Writer) error {
	r, err := role(args)
	if err != nil {
		return err
	}
	key := map[string]string{"source": "SRV_BACKUP_SOURCE", "recovery": "SRV_BACKUP_RECOVERY", "maintenance": "SRV_BACKUP_MAINTENANCE"}[r]
	host := os.Getenv(key)
	if !alias.MatchString(host) {
		return fmt.Errorf("configure %s with a restricted SSH alias", key)
	}
	if args[0] == "export-vm" {
		// This suffix is internal to the authenticated recovery hop. Validate
		// the public command above before adding it for restore-vm only.
		if _, p := transfer.Identity(ctx); p == transfer.Restore {
			args = append(slices.Clip(args), "--restore")
		}
		out = transfer.Writer(ctx, out, transfer.Receive, "")
	}
	cmd := ssh(ctx, host, args...)
	cmd.Stdout, cmd.Stderr = out, stderr
	return cmd.Run()
}
