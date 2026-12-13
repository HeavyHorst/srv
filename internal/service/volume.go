package service

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"srv/internal/format"
	"srv/internal/model"
)

func (a *App) cmdVolume(ctx context.Context, actor model.Actor, args []string, outFormat outputFormat) (commandResult, error) {
	var size int64
	switch {
	case len(args) == 3 && args[1] == "list":
	case len(args) == 4 && (args[1] == "attach" || args[1] == "detach" || args[1] == "backup" || args[1] == "restore"):
	case len(args) == 5 && args[1] == "delete" && args[4] == "--confirm":
	case len(args) == 6 && args[1] == "create" && args[4] == "--size":
		var err error
		size, err = format.ParseSize(args[5], format.MiB)
		if err != nil {
			return commandResult{stderr: err.Error() + "\n", exitCode: 2}, err
		}
	default:
		err := errors.New("usage: volume list NAME | volume create NAME ID --size SIZE | volume attach|detach|backup|restore NAME ID | volume delete NAME ID --confirm (permanently deletes the detached volume and its backup)")
		return commandResult{stderr: err.Error() + "\n", exitCode: 2}, err
	}
	action, name := args[1], args[2]
	unlock := a.lockInstance(name)
	defer unlock()
	inst, err := a.lookupVisibleInstance(ctx, actor, name)
	if err != nil {
		return missingInstanceResult("volume", name, err)
	}
	if inst.KindName() != model.KindVM || inst.State == model.StateDeleted {
		err := errors.New("volumes require an existing VM")
		return commandResult{stderr: err.Error() + "\n", exitCode: 1}, err
	}
	if action == "list" {
		volumes, err := a.provisioner.ListVolumes(name)
		if err != nil {
			return commandResult{stderr: fmt.Sprintf("volume list %s: %v\n", name, err), exitCode: 1}, err
		}
		if outFormat == outputFormatJSON {
			return jsonResult(volumes)
		}
		var out strings.Builder
		out.WriteString("ID\tSIZE\tATTACHED\tBACKUP\n")
		for _, v := range volumes {
			fmt.Fprintf(&out, "%s\t%s\t%t\t%t\n", v.ID, format.BinarySize(v.SizeBytes), v.Attached, v.Backup)
		}
		return commandResult{stdout: out.String()}, nil
	}
	id := args[3]
	if err := a.provisioner.ChangeVolume(ctx, name, action, id, size); err != nil {
		return commandResult{stderr: fmt.Sprintf("volume %s %s %s: %v\n", action, name, id, err), exitCode: 1}, err
	}
	if outFormat == outputFormatJSON {
		return jsonResult(map[string]string{"action": action, "name": name, "id": id})
	}
	return commandResult{stdout: fmt.Sprintf("volume %s: %s/%s\n", action, name, id)}, nil
}
