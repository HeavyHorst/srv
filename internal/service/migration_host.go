package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"srv/internal/front"
	"srv/internal/identity"
	"srv/internal/model"
)

func (a *App) startMigrations(ctx context.Context, publicKey string) (func(), error) {
	data, err := os.ReadFile(a.cfg.MigrationHostsFile)
	if err != nil {
		return nil, err
	}
	var hosts []front.Host
	if err := json.Unmarshal(data, &hosts); err != nil {
		return nil, err
	}
	local := front.Host{Name: a.cfg.Hostname, HostKey: publicKey, Address: a.cfg.ListenAddr}
	hosts = append(hosts, local)
	if err := front.ValidateHosts(hosts); err != nil {
		return nil, err
	}
	r := &front.Router{LocalHost: local.Name, Hosts: hosts, Transport: migrationTransport{a}, LocalInstance: a.lookupVisibleInstance}
	stop, err := r.StartSchedules(ctx, a.cfg.StateDir(), a.admitScheduledMigration, a.store.PreCopyByID)
	if err != nil {
		return nil, err
	}
	a.migrations = r
	return stop, nil
}

func (a *App) admitScheduledMigration(login string) error {
	if login == "" || identity.IsService(login) && !a.cfg.ProviderNodes.AllowsForwarded(login) {
		return errors.New("scheduled login no longer configured")
	}
	if ok, reason := a.authorize(model.Actor{UserLogin: login}, "migrate"); !ok {
		return errors.New(reason)
	}
	return nil
}

// Local steps use the same ownership checks and fences as SSH. Never dial
// ourselves, forward arbitrary commands, or take a target from user input.
type migrationTransport struct{ app *App }

// Only the in-process router can mark a local prepare as coordinated.
type localMigrationKey struct{}

func (t migrationTransport) Run(ctx context.Context, h front.Host, actor model.Actor, args []string, in io.Reader, out, stderr io.Writer) error {
	a := t.app
	if h.Name != a.cfg.Hostname {
		return (front.SSHTransport{Dial: a.migrationDial}).Run(ctx, h, actor, args, in, out, stderr)
	}
	req, err := parseCommandRequest(args)
	if err != nil {
		return err
	}
	switch req.args[0] {
	case "migration-disk":
		q, err := decodeMigrationDisk(req.args)
		if err != nil {
			return err
		}
		_, err = a.migrationDisk(ctx, actor, q, in, out)
		return err
	case "inspect", "migration":
		ctx = context.WithValue(ctx, localMigrationKey{}, true)
		result, err := a.dispatch(ctx, actor, req)
		if err != nil {
			return err
		}
		_, err = io.WriteString(out, result.stdout)
		return err
	default:
		return fmt.Errorf("unexpected migration command %q", req.args[0])
	}
}

// Migration sources may assert the importing user's identity only for the
// destination half of the protocol. In particular they cannot export a VM.
func incomingMigration(args []string) bool {
	if len(args) < 2 {
		return false
	}
	switch args[0] {
	case "--json":
		if len(args) == 7 && args[1] == "migration" && args[2] == "confirm-series" && args[4] != "" && args[5] != "" && args[6] != "" {
			return true
		}
		return args[1] == "import-placement" || len(args) == 5 && args[1] == "migration" && args[2] == "receipt" && args[4] != ""
	case "start":
		return len(args) == 4 && args[2] == "--migration-token" && args[3] != ""
	case "migration-disk":
		if args[1] == "import" || len(args) == 5 && args[1] == "check-storage" {
			return true
		}
		q, err := decodeMigrationDisk(args)
		if err != nil {
			return false
		}
		switch q.Action {
		case "index-check", "index-status", "index-confirmed", "index-refresh":
			return q.PreCopy && q.TargetIndex
		case "check", "reserve-cutover", "receive-probe", "base-present", "receive-base", "receive-disk", "drop-precopy", "stage-ready":
			return true
		}
	}
	return false
}
