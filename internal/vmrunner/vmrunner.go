package vmrunner

import (
	"bytes"
	"context"
	"debug/elf"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	firecracker "github.com/firecracker-microvm/firecracker-go-sdk"
	models "github.com/firecracker-microvm/firecracker-go-sdk/client/models"

	"srv/internal/coldstore"
	"srv/internal/config"
	"srv/internal/model"
	"srv/internal/storage"
	"srv/internal/transfer"
)

const (
	DefaultSocketPath = transfer.DefaultSocket
	// firecracker-go-sdk requires NumaNode to be set, but a negative value keeps
	// the SDK from synthesizing cpuset cgroup arguments for every jailed launch.
	defaultCgroupCPUQuotaPeriodMicros = int64(100000)
	defaultVMPIDsMax                  = int64(512)
	firecrackerSupervisorCgroupName   = "supervisor"
	systemdControlCgroupName          = "control"
	firecrackerVMRootCgroupName       = "firecracker-vms"
	firecrackerPoolRootCgroupName     = "firecracker-pools"
	balloonStatsIntervalSeconds       = int64(5)
	balloonReconcileInterval          = 5 * time.Second
	balloonRequestTimeout             = 2 * time.Second
	balloonTargetStepMiB              = int64(64)
	balloonMaxTargetChangeMiB         = int64(512)
	balloonGuestHeadroomFloorMiB      = int64(256)
	balloonGuestHeadroomDivisor       = int64(8)
	balloonMaxTargetDivisor           = int64(2)
	fixedMemoryOverheadFloorMiB       = int64(256)
	fixedMemoryOverheadDivisor        = int64(16)
	miBBytes                          = int64(1024 * 1024)
	disabledJailerNumaNode            = -1
	gracefulStopRequestTimeout        = 2 * time.Second
	gracefulStopTimeout               = 10 * time.Second
	maxShutdownTimeoutSeconds         = 300
	forcedStopTimeout                 = 10 * time.Second
	postKillWaitTimeout               = 2 * time.Second
	runnerShutdownConcurrency         = 8
	// Allow two full batches of slow guests plus request and cleanup time.
	runnerShutdownTimeout = 2 * (maxShutdownTimeoutSeconds*time.Second + time.Minute)
	// DrainClientTimeout also covers waiting for admitted starts before drain.
	DrainClientTimeout = runnerShutdownTimeout + time.Minute
)

var (
	validName           = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
	ifaceName           = regexp.MustCompile(`^[a-zA-Z0-9_.:-]{1,15}$`)
	vmContextForRequest = func(context.Context) context.Context {
		return context.Background()
	}
	currentCgroupPath = func() (string, error) {
		return readUnifiedCgroupPath("/proc/self/cgroup")
	}
	cgroupFSRoot         = "/sys/fs/cgroup"
	createDirAll         = os.MkdirAll
	readTextFile         = os.ReadFile
	removePath           = os.Remove
	writeTextFile        = os.WriteFile
	requestGuestShutdown = func(ctx context.Context, socketPath string) error {
		action := models.InstanceActionInfoActionTypeSendCtrlAltDel
		_, err := firecracker.NewClient(socketPath, nil, false).CreateSyncAction(ctx, &models.InstanceActionInfo{ActionType: &action})
		if err != nil {
			return fmt.Errorf("request guest shutdown via %s: %w", socketPath, err)
		}
		return nil
	}
	waitForProcessExit = waitForProcessExitByPolling
	forceStopProcess   = func(pid int) error { return stopProcessWithGrace(pid, forcedStopTimeout) }
	killProcessNow     = func(pid int) error { return stopProcessWithGrace(pid, 0) }

	// Orb guests take about 17 seconds to shut down. The runner never kills a
	// guest that accepted shutdown after a RAM cache fallback, so it must wait
	// for the exit. With the 3-minute capture, 15-second thaw and 2-second
	// shutdown request budgets, this still fits srv's 4-minute deadline.
	acceptedShutdownExitTimeout = 40 * time.Second
)

var errProcessExitTimeout = errors.New("process did not exit before timeout")

type Bootstrap struct {
	Version         int    `json:"version"`
	Hostname        string `json:"hostname"`
	EnrollmentNonce string `json:"enrollment_nonce,omitempty"`
	// Guests without Tailscale report BootNonce on serial once bootstrapped.
	BootNonce           string   `json:"boot_nonce,omitempty"`
	GuestNetwork        string   `json:"guest_network,omitempty"`
	TailscaleAuthKey    string   `json:"tailscale_auth_key,omitempty"`
	TailscaleControlURL string   `json:"tailscale_control_url,omitempty"`
	TailscaleTags       []string `json:"tailscale_tags,omitempty"`
	ZenGatewayPort      int      `json:"zen_gateway_port,omitempty"`
	DeepSeekGatewayPort int      `json:"deepseek_gateway_port,omitempty"`
}

type Metadata struct {
	SRV Bootstrap `json:"srv"`
}

type StartRequest struct {
	resume              *ramState    // Checked under the lifecycle lock, never accepted over RPC.
	haPins              ramDrives    // Owned by receiptStart until Firecracker attachment completes.
	HAResource          string       `json:"ha_resource,omitempty"`
	HAGeneration        int64        `json:"ha_generation,omitempty"`
	RootFS              *BlockVolume `json:"rootfs,omitempty"`
	Volumes             []string     `json:"volumes,omitempty"`
	DiscardState        bool         `json:"discard_state,omitempty"`
	Kind                string       `json:"kind,omitempty"`
	KernelPath          string       `json:"kernel_path,omitempty"`
	InitrdPath          string       `json:"initrd_path,omitempty"`
	InstanceID          string       `json:"instance_id"`
	RequestID           string       `json:"request_id"`
	HostBootID          string       `json:"host_boot_id"`
	Name                string       `json:"name"`
	TapDevice           string       `json:"tap_device"`
	GuestMAC            string       `json:"guest_mac"`
	GuestAddr           string       `json:"guest_addr"`
	GatewayAddr         string       `json:"gateway_addr"`
	Nameservers         []string     `json:"nameservers,omitempty"`
	VCPUCount           int64        `json:"vcpu_count"`
	MemoryMiB           int64        `json:"memory_mib"`
	MemoryMode          string       `json:"memory_mode,omitempty"`
	MemoryPoolName      string       `json:"memory_pool_name,omitempty"`
	MemoryPoolSizeBytes int64        `json:"memory_pool_size_bytes,omitempty"`
	KernelArgs          string       `json:"kernel_args,omitempty"`
	Bootstrap           Bootstrap    `json:"bootstrap"`
	// Zero preserves the default and the payload digest of pre-timeout starts.
	ShutdownTimeoutSeconds int `json:"shutdown_timeout_seconds,omitempty"`
}

type StartResponse struct {
	Outcome string `json:"outcome"`
	Reason  string `json:"reason"`
	PID     int    `json:"pid"`
}

type StopRequest struct {
	SaveState bool `json:"save_state,omitempty"`
	// CacheState saves RAM if the host's RAM cache has room. Otherwise, and
	// on runners without a cache, the stop is an ordinary shutdown.
	CacheState  bool   `json:"cache_state,omitempty"`
	CacheStopID string `json:"cache_stop_id,omitempty"`
	InstanceID  string `json:"instance_id"`
	RequestID   string `json:"request_id"`
	HostBootID  string `json:"host_boot_id"`
	Name        string `json:"name"`
	PID         int    `json:"pid"`
}

type MetricsRequest struct {
	Name string `json:"name"`
}

type MemoryPoolRequest struct {
	Name string `json:"name"`
}

type MetricsResponse struct {
	CPUUsageUsec       uint64 `json:"cpu_usage_usec"`
	MemoryCurrentBytes int64  `json:"memory_current_bytes"`
	MemoryLimitBytes   int64  `json:"memory_limit_bytes"`
}

type errorResponse struct {
	Error string `json:"error"`
}

type BootFiles struct {
	KernelPath string `json:"kernel_path"`
	InitrdPath string `json:"initrd_path,omitempty"`
}

type Client struct {
	socketPath string
	httpClient *http.Client
	baseURL    string
}

func NewClient(socketPath string) *Client {
	if strings.TrimSpace(socketPath) == "" {
		socketPath = DefaultSocketPath
	}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var dialer net.Dialer
			return dialer.DialContext(ctx, "unix", socketPath)
		},
	}
	return &Client{
		socketPath: socketPath,
		httpClient: &http.Client{Transport: transferTransport{transport}},
		baseURL:    "http://srv-vm-runner",
	}
}

// ResolveBootArtifacts authorizes paths using the running helper's effective
// configuration, including command-line overrides unknown to the control plane.
func (c *Client) ResolveBootArtifacts(ctx context.Context, req StartRequest) (BootFiles, error) {
	var files BootFiles
	err := c.post(ctx, "/vm/boot-artifacts-v1", req, &files)
	return files, err
}

func (c *Client) StartInstanceVM(ctx context.Context, req StartRequest) (StartResponse, error) {
	if err := req.Validate(); err != nil {
		return StartResponse{}, err
	}
	var resp StartResponse
	endpoint := "/vm/start"
	if req.KernelPath != "" {
		// Old runners must reject image-aware starts, not silently use Arch.
		endpoint = "/vm/start-v2"
	}
	if req.DiscardState {
		endpoint = "/vm/start-state-v1"
	}
	// Older runners ignore unknown JSON fields. They must never boot a VM
	// without its data drives or with a shorter shutdown deadline.
	if len(req.Volumes) > 0 || req.ShutdownTimeoutSeconds != 0 {
		endpoint = "/vm/start-managed-v1"
	}
	if req.RootFS != nil {
		endpoint = "/vm/start-root-lv-v1"
	}
	if req.HAResource != "" {
		endpoint = haStartEndpoint
	}
	if err := c.post(ctx, endpoint, req, &resp); err != nil {
		return StartResponse{}, err
	}
	if req.RequestID != "" {
		if err := validateStartResponse(resp); err != nil {
			return StartResponse{}, err
		}
	}
	return resp, nil
}

func (c *Client) StopInstanceVM(ctx context.Context, req StopRequest) error {
	if err := req.Validate(); err != nil {
		return err
	}
	if req.CacheStopID != "" {
		return c.post(ctx, "/vm/cache-stop-v1", req, nil)
	}
	if req.SaveState {
		return c.post(ctx, "/vm/stop-state-v1", req, nil)
	}
	return c.post(ctx, "/vm/stop", req, nil)
}

func (c *Client) ReadInstanceMetrics(ctx context.Context, req MetricsRequest) (MetricsResponse, error) {
	if err := req.Validate(); err != nil {
		return MetricsResponse{}, err
	}
	var resp MetricsResponse
	if err := c.post(ctx, "/vm/metrics", req, &resp); err != nil {
		return MetricsResponse{}, err
	}
	return resp, nil
}

func (c *Client) DeleteMemoryPool(ctx context.Context, req MemoryPoolRequest) error {
	if err := req.Validate(); err != nil {
		return err
	}
	return c.post(ctx, "/pool/delete", req, nil)
}

func (c *Client) post(ctx context.Context, path string, payload any, out any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal helper request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build helper request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("call vm runner on %s: %w", c.socketPath, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if out == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			return nil
		}
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			return fmt.Errorf("decode helper response: %w", err)
		}
		return nil
	}

	if path == "/vm/cold-disk-v1" && resp.StatusCode == http.StatusNotFound {
		return errors.New("cold disk API unavailable; upgrade srv-vm-runner before enabling cold storage (deletion remains fenced)")
	}
	var helperErr errorResponse
	if err := json.NewDecoder(resp.Body).Decode(&helperErr); err == nil && strings.TrimSpace(helperErr.Error) != "" {
		return errors.New(helperErr.Error)
	}
	text, _ := io.ReadAll(resp.Body)
	message := strings.TrimSpace(string(text))
	if message == "" {
		message = resp.Status
	}
	return fmt.Errorf("vm runner request failed: %s", message)
}

type StartFunc func(context.Context, StartRequest) (StartResponse, error)
type StopFunc func(context.Context, StopRequest) error
type MetricsFunc func(context.Context, MetricsRequest) (MetricsResponse, error)
type DeleteMemoryPoolFunc func(context.Context, MemoryPoolRequest) error

type ServerConfig struct {
	HA                *config.HA
	HAHost            string
	FirecrackerBinary string
	JailerBinary      string
	JailerBaseDir     string
	JailerUID         int
	JailerGID         int
	InstancesDir      string
	KernelPath        string
	InitrdPath        string
	ImagesDir         string
	VMPIDsMax         int64
	CgroupRoot        string
	ColdStorage       coldstore.Config
	MigrationStoreDir string
	// RAMCacheBytes bounds the RAM images kept by cache stops. Zero keeps none.
	RAMCacheBytes int64
}

type instanceRuntimePaths struct {
	SocketPath string
	LogPath    string
	SerialLog  string
	RootFSPath string
}

type jailerRuntimePaths struct {
	WorkspaceDir string
	RootDir      string
	SocketPath   string
	LogPath      string
}

type balloonVM struct {
	Name       string
	CgroupPath string
	SocketPath string
	UseTarget  bool
	PoolPath   string
}

type runningVM struct {
	Name       string
	CgroupPath string
	SocketPath string
	PIDs       []int
}

type firecrackerBalloonStats struct {
	ActualMiB       *int64 `json:"actual_mib"`
	AvailableMemory *int64 `json:"available_memory,omitempty"`
	DiskCaches      int64  `json:"disk_caches,omitempty"`
	FreeMemory      int64  `json:"free_memory,omitempty"`
	TargetMiB       *int64 `json:"target_mib"`
	TotalMemory     int64  `json:"total_memory,omitempty"`
}

type firecrackerSocketClient struct {
	httpClient *http.Client
	transport  *http.Transport
}

type Server struct {
	verification       migrationVerification
	transfers          *transfer.Scheduler
	limits             transfer.Limits
	log                *slog.Logger
	config             ServerConfig
	haMaintenance      bool
	haRecoveryRegistry blockRegistry
	start              StartFunc
	stop               StopFunc
	metrics            MetricsFunc
	deleteMemoryPool   DeleteMemoryPoolFunc

	receives           storage.PayloadAdmission
	startAdmission     sync.RWMutex
	draining           bool
	cgroupMu           sync.Mutex
	poolMu             sync.Mutex
	delegatedCgroupRel string
	firecrackerClients sync.Map
	balloonMu          sync.Mutex
	balloonPools       map[string]*balloonPool
	ramCacheMu         sync.Mutex
	ramCacheSaving     map[string]int64 // admitted saves still being written, by VM name
	diskFree           func(path string) (int64, error)
}

func NewServer(logger *slog.Logger, cfg ServerConfig) *Server {
	return NewServerWithHandlers(logger, cfg, nil, nil)
}

func NewServerWithHandlers(logger *slog.Logger, cfg ServerConfig, start StartFunc, stop StopFunc) *Server {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	s := &Server{log: logger, config: cfg.normalized(), ramCacheSaving: map[string]int64{}}
	s.haRecoveryRegistry = blockRegistry{blockDir, loadBlockState}
	if start != nil {
		s.start = start
	} else {
		s.start = s.startVM
	}
	if stop != nil {
		s.stop = stop
	} else {
		s.stop = s.stopVM
	}
	s.metrics = s.readInstanceMetrics
	s.diskFree = diskFree
	s.deleteMemoryPool = s.deleteMemoryPoolCgroup
	return s
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc(haInventoryEndpoint, s.handleHAInventory)
	mux.HandleFunc("POST "+poolReportPath, s.handlePoolReport)
	mux.HandleFunc(haApplyEndpoint, s.handleHAApply)
	mux.HandleFunc("POST "+haBackupRecoveryEndpoint, s.handleHABackupRecovery)
	mux.HandleFunc("/vm/start-result", s.handleStartResult)
	if s.haMaintenance {
		// systemd's ExecStop always asks for a drain. No guests were admitted.
		mux.HandleFunc("POST /vm/drain", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
		return mux
	}
	mux.HandleFunc(haRoundEndpoint, s.handleHARound)
	mux.HandleFunc("/vm/start", s.handleStart)
	mux.HandleFunc("/vm/start-v2", s.handleStart)
	mux.HandleFunc("/vm/start-state-v1", s.handleStart)
	mux.HandleFunc("/vm/start-managed-v1", s.handleStart)
	mux.HandleFunc("/vm/start-root-lv-v1", s.handleStart)
	mux.HandleFunc(haStartEndpoint, s.handleStart)
	mux.HandleFunc("/vm/boot-artifacts-v1", s.handleBootArtifacts)
	mux.HandleFunc("/vm/stop", s.handleStop)
	mux.HandleFunc("/vm/stop-state-v1", s.handleStop)
	mux.HandleFunc("/vm/cache-stop-v1", s.handleStop)
	mux.HandleFunc("/vm/cleanup-proof-v1", s.handleCleanupProof)
	mux.HandleFunc("/vm/cleanup-proof-v2", s.handleCleanupProof)
	mux.HandleFunc("/vm/storage-idle-v1", s.handleStorageIdle)
	mux.HandleFunc(haSourceEndpoint, s.handleHASource)
	mux.HandleFunc(haBackupEndpoint, s.handleHABackup)
	mux.HandleFunc(haLiveBackupEndpoint, s.handleLiveBackup)
	mux.HandleFunc("POST "+haReferenceEndpoint, s.handleHAReference)
	mux.HandleFunc(haCaptureEndpoint, s.handleHACapture)
	mux.HandleFunc(haCaptureV2Endpoint, s.handleHACapture)
	mux.HandleFunc(haReturnEndpoint, s.handleHAReturn)
	mux.HandleFunc("POST "+haUnboundEndpoint+"{name}", s.handleHAUnbound)
	mux.HandleFunc(blockEndpoint, s.handleBlockVolume)
	mux.HandleFunc(snapshotBlocksEndpoint, s.handleSnapshotBlocks)
	mux.HandleFunc(checkSnapshotBlocksEndpoint, s.handleSnapshotBlocks)
	mux.HandleFunc(backupBlocksEndpoint, s.handleBackupBlocks)
	mux.HandleFunc(confirmBackupEndpoint, s.handleBackupBlocks)
	mux.HandleFunc(releaseBackupEndpoint, s.handleReleaseBackup)
	mux.HandleFunc(offsiteBlocksEndpoint, s.handleBackupBlocks)
	mux.HandleFunc(confirmOffsiteEndpoint, s.handleBackupBlocks)
	mux.HandleFunc(releaseOffsiteEndpoint, s.handleReleaseBackup)
	mux.HandleFunc(offsiteImageEndpoint, s.handleOffsiteImage)
	mux.HandleFunc(finishImagesEndpoint, s.handleOffsiteImage)
	mux.HandleFunc(pruneImagesEndpoint, s.handlePruneImages)
	mux.HandleFunc(volumeTargetEndpoint, s.handleVolumeTarget)
	mux.HandleFunc("/vm/cold-disk-v1", s.handleColdDisk)
	mux.HandleFunc("/vm/migration-disk-v1", s.handleMigrationDisk)
	mux.HandleFunc("/vm/drain", s.handleDrain)
	mux.HandleFunc("/vm/metrics", s.handleMetrics)
	mux.HandleFunc("/pool/delete", s.handleDeleteMemoryPool)
	mux.HandleFunc("/pool/resize", s.handleResizeMemoryPool)
	mux.HandleFunc(transferPath, s.handleTransfer)
	handler := s.withTransfers(mux)
	if s.config.HA == nil {
		return handler
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), poolServerKey{}, s)))
	})
}

func (s *Server) ServeUnix(ctx context.Context, socketPath, clientGroup string) error {
	maintenance, err := config.HAMaintenance()
	if err != nil {
		return err
	}
	s.haMaintenance = maintenance
	if err := s.checkMaintenanceExit(ctx); err != nil {
		return fmt.Errorf("HA maintenance: %w", err)
	}
	if !s.haMaintenance {
		if err := s.configureTransfers(); err != nil {
			return fmt.Errorf("transfer policy: %w", err)
		}
		s.recoverBlockSnapshots(ctx)
	}
	if err := s.recoverHABackups(ctx); err != nil {
		s.log.Error("HA backup recovery incomplete", "err", err)
	}
	listener, err := listenUnixSocket(socketPath, clientGroup)
	if err != nil {
		return err
	}
	defer func() {
		_ = listener.Close()
		_ = os.Remove(socketPath)
	}()

	server := &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
	}

	workerCtx, cancelWorkers := context.WithCancel(ctx)
	defer cancelWorkers()
	shutdownDone := make(chan struct{})
	var httpShutdownErr error // read only after shutdownDone closes
	go func() {
		defer close(shutdownDone)
		<-workerCtx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := server.Shutdown(shutdownCtx); err != nil {
			httpShutdownErr = fmt.Errorf("HTTP shutdown: %w", err)
			s.log.Warn("HTTP shutdown timed out; closing active connections", "err", err)
			_ = server.Close()
		}
		cancel()
	}()
	var workers sync.WaitGroup
	if !s.haMaintenance {
		workers.Go(func() { s.runBalloonLoop(workerCtx) })
		workers.Go(func() { s.runMigrationVerification(workerCtx) })
	}

	err = server.Serve(listener)
	cancelWorkers()
	<-shutdownDone
	workers.Wait()
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	if ctx.Err() != nil && !s.haMaintenance {
		drainCtx, cancel := context.WithTimeout(context.Background(), runnerShutdownTimeout)
		defer cancel()
		if err := s.shutdownRunningVMs(drainCtx); err != nil {
			s.log.Warn("shutdown running vms before runner exit", "err", err)
		}
	}
	return httpShutdownErr
}

func (s *Server) ShutdownRunningVMs(ctx context.Context) error {
	return s.shutdownRunningVMs(ctx)
}

func (s *Server) runBalloonLoop(ctx context.Context) {
	s.reconcileBalloons(ctx)
	ticker := time.NewTicker(balloonReconcileInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.reconcileBalloons(ctx)
		}
	}
}

func (s *Server) reconcileBalloons(ctx context.Context) {
	s.reconcileBalloonsAt(ctx, time.Now())
}

func (s *Server) reconcileBalloonsAt(ctx context.Context, now time.Time) {
	s.balloonMu.Lock()
	defer s.balloonMu.Unlock()
	rootRel, err := s.delegatedCgroupRoot()
	if err != nil {
		if ctx.Err() == nil {
			s.log.Warn("resolve delegated cgroup root for balloon reconcile", "err", err)
		}
		return
	}
	vms, err := s.listBalloonVMs(rootRel)
	if err != nil {
		if ctx.Err() == nil && !os.IsNotExist(err) {
			s.log.Warn("list vms for balloon reconcile", "err", err)
		}
		return
	}
	pools := s.prepareBalloonPools(vms)
	var wg sync.WaitGroup
	for _, vm := range vms {
		vm := vm
		wg.Add(1)
		go func() {
			defer wg.Done()
			reqCtx, cancel := context.WithTimeout(ctx, balloonRequestTimeout)
			defer cancel()
			var err error
			if vm.UseTarget {
				err = s.reconcilePoolBalloon(reqCtx, vm, pools[vm.PoolPath], now)
			} else {
				err = s.reconcileBalloon(reqCtx, vm)
			}
			if err == nil || errors.Is(err, os.ErrNotExist) || ctx.Err() != nil {
				return
			}
			s.log.Warn("reconcile balloon", "name", vm.Name, "err", err)
		}()
	}
	wg.Wait()
	s.reportBalloonPools(now)
}

func (s *Server) listBalloonVMs(rootRel string) ([]balloonVM, error) {
	vms := make([]balloonVM, 0)
	fixedRoot := filepath.Join(cgroupPathOnHost(rootRel), firecrackerVMRootCgroupName)
	fixedEntries, err := os.ReadDir(fixedRoot)
	if err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("list fixed vm cgroups under %s: %w", fixedRoot, err)
	}
	for _, vmEntry := range fixedEntries {
		if !vmEntry.IsDir() {
			continue
		}
		paths, err := resolveInstanceRuntimePaths(s.config.InstancesDir, vmEntry.Name())
		if err != nil {
			return nil, err
		}
		vms = append(vms, balloonVM{
			Name:       vmEntry.Name(),
			CgroupPath: filepath.Join(fixedRoot, vmEntry.Name()),
			SocketPath: paths.SocketPath,
		})
	}

	poolRoot := filepath.Join(cgroupPathOnHost(rootRel), firecrackerPoolRootCgroupName)
	poolEntries, err := os.ReadDir(poolRoot)
	if err != nil {
		if os.IsNotExist(err) && len(vms) > 0 {
			return vms, nil
		}
		return nil, err
	}
	for _, poolEntry := range poolEntries {
		if !poolEntry.IsDir() {
			continue
		}
		poolPath := filepath.Join(poolRoot, poolEntry.Name())
		vmEntries, err := os.ReadDir(poolPath)
		if err != nil {
			return nil, fmt.Errorf("list pooled vm cgroups under %s: %w", poolPath, err)
		}
		for _, vmEntry := range vmEntries {
			if !vmEntry.IsDir() {
				continue
			}
			paths, err := resolveInstanceRuntimePaths(s.config.InstancesDir, vmEntry.Name())
			if err != nil {
				return nil, err
			}
			vms = append(vms, balloonVM{
				Name:       vmEntry.Name(),
				CgroupPath: filepath.Join(poolPath, vmEntry.Name()),
				SocketPath: paths.SocketPath,
				UseTarget:  true,
				PoolPath:   poolPath,
			})
		}
	}
	return vms, nil
}

func (s *Server) reconcileBalloon(ctx context.Context, vm balloonVM) error {
	residentBytes, err := readInt64File(filepath.Join(vm.CgroupPath, "memory.current"))
	if err != nil {
		return err
	}
	stats, err := s.readBalloonStats(ctx, vm.SocketPath)
	if err != nil {
		return err
	}
	// Fixed VMs rely on free-page reporting only; active targets are reserved for
	// pooled VMs where srv needs to enforce shared-reservation pressure.
	desiredTargetMiB := int64(0)
	stepMiB := int64(1)
	ok := stats.TargetMiB != nil
	if vm.UseTarget {
		desiredTargetMiB, stepMiB, ok = desiredBalloonTargetMiB(stats)
	}
	if !ok {
		return nil
	}
	currentTargetMiB := *stats.TargetMiB
	if vm.UseTarget {
		desiredTargetMiB = nextBalloonTargetMiB(currentTargetMiB, desiredTargetMiB, stepMiB)
	}
	if desiredTargetMiB == currentTargetMiB {
		return nil
	}
	if err := s.patchBalloonTarget(ctx, vm.SocketPath, desiredTargetMiB); err != nil {
		return err
	}
	s.log.Debug(
		"updated balloon target",
		"name", vm.Name,
		"target_mib", desiredTargetMiB,
		"previous_target_mib", currentTargetMiB,
		"resident_bytes", residentBytes,
		"available_memory_bytes", stats.AvailableMemory,
		"disk_caches_bytes", stats.DiskCaches,
	)
	return nil
}

func desiredBalloonTargetMiB(stats firecrackerBalloonStats) (int64, int64, bool) {
	if stats.TargetMiB == nil || stats.ActualMiB == nil || stats.AvailableMemory == nil || stats.TotalMemory < 1 {
		return 0, 0, false
	}
	if *stats.TargetMiB < 0 || *stats.ActualMiB < 0 || *stats.AvailableMemory < 0 || *stats.AvailableMemory > stats.TotalMemory {
		return 0, 0, false
	}
	guestTotalMiB := bytesToMiBCeil(stats.TotalMemory)
	if *stats.ActualMiB > guestTotalMiB || *stats.TargetMiB > guestTotalMiB {
		return 0, 0, false
	}
	headroomMiB := maxInt64(balloonGuestHeadroomFloorMiB, guestTotalMiB/balloonGuestHeadroomDivisor)
	// Available is remaining guest slack, not an absolute balloon target. Host
	// memory.current is not a reclaim bound: reporting may already have discarded
	// these pages, and the cgroup also includes cache and VMM overhead.
	desiredTargetMiB := maxInt64(0, *stats.ActualMiB+bytesToMiBFloor(*stats.AvailableMemory)-headroomMiB)
	maxTargetMiB := maxInt64(guestTotalMiB/balloonMaxTargetDivisor, 1)
	stepMiB := balloonAdjustmentStepMiB(guestTotalMiB)
	desiredTargetMiB = minInt64(desiredTargetMiB, maxTargetMiB)
	// Quantize movements, not this safety bound: pool-sized steps can leave
	// actual targets off the guest's usual 64-MiB grid without any guest deficit.
	// Never pile a new increase onto an unfinished adjustment. A lower safety
	// bound may still cancel inflation or return memory to a pressured guest.
	if *stats.ActualMiB != *stats.TargetMiB {
		desiredTargetMiB = minInt64(desiredTargetMiB, *stats.TargetMiB)
	}
	return desiredTargetMiB, stepMiB, true
}

func nextBalloonTargetMiB(currentMiB, desiredMiB, stepMiB int64) int64 {
	if stepMiB < 1 {
		stepMiB = 1
	}
	if currentMiB < 0 {
		currentMiB = 0
	}
	if desiredMiB < 0 {
		desiredMiB = 0
	}
	if currentMiB == desiredMiB {
		return currentMiB
	}
	if currentMiB%stepMiB != 0 {
		if desiredMiB < currentMiB {
			return roundDownToMultiple(currentMiB, stepMiB)
		}
		return minInt64(roundUpToMultiple(currentMiB, stepMiB), desiredMiB)
	}
	deltaMiB := desiredMiB - currentMiB
	if absInt64(deltaMiB) < stepMiB {
		return currentMiB
	}
	maxChangeMiB := maxInt64(stepMiB, roundDownToMultiple(balloonMaxTargetChangeMiB, stepMiB))
	if deltaMiB > 0 {
		return currentMiB + minInt64(deltaMiB, maxChangeMiB)
	}
	return currentMiB - minInt64(-deltaMiB, maxChangeMiB)
}

func balloonAdjustmentStepMiB(guestTotalMiB int64) int64 {
	return maxInt64(1, minInt64(balloonTargetStepMiB, maxInt64(guestTotalMiB/8, 1)))
}

func bytesToMiBFloor(bytes int64) int64 {
	if bytes <= 0 {
		return 0
	}
	return bytes / miBBytes
}

func bytesToMiBCeil(bytes int64) int64 {
	if bytes <= 0 {
		return 0
	}
	return (bytes + miBBytes - 1) / miBBytes
}

func roundDownToMultiple(value, multiple int64) int64 {
	if value <= 0 || multiple <= 1 {
		return maxInt64(value, 0)
	}
	return value - (value % multiple)
}

func roundUpToMultiple(value, multiple int64) int64 {
	if value <= 0 || multiple <= 1 {
		return maxInt64(value, 0)
	}
	remainder := value % multiple
	if remainder == 0 {
		return value
	}
	return value + multiple - remainder
}

func absInt64(value int64) int64 {
	if value < 0 {
		return -value
	}
	return value
}

func minInt64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

func (s *Server) handleBootArtifacts(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		respondError(w, http.StatusMethodNotAllowed, errors.New("POST required"))
		return
	}
	var req StartRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || !validName.MatchString(req.Name) || !filepath.IsAbs(req.KernelPath) || (req.InitrdPath != "" && !filepath.IsAbs(req.InitrdPath)) {
		respondError(w, http.StatusBadRequest, errors.New("valid instance name and absolute boot paths required"))
		return
	}
	selected, err := s.config.ResolveBootConfig(req)
	if err != nil {
		respondError(w, http.StatusBadRequest, err)
		return
	}
	files := BootFiles{KernelPath: selected.KernelPath, InitrdPath: selected.InitrdPath}
	// The explicit legacy pair is trusted without image-root containment and
	// is the only pair the policy does not already resolve.
	if req.KernelPath == s.config.KernelPath && req.InitrdPath == s.config.InitrdPath {
		for _, path := range []*string{&files.KernelPath, &files.InitrdPath} {
			if *path == "" {
				continue
			}
			*path, err = filepath.EvalSymlinks(*path)
			if err != nil {
				respondError(w, http.StatusBadRequest, err)
				return
			}
			info, err := os.Stat(*path)
			if err != nil || !info.Mode().IsRegular() {
				respondError(w, http.StatusBadRequest, errors.New("boot artifact must be a regular file"))
				return
			}
		}
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(files); err != nil {
		s.log.Error("encode boot artifacts", "err", err)
	}
}

func (s *Server) handleStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		respondError(w, http.StatusMethodNotAllowed, fmt.Errorf("method %s is not allowed", r.Method))
		return
	}
	var req StartRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, fmt.Errorf("decode start request: %w", err))
		return
	}
	if err := req.Validate(); err != nil {
		respondError(w, http.StatusBadRequest, err)
		return
	}
	if r.URL.Path == "/vm/start-v2" && req.KernelPath == "" {
		respondError(w, http.StatusBadRequest, errors.New("image-aware start requires a kernel path"))
		return
	}
	if (r.URL.Path == haStartEndpoint) != (req.HAResource != "") {
		respondError(w, http.StatusBadRequest, errors.New("HA binding does not match start endpoint"))
		return
	}
	if (r.URL.Path == "/vm/start-root-lv-v1") != (req.RootFS != nil) {
		respondError(w, http.StatusBadRequest, errors.New("rootfs binding does not match start endpoint"))
		return
	}
	s.startAdmission.RLock()
	defer s.startAdmission.RUnlock()
	if s.draining {
		respondError(w, http.StatusServiceUnavailable, errors.New("runner is draining"))
		return
	}
	resp, err := s.receiptStart(r.Context(), req)
	if err != nil {
		s.log.Error("start vm", "name", req.Name, "err", err)
		respondError(w, http.StatusInternalServerError, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		s.log.Error("encode start response", "name", req.Name, "err", err)
	}
}

func (s *Server) handleStop(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		respondError(w, http.StatusMethodNotAllowed, fmt.Errorf("method %s is not allowed", r.Method))
		return
	}
	var req StopRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, fmt.Errorf("decode stop request: %w", err))
		return
	}
	if err := req.Validate(); err != nil {
		respondError(w, http.StatusBadRequest, err)
		return
	}
	if (r.URL.Path == "/vm/cache-stop-v1") != (req.CacheStopID != "") {
		respondError(w, http.StatusBadRequest, errors.New("cache stop ID and endpoint must match"))
		return
	}
	if err := s.receiptStop(r.Context(), req); err != nil {
		s.log.Error("stop vm", "name", req.Name, "pid", req.PID, "err", err)
		respondError(w, http.StatusInternalServerError, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		respondError(w, http.StatusMethodNotAllowed, fmt.Errorf("method %s is not allowed", r.Method))
		return
	}
	var req MetricsRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, fmt.Errorf("decode metrics request: %w", err))
		return
	}
	if err := req.Validate(); err != nil {
		respondError(w, http.StatusBadRequest, err)
		return
	}
	resp, err := s.metrics(r.Context(), req)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			respondError(w, http.StatusNotFound, err)
			return
		}
		s.log.Error("read vm metrics", "name", req.Name, "err", err)
		respondError(w, http.StatusInternalServerError, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		s.log.Error("encode metrics response", "name", req.Name, "err", err)
	}
}

func (s *Server) handleDeleteMemoryPool(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		respondError(w, http.StatusMethodNotAllowed, fmt.Errorf("method %s is not allowed", r.Method))
		return
	}
	var req MemoryPoolRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, fmt.Errorf("decode memory pool request: %w", err))
		return
	}
	if err := req.Validate(); err != nil {
		respondError(w, http.StatusBadRequest, err)
		return
	}
	if err := s.deleteMemoryPool(r.Context(), req); err != nil {
		s.log.Error("delete memory pool cgroup", "name", req.Name, "err", err)
		respondError(w, http.StatusInternalServerError, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) startVM(ctx context.Context, req StartRequest) (StartResponse, error) {
	if err := s.config.Validate(); err != nil {
		return StartResponse{}, err
	}
	bootConfig, err := s.config.ResolveBootConfig(req)
	if err != nil {
		return StartResponse{}, err
	}
	paths, err := resolveInstanceRuntimePaths(s.config.InstancesDir, req.Name)
	if err != nil {
		return StartResponse{}, err
	}
	jailerPaths, err := resolveJailerRuntimePaths(s.config.JailerBaseDir, s.config.FirecrackerBinary, req.Name)
	if err != nil {
		return StartResponse{}, err
	}
	if err := validateStartRuntimeFiles(bootConfig, paths, req.RootFS == nil && req.HAResource == ""); err != nil {
		return StartResponse{}, err
	}
	resume := req.resume
	if req.RequestID == "" {
		resume, err = s.checkRAMState(ctx, req)
		if err != nil {
			return StartResponse{}, err
		}
		if resume != nil {
			defer resume.pins.close()
		}
	}
	blocks, err := s.blockDrives(req)
	if err != nil {
		return StartResponse{}, err
	}
	if resume != nil {
		if !resume.matchesBlocks(req.Volumes, blocks) || !resume.matchesBlocks(req.Volumes, resume.pins) {
			return StartResponse{}, errors.New("block drives changed during RAM resume")
		}
		blocks = resume.pins
	} else if req.HAResource == "" {
		defer ramDrives(blocks).close()
	}
	if err := os.MkdirAll(s.config.JailerBaseDir, 0o755); err != nil {
		return StartResponse{}, fmt.Errorf("create jailer base dir: %w", err)
	}
	if err := cleanupJailedRuntimePaths(paths, jailerPaths); err != nil {
		return StartResponse{}, err
	}
	serialLog, err := os.OpenFile(paths.SerialLog, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o660)
	if err != nil {
		return StartResponse{}, fmt.Errorf("open serial log: %w", err)
	}
	defer serialLog.Close()
	// Until the new kernel prints its first line, a previous shutdown marker
	// would otherwise make readiness checks report this new boot as halted.
	if _, err := serialLog.WriteString("\n[srv] starting Firecracker\n"); err != nil {
		return StartResponse{}, fmt.Errorf("mark serial boot boundary: %w", err)
	}

	cleanupRuntime := true
	defer func() {
		if cleanupRuntime {
			s.closeFirecrackerClient(paths.SocketPath)
			_ = cleanupJailedRuntimePaths(paths, jailerPaths)
		}
	}()

	guestIP, guestNet, err := net.ParseCIDR(req.GuestAddr)
	if err != nil {
		return StartResponse{}, fmt.Errorf("parse guest addr: %w", err)
	}

	vcpus := req.VCPUCount
	mem := req.MemoryMiB
	uid := s.config.JailerUID
	gid := s.config.JailerGID
	numaNode := disabledJailerNumaNode

	drives := instanceDrives(paths.RootFSPath, req.Volumes)
	if req.HAResource != "" {
		for i := range drives {
			drives[i].PathOnHost = firecracker.String(blocks[i].pin.Name())
		}
	}
	fcCfg := firecracker.Config{
		SocketPath:      filepath.Base(paths.SocketPath),
		LogPath:         filepath.Base(paths.LogPath),
		KernelImagePath: bootConfig.KernelPath,
		InitrdPath:      bootConfig.InitrdPath,
		KernelArgs:      req.KernelArgs,
		Drives:          drives,
		NetworkInterfaces: firecracker.NetworkInterfaces{{
			StaticConfiguration: &firecracker.StaticNetworkConfiguration{
				MacAddress:  req.GuestMAC,
				HostDevName: req.TapDevice,
				IPConfiguration: &firecracker.IPConfiguration{
					IPAddr:      net.IPNet{IP: guestIP, Mask: guestNet.Mask},
					Gateway:     net.ParseIP(req.GatewayAddr),
					Nameservers: req.Nameservers,
				},
			},
			AllowMMDS: req.Kind != "orb",
		}},
		MachineCfg: models.MachineConfiguration{
			VcpuCount:  &vcpus,
			MemSizeMib: &mem,
		},
		JailerCfg: &firecracker.JailerConfig{
			GID:            &gid,
			UID:            &uid,
			ID:             req.Name,
			NumaNode:       &numaNode,
			ExecFile:       s.config.FirecrackerBinary,
			JailerBinary:   s.config.JailerBinary,
			ChrootBaseDir:  s.config.JailerBaseDir,
			ChrootStrategy: bindChrootStrategy{blocks: blocks},
			CgroupVersion:  detectJailerCgroupVersion(),
			Stdout:         serialLog,
			Stderr:         serialLog,
		},
		MmdsAddress: net.ParseIP("169.254.169.254"),
	}
	if req.Kind == "orb" {
		fcCfg.VsockDevices = []firecracker.VsockDevice{{ID: "orb", Path: "orb.vsock", CID: 3}}
	}

	vmCtx := vmContextForRequest(ctx)
	processRunner, err := s.processRunnerForStart(vmCtx, req, fcCfg.SocketPath, serialLog)
	if err != nil {
		return StartResponse{}, err
	}
	machine, err := firecracker.NewMachine(vmCtx, fcCfg, firecracker.WithProcessRunner(processRunner))
	if err != nil {
		return StartResponse{}, fmt.Errorf("create firecracker machine: %w", err)
	}
	// The SDK's launcher registers an unconditional socket unlink on both
	// initialization failure and process exit, outside our lifecycle lock. Own
	// launch/reaping instead; only locked, identity-checked stop removes paths.
	machine.Handlers.FcInit = machine.Handlers.FcInit.Swap(preserveRuntimeLaunchHandler(processRunner))
	// Mounts must exist before the jailer creates its private mount namespace.
	machine.Handlers.FcInit = machine.Handlers.FcInit.Remove(firecracker.CreateLogFilesHandlerName).
		Prepend(prepareJailedRuntimeHandler(paths, jailerPaths, s.config.JailerGID))
	machine.Handlers.FcInit = machine.Handlers.FcInit.Swap(s.attachDrivesHandler(paths.SocketPath, blocks))
	// snapshot/load opens the drives and leaves the guest paused. Verify
	// those actual descriptors before the Resumed patch, not before load.
	if resume != nil {
		if err := s.configureRAMRestore(machine, req, jailerPaths); err != nil {
			return StartResponse{}, err
		}
	}
	if len(blocks) != 0 {
		machine.Handlers.FcInit = machine.Handlers.FcInit.Append(firecracker.Handler{
			Name: "srv.VerifyBlockDrives",
			Fn: func(ctx context.Context, m *firecracker.Machine) error {
				pid, err := m.PID()
				if err != nil {
					return err
				}
				for _, drive := range blocks {
					if err := drive.verifyAttached(ctx, pid); err != nil {
						return fmt.Errorf("verify attached volume %s: %w", drive.ID, err)
					}
					if resume != nil || drive.drbd {
						if err := checkBlockOpeners(map[uint64]bool{drive.Rdev: true}, int(drive.pin.Fd()), pid); err != nil {
							return fmt.Errorf("check volume %s: %w", drive.ID, err)
						}
					}
				}
				return nil
			},
		})
	}
	if req.Kind != "orb" {
		machine.Handlers.FcInit = machine.Handlers.FcInit.Append(firecracker.NewSetMetadataHandler(Metadata{SRV: req.Bootstrap}))
	}
	machine.Handlers.FcInit = machine.Handlers.FcInit.Append(firecracker.Handler{
		Name: "srv.CreateBalloonDevice",
		Fn: func(ctx context.Context, _ *firecracker.Machine) error {
			if resume != nil {
				return s.doFirecrackerAPIRequest(ctx, paths.SocketPath, http.MethodPatch, "/vm", map[string]string{"state": "Resumed"}, http.StatusNoContent, nil)
			}
			if err := s.createBalloonDevice(ctx, paths.SocketPath); err != nil {
				return fmt.Errorf("create balloon device: %w", err)
			}
			return nil
		},
	})

	// The SDK can launch before returning an error. Preserve all runtime paths
	// from this point onward; an accepted receipt quarantines uncertain launches.
	cleanupRuntime = false
	initCtx, cancelInit := context.WithTimeout(ctx, launchInitializationTimeout)
	defer cancelInit()
	if err := machine.Start(initCtx); err != nil {
		return StartResponse{}, fmt.Errorf("start firecracker machine: %w", err)
	}
	// Firecracker instantiates device backends during InstanceStart, not PUT
	// /vsock. Only expose the socket after the SDK has started the machine.
	if req.Kind == "orb" {
		if err := exposeOrbSocket(filepath.Dir(paths.SocketPath), jailerPaths.RootDir); err != nil {
			return StartResponse{}, fmt.Errorf("expose orb transport: %w", err)
		}
	}
	pid, err := machine.PID()
	if err != nil {
		return StartResponse{}, fmt.Errorf("read firecracker pid: %w", err)
	}
	cleanupRuntime = false
	return StartResponse{PID: pid}, nil
}

// The SDK's Drive model predates discard and num_queues. Keep its jail-adjusted
// paths and send both fields ourselves. Retain the handler name so RAM
// restore removes it along with the other cold-boot device setup.
func (s *Server) attachDrivesHandler(socketPath string, blocks map[int]*blockDrive) firecracker.Handler {
	return firecracker.Handler{
		Name: firecracker.AttachDrivesHandlerName,
		Fn: func(ctx context.Context, m *firecracker.Machine) error {
			// Workers share the VM's CPU budget. Omit num_queues on one vCPU
			// to keep the single queue on the VMM thread.
			var queues int
			switch cpus := firecracker.Int64Value(m.Cfg.MachineCfg.VcpuCount); {
			case cpus >= 8:
				queues = 4
			case cpus >= 2:
				queues = 2
			}
			for i, drive := range m.Cfg.Drives {
				_, block := blocks[i]
				payload := struct {
					models.Drive
					Discard   bool `json:"discard"`
					NumQueues int  `json:"num_queues,omitempty"`
				}{Drive: drive, Discard: !block, NumQueues: queues}
				if err := s.doFirecrackerAPIRequest(ctx, socketPath, http.MethodPut, "/drives/"+firecracker.StringValue(drive.DriveID), payload, http.StatusNoContent, nil); err != nil {
					return fmt.Errorf("attach drive with discard: %w", err)
				}
			}
			return nil
		},
	}
}

func instanceDrives(root string, ids []string) []models.Drive {
	drives := []models.Drive{newRootDrive(root)}
	for _, id := range ids {
		drive := newRootDrive(filepath.Join(filepath.Dir(filepath.Dir(root)), "volumes", id, "data.img"))
		// Firecracker forbids hyphens. Volume IDs exclude underscores, so this mapping is unique.
		drive.DriveID = firecracker.String("data_" + strings.ReplaceAll(id, "-", "_"))
		drive.IsRootDevice = firecracker.Bool(false)
		drives = append(drives, drive)
	}
	return drives
}

func newRootDrive(path string) models.Drive {
	rootDriveID := "rootfs"
	cacheType := models.DriveCacheTypeWriteback
	isReadOnly := false
	isRootDevice := true

	return models.Drive{
		CacheType:    &cacheType,
		DriveID:      &rootDriveID,
		IoEngine:     firecracker.String(models.DriveIoEngineAsync),
		PathOnHost:   &path,
		IsReadOnly:   &isReadOnly,
		IsRootDevice: &isRootDevice,
	}
}

func (s *Server) createBalloonDevice(ctx context.Context, socketPath string) error {
	amountMiB := int64(0)
	deflateOnOOM := true
	return s.doFirecrackerAPIRequest(ctx, socketPath, http.MethodPut, "/balloon", struct {
		AmountMiB                   *int64 `json:"amount_mib"`
		DeflateOnOOM                *bool  `json:"deflate_on_oom"`
		StatsPollingIntervalSeconds int64  `json:"stats_polling_interval_s,omitempty"`
		FreePageReporting           bool   `json:"free_page_reporting"`
	}{
		AmountMiB:                   &amountMiB,
		DeflateOnOOM:                &deflateOnOOM,
		StatsPollingIntervalSeconds: balloonStatsIntervalSeconds,
		FreePageReporting:           true,
	}, http.StatusNoContent, nil)
}

func (s *Server) readBalloonStats(ctx context.Context, socketPath string) (firecrackerBalloonStats, error) {
	var stats firecrackerBalloonStats
	if err := s.doFirecrackerAPIRequest(ctx, socketPath, http.MethodGet, "/balloon/statistics", nil, http.StatusOK, &stats); err != nil {
		return firecrackerBalloonStats{}, err
	}
	return stats, nil
}

func (s *Server) patchBalloonTarget(ctx context.Context, socketPath string, amountMiB int64) error {
	return s.doFirecrackerAPIRequest(ctx, socketPath, http.MethodPatch, "/balloon", struct {
		AmountMiB *int64 `json:"amount_mib"`
	}{AmountMiB: &amountMiB}, http.StatusNoContent, nil)
}

func (s *Server) firecrackerClientForSocket(socketPath string) *firecrackerSocketClient {
	if cached, ok := s.firecrackerClients.Load(socketPath); ok {
		return cached.(*firecrackerSocketClient)
	}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var dialer net.Dialer
			return dialer.DialContext(ctx, "unix", socketPath)
		},
	}
	client := &firecrackerSocketClient{
		httpClient: &http.Client{Transport: transport},
		transport:  transport,
	}
	actual, loaded := s.firecrackerClients.LoadOrStore(socketPath, client)
	if loaded {
		transport.CloseIdleConnections()
		return actual.(*firecrackerSocketClient)
	}
	return client
}

func (s *Server) closeFirecrackerClient(socketPath string) {
	client, ok := s.firecrackerClients.LoadAndDelete(socketPath)
	if !ok {
		return
	}
	client.(*firecrackerSocketClient).transport.CloseIdleConnections()
}

func (s *Server) doFirecrackerAPIRequest(ctx context.Context, socketPath, method, path string, payload any, successStatus int, out any) error {
	var body io.Reader
	if payload != nil {
		encoded, err := json.Marshal(payload)
		if err != nil {
			return fmt.Errorf("marshal firecracker request payload: %w", err)
		}
		body = bytes.NewReader(encoded)
	}
	client := s.firecrackerClientForSocket(socketPath)

	req, err := http.NewRequestWithContext(ctx, method, "http://firecracker"+path, body)
	if err != nil {
		return fmt.Errorf("build firecracker request: %w", err)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := client.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("call firecracker %s %s on %s: %w", method, path, socketPath, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == successStatus {
		if out == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			return nil
		}
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			return fmt.Errorf("decode firecracker response for %s %s: %w", method, path, err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}

	text, _ := io.ReadAll(resp.Body)
	var fcErr struct {
		FaultMessage string `json:"fault_message"`
	}
	if err := json.Unmarshal(text, &fcErr); err == nil && strings.TrimSpace(fcErr.FaultMessage) != "" {
		return fmt.Errorf("firecracker %s %s on %s: %s", method, path, socketPath, fcErr.FaultMessage)
	}
	message := strings.TrimSpace(string(text))
	if message == "" {
		message = resp.Status
	}
	return fmt.Errorf("firecracker %s %s on %s: %s", method, path, socketPath, message)
}

func (s *Server) stopVM(ctx context.Context, req StopRequest) error {
	return s.stopLegacyLocked(ctx, req.Name, req.PID)
}

func (s *Server) tryGracefulStop(ctx context.Context, req StopRequest) (bool, error) {
	if req.PID <= 0 || !processExists(req.PID) {
		return true, nil
	}
	paths, err := resolveInstanceRuntimePaths(s.config.InstancesDir, req.Name)
	if err != nil {
		return false, err
	}
	stopCtx, cancel := context.WithTimeout(vmContextForRequest(ctx), gracefulStopRequestTimeout)
	defer cancel()
	if err := requestGuestShutdown(stopCtx, paths.SocketPath); err != nil {
		return false, err
	}
	if err := waitForProcessExit(req.PID, gracefulStopTimeout); err != nil {
		return false, err
	}
	return true, nil
}

func (s *Server) shutdownRunningVMs(ctx context.Context) error {
	vms, err := s.listRunningVMs()
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("list running vms during runner shutdown: %w", err)
	}
	if len(vms) == 0 {
		return nil
	}
	s.log.Info("shutting down running vms before runner exit", "count", len(vms))

	limit := runnerShutdownConcurrency
	if limit < 1 {
		limit = 1
	}
	sem := make(chan struct{}, limit)
	var wg sync.WaitGroup
	var errMu sync.Mutex
	var errs []error

drainLoop:
	for _, vm := range vms {
		if ctx.Err() != nil {
			break
		}
		vm := vm
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			break drainLoop
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			if err := s.shutdownRunningVM(ctx, vm); err != nil {
				if ctx.Err() == nil {
					s.log.Warn("shutdown vm before runner exit", "name", vm.Name, "pids", vm.PIDs, "err", err)
				}
				errMu.Lock()
				errs = append(errs, fmt.Errorf("shutdown vm %q: %w", vm.Name, err))
				errMu.Unlock()
			}
		}()
	}
	wg.Wait()
	if ctx.Err() != nil {
		errs = append(errs, ctx.Err())
	}
	return errors.Join(errs...)
}

func (s *Server) shutdownRunningVM(ctx context.Context, vm runningVM) error {
	unlock, err := s.lockNameContext(ctx, vm.Name)
	if err != nil {
		return err
	}
	defer unlock()
	active, err := s.activeReceipt(vm.Name)
	if err != nil {
		return err
	}
	if active != nil {
		if active.CacheStopID != "" {
			return errors.New("managed cache stop already owns this runtime")
		}
		return s.stopReceiptLocked(ctx, *active, StopRequest{})
	}
	// Enumeration predates the lock: never use its PIDs or cgroup path.
	return s.stopLegacyLocked(ctx, vm.Name, 0)
}

func tryGracefulStopRunningVM(ctx context.Context, vm runningVM) (bool, error) {
	livePIDs := liveProcessPIDs(vm.PIDs)
	if len(livePIDs) == 0 {
		return true, nil
	}
	stopCtx, cancel := context.WithTimeout(ctx, gracefulStopRequestTimeout)
	defer cancel()
	if err := requestGuestShutdown(stopCtx, vm.SocketPath); err != nil {
		return false, err
	}
	deadline := time.Now().Add(gracefulStopTimeout)
	for _, pid := range livePIDs {
		if !processExists(pid) {
			continue
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return false, errProcessExitTimeout
		}
		if err := waitForProcessExit(pid, remaining); err != nil {
			return false, err
		}
	}
	return true, nil
}

func liveProcessPIDs(pids []int) []int {
	live := make([]int, 0, len(pids))
	seen := make(map[int]struct{}, len(pids))
	for _, pid := range pids {
		if pid <= 0 {
			continue
		}
		if _, ok := seen[pid]; ok {
			continue
		}
		seen[pid] = struct{}{}
		if processExists(pid) {
			live = append(live, pid)
		}
	}
	return live
}

var dataVolumeID = model.VolumeID

func (r StartRequest) Validate() error {
	if r.HAResource != "" || r.HAGeneration != 0 {
		if r.Kind != model.KindVM || r.RequestID == "" || !canonicalColdUUID(r.InstanceID) || !canonicalColdUUID(r.HAResource) || r.HAGeneration < 1 {
			return errors.New("HA requires a managed VM, resource UUID and positive generation")
		}
		if r.RootFS != nil || r.DiscardState {
			return errors.New("HA boot cannot specify a local root LV or discard RAM state")
		}
	}
	if b := r.RootFS; b != nil {
		if r.Kind != model.KindVM || r.RequestID == "" || !rootInstance.MatchString(r.InstanceID) || !b.validRoot() {
			return errors.New("rootfs requires a managed VM and an ext4 LV claim")
		}
	}
	if len(r.Volumes) > 8 || (len(r.Volumes) > 0 && (r.Kind != "vm" || r.RequestID == "")) {
		return errors.New("data drives require a managed VM with at most eight volumes")
	}
	for i, id := range r.Volumes {
		if !dataVolumeID.MatchString(id) || (i > 0 && id <= r.Volumes[i-1]) {
			return errors.New("invalid or unordered data volume IDs")
		}
	}
	if r.ShutdownTimeoutSeconds < 0 || r.ShutdownTimeoutSeconds > maxShutdownTimeoutSeconds {
		return fmt.Errorf("shutdown timeout must be 1–%d seconds or 0 for the default", maxShutdownTimeoutSeconds)
	}
	if r.Kind != "" && r.Kind != "vm" && r.Kind != "orb" {
		return errors.New("invalid instance kind")
	}
	if err := validateAbsolutePath("kernel path", r.KernelPath, true); err != nil {
		return err
	}
	if err := validateAbsolutePath("initrd path", r.InitrdPath, true); err != nil {
		return err
	}
	if r.RequestID != "" {
		if err := (StartResultRequest{r.Name, r.InstanceID, r.RequestID, r.HostBootID}).Validate(); err != nil {
			return err
		}
	}
	if !validName.MatchString(strings.TrimSpace(r.Name)) {
		return fmt.Errorf("invalid instance name %q", r.Name)
	}
	if !ifaceName.MatchString(strings.TrimSpace(r.TapDevice)) {
		return fmt.Errorf("tap device %q is invalid", r.TapDevice)
	}
	if _, err := net.ParseMAC(strings.TrimSpace(r.GuestMAC)); err != nil {
		return fmt.Errorf("guest mac %q is invalid: %w", r.GuestMAC, err)
	}
	if _, _, err := net.ParseCIDR(strings.TrimSpace(r.GuestAddr)); err != nil {
		return fmt.Errorf("guest addr %q is invalid: %w", r.GuestAddr, err)
	}
	if ip := net.ParseIP(strings.TrimSpace(r.GatewayAddr)); ip == nil {
		return fmt.Errorf("gateway addr %q is invalid", r.GatewayAddr)
	}
	for _, ns := range r.Nameservers {
		if ip := net.ParseIP(strings.TrimSpace(ns)); ip == nil {
			return fmt.Errorf("nameserver %q is invalid", ns)
		}
	}
	if r.VCPUCount < 1 {
		return errors.New("vcpu count must be >= 1")
	}
	if r.MemoryMiB < 1 {
		return errors.New("memory MiB must be >= 1")
	}
	if mode := model.NormalizeMemoryMode(r.MemoryMode); mode == model.MemoryModePool {
		if !validName.MatchString(strings.TrimSpace(r.MemoryPoolName)) {
			return fmt.Errorf("memory pool name %q is invalid", r.MemoryPoolName)
		}
		if r.MemoryPoolSizeBytes < 1 {
			return errors.New("memory pool size bytes must be >= 1")
		}
	}
	if r.Kind != "orb" && strings.TrimSpace(r.Bootstrap.Hostname) == "" {
		return errors.New("bootstrap hostname is required")
	}
	return nil
}

func (r MetricsRequest) Validate() error {
	if !validName.MatchString(strings.TrimSpace(r.Name)) {
		return fmt.Errorf("invalid instance name %q", r.Name)
	}
	return nil
}

func (r MemoryPoolRequest) Validate() error {
	if !validName.MatchString(strings.TrimSpace(r.Name)) {
		return fmt.Errorf("invalid memory pool name %q", r.Name)
	}
	return nil
}

func (s *Server) processRunnerForStart(ctx context.Context, req StartRequest, apiSocketPath string, serialLog io.Writer) (*exec.Cmd, error) {
	parentCgroup, err := s.prepareCgroupParentForStart(req)
	if err != nil {
		return nil, err
	}
	return s.buildJailedVMCommand(ctx, req, apiSocketPath, parentCgroup, serialLog)
}

func (s *Server) buildJailedVMCommand(ctx context.Context, req StartRequest, apiSocketPath, parentCgroup string, serialLog io.Writer) (*exec.Cmd, error) {
	if strings.TrimSpace(parentCgroup) == "" {
		return nil, errors.New("parent cgroup is required")
	}
	fcArgs := []string{"--enable-pci", "--api-sock", apiSocketPath}
	builder := firecracker.NewJailerCommandBuilder().
		WithID(req.Name).
		WithUID(s.config.JailerUID).
		WithGID(s.config.JailerGID).
		WithNumaNode(disabledJailerNumaNode).
		WithExecFile(s.config.FirecrackerBinary).
		WithChrootBaseDir(s.config.JailerBaseDir).
		WithCgroupVersion("2").
		WithFirecrackerArgs(fcArgs...).
		WithStdout(serialLog).
		WithStderr(serialLog)
	if s.config.JailerBinary != "" {
		builder = builder.WithBin(s.config.JailerBinary)
	}
	args := builder.Args()
	extra := []string{"--parent-cgroup", parentCgroup}
	for _, setting := range jailerCgroupSettings(req, s.config.VMPIDsMax) {
		extra = append(extra, "--cgroup", setting)
	}
	args = insertBeforeDoubleDash(args, extra...)
	cmd := exec.CommandContext(ctx, builder.Bin(), args...)
	cmd.Stdout = serialLog
	cmd.Stderr = serialLog
	return cmd, nil
}

func jailerCgroupSettings(req StartRequest, pidsMax int64) []string {
	settings := []string{
		fmt.Sprintf("cpu.max=%d %d", req.VCPUCount*defaultCgroupCPUQuotaPeriodMicros, defaultCgroupCPUQuotaPeriodMicros),
	}
	if model.NormalizeMemoryMode(req.MemoryMode) == model.MemoryModeFixed {
		settings = append(settings,
			fmt.Sprintf("memory.max=%d", FixedMemoryLimitBytes(req.MemoryMiB)),
			"memory.swap.max=0",
		)
	}
	settings = append(settings, fmt.Sprintf("pids.max=%d", pidsMax))
	return settings
}

func FixedMemoryLimitBytes(memoryMiB int64) int64 {
	if memoryMiB <= 0 {
		return 0
	}
	overheadMiB := memoryMiB / fixedMemoryOverheadDivisor
	if overheadMiB < fixedMemoryOverheadFloorMiB {
		overheadMiB = fixedMemoryOverheadFloorMiB
	}
	return (memoryMiB + overheadMiB) * miBBytes
}

func insertBeforeDoubleDash(args []string, insert ...string) []string {
	idx := len(args)
	for i, arg := range args {
		if arg == "--" {
			idx = i
			break
		}
	}
	withInsert := append([]string{}, args[:idx]...)
	withInsert = append(withInsert, insert...)
	withInsert = append(withInsert, args[idx:]...)
	return withInsert
}

func (c ServerConfig) normalized() ServerConfig {
	pidsMax := c.VMPIDsMax
	if pidsMax == 0 {
		pidsMax = defaultVMPIDsMax
	}
	return ServerConfig{
		HA: c.HA, HAHost: c.HAHost,
		FirecrackerBinary: strings.TrimSpace(c.FirecrackerBinary),
		JailerBinary:      strings.TrimSpace(c.JailerBinary),
		JailerBaseDir:     strings.TrimSpace(c.JailerBaseDir),
		JailerUID:         c.JailerUID,
		JailerGID:         c.JailerGID,
		InstancesDir:      strings.TrimSpace(c.InstancesDir),
		KernelPath:        strings.TrimSpace(c.KernelPath),
		InitrdPath:        strings.TrimSpace(c.InitrdPath),
		ImagesDir:         strings.TrimSpace(c.ImagesDir),
		VMPIDsMax:         pidsMax,
		CgroupRoot:        strings.TrimSpace(c.CgroupRoot),
		ColdStorage:       c.ColdStorage,
		MigrationStoreDir: strings.TrimSpace(c.MigrationStoreDir),
		RAMCacheBytes:     c.RAMCacheBytes,
	}
}

func (c ServerConfig) Validate() error {
	c = c.normalized()
	for label, path := range map[string]string{
		"firecracker binary path": c.FirecrackerBinary,
		"jailer binary path":      c.JailerBinary,
		"jailer base dir":         c.JailerBaseDir,
		"instances dir":           c.InstancesDir,
	} {
		if err := validateAbsolutePath(label, path, false); err != nil {
			return err
		}
	}
	if err := validateAbsolutePath("kernel path", c.KernelPath, c.ImagesDir != ""); err != nil {
		return err
	}
	if err := validateAbsolutePath("images directory", c.ImagesDir, true); err != nil {
		return err
	}
	if err := validateAbsolutePath("initrd path", c.InitrdPath, true); err != nil {
		return err
	}
	if c.JailerUID < 0 {
		return fmt.Errorf("jailer uid %d is invalid", c.JailerUID)
	}
	if c.JailerGID < 0 {
		return fmt.Errorf("jailer gid %d is invalid", c.JailerGID)
	}
	if c.VMPIDsMax < 1 {
		return fmt.Errorf("vm pids max %d is invalid", c.VMPIDsMax)
	}
	if c.RAMCacheBytes < 0 {
		return fmt.Errorf("RAM cache size %d is invalid", c.RAMCacheBytes)
	}
	if c.CgroupRoot != "" && !filepath.IsAbs(c.CgroupRoot) {
		return fmt.Errorf("cgroup root %q is not absolute", c.CgroupRoot)
	}
	if err := validateAbsolutePath("migration store", c.MigrationStoreDir, true); err != nil {
		return err
	}
	if c.ColdStorage.Host != "" {
		if _, err := exec.LookPath("losetup"); err != nil {
			return fmt.Errorf("cold storage requires losetup: %w", err)
		}
	}
	return c.ColdStorage.Validate()
}

// ResolveBootConfig selects boot files only from the administrator-managed images
// tree, the requesting instance's private upgrade generations, or the exact
// legacy pair. Resolve symlinks before checking containment so guests cannot
// expose other host files.
func (c ServerConfig) ResolveBootConfig(req StartRequest) (ServerConfig, error) {
	if req.KernelPath == "" {
		return c, nil
	}
	if req.KernelPath == c.KernelPath && req.InitrdPath == c.InitrdPath {
		return c, nil
	}
	root, rootErr := filepath.EvalSymlinks(c.ImagesDir)
	paths := []*string{&req.KernelPath, &req.InitrdPath}
	for _, path := range paths {
		if *path == "" {
			continue
		}
		resolved, err := filepath.EvalSymlinks(*path)
		if err != nil {
			return ServerConfig{}, fmt.Errorf("resolve boot artifact: %w", err)
		}
		rel, err := filepath.Rel(root, resolved)
		if rootErr != nil || !filepath.IsAbs(root) || err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			instance, pathErr := directChildPath(c.InstancesDir, req.Name)
			if pathErr != nil {
				return ServerConfig{}, pathErr
			}
			private, pathErr := filepath.Rel(instance, resolved)
			parts := strings.Split(private, string(filepath.Separator))
			if pathErr != nil || resolved != *path || len(parts) != 2 || !strings.HasPrefix(parts[0], "upgrade-") ||
				(parts[1] != "vmlinux" && parts[1] != "old-vmlinux" && parts[1] != "old-initrd") {
				return ServerConfig{}, fmt.Errorf("boot artifact %q is outside images directory %q and private upgrade generations", *path, root)
			}
		}
		info, err := os.Stat(resolved)
		if err != nil || !info.Mode().IsRegular() {
			return ServerConfig{}, fmt.Errorf("boot artifact %q must be a regular file", *path)
		}
		*path = resolved
	}
	c.KernelPath, c.InitrdPath = req.KernelPath, req.InitrdPath
	return c, nil
}

func resolveInstanceRuntimePaths(instancesDir, name string) (instanceRuntimePaths, error) {
	instanceDir, err := directChildPath(instancesDir, name)
	if err != nil {
		return instanceRuntimePaths{}, fmt.Errorf("resolve instance directory for %q: %w", name, err)
	}
	return instanceRuntimePaths{
		SocketPath: filepath.Join(instanceDir, "firecracker.sock"),
		LogPath:    filepath.Join(instanceDir, "firecracker.log"),
		SerialLog:  filepath.Join(instanceDir, "serial.log"),
		RootFSPath: filepath.Join(instanceDir, "disk", "rootfs.img"),
	}, nil
}

func resolveJailerRuntimePaths(jailerBaseDir, firecrackerBinary, name string) (jailerRuntimePaths, error) {
	execName := strings.TrimSpace(filepath.Base(strings.TrimSpace(firecrackerBinary)))
	if execName == "" || execName == "." || execName == string(filepath.Separator) {
		return jailerRuntimePaths{}, fmt.Errorf("resolve jailer workspace for %q: firecracker binary path %q is invalid", name, firecrackerBinary)
	}
	baseDir, err := directChildPath(jailerBaseDir, execName)
	if err != nil {
		return jailerRuntimePaths{}, fmt.Errorf("resolve jailer workspace base for %q: %w", name, err)
	}
	workspaceDir, err := directChildPath(baseDir, name)
	if err != nil {
		return jailerRuntimePaths{}, fmt.Errorf("resolve jailer workspace for %q: %w", name, err)
	}
	rootDir := filepath.Join(workspaceDir, "root")
	return jailerRuntimePaths{
		WorkspaceDir: workspaceDir,
		RootDir:      rootDir,
		SocketPath:   filepath.Join(rootDir, "firecracker.sock"),
		LogPath:      filepath.Join(rootDir, "firecracker.log"),
	}, nil
}

// sun_path holds 108 bytes including the terminating NUL.
const maxUnixSocketPathLen = len(syscall.RawSockaddrUnix{}.Path) - 1

// validateHostSocketPaths rejects names whose host-side sockets cannot be
// dialed by absolute path. The SDK probes the jailed API socket after the
// jailer has launched, so an over-long path would surface only as an uncertain
// start; check before any launch effect instead.
func validateHostSocketPaths(cfg ServerConfig, name, kind string) error {
	paths, err := resolveInstanceRuntimePaths(cfg.InstancesDir, name)
	if err != nil {
		return err
	}
	jailerPaths, err := resolveJailerRuntimePaths(cfg.JailerBaseDir, cfg.FirecrackerBinary, name)
	if err != nil {
		return err
	}
	sockets := []string{jailerPaths.SocketPath, paths.SocketPath}
	if kind == "orb" {
		sockets = append(sockets, filepath.Join(filepath.Dir(paths.SocketPath), "orb.vsock"))
	}
	for _, path := range sockets {
		if len(path) > maxUnixSocketPathLen {
			return fmt.Errorf("unix socket path %s is %d bytes, limit %d; shorten SRV_JAILER_BASE_DIR or SRV_DATA_DIR", path, len(path), maxUnixSocketPathLen)
		}
	}
	return nil
}

func validateStartRuntimeFiles(cfg ServerConfig, paths instanceRuntimePaths, image bool) error {
	files := map[string]string{
		"firecracker binary": cfg.FirecrackerBinary,
		"jailer binary":      cfg.JailerBinary,
		"kernel":             cfg.KernelPath,
	}
	if image {
		files["rootfs"] = paths.RootFSPath
	}
	for label, path := range files {
		if _, err := os.Stat(path); err != nil {
			return fmt.Errorf("stat %s %s: %w", label, path, err)
		}
	}
	if err := validateJailedFirecrackerBinary(cfg.FirecrackerBinary); err != nil {
		return err
	}
	if cfg.InitrdPath != "" {
		if _, err := os.Stat(cfg.InitrdPath); err != nil {
			return fmt.Errorf("stat initrd %s: %w", cfg.InitrdPath, err)
		}
	}
	return nil
}

func validateJailedFirecrackerBinary(path string) error {
	interp, err := elfInterpreter(path)
	if err != nil {
		return fmt.Errorf("inspect firecracker binary %s: %w", path, err)
	}
	if interp == "" {
		return nil
	}
	return fmt.Errorf("firecracker binary %s is dynamically linked via %s; Firecracker jailer requires a statically linked firecracker binary (default musl build)", path, interp)
}

func elfInterpreter(path string) (string, error) {
	binary, err := elf.Open(path)
	if err != nil {
		return "", err
	}
	defer binary.Close()

	for _, prog := range binary.Progs {
		if prog.Type != elf.PT_INTERP {
			continue
		}
		payload, err := io.ReadAll(prog.Open())
		if err != nil {
			return "", fmt.Errorf("read PT_INTERP: %w", err)
		}
		return strings.TrimRight(string(payload), "\x00\n"), nil
	}

	return "", nil
}

func prepareJailedRuntimeHandler(hostPaths instanceRuntimePaths, jailerPaths jailerRuntimePaths, jailerGID int) firecracker.Handler {
	return firecracker.Handler{
		Name: firecracker.CreateLogFilesHandlerName,
		Fn: func(_ context.Context, m *firecracker.Machine) error {
			if err := os.MkdirAll(jailerPaths.RootDir, 0o755); err != nil {
				return fmt.Errorf("create jail root: %w", err)
			}
			if err := prepareFirecrackerLogFile(hostPaths.LogPath, jailerGID); err != nil {
				return err
			}
			if err := bindFileIntoJail(hostPaths.LogPath, jailerPaths.LogPath, false); err != nil {
				return err
			}
			if err := exposeJailedSocket(hostPaths.SocketPath, m.Cfg.SocketPath); err != nil {
				return err
			}
			m.Cfg.LogPath = filepath.Base(jailerPaths.LogPath)
			return nil
		},
	}
}

func prepareFirecrackerLogFile(path string, gid int) error {
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			if err := os.Remove(path); err != nil {
				return fmt.Errorf("remove stale log symlink %s: %w", path, err)
			}
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("stat log file %s: %w", path, err)
	}
	// Firecracker rewrites its configured log path from the beginning on each
	// boot. Truncate first so a shorter new run cannot leave stale old bytes past
	// EOF for `srv logs` and `srv logs -f` to surface later.
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o660)
	if err != nil {
		return fmt.Errorf("open log file %s: %w", path, err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("close log file %s: %w", path, err)
	}
	if err := os.Chmod(path, 0o660); err != nil {
		return fmt.Errorf("chmod log file %s: %w", path, err)
	}
	if err := os.Chown(path, -1, gid); err != nil {
		return fmt.Errorf("chown log file %s: %w", path, err)
	}
	return nil
}

func exposeJailedSocket(hostSocketPath, jailedSocketPath string) error {
	if err := os.Remove(hostSocketPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove stale firecracker socket alias %s: %w", hostSocketPath, err)
	}
	if err := os.Symlink(jailedSocketPath, hostSocketPath); err != nil {
		return fmt.Errorf("link firecracker socket %s -> %s: %w", hostSocketPath, jailedSocketPath, err)
	}
	return nil
}

func cleanupJailedRuntimePaths(hostPaths instanceRuntimePaths, jailerPaths jailerRuntimePaths) error {
	// Never recurse into a mounted disk or unlink an exposed file while its
	// mount is still live. Failed unmounts must keep runtime cleanup fenced.
	if err := unmountJail(jailerPaths.WorkspaceDir); err != nil {
		return err
	}
	var errs []error
	if err := os.Remove(filepath.Join(filepath.Dir(hostPaths.SocketPath), "orb.vsock")); err != nil && !os.IsNotExist(err) {
		errs = append(errs, fmt.Errorf("remove orb socket: %w", err))
	}
	if err := os.Remove(hostPaths.SocketPath); err != nil && !os.IsNotExist(err) {
		errs = append(errs, fmt.Errorf("remove firecracker socket alias %s: %w", hostPaths.SocketPath, err))
	}
	if err := os.RemoveAll(jailerPaths.WorkspaceDir); err != nil && !os.IsNotExist(err) {
		errs = append(errs, fmt.Errorf("remove jailer workspace %s: %w", jailerPaths.WorkspaceDir, err))
	}
	// Persist the unlinks before closing the start receipt. Otherwise a power
	// loss can leave a closed receipt and an unowned path that blocks rejoin.
	for _, path := range []string{hostPaths.SocketPath, jailerPaths.WorkspaceDir} {
		if err := syncDirectory(filepath.Dir(path)); err != nil && !os.IsNotExist(err) {
			errs = append(errs, fmt.Errorf("sync runtime cleanup for %s: %w", path, err))
		}
	}
	return errors.Join(errs...)
}

func (s *Server) cleanupVMRuntime(name string) error {
	hostPaths, err := resolveInstanceRuntimePaths(s.config.InstancesDir, name)
	if err != nil {
		return err
	}
	s.closeFirecrackerClient(hostPaths.SocketPath)
	jailerPaths, err := resolveJailerRuntimePaths(s.config.JailerBaseDir, s.config.FirecrackerBinary, name)
	if err != nil {
		return err
	}
	return cleanupJailedRuntimePaths(hostPaths, jailerPaths)
}

func (r StopRequest) Validate() error {
	if r.RequestID != "" {
		if err := (StartResultRequest{r.Name, r.InstanceID, r.RequestID, r.HostBootID}).Validate(); err != nil {
			return err
		}
	}
	if !validName.MatchString(strings.TrimSpace(r.Name)) {
		return fmt.Errorf("invalid instance name %q", r.Name)
	}
	if r.PID < 0 {
		return fmt.Errorf("pid %d is invalid", r.PID)
	}
	if r.SaveState && r.CacheState {
		return errors.New("save_state and cache_state are mutually exclusive")
	}
	if r.CacheStopID != "" && (!canonicalColdUUID(r.CacheStopID) || r.RequestID == "" || r.SaveState) {
		return errors.New("cache stop requires a stop UUID and a managed start, and cannot request a strict save")
	}
	return nil
}

func validateAbsolutePath(label, path string, allowEmpty bool) error {
	path = strings.TrimSpace(path)
	if path == "" {
		if allowEmpty {
			return nil
		}
		return fmt.Errorf("%s is required", label)
	}
	if !filepath.IsAbs(path) {
		return fmt.Errorf("%s %q must be absolute", label, path)
	}
	return nil
}

func listenUnixSocket(socketPath, clientGroup string) (net.Listener, error) {
	if strings.TrimSpace(socketPath) == "" {
		socketPath = DefaultSocketPath
	}
	if err := os.MkdirAll(filepath.Dir(socketPath), 0o755); err != nil {
		return nil, fmt.Errorf("create helper socket directory: %w", err)
	}
	if info, err := os.Lstat(socketPath); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("helper socket path %s already exists and is not a socket", socketPath)
		}
		if err := os.Remove(socketPath); err != nil {
			return nil, fmt.Errorf("remove stale helper socket %s: %w", socketPath, err)
		}
	} else if !os.IsNotExist(err) {
		return nil, fmt.Errorf("stat helper socket %s: %w", socketPath, err)
	}

	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		return nil, fmt.Errorf("listen on helper socket %s: %w", socketPath, err)
	}
	mode := os.FileMode(0o600)
	if strings.TrimSpace(clientGroup) != "" {
		group, err := user.LookupGroup(clientGroup)
		if err != nil {
			listener.Close()
			return nil, fmt.Errorf("lookup client group %q: %w", clientGroup, err)
		}
		gid, err := strconv.Atoi(group.Gid)
		if err != nil {
			listener.Close()
			return nil, fmt.Errorf("parse gid for group %q: %w", clientGroup, err)
		}
		if gid != os.Getegid() {
			if err := os.Chown(socketPath, os.Geteuid(), gid); err != nil {
				listener.Close()
				return nil, fmt.Errorf("chown helper socket %s: %w", socketPath, err)
			}
		}
		mode = 0o660
	}
	if err := os.Chmod(socketPath, mode); err != nil {
		listener.Close()
		return nil, fmt.Errorf("chmod helper socket %s: %w", socketPath, err)
	}
	return listener, nil
}

func respondError(w http.ResponseWriter, status int, err error) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(errorResponse{Error: err.Error()})
}

func stopProcessWithGrace(pid int, timeout time.Duration) error {
	if pid <= 0 {
		return nil
	}
	if timeout > 0 {
		if err := syscall.Kill(pid, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
			return fmt.Errorf("signal firecracker pid %d: %w", pid, err)
		}
		if err := waitForProcessExit(pid, timeout); err == nil {
			return nil
		}
	}
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return fmt.Errorf("kill firecracker pid %d: %w", pid, err)
	}
	if err := waitForProcessExit(pid, postKillWaitTimeout); err != nil {
		return err
	}
	return nil
}

func waitForProcessExitByPolling(pid int, timeout time.Duration) error {
	if pid <= 0 || !processExists(pid) {
		return nil
	}
	if timeout <= 0 {
		return fmt.Errorf("wait for firecracker pid %d to exit: %w", pid, errProcessExitTimeout)
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if !processExists(pid) {
			return nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	if !processExists(pid) {
		return nil
	}
	return fmt.Errorf("wait for firecracker pid %d to exit after %s: %w", pid, timeout, errProcessExitTimeout)
}

func processExists(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil
}

func detectJailerCgroupVersion() string {
	if _, err := currentCgroupPath(); err == nil {
		return "2"
	}
	return "1"
}

func (s *Server) prepareCgroupParentForStart(req StartRequest) (string, error) {
	if model.NormalizeMemoryMode(req.MemoryMode) != model.MemoryModePool {
		return s.prepareFirecrackerCgroupParent()
	}
	return s.prepareMemoryPoolCgroupParent(req.MemoryPoolName, req.MemoryPoolSizeBytes)
}

func (s *Server) prepareFirecrackerCgroupParent() (string, error) {
	rootRel, rootPath, err := s.prepareFirecrackerCgroupRoots()
	if err != nil {
		return "", err
	}
	vmRootPath := filepath.Join(rootPath, firecrackerVMRootCgroupName)
	if err := createDirAll(vmRootPath, 0o755); err != nil {
		return "", fmt.Errorf("create firecracker cgroup root %s: %w", vmRootPath, err)
	}
	if err := enableCgroupControllers(vmRootPath, "cpu", "memory", "pids"); err != nil {
		return "", err
	}
	return strings.TrimPrefix(filepath.Join(rootRel, firecrackerVMRootCgroupName), "/"), nil
}

func (s *Server) prepareMemoryPoolCgroupParent(poolName string, poolSizeBytes int64) (string, error) {
	s.poolMu.Lock()
	defer s.poolMu.Unlock()
	if !validName.MatchString(strings.TrimSpace(poolName)) {
		return "", fmt.Errorf("invalid memory pool name %q", poolName)
	}
	if poolSizeBytes < 1 {
		return "", fmt.Errorf("memory pool size bytes %d is invalid", poolSizeBytes)
	}
	rootRel, rootPath, err := s.prepareFirecrackerCgroupRoots()
	if err != nil {
		return "", err
	}
	poolRootPath := filepath.Join(rootPath, firecrackerPoolRootCgroupName)
	poolPath, err := directChildPath(poolRootPath, poolName)
	if err != nil {
		return "", fmt.Errorf("resolve firecracker memory pool cgroup for %q: %w", poolName, err)
	}
	if err := createDirAll(poolPath, 0o755); err != nil {
		return "", fmt.Errorf("create firecracker memory pool cgroup %s: %w", poolPath, err)
	}
	if err := enableCgroupControllers(poolPath, "cpu", "memory", "pids"); err != nil {
		return "", err
	}
	lock, err := s.lockPoolMemory(poolPath, "")
	if err != nil {
		return "", err
	}
	defer lock.Close()
	if err := writeCgroupValue(poolPath, "memory.max", strconv.FormatInt(poolSizeBytes, 10)); err != nil {
		return "", err
	}
	if err := writeCgroupValue(poolPath, "memory.swap.max", "0"); err != nil {
		return "", err
	}
	return strings.TrimPrefix(filepath.Join(rootRel, firecrackerPoolRootCgroupName, poolName), "/"), nil
}

func (s *Server) prepareFirecrackerCgroupRoots() (string, string, error) {
	rootRel, err := s.delegatedCgroupRoot()
	if err != nil {
		return "", "", err
	}
	rootPath := cgroupPathOnHost(rootRel)
	supervisorPath := filepath.Join(rootPath, firecrackerSupervisorCgroupName)
	poolRootPath := filepath.Join(rootPath, firecrackerPoolRootCgroupName)
	if err := createDirAll(supervisorPath, 0o755); err != nil {
		return "", "", fmt.Errorf("create cgroup supervisor %s: %w", supervisorPath, err)
	}
	if err := createDirAll(poolRootPath, 0o755); err != nil {
		return "", "", fmt.Errorf("create firecracker pool root %s: %w", poolRootPath, err)
	}
	currentRel, err := currentCgroupPath()
	if err != nil {
		return "", "", fmt.Errorf("read current cgroup path: %w", err)
	}
	supervisorRel := filepath.Join(rootRel, firecrackerSupervisorCgroupName)
	if currentRel != supervisorRel {
		if err := moveProcessToCgroup(os.Getpid(), supervisorPath); err != nil {
			return "", "", err
		}
	}
	if err := enableCgroupControllers(rootPath, "cpu", "memory", "pids"); err != nil {
		return "", "", err
	}
	if err := enableCgroupControllers(poolRootPath, "cpu", "memory", "pids"); err != nil {
		return "", "", err
	}
	return rootRel, rootPath, nil
}

func (s *Server) delegatedCgroupRoot() (string, error) {
	s.cgroupMu.Lock()
	defer s.cgroupMu.Unlock()
	if s.delegatedCgroupRel != "" {
		return s.delegatedCgroupRel, nil
	}
	if s.config.CgroupRoot != "" {
		s.delegatedCgroupRel = s.config.CgroupRoot
		return s.delegatedCgroupRel, nil
	}
	currentRel, err := currentCgroupPath()
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(currentRel) {
		return "", fmt.Errorf("current cgroup path %q is not absolute", currentRel)
	}
	switch filepath.Base(currentRel) {
	case firecrackerSupervisorCgroupName, systemdControlCgroupName:
		currentRel = filepath.Dir(currentRel)
	}
	s.delegatedCgroupRel = currentRel
	return s.delegatedCgroupRel, nil
}

func (s *Server) readInstanceMetrics(_ context.Context, req MetricsRequest) (MetricsResponse, error) {
	rootRel, err := s.delegatedCgroupRoot()
	if err != nil {
		return MetricsResponse{}, err
	}
	cgroupPath, _, err := resolveFirecrackerCgroupPath(rootRel, req.Name)
	if err != nil {
		return MetricsResponse{}, err
	}
	cpuUsageUsec, err := readCPUUsageUsec(filepath.Join(cgroupPath, "cpu.stat"))
	if err != nil {
		return MetricsResponse{}, err
	}
	memoryCurrentBytes, err := readInt64File(filepath.Join(cgroupPath, "memory.current"))
	if err != nil {
		return MetricsResponse{}, err
	}
	memoryLimitBytes, err := readInt64File(filepath.Join(cgroupPath, "memory.max"))
	if err != nil {
		return MetricsResponse{}, err
	}
	return MetricsResponse{
		CPUUsageUsec:       cpuUsageUsec,
		MemoryCurrentBytes: memoryCurrentBytes,
		MemoryLimitBytes:   memoryLimitBytes,
	}, nil
}

func moveProcessToCgroup(pid int, cgroupPath string) error {
	if pid <= 0 {
		return fmt.Errorf("move process to cgroup %s: invalid pid %d", cgroupPath, pid)
	}
	if err := writeTextFile(filepath.Join(cgroupPath, "cgroup.procs"), []byte(strconv.Itoa(pid)), 0o644); err != nil {
		return fmt.Errorf("move pid %d into cgroup %s: %w", pid, cgroupPath, err)
	}
	return nil
}

func enableCgroupControllers(cgroupPath string, controllers ...string) error {
	available, err := readCgroupControllerFile(filepath.Join(cgroupPath, "cgroup.controllers"))
	if err != nil {
		return fmt.Errorf("read cgroup controllers for %s: %w", cgroupPath, err)
	}
	enabled, err := readCgroupControllerFile(filepath.Join(cgroupPath, "cgroup.subtree_control"))
	if err != nil {
		return fmt.Errorf("read cgroup subtree control for %s: %w", cgroupPath, err)
	}
	// Account per-VM I/O when delegated, without requiring blkcg on old hosts.
	if _, ok := available["io"]; ok {
		controllers = append(controllers, "io")
	}
	var ops []string
	for _, controller := range controllers {
		if _, ok := available[controller]; !ok {
			return fmt.Errorf("cgroup %s does not expose delegated %s controller", cgroupPath, controller)
		}
		if _, ok := enabled[controller]; ok {
			continue
		}
		ops = append(ops, "+"+controller)
	}
	if len(ops) == 0 {
		return nil
	}
	if err := writeTextFile(filepath.Join(cgroupPath, "cgroup.subtree_control"), []byte(strings.Join(ops, " ")), 0o644); err != nil {
		return fmt.Errorf("enable cgroup controllers %v for %s: %w", controllers, cgroupPath, err)
	}
	return nil
}

func writeCgroupValue(cgroupPath, fileName, value string) error {
	if err := writeTextFile(filepath.Join(cgroupPath, fileName), []byte(value), 0o644); err != nil {
		return fmt.Errorf("write %s for %s: %w", fileName, cgroupPath, err)
	}
	return nil
}

func readCgroupControllerFile(path string) (map[string]struct{}, error) {
	payload, err := readTextFile(path)
	if err != nil {
		return nil, err
	}
	values := make(map[string]struct{})
	for _, controller := range strings.Fields(string(payload)) {
		values[strings.TrimPrefix(controller, "+")] = struct{}{}
	}
	return values, nil
}

func readCPUUsageUsec(path string) (uint64, error) {
	payload, err := readTextFile(path)
	if err != nil {
		return 0, fmt.Errorf("read cpu stat %s: %w", path, err)
	}
	for _, line := range strings.Split(string(payload), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 || fields[0] != "usage_usec" {
			continue
		}
		value, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			return 0, fmt.Errorf("parse cpu usage from %s: %w", path, err)
		}
		return value, nil
	}
	return 0, fmt.Errorf("usage_usec missing from %s", path)
}

func readInt64File(path string) (int64, error) {
	payload, err := readTextFile(path)
	if err != nil {
		return 0, fmt.Errorf("read %s: %w", path, err)
	}
	trimmed := strings.TrimSpace(string(payload))
	if trimmed == "max" {
		return 0, nil
	}
	value, err := strconv.ParseInt(trimmed, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse %s: %w", path, err)
	}
	return value, nil
}

func readCgroupPIDs(path string) ([]int, error) {
	payload, err := readTextFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	pids := make([]int, 0)
	for _, field := range strings.Fields(string(payload)) {
		pid, err := strconv.Atoi(field)
		if err != nil {
			return nil, fmt.Errorf("parse pid %q from %s: %w", field, path, err)
		}
		if pid > 0 {
			pids = append(pids, pid)
		}
	}
	return pids, nil
}

func cgroupPathOnHost(rel string) string {
	return filepath.Join(cgroupFSRoot, strings.TrimPrefix(rel, "/"))
}

func (s *Server) listRunningVMs() ([]runningVM, error) {
	rootRel, err := s.delegatedCgroupRoot()
	if err != nil {
		return nil, err
	}
	rootPath := cgroupPathOnHost(rootRel)
	vms := make([]runningVM, 0)
	if err := s.appendRunningVMsFromRoot(&vms, filepath.Join(rootPath, firecrackerVMRootCgroupName)); err != nil {
		return nil, err
	}

	poolRoot := filepath.Join(rootPath, firecrackerPoolRootCgroupName)
	poolEntries, err := os.ReadDir(poolRoot)
	if err != nil {
		if os.IsNotExist(err) {
			return vms, nil
		}
		return nil, fmt.Errorf("list firecracker memory pool cgroups: %w", err)
	}
	for _, poolEntry := range poolEntries {
		if !poolEntry.IsDir() {
			continue
		}
		poolPath, err := directChildPath(poolRoot, poolEntry.Name())
		if err != nil {
			return nil, fmt.Errorf("resolve firecracker memory pool cgroup for %q: %w", poolEntry.Name(), err)
		}
		if err := s.appendRunningVMsFromRoot(&vms, poolPath); err != nil {
			return nil, err
		}
	}
	return vms, nil
}

func (s *Server) appendRunningVMsFromRoot(vms *[]runningVM, parent string) error {
	entries, err := os.ReadDir(parent)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("list firecracker vm cgroups under %s: %w", parent, err)
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		name := entry.Name()
		cgroupPath, err := directChildPath(parent, name)
		if err != nil {
			return fmt.Errorf("resolve firecracker cgroup for %q: %w", name, err)
		}
		pids, err := readCgroupPIDs(filepath.Join(cgroupPath, "cgroup.procs"))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return err
		}
		pids = liveProcessPIDs(pids)
		if len(pids) == 0 {
			continue
		}
		paths, err := resolveInstanceRuntimePaths(s.config.InstancesDir, name)
		if err != nil {
			return err
		}
		*vms = append(*vms, runningVM{
			Name:       name,
			CgroupPath: cgroupPath,
			SocketPath: paths.SocketPath,
			PIDs:       pids,
		})
	}
	return nil
}

func firecrackerFixedCgroupPathUnder(cgroupRel, name string) (string, error) {
	if !filepath.IsAbs(cgroupRel) {
		return "", fmt.Errorf("current cgroup path %q is not absolute", cgroupRel)
	}
	vmRoot := filepath.Join(cgroupPathOnHost(cgroupRel), firecrackerVMRootCgroupName)
	child, err := directChildPath(vmRoot, name)
	if err != nil {
		return "", fmt.Errorf("resolve firecracker cgroup for %q: %w", name, err)
	}
	return child, nil
}

func resolveFirecrackerCgroupPath(cgroupRel, name string) (string, string, error) {
	child, err := firecrackerFixedCgroupPathUnder(cgroupRel, name)
	if err != nil {
		return "", "", err
	}
	if _, err := os.Stat(child); err == nil {
		return child, "", nil
	} else if !os.IsNotExist(err) {
		return "", "", fmt.Errorf("stat firecracker cgroup for %q: %w", name, err)
	}
	return findExistingPooledFirecrackerCgroupPath(cgroupRel, name)
}

func findExistingPooledFirecrackerCgroupPath(cgroupRel, name string) (string, string, error) {
	if !filepath.IsAbs(cgroupRel) {
		return "", "", fmt.Errorf("current cgroup path %q is not absolute", cgroupRel)
	}
	poolRoot := filepath.Join(cgroupPathOnHost(cgroupRel), firecrackerPoolRootCgroupName)
	entries, err := os.ReadDir(poolRoot)
	if err != nil {
		if os.IsNotExist(err) {
			return "", "", os.ErrNotExist
		}
		return "", "", fmt.Errorf("list firecracker memory pool cgroups: %w", err)
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		poolPath, err := directChildPath(poolRoot, entry.Name())
		if err != nil {
			return "", "", fmt.Errorf("resolve firecracker memory pool cgroup for %q: %w", entry.Name(), err)
		}
		child, err := directChildPath(poolPath, name)
		if err != nil {
			return "", "", fmt.Errorf("resolve pooled firecracker cgroup for %q: %w", name, err)
		}
		if _, err := os.Stat(child); err == nil {
			return child, poolPath, nil
		} else if !os.IsNotExist(err) {
			return "", "", fmt.Errorf("stat pooled firecracker cgroup for %q: %w", name, err)
		}
	}
	return "", "", os.ErrNotExist
}

func (s *Server) cleanupFirecrackerCgroup(name string) error {
	rootRel, err := s.delegatedCgroupRoot()
	if err != nil {
		return fmt.Errorf("cleanup firecracker cgroup for %q: %w", name, err)
	}
	return cleanupFirecrackerCgroupUnder(rootRel, name)
}

func cleanupFirecrackerCgroupUnder(rootRel, name string) error {
	cgroupPath, _, err := resolveFirecrackerCgroupPath(rootRel, name)
	if err != nil {
		return fmt.Errorf("cleanup firecracker cgroup for %q: %w", name, err)
	}
	return cleanupFirecrackerCgroupPath(name, cgroupPath)
}

func cleanupFirecrackerCgroupPath(name, cgroupPath string) error {
	if err := removePath(cgroupPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("cleanup firecracker cgroup for %q: remove %s: %w", name, cgroupPath, err)
	}
	return nil
}

func (s *Server) deleteMemoryPoolCgroup(_ context.Context, req MemoryPoolRequest) error {
	s.poolMu.Lock()
	defer s.poolMu.Unlock()
	rootRel, err := s.delegatedCgroupRoot()
	if err != nil {
		return fmt.Errorf("delete memory pool cgroup for %q: %w", req.Name, err)
	}
	poolRoot := filepath.Join(cgroupPathOnHost(rootRel), firecrackerPoolRootCgroupName)
	poolPath, err := directChildPath(poolRoot, req.Name)
	if err != nil {
		return fmt.Errorf("delete memory pool cgroup for %q: %w", req.Name, err)
	}
	if err := removePath(poolPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("delete memory pool cgroup for %q: remove %s: %w", req.Name, poolPath, err)
	}
	return nil
}

func readUnifiedCgroupPath(path string) (string, error) {
	payload, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", path, err)
	}
	for _, line := range strings.Split(string(payload), "\n") {
		if !strings.HasPrefix(line, "0::") {
			continue
		}
		cgroupPath := strings.TrimSpace(strings.TrimPrefix(line, "0::"))
		if cgroupPath == "" {
			return "/", nil
		}
		if !filepath.IsAbs(cgroupPath) {
			return "", fmt.Errorf("unified cgroup path %q is not absolute", cgroupPath)
		}
		return cgroupPath, nil
	}
	return "", fmt.Errorf("could not find a unified cgroup entry in %s", path)
}

func directChildPath(base, name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", errors.New("name is empty")
	}
	if name == "." || name == ".." || filepath.Base(name) != name {
		return "", fmt.Errorf("name %q must be a single path segment", name)
	}
	return filepath.Join(filepath.Clean(base), name), nil
}
