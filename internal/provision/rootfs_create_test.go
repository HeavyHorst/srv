package provision

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"tailscale.com/client/tailscale/v2"

	"srv/internal/host"
	"srv/internal/model"
	"srv/internal/storage"
	"srv/internal/store"
	"srv/internal/vmrunner"
)

type rootCreateRunner struct {
	rootRunner
	copyDisk func() error
	start    func(vmrunner.StartRequest)
}

func (r *rootCreateRunner) WriteVolumeTarget(context.Context, vmrunner.BlockRequest, io.Reader) error {
	return r.copyDisk()
}

func (r *rootCreateRunner) StartInstanceVM(_ context.Context, req vmrunner.StartRequest) (vmrunner.StartResponse, error) {
	r.start(req)
	return vmrunner.StartResponse{Outcome: vmrunner.StartRunning, PID: os.Getpid()}, nil
}

func (r *rootCreateRunner) ResolveInstanceStart(context.Context, vmrunner.StartResultRequest) (vmrunner.StartResponse, error) {
	return vmrunner.StartResponse{Outcome: vmrunner.StartRunning, PID: os.Getpid()}, nil
}

func rootCreateFixture(t *testing.T) (*Provisioner, *rootCreateRunner) {
	t.Helper()
	cfg := loadProvisionTestConfig(t, nil)
	cfg.BaseKernelPath = filepath.Join(cfg.DataDir, "kernel")
	cfg.BaseRootFSPath = filepath.Join(cfg.DataDir, "disk", "rootfs.img")
	cfg.OutboundInterface, cfg.GuestReadyTimeout = "fixture0", time.Second
	cfg.GuestAuthTags = []string{"tag:vm"}
	for _, dir := range []string{cfg.InstancesDir(), filepath.Dir(cfg.BaseRootFSPath)} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	image := make([]byte, 1<<20)
	image[1024+0x38], image[1024+0x39], image[1024+0x60] = 0x53, 0xef, 0x40
	if err := os.WriteFile(cfg.BaseRootFSPath, image, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg.BaseKernelPath, []byte("kernel"), 0600); err != nil {
		t.Fatal(err)
	}
	clone, remove := reflinkCloneFile, storage.DeleteSubvolume
	t.Cleanup(func() { reflinkCloneFile, storage.DeleteSubvolume = clone, remove })
	reflinkCloneFile = func(context.Context, string, string) error { return nil }
	storage.DeleteSubvolume = func(_ context.Context, path string, _ storage.SubvolumeIdentity) error { return os.RemoveAll(path) }
	r := &rootCreateRunner{}
	r.token, r.verify = uuid.NewString(), func() error { return nil }
	p := &Provisioner{cfg: cfg, store: newProvisionTestStore(t, cfg), vmRunner: r, networkHelper: panicNetworkHelper{t},
		tsClient: &tailscale.Client{}, localClient: &readinessTestClient{},
		readHostMemoryBytes: func() (int64, error) { return hostMemoryReserveMiB<<20 + vmrunner.FixedMemoryLimitBytes(512), nil },
		readFilesystemUsage: func(string) (host.FilesystemUsage, error) { return host.FilesystemUsage{Available: 64 << 30}, nil },
	}
	return p, r
}

func TestRootCreateReadmission(t *testing.T) {
	ctx := t.Context()
	p, r := rootCreateFixture(t)
	r.copyDisk = func() error {
		// A concurrent pool allocation can take the entire budget while
		// create has released its reservation for the offline move.
		_, err := p.CreateMemoryPool(ctx, "other", model.Actor{}, vmrunner.FixedMemoryLimitBytes(512))
		return err
	}
	_, err := p.Create(ctx, "demo", model.Actor{}, CreateOptions{Storage: "thin", MemoryMiB: 512})
	if !errors.Is(err, ErrStartRejected) || !strings.Contains(err.Error(), "insufficient host memory") {
		t.Fatalf("expected re-admission failure, got %v", err)
	}
	i, err := p.store.GetInstance(ctx, "demo")
	if err != nil || i.State != model.StateStopped || i.RootFSBinding.Token != r.token || i.RootFSMove != "" {
		t.Fatal(i, err)
	}
}

func TestRootCreateRechecksPool(t *testing.T) {
	ctx := t.Context()
	p, r := rootCreateFixture(t)
	pool, err := p.CreateMemoryPool(ctx, "shared", model.Actor{}, 512<<20)
	if err != nil {
		t.Fatal(err)
	}
	r.copyDisk = func() error {
		return p.store.BeginMemoryPoolResize(ctx, pool, store.MemoryPoolResize{RequestID: uuid.NewString(), SizeBytes: 512 << 20})
	}
	_, err = p.Create(ctx, "demo", model.Actor{}, CreateOptions{Storage: "thin", MemoryMiB: 512, MemoryPoolName: pool.Name})
	if !errors.Is(err, ErrStartRejected) || !strings.Contains(err.Error(), "memory pool resize pending") {
		t.Fatalf("expected pool resize fence, got %v", err)
	}
}

func TestRootCreateRequiresMarker(t *testing.T) {
	ctx := t.Context()
	p, _, _ := rootFixture(t)
	p.tsClient = &tailscale.Client{}
	p.cfg.GuestAuthTags = []string{"tag:vm"}
	p.readHostMemoryBytes = func() (int64, error) { return 64 << 30, nil }
	p.readFilesystemUsage = func(string) (host.FilesystemUsage, error) { return host.FilesystemUsage{Available: 64 << 30}, nil }
	old := listTailnetDevices
	t.Cleanup(func() { listTailnetDevices = old })
	listTailnetDevices = func(context.Context, *tailscale.Client) ([]tailscale.Device, error) { return nil, nil }
	i, err := p.store.GetInstance(ctx, "demo")
	if err != nil {
		t.Fatal(err)
	}
	i.KernelPath, i.InitrdPath = "/dev/null", ""
	if err := p.store.UpdateInstance(ctx, i); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Start(ctx, i.Name); err == nil || !strings.Contains(err.Error(), "warm start requires an existing tailnet device identity") {
		t.Fatalf("unmarked LV must not enroll: %v", err)
	}
}

func TestRootCreateStaging(t *testing.T) {
	p, _ := rootCreateFixture(t)
	opts := CreateOptions{Storage: "thin", MemoryMiB: 512, RootFSSizeBytes: 80 << 30}
	if got := p.Placement(t.Context(), "demo", opts); got.Eligible || !strings.Contains(got.Reason, "insufficient available disk space") {
		t.Fatal(got)
	}
	if _, err := p.Create(t.Context(), "demo", model.Actor{}, opts); err == nil || !strings.Contains(err.Error(), "insufficient available disk space") {
		t.Fatal(err)
	}
}

func TestRootCreateRecovery(t *testing.T) {
	for _, target := range []string{"thin", "btrfs"} {
		t.Run(target, func(t *testing.T) { testRootCreateRecovery(t, target) })
	}
}

func testRootCreateRecovery(t *testing.T, target string) {
	ctx := t.Context()
	p, r := rootCreateFixture(t)
	r.copyDisk = func() error { return io.ErrUnexpectedEOF }
	actor := model.Actor{UserLogin: "alice@example.com"}
	p.cfg.GuestUserAuthTags = map[string]string{actor.UserLogin: "tag:alice"}
	if _, err := p.Create(ctx, "demo", actor, CreateOptions{Storage: "thin", MemoryMiB: 512}); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatal(err)
	}
	r.copyDisk = func() error { return nil }
	i, err := p.MoveRootFS(ctx, "demo", target)
	if err != nil {
		t.Fatal(err)
	}
	if target == "btrfs" {
		i.RootFSSizeBytes = 0 // Legacy image with no recorded size.
		if err := p.store.UpdateInstance(ctx, i); err != nil {
			t.Fatal(err)
		}
		r.lose = "root-capacity"
		if _, err := p.MoveRootFS(ctx, "demo", "thin"); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatal(err)
		}
		if current, err := p.store.GetInstance(ctx, i.Name); err != nil || current.RootFSMove != "" || current.RootFSSizeBytes != 0 {
			t.Fatal("failed preflight changed source", current, err)
		}
		r.lose = "create"
		if _, err := p.MoveRootFS(ctx, "demo", "thin"); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatal(err)
		}
		i, err = p.MoveRootFS(ctx, "demo", "btrfs")
		if err != nil || i.RootFSSizeBytes != 1<<20 || i.RootFSMove != "" {
			t.Fatal(i, err)
		}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.Method {
		case http.MethodPost:
			current, err := p.store.GetInstance(ctx, i.Name)
			if err != nil || current.State != model.StateProvisioning {
				t.Errorf("missing durable reservation: %v %v", current.State, err)
			}
			if _, err := p.CreateMemoryPool(ctx, "other", model.Actor{}, 1); err == nil {
				t.Error("overbooked memory before boot")
			}
			fmt.Fprint(w, `{"id":"key-id","key":"fixture-key"}`)
		case http.MethodGet:
			fmt.Fprint(w, `{"devices":[{"nodeId":"node-demo","hostname":"demo","addresses":["100.64.0.10"]}]}`)
		case http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer server.Close()
	p.tsClient.BaseURL, _ = url.Parse(server.URL)
	p.networkHelper = noopNetworkHelper{}
	r.start = func(q vmrunner.StartRequest) {
		b := q.Bootstrap
		if (q.RootFS == nil) != (target == "btrfs") || q.RootFS != nil && q.RootFS.Token != r.token || b.TailscaleAuthKey != "fixture-key" || b.EnrollmentNonce == "" || b.EnrollmentNonce != q.RequestID || strings.Join(b.TailscaleTags, ",") != "tag:alice" {
			t.Fatal("invalid first boot bootstrap")
		}
		if key, err := p.store.EnrollmentKey(ctx, i.ID); err != nil || key != "key-id" {
			t.Fatal("missing durable enrollment identity", err)
		}
		report := fmt.Sprintf("srv-enrollment: {\"nonce\":%q,\"node_id\":\"node-demo\"}\n", b.EnrollmentNonce)
		if err := os.WriteFile(i.SerialLogPath, []byte(report), 0600); err != nil {
			t.Fatal(err)
		}
	}
	got, err := p.Start(ctx, i.Name)
	if err != nil || got.State != model.StateReady || got.TailnetNodeID != "node-demo" {
		t.Fatal(got, err)
	}
	if pending, err := p.store.PendingRootCreate(ctx, i.ID); err != nil || pending {
		t.Fatal("enrollment permission not consumed", err)
	}
}
