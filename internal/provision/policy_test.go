package provision

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"tailscale.com/client/tailscale/v2"

	"srv/internal/model"
	"srv/internal/store"
	"srv/internal/vmrunner"
)

type policyRunner struct{ orbLifecycleRunner }

func (r *policyRunner) StartInstanceVM(ctx context.Context, q vmrunner.StartRequest) (vmrunner.StartResponse, error) {
	if err := os.WriteFile(filepath.Join(r.instancesDir, q.Name, "serial.log"), []byte("Linux version 6.12\n"), 0600); err != nil {
		return vmrunner.StartResponse{}, err
	}
	return r.orbLifecycleRunner.StartInstanceVM(ctx, q)
}

func TestRestoreManagedExitPolicy(t *testing.T) {
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name                         string
		backoff, reboot, halt, start bool
	}{
		{name: "reserve before failed start", start: true},
		{name: "repeated crash", backoff: true},
		{name: "guest halt", halt: true},
		{name: "host reboot after drain", reboot: true, halt: true, start: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			p, _ := volumeFixture(t)
			p.vmRunner = &policyRunner{}
			p.networkHelper = noopNetworkHelper{}
			inst, err := p.store.GetInstance(ctx, "demo")
			if err != nil {
				t.Fatal(err)
			}
			if err := p.store.SetVMPolicy(ctx, inst.ID, store.VMPolicy{Restart: "on-failure"}); err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			if tc.backoff {
				if err := p.store.QueueRestart(ctx, inst.ID, false, now); err != nil {
					t.Fatal(err)
				}
				if ok, err := p.store.BeginRestart(ctx, inst.ID, now); err != nil || !ok {
					t.Fatalf("prior restart: %v %v", ok, err)
				}
			}
			inst.State, inst.FirecrackerPID = model.StateReady, 4321
			inst.StartRequestID, inst.StartBootID = "prior", strings.TrimSpace(string(boot))
			inst.TailnetNodeID, inst.TailscaleIP = "node-demo", "100.64.0.9"
			if tc.reboot {
				inst.StartBootID = "previous-boot"
			}
			if tc.halt {
				if err := os.WriteFile(inst.SerialLogPath, []byte("reboot: System halted\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err := p.store.UpdateInstance(ctx, inst); err != nil {
				t.Fatal(err)
			}
			// The missing rootfs rejects any attempted start before launch.
			err = p.RestoreInstance(ctx, inst.Name)
			if tc.start && !errors.Is(err, os.ErrNotExist) || !tc.start && err != nil {
				t.Fatalf("restore (want start %v): %v", tc.start, err)
			}
			policy, err := p.store.VMPolicy(ctx, inst.ID)
			if err != nil {
				t.Fatal(err)
			}
			if !tc.halt && policy.RestartDue < now.Unix()+30 {
				t.Fatalf("no restart reservation: %+v", policy)
			}
			if tc.backoff && policy.RestartDue != now.Unix()+30 {
				t.Fatalf("changed restart deadline: %+v", policy)
			}
		})
	}
}

func TestManagedExitPolicy(t *testing.T) {
	for _, tc := range []struct {
		policy        string
		halt, restart bool
	}{
		{"", false, false}, {"no", false, false}, {"on-failure", true, false}, {"on-failure", false, true}, {"always", true, true},
	} {
		t.Run(tc.policy, func(t *testing.T) {
			ctx := t.Context()
			p, dir := volumeFixture(t)
			inst, err := p.store.GetInstance(ctx, "demo")
			if err != nil {
				t.Fatal(err)
			}
			if err := p.store.SetVMPolicy(ctx, inst.ID, store.VMPolicy{Restart: tc.policy, ShutdownSeconds: 120}); err != nil {
				t.Fatal(err)
			}
			if err := p.ChangeVolume(ctx, inst.Name, "create", "db", 16<<20); err != nil {
				t.Fatal(err)
			}
			if _, err := p.Delete(ctx, "demo"); err == nil || !strings.Contains(err.Error(), "volumes") {
				t.Fatalf("missing volume fence: %v", err)
			}
			runner := &policyRunner{orbLifecycleRunner{instancesDir: filepath.Dir(dir)}}
			p.vmRunner = runner
			p.networkHelper = noopNetworkHelper{}
			p.log = slog.New(slog.NewTextHandler(io.Discard, nil))
			p.readHostMemoryBytes = func() (int64, error) { return 64 << 30, nil }
			p.tsClient = &tailscale.Client{}
			p.localClient = &readinessTestClient{}
			p.cfg.OutboundInterface = "eth0"
			inst.State = model.StateReady
			inst.FirecrackerPID = 4321
			inst.StartRequestID = "prior"
			inst.StartBootID = "boot"
			inst.TailnetNodeID = "node-demo"
			inst.TailscaleIP = "100.64.0.9"
			inst.TailscaleName = inst.Name
			inst.SocketPath = readinessTestSocket(t)
			inst.InitrdPath = ""
			for _, path := range []string{inst.KernelPath, inst.RootFSPath} {
				if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte("fixture"), 0644); err != nil {
					t.Fatal(err)
				}
			}
			if tc.halt {
				if err := os.WriteFile(inst.SerialLogPath, []byte("reboot: System halted\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err := p.store.UpdateInstance(ctx, inst); err != nil {
				t.Fatal(err)
			}
			// Inspection may discover the exit before the background pass.
			if i, err := p.ReconcileInstanceRuntime(ctx, inst.Name); err != nil || i.State != model.StateStopped {
				t.Fatalf("observe: %+v %v", i, err)
			}
			previous := listTailnetDevices
			t.Cleanup(func() { listTailnetDevices = previous })
			calls := 0
			listTailnetDevices = func(context.Context, *tailscale.Client) ([]tailscale.Device, error) {
				calls++
				if calls == 1 {
					return nil, nil
				}
				return []tailscale.Device{{NodeID: "node-demo", Hostname: "demo", Name: "demo.tailnet.ts.net", Addresses: []string{"100.64.0.10"}}}, nil
			}
			got, err := p.ReconcileInstance(ctx, inst.Name)
			if err != nil {
				t.Fatal(err)
			}
			if !tc.restart {
				if len(runner.starts) != 0 || got.State != model.StateStopped {
					t.Fatalf("unexpected start: %+v", got)
				}
				return
			}
			if len(runner.starts) != 1 || got.State != model.StateReady || runner.starts[0].ShutdownTimeoutSeconds != 120 || !slices.Equal(runner.starts[0].Volumes, []string{"db"}) {
				t.Fatalf("restart: %+v", runner.starts)
			}
			if n, err := p.store.RestartCounts(ctx); err != nil || n[inst.ID] != 1 {
				t.Fatalf("counts %v %v", n, err)
			}
			if _, err := p.Stop(ctx, inst.Name); err != nil {
				t.Fatal(err)
			}
			if ok, err := p.store.BeginRestart(ctx, inst.ID, time.Now().Add(time.Hour)); err != nil || ok {
				t.Fatalf("stop queued restart: %v %v", ok, err)
			}
			if err := p.store.QueueRestart(ctx, inst.ID, false, time.Now()); err != nil {
				t.Fatal(err)
			}
			if _, err := p.StopWithOptions(ctx, inst.Name, StopOptions{SaveState: true}); err == nil || !strings.Contains(err.Error(), "already stopped") {
				t.Fatalf("save stopped VM with queued retry: %v", err)
			}
			if _, err := p.Stop(ctx, inst.Name); err != nil {
				t.Fatal(err)
			}
			if policy, err := p.store.VMPolicy(ctx, inst.ID); err != nil || policy.RestartDue != 0 {
				t.Fatalf("stop left pending restart: %+v %v", policy, err)
			}
		})
	}
}
