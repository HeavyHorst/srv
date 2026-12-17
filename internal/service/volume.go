package service

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"srv/internal/format"
	"srv/internal/model"
	"srv/internal/provision"
)

// VolumeInfo excludes the runner claim from JSON. Expose only its public metadata.
type volumeJSON struct {
	provision.VolumeInfo
	Storage string `json:"storage,omitempty"`
	Device  string `json:"device,omitempty"`
	FS      string `json:"fs,omitempty"`
}

const volumeTargetUsage = " [--volume-storage ID=POOL]... [--confirm-raw-overwrite]"

// A move supplies its ID positionally. Restore accepts repeated ID=POOL pairs
// and leaves memory policy options for the external import parser.
func parseVolumeTargets(args []string, moveID string) (map[string]string, []string, error) {
	storageFlag := "--volume-storage"
	if moveID != "" {
		storageFlag = "--storage"
	}
	var targets map[string]string
	var remaining []string
	var confirmed bool
	for i := 0; i < len(args); i++ {
		flag := args[i]
		switch flag {
		case "--confirm-raw-overwrite":
			if confirmed {
				return nil, nil, errors.New("duplicate --confirm-raw-overwrite")
			}
			confirmed = true
			continue
		case storageFlag:
			i++
			if i >= len(args) {
				return nil, nil, fmt.Errorf("%s requires a value", flag)
			}
		default:
			remaining = append(remaining, flag)
			continue
		}
		id, pool := moveID, args[i]
		if moveID == "" {
			id, pool, _ = strings.Cut(pool, "=")
		}
		if targets == nil {
			targets = make(map[string]string)
		} else if _, ok := targets[id]; ok {
			return nil, nil, fmt.Errorf("duplicate storage target for volume %q", id)
		}
		targets[id] = pool
	}
	raw, err := provision.ValidateVolumeTargets(targets)
	if err != nil {
		return nil, nil, err
	}
	if raw && !confirmed {
		return nil, nil, errors.New("raw storage requires --confirm-raw-overwrite")
	}
	if confirmed && !raw {
		return nil, nil, errors.New("--confirm-raw-overwrite requires a raw target")
	}
	return targets, remaining, nil
}

var volumeUsage = errors.New("usage: volume list NAME | volume create NAME ID [--size] SIZE [--storage POOL] [--fs ext4|xfs] [--backup snapshot|offline|exclude] | volume attach NAME ID [--device ALIAS [--backup offline|exclude]] | volume policy NAME ID --backup snapshot|offline|exclude|default | volume move NAME ID --storage POOL [--confirm-raw-overwrite] | volume grow NAME ID --size SIZE | volume detach|backup|restore NAME ID | volume delete NAME ID --confirm")

func parseVolumeArgs(args []string) (int64, provision.VolumeOptions, error) {
	var opts provision.VolumeOptions
	if len(args) == 3 && args[1] == "list" {
		return 0, opts, nil
	}
	if len(args) < 4 {
		return 0, opts, volumeUsage
	}
	action, id, rest := args[1], args[3], args[4:]
	var size string
	switch {
	case len(rest) == 0 && (action == "attach" || action == "detach" || action == "backup" || action == "restore"):
	case action == "delete" && len(rest) == 1 && rest[0] == "--confirm":
	case action == "move" && len(rest) >= 2 && id != "":
		targets, rest, err := parseVolumeTargets(rest, id)
		if err != nil {
			return 0, opts, err
		}
		if len(rest) != 0 || len(targets) != 1 {
			return 0, opts, volumeUsage
		}
		opts.Storage = targets[id]
	case action == "grow" && len(rest) == 2 && rest[0] == "--size":
		size = rest[1]
	case len(rest) > 0 && (action == "create" || action == "attach" || action == "policy"):
		if action == "create" && rest[0] != "" && !strings.HasPrefix(rest[0], "-") {
			size, rest = rest[0], rest[1:]
		}
		for len(rest) >= 2 {
			flag, value := rest[0], rest[1]
			rest = rest[2:]
			switch {
			case flag == "--backup" && opts.BackupPolicy == "" && (value == "snapshot" || value == "offline" || value == "exclude" || action == "policy" && value == "default"):
				opts.BackupPolicy = value
			case action == "attach" && flag == "--device" && opts.Device == "" && validIntegrationName.MatchString(value):
				opts.Device = value
			case action == "create" && flag == "--size" && size == "" && value != "":
				size = value
			case action == "create" && flag == "--storage" && opts.Storage == "" && validIntegrationName.MatchString(value):
				if value == "btrfs" {
					return 0, opts, errors.New("btrfs is reserved for images; omit --storage to create an image")
				}
				opts.Storage = value
			case action == "create" && flag == "--fs" && opts.FS == "" && (value == "ext4" || value == "xfs"):
				opts.FS = value
			default:
				return 0, opts, volumeUsage
			}
		}
		if len(rest) != 0 || action == "create" && size == "" || action == "attach" && opts.Device == "" {
			return 0, opts, volumeUsage
		}
	default:
		return 0, opts, volumeUsage
	}
	if action == "create" || action == "grow" {
		bytes, err := format.ParseSize(size, format.MiB)
		return bytes, opts, err
	}
	return 0, opts, nil
}

var errBlockAdmin = errors.New("changing a block volume, storage target or backup policy requires admin access")

// Call under the instance lock. An empty ID checks the entire VM, including
// detached volumes that migration cleanup could release.
func (a *App) checkVolumeAccess(actor model.Actor, name, id string) error {
	if a.isAdmin(actor) {
		return nil
	}
	volumes, err := a.provisioner.ListVolumes(name)
	if err != nil {
		return err
	}
	for _, v := range volumes {
		if (id == "" || v.ID == id) && v.Block.Token != "" {
			return errBlockAdmin
		}
	}
	return nil
}

// Leave the journal intact for RestoreBackupWithTargets to replay under the same lock.
func (a *App) checkRestoreAccess(actor model.Actor, name, backupID string) error {
	if a.isAdmin(actor) {
		return nil
	}
	needsAdmin, err := a.provisioner.RestoreNeedsAdmin(name, backupID)
	if err != nil {
		return err
	}
	if needsAdmin {
		return errBlockAdmin
	}
	return nil
}

func (a *App) cmdVolume(ctx context.Context, actor model.Actor, args []string, outFormat outputFormat) (commandResult, error) {
	size, opts, err := parseVolumeArgs(args)
	if err != nil {
		return commandFailure(2, err)
	}
	action, name := args[1], args[2]
	unlock := a.lockInstance(name)
	defer unlock()
	inst, err := a.lookupVisibleInstance(ctx, actor, name)
	if err != nil {
		return missingInstanceResult("volume", name, err)
	}
	if inst.KindName() != model.KindVM || inst.State == model.StateDeleted {
		return commandFailure(1, errors.New("volumes require an existing VM"))
	}
	if action == "list" {
		volumes, err := a.provisioner.ListVolumes(name)
		if err != nil {
			return commandResult{stderr: fmt.Sprintf("volume list %s: %v\n", name, err), exitCode: 1}, err
		}
		if outFormat == outputFormatJSON {
			result := make([]volumeJSON, 0, len(volumes))
			for _, v := range volumes {
				result = append(result, volumeJSON{VolumeInfo: v, Storage: v.Block.Storage, Device: v.Block.Device, FS: v.Block.FS})
			}
			return jsonResult(result)
		}
		var out strings.Builder
		out.WriteString("ID\tSIZE\tATTACHED\tBACKUP\tSTORAGE\tDEVICE\tFS\tPOLICY\n")
		for _, v := range volumes {
			policy := v.BackupPolicy
			if policy == "" {
				policy = "default"
			}
			fmt.Fprintf(&out, "%s\t%s\t%t\t%t\t%s\t%s\t%s\t%s\n", v.ID, format.BinarySize(v.SizeBytes), v.Attached, v.Backup, v.Block.Storage, v.Block.Device, v.Block.FS, policy)
		}
		return commandResult{stdout: out.String()}, nil
	}
	id := args[3]
	if opts.Storage != "" || opts.Device != "" || opts.BackupPolicy != "" || action == "grow" {
		if !a.isAdmin(actor) {
			return commandFailure(1, errBlockAdmin)
		}
	} else if action != "create" {
		if err := a.checkVolumeAccess(actor, name, id); err != nil {
			return commandFailure(1, err)
		}
	}
	if action == "move" {
		err = a.provisioner.ApplyVolumeTargets(ctx, name, map[string]string{id: opts.Storage})
	} else {
		err = a.provisioner.ChangeVolume(ctx, name, action, id, size, opts)
	}
	if err != nil {
		return commandResult{stderr: fmt.Sprintf("volume %s %s %s: %v\n", action, name, id, err), exitCode: 1}, err
	}
	if outFormat == outputFormatJSON {
		return jsonResult(map[string]string{"action": action, "name": name, "id": id})
	}
	return commandResult{stdout: fmt.Sprintf("volume %s: %s/%s\n", action, name, id)}, nil
}
