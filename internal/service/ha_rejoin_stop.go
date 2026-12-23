package service

import (
	"context"
	"errors"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"srv/internal/model"
)

// Called under the instance lock for an isolated probe or reservation. Never
// replay a stop RPC against a PID from another boot.
func (a *App) finishHARejoinStop(ctx context.Context, inst model.Instance) (model.Instance, error) {
	if !a.haMaintenance || inst.KindName() != model.KindVM || inst.State != model.StateStopping || inst.StopSaveState || inst.ID == "" || inst.StartRequestID == "" {
		return inst, errors.New("expected an interrupted ordinary VM stop in HA maintenance")
	}
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return inst, err
	}
	current, err := uuid.Parse(strings.TrimSpace(string(boot)))
	if err != nil || current == uuid.Nil {
		return inst, errors.New("cannot identify current boot")
	}
	previous, err := uuid.Parse(inst.StartBootID)
	if err != nil || previous == uuid.Nil || previous.String() != inst.StartBootID || previous == current {
		return inst, errors.New("previous boot required for HA stop recovery")
	}
	if err := a.provisioner.CleanupHARejoinStop(ctx, inst); err != nil {
		return inst, err
	}
	stopped := inst
	stopped.State, stopped.FirecrackerPID, stopped.LastError = model.StateStopped, 0, ""
	stopped.UpdatedAt = time.Now().UTC()
	if err := a.store.UpdateInstanceRuntime(ctx, inst, stopped); err != nil {
		return inst, err
	}
	return stopped, nil
}
