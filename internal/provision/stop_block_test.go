package provision

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"srv/internal/model"
	"srv/internal/vmrunner"
)

type ramDeadlineRunner struct {
	orbLifecycleRunner
	remaining time.Duration
}

func (r *ramDeadlineRunner) StopInstanceVM(ctx context.Context, req vmrunner.StopRequest) error {
	deadline, _ := ctx.Deadline()
	r.remaining = time.Until(deadline)
	return r.orbLifecycleRunner.StopInstanceVM(ctx, req)
}

func TestBlockVolumeRAMSave(t *testing.T) {
	for kind, block := range map[string]vmrunner.BlockVolume{
		"raw":   {Token: "claim", Device: "db", SizeBytes: 512},
		"lv":    {Token: "claim", Storage: "fast", SizeBytes: 512},
		"data":  {Token: "claim", Storage: "fast", SizeBytes: 512},
		"cache": {Token: "claim", Storage: "fast", SizeBytes: 512},
	} {
		t.Run(kind, func(t *testing.T) {
			ctx := t.Context()
			p, dir := volumeFixture(t)
			p.vmRunner = panicVMRunner{t}
			inst, err := p.store.GetInstance(ctx, "demo")
			if err != nil {
				t.Fatal(err)
			}
			if block.Device == "" && kind != "data" {
				if err := p.store.UpdateRootFS(ctx, &inst, model.RootFSBinding{Pool: "thin", Token: uuid.NewString()}, "", inst.RootFSSizeBytes); err != nil {
					t.Fatal(err)
				}
			}
			inst.State, inst.FirecrackerPID = model.StateReady, os.Getpid()
			if err := p.store.UpdateInstance(ctx, inst); err != nil {
				t.Fatal(err)
			}
			writeVolumeFixture(t, dir, "volumes/db/attached", "")
			if err := writeBinding(filepath.Join(dir, "volumes/db"), block); err != nil {
				t.Fatal(err)
			}
			if block.Device == "" {
				runner := &ramDeadlineRunner{orbLifecycleRunner: orbLifecycleRunner{instancesDir: p.cfg.InstancesDir(), running: true}}
				p.vmRunner = runner
				opts := StopOptions{SaveState: kind != "cache", CacheState: kind == "cache"}
				got, err := p.StopWithOptions(ctx, inst.Name, opts)
				if err != nil || got.State != model.StateStopped || len(runner.stops) != 1 || runner.stops[0].SaveState != opts.SaveState || runner.stops[0].CacheState != opts.CacheState {
					t.Fatalf("LV RAM stop: %s, %+v, %v", got.State, runner.stops, err)
				}
				want := 10 * time.Minute
				if opts.CacheState {
					want = 9 * time.Minute
				}
				if runner.remaining > want || runner.remaining < want-time.Second {
					t.Fatalf("runner received %v, want %v", runner.remaining, want)
				}
				return
			}
			if _, err := p.StopWithOptions(ctx, inst.Name, StopOptions{SaveState: true}); err == nil || !strings.Contains(err.Error(), "attached block volume") {
				t.Fatalf("expected strict save rejection, got %v", err)
			}
			got, err := p.ReconcileInstance(ctx, inst.Name)
			if err != nil || got.GuestNetwork != model.GuestNetworkTailnet || got.State != inst.State || got.FirecrackerPID != inst.FirecrackerPID || !got.UpdatedAt.Equal(inst.UpdatedAt) {
				t.Fatalf("unexpected VM after reconciliation: %+v, %v", got, err)
			}
		})
	}
}
