package vmrunner

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	firecracker "github.com/firecracker-microvm/firecracker-go-sdk"
	models "github.com/firecracker-microvm/firecracker-go-sdk/client/models"
	"github.com/google/uuid"
)

func TestRequestsValidate(t *testing.T) {
	valid := StartRequest{
		Name:        "demo",
		TapDevice:   "tap-demo",
		GuestMAC:    "02:fc:aa:bb:cc:dd",
		GuestAddr:   "10.0.0.2/30",
		GatewayAddr: "10.0.0.1",
		Nameservers: []string{"1.1.1.1"},
		VCPUCount:   2,
		MemoryMiB:   1024,
		Bootstrap:   Bootstrap{Version: 1, Hostname: "demo"},
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("StartRequest.Validate(): %v", err)
	}
	if err := (StopRequest{Name: "demo", PID: 1234}).Validate(); err != nil {
		t.Fatalf("StopRequest.Validate(): %v", err)
	}
	if err := (MetricsRequest{Name: "demo"}).Validate(); err != nil {
		t.Fatalf("MetricsRequest.Validate(): %v", err)
	}
	if err := (MemoryPoolRequest{Name: "pool-a"}).Validate(); err != nil {
		t.Fatalf("MemoryPoolRequest.Validate(): %v", err)
	}
	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "bad name", err: (StartRequest{Name: "nested/demo"}).Validate()},
		{name: "bad tap", err: func() error { req := valid; req.TapDevice = "nested/demo"; return req.Validate() }()},
		{name: "bad guest ip", err: func() error { req := valid; req.GuestAddr = "10.0.0.2"; return req.Validate() }()},
		{name: "bad stop pid", err: (StopRequest{Name: "demo", PID: -1}).Validate()},
		{name: "bad metrics name", err: (MetricsRequest{Name: "nested/demo"}).Validate()},
		{name: "bad memory pool name", err: (MemoryPoolRequest{Name: "nested/pool"}).Validate()},
	} {
		if tc.err == nil {
			t.Fatalf("%s unexpectedly passed validation", tc.name)
		}
	}
}

func TestNewRootDriveUsesWritebackCache(t *testing.T) {
	path := "/var/lib/srv/instances/demo/rootfs.img"
	drive := newRootDrive(path)

	if drive.CacheType == nil || *drive.CacheType != models.DriveCacheTypeWriteback {
		t.Fatalf("newRootDrive() cache type = %v, want %q", drive.CacheType, models.DriveCacheTypeWriteback)
	}
	if drive.DriveID == nil || *drive.DriveID != "rootfs" {
		t.Fatalf("newRootDrive() drive ID = %v, want %q", drive.DriveID, "rootfs")
	}
	if drive.PathOnHost == nil || *drive.PathOnHost != path {
		t.Fatalf("newRootDrive() path = %v, want %q", drive.PathOnHost, path)
	}
	if drive.IsReadOnly == nil || *drive.IsReadOnly {
		t.Fatalf("newRootDrive() IsReadOnly = %v, want false", drive.IsReadOnly)
	}
	if drive.IsRootDevice == nil || !*drive.IsRootDevice {
		t.Fatalf("newRootDrive() IsRootDevice = %v, want true", drive.IsRootDevice)
	}
}

func TestDriveAttachmentWithDiscard(t *testing.T) {
	for _, tc := range []struct {
		mode   string
		vcpus  int64
		queues int
	}{
		{"single-cpu", 1, 0},
		{"two-cpus", 2, 2},
		{"four-cpus", 4, 2},
		{"seven-cpus", 7, 2},
		{"eight-cpus", 8, 4},
		{"large", 32, 4},
		{"block", 4, 2},
		{"rejected", 4, 2},
		{"ram-restore", 4, 2},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			mode := tc.mode
			root := shortReceiptDir(t)
			s := NewServer(nil, ServerConfig{InstancesDir: root})
			instance := filepath.Join(root, "demo")
			if err := os.MkdirAll(instance, 0700); err != nil {
				t.Fatal(err)
			}
			socket := filepath.Join(instance, "firecracker.sock")
			listener, err := net.Listen("unix", socket)
			if err != nil {
				t.Fatal(err)
			}
			bodies := make(chan map[string]any, 2)
			api := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				wantPath := "/drives/rootfs"
				if mode == "ram-restore" {
					wantPath = "/snapshot/load" // A restore must not replace the saved device.
				} else if len(bodies) == 1 {
					wantPath = "/drives/data_db_1"
				}
				if r.Method != http.MethodPut || r.URL.Path != wantPath {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					http.Error(w, "unexpected device setup", http.StatusBadRequest)
					return
				}
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				bodies <- body
				if mode == "rejected" {
					http.Error(w, "discard unavailable", http.StatusBadRequest)
					return
				}
				w.WriteHeader(http.StatusNoContent)
			})}
			go api.Serve(listener)
			t.Cleanup(func() { api.Close(); s.closeFirecrackerClient(socket) })

			m, err := firecracker.NewMachine(context.Background(), firecracker.Config{
				Drives:     instanceDrives("/host/disk/rootfs.img", []string{"db-1"}),
				MachineCfg: models.MachineConfiguration{VcpuCount: &tc.vcpus},
			})
			if err != nil {
				t.Fatal(err)
			}
			var blocks map[int]*blockDrive
			if mode == "block" {
				blocks = map[int]*blockDrive{1: {blockClaim: blockClaim{ID: "db-1"}}}
			}
			m.Handlers.FcInit = firecracker.HandlerList{}.Append(s.attachDrivesHandler(socket, blocks))
			// The jail setup rewrites this after handler construction. Attachment
			// must use the current machine config, not a captured host path.
			m.Cfg.Drives[0].PathOnHost = firecracker.String("drive-0")
			m.Cfg.Drives[1].PathOnHost = firecracker.String("drive-1")
			if mode == "ram-restore" {
				if err := os.Mkdir(s.ramStateDir("demo"), 0700); err != nil {
					t.Fatal(err)
				}
				if err := s.configureRAMRestore(m, StartRequest{Name: "demo"}, jailerRuntimePaths{RootDir: filepath.Join(root, "jail")}); err != nil {
					t.Fatal(err)
				}
			}
			err = m.Handlers.FcInit.Run(context.Background(), m)
			if mode == "rejected" {
				if err == nil || !strings.Contains(err.Error(), "discard unavailable") {
					t.Fatalf("drive rejection was not propagated: %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			select {
			case body := <-bodies:
				if mode == "ram-restore" {
					if body["snapshot_path"] != "ram-resume/vmstate" {
						t.Fatalf("snapshot was not restored: %v", body)
					}
					return
				}
				want := map[string]any{
					"drive_id": "rootfs", "path_on_host": "drive-0",
					"is_root_device": true, "is_read_only": false,
					"cache_type": "Writeback", "io_engine": "Async", "discard": true,
				}
				if tc.queues != 0 {
					want["num_queues"] = float64(tc.queues)
				}
				if !reflect.DeepEqual(body, want) {
					t.Fatalf("drive configuration = %#v, want %#v", body, want)
				}
				if mode == "rejected" {
					if len(bodies) != 0 {
						t.Fatal("retried or attached another drive after rejection")
					}
					return
				}
				want["drive_id"], want["path_on_host"], want["is_root_device"] = "data_db_1", "drive-1", false
				want["discard"] = mode != "block"
				select {
				case data := <-bodies:
					if !reflect.DeepEqual(data, want) {
						t.Fatalf("volume configuration = %#v, want %#v", data, want)
					}
				default:
					t.Fatal("no volume configuration received")
				}
			default:
				t.Fatal("no device configuration received")
			}
		})
	}
}

func TestClientAndServerOverUnixSocket(t *testing.T) {
	valid := StartRequest{
		KernelPath:  "/var/lib/srv/images/debian-base/vmlinux",
		Name:        "demo",
		TapDevice:   "tap-demo",
		GuestMAC:    "02:fc:aa:bb:cc:dd",
		GuestAddr:   "10.0.0.2/30",
		GatewayAddr: "10.0.0.1",
		Nameservers: []string{"1.1.1.1", "8.8.8.8"},
		VCPUCount:   2,
		MemoryMiB:   1024,
		KernelArgs:  "console=ttyS0",
		Bootstrap:   Bootstrap{Version: 1, Hostname: "demo", TailscaleTags: []string{"tag:microvm"}},
	}

	var (
		mu      sync.Mutex
		started []StartRequest
		stopped []StopRequest
		pools   []MemoryPoolRequest
	)
	server := NewServerWithHandlers(slog.New(slog.NewTextHandler(io.Discard, nil)), ServerConfig{
		FirecrackerBinary: "/usr/bin/firecracker",
		InstancesDir:      filepath.Join(t.TempDir(), "instances"),
		KernelPath:        "/var/lib/srv/images/arch-base/vmlinux",
	},
		func(_ context.Context, req StartRequest) (StartResponse, error) {
			mu.Lock()
			defer mu.Unlock()
			started = append(started, req)
			return StartResponse{PID: 4321}, nil
		},
		func(_ context.Context, req StopRequest) error {
			mu.Lock()
			defer mu.Unlock()
			stopped = append(stopped, req)
			return nil
		},
	)
	server.metrics = func(_ context.Context, req MetricsRequest) (MetricsResponse, error) {
		if req.Name != "demo" {
			t.Fatalf("metrics request name = %q, want demo", req.Name)
		}
		return MetricsResponse{CPUUsageUsec: 12345, MemoryCurrentBytes: 256 << 20, MemoryLimitBytes: 1024 << 20}, nil
	}
	server.deleteMemoryPool = func(_ context.Context, req MemoryPoolRequest) error {
		mu.Lock()
		defer mu.Unlock()
		pools = append(pools, req)
		return nil
	}

	socketPath := filepath.Join(t.TempDir(), "vm-runner.sock")
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("net.Listen(unix): %v", err)
	}
	defer listener.Close()

	httpServer := &http.Server{Handler: server.Handler()}
	go func() {
		_ = httpServer.Serve(listener)
	}()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = httpServer.Shutdown(ctx)
	})

	client := NewClient(socketPath)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	resp, err := client.StartInstanceVM(ctx, valid)
	if err != nil {
		t.Fatalf("StartInstanceVM(): %v", err)
	}
	if resp.PID != 4321 {
		t.Fatalf("StartInstanceVM() pid = %d, want 4321", resp.PID)
	}
	if err := client.StopInstanceVM(ctx, StopRequest{Name: "demo", PID: 4321}); err != nil {
		t.Fatalf("StopInstanceVM(): %v", err)
	}
	metrics, err := client.ReadInstanceMetrics(ctx, MetricsRequest{Name: "demo"})
	if err != nil {
		t.Fatalf("ReadInstanceMetrics(): %v", err)
	}
	if err := client.DeleteMemoryPool(ctx, MemoryPoolRequest{Name: "pool-a"}); err != nil {
		t.Fatalf("DeleteMemoryPool(): %v", err)
	}
	if metrics.CPUUsageUsec != 12345 || metrics.MemoryCurrentBytes != 256<<20 || metrics.MemoryLimitBytes != 1024<<20 {
		t.Fatalf("ReadInstanceMetrics() = %#v", metrics)
	}

	mu.Lock()
	defer mu.Unlock()
	if !reflect.DeepEqual(started, []StartRequest{valid}) {
		t.Fatalf("started = %#v, want %#v", started, []StartRequest{valid})
	}
	if !reflect.DeepEqual(stopped, []StopRequest{{Name: "demo", PID: 4321}}) {
		t.Fatalf("stopped = %#v", stopped)
	}
	if !reflect.DeepEqual(pools, []MemoryPoolRequest{{Name: "pool-a"}}) {
		t.Fatalf("pools = %#v", pools)
	}
}

func TestImageAwareStartRejectsUntrustedBootFiles(t *testing.T) {
	images := t.TempDir()
	outside := filepath.Join(t.TempDir(), "host-secret")
	if err := os.WriteFile(outside, []byte("private"), 0o600); err != nil {
		t.Fatal(err)
	}
	escape := filepath.Join(images, "symlink")
	if err := os.Symlink(outside, escape); err != nil {
		t.Fatal(err)
	}
	s := NewServer(nil, ServerConfig{
		FirecrackerBinary: "/usr/bin/firecracker", JailerBinary: "/usr/bin/jailer",
		JailerBaseDir: t.TempDir(), InstancesDir: t.TempDir(), ImagesDir: images,
	})
	client := receiptHTTPClient(t, s.Handler())
	for _, path := range []string{outside, escape} {
		req := StartRequest{
			KernelPath: path, Name: "demo", TapDevice: "tap-demo", GuestMAC: "02:fc:aa:bb:cc:dd",
			GuestAddr: "10.0.0.2/30", GatewayAddr: "10.0.0.1", VCPUCount: 1, MemoryMiB: 512,
			Bootstrap: Bootstrap{Hostname: "demo"},
		}
		if _, err := client.StartInstanceVM(context.Background(), req); err == nil || !strings.Contains(err.Error(), "outside images directory") {
			t.Fatalf("untrusted boot artifact %q was not rejected: %v", path, err)
		}
	}
}

func TestPrivateUpgradeBootArtifacts(t *testing.T) {
	cfg := ServerConfig{ImagesDir: t.TempDir(), InstancesDir: t.TempDir()}
	for _, name := range []string{"demo", "neighbor"} {
		dir := filepath.Join(cfg.InstancesDir, name, "upgrade-123")
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		for _, file := range []string{"vmlinux", "old-vmlinux", "old-initrd", "rootfs.img"} {
			if err := os.WriteFile(filepath.Join(dir, file), []byte("artifact"), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, imagesDir := range []string{cfg.ImagesDir, "", filepath.Join(t.TempDir(), "absent")} {
		cfg.ImagesDir = imagesDir
		for _, tc := range []struct {
			name, file string
			allowed    bool
		}{
			{"demo", "vmlinux", true}, {"demo", "old-vmlinux", true},
			{"neighbor", "vmlinux", false}, {"demo", "rootfs.img", false},
		} {
			path := filepath.Join(cfg.InstancesDir, tc.name, "upgrade-123", tc.file)
			_, err := cfg.ResolveBootConfig(StartRequest{Name: "demo", KernelPath: path})
			if (err == nil) != tc.allowed {
				t.Fatalf("%s: allowed=%v err=%v", path, tc.allowed, err)
			}
		}
		if _, err := cfg.ResolveBootConfig(StartRequest{Name: "demo", KernelPath: filepath.Join(cfg.InstancesDir, "demo", "upgrade-123", "old-vmlinux"), InitrdPath: filepath.Join(cfg.InstancesDir, "demo", "upgrade-123", "old-initrd")}); err != nil {
			t.Fatalf("private rollback pair with images dir %q: %v", imagesDir, err)
		}
	}
	path := filepath.Join(cfg.InstancesDir, "demo", "upgrade-escape")
	if err := os.Symlink(filepath.Join(cfg.InstancesDir, "neighbor", "upgrade-123"), path); err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.ResolveBootConfig(StartRequest{Name: "demo", KernelPath: filepath.Join(path, "vmlinux")}); err == nil {
		t.Fatal("cross-instance symlink accepted")
	}
}

func TestCreateBalloonDeviceEnablesFreePageReporting(t *testing.T) {
	server := NewServer(slog.New(slog.NewTextHandler(io.Discard, nil)), ServerConfig{})
	socketPath := filepath.Join(t.TempDir(), "firecracker.sock")
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("net.Listen(unix): %v", err)
	}
	defer listener.Close()

	reqCh := make(chan *http.Request, 1)
	bodyCh := make(chan []byte, 1)
	httpServer := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("ReadAll(request body): %v", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		reqCh <- r
		bodyCh <- body
		w.WriteHeader(http.StatusNoContent)
	})}
	go func() {
		_ = httpServer.Serve(listener)
	}()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = httpServer.Shutdown(ctx)
	})

	if err := server.createBalloonDevice(context.Background(), socketPath); err != nil {
		t.Fatalf("createBalloonDevice(): %v", err)
	}

	var payload struct {
		AmountMiB                   int64 `json:"amount_mib"`
		DeflateOnOOM                bool  `json:"deflate_on_oom"`
		StatsPollingIntervalSeconds int64 `json:"stats_polling_interval_s"`
		FreePageReporting           bool  `json:"free_page_reporting"`
	}
	if err := json.Unmarshal(<-bodyCh, &payload); err != nil {
		t.Fatalf("json.Unmarshal(request body): %v", err)
	}
	req := <-reqCh
	if req.Method != http.MethodPut {
		t.Fatalf("request method = %q, want %q", req.Method, http.MethodPut)
	}
	if req.URL.Path != "/balloon" {
		t.Fatalf("request path = %q, want %q", req.URL.Path, "/balloon")
	}
	if got := req.Header.Get("Content-Type"); got != "application/json" {
		t.Fatalf("Content-Type = %q, want application/json", got)
	}
	if payload.AmountMiB != 0 {
		t.Fatalf("amount_mib = %d, want 0", payload.AmountMiB)
	}
	if !payload.DeflateOnOOM {
		t.Fatalf("deflate_on_oom = false, want true")
	}
	if payload.StatsPollingIntervalSeconds != balloonStatsIntervalSeconds {
		t.Fatalf("stats_polling_interval_s = %d, want %d", payload.StatsPollingIntervalSeconds, balloonStatsIntervalSeconds)
	}
	if !payload.FreePageReporting {
		t.Fatalf("free_page_reporting = false, want true")
	}
}

func TestDesiredBalloonTargetMiB(t *testing.T) {
	tests := []struct {
		name          string
		stats         firecrackerBalloonStats
		wantTargetMiB int64
		wantStepMiB   int64
		wantOK        bool
	}{
		{
			name: "reclaims conservative slack",
			stats: firecrackerBalloonStats{
				TargetMiB:       int64Ptr(0),
				ActualMiB:       int64Ptr(0),
				AvailableMemory: int64Ptr(640 * miBBytes),
				TotalMemory:     1024 * miBBytes,
			},
			wantTargetMiB: 384,
			wantStepMiB:   64,
			wantOK:        true,
		},
		{
			name: "adds remaining slack to actual balloon subject to cap",
			stats: firecrackerBalloonStats{
				TargetMiB:       int64Ptr(128),
				ActualMiB:       int64Ptr(128),
				AvailableMemory: int64Ptr(700 * miBBytes),
				TotalMemory:     1024 * miBBytes,
			},
			wantTargetMiB: 512,
			wantStepMiB:   64,
			wantOK:        true,
		},
		{
			name: "does not estimate missing available from free plus caches",
			stats: firecrackerBalloonStats{
				TargetMiB:   int64Ptr(0),
				ActualMiB:   int64Ptr(0),
				FreeMemory:  256 * miBBytes,
				DiskCaches:  384 * miBBytes,
				TotalMemory: 1024 * miBBytes,
			},
			wantOK: false,
		},
		{
			name: "skips when total guest memory is unavailable",
			stats: firecrackerBalloonStats{
				TargetMiB: int64Ptr(0),
			},
			wantOK: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotTargetMiB, gotStepMiB, gotOK := desiredBalloonTargetMiB(tc.stats)
			if gotOK != tc.wantOK {
				t.Fatalf("desiredBalloonTargetMiB() ok = %v, want %v", gotOK, tc.wantOK)
			}
			if !gotOK {
				return
			}
			if gotTargetMiB != tc.wantTargetMiB {
				t.Fatalf("desiredBalloonTargetMiB() target = %d, want %d", gotTargetMiB, tc.wantTargetMiB)
			}
			if gotStepMiB != tc.wantStepMiB {
				t.Fatalf("desiredBalloonTargetMiB() step = %d, want %d", gotStepMiB, tc.wantStepMiB)
			}
		})
	}
}

func TestNextBalloonTargetMiB(t *testing.T) {
	tests := []struct {
		name    string
		current int64
		desired int64
		step    int64
		want    int64
	}{
		{name: "increases by at most max change", current: 0, desired: 2048, step: 64, want: 512},
		{name: "decreases by at most max change", current: 2816, desired: 0, step: 64, want: 2304},
		{name: "keeps small changes inside hysteresis band", current: 512, desired: 544, step: 64, want: 512},
		{name: "allows one step change", current: 512, desired: 448, step: 64, want: 448},
		{name: "corrects unaligned target downward", current: 32, desired: 0, step: 64, want: 0},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := nextBalloonTargetMiB(tc.current, tc.desired, tc.step)
			if got != tc.want {
				t.Fatalf("nextBalloonTargetMiB(%d, %d, %d) = %d, want %d", tc.current, tc.desired, tc.step, got, tc.want)
			}
		})
	}
}

func TestReconcileBalloonUpdatesTarget(t *testing.T) {
	server := NewServer(slog.New(slog.NewTextHandler(io.Discard, nil)), ServerConfig{
		InstancesDir: filepath.Join(t.TempDir(), "instances"),
	})
	cgroupPath := filepath.Join(t.TempDir(), "cgroup", "pool-a", "demo")
	if err := os.MkdirAll(cgroupPath, 0o755); err != nil {
		t.Fatalf("MkdirAll(cgroupPath): %v", err)
	}
	if err := os.WriteFile(filepath.Join(cgroupPath, "memory.current"), []byte("671088640\n"), 0o644); err != nil {
		t.Fatalf("WriteFile(memory.current): %v", err)
	}

	socketPath := filepath.Join(t.TempDir(), "firecracker.sock")
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("net.Listen(unix): %v", err)
	}
	defer listener.Close()

	var patchedAmountMiB int64 = -1
	httpServer := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/balloon/statistics":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"target_mib":0,"actual_mib":0,"available_memory":671088640,"total_memory":1073741824}`))
		case r.Method == http.MethodPatch && r.URL.Path == "/balloon":
			var payload struct {
				AmountMiB int64 `json:"amount_mib"`
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Errorf("Decode(patch body): %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			patchedAmountMiB = payload.AmountMiB
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})}
	go func() {
		_ = httpServer.Serve(listener)
	}()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = httpServer.Shutdown(ctx)
	})

	if err := server.reconcileBalloon(context.Background(), balloonVM{
		Name:       "demo",
		CgroupPath: cgroupPath,
		SocketPath: socketPath,
		UseTarget:  true,
	}); err != nil {
		t.Fatalf("reconcileBalloon(): %v", err)
	}
	if patchedAmountMiB != 384 {
		t.Fatalf("patched amount_mib = %d, want 384", patchedAmountMiB)
	}
}

func TestBalloonSettledAndPendingTargets(t *testing.T) {
	server := NewServer(nil, ServerConfig{})
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "memory.current"), []byte("1073741824"), 0600); err != nil {
		t.Fatal(err)
	}
	vm := balloonVM{Name: "demo", CgroupPath: dir, SocketPath: filepath.Join(dir, "fc.sock"), UseTarget: true}
	var sample string
	var target int64
	listener, err := net.Listen("unix", vm.SocketPath)
	if err != nil {
		t.Fatal(err)
	}
	h := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			io.WriteString(w, sample)
			return
		}
		var body struct {
			Amount int64 `json:"amount_mib"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		target = body.Amount
		w.WriteHeader(http.StatusNoContent)
	})}
	go h.Serve(listener)
	t.Cleanup(func() { h.Close(); server.closeFirecrackerClient(vm.SocketPath) })
	for _, tc := range []struct {
		name, sample  string
		current, want int64
	}{
		{"incremental", `{"actual_mib":256,"target_mib":256,"available_memory":536870912,"total_memory":2147483648}`, 256, 512},
		{"settled", `{"actual_mib":512,"target_mib":512,"available_memory":268435456,"total_memory":2147483648}`, 512, 512},
		{"pending", `{"actual_mib":256,"target_mib":512,"available_memory":1073741824,"total_memory":2147483648}`, 512, 512},
		{"zero available", `{"actual_mib":512,"target_mib":512,"available_memory":0,"free_memory":536870912,"disk_caches":536870912,"total_memory":2147483648}`, 512, 256},
		{"missing available", `{"actual_mib":256,"target_mib":256,"free_memory":536870912,"disk_caches":536870912,"total_memory":2147483648}`, 256, 256},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sample, target = tc.sample, tc.current
			if err := server.reconcileBalloon(context.Background(), vm); err != nil {
				t.Fatal(err)
			}
			if target != tc.want {
				t.Fatalf("target = %d, want %d", target, tc.want)
			}
		})
	}
}

func TestReconcileBalloonCorrectsUnalignedTarget(t *testing.T) {
	server := NewServer(slog.New(slog.NewTextHandler(io.Discard, nil)), ServerConfig{
		InstancesDir: filepath.Join(t.TempDir(), "instances"),
	})
	cgroupPath := filepath.Join(t.TempDir(), "cgroup", "pool-a", "demo")
	if err := os.MkdirAll(cgroupPath, 0o755); err != nil {
		t.Fatalf("MkdirAll(cgroupPath): %v", err)
	}
	if err := os.WriteFile(filepath.Join(cgroupPath, "memory.current"), []byte("134217728\n"), 0o644); err != nil {
		t.Fatalf("WriteFile(memory.current): %v", err)
	}

	socketPath := filepath.Join(t.TempDir(), "firecracker.sock")
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("net.Listen(unix): %v", err)
	}
	defer listener.Close()
	t.Cleanup(func() { server.closeFirecrackerClient(socketPath) })

	var patchedAmountMiB int64 = -1
	httpServer := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/balloon/statistics":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"target_mib":32,"actual_mib":32,"available_memory":134217728,"total_memory":1073741824}`))
		case r.Method == http.MethodPatch && r.URL.Path == "/balloon":
			var payload struct {
				AmountMiB int64 `json:"amount_mib"`
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Errorf("Decode(patch body): %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			patchedAmountMiB = payload.AmountMiB
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})}
	go func() {
		_ = httpServer.Serve(listener)
	}()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = httpServer.Shutdown(ctx)
	})

	if err := server.reconcileBalloon(context.Background(), balloonVM{
		Name:       "demo",
		CgroupPath: cgroupPath,
		SocketPath: socketPath,
		UseTarget:  true,
	}); err != nil {
		t.Fatalf("reconcileBalloon(): %v", err)
	}
	if patchedAmountMiB != 0 {
		t.Fatalf("patched amount_mib = %d, want 0", patchedAmountMiB)
	}
}

func TestReconcileBalloonsDoesNotBlockPeers(t *testing.T) {
	oldRoot := cgroupFSRoot
	oldCurrent := currentCgroupPath
	t.Cleanup(func() {
		cgroupFSRoot = oldRoot
		currentCgroupPath = oldCurrent
	})

	cgroupFSRoot = t.TempDir()
	serviceRel := "/system.slice/srv-vm-runner.service"
	currentCgroupPath = func() (string, error) {
		return serviceRel, nil
	}

	instancesDir := filepath.Join(t.TempDir(), "instances")
	server := NewServer(slog.New(slog.NewTextHandler(io.Discard, nil)), ServerConfig{
		InstancesDir:  instancesDir,
		JailerBaseDir: filepath.Join(t.TempDir(), "jailer"),
	})

	for _, name := range []string{"a-slow", "z-fast"} {
		cgroupPath := filepath.Join(cgroupFSRoot, "system.slice", "srv-vm-runner.service", firecrackerPoolRootCgroupName, "pool-a", name)
		if err := os.MkdirAll(cgroupPath, 0o755); err != nil {
			t.Fatalf("MkdirAll(%s): %v", cgroupPath, err)
		}
		if err := os.WriteFile(filepath.Join(cgroupPath, "memory.current"), []byte("671088640\n"), 0o644); err != nil {
			t.Fatalf("WriteFile(memory.current for %s): %v", name, err)
		}
		if err := os.MkdirAll(filepath.Join(instancesDir, name), 0o755); err != nil {
			t.Fatalf("MkdirAll(instance %s): %v", name, err)
		}
	}
	poolPath := filepath.Join(cgroupFSRoot, "system.slice", "srv-vm-runner.service", firecrackerPoolRootCgroupName, "pool-a")
	for name, value := range map[string]string{"memory.max": "17179869184", "memory.current": "15032385536"} {
		if err := os.WriteFile(filepath.Join(poolPath, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}

	fastPatched := make(chan int64, 1)
	serveSocket := func(name string, handler http.HandlerFunc) {
		socketPath := filepath.Join(instancesDir, name, "firecracker.sock")
		listener, err := net.Listen("unix", socketPath)
		if err != nil {
			t.Fatalf("net.Listen(%s): %v", socketPath, err)
		}
		t.Cleanup(func() {
			server.closeFirecrackerClient(socketPath)
			_ = listener.Close()
		})
		httpServer := &http.Server{Handler: handler}
		go func() {
			_ = httpServer.Serve(listener)
		}()
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			_ = httpServer.Shutdown(ctx)
		})
	}

	serveSocket("a-slow", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/balloon/statistics" {
			time.Sleep(400 * time.Millisecond)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"target_mib":0,"actual_mib":0,"available_memory":671088640,"total_memory":1073741824}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})
	serveSocket("z-fast", func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/balloon/statistics":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"target_mib":0,"actual_mib":0,"available_memory":671088640,"total_memory":1073741824}`))
		case r.Method == http.MethodPatch && r.URL.Path == "/balloon":
			var payload struct {
				AmountMiB int64 `json:"amount_mib"`
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Errorf("Decode(fast patch body): %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			fastPatched <- payload.AmountMiB
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	now := time.Now()
	// Observe both runtimes once before testing the next round's slow peer.
	server.reconcileBalloonsAt(context.Background(), now)
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	server.reconcileBalloonsAt(ctx, now.Add(15*time.Second))

	select {
	case got := <-fastPatched:
		if got != 384 {
			t.Fatalf("fast patch amount_mib = %d, want 384", got)
		}
	default:
		t.Fatal("fast VM was not reconciled before the slow peer timed out")
	}
}

func TestReconcileBalloonsDeflatesFixedVMTargets(t *testing.T) {
	oldRoot := cgroupFSRoot
	oldCurrent := currentCgroupPath
	t.Cleanup(func() {
		cgroupFSRoot = oldRoot
		currentCgroupPath = oldCurrent
	})

	cgroupFSRoot = t.TempDir()
	serviceRel := "/system.slice/srv-vm-runner.service"
	currentCgroupPath = func() (string, error) {
		return serviceRel, nil
	}

	instancesDir := filepath.Join(t.TempDir(), "instances")
	server := NewServer(slog.New(slog.NewTextHandler(io.Discard, nil)), ServerConfig{
		InstancesDir: instancesDir,
	})

	cgroupPath := filepath.Join(cgroupFSRoot, "system.slice", "srv-vm-runner.service", firecrackerVMRootCgroupName, "demo")
	if err := os.MkdirAll(cgroupPath, 0o755); err != nil {
		t.Fatalf("MkdirAll(cgroupPath): %v", err)
	}
	if err := os.WriteFile(filepath.Join(cgroupPath, "memory.current"), []byte("671088640\n"), 0o644); err != nil {
		t.Fatalf("WriteFile(memory.current): %v", err)
	}
	if err := os.MkdirAll(filepath.Join(instancesDir, "demo"), 0o755); err != nil {
		t.Fatalf("MkdirAll(instance): %v", err)
	}

	socketPath := filepath.Join(instancesDir, "demo", "firecracker.sock")
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("net.Listen(unix): %v", err)
	}
	defer listener.Close()
	t.Cleanup(func() { server.closeFirecrackerClient(socketPath) })

	patchedAmount := make(chan int64, 1)
	httpServer := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/balloon/statistics":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"target_mib":256,"actual_mib":256,"available_memory":536870912,"total_memory":1073741824}`))
		case r.Method == http.MethodPatch && r.URL.Path == "/balloon":
			var payload struct {
				AmountMiB int64 `json:"amount_mib"`
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Errorf("Decode(patch body): %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			patchedAmount <- payload.AmountMiB
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})}
	go func() {
		_ = httpServer.Serve(listener)
	}()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = httpServer.Shutdown(ctx)
	})

	server.reconcileBalloons(context.Background())

	select {
	case got := <-patchedAmount:
		if got != 0 {
			t.Fatalf("patch amount_mib = %d, want 0", got)
		}
	case <-time.After(time.Second):
		t.Fatal("fixed VM target was not deflated")
	}
}

func TestServeUnixSetsSocketPermissions(t *testing.T) {
	server := NewServer(slog.New(slog.NewTextHandler(io.Discard, nil)), ServerConfig{
		FirecrackerBinary: "/usr/bin/firecracker",
		InstancesDir:      filepath.Join(t.TempDir(), "instances"),
		KernelPath:        "/var/lib/srv/images/arch-base/vmlinux",
	})
	socketPath := filepath.Join(t.TempDir(), "vm-runner.sock")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		errCh <- server.ServeUnix(ctx, socketPath, "")
	}()

	deadline := time.Now().Add(5 * time.Second)
	for {
		info, err := os.Stat(socketPath)
		if err == nil {
			if info.Mode().Perm() != 0o600 {
				t.Fatalf("socket mode = %o, want 600", info.Mode().Perm())
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("socket was not created: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}

	cancel()
	if err := <-errCh; err != nil {
		t.Fatalf("ServeUnix(): %v", err)
	}
}

func TestVMContextForRequestIsDetached(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	vmCtx := vmContextForRequest(ctx)
	cancel()

	select {
	case <-vmCtx.Done():
		t.Fatalf("vm context should not be canceled with the request context")
	default:
	}
}

func TestStopVMRejectsUnverifiedLegacyPID(t *testing.T) {
	server := newStopVMTestServer(t)
	pid := startStopVMTestProcess(t)
	writeRunningVMCgroup(t, filepath.Join(cgroupFSRoot, "system.slice", "srv-vm-runner.service"), filepath.Join(firecrackerVMRootCgroupName, "demo"), pid)

	oldRequest := requestGuestShutdown
	oldWait := waitForProcessExit
	oldForce := forceStopProcess
	oldKillNow := killProcessNow
	t.Cleanup(func() {
		requestGuestShutdown = oldRequest
		waitForProcessExit = oldWait
		forceStopProcess = oldForce
		killProcessNow = oldKillNow
	})

	var gotSocket string
	var gotPID int
	requestGuestShutdown = func(_ context.Context, socketPath string) error {
		gotSocket = socketPath
		return nil
	}
	waitForProcessExit = func(waitPID int, timeout time.Duration) error {
		gotPID = waitPID
		if timeout != gracefulStopTimeout {
			t.Fatalf("waitForProcessExit timeout = %s, want %s", timeout, gracefulStopTimeout)
		}
		return nil
	}
	forceStopProcess = func(pid int) error {
		t.Fatalf("forceStopProcess(%d) should not be called after a graceful stop", pid)
		return nil
	}
	killProcessNow = func(pid int) error {
		t.Fatalf("killProcessNow(%d) should not be called after a graceful stop", pid)
		return nil
	}

	if err := server.stopVM(context.Background(), StopRequest{Name: "demo", PID: pid}); err == nil {
		t.Fatal("unverified legacy stop succeeded")
	}
	if gotSocket != "" {
		t.Fatalf("unverified socket contacted: %q", gotSocket)
	}
	if gotPID != 0 || !processExists(pid) {
		t.Fatal("unverified process touched")
	}
}

func TestStopVMDoesNotForceUnverifiedLegacyPID(t *testing.T) {
	server := newStopVMTestServer(t)
	pid := startStopVMTestProcess(t)
	writeRunningVMCgroup(t, filepath.Join(cgroupFSRoot, "system.slice", "srv-vm-runner.service"), filepath.Join(firecrackerVMRootCgroupName, "demo"), pid)

	oldRequest := requestGuestShutdown
	oldWait := waitForProcessExit
	oldForce := forceStopProcess
	oldKillNow := killProcessNow
	t.Cleanup(func() {
		requestGuestShutdown = oldRequest
		waitForProcessExit = oldWait
		forceStopProcess = oldForce
		killProcessNow = oldKillNow
	})

	requestGuestShutdown = func(_ context.Context, socketPath string) error {
		return nil
	}
	waitForProcessExit = func(waitPID int, timeout time.Duration) error {
		return errProcessExitTimeout
	}
	forceStopProcess = func(pid int) error {
		t.Fatalf("forceStopProcess(%d) should not be used after a graceful shutdown timeout", pid)
		return nil
	}
	var killedPID int
	killProcessNow = func(pid int) error {
		killedPID = pid
		return nil
	}

	if err := server.stopVM(context.Background(), StopRequest{Name: "demo", PID: pid}); err == nil {
		t.Fatal("unverified legacy stop succeeded")
	}
	if killedPID != 0 || !processExists(pid) {
		t.Fatal("unverified process signaled")
	}
}

func TestListRunningVMsEnumeratesFixedAndPooledCgroups(t *testing.T) {
	server, _, serviceCgroup := newRunnerShutdownTestServer(t)
	alphaPID := startStopVMTestProcess(t)
	betaPID := startStopVMTestProcess(t)
	writeRunningVMCgroup(t, serviceCgroup, filepath.Join(firecrackerVMRootCgroupName, "alpha"), alphaPID)
	writeRunningVMCgroup(t, serviceCgroup, filepath.Join(firecrackerPoolRootCgroupName, "pool-a", "beta"), betaPID)
	writeInstanceDir(t, server.config.InstancesDir, "alpha")
	writeInstanceDir(t, server.config.InstancesDir, "beta")

	vms, err := server.listRunningVMs()
	if err != nil {
		t.Fatalf("listRunningVMs(): %v", err)
	}
	got := make(map[string]runningVM, len(vms))
	for _, vm := range vms {
		got[vm.Name] = vm
	}
	for name, wantPID := range map[string]int{"alpha": alphaPID, "beta": betaPID} {
		vm, ok := got[name]
		if !ok {
			t.Fatalf("listRunningVMs() missing %s in %#v", name, vms)
		}
		if !reflect.DeepEqual(vm.PIDs, []int{wantPID}) {
			t.Fatalf("%s PIDs = %#v, want [%d]", name, vm.PIDs, wantPID)
		}
		wantSocket := filepath.Join(server.config.InstancesDir, name, "firecracker.sock")
		if vm.SocketPath != wantSocket {
			t.Fatalf("%s socket = %q, want %q", name, vm.SocketPath, wantSocket)
		}
	}
}

func TestShutdownRunningVMsDrainsInParallelWithConcurrencyLimit(t *testing.T) {
	server, _, serviceCgroup := newRunnerShutdownTestServer(t)
	server.config.InstancesDir = shortReceiptDir(t)
	pids := make(map[string]int)
	exited := make(map[string]<-chan struct{})
	const vmCount = runnerShutdownConcurrency + 4
	for i := range vmCount {
		name := "vm-" + strconv.Itoa(i)
		pid, done := startReceiptSocketProcess(t, server.config, name)
		path := filepath.Join(server.config.InstancesDir, name, "firecracker.sock")
		pids[path], exited[path] = pid, done
		writeRunningVMCgroup(t, serviceCgroup, filepath.Join(firecrackerVMRootCgroupName, name), pid)
	}

	oldRequest := requestGuestShutdown
	oldForce := forceStopProcess
	oldKillNow := killProcessNow
	oldRemove := removePath
	t.Cleanup(func() {
		requestGuestShutdown = oldRequest
		forceStopProcess = oldForce
		killProcessNow = oldKillNow
		removePath = oldRemove
	})

	entered := make(chan struct{}, vmCount)
	release := make(chan struct{})
	var mu sync.Mutex
	active := 0
	maxActive := 0
	requestGuestShutdown = func(ctx context.Context, path string) error {
		mu.Lock()
		active++
		if active > maxActive {
			maxActive = active
		}
		mu.Unlock()
		entered <- struct{}{}
		<-release
		mu.Lock()
		active--
		mu.Unlock()
		if err := syscall.Kill(pids[path], syscall.SIGKILL); err != nil {
			return err
		}
		// The fake cgroup retains its PID; wait for reaping so a zombie cannot
		// be mistaken for a live runtime during the runner's cleanup checks.
		select {
		case <-exited[path]:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	forceStopProcess = func(pid int) error {
		t.Fatalf("forceStopProcess(%d) should not be called after graceful runner shutdown", pid)
		return nil
	}
	killProcessNow = func(pid int) error {
		t.Fatalf("killProcessNow(%d) should not be called after graceful runner shutdown", pid)
		return nil
	}
	removePath = func(path string) error { return os.RemoveAll(path) }

	done := make(chan error, 1)
	go func() {
		done <- server.shutdownRunningVMs(context.Background())
	}()
	for range runnerShutdownConcurrency {
		select {
		case <-entered:
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for initial concurrent shutdown requests")
		}
	}
	select {
	case <-entered:
		t.Fatalf("shutdown concurrency exceeded limit %d", runnerShutdownConcurrency)
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("shutdownRunningVMs(): %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("shutdownRunningVMs() did not finish")
	}
	if maxActive != runnerShutdownConcurrency {
		t.Fatalf("max concurrent shutdowns = %d, want %d", maxActive, runnerShutdownConcurrency)
	}
}

func TestShutdownRunningVMRejectsUnverifiedRuntime(t *testing.T) {
	server, _, serviceCgroup := newRunnerShutdownTestServer(t)
	pid := startStopVMTestProcess(t)
	writeRunningVMCgroup(t, serviceCgroup, filepath.Join(firecrackerVMRootCgroupName, "demo"), pid)
	writeInstanceDir(t, server.config.InstancesDir, "demo")

	oldRequest := requestGuestShutdown
	oldWait := waitForProcessExit
	oldForce := forceStopProcess
	oldKillNow := killProcessNow
	oldRemove := removePath
	t.Cleanup(func() {
		requestGuestShutdown = oldRequest
		waitForProcessExit = oldWait
		forceStopProcess = oldForce
		killProcessNow = oldKillNow
		removePath = oldRemove
	})

	requestGuestShutdown = func(context.Context, string) error { return nil }
	waitForProcessExit = func(int, time.Duration) error { return errProcessExitTimeout }
	forceStopProcess = func(pid int) error {
		t.Fatalf("forceStopProcess(%d) should not be used after graceful shutdown timeout", pid)
		return nil
	}
	var killedPID int
	killProcessNow = func(pid int) error {
		killedPID = pid
		return nil
	}
	removePath = func(path string) error { return os.RemoveAll(path) }

	if err := server.shutdownRunningVM(context.Background(), runningVM{
		Name:       "demo",
		CgroupPath: filepath.Join(serviceCgroup, firecrackerVMRootCgroupName, "demo"),
		SocketPath: filepath.Join(server.config.InstancesDir, "demo", "firecracker.sock"),
		PIDs:       []int{pid},
	}); err == nil {
		t.Fatal("unverified drain succeeded")
	}
	if killedPID != 0 || !processExists(pid) {
		t.Fatal("unverified process signaled")
	}
}

func TestShutdownRunningVMPreservesUnverifiedCgroupPath(t *testing.T) {
	server, _, serviceCgroup := newRunnerShutdownTestServer(t)
	pid := startStopVMTestProcess(t)
	fixedCgroup := filepath.Join(serviceCgroup, firecrackerVMRootCgroupName, "demo")
	pooledCgroup := filepath.Join(serviceCgroup, firecrackerPoolRootCgroupName, "pool-a", "demo")
	writeRunningVMCgroup(t, serviceCgroup, filepath.Join(firecrackerVMRootCgroupName, "demo"))
	writeRunningVMCgroup(t, serviceCgroup, filepath.Join(firecrackerPoolRootCgroupName, "pool-a", "demo"), pid)
	writeInstanceDir(t, server.config.InstancesDir, "demo")

	oldRequest := requestGuestShutdown
	oldWait := waitForProcessExit
	oldForce := forceStopProcess
	oldKillNow := killProcessNow
	oldRemove := removePath
	t.Cleanup(func() {
		requestGuestShutdown = oldRequest
		waitForProcessExit = oldWait
		forceStopProcess = oldForce
		killProcessNow = oldKillNow
		removePath = oldRemove
	})

	requestGuestShutdown = func(context.Context, string) error { return nil }
	waitForProcessExit = func(int, time.Duration) error { return nil }
	forceStopProcess = func(pid int) error {
		t.Fatalf("forceStopProcess(%d) should not be called after graceful runner shutdown", pid)
		return nil
	}
	killProcessNow = func(pid int) error {
		t.Fatalf("killProcessNow(%d) should not be called after graceful runner shutdown", pid)
		return nil
	}
	var removed []string
	removePath = func(path string) error {
		removed = append(removed, path)
		return os.RemoveAll(path)
	}

	if err := server.shutdownRunningVM(context.Background(), runningVM{
		Name:       "demo",
		CgroupPath: pooledCgroup,
		SocketPath: filepath.Join(server.config.InstancesDir, "demo", "firecracker.sock"),
		PIDs:       []int{pid},
	}); err == nil {
		t.Fatal("unverified drain succeeded")
	}
	if len(removed) != 0 {
		t.Fatalf("removed unverified cgroups: %#v", removed)
	}
	if _, err := os.Stat(fixedCgroup); err != nil {
		t.Fatalf("stale fixed cgroup should not be removed: %v", err)
	}
}

func TestStopProcessWithGraceWaitsAfterSIGKILL(t *testing.T) {
	pid := startStopVMTestProcess(t)

	oldWait := waitForProcessExit
	t.Cleanup(func() {
		waitForProcessExit = oldWait
	})

	var calls []time.Duration
	waitForProcessExit = func(waitPID int, timeout time.Duration) error {
		if waitPID != pid {
			t.Fatalf("waitForProcessExit pid = %d, want %d", waitPID, pid)
		}
		calls = append(calls, timeout)
		if len(calls) == 1 {
			return errProcessExitTimeout
		}
		if timeout != postKillWaitTimeout {
			t.Fatalf("post-kill wait timeout = %s, want %s", timeout, postKillWaitTimeout)
		}
		return nil
	}

	if err := stopProcessWithGrace(pid, time.Second); err != nil {
		t.Fatalf("stopProcessWithGrace(): %v", err)
	}
	if len(calls) != 2 {
		t.Fatalf("waitForProcessExit calls = %d, want 2", len(calls))
	}
}

func TestReadUnifiedCgroupPath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cgroup")
	if err := os.WriteFile(path, []byte("12:memory:/system.slice/srv-vm-runner.service\n0::/system.slice/srv-vm-runner.service\n"), 0o644); err != nil {
		t.Fatalf("WriteFile(cgroup): %v", err)
	}

	got, err := readUnifiedCgroupPath(path)
	if err != nil {
		t.Fatalf("readUnifiedCgroupPath(): %v", err)
	}
	if got != "/system.slice/srv-vm-runner.service" {
		t.Fatalf("readUnifiedCgroupPath() = %q, want %q", got, "/system.slice/srv-vm-runner.service")
	}

	missing := filepath.Join(t.TempDir(), "missing-cgroup")
	if err := os.WriteFile(missing, []byte("12:memory:/system.slice/srv-vm-runner.service\n"), 0o644); err != nil {
		t.Fatalf("WriteFile(missing): %v", err)
	}
	if _, err := readUnifiedCgroupPath(missing); err == nil {
		t.Fatalf("readUnifiedCgroupPath() unexpectedly accepted a file without a unified entry")
	}
}

func TestDelegatedCgroupRootStripsSystemdControlCgroup(t *testing.T) {
	oldCurrent := currentCgroupPath
	t.Cleanup(func() {
		currentCgroupPath = oldCurrent
	})

	currentCgroupPath = func() (string, error) {
		return "/system.slice/srv-vm-runner.service/control", nil
	}
	server := NewServer(slog.New(slog.NewTextHandler(io.Discard, nil)), ServerConfig{})
	got, err := server.delegatedCgroupRoot()
	if err != nil {
		t.Fatalf("delegatedCgroupRoot(): %v", err)
	}
	if got != "/system.slice/srv-vm-runner.service" {
		t.Fatalf("delegatedCgroupRoot() = %q, want service root", got)
	}
}

func TestDelegatedCgroupRootUsesConfiguredRoot(t *testing.T) {
	oldCurrent := currentCgroupPath
	t.Cleanup(func() {
		currentCgroupPath = oldCurrent
	})
	currentCgroupPath = func() (string, error) {
		return "", errors.New("current cgroup should not be read")
	}
	server := NewServer(slog.New(slog.NewTextHandler(io.Discard, nil)), ServerConfig{CgroupRoot: "/system.slice/srv-vm-runner.service"})
	got, err := server.delegatedCgroupRoot()
	if err != nil {
		t.Fatalf("delegatedCgroupRoot(): %v", err)
	}
	if got != "/system.slice/srv-vm-runner.service" {
		t.Fatalf("delegatedCgroupRoot() = %q, want configured root", got)
	}
}

func TestDetectJailerCgroupVersion(t *testing.T) {
	oldCurrent := currentCgroupPath
	t.Cleanup(func() {
		currentCgroupPath = oldCurrent
	})

	currentCgroupPath = func() (string, error) {
		return "/system.slice/srv-vm-runner.service", nil
	}
	if got := detectJailerCgroupVersion(); got != "2" {
		t.Fatalf("detectJailerCgroupVersion() = %q, want %q", got, "2")
	}

	currentCgroupPath = func() (string, error) {
		return "", errors.New("no unified hierarchy")
	}
	if got := detectJailerCgroupVersion(); got != "1" {
		t.Fatalf("detectJailerCgroupVersion() = %q, want %q", got, "1")
	}
}

func TestDisabledJailerNumaNodeOmitsCpusetCgroups(t *testing.T) {
	args := firecracker.NewJailerCommandBuilder().
		WithID("demo").
		WithUID(123).
		WithGID(456).
		WithNumaNode(disabledJailerNumaNode).
		WithExecFile("/usr/bin/firecracker").
		WithCgroupVersion("2").
		Args()

	want := []string{
		"--id", "demo",
		"--uid", "123",
		"--gid", "456",
		"--exec-file", "/usr/bin/firecracker",
		"--cgroup-version", "2",
	}
	if !reflect.DeepEqual(args, want) {
		t.Fatalf("JailerCommandBuilder.Args() = %#v, want %#v", args, want)
	}
}

func TestBuildJailedVMCommandIncludesResourceLimits(t *testing.T) {
	server := NewServer(slog.New(slog.NewTextHandler(io.Discard, nil)), ServerConfig{
		FirecrackerBinary: "/usr/bin/firecracker",
		JailerBinary:      "/usr/bin/jailer",
		JailerBaseDir:     "/var/lib/srv/jailer",
		JailerUID:         123,
		JailerGID:         456,
		InstancesDir:      "/var/lib/srv/instances",
		KernelPath:        "/var/lib/srv/images/arch-base/vmlinux",
		VMPIDsMax:         321,
	})

	cmd, err := server.buildJailedVMCommand(
		context.Background(),
		StartRequest{Name: "demo", VCPUCount: 2, MemoryMiB: 1024},
		"firecracker.sock",
		"system.slice/srv-vm-runner.service/firecracker-vms",
		io.Discard,
	)
	if err != nil {
		t.Fatalf("buildJailedVMCommand(): %v", err)
	}

	want := []string{
		"/usr/bin/jailer",
		"--id", "demo",
		"--uid", "123",
		"--gid", "456",
		"--exec-file", "/usr/bin/firecracker",
		"--cgroup-version", "2",
		"--chroot-base-dir", "/var/lib/srv/jailer",
		"--parent-cgroup", "system.slice/srv-vm-runner.service/firecracker-vms",
		"--cgroup", "cpu.max=200000 100000",
		"--cgroup", "memory.max=1342177280",
		"--cgroup", "memory.swap.max=0",
		"--cgroup", "pids.max=321",
		"--",
		"--enable-pci",
		"--api-sock", "firecracker.sock",
	}
	if !reflect.DeepEqual(cmd.Args, want) {
		t.Fatalf("buildJailedVMCommand() args = %#v, want %#v", cmd.Args, want)
	}
}

func TestFixedMemoryLimitBytesIncludesHostOverhead(t *testing.T) {
	for _, tt := range []struct {
		name      string
		memoryMiB int64
		wantBytes int64
	}{
		{name: "non-positive", memoryMiB: 0, wantBytes: 0},
		{name: "floor", memoryMiB: 1024, wantBytes: 1280 << 20},
		{name: "sixteenth", memoryMiB: 8192, wantBytes: 8704 << 20},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := FixedMemoryLimitBytes(tt.memoryMiB); got != tt.wantBytes {
				t.Fatalf("FixedMemoryLimitBytes(%d) = %d, want %d", tt.memoryMiB, got, tt.wantBytes)
			}
		})
	}
}

func TestPrepareFirecrackerCgroupParentMovesRunnerAndEnablesControllers(t *testing.T) {
	oldRoot := cgroupFSRoot
	oldCurrent := currentCgroupPath
	oldCreateDirAll := createDirAll
	t.Cleanup(func() {
		cgroupFSRoot = oldRoot
		currentCgroupPath = oldCurrent
		createDirAll = oldCreateDirAll
	})

	cgroupFSRoot = t.TempDir()
	serviceRel := "/system.slice/srv-vm-runner.service"
	servicePath := filepath.Join(cgroupFSRoot, "system.slice", "srv-vm-runner.service")
	seedCgroup := func(path string) error {
		if err := os.WriteFile(filepath.Join(path, "cgroup.controllers"), []byte("cpu memory pids"), 0o644); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(path, "cgroup.subtree_control"), nil, 0o644); err != nil {
			return err
		}
		return nil
	}
	createDirAll = func(path string, mode os.FileMode) error {
		if err := os.MkdirAll(path, mode); err != nil {
			return err
		}
		if strings.HasPrefix(path, cgroupFSRoot) {
			if err := seedCgroup(path); err != nil {
				return err
			}
		}
		return nil
	}
	if err := createDirAll(servicePath, 0o755); err != nil {
		t.Fatalf("createDirAll(servicePath): %v", err)
	}
	currentCgroupPath = func() (string, error) {
		return serviceRel, nil
	}

	server := NewServer(slog.New(slog.NewTextHandler(io.Discard, nil)), ServerConfig{
		FirecrackerBinary: "/usr/bin/firecracker",
		JailerBinary:      "/usr/bin/jailer",
		JailerBaseDir:     "/var/lib/srv/jailer",
		JailerUID:         123,
		JailerGID:         456,
		InstancesDir:      "/var/lib/srv/instances",
		KernelPath:        "/var/lib/srv/images/arch-base/vmlinux",
	})

	parent, err := server.prepareFirecrackerCgroupParent()
	if err != nil {
		t.Fatalf("prepareFirecrackerCgroupParent(): %v", err)
	}
	if parent != "system.slice/srv-vm-runner.service/firecracker-vms" {
		t.Fatalf("prepareFirecrackerCgroupParent() = %q", parent)
	}

	supervisorProcs, err := os.ReadFile(filepath.Join(servicePath, firecrackerSupervisorCgroupName, "cgroup.procs"))
	if err != nil {
		t.Fatalf("ReadFile(supervisor cgroup.procs): %v", err)
	}
	if strings.TrimSpace(string(supervisorProcs)) != strconv.Itoa(os.Getpid()) {
		t.Fatalf("supervisor cgroup.procs = %q, want %d", strings.TrimSpace(string(supervisorProcs)), os.Getpid())
	}

	for _, path := range []string{
		filepath.Join(servicePath, "cgroup.subtree_control"),
		filepath.Join(servicePath, firecrackerVMRootCgroupName, "cgroup.subtree_control"),
	} {
		payload, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("ReadFile(%s): %v", path, err)
		}
		if got := strings.Fields(string(payload)); !reflect.DeepEqual(got, []string{"+cpu", "+memory", "+pids"}) {
			t.Fatalf("%s = %#v, want [+cpu +memory +pids]", path, got)
		}
	}
}

func TestReadInstanceMetricsReadsVMResourcesFromCgroup(t *testing.T) {
	oldRoot := cgroupFSRoot
	oldCurrent := currentCgroupPath
	oldReadTextFile := readTextFile
	t.Cleanup(func() {
		cgroupFSRoot = oldRoot
		currentCgroupPath = oldCurrent
		readTextFile = oldReadTextFile
	})

	cgroupFSRoot = t.TempDir()
	currentCgroupPath = func() (string, error) {
		return "/system.slice/srv-vm-runner.service", nil
	}
	server := NewServer(slog.New(slog.NewTextHandler(io.Discard, nil)), ServerConfig{
		FirecrackerBinary: "/usr/bin/firecracker",
		InstancesDir:      "/var/lib/srv/instances",
		KernelPath:        "/var/lib/srv/images/arch-base/vmlinux",
	})
	cgroupPath := filepath.Join(cgroupFSRoot, "system.slice", "srv-vm-runner.service", firecrackerVMRootCgroupName, "demo")
	if err := os.MkdirAll(cgroupPath, 0o755); err != nil {
		t.Fatalf("MkdirAll(cgroupPath): %v", err)
	}
	for path, payload := range map[string]string{
		filepath.Join(cgroupPath, "cpu.stat"):       "usage_usec 12345\nuser_usec 10000\nsystem_usec 2345\n",
		filepath.Join(cgroupPath, "memory.current"): "268435456\n",
		filepath.Join(cgroupPath, "memory.max"):     "1073741824\n",
	} {
		if err := os.WriteFile(path, []byte(payload), 0o644); err != nil {
			t.Fatalf("WriteFile(%s): %v", path, err)
		}
	}

	metrics, err := server.readInstanceMetrics(context.Background(), MetricsRequest{Name: "demo"})
	if err != nil {
		t.Fatalf("readInstanceMetrics(): %v", err)
	}
	if metrics.CPUUsageUsec != 12345 || metrics.MemoryCurrentBytes != 256<<20 || metrics.MemoryLimitBytes != 1024<<20 {
		t.Fatalf("readInstanceMetrics() = %#v", metrics)
	}
}

func TestHandleMetricsReturnsNotFoundForMissingCgroup(t *testing.T) {
	server := NewServer(slog.New(slog.NewTextHandler(io.Discard, nil)), ServerConfig{
		FirecrackerBinary: "/usr/bin/firecracker",
		InstancesDir:      "/var/lib/srv/instances",
		KernelPath:        "/var/lib/srv/images/arch-base/vmlinux",
	})
	server.metrics = func(context.Context, MetricsRequest) (MetricsResponse, error) {
		return MetricsResponse{}, os.ErrNotExist
	}

	req := httptest.NewRequest(http.MethodPost, "/vm/metrics", strings.NewReader(`{"name":"demo"}`))
	w := httptest.NewRecorder()
	server.handleMetrics(w, req)

	if w.Code != http.StatusNotFound {
		t.Fatalf("handleMetrics() status = %d, want %d", w.Code, http.StatusNotFound)
	}
}

func TestReadInt64FileAcceptsMax(t *testing.T) {
	path := filepath.Join(t.TempDir(), "memory.max")
	if err := os.WriteFile(path, []byte("max\n"), 0o644); err != nil {
		t.Fatalf("WriteFile(memory.max): %v", err)
	}
	got, err := readInt64File(path)
	if err != nil {
		t.Fatalf("readInt64File(): %v", err)
	}
	if got != 0 {
		t.Fatalf("readInt64File(max) = %d, want 0", got)
	}
}

func int64Ptr(value int64) *int64 {
	return &value
}

func TestReadInstanceMetricsFindsPooledCgroupWithoutRequestMetadata(t *testing.T) {
	oldRoot := cgroupFSRoot
	oldCurrent := currentCgroupPath
	t.Cleanup(func() {
		cgroupFSRoot = oldRoot
		currentCgroupPath = oldCurrent
	})

	cgroupFSRoot = t.TempDir()
	serviceRel := "/system.slice/srv-vm-runner.service"
	currentCgroupPath = func() (string, error) {
		return serviceRel, nil
	}

	pooledPath := filepath.Join(cgroupFSRoot, "system.slice", "srv-vm-runner.service", firecrackerPoolRootCgroupName, "pool-a", "demo")
	if err := os.MkdirAll(pooledPath, 0o755); err != nil {
		t.Fatalf("MkdirAll(pooledPath): %v", err)
	}
	for path, payload := range map[string]string{
		filepath.Join(pooledPath, "cpu.stat"):       "usage_usec 54321\nuser_usec 50000\nsystem_usec 4321\n",
		filepath.Join(pooledPath, "memory.current"): "134217728\n",
		filepath.Join(pooledPath, "memory.max"):     "1073741824\n",
	} {
		if err := os.WriteFile(path, []byte(payload), 0o644); err != nil {
			t.Fatalf("WriteFile(%s): %v", path, err)
		}
	}

	server := NewServer(slog.New(slog.NewTextHandler(io.Discard, nil)), ServerConfig{
		FirecrackerBinary: "/usr/bin/firecracker",
		JailerBinary:      "/usr/bin/jailer",
		JailerBaseDir:     "/var/lib/srv/jailer",
		JailerUID:         123,
		JailerGID:         456,
		InstancesDir:      "/var/lib/srv/instances",
		KernelPath:        "/var/lib/srv/images/arch-base/vmlinux",
	})

	metrics, err := server.readInstanceMetrics(context.Background(), MetricsRequest{Name: "demo"})
	if err != nil {
		t.Fatalf("readInstanceMetrics(): %v", err)
	}
	if metrics.CPUUsageUsec != 54321 || metrics.MemoryCurrentBytes != 128<<20 || metrics.MemoryLimitBytes != 1024<<20 {
		t.Fatalf("readInstanceMetrics() = %#v", metrics)
	}
}

func TestValidateJailedFirecrackerBinary(t *testing.T) {
	t.Run("accepts static elf without interpreter", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "firecracker-static")
		if err := writeTestELF(path, ""); err != nil {
			t.Fatalf("writeTestELF(static): %v", err)
		}
		if err := validateJailedFirecrackerBinary(path); err != nil {
			t.Fatalf("validateJailedFirecrackerBinary(static): %v", err)
		}
	})

	t.Run("rejects dynamic elf with interpreter", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "firecracker-dynamic")
		const interp = "/lib64/ld-linux-x86-64.so.2"
		if err := writeTestELF(path, interp); err != nil {
			t.Fatalf("writeTestELF(dynamic): %v", err)
		}
		err := validateJailedFirecrackerBinary(path)
		if err == nil {
			t.Fatal("validateJailedFirecrackerBinary(dynamic) unexpectedly succeeded")
		}
		if !strings.Contains(err.Error(), interp) {
			t.Fatalf("validateJailedFirecrackerBinary(dynamic) error = %q, want interpreter %q", err, interp)
		}
	})
}

func TestServerCleanupFirecrackerCgroupPropagatesBusyLeaf(t *testing.T) {
	oldRoot := cgroupFSRoot
	oldCurrent := currentCgroupPath
	oldRemove := removePath
	t.Cleanup(func() {
		cgroupFSRoot = oldRoot
		currentCgroupPath = oldCurrent
		removePath = oldRemove
	})

	cgroupFSRoot = t.TempDir()
	serviceRel := "/system.slice/srv-vm-runner.service"
	currentCgroupPath = func() (string, error) {
		return serviceRel, nil
	}

	serviceCgroup := filepath.Join(cgroupFSRoot, "system.slice", "srv-vm-runner.service")
	cgroupPath := filepath.Join(serviceCgroup, firecrackerVMRootCgroupName, "demo")
	if err := os.MkdirAll(cgroupPath, 0o755); err != nil {
		t.Fatalf("MkdirAll(demo): %v", err)
	}

	server := NewServer(slog.New(slog.NewTextHandler(io.Discard, nil)), ServerConfig{
		FirecrackerBinary: "/usr/bin/firecracker",
		JailerBinary:      "/usr/bin/jailer",
		JailerBaseDir:     "/var/lib/srv/jailer",
		JailerUID:         123,
		JailerGID:         456,
		InstancesDir:      "/var/lib/srv/instances",
		KernelPath:        "/var/lib/srv/images/arch-base/vmlinux",
	})

	var removed []string
	removePath = func(path string) error {
		removed = append(removed, path)
		if path == cgroupPath {
			return syscall.ENOTEMPTY
		}
		return os.Remove(path)
	}

	err := server.cleanupFirecrackerCgroup("demo")
	if err == nil || !errors.Is(err, syscall.ENOTEMPTY) {
		t.Fatalf("cleanupFirecrackerCgroup() error = %v, want ENOTEMPTY", err)
	}
	if len(removed) != 1 || removed[0] != cgroupPath {
		t.Fatalf("cleanupFirecrackerCgroup() removed %#v, want only %q", removed, cgroupPath)
	}
}

func TestServerCleanupFirecrackerCgroupKeepsPooledParent(t *testing.T) {
	oldRoot := cgroupFSRoot
	oldCurrent := currentCgroupPath
	oldRemove := removePath
	t.Cleanup(func() {
		cgroupFSRoot = oldRoot
		currentCgroupPath = oldCurrent
		removePath = oldRemove
	})

	cgroupFSRoot = t.TempDir()
	serviceRel := "/system.slice/srv-vm-runner.service"
	currentCgroupPath = func() (string, error) {
		return serviceRel, nil
	}

	serviceCgroup := filepath.Join(cgroupFSRoot, "system.slice", "srv-vm-runner.service")
	poolPath := filepath.Join(serviceCgroup, firecrackerPoolRootCgroupName, "pool-a")
	cgroupPath := filepath.Join(poolPath, "demo")
	if err := os.MkdirAll(cgroupPath, 0o755); err != nil {
		t.Fatalf("MkdirAll(demo): %v", err)
	}

	server := NewServer(slog.New(slog.NewTextHandler(io.Discard, nil)), ServerConfig{
		FirecrackerBinary: "/usr/bin/firecracker",
		JailerBinary:      "/usr/bin/jailer",
		JailerBaseDir:     "/var/lib/srv/jailer",
		JailerUID:         123,
		JailerGID:         456,
		InstancesDir:      "/var/lib/srv/instances",
		KernelPath:        "/var/lib/srv/images/arch-base/vmlinux",
	})

	var removed []string
	removePath = func(path string) error {
		removed = append(removed, path)
		return os.Remove(path)
	}

	if err := server.cleanupFirecrackerCgroup("demo"); err != nil {
		t.Fatalf("cleanupFirecrackerCgroup(): %v", err)
	}
	if len(removed) != 1 || removed[0] != cgroupPath {
		t.Fatalf("cleanupFirecrackerCgroup() removed %#v, want only %q", removed, cgroupPath)
	}
	if _, err := os.Stat(poolPath); err != nil {
		t.Fatalf("pooled parent cgroup should remain after leaf cleanup: %v", err)
	}
}

func TestServerDeleteMemoryPoolCgroupRemovesPoolParent(t *testing.T) {
	oldRoot := cgroupFSRoot
	oldCurrent := currentCgroupPath
	oldRemove := removePath
	t.Cleanup(func() {
		cgroupFSRoot = oldRoot
		currentCgroupPath = oldCurrent
		removePath = oldRemove
	})

	cgroupFSRoot = t.TempDir()
	serviceRel := "/system.slice/srv-vm-runner.service"
	currentCgroupPath = func() (string, error) {
		return serviceRel, nil
	}

	serviceCgroup := filepath.Join(cgroupFSRoot, "system.slice", "srv-vm-runner.service")
	poolPath := filepath.Join(serviceCgroup, firecrackerPoolRootCgroupName, "pool-a")
	if err := os.MkdirAll(poolPath, 0o755); err != nil {
		t.Fatalf("MkdirAll(pool): %v", err)
	}

	server := NewServer(slog.New(slog.NewTextHandler(io.Discard, nil)), ServerConfig{
		FirecrackerBinary: "/usr/bin/firecracker",
		JailerBinary:      "/usr/bin/jailer",
		JailerBaseDir:     "/var/lib/srv/jailer",
		JailerUID:         123,
		JailerGID:         456,
		InstancesDir:      "/var/lib/srv/instances",
		KernelPath:        "/var/lib/srv/images/arch-base/vmlinux",
	})

	var removed []string
	removePath = func(path string) error {
		removed = append(removed, path)
		return os.Remove(path)
	}

	if err := server.deleteMemoryPoolCgroup(context.Background(), MemoryPoolRequest{Name: "pool-a"}); err != nil {
		t.Fatalf("deleteMemoryPoolCgroup(): %v", err)
	}
	if len(removed) != 1 || removed[0] != poolPath {
		t.Fatalf("deleteMemoryPoolCgroup() removed %#v, want only %q", removed, poolPath)
	}
	if _, err := os.Stat(poolPath); !os.IsNotExist(err) {
		t.Fatalf("pool cgroup should be removed, stat err = %v", err)
	}

	if err := server.deleteMemoryPoolCgroup(context.Background(), MemoryPoolRequest{Name: "pool-a"}); err != nil {
		t.Fatalf("deleteMemoryPoolCgroup() should ignore missing pools: %v", err)
	}
}

func TestResizeMemoryPoolOverUnixSocket(t *testing.T) {
	oldRoot, oldCurrent := cgroupFSRoot, currentCgroupPath
	t.Cleanup(func() { cgroupFSRoot, currentCgroupPath = oldRoot, oldCurrent })
	cgroupFSRoot = t.TempDir()
	currentCgroupPath = func() (string, error) { return "/runner", nil }
	server := NewServer(nil, ServerConfig{InstancesDir: t.TempDir()})
	dir, err := os.MkdirTemp("", "srv-pool-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "runner.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	httpServer := &http.Server{Handler: server.Handler()}
	go func() { _ = httpServer.Serve(listener) }()
	t.Cleanup(func() { _ = httpServer.Close() })
	client := NewClient(socket)
	for _, tc := range []struct {
		name                                   string
		limit, current                         string
		target                                 int64
		running, absent, missingUsage, wantErr bool
	}{
		{name: "floor boundary", limit: "1073741824", current: "536870912", target: 768 * miBBytes, running: true},
		{name: "one byte too busy", limit: "1073741824", current: "536870913", target: 768 * miBBytes, running: true, wantErr: true},
		{name: "percentage boundary", limit: "10737418240", current: "4831838208", target: 5 * 1024 * miBBytes, running: true},
		{name: "percentage exceeded", limit: "10737418240", current: "4831838209", target: 5 * 1024 * miBBytes, running: true, wantErr: true},
		{name: "grow busy", limit: "1073741824", current: "1073741824", target: 1536 * miBBytes, running: true},
		{name: "same size busy", limit: "1073741824", current: "1073741824", target: 1024 * miBBytes, running: true},
		{name: "unlimited busy", limit: "max", current: "1073741824", target: 768 * miBBytes, running: true, wantErr: true},
		{name: "missing usage", limit: "1073741824", target: 768 * miBBytes, missingUsage: true, wantErr: true},
		{name: "invalid usage", limit: "1073741824", current: "max", target: 768 * miBBytes, wantErr: true},
		{name: "negative usage", limit: "1073741824", current: "-1", target: 768 * miBBytes, wantErr: true},
		{name: "empty tiny pool", limit: "1073741824", current: "0", target: 1},
		{name: "never started", target: 768 * miBBytes, absent: true},
		{name: "missing live cgroup", target: 768 * miBBytes, absent: true, running: true, wantErr: true},
		{name: "zero", limit: "1073741824", current: "0", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(cgroupFSRoot, "runner", firecrackerPoolRootCgroupName, "pool-a")
			if err := os.RemoveAll(path); err != nil {
				t.Fatal(err)
			}
			if !tc.absent {
				if err := os.MkdirAll(path, 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(path, "memory.max"), []byte(tc.limit), 0644); err != nil {
					t.Fatal(err)
				}
				if !tc.missingUsage {
					if err := os.WriteFile(filepath.Join(path, "memory.current"), []byte(tc.current), 0644); err != nil {
						t.Fatal(err)
					}
				}
			}
			err := client.ResizeMemoryPool(context.Background(), ResizeMemoryPoolRequest{RequestID: uuid.NewString(), Name: "pool-a", SizeBytes: tc.target, Running: tc.running})
			if (err != nil) != tc.wantErr {
				t.Fatalf("error = %v, wantErr %v", err, tc.wantErr)
			}
			if tc.absent {
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Fatalf("unexpected cgroup creation: %v", err)
				}
				return
			}
			limit, err := os.ReadFile(filepath.Join(path, "memory.max"))
			if err != nil {
				t.Fatal(err)
			}
			want := tc.limit
			if !tc.wantErr {
				want = fmt.Sprint(tc.target)
			}
			if string(limit) != want {
				t.Fatalf("limit = %s, want %s", limit, want)
			}
		})
	}
}

func TestCanceledPoolResizeCannotOverwriteNewerLimit(t *testing.T) {
	oldRoot, oldCurrent := cgroupFSRoot, currentCgroupPath
	t.Cleanup(func() { cgroupFSRoot, currentCgroupPath = oldRoot, oldCurrent })
	cgroupFSRoot = t.TempDir()
	currentCgroupPath = func() (string, error) { return "/runner", nil }
	cfg := ServerConfig{InstancesDir: t.TempDir()}
	path := filepath.Join(cgroupFSRoot, "runner", firecrackerPoolRootCgroupName, "pool-a")
	if err := os.MkdirAll(path, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, "memory.max"), []byte("1073741824"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, "memory.current"), []byte("0"), 0644); err != nil {
		t.Fatal(err)
	}
	arrived, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var mu sync.Mutex
	first := true
	server := NewServer(nil, cfg)
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		delay := first
		first = false
		mu.Unlock()
		if delay {
			// Consume the request before canceling the connection. Hold it before
			// the operation lock, so a retry can complete ahead of this handler.
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			close(arrived)
			<-release
			// A fresh server also proves receipts survive runner restart.
			NewServer(nil, cfg).Handler().ServeHTTP(w, r)
			close(finished)
			return
		}
		server.Handler().ServeHTTP(w, r)
	}))
	t.Cleanup(httpServer.Close)
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	client := NewClient("")
	client.baseURL, client.httpClient = httpServer.URL, httpServer.Client()
	a := ResizeMemoryPoolRequest{RequestID: uuid.NewString(), Name: "pool-a", SizeBytes: 2 << 30, Running: true}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- client.ResizeMemoryPool(ctx, a) }()
	<-arrived
	cancel()
	if err := <-done; err == nil {
		t.Fatal("canceled request succeeded")
	}
	if err := client.ResizeMemoryPool(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	b := ResizeMemoryPoolRequest{RequestID: uuid.NewString(), Name: "pool-a", SizeBytes: 1 << 30, Running: true}
	if err := client.ResizeMemoryPool(context.Background(), b); err != nil {
		t.Fatal(err)
	}
	releaseOnce.Do(func() { close(release) })
	<-finished
	limit, err := os.ReadFile(filepath.Join(path, "memory.max"))
	if err != nil || string(limit) != "1073741824" {
		t.Fatalf("stale request overwrote newer limit: %s, %v", limit, err)
	}
	// A replacement pool must also be immune to old requests by name.
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(path, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, "memory.max"), []byte("3221225472"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := client.ResizeMemoryPool(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	limit, err = os.ReadFile(filepath.Join(path, "memory.max"))
	if err != nil || string(limit) != "3221225472" {
		t.Fatalf("old request modified replacement pool: %s, %v", limit, err)
	}
	changed := a
	changed.SizeBytes = 4 << 30
	if err := client.ResizeMemoryPool(context.Background(), changed); err == nil {
		t.Fatal("reused operation ID accepted different target")
	}
}

func TestServerConfigValidate(t *testing.T) {
	valid := ServerConfig{
		FirecrackerBinary: "/usr/bin/firecracker",
		JailerBinary:      "/usr/bin/jailer",
		JailerBaseDir:     "/var/lib/srv/jailer",
		JailerUID:         1001,
		JailerGID:         1002,
		InstancesDir:      "/var/lib/srv/instances",
		KernelPath:        "/var/lib/srv/images/arch-base/vmlinux",
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("ServerConfig.Validate(): %v", err)
	}
	for _, tc := range []struct {
		name string
		cfg  ServerConfig
	}{
		{name: "missing jailer base dir", cfg: ServerConfig{FirecrackerBinary: valid.FirecrackerBinary, JailerBinary: valid.JailerBinary, InstancesDir: valid.InstancesDir, KernelPath: valid.KernelPath, JailerUID: valid.JailerUID, JailerGID: valid.JailerGID}},
		{name: "missing instances dir", cfg: ServerConfig{FirecrackerBinary: valid.FirecrackerBinary, JailerBinary: valid.JailerBinary, JailerBaseDir: valid.JailerBaseDir, KernelPath: valid.KernelPath, JailerUID: valid.JailerUID, JailerGID: valid.JailerGID}},
		{name: "relative jailer path", cfg: ServerConfig{FirecrackerBinary: valid.FirecrackerBinary, JailerBinary: "bin/jailer", JailerBaseDir: valid.JailerBaseDir, InstancesDir: valid.InstancesDir, KernelPath: valid.KernelPath, JailerUID: valid.JailerUID, JailerGID: valid.JailerGID}},
		{name: "relative kernel path", cfg: ServerConfig{FirecrackerBinary: valid.FirecrackerBinary, JailerBinary: valid.JailerBinary, JailerBaseDir: valid.JailerBaseDir, InstancesDir: valid.InstancesDir, KernelPath: "images/vmlinux", JailerUID: valid.JailerUID, JailerGID: valid.JailerGID}},
		{name: "relative initrd path", cfg: ServerConfig{FirecrackerBinary: valid.FirecrackerBinary, JailerBinary: valid.JailerBinary, JailerBaseDir: valid.JailerBaseDir, InstancesDir: valid.InstancesDir, KernelPath: valid.KernelPath, InitrdPath: "images/initrd", JailerUID: valid.JailerUID, JailerGID: valid.JailerGID}},
		{name: "negative jailer uid", cfg: ServerConfig{FirecrackerBinary: valid.FirecrackerBinary, JailerBinary: valid.JailerBinary, JailerBaseDir: valid.JailerBaseDir, InstancesDir: valid.InstancesDir, KernelPath: valid.KernelPath, JailerUID: -1, JailerGID: valid.JailerGID}},
		{name: "negative vm pids max", cfg: ServerConfig{FirecrackerBinary: valid.FirecrackerBinary, JailerBinary: valid.JailerBinary, JailerBaseDir: valid.JailerBaseDir, InstancesDir: valid.InstancesDir, KernelPath: valid.KernelPath, JailerUID: valid.JailerUID, JailerGID: valid.JailerGID, VMPIDsMax: -1}},
	} {
		if err := tc.cfg.Validate(); err == nil {
			t.Fatalf("%s unexpectedly passed validation", tc.name)
		}
	}
	valid.ColdStorage.Host = "storage.example"
	if err := valid.Validate(); err == nil {
		t.Fatal("enabled cold storage without protected credentials passed validation")
	}
}

func TestResolveInstanceRuntimePaths(t *testing.T) {
	got, err := resolveInstanceRuntimePaths("/var/lib/srv/instances", "demo")
	if err != nil {
		t.Fatalf("resolveInstanceRuntimePaths(): %v", err)
	}
	want := instanceRuntimePaths{
		SocketPath: "/var/lib/srv/instances/demo/firecracker.sock",
		LogPath:    "/var/lib/srv/instances/demo/firecracker.log",
		SerialLog:  "/var/lib/srv/instances/demo/serial.log",
		RootFSPath: "/var/lib/srv/instances/demo/disk/rootfs.img",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("resolveInstanceRuntimePaths() = %#v, want %#v", got, want)
	}
	if _, err := resolveInstanceRuntimePaths("/var/lib/srv/instances", "nested/demo"); err == nil {
		t.Fatalf("resolveInstanceRuntimePaths() accepted an unsafe name")
	}
}

func TestResolveJailerRuntimePaths(t *testing.T) {
	got, err := resolveJailerRuntimePaths("/var/lib/srv/jailer", "/usr/bin/firecracker", "demo")
	if err != nil {
		t.Fatalf("resolveJailerRuntimePaths(): %v", err)
	}
	want := jailerRuntimePaths{
		WorkspaceDir: "/var/lib/srv/jailer/firecracker/demo",
		RootDir:      "/var/lib/srv/jailer/firecracker/demo/root",
		SocketPath:   "/var/lib/srv/jailer/firecracker/demo/root/firecracker.sock",
		LogPath:      "/var/lib/srv/jailer/firecracker/demo/root/firecracker.log",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("resolveJailerRuntimePaths() = %#v, want %#v", got, want)
	}
	if _, err := resolveJailerRuntimePaths("/var/lib/srv/jailer", "/usr/bin/firecracker", "nested/demo"); err == nil {
		t.Fatalf("resolveJailerRuntimePaths() accepted an unsafe name")
	}
}

func TestPrepareFirecrackerLogFileTruncatesExistingLog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "firecracker.log")
	if err := os.WriteFile(path, []byte("new run\nstale tail\n"), 0o644); err != nil {
		t.Fatalf("WriteFile(firecracker): %v", err)
	}

	if err := prepareFirecrackerLogFile(path, os.Getegid()); err != nil {
		t.Fatalf("prepareFirecrackerLogFile(): %v", err)
	}

	payload, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(firecracker): %v", err)
	}
	if len(payload) != 0 {
		t.Fatalf("prepareFirecrackerLogFile() payload = %q, want empty", string(payload))
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat(firecracker): %v", err)
	}
	if info.Mode().Perm() != 0o660 {
		t.Fatalf("firecracker log mode = %v, want 0660", info.Mode().Perm())
	}
}

func writeTestELF(path, interp string) error {
	var (
		phoff uint64
		phnum uint16
		data  []byte
	)
	if interp != "" {
		phoff = 64
		phnum = 1
		data = append([]byte(interp), 0)
	}

	buf := bytes.NewBuffer(make([]byte, 0, 64+56+len(data)))
	ident := [16]byte{0x7f, 'E', 'L', 'F', 2, 1, 1}
	if _, err := buf.Write(ident[:]); err != nil {
		return err
	}
	for _, value := range []any{
		uint16(2),
		uint16(62),
		uint32(1),
		uint64(0),
		phoff,
		uint64(0),
		uint32(0),
		uint16(64),
		uint16(56),
		phnum,
		uint16(0),
		uint16(0),
		uint16(0),
	} {
		if err := binary.Write(buf, binary.LittleEndian, value); err != nil {
			return err
		}
	}
	if interp != "" {
		for _, value := range []any{
			uint32(3),
			uint32(0),
			uint64(64 + 56),
			uint64(0),
			uint64(0),
			uint64(len(data)),
			uint64(len(data)),
			uint64(1),
		} {
			if err := binary.Write(buf, binary.LittleEndian, value); err != nil {
				return err
			}
		}
		if _, err := buf.Write(data); err != nil {
			return err
		}
	}

	return os.WriteFile(path, buf.Bytes(), 0o755)
}

func newStopVMTestServer(t *testing.T) *Server {
	t.Helper()

	oldRoot := cgroupFSRoot
	oldCurrent := currentCgroupPath
	t.Cleanup(func() {
		cgroupFSRoot = oldRoot
		currentCgroupPath = oldCurrent
	})

	instancesDir := filepath.Join(t.TempDir(), "instances")
	if err := os.MkdirAll(filepath.Join(instancesDir, "demo"), 0o755); err != nil {
		t.Fatalf("MkdirAll(instance dir): %v", err)
	}
	cgroupFSRoot = t.TempDir()
	currentCgroupPath = func() (string, error) {
		return "/system.slice/srv-vm-runner.service", nil
	}
	if err := os.MkdirAll(filepath.Join(cgroupFSRoot, "system.slice", "srv-vm-runner.service", "firecracker-vms", "demo"), 0o755); err != nil {
		t.Fatalf("MkdirAll(cgroup): %v", err)
	}

	return NewServer(slog.New(slog.NewTextHandler(io.Discard, nil)), ServerConfig{
		FirecrackerBinary: "/usr/bin/firecracker",
		JailerBinary:      "/usr/bin/jailer",
		JailerBaseDir:     filepath.Join(t.TempDir(), "jailer"),
		InstancesDir:      instancesDir,
		KernelPath:        "/var/lib/srv/images/arch-base/vmlinux",
	})
}

func newRunnerShutdownTestServer(t *testing.T) (*Server, string, string) {
	t.Helper()

	oldRoot := cgroupFSRoot
	oldCurrent := currentCgroupPath
	t.Cleanup(func() {
		cgroupFSRoot = oldRoot
		currentCgroupPath = oldCurrent
	})

	// Starts reject socket paths longer than sun_path; keep fixture paths short.
	base := shortReceiptDir(t)
	instancesDir := filepath.Join(base, "instances")
	jailerDir := filepath.Join(base, "jailer")
	cgroupFSRoot = t.TempDir()
	serviceRel := "/system.slice/srv-vm-runner.service"
	currentCgroupPath = func() (string, error) {
		return serviceRel, nil
	}
	serviceCgroup := filepath.Join(cgroupFSRoot, "system.slice", "srv-vm-runner.service")
	if err := os.MkdirAll(filepath.Join(serviceCgroup, firecrackerVMRootCgroupName), 0o755); err != nil {
		t.Fatalf("MkdirAll(firecracker-vms): %v", err)
	}
	if err := os.MkdirAll(filepath.Join(serviceCgroup, firecrackerPoolRootCgroupName), 0o755); err != nil {
		t.Fatalf("MkdirAll(firecracker-pools): %v", err)
	}

	server := NewServer(slog.New(slog.NewTextHandler(io.Discard, nil)), ServerConfig{
		FirecrackerBinary: "/usr/bin/firecracker",
		JailerBinary:      "/usr/bin/jailer",
		JailerBaseDir:     jailerDir,
		InstancesDir:      instancesDir,
		KernelPath:        "/var/lib/srv/images/arch-base/vmlinux",
	})
	return server, serviceRel, serviceCgroup
}

func writeRunningVMCgroup(t *testing.T, serviceCgroup, rel string, pids ...int) {
	t.Helper()
	cgroupPath := filepath.Join(serviceCgroup, rel)
	if err := os.MkdirAll(cgroupPath, 0o755); err != nil {
		t.Fatalf("MkdirAll(%s): %v", cgroupPath, err)
	}
	var b strings.Builder
	for _, pid := range pids {
		fmt.Fprintf(&b, "%d\n", pid)
	}
	if err := os.WriteFile(filepath.Join(cgroupPath, "cgroup.procs"), []byte(b.String()), 0o644); err != nil {
		t.Fatalf("WriteFile(cgroup.procs): %v", err)
	}
}

func writeInstanceDir(t *testing.T, instancesDir, name string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(instancesDir, name), 0o755); err != nil {
		t.Fatalf("MkdirAll(instance %s): %v", name, err)
	}
}

func startStopVMTestProcess(t *testing.T) int {
	t.Helper()

	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatalf("Start(sleep): %v", err)
	}
	t.Cleanup(func() {
		if cmd.Process == nil {
			return
		}
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	})
	return cmd.Process.Pid
}
