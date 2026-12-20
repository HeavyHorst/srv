package provision

import (
	"bytes"
	"context"
	"io"
	"os"
	"strings"
	"testing"

	"srv/internal/model"
	"srv/internal/vmrunner"
)

type liveOffsiteRunner struct{ cleanupRunner }

func (liveOffsiteRunner) ResolveInstanceStart(context.Context, vmrunner.StartResultRequest) (vmrunner.StartResponse, error) {
	return vmrunner.StartResponse{Outcome: vmrunner.StartRunning, PID: os.Getpid()}, nil
}

func TestPreCopyAllowsOffsiteCaptureNotRestore(t *testing.T) {
	ctx := t.Context()
	p, _ := volumeBackupFixture(t)
	p.vmRunner = liveOffsiteRunner{p.vmRunner.(cleanupRunner)}
	vm, err := p.store.GetInstance(ctx, "demo")
	if err != nil {
		t.Fatal(err)
	}
	vm.State, vm.FirecrackerPID, vm.RootFSSizeBytes = model.StateReady, os.Getpid(), 512
	vm.StartRequestID = "boot"
	if err := p.store.UpdateInstance(ctx, vm); err != nil {
		t.Fatal(err)
	}
	j, err := p.AdvancePreCopy(ctx, vm, "pre-create", model.PreCopy{InstanceID: vm.ID, Target: "other"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var image bytes.Buffer
	metadata, err := p.CaptureOffsite(ctx, vm.Name, nil, func(_ string, _ int64, _ bool, stream func(context.Context, io.Writer) error) error {
		return stream(ctx, &image)
	})
	if err != nil || image.String() != strings.Repeat("R", 512) {
		t.Fatalf("live capture: %d bytes, %v", image.Len(), err)
	}
	vm.State, vm.FirecrackerPID = model.StateStopped, 0
	if err := p.store.UpdateInstance(ctx, vm); err != nil {
		t.Fatal(err)
	}
	if _, err := p.RestoreOffsite(ctx, model.Actor{}, vm.Name, "", metadata, func(string, int64, io.Writer) error {
		t.Fatal("restore started during pre-copy")
		return nil
	}); err == nil || !strings.Contains(err.Error(), "restore refuses to replace existing instance") {
		t.Fatalf("restore fence: %v", err)
	}
	if err := p.store.PutMigration(ctx, model.Migration{InstanceID: vm.ID, Token: j.ID, Target: j.Target, Phase: "prepared"}); err != nil {
		t.Fatal(err)
	}
	if _, err := p.CaptureOffsite(ctx, vm.Name, nil, nil); err == nil || !strings.Contains(err.Error(), "prepared") {
		t.Fatalf("cutover fence: %v", err)
	}
}
