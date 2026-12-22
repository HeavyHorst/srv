package provision

import (
	"context"
	"errors"
	"io"
	"os"
	"testing"
	"time"

	"srv/internal/model"
	"srv/internal/store"
	"srv/internal/vmrunner"
)

type returnRunner struct {
	*bootReportRunner
	p       *Provisioner
	drained bool
	fail    bool
	busy    bool
	unknown bool
}

func (r *returnRunner) VerifyInstanceIdle(context.Context, string) error {
	if r.busy {
		return errors.New("runtime still occupied")
	}
	return nil
}

func (r *returnRunner) ResolveInstanceStart(ctx context.Context, q vmrunner.StartResultRequest) (vmrunner.StartResponse, error) {
	if r.unknown {
		return vmrunner.StartResponse{Outcome: vmrunner.StartUnknown}, nil
	}
	return r.bootReportRunner.ResolveInstanceStart(ctx, q)
}

func (r *returnRunner) MigrationDisk(ctx context.Context, q vmrunner.MigrationDiskRequest, _ io.Reader, _ io.Writer) (vmrunner.MigrationDiskResult, error) {
	m, err := r.p.store.GetMigration(ctx, q.InstanceID)
	if err != nil || m.Phase != "returning" || m.Token != q.Token || q.Action != "cleanup" || !q.PackedCleanup || r.running {
		return vmrunner.MigrationDiskResult{}, errors.New("unsafe pack cleanup")
	}
	r.drained = true
	return vmrunner.MigrationDiskResult{}, nil
}

func (r *returnRunner) StartInstanceVM(ctx context.Context, req vmrunner.StartRequest) (vmrunner.StartResponse, error) {
	i, err := r.p.store.GetInstance(ctx, req.Name)
	if err != nil || i.StartRequestID != req.RequestID || !req.DiscardState || !r.drained || r.p.liveMigrationFence(ctx, i) == nil {
		return vmrunner.StartResponse{}, errors.New("unfenced or unjournaled return")
	}
	if r.fail {
		r.starts = append(r.starts, req)
		return vmrunner.StartResponse{Outcome: vmrunner.StartAbsent}, nil
	}
	return r.bootReportRunner.StartInstanceVM(ctx, req)
}

func sparseReturnFixture(t *testing.T, phase string) (*Provisioner, *returnRunner, model.PreCopy, model.Instance) {
	t.Helper()
	ctx := t.Context()
	p, runner, _, _ := hostGuestTestProvisioner(t, "guest")
	i, err := p.Create(ctx, "guest", model.Actor{UserLogin: "owner"}, CreateOptions{
		Kind: model.KindVM, GuestNetwork: model.GuestNetworkHost, MemoryMiB: 128, RootFSSizeBytes: 32 << 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	j := model.PreCopy{ID: "job", Name: i.Name, InstanceID: i.ID, StartID: i.StartRequestID, Target: "peer",
		Confirmed: "parent", Retired: "older", Generation: 2, Sparse: true, DiskSets: true, Storage: "fast"}
	plan, err := p.migrationPlan(i, j)
	if err != nil || plan == nil {
		t.Fatalf("migration plan: %v, %v", plan, err)
	}
	j.Inventory = plan.Identity()
	if err := p.store.SavePreCopy(ctx, j); err != nil {
		t.Fatal(err)
	}
	m := model.Migration{InstanceID: i.ID, Token: j.ID, Target: j.Target, Phase: "stopping", WasRunning: true}
	if err := p.store.PutMigration(ctx, m); err != nil {
		t.Fatal(err)
	}
	if phase != "stopping" {
		i, err = p.StopWithOptions(ctx, i.Name, StopOptions{migrationToken: j.ID})
		if err != nil {
			t.Fatal(err)
		}
		if err := p.store.TransitionMigration(ctx, i.ID, j.ID, "stopping", phase); err != nil {
			t.Fatal(err)
		}
	}
	r := &returnRunner{bootReportRunner: runner, p: p}
	p.vmRunner = r
	return p, r, j, i
}

func TestReturnSparseMigration(t *testing.T) {
	ctx := t.Context()
	p, r, j, i := sparseReturnFixture(t, "sealed")
	if _, err := p.ReturnSparseMigration(ctx, i.Name, "stale"); err == nil {
		t.Fatal("stale token accepted")
	}
	if err := os.Rename(i.KernelPath, i.KernelPath+".away"); err != nil {
		t.Fatal(err)
	}
	if m, err := p.ReturnSparseMigration(ctx, i.Name, j.ID); err == nil || m.Phase != "returning" || len(r.starts) != 1 {
		t.Fatalf("missing kernel: %+v, %v", m, err)
	}
	if err := os.Rename(i.KernelPath+".away", i.KernelPath); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Start(ctx, i.Name); err == nil || p.store.TransitionMigration(ctx, i.ID, j.ID, "sealed", "released") == nil {
		t.Fatal("returning allowed ordinary start or release")
	}
	for range 2 {
		m, err := p.ReturnSparseMigration(ctx, i.Name, j.ID)
		if err != nil || m.Phase != "aborted" || m.ReturnOutcome != "restarted locally" || len(r.starts) != 2 || len(r.stops) != 1 || r.starts[1].RequestID == j.StartID {
			t.Fatalf("return: %+v, %v; starts=%d stops=%d", m, err, len(r.starts), len(r.stops))
		}
	}
	if got, err := p.store.PreCopyByID(ctx, j.ID); err != nil || !got.Aborting || got.Completed || got.Confirmed != j.Confirmed || got.Retired != j.Retired {
		t.Fatalf("cleanup: %+v, %v", got, err)
	}
}

func TestReturnSparseMigrationInterruptedStop(t *testing.T) {
	ctx := t.Context()
	p, r, j, i := sparseReturnFixture(t, "stopping")
	if _, err := p.Stop(ctx, i.Name); err == nil {
		t.Fatal("unbound stop allowed")
	}
	if m, err := p.ReturnSparseMigration(ctx, i.Name, j.ID); err != nil || m.Phase != "aborted" || m.ReturnOutcome != "aborted without stopping" || len(r.starts) != 1 || len(r.stops) != 0 {
		t.Fatalf("untouched guest: %+v, %v", m, err)
	}
	p, r, j, i = sparseReturnFixture(t, "stopping")
	i.State = model.StateStopping
	if err := p.store.UpdateInstance(ctx, i); err != nil {
		t.Fatal(err)
	}
	if _, err := p.ReconcileInstance(ctx, i.Name); err == nil || len(r.stops) != 0 {
		t.Fatal("sweep retried an uncertain stop")
	}
	if _, err := p.ReturnSparseMigration(ctx, i.Name, j.ID); err == nil || len(r.starts) != 1 || len(r.stops) != 0 {
		t.Fatal("acted on uncertain stop")
	}
	r.running = false // Runner completed the existing stop but the reply was lost.
	if m, err := p.ReturnSparseMigration(ctx, i.Name, j.ID); err != nil || m.Phase != "aborted" || len(r.starts) != 2 || len(r.stops) != 0 {
		t.Fatalf("lost stop response: %+v, %v", m, err)
	}
}

func TestReturnSparseMigrationRecovery(t *testing.T) {
	ctx := t.Context()
	p, r, j, i := sparseReturnFixture(t, "returning")
	// Crash after dispatch but before recording the running PID.
	i.StartRequestID, i.State = migrationReturnID(j), model.StateProvisioning
	if err := p.store.UpdateInstance(ctx, i); err != nil {
		t.Fatal(err)
	}
	if _, err := r.bootReportRunner.StartInstanceVM(ctx, vmrunner.StartRequest{Bootstrap: guestBootstrap{BootNonce: i.StartRequestID}}); err != nil {
		t.Fatal(err)
	}
	if m, err := p.ReturnSparseMigration(ctx, i.Name, j.ID); err != nil || m.Phase != "aborted" || len(r.starts) != 2 || r.drained {
		t.Fatalf("lost boot response: %+v, %v", m, err)
	}
}

func TestRepairSparseReturn(t *testing.T) {
	ctx := t.Context()
	p, r, j, i := sparseReturnFixture(t, "returning")
	if _, err := p.RepairSparseReturn(ctx, i.Name, j.ID); err == nil || len(r.starts) != 1 {
		t.Fatal("repair consumed an unattempted return")
	}
	r.fail = true
	if _, err := p.ReturnSparseMigration(ctx, i.Name, j.ID); err == nil || len(r.starts) != 2 {
		t.Fatal("expected failed return boot")
	}
	if err := p.store.SetVMPolicy(ctx, i.ID, store.VMPolicy{Restart: "always"}); err != nil {
		t.Fatal(err)
	}
	if err := p.store.QueueRestart(ctx, i.ID, false, time.Now()); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if m, err := p.RepairSparseReturn(ctx, i.Name, j.ID); err != nil || m.Phase != "aborted" {
			t.Fatalf("repair: %+v, %v", m, err)
		}
	}
	p.vmRunner = r.bootReportRunner // Normal start, not the special return path.
	if got, err := p.ReconcileInstance(ctx, i.Name); err != nil || got.State != model.StateStopped || len(r.starts) != 2 {
		t.Fatalf("unexpected restart: %+v, %v", got, err)
	}
	if got, err := p.Start(ctx, i.Name); err != nil || got.State != model.StateReady || got.StartRequestID == migrationReturnID(j) || len(r.starts) != 3 {
		t.Fatalf("manual start: %+v, %v", got, err)
	}
}

func TestRepairSparseReturnRequiresAbsence(t *testing.T) {
	ctx := t.Context()
	p, r, j, i := sparseReturnFixture(t, "returning")
	i.StartRequestID, i.State = migrationReturnID(j), model.StateProvisioning
	for _, reason := range []string{"running", "unknown", "busy", "live PID"} {
		r.running, r.unknown, r.busy = reason == "running", reason == "unknown", reason == "busy"
		if reason == "live PID" {
			i.FirecrackerPID = os.Getpid()
		}
		if err := p.store.UpdateInstance(ctx, i); err != nil {
			t.Fatal(err)
		}
		if _, err := p.RepairSparseReturn(ctx, i.Name, j.ID); !errors.Is(err, errStartUncertain) || p.liveMigrationFence(ctx, i) == nil || len(r.starts) != 1 {
			t.Fatalf("%s: repair error=%v starts=%d", reason, err, len(r.starts))
		}
	}
}

func TestReturnSparseMigrationFenced(t *testing.T) {
	for _, reason := range []string{"released", "inventory", "root", "running", "boot failed"} {
		t.Run(reason, func(t *testing.T) {
			ctx := t.Context()
			p, r, j, i := sparseReturnFixture(t, "sealed")
			starts := 1
			var err error
			switch reason {
			case "released":
				err = p.store.TransitionMigration(ctx, i.ID, j.ID, "sealed", "released")
			case "inventory":
				j.Inventory = "changed"
				err = p.store.SavePreCopy(ctx, j)
			case "root":
				err = os.Truncate(i.RootFSPath, 512)
			case "running":
				r.running = true
			case "boot failed":
				r.fail, starts = true, 2
			}
			if err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if _, err := p.ReturnSparseMigration(ctx, i.Name, j.ID); err == nil || p.liveMigrationFence(ctx, i) == nil || len(r.starts) != starts {
					t.Fatalf("return error=%v starts=%d", err, len(r.starts))
				}
			}
		})
	}
}
