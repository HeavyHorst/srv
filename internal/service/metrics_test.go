package service

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"srv/internal/model"
	"srv/internal/provision"
	"srv/internal/store"
)

func TestMetricsOptIn(t *testing.T) {
	a := &App{}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := a.runMetrics(ctx); err != nil || ctx.Err() != nil {
		t.Fatalf("disabled listener: %v, %v", err, ctx.Err())
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	a.cfg.MetricsAddr = ln.Addr().String()
	if err := a.runMetrics(ctx); err == nil {
		t.Fatal("occupied port must fail startup")
	}
}

func TestMetricsScrape(t *testing.T) {
	cfg := loadServiceTestConfig(t, nil)
	cfg.VMRunnerSocketPath = filepath.Join(t.TempDir(), "vm.sock")
	ln, err := net.Listen("unix", cfg.VMRunnerSocketPath)
	if err != nil {
		t.Fatal(err)
	}
	runner := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/vm/metrics" || r.Method != http.MethodPost {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		io.WriteString(w, `{"cpu_usage_usec":1250000,"memory_current_bytes":600,"memory_limit_bytes":700}`)
	})}
	go runner.Serve(ln)
	defer runner.Close()
	st, err := store.Open(cfg.DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	p, err := provision.New(cfg, nil, st)
	if err != nil {
		t.Fatal(err)
	}
	a := &App{cfg: cfg, store: st, provisioner: p}
	now := time.Now().UTC()
	for _, inst := range []model.Instance{
		{ID: "1", Name: "live", State: model.StateReady, FirecrackerPID: os.Getpid(), TapDevice: "lo", MemoryMiB: 512, VCPUCount: 2},
		{ID: "2", Name: "off", State: model.StateStopped},
		{ID: "3", Name: "deleted", State: model.StateDeleted, DeletedAt: &now},
	} {
		if err := st.CreateInstance(t.Context(), inst); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 23 {
		kind := "auto-restart"
		if i == 0 {
			kind = "restart"
		}
		if err := st.RecordEvent(t.Context(), model.InstanceEvent{InstanceID: "1", Type: kind, Message: "private", CreatedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	h := a.metricsHandler()
	scrape := func(method, path string, status int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRecorder()
		h.ServeHTTP(r, httptest.NewRequest(method, path, nil))
		if r.Code != status {
			t.Fatalf("%s %s: %d: %s", method, path, r.Code, r.Body)
		}
		return r
	}
	scrape("GET", "/", 404)
	scrape("POST", "/metrics", 405)
	w := scrape("GET", "/metrics", 200)
	if !strings.Contains(w.Header().Get("Content-Type"), "version=0.0.4") {
		t.Fatal(w.Header())
	}
	body := w.Body.String()
	for _, want := range []string{
		"# TYPE srv_vm_cpu_seconds_total counter\n",
		`srv_vm_cpu_seconds_total{vm="live"} 1.25`,
		`srv_vm_memory_current_bytes{vm="live"} 600`,
		`srv_vm_memory_limit_bytes{vm="live"} 700`,
		`srv_vm_memory_configured_bytes{vm="live"} 536870912`,
		`srv_vm_vcpus{vm="live"} 2`,
		`srv_vm_network_receive_bytes_total{vm="live"} `,
		`srv_vm_network_transmit_bytes_total{vm="live"} `,
		`srv_vm_state{vm="off",state="stopped"} 1`,
		`srv_vm_state{vm="live",state="ready"} 1`,
		`srv_vm_unexpected_restarts_total{vm="live"} 22`,
		`srv_vm_unexpected_restarts_total{vm="off"} 0`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q in %s", want, body)
		}
	}
	for _, forbidden := range []string{"deleted", "private", `srv_vm_cpu_seconds_total{vm="off"}`, "vm_disk_average_latency"} {
		if strings.Contains(body, forbidden) {
			t.Errorf("unexpected %q in %s", forbidden, body)
		}
	}
	runner.Close()
	body = scrape("GET", "/metrics", 200).Body.String()
	if !strings.Contains(body, `srv_vm_runner_metrics_up{vm="live"} 0`) || strings.Contains(body, "srv_vm_cpu_seconds_total") {
		t.Fatal(body)
	}
	st.Close()
	scrape("GET", "/metrics", 503)
}

func TestMetricsDisk(t *testing.T) {
	for _, path := range []string{"/unit/firecracker-vms/demo", "/unit/firecracker-pools/pool/demo"} {
		if got := vmMetricCgroup("0::"+path+"\n", "demo"); got != "/sys/fs/cgroup"+path {
			t.Errorf("unexpected cgroup %q", got)
		}
	}
	for _, path := range []string{"0::/unit/firecracker-vms/other", "0::/demo", "0::/../firecracker-vms/demo", "1::/firecracker-vms/demo"} {
		if got := vmMetricCgroup(path, "demo"); got != "" {
			t.Errorf("accepted %q", got)
		}
	}
	m := metricFamilies{}
	m.ioStat(`vm="demo"`, "8:1 rbytes=123 wbytes=456 rios=7 wios=8 avg_lat=bad\n7:0\n")
	if len(m) != 4 {
		t.Fatalf("expected only byte and operation counters: %v", m)
	}
	m.ioStat(`vm="demo"`, "8:2 avg_lat=1250 rbytes=0")
	if !slices.Equal(m["vm_disk_read_bytes_total"], []string{`{vm="demo",device="8:1"} 123`, `{vm="demo",device="8:2"} 0`}) || !slices.Equal(m["vm_disk_average_latency_seconds"], []string{`{vm="demo",device="8:2"} 0.00125`}) {
		t.Fatal(m)
	}
}

func TestMetricsPhysicalFree(t *testing.T) {
	root := t.TempDir()
	m := metricFamilies{}
	m.btrfsPhysicalFree(root, 100)
	for class, used := range map[string]string{"data": "30", "metadata": "15", "system": "5"} {
		dir := filepath.Join(root, "allocation", class)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "disk_used"), []byte(used), 0600); err != nil {
			t.Fatal(err)
		}
	}
	m.btrfsPhysicalFree(root, 49)
	m.btrfsPhysicalFree(root, 100)
	if !slices.Equal(m["btrfs_physical_free_bytes"], []string{" 50"}) {
		t.Fatal(m)
	}
}

func TestMetricsBtrfsIntegration(t *testing.T) {
	path := os.Getenv("SRV_TEST_BTRFS_DIR")
	if path == "" {
		t.Skip("set SRV_TEST_BTRFS_DIR to exercise the device ioctl and sysfs")
	}
	m := metricFamilies{}
	m.btrfs(path)
	if len(m["btrfs_available_bytes"]) != 1 || len(m["btrfs_physical_free_bytes"]) != 1 {
		t.Fatalf("incomplete Btrfs measurements: %v", m)
	}
}
