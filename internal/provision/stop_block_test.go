package provision

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"srv/internal/model"
	"srv/internal/vmrunner"
)

func TestBlockVolumeStrictSaveLeavesVMRunning(t *testing.T) {
	for kind, block := range map[string]vmrunner.BlockVolume{
		"raw": {Token: "claim", Device: "db", SizeBytes: 512},
		"lv":  {Token: "claim", Storage: "fast", SizeBytes: 512},
	} {
		t.Run(kind, func(t *testing.T) {
			ctx := t.Context()
			p, dir := volumeFixture(t)
			p.vmRunner = panicVMRunner{t}
			inst, err := p.store.GetInstance(ctx, "demo")
			if err != nil {
				t.Fatal(err)
			}
			inst.State, inst.FirecrackerPID = model.StateReady, os.Getpid()
			if err := p.store.UpdateInstance(ctx, inst); err != nil {
				t.Fatal(err)
			}
			writeVolumeFixture(t, dir, "volumes/db/attached", "")
			if err := writeBinding(filepath.Join(dir, "volumes/db"), block); err != nil {
				t.Fatal(err)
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
