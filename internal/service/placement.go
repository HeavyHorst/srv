package service

import (
	"context"
	"errors"
	"strconv"

	"srv/internal/model"
	"srv/internal/provision"
)

// Placement exposes suitability and remaining admission budgets, but no other
// users' instances or full admin-only host status. Arguments follow new.
func (a *App) cmdPlacement(ctx context.Context, actor model.Actor, args []string) (commandResult, error) {
	var owner string
	var remainingBytes int64
	var packed bool
	if len(args) > 0 && args[0] == "import-placement" {
		if len(args) >= 4 && args[len(args)-2] == "--artifact-owner" {
			owner = args[len(args)-1]
			args = args[:len(args)-2]
		}
		packed = len(args) >= 4 && args[len(args)-2] == "--pack-bytes"
		if len(args) < 4 || !packed && args[len(args)-2] != "--remaining-bytes" {
			return jsonResult(provision.Placement{Reason: "import placement requires --remaining-bytes"})
		}
		var err error
		remainingBytes, err = strconv.ParseInt(args[len(args)-1], 10, 64)
		if err != nil || remainingBytes < 0 {
			return jsonResult(provision.Placement{Reason: "invalid --remaining-bytes"})
		}
		args = args[:len(args)-2]
	}
	name, opts, integrations, err := parseNewArgs(args)
	if err != nil {
		return commandResult{stderr: err.Error() + "\n", exitCode: 2}, err
	}
	if args[0] == "import-placement" {
		if opts.Storage != "" {
			return jsonResult(provision.Placement{Reason: "import placement does not support --storage"})
		}
		unlock := a.lockInstance(name)
		defer unlock()
		if err := a.authorizeReplacement(ctx, actor, name, owner); err != nil {
			return jsonResult(provision.Placement{Reason: err.Error()})
		}
		if len(integrations) > 0 {
			return jsonResult(provision.Placement{Reason: "import placement does not support integrations"})
		}
		if packed {
			return jsonResult(a.provisioner.PackedPlacement(ctx, name, opts, remainingBytes))
		}
		return jsonResult(a.provisioner.ImportPlacement(ctx, name, opts, remainingBytes))
	}
	if opts.Storage != "" && !a.isAdmin(actor) {
		return commandFailure(1, errBlockAdmin)
	}
	if len(integrations) > 0 && !a.isAdmin(actor) {
		err := errors.New("new with --integration requires admin access")
		return commandResult{stderr: err.Error() + "\n", exitCode: 1}, err
	}
	if _, err := a.lookupIntegrationsByName(ctx, integrations); err != nil {
		return jsonResult(provision.Placement{Reason: err.Error()})
	}
	return jsonResult(a.provisioner.Placement(ctx, name, opts))
}
