//go:build srv_qemu_lifecycle && linux

package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"srv/internal/model"
	"srv/internal/provision"
	"srv/internal/storage"
	"srv/internal/store"
	"srv/internal/vmrunner"
)

func qemuOrbApp(t *testing.T) *App {
	t.Helper()
	cmdline, err := os.ReadFile("/proc/cmdline")
	if err != nil || !strings.Contains(string(cmdline), "srv.mode=life-wake") {
		t.Skip("requires the disposable QEMU Orb and vault hosts")
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	cfg := loadServiceTestConfig(t, map[string]string{"SRV_DATA_DIR": "/disk/data", "SRV_COLD_STORAGE_RETENTION": "0"})
	// life.sh already owns the TAP. Only acknowledge network setup/cleanup.
	cfg.OutboundInterface = "eth0"
	cfg.NetHelperSocketPath = serviceTestColdRunner(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/network/setup-v2" && r.URL.Path != "/network/cleanup-v2" {
			t.Errorf("unexpected network request: %s", r.URL.Path)
		}
		w.WriteHeader(http.StatusNoContent)
	})
	db, err := store.Open(cfg.DatabasePath())
	must(err)
	t.Cleanup(func() { must(db.Close()) })
	must(db.InterruptLifecycleRequests(t.Context()))
	return &App{cfg: cfg, store: db, log: slog.Default(), backendID: "qemu"}
}

func qemuOrbProof(t *testing.T, vm model.Instance, previous string) (string, string) {
	t.Helper()
	log, err := os.ReadFile(vm.SerialLogPath)
	if err != nil {
		t.Fatal(err)
	}
	matches := regexp.MustCompile(`orb-proof ([a-f0-9]{64}) ([a-f0-9-]{36})`).FindAllStringSubmatch(string(log), -1)
	if len(matches) == 0 || (previous != "" && !strings.Contains(string(log), "flushed "+previous)) {
		t.Fatalf("missing proof or shutdown flush: %s", log)
	}
	last := matches[len(matches)-1]
	if last[2] == previous {
		t.Fatal("expected a fresh boot")
	}
	return last[1], last[2]
}

func TestOrbSlowCacheStop(t *testing.T) {
	app := qemuOrbApp(t)
	ctx, db := t.Context(), app.store
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	start := func(mode string, offload bool) model.Instance {
		t.Helper()
		app.cfg.ExtraKernelArgs = "quiet " + mode
		app.cfg.ColdStorageAfterStop = offload
		var err error
		app.provisioner, err = provision.New(app.cfg, app.log, db)
		must(err)
		vm, err := app.provisioner.Start(ctx, "demo")
		must(err)
		return vm
	}
	stop := func(vm model.Instance, late bool) {
		t.Helper()
		actor := model.Actor{UserLogin: vm.CreatedByUser}
		id := uuid.NewString()
		args := []string{"stop", vm.Name, "--cache-state", "--expect", id, vm.ID, vm.CreatedAt.Format(time.RFC3339Nano), app.backendID, vm.ImageName()}
		before := time.Now()
		_, err := app.dispatch(ctx, actor, commandRequest{args: args, format: outputFormatJSON})
		elapsed := time.Since(before)
		check := func(phase, state string) {
			t.Helper()
			r, err := db.GetLifecycleRequest(ctx, id, actor.UserLogin)
			must(err)
			current, err := db.GetInstance(ctx, vm.Name)
			must(err)
			if r.Phase != phase || r.ExitCode != 0 || current.State != state || current.StartRequestID != vm.StartRequestID {
				t.Fatalf("unexpected stop receipt or instance: %+v %+v", r, current)
			}
		}
		if late {
			if err == nil || !strings.Contains(err.Error(), "process did not exit before timeout") || elapsed < 39*time.Second {
				t.Fatal("expected runner timeout", elapsed, err)
			}
			fmt.Println("ORB-STOP-TIMEOUT", id, elapsed)
			app.reconcileInstances(ctx)
			check("executing", model.StateStopping)
			// Leave the original journal untouched until life.sh restarts the runner.
			for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); {
				if _, err := os.Stat(fmt.Sprintf("/proc/%d", vm.FirecrackerPID)); os.IsNotExist(err) {
					return
				}
				time.Sleep(100 * time.Millisecond)
			}
			t.Fatal("guest did not exit after runner timeout")
		} else {
			must(err)
			if elapsed < 14*time.Second {
				t.Fatal("guest did not delay shutdown", elapsed)
			}
			fmt.Println("ORB-CACHE-FALLBACK", elapsed)
		}
		check("done", model.StateStopped)
	}
	vm := start("fallback", false)
	_, first := qemuOrbProof(t, vm, "")
	stop(vm, false)
	vm = start("seed late", true)
	digest, second := qemuOrbProof(t, vm, first)
	stop(vm, true)
	fmt.Println("ORB-EXITED", digest, second)
}

func TestOrbRestartedCacheStop(t *testing.T) {
	app := qemuOrbApp(t)
	ctx, db := t.Context(), app.store
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	app.cfg.ColdStorageAfterStop = true
	app.cfg.ExtraKernelArgs = "quiet verify"
	vm, err := db.GetInstance(ctx, "demo")
	must(err)
	_, previous := qemuOrbProof(t, vm, "")
	stop, pending, err := db.ExecutingOrbCacheStop(ctx, vm.Name, vm.StartRequestID, vm.StartBootID)
	if err != nil || !pending {
		t.Fatal("lost pending cache stop on restart", err)
	}
	runner := vmrunner.NewClient(app.cfg.VMRunnerSocketPath)
	absent := func() {
		t.Helper()
		result, err := runner.ResolveInstanceStart(ctx, vmrunner.StartResultRequest{Name: vm.Name, InstanceID: vm.ID, RequestID: vm.StartRequestID, HostBootID: vm.StartBootID})
		if err != nil || result.Outcome != vmrunner.StartAbsent {
			t.Fatal("expected proven absence", result, err)
		}
	}
	check := func(phase, state string) {
		t.Helper()
		r, err := db.GetLifecycleRequest(ctx, stop.ID, stop.Actor)
		must(err)
		current, err := db.GetInstance(ctx, vm.Name)
		must(err)
		if r.Phase != phase || r.ExitCode != 0 || current.State != state || current.StartRequestID != vm.StartRequestID {
			t.Fatalf("unexpected recovery: %+v %+v", r, current)
		}
	}
	// Close the dead runtime, then hide its receipt. The runner can still
	// attest absence, but its replacement receipt cannot prove this stop.
	app.provisioner, err = provision.New(app.cfg, app.log, db)
	must(err)
	absent()
	journal := filepath.Join(app.cfg.DataDir, "jailer", ".start-receipts", fmt.Sprintf("%x", sha256.Sum256([]byte(vm.Name))), fmt.Sprintf("%x.json", sha256.Sum256([]byte(vm.StartRequestID))))
	must(os.Rename(journal, journal+".saved"))
	absent()
	app.reconcileInstances(ctx)
	app.recoveryTransfers.Wait()
	check("executing", model.StateStopping)
	_, err = os.Stat(vm.RootFSPath)
	must(err)
	fmt.Println("ORB-NO-PROOF", stop.ID)
	must(os.Rename(journal+".saved", journal))

	// Delay real runner replies at two boundaries: the first valid proof and
	// the completed upload before the service can release its locks.
	socket := app.cfg.VMRunnerSocketPath
	uploaded, release := make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	defer resume()
	var delayProof, delayUpload sync.Once
	proxy := httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.Out.URL.Scheme, r.Out.URL.Host = "http", "runner"
		},
		Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		}},
		ModifyResponse: func(resp *http.Response) error {
			switch resp.Request.URL.Path {
			case "/vm/cache-stop-v1":
				if resp.StatusCode == http.StatusNoContent {
					delayProof.Do(func() {
						select {
						case <-resp.Request.Context().Done():
						case <-time.After(15 * time.Second):
							t.Error("sweep failed to cancel the proof RPC")
						}
					})
				}
			case "/vm/cold-disk-v1":
				data, err := io.ReadAll(resp.Body)
				resp.Body.Close()
				if err != nil {
					return err
				}
				resp.Body = io.NopCloser(bytes.NewReader(data))
				var status vmrunner.ColdStatus
				if json.Unmarshal(data, &status) == nil && status.Phase == "cold" {
					delayUpload.Do(func() { close(uploaded); <-release })
				}
			}
			return nil
		},
	}
	app.cfg.VMRunnerSocketPath = serviceTestColdRunner(t, proxy.ServeHTTP)
	app.provisioner, err = provision.New(app.cfg, app.log, db)
	must(err)
	before := time.Now()
	app.reconcileInstances(ctx)
	elapsed := time.Since(before)
	if elapsed < 9*time.Second || elapsed >= 15*time.Second {
		t.Fatal("unexpected proof timeout", elapsed)
	}
	check("executing", model.StateStopping)
	fmt.Println("ORB-PROOF-TIMEOUT", elapsed)

	// Fail only the last write, then race a manual start against the next sweep.
	fault, err := sql.Open("sqlite", app.cfg.DatabasePath())
	must(err)
	defer fault.Close()
	_, err = fault.ExecContext(ctx, `CREATE TRIGGER fail_done BEFORE UPDATE ON lifecycle_requests
		WHEN NEW.phase='done' BEGIN SELECT RAISE(ABORT, 'cannot persist stop receipt'); END`)
	must(err)
	app.reconcileInstances(ctx)
	app.recoveryTransfers.Wait()
	check("executing", model.StateStopped)
	_, err = fault.ExecContext(ctx, `DROP TRIGGER fail_done`)
	must(err)
	_, err = app.dispatch(ctx, model.Actor{UserLogin: stop.Actor}, commandRequest{args: []string{"start", vm.Name}})
	if !errors.Is(err, provision.ErrStartRejected) {
		t.Fatal("start bypassed pending stop", err)
	}
	check("executing", model.StateStopped)
	fmt.Println("ORB-START-BLOCKED", stop.ID)
	app.reconcileInstances(ctx)
	checkRecoveryLocks(t, app, vm, uploaded, resume)
	fmt.Println("ORB-LOCKS-VERIFIED", stop.ID)
	check("done", model.StateStopped)
	status, err := app.provisioner.ColdDisk(ctx, vm.Name, "status")
	must(err)
	if _, err := os.Stat(vm.RootFSPath); !os.IsNotExist(err) || status.Phase != "cold" || !status.Remote {
		t.Fatal("recovered stop left disk local", status, err)
	}
	fmt.Println("ORB-RECOVERED-COLD", stop.ID)
	vm, err = app.provisioner.Start(ctx, vm.Name)
	must(err)
	got, boot := qemuOrbProof(t, vm, previous)
	fmt.Println("ORB-RESTORED", got, boot)
	_, err = app.provisioner.Stop(ctx, vm.Name)
	must(err)
}

func TestOrbColdRetention(t *testing.T) {
	cmdline, err := os.ReadFile("/proc/cmdline")
	if err != nil || !strings.Contains(string(cmdline), "srv.mode=life-orb") {
		t.Skip("requires the disposable QEMU Orb host")
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx := t.Context()
	cfg := loadServiceTestConfig(t, map[string]string{"SRV_DATA_DIR": "/disk/data", "SRV_COLD_STORAGE_RETENTION": "1h"})
	db, err := store.Open(cfg.DatabasePath())
	must(err)
	defer db.Close()
	app := App{cfg: cfg, store: db, log: slog.Default()}
	app.provisioner, err = provision.New(cfg, app.log, db)
	must(err)
	vm, err := db.GetInstance(ctx, "demo")
	must(err)
	digest := func() string {
		f, err := os.Open(vm.RootFSPath)
		must(err)
		defer f.Close()
		h := sha256.New()
		_, err = io.Copy(h, f)
		must(err)
		return string(h.Sum(nil))
	}
	original := digest()
	since, err := db.StoppedSince(ctx, vm.ID)
	must(err)
	if since.IsZero() {
		t.Fatal("missing stop time")
	}
	due := since.Add(cfg.ColdStorageRetention)
	app.offloadExpiredDisks(ctx, due.Add(-time.Second))
	_, err = os.Stat(filepath.Join(cfg.InstancesDir(), vm.Name, "ram-state", "state.json"))
	must(err)
	for _, failure := range []string{"disconnect", "full"} {
		app.offloadExpiredDisks(ctx, due)
		status, err := app.provisioner.ColdDisk(ctx, vm.Name, "status")
		must(err)
		// An unacknowledged upload remains tracked until the next purge.
		if status.Phase != "hot" || !status.Remote || digest() != original {
			t.Fatal("local disk not preserved", status)
		}
		fmt.Println("HOT", failure)
		var next string
		_, err = fmt.Scanln(&next)
		must(err)
		if next != "continue" {
			t.Fatal(next)
		}
	}
	app.offloadExpiredDisks(ctx, due)
	status, err := app.provisioner.ColdDisk(ctx, vm.Name, "status")
	must(err)
	if status.Phase != "cold" || !status.Remote {
		t.Fatal(status)
	}
	for _, path := range []string{filepath.Dir(vm.RootFSPath), filepath.Join(cfg.InstancesDir(), vm.Name, "ram-state")} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatal("not evicted", path, err)
		}
	}
	fmt.Println("COLD-EVICTED")
}

// The next host boots exclusively from writable snapshots of this bundle.
func TestLifecycleSnapshot(t *testing.T) {
	cmdline, err := os.ReadFile("/proc/cmdline")
	mixed := strings.Contains(string(cmdline), "srv.mode=life-volumes")
	if err != nil || !mixed && !strings.Contains(string(cmdline), "srv.mode=life-a") {
		t.Skip("requires the disposable QEMU source host")
	}
	digest := func(path string) string {
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		h := sha256.New()
		if _, err := io.Copy(h, f); err != nil {
			t.Fatal(err)
		}
		return string(h.Sum(nil))
	}
	var rawDigest string
	if mixed {
		rawDigest = digest("/dev/vdb")
		if err := syscall.Setgroups(nil); err != nil {
			t.Fatal(err)
		}
		if err := syscall.Setgid(101); err != nil {
			t.Fatal(err)
		}
		if err := syscall.Setuid(102); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Open("/dev/vdb"); !os.IsPermission(err) {
			t.Fatalf("srv should not have direct RAW access: %v", err)
		}
	}
	cfg := loadServiceTestConfig(t, map[string]string{"SRV_DATA_DIR": "/disk/data"})
	db, err := store.Open(cfg.DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	p, err := provision.New(cfg, slog.Default(), db)
	if err != nil {
		t.Fatal(err)
	}
	app := App{cfg: cfg, store: db, provisioner: p}
	if mixed {
		before, err := os.ReadDir(cfg.SnapshotsDir())
		if err != nil {
			t.Fatal(err)
		}
		stopped, err := db.GetInstance(t.Context(), "demo")
		if err != nil {
			t.Fatal(err)
		}
		running := stopped
		running.State, running.FirecrackerPID = model.StateReady, os.Getpid()
		if err := db.UpdateInstance(t.Context(), running); err != nil {
			t.Fatal(err)
		}
		if _, err := app.createDataSnapshot(t.Context()); err == nil || !strings.Contains(err.Error(), `stop VM "demo"`) {
			t.Fatalf("expected running block VM rejection: %v", err)
		}
		if entries, err := os.ReadDir(cfg.SnapshotsDir()); err != nil || len(entries) != len(before) {
			t.Fatalf("rejected snapshot left entries: %v, %v", entries, err)
		}
		if err := db.UpdateInstance(t.Context(), stopped); err != nil {
			t.Fatal(err)
		}
	}
	snap, err := app.createDataSnapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !mixed {
		return
	}
	root := filepath.Join(snap.Path, "root")
	if err := storage.RequireReadonly(t.Context(), root); err != nil {
		t.Fatal(err)
	}
	source, err := snapshotUUID(t.Context(), cfg.DataDirAbs())
	if err != nil {
		t.Fatal(err)
	}
	id, err := storage.InspectSubvolume(t.Context(), root)
	if err != nil || id.ParentUUID != source {
		t.Fatalf("root parent must be live data UUID %s: %+v, %v", source, id, err)
	}
	volumes := filepath.Join(root, "instances", "demo", "volumes")
	if vols, err := provision.ReadVolumes(volumes); err != nil || len(vols) != 5 || vols[0].ID != "db" || vols[1].ID != "log" || vols[2].ID != "raw" || vols[3].ID != "raw-source" || vols[4].ID != "thin" {
		t.Fatalf("wrong captured inventory (scratch must be excluded): %+v: %v", vols, err)
	}
	for _, id := range []string{"db", "thin", "raw-source"} {
		var st syscall.Stat_t
		if err := syscall.Stat(filepath.Join(volumes, id, "data.img"), &st); err != nil || st.Gid != 101 || st.Mode&0777 != 0660 {
			t.Fatalf("%s: jailer requires group 101 and mode 0660: %+v %v", id, st, err)
		}
	}
	image := filepath.Join(volumes, "raw-source", "data.img")
	for path, uid := range map[string]uint32{cfg.DataDirAbs(): 0, root: 0, cfg.SnapshotsDir(): 102, image: 102} {
		var st syscall.Stat_t
		if err := syscall.Lstat(path, &st); err != nil || st.Uid != uid {
			t.Fatalf("%s: want uid %d, got %d, %v", path, uid, st.Uid, err)
		}
	}
	if digest(image) != rawDigest {
		t.Fatal("snapshot differs from RAW disk")
	}
}
