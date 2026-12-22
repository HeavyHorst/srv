package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"srv/internal/model"
)

func (a *App) cmdPolicy(ctx context.Context, actor model.Actor, args []string, format outputFormat) (commandResult, error) {
	usage := errors.New("usage: policy NAME [--restart always|on-failure|no] [--shutdown-timeout 1s..300s]")
	if len(args) < 2 {
		return cleanupError(usage)
	}
	unlock := a.lockInstance(args[1])
	defer unlock()
	inst, err := a.lookupVisibleInstance(ctx, actor, args[1])
	if err != nil {
		return missingInstanceResult("policy", args[1], err)
	}
	if inst.KindName() != model.KindVM || inst.State == model.StateDeleted || inst.State == model.StateDeleting {
		return cleanupError(errors.New("policy requires an existing VM"))
	}
	p, err := a.store.VMPolicy(ctx, inst.ID)
	if err != nil {
		return cleanupError(err)
	}
	seen := map[string]bool{}
	for i := 2; i < len(args); i++ {
		key, val, ok := strings.Cut(args[i], "=")
		if !ok {
			i++
			if i >= len(args) {
				return cleanupError(usage)
			}
			val = args[i]
		}
		if seen[key] || val == "" {
			return cleanupError(usage)
		}
		seen[key] = true
		switch key {
		case "--restart":
			p.Restart = val
			if val == "startup-only" {
				p.Restart = ""
			}
		case "--shutdown-timeout":
			d, err := time.ParseDuration(val)
			if err != nil || d < time.Second || d > 300*time.Second || d%time.Second != 0 {
				return cleanupError(usage)
			}
			p.ShutdownSeconds = int(d / time.Second)
		default:
			return cleanupError(usage)
		}
	}
	if len(seen) > 0 {
		if err := a.store.CheckHAFence(ctx, inst.Name); err != nil {
			return cleanupError(err)
		}
		if err := a.store.SetVMPolicy(ctx, inst.ID, p); err != nil {
			return cleanupError(err)
		}
		p, err = a.store.VMPolicy(ctx, inst.ID)
		if err != nil {
			return cleanupError(err)
		}
	}
	if p.Restart == "" {
		p.Restart = "startup-only"
	}
	if p.ShutdownSeconds == 0 {
		p.ShutdownSeconds = 10
	}
	if format == outputFormatJSON {
		return jsonResult(p)
	}
	text := fmt.Sprintf("restart: %s\nshutdown-timeout: %ds\n", p.Restart, p.ShutdownSeconds)
	if p.RestartDue != 0 {
		text += "restart-due: " + time.Unix(p.RestartDue, 0).UTC().Format(time.RFC3339) + "\n"
	}
	return commandResult{stdout: text}, nil
}
