package vmrunner

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	firecracker "github.com/firecracker-microvm/firecracker-go-sdk"
)

// The subprocess VMM fixture also exposes Firecracker's format query. This
// deliberately works through /proc/PID/exe, without an injectable query stub.
func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == "--snapshot-version" {
		if os.Getenv("SRV_RAM_QUERY_FAIL") == "1" {
			os.Exit(2)
		}
		fmt.Println("v1.0.0")
		fmt.Println("2026-11-07T09:30:55.867225122 [anonymous-instance:main] Firecracker exiting successfully. exit_code=0")
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func ramTestCgroups(t *testing.T) string {
	root, err := currentCgroupPath()
	if err != nil {
		t.Fatal(err)
	}
	old, read := removePath, readTextFile
	readTextFile = func(path string) ([]byte, error) {
		b, err := read(path)
		if err == nil && filepath.Base(path) == "cgroup.procs" {
			// Kernel cgroups drop exited processes even before Wait reaps them.
			var pid int
			if _, err := fmt.Sscan(string(b), &pid); err == nil {
				if _, err := processTicks(pid); os.IsNotExist(err) {
					return nil, nil
				}
			}
		}
		return b, err
	}
	removePath = func(path string) error {
		// cgroupfs pseudo-files do not prevent rmdir.
		if strings.HasPrefix(path, cgroupFSRoot+"/") {
			_ = os.Remove(filepath.Join(path, "memory.max"))
			_ = os.Remove(filepath.Join(path, "cgroup.procs"))
		}
		return old(path)
	}
	t.Cleanup(func() { removePath, readTextFile = old, read })
	return filepath.Join(cgroupPathOnHost(root), firecrackerVMRootCgroupName)
}

func ramTestCgroup(t *testing.T, root, name string, pid int) {
	writeRunningVMCgroup(t, root, name, pid)
	if err := os.WriteFile(filepath.Join(root, name, "memory.max"), []byte("268435456"), 0600); err != nil {
		t.Fatal(err)
	}
}

func (f *ramCacheFixture) poolGuest(name string) string {
	f.t.Helper()
	root, err := f.s.delegatedCgroupRoot()
	if err != nil {
		f.t.Fatal(err)
	}
	pool := filepath.Join(cgroupPathOnHost(root), firecrackerPoolRootCgroupName, "shared")
	if err := os.MkdirAll(pool, 0700); err != nil {
		f.t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(cgroupPathOnHost(root), firecrackerVMRootCgroupName, name), filepath.Join(pool, name)); err != nil {
		f.t.Fatal(err)
	}
	for file, value := range map[string]string{"memory.current": "1048577", "memory.max": "2097152", name + "/memory.max": "max"} {
		if err := os.WriteFile(filepath.Join(pool, file), []byte(value), 0600); err != nil {
			f.t.Fatal(err)
		}
	}
	return pool
}

func TestPooledSnapshotAdmission(t *testing.T) {
	f := newRAMCacheFixture(t, 64*miBBytes)
	q := f.boot("demo")
	pool := f.poolGuest(q.Name)
	strict := func(r *StopRequest) { r.SaveState, r.CacheState = true, false }
	if err := f.stop(q, strict); err == nil || !strings.Contains(err.Error(), "pool headroom") || f.read(q.Name, "vm-state") != "" {
		t.Fatal("insufficient pool space must refuse before pause", err)
	}
	if err := os.WriteFile(filepath.Join(pool, "memory.current"), []byte("1048576"), 0600); err != nil {
		t.Fatal(err)
	}
	lock, err := f.s.lockPoolMemory(pool, "other")
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	f.restartRunner()
	if err := f.stop(q, strict); err == nil || !strings.Contains(err.Error(), "lock memory pool") || f.read(q.Name, "vm-state") != "" {
		t.Fatal("second capture admitted", err)
	}
	if err := f.s.resizeMemoryPoolCgroup(ResizeMemoryPoolRequest{Name: "shared", SizeBytes: miBBytes}); err == nil || !strings.Contains(err.Error(), "lock memory pool") {
		t.Fatal("pool shrink bypassed snapshot lock", err)
	}
	lock.Close()
	// A dead runner left a partial image. Siblings must stay out, but the
	// owner must reclaim its page cache before measuring pool headroom.
	jail, err := resolveJailerRuntimePaths(f.s.config.JailerBaseDir, f.s.config.FirecrackerBinary, q.Name)
	if err != nil {
		t.Fatal(err)
	}
	stage := filepath.Join(jail.RootDir, "ram-save")
	if err := os.Mkdir(stage, 0700); err != nil {
		t.Fatal(err)
	}
	if sibling, err := f.s.lockPoolMemory(pool, "other"); err == nil {
		sibling.Close()
		t.Fatal("sibling bypassed interrupted snapshot")
	}
	read := readTextFile
	t.Cleanup(func() { readTextFile = read })
	readTextFile = func(path string) ([]byte, error) {
		if path == filepath.Join(pool, "memory.current") {
			if _, err := os.Stat(stage); err == nil {
				return []byte("1572864"), nil
			}
		}
		return read(path)
	}
	if err := f.stop(q, strict); err != nil || f.cached(q.Name) == nil {
		t.Fatal("retry with room for one image failed", err)
	}
	if limit, err := readInt64File(filepath.Join(pool, "memory.max")); err != nil || limit != 2*miBBytes {
		t.Fatal("changed shared pool limit", limit, err)
	}
}

func TestSnapshotMemoryLimitReplay(t *testing.T) {
	for _, mode := range []string{"strict-retry", "raise-refused", "restore-refused"} {
		t.Run(mode, func(t *testing.T) {
			f := newRAMCacheFixture(t, 64*miBBytes)
			f.vmEnv = []string{"SRV_RECEIPT_SNAPSHOT_FAIL=1"}
			q := f.boot("demo")
			write := writeTextFile
			t.Cleanup(func() { writeTextFile = write })
			writeTextFile = func(path string, data []byte, perm os.FileMode) error {
				if filepath.Base(path) == "memory.max" {
					if f.read(q.Name, "vm-state") != "Paused" {
						t.Error("changed limit on running guest")
					}
					if mode == "raise-refused" || mode == "restore-refused" && string(data) == "268435456" {
						return os.ErrPermission
					}
				}
				return write(path, data, perm)
			}
			if mode == "raise-refused" {
				if err := f.stop(q, nil); err != nil {
					t.Fatal(err)
				}
				f.mustBeDiskOnlyStop(q)
				return
			}
			for range 2 {
				err := f.stop(q, func(r *StopRequest) { r.SaveState = mode == "strict-retry"; r.CacheState = !r.SaveState })
				if err == nil || f.read(q.Name, "vm-state") != "Paused" || f.cached(q.Name) != nil {
					t.Fatal("failed save resumed or published", err)
				}
				f.restartRunner()
				root, err := f.s.delegatedCgroupRoot()
				if err != nil {
					t.Fatal(err)
				}
				limit, err := readInt64File(filepath.Join(cgroupPathOnHost(root), firecrackerVMRootCgroupName, q.Name, "memory.max"))
				if err != nil || limit != 257*miBBytes {
					t.Fatal("expected exactly one image of headroom", limit, err)
				}
			}
			if mode == "restore-refused" {
				writeTextFile = write
				if err := f.stop(q, nil); err != nil {
					t.Fatal(err)
				}
				f.mustBeDiskOnlyStop(q)
			}
		})
	}
}

// Exercise the runner RPC and real process ownership/stop, with only the
// Firecracker device API replaced by the subprocess fixture.
func TestRAMStateLifecycle(t *testing.T) {
	for _, mode := range []string{
		"resume", "discard", "changed-disk", "changed-config", "changed-binary-before-save",
		"compatible-update", "incompatible-format", "legacy-format", "legacy-changed-disk",
		"unfinished-source", "query-failure", "query-exit", "query-exec", "query-timeout",
		"save-query-failure", "restore-failure", "other-incarnation", "plain-stop", "dead-source", "cross-filesystem",
	} {
		t.Run(mode, func(t *testing.T) {
			s, _, _ := newRunnerShutdownTestServer(t)
			groups := ramTestCgroups(t)
			var logs bytes.Buffer
			s.log = slog.New(slog.NewTextHandler(&logs, nil))
			if mode == "cross-filesystem" {
				dir, err := os.MkdirTemp("/dev/shm", "srv-ram-")
				if err != nil {
					t.Skip("separate tmpfs unavailable:", err)
				}
				t.Cleanup(func() { _ = os.RemoveAll(dir) })
				s.config.InstancesDir = dir
			}
			s.config.JailerUID, s.config.JailerGID = os.Getuid(), os.Getgid()
			binary, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			s.config.FirecrackerBinary = binary
			q := receiptRequest(t)
			root := filepath.Join(s.config.InstancesDir, q.Name)
			if err := os.MkdirAll(filepath.Join(root, "disk"), 0700); err != nil {
				t.Fatal(err)
			}
			disk := filepath.Join(root, "disk", "rootfs.img")
			if err := os.WriteFile(disk, []byte("original guest disk"), 0600); err != nil {
				t.Fatal(err)
			}
			jail, err := resolveJailerRuntimePaths(s.config.JailerBaseDir, binary, q.Name)
			if err != nil {
				t.Fatal(err)
			}
			var process *os.Process
			var exited <-chan struct{}
			s.start = func(context.Context, StartRequest) (StartResponse, error) {
				if err := os.MkdirAll(jail.RootDir, 0700); err != nil {
					return StartResponse{}, err
				}
				if mode != "cross-filesystem" {
					if err := os.Link(disk, filepath.Join(jail.RootDir, "drive-0")); err != nil {
						return StartResponse{}, err
					}
				}
				pid, done := startReceiptSocketProcess(t, s.config, q.Name,
					"SRV_RECEIPT_RAM_STAGE="+filepath.Join(jail.RootDir, "ram-save"),
					"SRV_RECEIPT_PAUSE_MARKER="+filepath.Join(root, "paused"))
				ramTestCgroup(t, groups, q.Name, pid)
				process, _ = os.FindProcess(pid)
				exited = done
				return StartResponse{PID: pid}, nil
			}
			c := receiptHTTPClient(t, s.Handler())
			ctx := context.Background()
			resp, err := c.StartInstanceVM(ctx, q)
			if err != nil || resp.Outcome != StartRunning {
				t.Fatalf("start: %+v %v", resp, err)
			}
			if mode == "dead-source" {
				if err := process.Kill(); err != nil {
					t.Fatal(err)
				}
				<-exited
			}
			if mode == "changed-binary-before-save" {
				s.config.FirecrackerBinary = filepath.Join(t.TempDir(), filepath.Base(binary))
				if err := os.WriteFile(s.config.FirecrackerBinary, []byte("#!/bin/sh\necho v1.0.1\n"), 0700); err != nil {
					t.Fatal(err)
				}
			}
			stop := StopRequest{Name: q.Name, InstanceID: q.InstanceID, RequestID: q.RequestID, HostBootID: q.HostBootID, SaveState: mode != "plain-stop"}
			if mode == "save-query-failure" {
				t.Setenv("SRV_RAM_QUERY_FAIL", "1")
				if err := c.StopInstanceVM(ctx, stop); err == nil || !strings.Contains(err.Error(), "query Firecracker snapshot format") {
					t.Fatalf("producer query failure ignored: %v", err)
				}
				if _, err := os.Stat(filepath.Join(root, "paused")); !os.IsNotExist(err) {
					t.Fatalf("query failure paused the guest: %v", err)
				}
				if state, err := s.readRAMState(q.Name); err != nil || state != nil {
					t.Fatalf("query failure published RAM: %+v %v", state, err)
				}
				t.Setenv("SRV_RAM_QUERY_FAIL", "") // Retry must still save the running producer.
			}
			err = c.StopInstanceVM(ctx, stop)
			if mode == "dead-source" {
				if err == nil || !strings.Contains(err.Error(), "no saved RAM") {
					t.Fatalf("dead source falsely saved: %v", err)
				}
				if err := c.StopInstanceVM(ctx, stop); err == nil {
					t.Fatal("retry falsely acknowledged a save that never happened")
				}
				return
			}
			if mode == "cross-filesystem" {
				if err == nil || !strings.Contains(err.Error(), "rename-compatible") {
					t.Fatalf("unsupported layout not rejected: %v", err)
				}
				// Rejection must precede durable save intent; ordinary stop still works.
				stop.SaveState = false
				if err := c.StopInstanceVM(ctx, stop); err != nil {
					t.Fatal("layout failure trapped normal stop:", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			<-exited
			stateDir := filepath.Join(root, "ram-state")
			if mode == "plain-stop" {
				if _, err := os.Stat(stateDir); !os.IsNotExist(err) {
					t.Fatalf("ordinary stop saved RAM: %v", err)
				}
				return
			}
			for _, f := range []string{"memory", "vmstate"} {
				b, err := os.ReadFile(filepath.Join(stateDir, f))
				if err != nil || string(b) != "saved guest "+f {
					t.Fatalf("saved %s: %q %v", f, b, err)
				}
			}
			b, err := os.ReadFile(disk)
			if err != nil || string(b) != "original guest disk" {
				t.Fatalf("suspend ran guest shutdown: %q %v", b, err)
			}
			// Replaying save must not overwrite or regenerate the single image.
			if err := c.StopInstanceVM(ctx, stop); err != nil {
				t.Fatal(err)
			}
			state, err := s.readRAMState(q.Name)
			if err != nil || state == nil || state.SnapshotVersion != "v1.0.0" {
				t.Fatalf("producer format: %+v %v", state, err)
			}
			f, err := os.Open(binary)
			if err != nil {
				t.Fatal(err)
			}
			digest, err := ramBinaryDigest(f)
			if err != nil || state.Binary != digest {
				t.Fatalf("producer digest: %q, want %q: %v", state.Binary, digest, err)
			}
			if mode == "compatible-update" || mode == "incompatible-format" || strings.HasPrefix(mode, "query-") || mode == "changed-config" || mode == "changed-disk" || mode == "unfinished-source" {
				s.config.FirecrackerBinary = filepath.Join(t.TempDir(), filepath.Base(binary))
				script := "#!/bin/sh\necho v1.0.1\n" // Even patch-level differences are incompatible.
				switch mode {
				case "compatible-update":
					script = "#!/bin/sh\necho v1.0.0\necho '[anonymous-instance:main] Firecracker exiting successfully. exit_code=0'\n"
				case "query-failure":
					script = "#!/bin/sh\necho 'unexpected output'\n"
				case "query-exit":
					script = "#!/bin/sh\nexit 1\n"
				case "query-exec":
					script = "not an executable"
				case "query-timeout":
					script = "#!/bin/sh\nexec sleep 30\n"
				}
				if err := os.WriteFile(s.config.FirecrackerBinary, []byte(script), 0700); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "unfinished-source" {
				r, err := s.readReceipt(state.Attempt)
				if err != nil || r == nil {
					t.Fatalf("source receipt: %v %v", r, err)
				}
				r.SaveState = false
				if err := s.writeReceipt(*r); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "legacy-format" || mode == "legacy-changed-disk" {
				// Omit the field entirely, as in manifests from the first release.
				b, err := os.ReadFile(filepath.Join(stateDir, "state.json"))
				if err != nil {
					t.Fatal(err)
				}
				var legacy map[string]any
				if err := json.Unmarshal(b, &legacy); err != nil {
					t.Fatal(err)
				}
				delete(legacy, "SnapshotVersion")
				if err := atomicColdJSON(filepath.Join(stateDir, "state.json"), legacy, 0600); err != nil {
					t.Fatal(err)
				}
			}
			// A new helper must use the persisted image and receipts.
			restarted := NewServerWithHandlers(s.log, s.config, s.start, nil)
			launches := 0
			cold := mode == "discard" || mode == "incompatible-format" || mode == "legacy-format" || mode == "changed-binary-before-save"
			restarted.start = func(ctx context.Context, req StartRequest) (StartResponse, error) {
				launches++
				resume, err := restarted.checkRAMState(ctx, req)
				if err != nil {
					return StartResponse{}, err
				}
				if (resume == nil) != cold {
					t.Fatalf("resume=%v, expected cold=%v", resume, cold)
				}
				if mode == "restore-failure" {
					m, err := firecracker.NewMachine(ctx, firecracker.Config{})
					if err != nil {
						return StartResponse{}, err
					}
					m.Handlers.FcInit = m.Handlers.FcInit.Clear()
					if err := restarted.configureRAMRestore(m, req, jail); err != nil {
						t.Fatal(err)
					}
					// The real load handler fails on an unavailable API socket.
					err = m.Handlers.FcInit.Run(ctx, m)
					if err == nil {
						t.Fatal("restore unexpectedly succeeded")
					}
					return StartResponse{}, err
				}
				return s.start(ctx, req)
			}
			c = receiptHTTPClient(t, restarted.Handler())
			q.RequestID = "bde61e32-fb19-420a-9f66-32575ba25959"
			q.Bootstrap = Bootstrap{Hostname: q.Name} // Enrollment data is not VM geometry.
			switch mode {
			case "discard":
				q.DiscardState = true
			case "changed-config":
				q.MemoryMiB++
			case "other-incarnation":
				q.InstanceID = "successor-instance"
			case "changed-disk", "legacy-changed-disk":
				if err := os.WriteFile(disk, []byte("different disk"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			resp, err = c.StartInstanceVM(ctx, q)
			if err != nil {
				t.Fatal(err)
			}
			if mode == "changed-config" || mode == "changed-disk" || mode == "legacy-changed-disk" || mode == "other-incarnation" || mode == "unfinished-source" || strings.HasPrefix(mode, "query-") {
				reason := "--discard-state"
				if mode == "query-failure" {
					reason = "invalid Firecracker snapshot format"
				} else if strings.HasPrefix(mode, "query-") {
					reason = "query Firecracker snapshot format"
				} else if mode == "unfinished-source" {
					reason = "source has not finished stopping"
				}
				if resp.Outcome != StartAbsent || !strings.Contains(resp.Reason, reason) || launches != 0 {
					t.Fatalf("unsafe resume: %+v", resp)
				}
				if _, err := os.Stat(stateDir); err != nil {
					t.Fatalf("rejection lost saved RAM: %v", err)
				}
				return
			}
			if mode == "restore-failure" {
				if resp.Outcome != StartUnknown || !strings.Contains(resp.Reason, "quarantined") {
					t.Fatalf("restore failure not quarantined: %+v", resp)
				}
				resp, err = c.StartInstanceVM(ctx, q)
				if err != nil || resp.Outcome != StartUnknown || launches != 1 {
					t.Fatalf("retry bypassed fencing: %+v %v, launches=%d", resp, err, launches)
				}
				if _, err := os.Stat(filepath.Join(jail.RootDir, "ram-resume", "memory")); err != nil {
					t.Fatal("failed restore lost quarantined image:", err)
				}
				return
			}
			if resp.Outcome != StartRunning {
				t.Fatalf("resume admission: %+v", resp)
			}
			if cold {
				if _, err := os.Stat(stateDir); !os.IsNotExist(err) {
					t.Fatalf("cold start retained RAM: %v", err)
				}
				b, err := os.ReadFile(disk)
				if err != nil || string(b) != "original guest disk" {
					t.Fatalf("cold start replaced disk: %q %v", b, err)
				}
				if mode != "discard" && !strings.Contains(logs.String(), "cold boot with existing disk") {
					t.Fatal("automatic discard has no diagnostic:", logs.String())
				}
				if err := c.StopInstanceVM(ctx, stop); err == nil {
					t.Fatal("closed receipt acknowledged discarded RAM")
				}
			}
		})
	}
}

func TestRAMStateVolumes(t *testing.T) {
	for _, mode := range []string{"resume", "changed", "missing", "detached", "unstamped", "cache-changed", "legacy-receipt", "replaced-before-save"} {
		t.Run(mode, func(t *testing.T) {
			f := newRAMCacheFixture(t, 64*miBBytes)
			q := f.boot("demo", "db", "logs")
			f.restartRunner()
			path := filepath.Join(f.dir(q.Name), "volumes", "logs", "data.img")
			if mode == "legacy-receipt" {
				r, err := f.s.readReceipt(resultRequest(q))
				if err != nil || r == nil {
					t.Fatalf("receipt: %+v %v", r, err)
				}
				r.Volumes = nil
				if err := f.s.writeReceipt(*r); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "replaced-before-save" {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte("logs"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			cache := mode == "cache-changed"
			err := f.stop(q, func(r *StopRequest) { r.CacheState, r.SaveState = cache, !cache })
			if mode == "legacy-receipt" || mode == "replaced-before-save" {
				if err == nil || f.cached(q.Name) != nil || f.read(q.Name, "vm-state") != "" {
					t.Fatalf("unsafe capture: %v", err)
				}
				if err := f.stop(q, func(r *StopRequest) { r.CacheState = false }); err != nil {
					t.Fatal("plain stop blocked:", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			state := f.cached(q.Name)
			if state == nil || state.Cache != cache || len(state.Volumes) != 2 || state.Volumes["db"].Size != 2 || state.Volumes["logs"].Size != 4 {
				t.Fatalf("volume stamps: %+v", state)
			}
			switch mode {
			case "changed", "cache-changed":
				err = os.WriteFile(path, []byte("changed"), 0600)
			case "missing":
				err = os.Remove(path)
			case "detached":
				q.Volumes = q.Volumes[:1]
			case "unstamped":
				state.Volumes = nil
				err = atomicColdJSON(filepath.Join(f.s.ramStateDir(q.Name), "state.json"), state, 0600)
			}
			if err != nil {
				t.Fatal(err)
			}
			q.RequestID = "next"
			resume, err := f.s.checkRAMState(context.Background(), q)
			switch {
			case mode == "resume":
				if err != nil || resume == nil {
					t.Fatalf("unchanged volumes refused: %v", err)
				}
			case cache:
				if err != nil || resume != nil || f.cached(q.Name) != nil {
					t.Fatalf("stale cache not discarded: %+v %v", resume, err)
				}
			default:
				if err == nil || !strings.Contains(err.Error(), "--discard-state") || resume != nil || f.cached(q.Name) == nil {
					t.Fatalf("expected refusal with retained image: %+v %v", resume, err)
				}
			}
		})
	}
}

func TestRAMStateRejectsLegacySave(t *testing.T) {
	s, _, _ := newRunnerShutdownTestServer(t)
	c := receiptHTTPClient(t, s.Handler())
	if err := c.StopInstanceVM(context.Background(), StopRequest{Name: "demo", SaveState: true}); err == nil {
		t.Fatal("save without managed identity accepted")
	}
}
