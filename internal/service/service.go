package service

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	gssh "github.com/gliderlabs/ssh"
	"github.com/olekukonko/tablewriter"
	"github.com/olekukonko/tablewriter/tw"
	"golang.org/x/crypto/ssh"
	"golang.org/x/sync/errgroup"
	"tailscale.com/client/local"
	"tailscale.com/tsnet"

	"srv/internal/config"
	"srv/internal/format"
	"srv/internal/front"
	"srv/internal/host"
	"srv/internal/model"
	"srv/internal/offsite"
	"srv/internal/provision"
	"srv/internal/storage"
	"srv/internal/store"
	"srv/internal/transfer"
	"srv/internal/vmrunner"
	"srv/internal/wazuh"
)

type App struct {
	cfg                config.Config
	haMaintenance      bool
	log                *slog.Logger
	store              *store.Store
	provisioner        *provision.Provisioner
	tailscale          *tsnet.Server
	migrationTickets   sync.Map // one-shot direct streams, owned by trusted frontend commands
	haChallenges       sync.Map // operation ID to a single short-lived management challenge
	migrationMetrics   migrationMetrics
	haMonitor          haMonitor
	poolMonitor        poolMonitor
	transfers          transfer.Budget
	migrationDial      func(context.Context, string, string) (net.Conn, error)
	migrations         *front.Router
	localAPI           *local.Client
	sshServer          *gssh.Server
	zenGateway         *zenGatewayManager
	deepseekGateway    *deepseekGatewayManager
	integrationGateway *integrationGatewayManager
	ampConnectGateway  *ampConnectGatewayManager
	gatewayMu          sync.Mutex // Covers inventory reads through reconciliation and cleanup.
	cutoverMu          sync.Mutex
	recoveryTransfers  sync.WaitGroup
	backupJobs         backupJobs
	backupSchedule     scheduleState
	mu                 sync.Mutex
	lockMu             sync.Mutex
	locks              map[string]*instanceLockEntry
	backendID          string
}

type instanceLockEntry struct {
	mu   sync.Mutex
	refs int
	// Protected by lockMu, not mu: stop must interrupt blocked HA work
	// before it waits for the instance. IDs prevent reuse across replacement.
	stops          map[string]int
	workInstanceID string
	abortWork      context.CancelFunc
	syncJob        string
	syncID         string
	syncRound      int64
}

type commandResult struct {
	stdout   string
	stderr   string
	exitCode int
}

type outputFormat uint8

const (
	outputFormatText outputFormat = iota
	outputFormatJSON
)

type commandRequest struct {
	args   []string
	format outputFormat
	via    string
}

type commandActionJSON struct {
	Action   string              `json:"action"`
	Instance instanceSummaryJSON `json:"instance"`
}

type instanceSummaryJSON struct {
	Name            string `json:"name"`
	HA              string `json:"ha,omitempty"`
	Kind            string `json:"kind"`
	GuestNetwork    string `json:"guest_network,omitempty"`
	Image           string `json:"image"`
	State           string `json:"state"`
	MigrationPhase  string `json:"migration_phase,omitempty"`
	MigrationTarget string `json:"migration_target,omitempty"`
	VCPUCount       int64  `json:"vcpu_count,omitempty"`
	MemoryMiB       int64  `json:"memory_mib,omitempty"`
	MemoryMode      string `json:"memory_mode,omitempty"`
	MemoryPoolID    string `json:"memory_pool_id,omitempty"`
	RootFSSizeBytes int64  `json:"rootfs_size_bytes,omitempty"`
	TailscaleName   string `json:"tailscale_name,omitempty"`
	TailscaleIP     string `json:"tailscale_ip,omitempty"`
	Connect         string `json:"connect,omitempty"`
}

type inspectResponseJSON struct {
	Instance     inspectInstanceJSON      `json:"instance"`
	Integrations []inspectIntegrationJSON `json:"integrations,omitempty"`
	Events       []inspectEventJSON       `json:"events"`
}

type inspectInstanceJSON struct {
	ID                  string          `json:"id"`
	HA                  string          `json:"ha,omitempty"`
	BackendID           string          `json:"backend_id"`
	ImportPhase         string          `json:"import_phase,omitempty"`
	BootstrapGeneration *int64          `json:"bootstrap_generation,omitempty"`
	Name                string          `json:"name"`
	Kind                string          `json:"kind"`
	GuestNetwork        string          `json:"guest_network,omitempty"`
	Image               string          `json:"image"`
	State               string          `json:"state"`
	MigrationPhase      string          `json:"migration_phase,omitempty"`
	MigrationTarget     string          `json:"migration_target,omitempty"`
	CreatedByUser       string          `json:"created_by_user,omitempty"`
	CreatedByNode       string          `json:"created_by_node,omitempty"`
	CreatedAt           time.Time       `json:"created_at"`
	UpdatedAt           time.Time       `json:"updated_at"`
	VCPUCount           int64           `json:"vcpu_count,omitempty"`
	MemoryMiB           int64           `json:"memory_mib,omitempty"`
	MemoryMode          string          `json:"memory_mode,omitempty"`
	MemoryPool          string          `json:"memory_pool,omitempty"`
	HostReservation     string          `json:"host_reservation,omitempty"`
	RootFSPath          string          `json:"rootfs_path"`
	RootFSStorage       string          `json:"rootfs_storage"`
	RootFSSizeBytes     int64           `json:"rootfs_size_bytes,omitempty"`
	FirecrackerPID      int             `json:"firecracker_pid"`
	TapDevice           string          `json:"tap_device,omitempty"`
	NetworkCIDR         string          `json:"network_cidr,omitempty"`
	HostIP              string          `json:"host_ip,omitempty"`
	GuestIP             string          `json:"guest_ip,omitempty"`
	ZenGateway          string          `json:"zen_gateway,omitempty"`
	AmpConnectGateway   string          `json:"amp_connect_gateway,omitempty"`
	DeepSeekGateway     string          `json:"deepseek_gateway,omitempty"`
	TailscaleName       string          `json:"tailscale_name,omitempty"`
	TailscaleIP         string          `json:"tailscale_ip,omitempty"`
	LastError           string          `json:"last_error,omitempty"`
	DeletedAt           *time.Time      `json:"deleted_at,omitempty"`
	Logs                inspectLogsJSON `json:"logs"`
	DebugHint           string          `json:"debug_hint,omitempty"`
}

type inspectLogsJSON struct {
	SerialCommand      string `json:"serial_command"`
	FirecrackerCommand string `json:"firecracker_command"`
}

type inspectEventJSON struct {
	CreatedAt time.Time `json:"created_at"`
	Type      string    `json:"type"`
	Message   string    `json:"message"`
}

type inspectIntegrationJSON struct {
	Name string `json:"name"`
	Type string `json:"type"`
	URL  string `json:"url"`
}

type backupJSON struct {
	Volumes           []provision.VolumeInfo `json:"volumes,omitempty"`
	ID                string                 `json:"id"`
	Name              string                 `json:"name,omitempty"`
	CreatedAt         time.Time              `json:"created_at"`
	Path              string                 `json:"path,omitempty"`
	RootFSSizeBytes   int64                  `json:"rootfs_size_bytes,omitempty"`
	VCPUCount         int64                  `json:"vcpu_count,omitempty"`
	MemoryMiB         int64                  `json:"memory_mib,omitempty"`
	HasSerialLog      bool                   `json:"has_serial_log"`
	HasFirecrackerLog bool                   `json:"has_firecracker_log"`
}

type backupCreateResponseJSON struct {
	Action   string     `json:"action"`
	Instance string     `json:"instance"`
	Backup   backupJSON `json:"backup"`
}

type backupListResponseJSON struct {
	Instance string       `json:"instance"`
	Backups  []backupJSON `json:"backups"`
}

type backupDeleteResponseJSON struct {
	Action   string `json:"action"`
	Instance string `json:"instance"`
	BackupID string `json:"backup_id"`
}

type restoreResponseJSON struct {
	Action   string              `json:"action"`
	Instance instanceSummaryJSON `json:"instance"`
	Backup   backupJSON          `json:"backup"`
}

type statusResponseJSON = host.CapacitySummary
type statusInstancesJSON = host.CapacityInstances
type statusResourceJSON = host.CapacityResource

type logTarget string

type logsRequest struct {
	name   string
	target logTarget
	follow bool
}

type topRequest struct {
	interval time.Duration
}

type topSnapshot struct {
	capturedAt time.Time
	instances  []topInstanceSnapshot
}

type topInstanceSnapshot struct {
	Name               string
	State              string
	MemoryMode         string
	MemoryPoolName     string
	GuestMemoryBytes   int64
	VCPUCount          int64
	CPUUsageUsec       uint64
	MemoryCurrentBytes int64
	MemoryLimitBytes   int64
	DiskAllocatedBytes int64
	DiskLimitBytes     int64
	NetRXBytes         uint64
	NetTXBytes         uint64
	Uptime             time.Duration
	HasLiveMetrics     bool
	HasNetStats        bool
	HasUptime          bool
}

type topRenderedRow struct {
	Values  []string
	Styles  []topCellStyle
	SortCPU float64
	HasCPU  bool
	Name    string
}

type topCellStyle uint8

const (
	logTargetAll         logTarget = "all"
	logTargetSerial      logTarget = "serial"
	logTargetFirecracker logTarget = "firecracker"
	defaultLogTailLines            = 40
	maxLogChunkBytes               = 1024 * 1024
	mib                            = int64(1024 * 1024)
	defaultTopInterval             = time.Second
)

const (
	topCellStyleNone topCellStyle = iota
	topCellStyleOK
	topCellStyleWarning
	topCellStyleCritical
	topCellStyleMuted
	topCellStyleHeader
)

var (
	logFollowPollInterval      = 250 * time.Millisecond
	logFollowKeepAliveInterval = time.Minute
)

type terminalWriterState uint8

const (
	terminalWriterStateText terminalWriterState = iota
	terminalWriterStateEscape
	terminalWriterStateCSI
	terminalWriterStateOSC
	terminalWriterStateOSCEscape
	terminalWriterStateEscapeString
	terminalWriterStateEscapeStringEscape
)

type terminalSafeWriter struct {
	dst   io.Writer
	state terminalWriterState
}

func parseCommandRequest(args []string) (commandRequest, error) {
	req := commandRequest{args: args, format: outputFormatText}
	if len(args) == 0 || args[0] != "--json" {
		return req, nil
	}
	if len(args) == 1 {
		return commandRequest{}, errors.New("usage: ssh srv [--json] <command>")
	}
	req.args = args[1:]
	req.format = outputFormatJSON
	return req, nil
}

func commandFailure(code int, err error) (commandResult, error) {
	return commandResult{stderr: err.Error() + "\n", exitCode: code}, err
}

func jsonResult(payload any) (commandResult, error) {
	encoded, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return commandResult{stderr: fmt.Sprintf("marshal json output: %v\n", err), exitCode: 1}, err
	}
	return commandResult{stdout: string(encoded) + "\n", exitCode: 0}, nil
}

func unsupportedJSONResult(command string) (commandResult, error) {
	err := fmt.Errorf("%s does not support --json", command)
	return commandResult{stderr: err.Error() + "\n", exitCode: 2}, err
}

func maybeUnsupportedJSONCommand(command string, format outputFormat) (commandResult, error, bool) {
	if format != outputFormatJSON {
		return commandResult{}, nil, false
	}
	switch command {
	case "logs", "export", "import", "top", "migrate":
		result, err := unsupportedJSONResult(command)
		return result, err, true
	default:
		return commandResult{}, nil, false
	}
}

func instanceSummaryPayload(cfg config.Config, inst model.Instance, includeConnect bool) instanceSummaryJSON {
	payload := instanceSummaryJSON{
		Name:            inst.Name,
		Kind:            inst.KindName(),
		GuestNetwork:    inst.GuestNetwork,
		Image:           inst.ImageName(),
		State:           inst.State,
		VCPUCount:       effectiveInstanceVCPUCount(inst, cfg),
		MemoryMiB:       effectiveInstanceMemoryMiB(inst, cfg),
		MemoryMode:      inst.NormalizedMemoryMode(),
		MemoryPoolID:    inst.MemoryPoolID,
		RootFSSizeBytes: effectiveInstanceRootFSSizeBytes(inst),
		TailscaleName:   inst.TailscaleName,
		TailscaleIP:     inst.TailscaleIP,
	}
	if includeConnect && inst.GuestTailnet() {
		payload.Connect = fmt.Sprintf("ssh root@%s", inst.Name)
	}
	return payload
}

func backupPayload(info provision.BackupInfo) backupJSON {
	return backupJSON{
		Volumes:           info.Volumes,
		ID:                info.ID,
		Name:              info.Name,
		CreatedAt:         info.CreatedAt,
		Path:              info.Path,
		RootFSSizeBytes:   info.RootFSSizeBytes,
		VCPUCount:         info.VCPUCount,
		MemoryMiB:         info.MemoryMiB,
		HasSerialLog:      info.HasSerialLog,
		HasFirecrackerLog: info.HasFirecrackerLog,
	}
}

func (a *App) inspectPayload(inst model.Instance, poolName string, integrations []inspectIntegrationJSON, events []model.InstanceEvent) inspectResponseJSON {
	debugHint := inspectDebugHint(inst)
	hostReservation := "dedicated"
	if inst.UsesMemoryPool() {
		hostReservation = "shared via pool"
	}
	payload := inspectResponseJSON{
		Instance: inspectInstanceJSON{
			ID:                inst.ID,
			BackendID:         a.backendID,
			Name:              inst.Name,
			Kind:              inst.KindName(),
			GuestNetwork:      inst.GuestNetwork,
			Image:             inst.ImageName(),
			State:             inst.State,
			CreatedByUser:     inst.CreatedByUser,
			CreatedByNode:     inst.CreatedByNode,
			CreatedAt:         inst.CreatedAt,
			UpdatedAt:         inst.UpdatedAt,
			VCPUCount:         effectiveInstanceVCPUCount(inst, a.cfg),
			MemoryMiB:         effectiveInstanceMemoryMiB(inst, a.cfg),
			MemoryMode:        inst.NormalizedMemoryMode(),
			MemoryPool:        poolName,
			HostReservation:   hostReservation,
			RootFSPath:        inst.RootFSPath,
			RootFSStorage:     inst.RootFSBinding.Storage(),
			RootFSSizeBytes:   effectiveInstanceRootFSSizeBytes(inst),
			FirecrackerPID:    inst.FirecrackerPID,
			TapDevice:         inst.TapDevice,
			NetworkCIDR:       inst.NetworkCIDR,
			HostIP:            inst.HostAddr,
			GuestIP:           inst.GuestAddr,
			ZenGateway:        a.zenGatewayBaseURL(inst),
			AmpConnectGateway: a.ampConnectGatewayURL(inst),
			DeepSeekGateway:   a.deepseekGatewayBaseURL(inst),
			TailscaleName:     inst.TailscaleName,
			TailscaleIP:       inst.TailscaleIP,
			LastError:         inst.LastError,
			DeletedAt:         inst.DeletedAt,
			Logs: inspectLogsJSON{
				SerialCommand:      fmt.Sprintf("ssh %s logs %s serial", a.cfg.Hostname, inst.Name),
				FirecrackerCommand: fmt.Sprintf("ssh %s logs %s firecracker", a.cfg.Hostname, inst.Name),
			},
			DebugHint: debugHint,
		},
		Integrations: integrations,
		Events:       make([]inspectEventJSON, 0, len(events)),
	}
	for _, evt := range events {
		payload.Events = append(payload.Events, inspectEventJSON{
			CreatedAt: evt.CreatedAt,
			Type:      evt.Type,
			Message:   evt.Message,
		})
	}
	return payload
}

func New(cfg config.Config, logger *slog.Logger) (*App, error) {
	maintenance, err := config.HAMaintenance()
	if err != nil {
		return nil, err
	}
	if maintenance && cfg.HA == nil {
		return nil, errors.New("HA maintenance requires an HA configuration")
	}
	a := &App{cfg: cfg, log: logger, haMaintenance: maintenance}
	if cfg.HA != nil {
		if err := cfg.Validate(); err != nil {
			return nil, err
		}
		if cfg.IsWitness() {
			if err := os.MkdirAll(cfg.TSNetDir(), 0o700); err != nil {
				return nil, fmt.Errorf("create witness state: %w", err)
			}
			return a, nil
		}
	}
	// Validate before touching state. Legacy file layouts on btrfs migrate at
	// start; unsupported filesystems require an explicit offline operator move.
	if err := storage.ValidatePath(cfg.DataDirAbs()); err != nil {
		return nil, err
	}
	if _, err := storage.InspectSubvolume(context.Background(), cfg.DataDirAbs()); err != nil {
		return nil, fmt.Errorf("btrfs-only storage requires a prepared data subvolume; see the storage migration runbook: %w", err)
	}
	if !maintenance {
		if err := a.prepareGuestServices(); err != nil {
			return nil, err
		}
	}
	a.store, err = store.Open(cfg.DatabasePath())
	if err != nil {
		return nil, err
	}
	a.provisioner, err = provision.New(cfg, logger, a.store)
	if err != nil {
		_ = a.store.Close()
		return nil, err
	}
	return a, nil
}

func (a *App) prepareGuestServices() error {
	cfg := a.cfg
	for _, dir := range []string{cfg.DataDirAbs(), cfg.StateDir(), cfg.ImagesDir(), cfg.InstancesDir(), cfg.BackupsDir(), cfg.TSNetDir()} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("create %s: %w", dir, err)
		}
	}
	if err := os.Chmod(cfg.InstancesDir(), 0o770); err != nil {
		return fmt.Errorf("set instances dir permissions: %w", err)
	}
	if err := os.Chmod(cfg.BackupsDir(), 0o770); err != nil {
		return fmt.Errorf("set backups dir permissions: %w", err)
	}

	var err error
	a.zenGateway, err = newZenGatewayManager(cfg, a.log)
	if err != nil {
		return err
	}
	a.deepseekGateway, err = newDeepseekGatewayManager(cfg, a.log)
	if err != nil {
		return err
	}
	a.integrationGateway, err = newIntegrationGatewayManager(cfg, a.log)
	if err != nil {
		return err
	}
	a.ampConnectGateway = newAmpConnectGatewayManager(cfg, a.log)
	return nil
}

func (a *App) lockInstance(name string) func() {
	return a.acquireInstance(name, true)
}

func (a *App) acquireInstance(name string, wait bool) func() {
	return a.acquireWithStop(name, wait, "")
}

func (a *App) acquireWithStop(name string, wait bool, stopID string) func() {
	a.lockMu.Lock()
	if a.locks == nil {
		a.locks = make(map[string]*instanceLockEntry)
	}
	entry := a.locks[name]
	if entry != nil && !wait {
		a.lockMu.Unlock()
		return nil
	}
	if entry == nil {
		entry = &instanceLockEntry{refs: 1}
		// Own the new lock before a blocking caller can race a nonblocking one.
		entry.mu.Lock()
		a.locks[name] = entry
		a.lockMu.Unlock()
	} else {
		entry.refs++
		if stopID != "" {
			if entry.stops == nil {
				entry.stops = make(map[string]int)
			}
			entry.stops[stopID]++
			if entry.workInstanceID == stopID && entry.abortWork != nil {
				entry.abortWork()
			}
		}
		a.lockMu.Unlock()
		entry.mu.Lock()
		if stopID != "" {
			a.lockMu.Lock()
			entry.stops[stopID]--
			a.lockMu.Unlock()
		}
	}
	return func() {
		entry.mu.Unlock()
		a.lockMu.Lock()
		defer a.lockMu.Unlock()
		entry.refs--
		if entry.refs == 0 {
			delete(a.locks, name)
		}
	}
}

func (a *App) Run(ctx context.Context) error {
	witness := a.cfg.IsWitness()
	guests := !witness && !a.haMaintenance
	if !witness {
		defer func() {
			if err := a.store.Close(); err != nil {
				a.log.Error("close store", "err", err)
			}
		}()
		if err := a.store.InterruptHA(ctx); err != nil {
			return fmt.Errorf("fence interrupted HA operations: %w", err)
		}
	}
	if guests {
		if err := a.store.InterruptLifecycleRequests(ctx); err != nil {
			return fmt.Errorf("fence interrupted lifecycle requests: %w", err)
		}
		probe, cancel := context.WithTimeout(ctx, 5*time.Second)
		budget, err := vmrunner.NewClient(a.cfg.VMRunnerSocketPath).TransferBudget(probe, &a.cfg.Transfers)
		cancel()
		if err != nil {
			return fmt.Errorf("load transfer policy: %w", err)
		}
		a.transfers = budget
	}
	hostSigner, err := ensureHostSigner(a.cfg.HostKeyPath())
	if err != nil {
		return fmt.Errorf("ensure host signer: %w", err)
	}
	a.backendID = ssh.FingerprintSHA256(hostSigner.PublicKey())
	var localNode config.HANode
	if h := a.cfg.HA; h != nil {
		for _, node := range [...]config.HANode{h.Data[0], h.Data[1], h.Witness} {
			if node.Name == a.cfg.Hostname {
				localNode = node
			}
		}
		key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(localNode.HostKey))
		if err != nil || !bytes.Equal(key.Marshal(), hostSigner.PublicKey().Marshal()) {
			return errors.New("local SSH host key does not match HA configuration")
		}
	}
	a.log.Info("ssh host key", "public_key", strings.TrimSpace(string(ssh.MarshalAuthorizedKey(hostSigner.PublicKey()))))

	a.tailscale = &tsnet.Server{
		Dir:           a.cfg.TSNetDir(),
		Hostname:      a.cfg.Hostname,
		Port:          uint16(a.cfg.TailscalePort),
		AuthKey:       a.cfg.TailscaleAuthKey,
		ClientID:      a.cfg.TailscaleClientID,
		ClientSecret:  a.cfg.TailscaleClientSecret,
		ControlURL:    a.cfg.TailscaleControlURL,
		AdvertiseTags: a.cfg.TailscaleAdvertiseTags,
		UserLogf: func(format string, args ...any) {
			a.log.Info("tailscale", "msg", fmt.Sprintf(format, args...))
		},
	}

	defer a.tailscale.Close()
	status, err := a.tailscale.Up(ctx)
	if err != nil {
		return fmt.Errorf("bring tsnet node up: %w", err)
	}
	if a.cfg.HA != nil && (status.Self == nil || string(status.Self.ID) != localNode.NodeID) {
		return errors.New("local Tailscale stable ID does not match HA configuration")
	}
	a.log.Info("tailscale ready", "backend_state", status.BackendState)

	a.localAPI, err = a.tailscale.LocalClient()
	if err != nil {
		return fmt.Errorf("open tailscale local api client: %w", err)
	}
	a.migrationDial = a.tailscale.Dial
	if status.Self != nil {
		a.log.Info("migration source identity", "node_id", status.Self.ID)
	}
	if guests {
		a.provisioner.SetCleanup(a.backendID, a.closeInstanceGateways)
		a.provisioner.SetLocalClient(a.localAPI)
		if err := a.enableWazuhMonitoring(ctx); err != nil {
			return fmt.Errorf("wazuh monitoring: %w", err)
		}
	}
	if guests && a.cfg.MigrationHostsFile != "" {
		stop, err := a.startMigrations(ctx, string(ssh.MarshalAuthorizedKey(hostSigner.PublicKey())))
		if err != nil {
			return fmt.Errorf("configure migrations: %w", err)
		}
		defer stop()
	}
	listener, err := a.tailscale.Listen("tcp", a.cfg.ListenAddr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", a.cfg.ListenAddr, err)
	}

	a.sshServer = &gssh.Server{
		Handler:     a.handleSession,
		HostSigners: []gssh.Signer{hostSigner},
		IdleTimeout: 5 * time.Minute,
		PtyCallback: func(ctx gssh.Context, pty gssh.Pty) bool { return true },
		SessionRequestCallback: func(sess gssh.Session, requestType string) bool {
			return requestType != "shell" && requestType != "subsystem"
		},
	}

	g, groupCtx := errgroup.WithContext(ctx)
	g.Go(func() error {
		err := a.sshServer.Serve(listener)
		// Shutdown on cancellation makes Serve return ErrServerClosed.
		if err != nil && !errors.Is(err, net.ErrClosed) && !errors.Is(err, gssh.ErrServerClosed) {
			return fmt.Errorf("serve ssh: %w", err)
		}
		return nil
	})
	g.Go(func() error {
		<-groupCtx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = a.sshServer.Shutdown(shutdownCtx)
		_ = listener.Close() // Cancellation may precede Serve registering its listener.
		return nil
	})
	if !witness && a.cfg.HA != nil {
		g.Go(func() error {
			work, cancel := context.WithTimeout(groupCtx, time.Minute)
			defer cancel()
			if err := vmrunner.NewClient(a.cfg.VMRunnerSocketPath).RecoverHABackups(work); err != nil {
				a.log.Warn("HA backup recovery incomplete; check runner receipts and guest thaw")
			}
			return nil
		})
	}
	if !guests {
		return g.Wait()
	}
	// Sample immediately and independently so slow LVM reports never delay HA.
	sampleEvery := func(interval time.Duration, sample func(context.Context)) {
		g.Go(func() error {
			tick := time.NewTicker(interval)
			defer tick.Stop()
			for {
				sample(groupCtx)
				select {
				case <-groupCtx.Done():
					return nil
				case <-tick.C:
				}
			}
		})
	}
	runner := vmrunner.NewClient(a.cfg.VMRunnerSocketPath)
	sampleEvery(poolInterval, func(ctx context.Context) {
		probe, cancel := context.WithTimeout(ctx, 12*time.Second)
		defer cancel()
		r, err := runner.PoolReport(probe)
		a.poolMonitor.update(r, err, time.Now())
	})
	// A remote store must never delay the control plane or emergency takeover.
	// CreateOffsite also reconciles its own series before admitting a writer.
	g.Go(func() error {
		work, cancel := context.WithTimeout(groupCtx, time.Minute)
		defer cancel()
		if err := a.provisioner.RecoverHAPublications(work, offsite.StoresPath); err != nil {
			a.log.Warn("HA publication recovery incomplete; check local publication receipts and store locks")
		}
		return nil
	})
	if a.cfg.MetricsAddr != "" {
		g.Go(func() error { return a.runMetrics(groupCtx) })
		if a.cfg.HA != nil {
			sampleEvery(15*time.Second, a.sampleHAInventory)
		}
	}
	if a.cfg.HA != nil {
		g.Go(func() error { return a.watchHARounds(groupCtx) })
		g.Go(func() error {
			a.watchHABackups(groupCtx, offsite.StoresPath)
			return nil
		})
	}
	g.Go(func() error {
		a.restoreInstances(groupCtx)
		if err := a.provisioner.ResumeMonitoring(groupCtx); err != nil {
			a.log.Error("resume wazuh monitoring", "err", err)
		}
		// Restore first brings running external-only guests' rules in line
		// with the current configuration; checking earlier would stop them.
		g.Go(func() error {
			a.runExternalPolicyWatch(groupCtx)
			return nil
		})
		if a.cfg.ColdStorageRetention > 0 {
			g.Go(func() error {
				a.runColdRetention(groupCtx)
				return nil
			})
		}
		g.Go(func() error {
			a.runBackupSchedule(groupCtx, offsite.StoresPath)
			return nil
		})
		a.runReconciliation(groupCtx)
		return nil
	})
	g.Go(func() error {
		<-groupCtx.Done()
		a.backupJobs.shutdown()
		return nil
	})
	g.Go(func() error {
		<-groupCtx.Done()
		if a.integrationGateway != nil {
			a.integrationGateway.Close()
		}
		if a.ampConnectGateway != nil {
			a.ampConnectGateway.Close()
		}
		if a.zenGateway != nil {
			a.zenGateway.Close()
		}
		if a.deepseekGateway != nil {
			a.deepseekGateway.Close()
		}
		return nil
	})

	return g.Wait()
}

func (a *App) restoreInstances(ctx context.Context) {
	a.mu.Lock()
	instances, err := a.store.ListInstances(ctx, false)
	if err == nil {
		for _, inst := range instances {
			if ctx.Err() != nil {
				break
			}
			unlock := a.lockInstance(inst.Name)
			restoreErr := a.provisioner.RestoreInstance(ctx, inst.Name)
			unlock()
			if restoreErr != nil {
				a.log.Error("restore instance on startup", "name", inst.Name, "err", restoreErr)
			}
		}
	}
	a.mu.Unlock()
	a.syncManagedGatewaysBestEffort()
	if err != nil && ctx.Err() == nil {
		a.log.Error("restore instances on startup", "err", err)
	}
}

// externalPolicyInterval is how often running external-only guests' rules are
// checked. It is not a bound on exposure after an external flush: helper
// latency, sequential checks of several guests and waiting for the instance
// lock add to it. On a failed check the helper takes the TAP down at once;
// the guest is then stopped.
const externalPolicyInterval = 5 * time.Second

func (a *App) runExternalPolicyWatch(ctx context.Context) {
	ticker := time.NewTicker(externalPolicyInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			a.checkExternalPolicies(ctx)
		}
	}
}

func externalPolicyActive(inst model.Instance) bool {
	switch inst.State {
	case model.StateProvisioning, model.StateAwaitingGuest, model.StateReady:
		return inst.ExternalOnly() && inst.FirecrackerPID > 0
	}
	return false
}

// checkExternalPolicies verifies without instance locks: the helper serializes
// verification with network setup and cleanup, and takes the TAP down itself
// on failure. Any failure, including an unreachable helper, then stops that
// exact guest incarnation like other background work. A quarantined TAP keeps
// failing verification, so a deferred stop is retried on the next check.
func (a *App) checkExternalPolicies(ctx context.Context) {
	instances, err := a.store.ListInstances(ctx, false)
	if err != nil {
		a.log.Error("list instances for external-only policy check", "err", err)
		return
	}
	for _, inst := range instances {
		if !externalPolicyActive(inst) {
			continue
		}
		attempt, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := a.provisioner.VerifyExternalNetwork(attempt, inst)
		cancel()
		if err == nil || ctx.Err() != nil {
			continue
		}
		a.log.Error("external-only policy check failed; stopping guest", "name", inst.Name, "err", err)
		a.stopAfterPolicyLoss(ctx, inst)
	}
}

// stopAfterPolicyLoss stops the checked incarnation only. A busy instance
// is retried on the next check while the TAP stays down.
func (a *App) stopAfterPolicyLoss(ctx context.Context, checked model.Instance) {
	unlock := a.acquireInstance(checked.Name, false)
	if unlock == nil {
		a.log.Warn("external-only guest quarantined; stop deferred behind a running command", "name", checked.Name)
		return
	}
	defer func() {
		unlock()
		a.syncManagedGatewaysBestEffort()
	}()
	current, err := a.store.GetInstance(ctx, checked.Name)
	if err != nil || current.ID != checked.ID || current.StartRequestID != checked.StartRequestID ||
		current.FirecrackerPID != checked.FirecrackerPID || !externalPolicyActive(current) {
		return // Another incarnation or start attempt; the next check covers it.
	}
	if _, err := a.provisioner.Stop(ctx, checked.Name); err != nil {
		a.log.Error("stop external-only guest after policy loss", "name", checked.Name, "err", err)
	}
}

// Background work skips busy instances. Each guest gets a bounded attempt,
// then yields to commands.
func (a *App) runReconciliation(ctx context.Context) {
	defer a.recoveryTransfers.Wait()
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			a.reconcileInstances(ctx)
		}
	}
}

func (a *App) reconcileInstances(ctx context.Context) {
	instances, err := a.store.ListInstances(ctx, false)
	if err != nil {
		return
	}
	for _, candidate := range instances {
		if ctx.Err() != nil {
			return
		}
		unlock := a.acquireInstance(candidate.Name, false)
		if unlock == nil {
			continue
		}
		attempt, cancel := context.WithTimeout(ctx, 10*time.Second)
		_, offload, err := a.provisioner.ReconcileInstanceForSweep(attempt, candidate.Name)
		cancel()
		if offload {
			// Keep the instance lock through the transfer without delaying other guests.
			a.recoveryTransfers.Go(func() {
				defer unlock()
				a.provisioner.OffloadAfterStop(ctx, candidate.Name)
			})
			continue
		}
		unlock()
		if err != nil && ctx.Err() == nil {
			a.log.Warn("background instance reconciliation", "name", candidate.Name, "err", err)
		}
	}
	a.syncManagedGatewaysBestEffort()
}

func (a *App) handleSession(sess gssh.Session) {
	started := time.Now().UTC()
	rawArgs := sess.Command()
	command := ""
	if len(rawArgs) > 0 {
		command = rawArgs[0]
	}
	if command == "ha-apply-v1" {
		a.handleHAApply(sess, rawArgs)
		return
	}
	if a.cfg.IsWitness() || command == "ha-inventory-v1" {
		a.handleHAInventory(sess, rawArgs)
		return
	}
	if !a.haMaintenance && len(rawArgs) == 5 && command == "ha" && rawArgs[1] == "takeover" {
		switch rawArgs[3] {
		case "--challenge", "--confirm", "--takeover-challenge", "--takeover-confirm":
			a.handleHAFence(sess, rawArgs)
			return
		}
	}
	// Data only: the already-authorized receiving command owns the
	// operation and supplies all metadata, never this connection.
	if !a.haMaintenance && command == "migration-stream" && len(rawArgs) == 1 {
		a.acceptMigrationStream(sess)
		return
	}
	argsJSON, _ := json.Marshal(rawArgs)
	audit := model.CommandAudit{
		CreatedAt:  started,
		RemoteAddr: sess.RemoteAddr().String(),
		SSHUser:    sess.User(),
		Command:    command,
		ArgsJSON:   string(argsJSON),
	}

	finalize := func(actor model.Actor, allowed bool, reason string, err error) {
		audit.ActorUser = actor.UserLogin
		audit.ActorDisplayName = actor.DisplayName
		audit.ActorNode = actor.NodeName
		audit.Allowed = allowed
		audit.Reason = reason
		audit.DurationMS = time.Since(started).Milliseconds()
		if err != nil {
			audit.ErrorText = err.Error()
		}
		if derr := a.store.RecordCommand(context.Background(), audit); derr != nil {
			a.log.Error("record command audit", "err", derr)
		}
	}

	if len(rawArgs) == 0 {
		err := errors.New("shell sessions are disabled; use an exec request such as: ssh srv list")
		_, _ = io.WriteString(sess.Stderr(), err.Error()+"\n")
		finalize(model.Actor{SSHUser: sess.User(), RemoteAddr: sess.RemoteAddr().String()}, false, "shell denied", err)
		_ = sess.Exit(2)
		return
	}

	actor, forwardedArgs, via, err := a.resolveCommandActor(sess.Context(), sess, rawArgs)
	if err != nil {
		_, _ = io.WriteString(sess.Stderr(), fmt.Sprintf("resolve tailscale identity: %v\n", err))
		finalize(model.Actor{SSHUser: sess.User(), RemoteAddr: sess.RemoteAddr().String()}, false, "whois failed", err)
		_ = sess.Exit(1)
		return
	}

	req, err := parseCommandRequest(forwardedArgs)
	if err != nil {
		_, _ = io.WriteString(sess.Stderr(), err.Error()+"\n")
		finalize(actor, false, "invalid request", err)
		_ = sess.Exit(2)
		return
	}
	command = req.args[0]
	req.via = via
	audit.Command = command

	allowed, reason := a.authorize(actor, command)
	if a.haMaintenance && !a.maintenanceRead(actor, req.args) {
		allowed, reason = false, "HA maintenance permits only administrator HA status and operation queries"
	}
	if command == "ha" && haAdminOnly(req.args) && !a.isAdmin(actor) {
		allowed, reason = false, "HA planning and host inventory require admin access"
	}
	if command == "backup" && isOffsiteBackup(req.args) && !a.isAdmin(actor) {
		allowed, reason = false, "offsite backup requires admin access"
	}
	if command == "migration-disk" && via == "" {
		allowed, reason = false, "native migration requires an authenticated trusted frontend"
	}
	if via != "" {
		reason += "; forwarded by " + via
	}
	if err := a.store.RecordAuthz(context.Background(), model.AuthzDecision{
		CreatedAt:  started,
		ActorUser:  actor.UserLogin,
		ActorNode:  actor.NodeName,
		RemoteAddr: actor.RemoteAddr,
		Action:     command,
		Allowed:    allowed,
		Reason:     reason,
	}); err != nil {
		a.log.Error("record authz decision", "err", err)
	}
	if !allowed {
		err := fmt.Errorf("not authorized: %s", reason)
		_, _ = io.WriteString(sess.Stderr(), err.Error()+"\n")
		finalize(actor, false, reason, err)
		_ = sess.Exit(1)
		return
	}
	if result, err, rejected := maybeUnsupportedJSONCommand(req.args[0], req.format); rejected {
		if result.stderr != "" {
			_, _ = io.WriteString(sess.Stderr(), result.stderr)
		}
		finalize(actor, true, reason, err)
		_ = sess.Exit(result.exitCode)
		return
	}
	stopKeepAlive := startCommandKeepAlive(sess, req.args, 30*time.Second)
	defer stopKeepAlive()
	if command == "migrate" {
		err := rejectPTY(sess, command)
		router := a.migrations
		if router == nil && len(req.args) == 3 && req.args[1] == "status" {
			// Frontend-only sources still need to expose the local recovery ID.
			router = &front.Router{LocalHost: a.cfg.Hostname, Hosts: []front.Host{{Name: a.cfg.Hostname}}, Transport: migrationTransport{a}}
		}
		if err == nil && router == nil {
			err = errors.New("configure SRV_MIGRATION_HOSTS_FILE on the source host")
		}
		if err == nil {
			err = router.Run(sess.Context(), actor, req.args, nil, sess, sess.Stderr())
		}
		code := 0
		if err != nil {
			code = 1
			fmt.Fprintln(sess.Stderr(), err)
		}
		finalize(actor, true, reason, err)
		_ = sess.Exit(code)
		return
	}
	if command == "migration-disk" {
		code, err := a.handleMigrationDisk(sess, actor, req.args, via)
		if err != nil {
			_, _ = io.WriteString(sess.Stderr(), err.Error()+"\n")
		}
		finalize(actor, true, reason, err)
		_ = sess.Exit(code)
		return
	}
	if len(req.args) >= 2 && req.args[0] == "orb" && req.args[1] == "bootstrap" {
		if req.format == outputFormatJSON {
			result, err := unsupportedJSONResult("orb bootstrap")
			_, _ = io.WriteString(sess.Stderr(), result.stderr)
			finalize(actor, true, reason, err)
			_ = sess.Exit(result.exitCode)
			return
		}
		code, err := a.handleOrbBootstrapSession(sess, actor, req.args)
		finalize(actor, true, reason, err)
		_ = sess.Exit(code)
		return
	}
	if req.args[0] == "logs" {
		logsReq, err := parseLogsArgs(req.args)
		if err != nil {
			_, _ = io.WriteString(sess.Stderr(), err.Error()+"\n")
			finalize(actor, true, reason, err)
			_ = sess.Exit(2)
			return
		}
		exitCode, err := a.handleLogsSession(sess, actor, logsReq)
		finalize(actor, true, reason, err)
		if exitCode == 0 && err != nil {
			exitCode = 1
		}
		_ = sess.Exit(exitCode)
		return
	}
	if req.args[0] == "top" {
		exitCode, err := a.handleTopSession(sess, actor, req.args)
		finalize(actor, true, reason, err)
		if exitCode == 0 && err != nil {
			exitCode = 1
		}
		_ = sess.Exit(exitCode)
		return
	}
	if req.args[0] == "export" {
		exitCode, err := a.handleExportSession(sess, actor, req.args)
		finalize(actor, true, reason, err)
		if exitCode == 0 && err != nil {
			exitCode = 1
		}
		_ = sess.Exit(exitCode)
		return
	}
	if req.args[0] == "import" {
		exitCode, err := a.handleImportSession(sess, actor, req.args)
		finalize(actor, true, reason, err)
		if exitCode == 0 && err != nil {
			exitCode = 1
		}
		_ = sess.Exit(exitCode)
		return
	}

	result, err := a.dispatch(sess.Context(), actor, req)
	if result.stdout != "" {
		_, _ = io.WriteString(sess, result.stdout)
	}
	if result.stderr != "" {
		_, _ = io.WriteString(sess.Stderr(), result.stderr)
	}
	finalize(actor, true, reason, err)
	if result.exitCode == 0 && err != nil {
		result.exitCode = 1
	}
	_ = sess.Exit(result.exitCode)
}

// startCommandKeepAlive protects quiet long-running work, not idle shells or
// unauthenticated sessions. Logs and top have their own keepalives.
func startCommandKeepAlive(sess gssh.Session, args []string, interval time.Duration) context.CancelFunc {
	if len(args) == 0 {
		return func() {}
	}
	switch args[0] {
	case "start", "stop", "restart", "disk", "volume", "delete", "resize", "upgrade", "fsck", "backup", "restore", "export", "migration", "migrate", "project-template":
	case "ha":
		if len(args) < 2 {
			return func() {}
		}
		switch args[1] {
		case "sync", "commit", "abort", "enable", "disable", "purge", "switch", "recover", "takeover", "rejoin":
		default:
			return func() {}
		}
	case "orb":
		if len(args) < 2 || args[1] != "bootstrap" {
			return func() {}
		}
	default:
		return func() {}
	}
	ctx, cancel := context.WithCancel(sess.Context())
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if ctx.Err() != nil {
					return
				}
				// Channel requests never alter stdout/stderr. Do not wait for a
				// reply: a client ignoring requests must not pin this goroutine.
				if _, err := sess.SendRequest("keepalive@openssh.com", false, nil); err != nil {
					return
				}
			}
		}
	}()
	return cancel
}

func (a *App) transferContext(ctx context.Context) context.Context {
	return a.transfers.Context(ctx, "")
}

func (a *App) maintenanceRead(actor model.Actor, args []string) bool {
	return a.isAdmin(actor) && len(args) >= 2 && args[0] == "ha" &&
		(args[1] == "status" && len(args) <= 3 || args[1] == "operation" && len(args) == 3)
}

func (a *App) dispatch(ctx context.Context, actor model.Actor, req commandRequest) (commandResult, error) {
	if a.haMaintenance && !a.maintenanceRead(actor, req.args) {
		return commandFailure(1, errors.New("command disabled during HA maintenance"))
	}
	ctx = a.transferContext(ctx)
	switch req.args[0] {
	case "cleanup-receipt":
		return a.cmdCleanupReceipt(ctx, actor, req.args)
	case "operation-result", "operation-cancel":
		return a.cmdOperationResult(ctx, actor, req.args)
	case "project-template":
		return a.cmdProjectTemplate(ctx, actor, req.args)
	case "placement", "import-placement":
		return a.cmdPlacement(ctx, actor, req.args)
	case "migration":
		return a.cmdMigration(ctx, actor, req.args, req.via)
	case "new", "create":
		return a.cmdNew(ctx, actor, req.args, req.format)
	case "orb":
		if len(req.args) >= 2 {
			switch req.args[1] {
			case "new":
				return a.cmdNew(ctx, actor, req.args, req.format)
			case "list":
				if len(req.args) == 2 {
					return a.cmdList(ctx, actor, req.format, model.KindOrb)
				}
			}
		}
		err := errors.New("usage: orb new NAME [options] | orb list | orb bootstrap NAME")
		return commandResult{stderr: err.Error() + "\n", exitCode: 2}, err
	case "integration":
		return a.cmdIntegration(ctx, actor, req.args, req.format)
	case "resize":
		return a.cmdResize(ctx, actor, req.args, req.format)
	case "upgrade":
		return a.cmdUpgrade(ctx, actor, req.args, req.format)
	case "policy":
		return a.cmdPolicy(ctx, actor, req.args, req.format)
	case "volume":
		return a.cmdVolume(ctx, actor, req.args, req.format)
	case "fsck":
		return a.cmdFSCK(ctx, actor, req.args, req.format)
	case "wazuh":
		return a.cmdWazuh(ctx, actor, req.args, req.format)
	case "backup":
		return a.cmdBackup(ctx, actor, req.args, req.format)
	case "disk":
		return a.cmdDisk(ctx, actor, req.args, req.format)
	case "list":
		if len(req.args) == 2 && req.args[1] == "--all" {
			return a.cmdList(ctx, actor, req.format, "all")
		}
		if len(req.args) != 1 {
			err := errors.New("usage: list [--all]")
			return commandResult{stderr: err.Error() + "\n", exitCode: 2}, err
		}
		return a.cmdList(ctx, actor, req.format)
	case "inspect":
		return a.cmdInspect(ctx, actor, req.args, req.format)
	case "status":
		return a.cmdStatus(ctx, actor, req.args, req.format)
	case "ha":
		return a.cmdHA(ctx, actor, req)
	case "pool":
		return a.cmdPool(ctx, actor, req.args, req.format)
	case "restore":
		return a.cmdRestore(ctx, actor, req.args, req.format)
	case "start":
		return a.cmdStart(ctx, actor, req.args, req.format, req.via)
	case "stop":
		return a.cmdStop(ctx, actor, req.args, req.format)
	case "restart":
		return a.cmdRestart(ctx, actor, req.args, req.format)
	case "delete":
		return a.cmdDelete(ctx, actor, req.args, req.format)
	case "help":
		return a.cmdHelp(actor, req.args[1:], req.format)
	default:
		return commandResult{stderr: fmt.Sprintf("unknown command %q\n", req.args[0]), exitCode: 2}, fmt.Errorf("unknown command %q", req.args[0])
	}
}

func (a *App) cmdNew(ctx context.Context, actor model.Actor, args []string, outFormat outputFormat) (commandResult, error) {
	kind := model.KindVM
	if len(args) >= 2 && args[0] == "orb" && args[1] == "new" {
		kind = model.KindOrb
		args = args[1:]
	}
	name, opts, integrations, err := parseNewArgs(args)
	opts.Kind = kind
	if err != nil {
		return commandResult{stderr: err.Error() + "\n", exitCode: 2}, err
	}
	if opts.Storage != "" {
		if kind != model.KindVM {
			return commandFailure(2, errors.New("--storage is only supported for VMs"))
		}
		if !a.isAdmin(actor) {
			return commandFailure(1, errBlockAdmin)
		}
	}
	if len(integrations) > 0 && !a.isAdmin(actor) {
		err := fmt.Errorf("new with --integration requires admin access")
		return commandResult{stderr: err.Error() + "\n", exitCode: 1}, err
	}
	if len(integrations) > 0 && opts.GuestNetwork == model.GuestNetworkExternalOnly {
		err := errors.New("external-only instances cannot use host integrations")
		return commandResult{stderr: err.Error() + "\n", exitCode: 2}, err
	}
	requestedIntegrations, err := a.lookupIntegrationsByName(ctx, integrations)
	if err != nil {
		return commandResult{stderr: err.Error() + "\n", exitCode: 1}, err
	}

	a.mu.Lock()
	defer func() {
		a.mu.Unlock()
		a.syncManagedGatewaysBestEffort()
	}()

	unlock := a.lockInstance(name)
	defer unlock()
	if err := a.authorizeReplacement(ctx, actor, name, ""); err != nil {
		return commandResult{stderr: fmt.Sprintf("create %s: %v\n", name, err), exitCode: 1}, err
	}
	inst, err := a.provisioner.Create(ctx, name, actor, opts)
	if err != nil {
		stderr := fmt.Sprintf("create %s: %v\n", name, err)
		if inst.Name != "" {
			stderr += instanceDebugHints(a.cfg.Hostname, inst)
		}
		exitCode := 1
		if errors.Is(err, provision.ErrCreateRejected) {
			exitCode = model.ExitCreateRejected
		}
		return commandResult{stderr: stderr, exitCode: exitCode}, err
	}
	for _, integration := range requestedIntegrations {
		if err := a.store.BindIntegrationToInstance(ctx, model.InstanceIntegrationBinding{
			InstanceID:    inst.ID,
			IntegrationID: integration.ID,
			CreatedAt:     time.Now().UTC(),
			CreatedByUser: actor.UserLogin,
			CreatedByNode: actor.NodeName,
		}); err != nil {
			rollbackCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if _, cleanupErr := a.provisioner.Delete(rollbackCtx, inst.Name); cleanupErr != nil {
				combinedErr := errors.Join(err, fmt.Errorf("cleanup failed: %w", cleanupErr))
				return commandResult{stderr: fmt.Sprintf("enable integrations for %s: %v\ncleanup failed for %s: %v\n", name, err, name, cleanupErr), exitCode: 1}, combinedErr
			}
			if cleanupErr := a.store.DeleteInstance(rollbackCtx, inst.Name); cleanupErr != nil {
				combinedErr := errors.Join(err, fmt.Errorf("delete failed instance record: %w", cleanupErr))
				return commandResult{stderr: fmt.Sprintf("enable integrations for %s: %v\ncleanup failed for %s: %v\n", name, err, name, cleanupErr), exitCode: 1}, combinedErr
			}
			return commandResult{stderr: fmt.Sprintf("enable integrations for %s: %v\n", name, err), exitCode: 1}, err
		}
	}

	if outFormat == outputFormatJSON {
		return jsonResult(commandActionJSON{Action: "created", Instance: instanceSummaryPayload(a.cfg, inst, true)})
	}
	return lifecycleReadyResult("created", inst), nil
}

func (a *App) cmdResize(ctx context.Context, actor model.Actor, args []string, outFormat outputFormat) (commandResult, error) {
	name, opts, err := parseResizeArgs(args)
	if err != nil {
		return commandResult{stderr: err.Error() + "\n", exitCode: 2}, err
	}

	unlock := a.lockInstance(name)
	defer unlock()

	if current, err := a.lookupVisibleInstance(ctx, actor, name); err != nil {
		return missingInstanceResult("resize", name, err)
	} else if opts.RootFSSizeBytes > 0 && current.RootFSBinding.Managed() && !a.isAdmin(actor) {
		return commandFailure(1, errBlockAdmin)
	}

	inst, err := a.provisioner.Resize(ctx, name, opts)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			err = fmt.Errorf("instance %q does not exist", name)
		}
		stderr := fmt.Sprintf("resize %s: %v\n", name, err)
		if inst.Name != "" {
			stderr += instanceDebugHints(a.cfg.Hostname, inst)
		}
		return commandResult{stderr: stderr, exitCode: 1}, err
	}

	stdout := fmt.Sprintf(
		"resized: %s\nstate: %s\nvcpus: %d\nmemory: %d MiB\nrootfs-size: %s\n",
		inst.Name,
		inst.State,
		effectiveInstanceVCPUCount(inst, a.cfg),
		effectiveInstanceMemoryMiB(inst, a.cfg),
		format.BinarySize(effectiveInstanceRootFSSizeBytes(inst)),
	)
	if outFormat == outputFormatJSON {
		return jsonResult(commandActionJSON{Action: "resized", Instance: instanceSummaryPayload(a.cfg, inst, false)})
	}
	return commandResult{stdout: stdout, exitCode: 0}, nil
}

func (a *App) cmdFSCK(ctx context.Context, actor model.Actor, args []string, outFormat outputFormat) (commandResult, error) {
	if len(args) != 2 {
		err := errors.New("usage: fsck <name>")
		return commandResult{stderr: err.Error() + "\n", exitCode: 2}, err
	}
	name := args[1]

	unlock := a.lockInstance(name)
	defer unlock()

	if current, err := a.lookupVisibleInstance(ctx, actor, name); err != nil {
		return missingInstanceResult("fsck", name, err)
	} else if current.RootFSBinding.Managed() && !a.isAdmin(actor) {
		return commandFailure(1, errBlockAdmin)
	}

	inst, err := a.provisioner.CheckRootFS(ctx, name)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			err = fmt.Errorf("instance %q does not exist", name)
		}
		return commandResult{stderr: fmt.Sprintf("fsck %s: %v\n", name, err), exitCode: 1}, err
	}
	if outFormat == outputFormatJSON {
		return jsonResult(commandActionJSON{Action: "checked", Instance: instanceSummaryPayload(a.cfg, inst, false)})
	}
	return commandResult{stdout: fmt.Sprintf("checked: %s\nstate: %s\n", inst.Name, inst.State), exitCode: 0}, nil
}

// cmdWazuh sets the admin-only Wazuh enrollment opt-in. Every VM starts
// opted out, whether or not its image ships the agent.
func (a *App) cmdWazuh(ctx context.Context, actor model.Actor, args []string, outFormat outputFormat) (commandResult, error) {
	if len(args) != 3 || (args[1] != "enable" && args[1] != "disable") {
		err := errors.New("usage: wazuh enable|disable <name>")
		return commandResult{stderr: err.Error() + "\n", exitCode: 2}, err
	}
	name, on := args[2], args[1] == "enable"
	unlock := a.lockInstance(name)
	defer unlock()
	if _, err := a.lookupVisibleInstance(ctx, actor, name); err != nil {
		return missingInstanceResult("wazuh", name, err)
	}
	inst, err := a.provisioner.SetWazuhOptIn(ctx, name, on)
	if err != nil {
		return missingInstanceResult("wazuh", name, err)
	}
	if outFormat == outputFormatJSON {
		return jsonResult(commandActionJSON{Action: "wazuh-" + args[1], Instance: instanceSummaryPayload(a.cfg, inst, false)})
	}
	return commandResult{stdout: fmt.Sprintf("wazuh-%s: %s\n", args[1], inst.Name), exitCode: 0}, nil
}

func (a *App) cmdBackup(ctx context.Context, actor model.Actor, args []string, outFormat outputFormat) (commandResult, error) {
	if isOffsiteBackup(args) {
		return a.cmdOffsiteBackup(ctx, actor, args, outFormat, offsite.StoresPath)
	}
	action, name, backupID, err := parseBackupArgs(args)
	if err != nil {
		return commandResult{stderr: err.Error() + "\n", exitCode: 2}, err
	}
	if _, err := a.lookupVisibleInstance(ctx, actor, name); err != nil {
		return missingInstanceResult("backup", name, err)
	}

	switch action {
	case "verify-local":
		unlock := a.lockInstance(name)
		defer unlock()
		if _, err := a.lookupVisibleInstance(ctx, actor, name); err != nil {
			return missingInstanceResult("backup", name, err)
		}
		if err := a.provisioner.VerifyBackup(ctx, name, backupID); err != nil {
			return commandResult{stderr: err.Error() + "\n", exitCode: 1}, err
		}
		if outFormat == outputFormatJSON {
			return jsonResult(backupDeleteResponseJSON{Action: "backup-verified", Instance: name, BackupID: backupID})
		}
		return commandResult{stdout: fmt.Sprintf("backup-verified: %s\nbackup-id: %s\n", name, backupID)}, nil
	case "create":
		unlock := a.lockInstance(name)
		defer unlock()

		if _, err := a.lookupVisibleInstance(ctx, actor, name); err != nil {
			return missingInstanceResult("backup", name, err)
		}

		info, err := a.provisioner.CreateBackup(ctx, name)
		if err != nil {
			return commandResult{stderr: fmt.Sprintf("backup %s: %v\n", name, err), exitCode: 1}, err
		}
		stdout := fmt.Sprintf(
			"backup-created: %s\nbackup-id: %s\ncreated-at: %s\nrootfs-size: %s\npath: %s\n",
			name,
			info.ID,
			info.CreatedAt.Format(time.RFC3339),
			format.BinarySize(info.RootFSSizeBytes),
			info.Path,
		)
		if outFormat == outputFormatJSON {
			return jsonResult(backupCreateResponseJSON{Action: "backup-created", Instance: name, Backup: backupPayload(info)})
		}
		return commandResult{stdout: stdout, exitCode: 0}, nil
	case "list":
		backups, err := a.provisioner.ListBackups(ctx, name)
		if err != nil {
			return commandResult{stderr: fmt.Sprintf("backup list %s: %v\n", name, err), exitCode: 1}, err
		}
		if outFormat == outputFormatJSON {
			payload := backupListResponseJSON{Instance: name, Backups: make([]backupJSON, 0, len(backups))}
			for _, backup := range backups {
				payload.Backups = append(payload.Backups, backupPayload(backup))
			}
			return jsonResult(payload)
		}
		if len(backups) == 0 {
			return commandResult{stdout: fmt.Sprintf("no backups for %s\n", name), exitCode: 0}, nil
		}

		rows := make([][]string, 0, len(backups))
		for _, backup := range backups {
			var volumes []string
			for _, v := range backup.Volumes {
				volumes = append(volumes, v.ID)
			}
			logs := make([]string, 0, 2)
			if backup.HasSerialLog {
				logs = append(logs, "serial")
			}
			if backup.HasFirecrackerLog {
				logs = append(logs, "firecracker")
			}
			rows = append(rows, []string{
				backup.ID,
				backup.CreatedAt.Format(time.RFC3339),
				format.BinarySize(backup.RootFSSizeBytes),
				strconv.FormatInt(backup.VCPUCount, 10),
				fmt.Sprintf("%d MiB", backup.MemoryMiB),
				strings.Join(logs, ","),
				strings.Join(volumes, ","),
			})
		}

		tableOutput, err := renderTextTable([]string{"ID", "Created At", "RootFS Size", "VCPUs", "Memory", "Logs", "Volumes"}, rows)
		if err != nil {
			return commandResult{stderr: fmt.Sprintf("render backup list: %v\n", err), exitCode: 1}, err
		}
		return commandResult{stdout: fmt.Sprintf("backups for %s:\n%s", name, tableOutput), exitCode: 0}, nil
	case "delete":
		unlock := a.lockInstance(name)
		defer unlock()

		if _, err := a.lookupVisibleInstance(ctx, actor, name); err != nil {
			return missingInstanceResult("backup", name, err)
		}

		info, err := a.provisioner.DeleteBackup(ctx, name, backupID)
		if err != nil {
			return commandResult{stderr: fmt.Sprintf("backup delete %s %s: %v\n", name, backupID, err), exitCode: 1}, err
		}
		if outFormat == outputFormatJSON {
			return jsonResult(backupDeleteResponseJSON{Action: "backup-deleted", Instance: name, BackupID: info.ID})
		}
		return commandResult{stdout: fmt.Sprintf("backup-deleted: %s\nbackup-id: %s\n", name, info.ID), exitCode: 0}, nil
	default:
		return commandResult{stderr: backupUsage() + "\n", exitCode: 2}, errors.New(backupUsage())
	}
}

func (a *App) cmdList(ctx context.Context, actor model.Actor, outFormat outputFormat, kinds ...string) (commandResult, error) {
	kind := model.KindVM
	if len(kinds) > 0 {
		kind = kinds[0]
	}
	// Listing also serves cross-host name resolution. Read persisted state only:
	// an export's instance lock or a slow runtime helper must not stall inventory.
	// Background reconciliation and inspect refresh runtime state separately.
	instances, err := a.store.ListInstances(ctx, false)
	if err != nil {
		return commandResult{stderr: fmt.Sprintf("list instances: %v\n", err), exitCode: 1}, err
	}
	instances = a.visibleInstances(actor, instances)
	filtered := make([]model.Instance, 0, len(instances))
	for _, inst := range instances {
		if kind == "all" || inst.KindName() == kind {
			filtered = append(filtered, inst)
		}
	}
	instances = filtered
	ha, err := a.store.HAStates(ctx)
	if err != nil {
		return commandFailure(1, err)
	}
	if outFormat == outputFormatJSON {
		payload := struct {
			Instances []instanceSummaryJSON `json:"instances"`
		}{Instances: make([]instanceSummaryJSON, 0, len(instances))}
		for _, inst := range instances {
			item := instanceSummaryPayload(a.cfg, inst, false)
			item.HA = ha[inst.ID]
			if item.HA != "" && item.HA != "owned" {
				item.Connect = ""
			}
			migration, err := a.store.GetMigration(ctx, inst.ID)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return commandResult{stderr: err.Error() + "\n", exitCode: 1}, err
			}
			item.MigrationPhase, item.MigrationTarget = migration.Phase, migration.Target
			payload.Instances = append(payload.Instances, item)
		}
		return jsonResult(payload)
	}
	if len(instances) == 0 {
		return commandResult{stdout: "no instances\n", exitCode: 0}, nil
	}

	rows := make([][]string, 0, len(instances))
	for _, inst := range instances {
		row := []string{
			inst.Name,
			string(inst.State),
			fmt.Sprintf("%d", effectiveInstanceVCPUCount(inst, a.cfg)),
			format.BinarySize(effectiveInstanceMemoryMiB(inst, a.cfg) * mib),
			format.BinarySize(effectiveInstanceRootFSSizeBytes(inst)),
			inst.TailscaleIP,
			inst.TailscaleName,
		}
		if kind == "all" {
			row = append(row, inst.KindName())
		}
		if state := ha[inst.ID]; state != "" {
			row[1] += " (HA: " + state + ")"
		}
		rows = append(rows, row)
	}

	headers := []string{"Name", "State", "VCPUs", "Memory", "RootFS Size", "Tailscale IP", "Tailscale Name"}
	if kind == "all" {
		headers = append(headers, "Kind")
	}
	tableOutput, err := renderTextTable(headers, rows)
	if err != nil {
		return commandResult{stderr: fmt.Sprintf("render instance list: %v\n", err), exitCode: 1}, err
	}
	return commandResult{stdout: tableOutput, exitCode: 0}, nil
}

func renderTextTable(headers []string, rows [][]string) (string, error) {
	var b bytes.Buffer
	displayHeaders := make([]string, len(headers))
	for i, header := range headers {
		displayHeaders[i] = "\x1b[1m" + strings.ToUpper(header) + "\x1b[0m"
	}
	table := tablewriter.NewTable(&b, tablewriter.WithHeaderAutoFormat(tw.Off))
	table.Header(displayHeaders)
	if err := table.Bulk(rows); err != nil {
		return "", err
	}
	if err := table.Render(); err != nil {
		return "", err
	}
	return b.String(), nil
}

func (a *App) cmdInspect(ctx context.Context, actor model.Actor, args []string, outFormat outputFormat) (commandResult, error) {
	if len(args) != 2 {
		err := errors.New("usage: inspect <name>")
		return commandResult{stderr: err.Error() + "\n", exitCode: 2}, err
	}

	unlock := a.lockInstance(args[1])
	defer unlock()
	inst, err := a.lookupVisibleInstance(ctx, actor, args[1])
	if err != nil {
		return missingInstanceResult("inspect", args[1], err)
	}
	if a.provisioner != nil {
		inst, err = a.provisioner.ReconcileInstanceRuntime(ctx, inst.Name)
		if err != nil {
			return commandResult{stderr: fmt.Sprintf("reconcile instance %s: %v\n", args[1], err), exitCode: 1}, err
		}
	}
	poolName := ""
	if inst.UsesMemoryPool() {
		if pool, err := a.store.GetMemoryPoolByID(ctx, inst.MemoryPoolID); err == nil {
			poolName = pool.Name
		}
	}
	integrations, err := a.inspectIntegrationsForInstance(ctx, inst)
	if err != nil {
		return commandResult{stderr: fmt.Sprintf("load integrations: %v\n", err), exitCode: 1}, err
	}
	events, err := a.store.ListEvents(ctx, inst.ID, 10)
	if err != nil {
		return commandResult{stderr: fmt.Sprintf("load events: %v\n", err), exitCode: 1}, err
	}
	migration, err := a.store.GetMigration(ctx, inst.ID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return commandResult{stderr: err.Error() + "\n", exitCode: 1}, err
	}
	ha, err := a.store.HAStates(ctx)
	if err != nil {
		return commandFailure(1, err)
	}
	if outFormat == outputFormatJSON {
		payload := a.inspectPayload(inst, poolName, integrations, events)
		payload.Instance.HA = ha[inst.ID]
		payload.Instance.MigrationPhase, payload.Instance.MigrationTarget = migration.Phase, migration.Target
		imported, err := a.store.GetImportReceipt(ctx, inst.ID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return cleanupError(err)
		}
		payload.Instance.ImportPhase = imported.Phase
		if inst.KindName() == model.KindOrb {
			generation, err := a.store.BootstrapGeneration(ctx, inst.ID, inst.CreatedAt)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return cleanupError(err)
			}
			if err == nil {
				payload.Instance.BootstrapGeneration = &generation
			}
		}
		return jsonResult(payload)
	}

	var b strings.Builder
	fmt.Fprintf(&b, "name: %s\n", inst.Name)
	fmt.Fprintf(&b, "image: %s\n", inst.ImageName())
	fmt.Fprintf(&b, "state: %s\n", inst.State)
	fmt.Fprintf(&b, "kind: %s\n", inst.KindName())
	if state := ha[inst.ID]; state != "" {
		fmt.Fprintf(&b, "ha: %s\n", state)
	}
	if inst.GuestNetwork != "" {
		fmt.Fprintf(&b, "guest-network: %s\n", inst.GuestNetwork)
	}
	if migration.Phase != "" {
		fmt.Fprintf(&b, "migration: %s\nmigration-target: %s\n", migration.Phase, migration.Target)
	}
	fmt.Fprintf(&b, "created-by: %s via %s\n", inst.CreatedByUser, inst.CreatedByNode)
	fmt.Fprintf(&b, "created-at: %s\n", inst.CreatedAt.Format(time.RFC3339))
	fmt.Fprintf(&b, "updated-at: %s\n", inst.UpdatedAt.Format(time.RFC3339))
	if vcpus := effectiveInstanceVCPUCount(inst, a.cfg); vcpus > 0 {
		fmt.Fprintf(&b, "vcpus: %d\n", vcpus)
	}
	if mem := effectiveInstanceMemoryMiB(inst, a.cfg); mem > 0 {
		fmt.Fprintf(&b, "memory: %d MiB\n", mem)
	}
	fmt.Fprintf(&b, "memory-mode: %s\n", inst.NormalizedMemoryMode())
	if poolName != "" {
		fmt.Fprintf(&b, "memory-pool: %s\n", poolName)
		fmt.Fprintf(&b, "host-reservation: shared via pool\n")
	} else {
		fmt.Fprintf(&b, "host-reservation: dedicated\n")
	}
	fmt.Fprintf(&b, "rootfs: %s\n", inst.RootFSPath)
	fmt.Fprintf(&b, "rootfs-storage: %s\n", inst.RootFSBinding.Storage())
	if size := effectiveInstanceRootFSSizeBytes(inst); size > 0 {
		fmt.Fprintf(&b, "rootfs-size: %s\n", format.BinarySize(size))
	}
	fmt.Fprintf(&b, "firecracker-pid: %d\n", inst.FirecrackerPID)
	fmt.Fprintf(&b, "tap-device: %s\n", inst.TapDevice)
	fmt.Fprintf(&b, "network: %s\n", inst.NetworkCIDR)
	fmt.Fprintf(&b, "host-ip: %s\n", inst.HostAddr)
	fmt.Fprintf(&b, "guest-ip: %s\n", inst.GuestAddr)
	if gatewayURL := a.zenGatewayBaseURL(inst); gatewayURL != "" {
		fmt.Fprintf(&b, "zen-gateway: %s\n", gatewayURL)
	}
	if gatewayURL := a.ampConnectGatewayURL(inst); gatewayURL != "" {
		fmt.Fprintf(&b, "amp-connect-gateway: %s\n", gatewayURL)
	}
	if gatewayURL := a.deepseekGatewayBaseURL(inst); gatewayURL != "" {
		fmt.Fprintf(&b, "deepseek-gateway: %s\n", gatewayURL)
	}
	if len(integrations) > 0 {
		b.WriteString("integrations:\n")
		for _, integration := range integrations {
			if integration.URL == "" {
				fmt.Fprintf(&b, "- %s\n", integration.Name)
				continue
			}
			fmt.Fprintf(&b, "- %s: %s\n", integration.Name, integration.URL)
		}
	}
	if inst.TailscaleName != "" {
		fmt.Fprintf(&b, "tailscale-name: %s\n", inst.TailscaleName)
	}
	if inst.TailscaleIP != "" {
		fmt.Fprintf(&b, "tailscale-ip: %s\n", inst.TailscaleIP)
	}
	if inst.LastError != "" {
		fmt.Fprintf(&b, "last-error: %s\n", inst.LastError)
	}
	if inst.DeletedAt != nil {
		fmt.Fprintf(&b, "deleted-at: %s\n", inst.DeletedAt.Format(time.RFC3339))
	}
	fmt.Fprintf(&b, "logs-serial: ssh %s logs %s serial\n", a.cfg.Hostname, inst.Name)
	fmt.Fprintf(&b, "logs-firecracker: ssh %s logs %s firecracker\n", a.cfg.Hostname, inst.Name)
	if hint := inspectDebugHint(inst); hint != "" {
		fmt.Fprintf(&b, "debug-hint: %s\n", hint)
	}
	b.WriteString("events:\n")
	for _, evt := range events {
		fmt.Fprintf(&b, "- %s [%s] %s\n", evt.CreatedAt.Format(time.RFC3339), evt.Type, evt.Message)
	}
	return commandResult{stdout: b.String(), exitCode: 0}, nil
}

func (a *App) cmdStatus(ctx context.Context, actor model.Actor, args []string, outFormat outputFormat) (commandResult, error) {
	if len(args) != 1 {
		err := errors.New("usage: status")
		return commandResult{stderr: err.Error() + "\n", exitCode: 2}, err
	}
	summary, err := a.provisioner.CapacitySummary(ctx)
	if err != nil {
		return commandResult{stderr: fmt.Sprintf("status: %v\n", err), exitCode: 1}, err
	}
	var pools *poolStatus
	if a.isAdmin(actor) {
		pools = a.poolMonitor.status(time.Now())
		if pools.Up && len(pools.Resources) == 0 {
			pools = nil
		}
	}
	if outFormat == outputFormatJSON {
		return jsonResult(struct {
			host.CapacitySummary
			Pools *poolStatus `json:"lvm,omitempty"`
		}{summary, pools})
	}

	const col1Width = 12
	const valueWidth = 52

	var rows [][2]string

	rows = append(rows, [2]string{"SERVER", summary.Hostname})
	rows = append(rows, [2]string{"VERSION", summary.Version})
	rows = append(rows, [2]string{"OS", summary.OS.Name})
	rows = append(rows, [2]string{"KERNEL", fmt.Sprintf("%s (%s)", summary.OS.Kernel, summary.OS.Arch)})

	if summary.CPU.Model != "" {
		rows = append(rows, [2]string{"CPU", summary.CPU.Model})
		coreInfo := fmt.Sprintf("%d vCPU", summary.CPU.LogicalCores)
		if summary.CPU.PhysicalCores > 0 && summary.CPU.PhysicalCores != summary.CPU.LogicalCores {
			coreInfo = fmt.Sprintf("%d vCPU / %d cores", summary.CPU.LogicalCores, summary.CPU.PhysicalCores)
		}
		rows = append(rows, [2]string{"", coreInfo})

		loadBar1m := formatStatusLoadBar(valueWidth, summary.CPU.LogicalCores, summary.CPU.Load1m)
		loadBar5m := formatStatusLoadBar(valueWidth, summary.CPU.LogicalCores, summary.CPU.Load5m)
		loadBar15m := formatStatusLoadBar(valueWidth, summary.CPU.LogicalCores, summary.CPU.Load15m)
		rows = append(rows, [2]string{"LOAD 1m", loadBar1m})
		rows = append(rows, [2]string{"LOAD 5m", loadBar5m})
		rows = append(rows, [2]string{"LOAD 15m", loadBar15m})
	}

	rows = append(rows, [2]string{"INSTANCES", formatStatusInstanceSummary(summary.Instances)})

	for _, resource := range summary.Capacity {
		label := strings.ToUpper(resource.Resource)
		if resource.Resource == "disk" {
			label = "DISK RSV"
		}
		pct := 0
		if resource.Budget > 0 {
			pct = int(float64(resource.Allocated) / float64(resource.Budget) * 100)
		}
		valueLine := formatStatusResourceLine(resource, pct)
		rows = append(rows, [2]string{label, valueLine})

		bar := formatStatusBar(valueWidth, resource.Allocated, resource.Budget)
		rows = append(rows, [2]string{"", bar})
		if resource.Filesystem != nil {
			rows = append(rows, [2]string{"FS SPACE", fmt.Sprintf("%s used / %s available", format.BinarySize(resource.Filesystem.Used), format.BinarySize(resource.Filesystem.Available))})
		}

		for _, detail := range resource.Details {
			rows = append(rows, [2]string{strings.ToUpper(detail.Label), detail.Value})
		}
	}
	if pools != nil {
		rows = append(rows, pools.rows()...)
	}

	var b strings.Builder

	b.WriteString(boxTop(col1Width, valueWidth))
	for i, row := range rows {
		label := row[0]
		value := row[1]
		if label != "" && i > 0 {
			if prevLabel := previousStatusLabel(rows, i-1); prevLabel != "" && !skipStatusSeparator(prevLabel, label) {
				b.WriteString(boxSeparator(col1Width, valueWidth))
			}
		}
		b.WriteString(boxRow(label, value, col1Width, valueWidth))
	}
	b.WriteString(boxBottom(col1Width, valueWidth))

	return commandResult{stdout: b.String(), exitCode: 0}, nil
}

func boxTop(labelWidth, valueWidth int) string {
	return "┌" + strings.Repeat("─", labelWidth+2) + "┬" + strings.Repeat("─", valueWidth+2) + "┐\n"
}

func boxBottom(labelWidth, valueWidth int) string {
	return "└" + strings.Repeat("─", labelWidth+2) + "┴" + strings.Repeat("─", valueWidth+2) + "┘\n"
}

func boxSeparator(labelWidth, valueWidth int) string {
	return "├" + strings.Repeat("─", labelWidth+2) + "┼" + strings.Repeat("─", valueWidth+2) + "┤\n"
}

func previousStatusLabel(rows [][2]string, i int) string {
	for ; i >= 0; i-- {
		if rows[i][0] != "" {
			return rows[i][0]
		}
	}
	return ""
}

func skipStatusSeparator(prevLabel, label string) bool {
	if prevLabel == "SERVER" && label == "VERSION" {
		return true
	}
	if prevLabel == "OS" && label == "KERNEL" {
		return true
	}
	if prevLabel == "CPU" && label == "LOAD 1m" {
		return true
	}
	if strings.HasPrefix(prevLabel, "LOAD ") && strings.HasPrefix(label, "LOAD ") {
		return true
	}
	if (prevLabel == "MEMORY" || prevLabel == "FIXED") && label == "POOLS" {
		return true
	}
	if prevLabel == "MEMORY" && label == "FIXED" {
		return true
	}
	if prevRank := statusStorageLabelRank(prevLabel); prevRank >= 0 {
		if labelRank := statusStorageLabelRank(label); labelRank > prevRank {
			return true
		}
	}
	return false
}

func statusStorageLabelRank(label string) int {
	switch label {
	case "DISK RSV":
		return 0
	case "FS SPACE":
		return 1
	case "BTRFS":
		return 2
	case "MDADM":
		return 3
	default:
		return -1
	}
}

func boxRow(label, value string, labelWidth, valueWidth int) string {
	valueRunes := []rune(value)
	if len(valueRunes) > valueWidth {
		if valueWidth <= 3 {
			value = string([]rune("...")[:valueWidth])
		} else {
			value = string(valueRunes[:valueWidth-3]) + "..."
		}
	}
	if label == "" {
		return fmt.Sprintf("│ %-*s│ %-*s │\n", labelWidth+1, "", valueWidth, value)
	}
	boldLabel := "\x1b[1m" + label + "\x1b[0m"
	labelPad := strings.Repeat(" ", labelWidth-utf8.RuneCountInString(label)+1)
	return fmt.Sprintf("│ %s%s│ %-*s │\n", boldLabel, labelPad, valueWidth, value)
}

func (a *App) cmdLogsRequest(ctx context.Context, actor model.Actor, req logsRequest) (commandResult, error) {
	inst, err := a.lookupVisibleInstance(ctx, actor, req.name)
	if err != nil {
		return missingInstanceResult("logs", req.name, err)
	}

	stdout, err := formatLogOutput(inst, req.target)
	if err != nil {
		return commandResult{stderr: fmt.Sprintf("logs %s: %v\n", req.name, err), exitCode: 1}, err
	}
	return commandResult{stdout: stdout, exitCode: 0}, nil
}

func (a *App) handleLogsSession(sess gssh.Session, actor model.Actor, req logsRequest) (int, error) {
	if !req.follow {
		result, err := a.cmdLogsRequest(sess.Context(), actor, req)
		if result.stdout != "" {
			_, _ = io.WriteString(sess, result.stdout)
		}
		if result.stderr != "" {
			_, _ = io.WriteString(sess.Stderr(), result.stderr)
		}
		return result.exitCode, err
	}

	inst, err := a.lookupVisibleInstance(sess.Context(), actor, req.name)
	if err != nil {
		result, err := missingInstanceResult("logs", req.name, err)
		if result.stderr != "" {
			_, _ = io.WriteString(sess.Stderr(), result.stderr)
		}
		return result.exitCode, err
	}

	err = streamLogOutput(sess.Context(), sess, inst, req.target, func() error {
		_, err := sess.SendRequest("keepalive@openssh.com", true, nil)
		if sess.Context().Err() != nil {
			return nil
		}
		return err
	})
	if err == nil || sess.Context().Err() != nil {
		return 0, nil
	}
	wrapped := fmt.Errorf("logs %s: %w", req.name, err)
	_, _ = io.WriteString(sess.Stderr(), wrapped.Error()+"\n")
	return 1, wrapped
}

func (a *App) handleTopSession(sess gssh.Session, actor model.Actor, args []string) (int, error) {
	req, err := parseTopArgs(args)
	if err != nil {
		_, _ = io.WriteString(sess.Stderr(), err.Error()+"\n")
		return 2, err
	}
	if err := requirePTY(sess, "top"); err != nil {
		_, _ = io.WriteString(sess.Stderr(), err.Error()+"\n")
		return 1, err
	}
	if a.provisioner == nil {
		err := errors.New("top is unavailable: provisioner is unavailable")
		_, _ = io.WriteString(sess.Stderr(), err.Error()+"\n")
		return 1, err
	}

	quitCh := make(chan struct{}, 1)
	go watchTopExitKey(sess, quitCh)

	_, _ = io.WriteString(sess, "\x1b[?1049h\x1b[?25l")
	defer func() {
		_, _ = io.WriteString(sess, "\x1b[?25h\x1b[?1049l")
	}()

	startedAt := time.Now()
	var prev *topSnapshot
	for {
		snapshot, err := a.readTopSnapshot(sess.Context(), actor)
		if err != nil {
			wrapped := fmt.Errorf("top: %w", err)
			_, _ = io.WriteString(sess.Stderr(), wrapped.Error()+"\n")
			return 1, wrapped
		}
		screen := renderTopScreen(snapshot, prev, time.Since(startedAt), req.interval)
		if _, err := io.WriteString(sess, "\x1b[H\x1b[J"+screen); err != nil {
			if sess.Context().Err() != nil {
				return 0, nil
			}
			return 1, err
		}
		prev = &snapshot
		if _, err := sess.SendRequest("keepalive@openssh.com", true, nil); err != nil && sess.Context().Err() == nil {
			return 1, err
		}

		select {
		case <-sess.Context().Done():
			return 0, nil
		case <-quitCh:
			return 0, nil
		case <-time.After(req.interval):
		}
	}
}

func watchTopExitKey(r io.Reader, quitCh chan<- struct{}) {
	buf := make([]byte, 1)
	for {
		if _, err := r.Read(buf); err != nil {
			return
		}
		if buf[0] != 'q' && buf[0] != 'Q' && buf[0] != 0x03 {
			continue
		}
		select {
		case quitCh <- struct{}{}:
		default:
		}
		return
	}
}

func requirePTY(sess gssh.Session, command string) error {
	if _, _, ok := sess.Pty(); ok {
		return nil
	}
	return fmt.Errorf("%s requires a PTY (run with ssh -t)", command)
}

func rejectPTY(sess gssh.Session, command string) error {
	if _, _, ok := sess.Pty(); !ok {
		return nil
	}
	return fmt.Errorf("%s does not support PTY sessions", command)
}

func (a *App) readTopSnapshot(ctx context.Context, actor model.Actor) (topSnapshot, error) {
	instances, err := a.store.ListInstances(ctx, false)
	if err != nil {
		return topSnapshot{}, fmt.Errorf("list instances: %w", err)
	}
	pools, err := a.store.ListMemoryPools(ctx)
	if err != nil {
		return topSnapshot{}, fmt.Errorf("list memory pools: %w", err)
	}
	poolNamesByID := make(map[string]string, len(pools))
	for _, pool := range pools {
		poolNamesByID[pool.ID] = pool.Name
	}
	instances = a.visibleInstances(actor, instances)
	snapshot := topSnapshot{
		capturedAt: time.Now(),
		instances:  make([]topInstanceSnapshot, len(instances)),
	}

	g, ctx := errgroup.WithContext(ctx)
	for i, inst := range instances {
		i, inst := i, inst
		g.Go(func() error {
			if err := ctx.Err(); err != nil {
				return err
			}
			sample := topInstanceSnapshot{
				Name:               inst.Name,
				State:              inst.State,
				MemoryMode:         inst.NormalizedMemoryMode(),
				MemoryPoolName:     poolNamesByID[inst.MemoryPoolID],
				GuestMemoryBytes:   effectiveInstanceMemoryMiB(inst, a.cfg) * mib,
				VCPUCount:          effectiveInstanceVCPUCount(inst, a.cfg),
				DiskAllocatedBytes: topAllocatedFileBytes(inst.RootFSPath),
				DiskLimitBytes:     effectiveInstanceRootFSSizeBytes(inst),
			}
			if rx, tx, ok := readInterfaceByteCounters(inst.TapDevice); ok {
				// Host TAP rx is guest transmit, and host TAP tx is guest receive.
				sample.NetRXBytes = tx
				sample.NetTXBytes = rx
				sample.HasNetStats = true
			}
			if inst.FirecrackerPID > 0 {
				if uptime, ok := topInstanceUptime(inst, snapshot.capturedAt); ok {
					sample.Uptime = uptime
					sample.HasUptime = true
				}
				metrics, err := a.provisioner.ReadInstanceMetrics(ctx, inst.Name)
				if err == nil {
					sample.CPUUsageUsec = metrics.CPUUsageUsec
					sample.MemoryCurrentBytes = metrics.MemoryCurrentBytes
					sample.MemoryLimitBytes = metrics.MemoryLimitBytes
					sample.HasLiveMetrics = true
				}
			}
			if sample.MemoryLimitBytes == 0 {
				sample.MemoryLimitBytes = sample.GuestMemoryBytes
			}
			snapshot.instances[i] = sample
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return topSnapshot{}, err
	}
	return snapshot, nil
}

func renderTopScreen(snapshot topSnapshot, prev *topSnapshot, sessionAge, interval time.Duration) string {
	headers := []string{"VM", "STATUS", "CPU%", "MEM", "DISK", "NET RX", "NET TX", "UPTIME"}
	rows := buildTopRenderedRows(snapshot, prev)
	if len(rows) == 0 {
		rows = append(rows, topRenderedRow{
			Values: []string{"no visible instances", "-", "-", "-", "-", "-", "-", "-"},
			Styles: []topCellStyle{topCellStyleMuted, topCellStyleMuted, topCellStyleMuted, topCellStyleMuted, topCellStyleMuted, topCellStyleMuted, topCellStyleMuted, topCellStyleMuted},
			Name:   "no visible instances",
		})
	}
	widths := []int{18, 16, 7, 24, 25, 12, 12, 8}

	var b strings.Builder
	fmt.Fprintf(
		&b,
		"%s  %s %s  %s %s  %s %d  %s\n",
		topEmphasize("srv top"),
		topMuted("uptime"),
		formatTopDuration(sessionAge),
		topMuted("refresh"),
		interval.Round(time.Millisecond),
		topMuted("visible"),
		len(snapshot.instances),
		topMuted("press q to exit"),
	)
	b.WriteString(buildTopSummary(snapshot, prev))
	b.WriteString("\n\n")
	b.WriteString(topBoxLine("┌", "┬", "┐", widths))
	b.WriteString(topBoxRow(headers, []topCellStyle{topCellStyleHeader, topCellStyleHeader, topCellStyleHeader, topCellStyleHeader, topCellStyleHeader, topCellStyleHeader, topCellStyleHeader, topCellStyleHeader}, widths))
	b.WriteString(topBoxLine("├", "┼", "┤", widths))
	for _, row := range rows {
		b.WriteString(topBoxRow(row.Values, row.Styles, widths))
	}
	b.WriteString(topBoxLine("└", "┴", "┘", widths))
	b.WriteString(topMuted("MEM = live/configured RAM; pooled rows also show the pool name. DISK = host allocated/configured rootfs.\n"))
	return b.String()
}

func buildTopRenderedRows(snapshot topSnapshot, prev *topSnapshot) []topRenderedRow {
	rows := make([]topRenderedRow, 0, len(snapshot.instances))
	var prevByName map[string]topInstanceSnapshot
	prevElapsed := 0.0
	if prev != nil {
		prevElapsed = snapshot.capturedAt.Sub(prev.capturedAt).Seconds()
		if prevElapsed > 0 {
			prevByName = make(map[string]topInstanceSnapshot, len(prev.instances))
			for _, inst := range prev.instances {
				prevByName[inst.Name] = inst
			}
		}
	}
	for _, inst := range snapshot.instances {
		statusValue, statusStyle := formatTopStatus(inst)
		row := topRenderedRow{
			Values: []string{
				inst.Name,
				statusValue,
				"-",
				formatTopMemory(inst),
				formatTopDisk(inst),
				"-",
				"-",
				formatTopUptime(inst),
			},
			Styles: []topCellStyle{
				topCellStyleNone,
				statusStyle,
				topCellStyleMuted,
				topMemorySeverity(inst),
				topDiskSeverity(inst),
				topCellStyleMuted,
				topCellStyleMuted,
				topUptimeStyle(inst),
			},
			Name: inst.Name,
		}
		if prevInst, ok := prevByName[inst.Name]; ok {
			if cpuPct, ok := topCPUPercent(prevInst, inst, prevElapsed); ok {
				row.Values[2] = formatTopCPU(cpuPct)
				row.Styles[2] = topCPUSeverity(inst, cpuPct)
				row.SortCPU = cpuPct
				row.HasCPU = true
			}
			if rxRate, ok := topByteRate(prevInst.NetRXBytes, inst.NetRXBytes, prevElapsed, inst.HasNetStats && prevInst.HasNetStats); ok {
				row.Values[5] = formatTopRate(rxRate)
				row.Styles[5] = topCellStyleNone
			}
			if txRate, ok := topByteRate(prevInst.NetTXBytes, inst.NetTXBytes, prevElapsed, inst.HasNetStats && prevInst.HasNetStats); ok {
				row.Values[6] = formatTopRate(txRate)
				row.Styles[6] = topCellStyleNone
			}
		}
		rows = append(rows, row)
	}
	sort.SliceStable(rows, func(i, j int) bool {
		left, right := rows[i], rows[j]
		if left.HasCPU != right.HasCPU {
			return left.HasCPU
		}
		if left.HasCPU && right.HasCPU && left.SortCPU != right.SortCPU {
			return left.SortCPU > right.SortCPU
		}
		if left.Values[1] != right.Values[1] {
			return left.Values[1] < right.Values[1]
		}
		return left.Name < right.Name
	})
	return rows
}

func buildTopSummary(snapshot topSnapshot, prev *topSnapshot) string {
	running := 0
	stopped := 0
	transition := 0
	failed := 0

	hotCPUName := "-"
	hotCPUPct := 0.0
	hotCPUStyle := topCellStyleMuted
	hotCPUOK := false

	hotMemName := "-"
	hotMemRatio := 0.0
	hotMemStyle := topCellStyleMuted
	hotMemOK := false

	hotDiskName := "-"
	hotDiskRatio := 0.0
	hotDiskStyle := topCellStyleMuted
	hotDiskOK := false

	var prevByName map[string]topInstanceSnapshot
	prevElapsed := 0.0
	if prev != nil {
		prevElapsed = snapshot.capturedAt.Sub(prev.capturedAt).Seconds()
		if prevElapsed > 0 {
			prevByName = make(map[string]topInstanceSnapshot, len(prev.instances))
			for _, inst := range prev.instances {
				prevByName[inst.Name] = inst
			}
		}
	}

	totalRXRate := 0.0
	totalTXRate := 0.0
	hasRXRate := false
	hasTXRate := false

	for _, inst := range snapshot.instances {
		switch inst.State {
		case model.StateReady:
			running++
		case model.StateStopped:
			stopped++
		case model.StateProvisioning, model.StateAwaitingTailnet, model.StateAwaitingGuest, model.StateDeleting, model.StateStopping:
			transition++
		case model.StateFailed:
			failed++
		}

		if ratio, ok := topUsageRatio(inst.MemoryCurrentBytes, inst.MemoryLimitBytes, inst.HasLiveMetrics); ok && (!hotMemOK || ratio > hotMemRatio) {
			hotMemName = inst.Name
			hotMemRatio = ratio
			hotMemStyle = topMemorySeverity(inst)
			hotMemOK = true
		}
		if ratio, ok := topUsageRatio(inst.DiskAllocatedBytes, inst.DiskLimitBytes, true); ok && (!hotDiskOK || ratio > hotDiskRatio) {
			hotDiskName = inst.Name
			hotDiskRatio = ratio
			hotDiskStyle = topDiskSeverity(inst)
			hotDiskOK = true
		}

		prevInst, ok := prevByName[inst.Name]
		if !ok {
			continue
		}
		if cpuPct, ok := topCPUPercent(prevInst, inst, prevElapsed); ok && (!hotCPUOK || cpuPct > hotCPUPct) {
			hotCPUName = inst.Name
			hotCPUPct = cpuPct
			hotCPUStyle = topCPUSeverity(inst, cpuPct)
			hotCPUOK = true
		}
		if rxRate, ok := topByteRate(prevInst.NetRXBytes, inst.NetRXBytes, prevElapsed, inst.HasNetStats && prevInst.HasNetStats); ok {
			totalRXRate += rxRate
			hasRXRate = true
		}
		if txRate, ok := topByteRate(prevInst.NetTXBytes, inst.NetTXBytes, prevElapsed, inst.HasNetStats && prevInst.HasNetStats); ok {
			totalTXRate += txRate
			hasTXRate = true
		}
	}

	countsLine := fmt.Sprintf(
		"%s %d  %s %d  %s %d  %s %d",
		topMuted("running"),
		running,
		topMuted("stopped"),
		stopped,
		topMuted("transition"),
		transition,
		topMuted("failed"),
		failed,
	)

	details := []string{
		fmt.Sprintf("%s %s %s", topMuted("hot cpu"), hotCPUName, topSummaryMetricValue(hotCPUOK, formatTopCPU(hotCPUPct), hotCPUStyle)),
		fmt.Sprintf("%s %s %s", topMuted("hot mem"), hotMemName, topSummaryMetricValue(hotMemOK, formatTopPercent(hotMemRatio), hotMemStyle)),
		fmt.Sprintf("%s %s %s", topMuted("hot disk"), hotDiskName, topSummaryMetricValue(hotDiskOK, formatTopPercent(hotDiskRatio), hotDiskStyle)),
	}
	if hasRXRate {
		details = append(details, fmt.Sprintf("%s %s", topMuted("rx"), formatTopRate(totalRXRate)))
	}
	if hasTXRate {
		details = append(details, fmt.Sprintf("%s %s", topMuted("tx"), formatTopRate(totalTXRate)))
	}

	return countsLine + "\n" + strings.Join(details, "  ")
}

func topBoxLine(left, middle, right string, widths []int) string {
	parts := make([]string, 0, len(widths))
	for _, width := range widths {
		parts = append(parts, strings.Repeat("─", width+2))
	}
	return left + strings.Join(parts, middle) + right + "\n"
}

func topBoxRow(values []string, styles []topCellStyle, widths []int) string {
	var b strings.Builder
	b.WriteString("│")
	for i, value := range values {
		clamped := topClampCell(value, widths[i])
		padding := strings.Repeat(" ", widths[i]-len([]rune(clamped)))
		b.WriteByte(' ')
		b.WriteString(topColorize(clamped, topRowStyle(styles, i)))
		b.WriteString(padding)
		b.WriteByte(' ')
		b.WriteString("│")
	}
	b.WriteByte('\n')
	return b.String()
}

func topClampCell(value string, width int) string {
	if width <= 0 {
		return ""
	}
	runes := []rune(value)
	if len(runes) <= width {
		return value
	}
	if width <= 3 {
		return string(runes[:width])
	}
	return string(runes[:width-3]) + "..."
}

func topRowStyle(styles []topCellStyle, i int) topCellStyle {
	if i < 0 || i >= len(styles) {
		return topCellStyleNone
	}
	return styles[i]
}

func topColorize(value string, style topCellStyle) string {
	if value == "" {
		return value
	}
	code := ""
	switch style {
	case topCellStyleOK:
		code = "\x1b[38;2;0;121;76m"
	case topCellStyleWarning:
		code = "\x1b[38;2;255;183;0m"
	case topCellStyleCritical:
		code = "\x1b[38;2;255;65;54m"
	case topCellStyleMuted:
		code = "\x1b[38;2;128;128;128m"
	case topCellStyleHeader:
		code = "\x1b[1m"
	default:
		return value
	}
	return code + value + "\x1b[0m"
}

func topSummaryMetricValue(ok bool, value string, style topCellStyle) string {
	if !ok {
		return topColorize("-", topCellStyleMuted)
	}
	return topColorize(value, style)
}

func topMuted(value string) string {
	return topWrapStyle(value, "\x1b[38;2;128;128;128m")
}

func topEmphasize(value string) string {
	return topWrapStyle(value, "\x1b[1m")
}

func topWrapStyle(value, code string) string {
	if value == "" {
		return value
	}
	return code + value + "\x1b[0m"
}

func formatTopCPU(pct float64) string {
	return strconv.FormatFloat(pct, 'f', 1, 64) + "%"
}

func formatTopMemory(inst topInstanceSnapshot) string {
	if inst.MemoryMode == model.MemoryModePool {
		current := "-"
		if inst.HasLiveMetrics {
			current = format.BinarySize(inst.MemoryCurrentBytes)
		}
		if inst.GuestMemoryBytes <= 0 {
			return current
		}
		value := current + "/" + format.BinarySize(inst.GuestMemoryBytes)
		if inst.MemoryPoolName != "" {
			value += " " + inst.MemoryPoolName
		}
		return value
	}
	if !inst.HasLiveMetrics || inst.MemoryLimitBytes <= 0 {
		return "-"
	}
	return formatTopUsage(inst.MemoryCurrentBytes, inst.MemoryLimitBytes)
}

func formatTopDisk(inst topInstanceSnapshot) string {
	if inst.DiskLimitBytes <= 0 {
		return "-"
	}
	return formatTopUsage(inst.DiskAllocatedBytes, inst.DiskLimitBytes)
}

func formatTopUsage(current, limit int64) string {
	ratio, ok := topUsageRatio(current, limit, true)
	if !ok {
		return format.BinarySize(current) + "/" + format.BinarySize(limit)
	}
	return fmt.Sprintf("%s/%s %s", format.BinarySize(current), format.BinarySize(limit), formatTopPercentPadded(ratio))
}

func formatTopRate(rate float64) string {
	if rate < 0 {
		return "-"
	}
	return format.BinarySize(int64(math.Round(rate))) + "/s"
}

func formatTopUptime(inst topInstanceSnapshot) string {
	if !inst.HasUptime {
		return "-"
	}
	return formatTopDuration(inst.Uptime)
}

func formatTopStatus(inst topInstanceSnapshot) (string, topCellStyle) {
	switch inst.State {
	case model.StateReady:
		return "running", topCellStyleOK
	case model.StateProvisioning, model.StateAwaitingTailnet, model.StateAwaitingGuest:
		return inst.State, topCellStyleWarning
	case model.StateFailed, model.StateDeleting:
		return inst.State, topCellStyleCritical
	case model.StateStopped:
		return inst.State, topCellStyleWarning
	default:
		return inst.State, topCellStyleNone
	}
}

func topCPUSeverity(inst topInstanceSnapshot, pct float64) topCellStyle {
	if inst.VCPUCount <= 0 {
		return topCellStyleNone
	}
	return topRatioSeverity(pct/float64(inst.VCPUCount*100), 0.90, 0.98)
}

func topMemorySeverity(inst topInstanceSnapshot) topCellStyle {
	if !inst.HasLiveMetrics || inst.MemoryLimitBytes <= 0 {
		return topCellStyleMuted
	}
	return topRatioSeverity(float64(inst.MemoryCurrentBytes)/float64(inst.MemoryLimitBytes), 0.75, 0.90)
}

func topDiskSeverity(inst topInstanceSnapshot) topCellStyle {
	if inst.DiskLimitBytes <= 0 {
		return topCellStyleMuted
	}
	return topRatioSeverity(float64(inst.DiskAllocatedBytes)/float64(inst.DiskLimitBytes), 0.80, 0.95)
}

func topUptimeStyle(inst topInstanceSnapshot) topCellStyle {
	if !inst.HasUptime {
		return topCellStyleMuted
	}
	return topCellStyleNone
}

func topRatioSeverity(ratio, warning, critical float64) topCellStyle {
	switch {
	case ratio >= critical:
		return topCellStyleCritical
	case ratio >= warning:
		return topCellStyleWarning
	case ratio >= 0:
		return topCellStyleOK
	default:
		return topCellStyleNone
	}
}

func topUsageRatio(current, limit int64, ok bool) (float64, bool) {
	if !ok || limit <= 0 || current < 0 {
		return 0, false
	}
	return float64(current) / float64(limit), true
}

func formatTopPercent(ratio float64) string {
	if ratio < 0 {
		return "-"
	}
	return fmt.Sprintf("%.0f%%", ratio*100)
}

func formatTopPercentPadded(ratio float64) string {
	if ratio < 0 {
		return "-"
	}
	return fmt.Sprintf("%3.0f%%", ratio*100)
}

func formatTopDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	d = d.Round(time.Second)
	if d < time.Minute {
		return d.String()
	}
	hours := d / time.Hour
	minutes := (d % time.Hour) / time.Minute
	seconds := (d % time.Minute) / time.Second
	if hours > 0 {
		return fmt.Sprintf("%dh%02dm", hours, minutes)
	}
	return fmt.Sprintf("%dm%02ds", minutes, seconds)
}

func topCPUPercent(prev, curr topInstanceSnapshot, elapsedSeconds float64) (float64, bool) {
	if !prev.HasLiveMetrics || !curr.HasLiveMetrics || elapsedSeconds <= 0 || curr.CPUUsageUsec < prev.CPUUsageUsec {
		return 0, false
	}
	return float64(curr.CPUUsageUsec-prev.CPUUsageUsec) / elapsedSeconds / 10000.0, true
}

func topByteRate(prev, curr uint64, elapsedSeconds float64, ok bool) (float64, bool) {
	if !ok || elapsedSeconds <= 0 || curr < prev {
		return 0, false
	}
	return float64(curr-prev) / elapsedSeconds, true
}

func parseTopArgs(args []string) (topRequest, error) {
	req := topRequest{interval: defaultTopInterval}
	for i := 1; i < len(args); i++ {
		switch args[i] {
		case "--interval":
			i++
			if i >= len(args) {
				return topRequest{}, errors.New(topUsage())
			}
			interval, err := parseTopInterval(args[i])
			if err != nil {
				return topRequest{}, fmt.Errorf("invalid interval %q\n%s", args[i], topUsage())
			}
			req.interval = interval
		default:
			return topRequest{}, fmt.Errorf("unexpected argument %q\n%s", args[i], topUsage())
		}
	}
	if req.interval < 200*time.Millisecond {
		return topRequest{}, fmt.Errorf("interval must be at least 200ms\n%s", topUsage())
	}
	return req, nil
}

func parseTopInterval(raw string) (time.Duration, error) {
	if strings.IndexFunc(raw, func(r rune) bool { return r < '0' || r > '9' }) == -1 {
		seconds, err := strconv.Atoi(raw)
		if err != nil {
			return 0, err
		}
		return time.Duration(seconds) * time.Second, nil
	}
	return time.ParseDuration(raw)
}

func topUsage() string {
	return "usage: top [--interval DURATION]"
}

func topInstanceUptime(inst model.Instance, now time.Time) (time.Duration, bool) {
	if inst.FirecrackerPID <= 0 {
		return 0, false
	}
	info, err := os.Stat(filepath.Join("/proc", strconv.Itoa(inst.FirecrackerPID)))
	if err != nil {
		return 0, false
	}
	startedAt := info.ModTime()
	if startedAt.After(now) {
		return 0, true
	}
	return now.Sub(startedAt), true
}

func topAllocatedFileBytes(path string) int64 {
	if path == "" {
		return 0
	}
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return info.Size()
	}
	return st.Blocks * 512
}

func readInterfaceByteCounters(name string) (uint64, uint64, bool) {
	if strings.TrimSpace(name) == "" {
		return 0, 0, false
	}
	rx, err := readUint64File(filepath.Join("/sys/class/net", name, "statistics", "rx_bytes"))
	if err != nil {
		return 0, 0, false
	}
	tx, err := readUint64File(filepath.Join("/sys/class/net", name, "statistics", "tx_bytes"))
	if err != nil {
		return 0, 0, false
	}
	return rx, tx, true
}

func readUint64File(path string) (uint64, error) {
	payload, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	return strconv.ParseUint(strings.TrimSpace(string(payload)), 10, 64)
}

func (a *App) handleExportSession(sess gssh.Session, actor model.Actor, args []string) (int, error) {
	name, err := parseExportArgs(args)
	if err != nil {
		_, _ = io.WriteString(sess.Stderr(), err.Error()+"\n")
		return 2, err
	}
	if err := rejectPTY(sess, "export"); err != nil {
		_, _ = io.WriteString(sess.Stderr(), err.Error()+"\n")
		return 1, err
	}

	unlock := a.lockInstance(name)
	defer unlock()

	if inst, err := a.lookupVisibleInstance(sess.Context(), actor, name); err != nil {
		result, err := missingInstanceResult("export", name, err)
		if result.stderr != "" {
			_, _ = io.WriteString(sess.Stderr(), result.stderr)
		}
		return result.exitCode, err
	} else if inst.RootFSBinding.Managed() && !a.isAdmin(actor) {
		fmt.Fprintln(sess.Stderr(), errBlockAdmin)
		return 1, errBlockAdmin
	}

	ctx := a.transferContext(sess.Context())
	if _, err := a.provisioner.ExportInstance(ctx, name, transfer.Writer(ctx, sess, transfer.Send, "")); err != nil {
		wrapped := fmt.Errorf("export %s: %w", name, err)
		_, _ = io.WriteString(sess.Stderr(), wrapped.Error()+"\n")
		return 1, wrapped
	}
	return 0, nil
}

func (a *App) handleImportSession(sess gssh.Session, actor model.Actor, args []string) (int, error) {
	ctx := transfer.WithPriority(a.transferContext(sess.Context()), transfer.Restore)
	return a.handleImportSessionMode(ctx, sess, actor, args, "", false)
}

func (a *App) handleImportSessionMode(ctx context.Context, sess gssh.Session, actor model.Actor, args []string, peer string, grantStart bool) (int, error) {
	opts, err := parseImportOptions(args)
	if err != nil {
		_, _ = io.WriteString(sess.Stderr(), err.Error()+"\n")
		return 2, err
	}
	if opts.Storage != "" && !a.isAdmin(actor) {
		fmt.Fprintln(sess.Stderr(), errBlockAdmin)
		return 1, errBlockAdmin
	}
	if err := rejectPTY(sess, "import"); err != nil {
		_, _ = io.WriteString(sess.Stderr(), err.Error()+"\n")
		return 1, err
	}

	artifactInfo, stream, err := provision.PeekPortableArtifactInfo(transfer.Reader(ctx, sess, transfer.Receive, ""))
	if err != nil {
		wrapped := fmt.Errorf("import: %w", err)
		_, _ = io.WriteString(sess.Stderr(), wrapped.Error()+"\n")
		return 1, wrapped
	}

	unlock := a.lockInstance(artifactInfo.Name)
	defer func() {
		unlock()
		a.syncManagedGatewaysBestEffort()
	}()
	if err := a.authorizeReplacement(sess.Context(), actor, artifactInfo.Name, artifactInfo.CreatedByUser); err != nil {
		wrapped := fmt.Errorf("import: %w", err)
		_, _ = io.WriteString(sess.Stderr(), wrapped.Error()+"\n")
		return 1, wrapped
	}

	reporter := newImportProgressReporter(sess.Stderr(), 350*time.Millisecond)
	var inst model.Instance
	var info provision.PortableArtifactInfo
	if peer != "" {
		opts.MigrationPeer = peer
		if opts.Storage != "" {
			inst, info, err = a.provisioner.ImportInstanceWithOptions(ctx, actor, stream, opts)
		} else {
			inst, info, err = a.provisioner.ImportNativeMetadata(ctx, actor, stream, opts)
		}
		if err == nil && grantStart {
			err = a.store.GrantMigrationStart(sess.Context(), inst, info.MigrationToken, peer, actor.UserLogin)
		}
	} else {
		inst, info, err = a.provisioner.ImportInstanceWithOptions(ctx, actor, stream, opts, reporter.Update)
	}
	reporter.Close(err == nil)
	if err != nil {
		wrapped := fmt.Errorf("import: %w", err)
		_, _ = io.WriteString(sess.Stderr(), wrapped.Error()+"\n")
		return 1, wrapped
	}

	var b strings.Builder
	fmt.Fprintf(&b, "imported: %s\n", inst.Name)
	if info.Name != "" && info.Name != inst.Name {
		fmt.Fprintf(&b, "source-name: %s\n", info.Name)
	}
	fmt.Fprintf(&b, "state: %s\n", inst.State)
	fmt.Fprintf(&b, "rootfs-size: %s\n", format.BinarySize(effectiveInstanceRootFSSizeBytes(inst)))
	fmt.Fprintf(&b, "exported-at: %s\n", info.ExportedAt.Format(time.RFC3339))
	if inst.TailscaleName != "" {
		fmt.Fprintf(&b, "tailscale-name: %s\n", inst.TailscaleName)
	}
	if inst.TailscaleIP != "" {
		fmt.Fprintf(&b, "tailscale-ip: %s\n", inst.TailscaleIP)
	}
	_, _ = io.WriteString(sess, b.String())
	return 0, nil
}

type importProgressReporter struct {
	mu           sync.Mutex
	w            io.Writer
	interval     time.Duration
	current      provision.ImportProgress
	haveProgress bool
	lastLen      int
	rendered     bool
	stopOnce     sync.Once
	stopCh       chan struct{}
	doneCh       chan struct{}
}

func newImportProgressReporter(w io.Writer, interval time.Duration) *importProgressReporter {
	r := &importProgressReporter{
		w:        w,
		interval: interval,
		stopCh:   make(chan struct{}),
		doneCh:   make(chan struct{}),
	}
	go r.loop()
	return r
}

func (r *importProgressReporter) loop() {
	defer close(r.doneCh)
	ticker := time.NewTicker(r.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			r.render(false)
		case <-r.stopCh:
			return
		}
	}
}

func (r *importProgressReporter) Update(progress provision.ImportProgress) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.current = progress
	r.haveProgress = true
	r.mu.Unlock()
}

func (r *importProgressReporter) Close(success bool) {
	if r == nil {
		return
	}
	r.stopOnce.Do(func() {
		close(r.stopCh)
		<-r.doneCh
		if success {
			r.render(true)
			return
		}
		r.endLine()
	})
}

func (r *importProgressReporter) render(final bool) {
	r.mu.Lock()
	if !r.haveProgress {
		r.mu.Unlock()
		return
	}
	line := formatImportProgress(r.current)
	padding := ""
	if diff := r.lastLen - len(line); diff > 0 {
		padding = strings.Repeat(" ", diff)
	}
	r.lastLen = len(line)
	r.rendered = true
	r.mu.Unlock()

	if final {
		_, _ = io.WriteString(r.w, "\r"+line+padding+"\n")
		return
	}
	_, _ = io.WriteString(r.w, "\r"+line+padding)
}

func (r *importProgressReporter) endLine() {
	r.mu.Lock()
	rendered := r.rendered
	r.mu.Unlock()
	if rendered {
		_, _ = io.WriteString(r.w, "\n")
	}
}

func formatImportProgress(progress provision.ImportProgress) string {
	completed := max(progress.CompletedBytes, int64(0))
	total := max(progress.TotalBytes, int64(0))
	percent := int64(100)
	if total > 0 {
		if completed > total {
			completed = total
		}
		percent = (completed * 100) / total
	}
	return fmt.Sprintf(
		"import %s %s / %s (%d%%)",
		progress.Name,
		format.BinarySize(completed),
		format.BinarySize(total),
		percent,
	)
}

type commandHelp struct {
	Command      string `json:"command"`
	Synopsis     string `json:"synopsis"`
	Description  string `json:"description"`
	AdminOnly    bool   `json:"admin_only"`
	Allowed      bool   `json:"allowed"`
	SupportsJSON bool   `json:"supports_json"`
}

func (a *App) cmdHelp(actor model.Actor, topic []string, format outputFormat) (commandResult, error) {
	var b strings.Builder

	fmt.Fprintln(&b, "NAME")
	fmt.Fprintln(&b, "    srv - manage Firecracker microVM instances over SSH")
	fmt.Fprintln(&b)
	fmt.Fprintln(&b, "SYNOPSIS")
	fmt.Fprintln(&b, "    ssh srv [--json] <command> [args...]")
	fmt.Fprintln(&b)
	fmt.Fprintln(&b, "DESCRIPTION")
	fmt.Fprintln(&b, "    Create, inspect, and control isolated microVM instances")
	fmt.Fprintln(&b, "    with automatic Tailscale networking.")
	fmt.Fprintln(&b, "    Use help COMMAND [ACTION] for details or ssh srv -- --json help for discovery.")
	fmt.Fprintln(&b, "    Access labels cover command permissions. Ownership, configuration and VM state still apply.")

	type helpEntry struct {
		synopsis    string
		description string
	}

	groups := []struct {
		header  string
		entries []helpEntry
	}{
		{
			header: "INSTANCE COMMANDS",
			entries: []helpEntry{
				{"help [COMMAND [ACTION]]", "Show command syntax, permissions and JSON support."},
				{"new " + newOptions, "Create a VM (default image: arch). Only admins may use --integration or --storage."},
				{"create " + newOptions, "Alias for new. Only admins may use --integration or --storage."},
				{"placement <name> [new options]", "Check capacity for a new VM without creating it."},
				{"import-placement <name> [new options] --remaining-bytes N [--artifact-owner LOGIN]", "Check import capacity and ownership without importing."},
				{"list [--all]", "List VMs; --all includes Orb workloads."},
				{"orb new <name> [options]", "Create an Orb workload using the new command options except --storage."},
				{"orb list", "List Orb workloads."},
				{"orb bootstrap NAME --expect REQUEST_ID UUID CREATED_AT BACKEND_ID IMAGE", "Send JSON credentials and generation on stdin, never as arguments."},
				{"inspect <name>", "Show instance details and recent events."},
				{"start <name> [--discard-state]", "Resume saved RAM automatically, or discard it and cold-start."},
				{"stop <name> [--save-state | --cache-state]", "Stop a running instance; --save-state must save RAM for one resume, --cache-state saves it only if the host RAM cache has room."},
				{"restart <name>", "Restart an instance."},
				{"policy <name> [--restart always|on-failure|no|startup-only] [--shutdown-timeout DURATION]", "Show or set restart policy. Change timeout only while stopped (1s to 300s)."},
				{"volume list NAME", "List attached and detached volumes, backup slots and backup policies."},
				{"volume create NAME ID [--size] SIZE [--storage POOL] [--fs ext4|xfs] [--backup snapshot|offline|exclude]", "Create and attach a disk (default ext4) on a stopped VM. Only admins can select an LVM pool or backup policy."},
				{"volume attach NAME ID [--device ALIAS [--backup offline|exclude]]", "Reattach a disk while stopped. Block volumes require admin access; --device binds a new ID to a raw disk without formatting it."},
				{"volume policy NAME ID --backup snapshot|offline|exclude|default", "Set a stopped VM's volume backup policy or reset it to the storage default. Raw disks do not support snapshot."},
				{"volume move NAME ID --storage POOL [--confirm-raw-overwrite]", "Move a stopped VM's image to a pool or raw:ALIAS. Raw overwrite requires confirmation. Retry with the same target or use btrfs to cancel while the original image exists. Cancellation cannot undo raw writes."},
				{"volume grow NAME ID --size SIZE", "Grow a stopped VM's LV without a local backup slot. Expand the filesystem inside the guest."},
				{"volume detach NAME ID", "Detach while stopped without releasing the disk. Block volumes require admin access."},
				{"volume backup NAME ID", "Replace the local backup. Stop first except for LVM with online snapshots. Block volumes require admin access."},
				{"volume restore NAME ID", "Restore as an image while stopped. Block volumes require admin access; raw devices are not overwritten."},
				{"volume delete NAME ID --confirm", "Delete the detached image or LV and backup while stopped. Block volumes require admin access; raw disks are only released."},
				{"resize <name> [--cpus N] [--ram SIZE] [--pool NAME | --fixed-memory] [--rootfs-size SIZE]", "Change instance resources (must be stopped)."},
				{"upgrade <name> [--rollback | --finalize]", "Upgrade/rollback a stopped VM; finalize permanently discards its rollback disk, even while running."},
				{"fsck <name>", "Force-check and repair a stopped instance's rootfs."},
				{"disk move NAME --storage POOL|btrfs", "Move a stopped VM's system disk to an LVM pool or back to a Btrfs image."},
				{"disk status NAME", "Inspect cold storage state."},
				{"disk offload NAME", "Move a stopped instance's disk to cold storage (admin required for Orbs)."},
				{"disk hydrate NAME", "Retrieve a stopped instance's disk (admin required for Orbs)."},
				{"disk purge NAME", "Delete the remote copy after hydration (admin required for Orbs)."},
				{"delete <name>", "Delete an instance. Migration cleanup with block volumes requires admin access."},
				{"delete <name> --expect REQUEST_ID UUID CREATED_AT BACKEND_ID IMAGE", "Delete an exact incarnation with a replayable cleanup receipt."},
				{"cleanup-receipt REQUEST_ID | cleanup-receipt --instance UUID", "Read a deletion receipt."},
				{"operation-result REQUEST_ID", "Read an Orb lifecycle result."},
				{"operation-cancel REQUEST_ID NAME OPERATION UUID CREATED_AT BACKEND_ID IMAGE", "Cancel a pending Orb start or stop."},
			},
		},
		{
			header: "BACKUP COMMANDS",
			entries: []helpEntry{
				{"project-template create <name> <id>", "Save an immutable sanitized template of a stopped instance."},
				{"project-template verify NAME ID", "Verify a template against its source."},
				{"project-template identify ID SOURCE_ID", "Check the template's source identity."},
				{"project-template delete <id>", "Delete a project template in your owner namespace."},
				{"backup create <name>", "Back up a normal VM, not an Orb (stop the VM first for safety)."},
				{"backup list <name>", "List backups for a normal VM, not an Orb."},
				{"backup delete <name> <backup-id>", "Delete a backup of a normal VM, not an Orb."},
				{"backup verify-local <name> <backup-id>", "Read and verify all indexed disks in a local backup."},
				{"restore <name> <backup-id> [--storage POOL|btrfs]" + volumeTargetUsage, "Restore a normal VM, preserving its root storage by default. Block volumes and storage targets require admin access. Raw data targets require --confirm-raw-overwrite."},
				{"export <name>", "Export instance as a portable archive to stdout. Managed roots require admin access."},
				{"import [--storage POOL|btrfs] [--pool POOL | --fixed-memory]", "Import a stopped instance. Managed roots require explicit storage (admin)."},
				{"migrate NAME --to HOST [--cold | --pre-copy | --prepare [--sync-interval DURATION]] [--storage POOL|btrfs] [--max-downtime DURATION] [--bandwidth RATE]", "Migrate to a pinned destination. Managed roots require explicit destination storage (admin)."},
				{"migrate status|verify|sync|commit|abort NAME", "Manage pre-copy on this host."},
				{"migrate commit NAME --sparse", "Use the live pack estimate and allow local reboot on failure before release."},
				{"migration return NAME TOKEN [--repair]", "Resolve an unreleased sparse cutover. Direct admin --repair fences an absent return boot without restarting."},
				{"migrate abort NAME --job-id ID", "Retry a pending cleanup from migrate status."},
				{"migration status NAME", "Inspect source migration state."},
				{"migration receipt NAME", "Read the destination import receipt."},
				{"migration prepare NAME TARGET TOKEN [--storage POOL|btrfs] [--pool POOL | --fixed-memory]", "Fence the stopped source for migration."},
				{"migration complete NAME TOKEN", "Complete the migration after verifying the destination."},
				{"migration discard-target NAME TOKEN UUID --confirm-source-not-completed", "Direct destination admin only: destroy a never-started unconfirmed import and its volumes after stopping the coordinator and verifying the source has not completed."},
				{"migration cancel-precopy NAME JOB_ID", "Direct source only: retire a pre-copy after coordinator or login loss. Remote stages remain for cleanup."},
				{"migration abort NAME TOKEN --confirm-destination-destroyed", "Release the source only after destroying every destination copy."},
			},
		},
		{
			header: "INTEGRATION COMMANDS",
			entries: []helpEntry{
				{"integration list", "List all configured integrations."},
				{"integration inspect <name>", "Show integration details."},
				{strings.TrimPrefix(integrationAddUsage(), "usage: "), "Create an HTTP integration."},
				{"integration delete <name>", "Delete an integration."},
				{"integration enable <vm> <name>", "Enable an integration for a VM."},
				{"integration disable <vm> <name>", "Disable an integration for a VM."},
				{"integration list-enabled <vm>", "List integrations enabled for a VM."},
			},
		},
		{
			header: "DIAGNOSTICS",
			entries: []helpEntry{
				{"ha status NAME", "Show the VM's HA binding without querying other hosts."},
				{"logs <name> [serial|firecracker]", "View instance logs."},
				{"logs -f <name> <target>", "Follow logs in real time."},
				{"top [--interval DURATION]", "Watch live CPU, memory, disk, and network usage."},
			},
		},
		{
			header: "ADMIN COMMANDS",
			entries: []helpEntry{
				{"ha status", "Read DRBD inventory across both data hosts and the diskless witness."},
				{"ha operation ID", "Read the local HA operation journal without retrying the request."},
				{"ha plan NAME --to HOST", "Check HA storage and placement on all three nodes without reserving resources."},
				{"ha enable NAME --to HOST --request-id ID", "Provision synchronized DRBD replicas for a stopped VM."},
				{"ha plan NAME --to HOST --pre-copy", "Check a running VM and estimate disk I/O without reserving resources."},
				{"ha enable NAME --to HOST --pre-copy [--sync-interval DURATION] [--max-downtime DURATION] --request-id ID", "Reserve a running VM. Sync manually or schedule live copies without switching owners."},
				{"ha disable NAME --pool local --generation N --pre-copy [--sync-interval DURATION] [--max-downtime DURATION] --request-id ID", "Reserve a running HA owner for local copies using the assigned freeze hook."},
				{"ha abort JOB --round N --request-id ID", "Remove prepared replicas and release reservations. Keep the current source."},
				{"ha sync JOB --round N --request-id ID", "Verify a live copy in either direction. N is the last confirmed round, initially zero."},
				{"ha commit JOB --round N --request-id ID", "Refresh a prepared copy, check downtime, stop, verify, transfer ownership and restart once."},
				{"ha switch NAME --to HOST --generation N --request-id ID", "Release a synchronized VM to its peer, preserving its running or stopped state."},
				{"ha recover NAME --generation N --request-id ID", "Reconcile a stopped HA owner with its standby and witness after reboot."},
				{"ha rejoin --inventory", "List every local HA binding before powering on a fenced host."},
				{"ha rejoin NAME --generation N --request-id ID", "Check an isolated standby. Repeat after opening only this resource's replication paths."},
				{"ha rejoin NAME --generation N --request-id ID --live [--connect]", "Keep the owner running. After isolation, open only this resource's paths and repeat with --connect until owned."},
				{"ha rejoin NAME --generation N --request-id ID --live --stopped [--connect]", "Before connecting, recheck the same reservation after stopping the guest. If already connecting, continue with --live --connect."},
				{"ha takeover NAME --prepare --generation N --request-id ID", "Reserve a standby and report the impact of fencing its owner. No shutdown or promotion."},
				{"ha takeover NAME --cancel ID", "Release the local preparation only. Never powers on a host or clears a fence."},
				{"ha takeover NAME --reconcile ID", "Confirm a completed emergency promotion on this boot without retrying it or starting the VM."},
				{"ha disable NAME --pool local --generation N --request-id ID", "Copy the stopped primary back to local storage and retire its replicas."},
				{"ha purge RESOURCE_ID --generation N --request-id ID", "Verify a fresh local backup and remove retired replicas."},
				{"pool create <name> --size SIZE", "Create a reserved memory pool."},
				{"pool resize <name> --size SIZE", "Resize a memory pool live (shrink requires usage headroom)."},
				{"pool list", "List reserved memory pools."},
				{"pool inspect <name>", "Show memory pool details and member VMs."},
				{"pool delete <name>", "Delete an empty memory pool."},
				{"status", "Show host capacity and allocation summary."},
				{"backup init --store STORE", "Assign or read a persistent store UUID before enabling policies or incremental backups."},
				{"backup schedule [--dry-run]", "Show this backend's backup schedule. --dry-run checks replacement data and previews policy retention."},
				{"backup create NAME --store STORE [--freeze] [--wait]", "Start an offsite backup job. Use --wait to return the result instead of a job ID. --freeze fails without guaranteed guest thaw."},
				{"backup list NAME --store STORE", "List offsite backups and instance UUIDs even if the VM no longer exists."},
				{"backup restore ID NEWNAME --store STORE [--storage POOL|btrfs]" + volumeTargetUsage + " [--wait]", "Restore a new stopped VM. Managed roots require explicit storage. A raw:ALIAS target requires --confirm-raw-overwrite."},
				{"backup verify ID --store STORE [--wait]", "Verify an offsite backup."},
				{"backup restore-test ID --store STORE [--wait]", "Test recovery without creating a VM."},
				{"backup vacuum --store STORE --keep-days N [--dry-run] [--wait]", "Reclaim expired backups. Keep 7 to 365000 days; --dry-run previews changes."},
				{"backup purge --store STORE --instance-id UUID (--dry-run | --confirm) [--wait]", "Preview or permanently delete all offsite generations for one instance UUID, including the last. Local backups are untouched."},
				{"backup status JOB", "Show the current state or result of a recent offsite job on this server."},
				{"backup watch JOB", "Wait for an offsite job and return its result or failure."},
				{"wazuh enable <name>", "Opt a VM in to Wazuh enrollment; VMs are opted out by default."},
				{"wazuh disable <name>", "Opt a VM out of Wazuh enrollment again."},
			},
		},
	}

	var commands []commandHelp
	filter := strings.Join(topic, " ")
	for _, group := range groups {
		first := true
		for _, e := range group.entries {
			cmd, _, _ := strings.Cut(e.synopsis, " ")
			if len(topic) > 2 || len(topic) > 0 && (topic[0] != cmd || !strings.HasPrefix(e.synopsis+" ", filter+" ")) {
				continue
			}
			allowed, _ := a.authorize(actor, cmd)
			admin := group.header == "ADMIN COMMANDS" || adminCommand(cmd) || strings.HasPrefix(e.synopsis, "migration abort ") ||
				strings.HasPrefix(e.synopsis, "migration discard-target ") ||
				strings.HasPrefix(e.synopsis, "migration cancel-precopy ") ||
				strings.HasPrefix(e.synopsis, "disk move ") ||
				strings.HasPrefix(e.synopsis, "volume grow ") || strings.HasPrefix(e.synopsis, "volume policy ") || strings.HasPrefix(e.synopsis, "volume move ")
			_, _, unsupported := maybeUnsupportedJSONCommand(cmd, outputFormatJSON)
			entry := commandHelp{Command: cmd, Synopsis: e.synopsis, Description: e.description, AdminOnly: admin, Allowed: allowed && (!admin || a.isAdmin(actor)), SupportsJSON: !unsupported && !strings.HasPrefix(e.synopsis, "orb bootstrap ")}
			commands = append(commands, entry)
			if format == outputFormatJSON {
				continue
			}
			if first {
				fmt.Fprintf(&b, "\n%s\n\n", group.header)
				first = false
			}
			access := "allowed"
			if !entry.Allowed {
				access = "denied"
			}
			if entry.AdminOnly {
				access += "; admin only"
			}
			if entry.SupportsJSON {
				access += "; --json"
			}
			fmt.Fprintf(&b, "    %s  [%s]\n", e.synopsis, access)
			fmt.Fprintf(&b, "        %s\n", e.description)
		}
	}
	if len(commands) == 0 {
		err := fmt.Errorf("unknown help topic %q; use help [COMMAND [ACTION]]", filter)
		return commandResult{exitCode: 2, stderr: err.Error() + "\n"}, err
	}
	if format == outputFormatJSON {
		return jsonResult(map[string]any{"commands": commands, "admin": a.isAdmin(actor), "scope": "Command permissions only. Ownership, configuration and VM state still apply."})
	}
	if len(topic) > 0 && topic[0] != "new" && topic[0] != "create" && topic[0] != "resize" {
		return commandResult{stdout: b.String()}, nil
	}

	fmt.Fprintln(&b)
	fmt.Fprintln(&b, "GLOBAL OPTIONS")
	fmt.Fprintln(&b)
	fmt.Fprintln(&b, "    --json")
	fmt.Fprintln(&b, "        Return machine-readable JSON for supported non-streaming")
	fmt.Fprintln(&b, "        commands.")

	fmt.Fprintln(&b)
	fmt.Fprintln(&b, "NEW AND RESIZE OPTIONS")
	fmt.Fprintln(&b)
	fmt.Fprintln(&b, "    --image NAME")
	fmt.Fprintln(&b, "        Select a configured image during create (default: arch).")
	fmt.Fprintln(&b, "    --template ID")
	fmt.Fprintln(&b, "        Clone an owner-scoped project template during create.")
	fmt.Fprintln(&b, "    --guest-network tailnet|host|external-only")
	fmt.Fprintln(&b, "        Guest networking of a new VM (default: tailnet).")
	fmt.Fprintln(&b, "        host guests do not join the tailnet and are reached by")
	fmt.Fprintln(&b, "        SSH from the host, by guest IP.")
	fmt.Fprintln(&b, "        external-only guests do not join the tailnet, may only")
	fmt.Fprintln(&b, "        reach the internet through SRV_EXTERNAL_UPLINKS and are")
	fmt.Fprintln(&b, "        reachable only by SSH from the host, by guest IP.")
	fmt.Fprintln(&b, "    --cpus N")
	fmt.Fprintln(&b, "        Number of vCPUs.")
	fmt.Fprintln(&b, "    --ram SIZE")
	fmt.Fprintln(&b, "        Memory (e.g. 512m, 2g).")
	fmt.Fprintln(&b, "    --pool NAME")
	fmt.Fprintln(&b, "        Place a new VM into an existing shared memory pool.")
	fmt.Fprintln(&b, "        Pooled VMs use elastic memory and may have idle guest RAM")
	fmt.Fprintln(&b, "        reclaimed; use fixed mode for databases, JVMs, and caches.")
	fmt.Fprintln(&b, "    --rootfs-size SIZE")
	fmt.Fprintln(&b, "        Root filesystem size (e.g. 4g, 10g).")
	fmt.Fprintln(&b, "    --storage POOL|btrfs")
	fmt.Fprintln(&b, "        Select system disk storage during VM creation (admin only, default: btrfs).")
	fmt.Fprintln(&b, "    --integration NAME")
	fmt.Fprintln(&b, "        Enable an existing integration during create (admin only).")

	return commandResult{stdout: b.String(), exitCode: 0}, nil
}

func parseLogsArgs(args []string) (logsRequest, error) {
	if len(args) < 2 {
		return logsRequest{}, errors.New(logsUsage())
	}

	req := logsRequest{target: logTargetAll}
	for _, arg := range args[1:] {
		switch arg {
		case "-f", "--follow":
			if req.follow {
				return logsRequest{}, fmt.Errorf("%s specified more than once\n%s", arg, logsUsage())
			}
			req.follow = true
		case string(logTargetSerial):
			if req.target != logTargetAll {
				return logsRequest{}, fmt.Errorf("unexpected argument %q\n%s", arg, logsUsage())
			}
			req.target = logTargetSerial
		case string(logTargetFirecracker):
			if req.target != logTargetAll {
				return logsRequest{}, fmt.Errorf("unexpected argument %q\n%s", arg, logsUsage())
			}
			req.target = logTargetFirecracker
		default:
			if strings.HasPrefix(arg, "-") {
				return logsRequest{}, fmt.Errorf("unknown option %q\n%s", arg, logsUsage())
			}
			if req.name != "" {
				return logsRequest{}, fmt.Errorf("unexpected argument %q\n%s", arg, logsUsage())
			}
			req.name = arg
		}
	}

	if req.name == "" {
		return logsRequest{}, errors.New(logsUsage())
	}
	if req.follow && req.target == logTargetAll {
		return logsRequest{}, fmt.Errorf("follow requires an explicit log target\n%s", logsUsage())
	}
	return req, nil
}

func logsUsage() string {
	return "usage: logs [-f|--follow] <name> [serial|firecracker]"
}

func formatLogSection(label, path string) (string, error) {
	var b strings.Builder
	if _, _, err := writeLogSection(logContentWriter(&b, label), label, path); err != nil {
		return "", err
	}
	return b.String(), nil
}

func streamLogOutput(ctx context.Context, w io.Writer, inst model.Instance, target logTarget, keepAlive func() error) error {
	label, path, err := resolveSingleLogTarget(inst, target)
	if err != nil {
		return err
	}
	w = logContentWriter(w, label)

	_, offset, err := writeLogSection(w, label, path)
	if err != nil {
		return err
	}
	return followLogFile(ctx, w, path, offset, keepAlive)
}

func resolveSingleLogTarget(inst model.Instance, target logTarget) (string, string, error) {
	switch target {
	case logTargetSerial:
		return "serial", inst.SerialLogPath, nil
	case logTargetFirecracker:
		return "firecracker", inst.LogPath, nil
	default:
		return "", "", errors.New("follow requires an explicit log target")
	}
}

func writeLogSection(w io.Writer, label, path string) ([]string, int64, error) {
	lines, offset, exists, err := readLastLines(path, defaultLogTailLines)
	if err != nil {
		return nil, 0, err
	}
	if _, err := io.WriteString(w, fmt.Sprintf("%s-log: %s\n", label, path)); err != nil {
		return nil, 0, err
	}
	switch {
	case !exists:
		_, err = io.WriteString(w, "(log file has not been created yet)\n")
	case len(lines) == 0:
		_, err = io.WriteString(w, "(log is empty)\n")
	default:
		for _, line := range lines {
			if _, err = io.WriteString(w, line); err != nil {
				break
			}
		}
	}
	if err != nil {
		return nil, 0, err
	}
	return lines, offset, nil
}

func followLogFile(ctx context.Context, w io.Writer, path string, offset int64, keepAlive func() error) error {
	pollTicker := time.NewTicker(logFollowPollInterval)
	defer pollTicker.Stop()
	keepAliveTicker := time.NewTicker(logFollowKeepAliveInterval)
	defer keepAliveTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-pollTicker.C:
			if err := writeLogUpdates(w, path, &offset); err != nil {
				return err
			}
		case <-keepAliveTicker.C:
			if keepAlive == nil {
				continue
			}
			if err := keepAlive(); err != nil {
				return err
			}
		}
	}
}

func writeLogUpdates(w io.Writer, path string, offset *int64) error {
	file, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			*offset = 0
			return nil
		}
		return err
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		return err
	}
	if *offset > info.Size() {
		*offset = 0
	}
	if _, err := file.Seek(*offset, io.SeekStart); err != nil {
		return err
	}

	written, err := io.Copy(w, file)
	*offset += written
	return err
}

func readLastLines(path string, limit int) ([]string, int64, bool, error) {
	file, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, 0, false, nil
		}
		return nil, 0, false, err
	}
	defer file.Close()

	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 0, 64*1024), maxLogChunkBytes)
	scanner.Split(scanLogChunks)

	lines := make([]string, 0, limit)
	var offset int64
	for scanner.Scan() {
		chunk := scanner.Text()
		offset += int64(len(chunk))
		if len(lines) == limit {
			copy(lines, lines[1:])
			lines[len(lines)-1] = chunk
			continue
		}
		lines = append(lines, chunk)
	}
	if err := scanner.Err(); err != nil {
		return nil, 0, false, err
	}
	return lines, offset, true, nil
}

func scanLogChunks(data []byte, atEOF bool) (advance int, token []byte, err error) {
	if atEOF && len(data) == 0 {
		return 0, nil, nil
	}
	if i := bytes.IndexByte(data, '\n'); i >= 0 {
		return i + 1, data[:i+1], nil
	}
	if len(data) >= maxLogChunkBytes {
		return maxLogChunkBytes, data[:maxLogChunkBytes], nil
	}
	if atEOF {
		return len(data), data, nil
	}
	return 0, nil, nil
}

func logContentWriter(w io.Writer, label string) io.Writer {
	if label == string(logTargetSerial) {
		return &terminalSafeWriter{dst: w}
	}
	return w
}

func (w *terminalSafeWriter) Write(p []byte) (int, error) {
	buf := make([]byte, 0, len(p))
	flush := func() error {
		if len(buf) == 0 {
			return nil
		}
		if _, err := w.dst.Write(buf); err != nil {
			return err
		}
		buf = buf[:0]
		return nil
	}

	for _, b := range p {
		switch w.state {
		case terminalWriterStateText:
			switch {
			case b == 0x1b:
				if err := flush(); err != nil {
					return 0, err
				}
				w.state = terminalWriterStateEscape
			case b < 0x20 || b == 0x7f:
				switch b {
				case '\n', '\r', '\t':
					buf = append(buf, b)
				}
			default:
				buf = append(buf, b)
			}
		case terminalWriterStateEscape:
			switch b {
			case '[':
				w.state = terminalWriterStateCSI
			case ']':
				w.state = terminalWriterStateOSC
			case 'P', 'X', '^', '_':
				w.state = terminalWriterStateEscapeString
			default:
				w.state = terminalWriterStateText
			}
		case terminalWriterStateCSI:
			if b >= 0x40 && b <= 0x7e {
				w.state = terminalWriterStateText
			}
		case terminalWriterStateOSC:
			switch b {
			case 0x07:
				w.state = terminalWriterStateText
			case 0x1b:
				w.state = terminalWriterStateOSCEscape
			}
		case terminalWriterStateOSCEscape:
			if b == '\\' {
				w.state = terminalWriterStateText
			} else if b != 0x1b {
				w.state = terminalWriterStateOSC
			}
		case terminalWriterStateEscapeString:
			if b == 0x1b {
				w.state = terminalWriterStateEscapeStringEscape
			}
		case terminalWriterStateEscapeStringEscape:
			if b == '\\' {
				w.state = terminalWriterStateText
			} else if b != 0x1b {
				w.state = terminalWriterStateEscapeString
			}
		}
	}

	if err := flush(); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (a *App) cmdRestore(ctx context.Context, actor model.Actor, args []string, outFormat outputFormat) (commandResult, error) {
	name, backupID, targets, err := parseRestoreArgs(args)
	if err != nil {
		return commandFailure(2, err)
	}
	if len(targets) > 0 && !a.isAdmin(actor) {
		return commandFailure(1, errors.New("restore with --storage or --volume-storage requires admin access"))
	}

	unlock := a.lockInstance(name)
	defer func() {
		unlock()
		a.syncManagedGatewaysBestEffort()
	}()

	if _, err := a.lookupVisibleInstance(ctx, actor, name); err != nil {
		return missingInstanceResult("restore", name, err)
	}
	if err := a.checkRestoreAccess(actor, name, backupID); err != nil {
		return commandFailure(1, err)
	}

	inst, info, err := a.provisioner.RestoreBackupWithTargets(ctx, name, backupID, targets)
	if err != nil {
		stderr := fmt.Sprintf("restore %s: %v\n", name, err)
		if inst.Name != "" {
			stderr += instanceDebugHints(a.cfg.Hostname, inst)
		}
		return commandResult{stderr: stderr, exitCode: 1}, err
	}

	stdout := fmt.Sprintf(
		"restored: %s\nbackup-id: %s\nstate: %s\nrootfs-size: %s\nbackup-created-at: %s\n",
		inst.Name,
		info.ID,
		inst.State,
		format.BinarySize(effectiveInstanceRootFSSizeBytes(inst)),
		info.CreatedAt.Format(time.RFC3339),
	)
	if outFormat == outputFormatJSON {
		return jsonResult(restoreResponseJSON{Action: "restored", Instance: instanceSummaryPayload(a.cfg, inst, false), Backup: backupPayload(info)})
	}
	return commandResult{stdout: stdout, exitCode: 0}, nil
}

func (a *App) cmdStart(ctx context.Context, actor model.Actor, args []string, outFormat outputFormat, via string) (commandResult, error) {
	var migrationToken string
	if len(args) == 4 && args[2] == "--migration-token" && args[3] != "" {
		migrationToken, args = args[3], args[:2]
	}
	discardState := len(args) > 2 && args[2] == "--discard-state"
	if discardState {
		args = append(args[:2:2], args[3:]...)
	}
	if len(args) != 2 && len(args) != 8 {
		err := errors.New("usage: start <name> [--discard-state]")
		return commandResult{stderr: err.Error() + "\n", exitCode: 2}, err
	}

	unlock := a.lockInstance(args[1])
	defer func() {
		unlock()
		a.syncManagedGatewaysBestEffort()
	}()

	current, err := a.lookupVisibleInstance(ctx, actor, args[1])
	if err != nil {
		return missingInstanceResult("start", args[1], err)
	}
	if migrationToken != "" {
		if err := a.store.ConsumeMigrationStart(ctx, current, migrationToken, via, actor.UserLogin); err != nil {
			return commandFailure(1, err)
		}
	}
	if err := a.beginOrbOperation(ctx, actor, current, "start", args[2:], false); err != nil {
		return cleanupError(err)
	}

	inst, err := a.provisioner.StartWithOptions(ctx, args[1], provision.StartOptions{DiscardState: discardState})
	if err != nil {
		if len(args) == 8 && errors.Is(err, provision.ErrStartRejected) {
			if persistErr := a.store.RejectLifecycleStart(ctx, args[3], actor.UserLogin); persistErr != nil {
				return cleanupError(persistErr)
			}
		}
		stderr := fmt.Sprintf("start %s: %v\n", args[1], err)
		if inst.Name != "" {
			stderr += instanceDebugHints(a.cfg.Hostname, inst)
		}
		return commandResult{stderr: stderr, exitCode: 1}, err
	}
	if err := a.finishOrbOperation(ctx, actor, args[2:]); err != nil {
		return cleanupError(err)
	}
	if outFormat == outputFormatJSON {
		return jsonResult(commandActionJSON{Action: "started", Instance: instanceSummaryPayload(a.cfg, inst, true)})
	}
	return lifecycleReadyResult("started", inst), nil
}

func (a *App) cmdStop(ctx context.Context, actor model.Actor, args []string, outFormat outputFormat) (commandResult, error) {
	saveState := len(args) > 2 && args[2] == "--save-state"
	cacheState := len(args) > 2 && args[2] == "--cache-state"
	resume := len(args) > 2 && args[2] == "--resume-cache-stop"
	if saveState || cacheState || resume {
		args = append(args[:2:2], args[3:]...)
	}
	offload := !saveState && a.cfg.ColdStorageAfterStop && a.cfg.ColdStorageHost != ""
	if len(args) != 2 && len(args) != 8 {
		err := errors.New("usage: stop <name> [--save-state | --cache-state]")
		return commandResult{stderr: err.Error() + "\n", exitCode: 2}, err
	}

	var expectedID string
	if len(args) == 2 && !saveState && !cacheState && !resume && a.cfg.HA != nil {
		visible, err := a.lookupVisibleInstance(ctx, actor, args[1])
		if err != nil {
			return missingInstanceResult("stop", args[1], err)
		}
		expectedID = visible.ID
	}
	unlock := a.acquireWithStop(args[1], true, expectedID)
	defer func() {
		unlock()
		a.syncManagedGatewaysBestEffort()
	}()

	current, err := a.lookupVisibleInstance(ctx, actor, args[1])
	if err != nil {
		return missingInstanceResult("stop", args[1], err)
	}
	if expectedID != "" && current.ID != expectedID {
		return commandFailure(1, errors.New("instance replaced while waiting for stop"))
	}
	if offload {
		// Never turn a cache request into a plain stop on an HA binding.
		binding, err := a.store.HAReservation(ctx, current.Name)
		if err != nil {
			return commandFailure(1, err)
		}
		offload = binding == ""
	}
	var stopID string
	if resume {
		if err := a.checkCacheStopResume(ctx, actor, current, args[2:]); err != nil {
			return cleanupError(err)
		}
		cacheState = true
		stopID = args[3]
	} else {
		pending, err := a.store.HasExecutingOrbCacheStop(ctx, current.Name, current.StartRequestID, current.StartBootID)
		if err != nil {
			return cleanupError(err)
		}
		if pending {
			return cleanupError(errors.New("resume the original cache stop before issuing another stop"))
		}
		bindCacheStop := cacheState && len(args) == 8 && current.StartRequestID != "" && current.StartBootID != "" && current.State != model.StateStopped
		if err := a.beginOrbOperation(ctx, actor, current, "stop", args[2:], bindCacheStop); err != nil {
			return cleanupError(err)
		}
		if bindCacheStop {
			stopID = args[3]
		}
	}

	// Cold offload suppresses RAM capture, not the original request binding.
	inst, err := a.provisioner.StopWithOptions(ctx, args[1], provision.StopOptions{SaveState: saveState, CacheState: cacheState && !offload, CacheStopID: stopID})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			err = fmt.Errorf("instance %q does not exist", args[1])
		}
		return commandResult{stderr: fmt.Sprintf("stop %s: %v\n", args[1], err), exitCode: 1}, err
	}
	// The stop is already persisted. A disconnected dispatcher still needs
	// the terminal receipt to resolve its pending pause on the next request.
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	err = a.finishOrbOperation(finishCtx, actor, args[2:])
	cancel()
	if err != nil {
		return cleanupError(err)
	}
	if offload {
		a.provisioner.OffloadAfterStop(ctx, inst.Name)
	}
	if outFormat == outputFormatJSON {
		return jsonResult(commandActionJSON{Action: "stopped", Instance: instanceSummaryPayload(a.cfg, inst, false)})
	}
	return commandResult{stdout: fmt.Sprintf("stopped: %s\nstate: %s\n", inst.Name, inst.State), exitCode: 0}, nil
}

func (a *App) cmdDisk(ctx context.Context, actor model.Actor, args []string, outFormat outputFormat) (commandResult, error) {
	if len(args) >= 2 && args[1] == "move" {
		if len(args) != 5 || args[3] != "--storage" || !validIntegrationName.MatchString(args[4]) {
			return commandFailure(2, errors.New("usage: disk move NAME --storage POOL|btrfs"))
		}
		if !a.isAdmin(actor) {
			return commandFailure(1, errBlockAdmin)
		}
	} else if len(args) != 3 || (args[1] != "status" && args[1] != "offload" && args[1] != "hydrate" && args[1] != "purge") {
		return commandFailure(2, errors.New("usage: disk <status|offload|hydrate|purge> <name> | disk move NAME --storage POOL|btrfs"))
	}
	// Status is an advisory journal read and must remain available during a
	// transfer. Mutations still serialize with all other instance operations.
	if args[1] != "status" {
		unlock := a.lockInstance(args[2])
		defer unlock()
	}
	inst, err := a.lookupVisibleInstance(ctx, actor, args[2])
	if err != nil {
		return missingInstanceResult("disk", args[2], err)
	}
	if args[1] == "move" {
		if inst.KindName() != model.KindVM || inst.State != model.StateStopped {
			return commandFailure(1, errors.New("disk move requires a stopped VM"))
		}
		moved, err := a.provisioner.MoveRootFS(ctx, inst.Name, args[4])
		if err != nil {
			return commandFailure(1, fmt.Errorf("disk move %s: %w", inst.Name, err))
		}
		storage := moved.RootFSBinding.Storage()
		if outFormat == outputFormatJSON {
			return jsonResult(map[string]string{"name": moved.Name, "rootfs_storage": storage})
		}
		return commandResult{stdout: fmt.Sprintf("disk: %s\nrootfs-storage: %s\n", moved.Name, storage)}, nil
	}
	if inst.RootFSBinding.Managed() && args[1] != "status" && !a.isAdmin(actor) {
		return commandFailure(1, errBlockAdmin)
	}
	// Native Orb mutations normally require expectations. Only an admin may
	// use this explicit recovery path outside the operation protocol.
	if inst.KindName() == model.KindOrb && args[1] != "status" && !a.isAdmin(actor) {
		err := errors.New("explicit disk mutations for native orbs require an admin")
		return commandResult{stderr: err.Error() + "\n", exitCode: 1}, err
	}
	status, err := a.provisioner.ColdDisk(ctx, inst.Name, args[1])
	if err != nil {
		return commandResult{stderr: fmt.Sprintf("disk %s: %v\n", inst.Name, err), exitCode: 1}, err
	}
	if outFormat == outputFormatJSON {
		return jsonResult(status)
	}
	return commandResult{stdout: fmt.Sprintf("disk: %s\nphase: %s\nremote: %t\n", inst.Name, status.Phase, status.Remote)}, nil
}

func (a *App) cmdRestart(ctx context.Context, actor model.Actor, args []string, outFormat outputFormat) (commandResult, error) {
	if len(args) != 2 {
		err := errors.New("usage: restart <name>")
		return commandResult{stderr: err.Error() + "\n", exitCode: 2}, err
	}

	unlock := a.lockInstance(args[1])
	defer func() {
		unlock()
		a.syncManagedGatewaysBestEffort()
	}()

	current, err := a.lookupVisibleInstance(ctx, actor, args[1])
	if err != nil {
		return missingInstanceResult("restart", args[1], err)
	}
	if current.StopRetryIntent() == model.StopStrictSave {
		err := errors.New("finish pending RAM save before restart")
		return commandResult{stderr: err.Error() + "\n", exitCode: 1}, err
	}
	if err := a.store.CheckPreCopyFence(ctx, current.ID); err != nil {
		return commandResult{stderr: err.Error() + "\n", exitCode: 1}, err
	}

	if _, err := a.provisioner.StopWithOptions(ctx, args[1], provision.StopOptions{ForRestart: true}); err != nil && !strings.Contains(err.Error(), "already stopped") {
		if errors.Is(err, sql.ErrNoRows) {
			err = fmt.Errorf("instance %q does not exist", args[1])
		}
		return commandResult{stderr: fmt.Sprintf("restart %s: %v\n", args[1], err), exitCode: 1}, err
	}
	inst, err := a.provisioner.Start(ctx, args[1])
	if err != nil {
		stderr := fmt.Sprintf("restart %s: %v\n", args[1], err)
		if inst.Name != "" {
			stderr += instanceDebugHints(a.cfg.Hostname, inst)
		}
		return commandResult{stderr: stderr, exitCode: 1}, err
	}
	if outFormat == outputFormatJSON {
		return jsonResult(commandActionJSON{Action: "restarted", Instance: instanceSummaryPayload(a.cfg, inst, true)})
	}
	return lifecycleReadyResult("restarted", inst), nil
}

func (a *App) cmdDelete(ctx context.Context, actor model.Actor, args []string, outFormat outputFormat) (commandResult, error) {
	if len(args) > 2 {
		return a.cmdDeleteExpected(ctx, actor, args)
	}
	if len(args) != 2 {
		err := errors.New("usage: delete NAME [--expect REQUEST_ID UUID CREATED_AT BACKEND_ID IMAGE]")
		return commandResult{stderr: err.Error() + "\n", exitCode: 2}, err
	}

	unlock := a.lockInstance(args[1])
	defer func() {
		unlock()
		a.syncManagedGatewaysBestEffort()
	}()

	inst, err := a.lookupVisibleInstance(ctx, actor, args[1])
	if err != nil {
		return missingInstanceResult("delete", args[1], err)
	}
	if err := a.checkDeleteVolumeAccess(ctx, actor, inst); err != nil {
		return commandResult{stderr: err.Error() + "\n", exitCode: 1}, err
	}

	inst, err = a.provisioner.Delete(ctx, args[1])
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			err = fmt.Errorf("instance %q does not exist", args[1])
		}
		return commandResult{stderr: fmt.Sprintf("delete %s: %v\n", args[1], err), exitCode: 1}, err
	}
	if outFormat == outputFormatJSON {
		return jsonResult(commandActionJSON{Action: "deleted", Instance: instanceSummaryPayload(a.cfg, inst, false)})
	}
	return commandResult{stdout: fmt.Sprintf("deleted: %s\nstate: %s\n", inst.Name, inst.State), exitCode: 0}, nil
}

func lifecycleReadyResult(action string, inst model.Instance) commandResult {
	if inst.KindName() == model.KindOrb {
		return commandResult{stdout: fmt.Sprintf("%s: %s\nkind: orb\nstate: %s\n", action, inst.Name, inst.State)}
	}
	if !inst.GuestTailnet() {
		// No tailnet name: reach the guest from the host, e.g. via an SSH jump.
		return commandResult{stdout: fmt.Sprintf("%s: %s\nstate: %s\nguest-network: %s\nguest-ip: %s\n", action, inst.Name, inst.State, inst.GuestNetwork, inst.GuestAddr)}
	}
	stdout := fmt.Sprintf("%s: %s\nstate: %s\ntailscale-name: %s\ntailscale-ip: %s\nconnect: ssh root@%s\n", action, inst.Name, inst.State, inst.TailscaleName, inst.TailscaleIP, inst.Name)
	return commandResult{stdout: stdout, exitCode: 0}
}

func adminCommand(command string) bool {
	return command == "status" || command == "integration" || command == "pool" || command == "wazuh"
}

func (a *App) authorize(actor model.Actor, command string) (bool, string) {
	if adminCommand(command) {
		if !a.isAdmin(actor) {
			return false, fmt.Sprintf("%s is not in SRV_ADMIN_USERS", actor.UserLogin)
		}
		if len(a.cfg.AllowedUsers) == 0 {
			return true, fmt.Sprintf("%s allowed to run %s as admin", actor.UserLogin, command)
		}
		for _, user := range a.cfg.AllowedUsers {
			if strings.EqualFold(user, actor.UserLogin) {
				return true, fmt.Sprintf("%s allowed to run %s as admin", actor.UserLogin, command)
			}
		}
		return false, fmt.Sprintf("%s is not in SRV_ALLOWED_USERS", actor.UserLogin)
	}
	if len(a.cfg.AllowedUsers) == 0 {
		return true, "allowed because SRV_ALLOWED_USERS is empty"
	}
	for _, user := range a.cfg.AllowedUsers {
		if strings.EqualFold(user, actor.UserLogin) {
			return true, fmt.Sprintf("%s allowed to run %s", actor.UserLogin, command)
		}
	}
	return false, fmt.Sprintf("%s is not in SRV_ALLOWED_USERS", actor.UserLogin)
}

func (a *App) isAdmin(actor model.Actor) bool {
	for _, user := range a.cfg.AdminUsers {
		if strings.EqualFold(user, actor.UserLogin) {
			return true
		}
	}
	return false
}

func (a *App) canAccessInstance(actor model.Actor, inst model.Instance) bool {
	if a.isAdmin(actor) {
		return true
	}
	return strings.EqualFold(inst.CreatedByUser, actor.UserLogin)
}

func (a *App) visibleInstances(actor model.Actor, instances []model.Instance) []model.Instance {
	if a.isAdmin(actor) {
		return instances
	}
	visible := make([]model.Instance, 0, len(instances))
	for _, inst := range instances {
		if a.canAccessInstance(actor, inst) {
			visible = append(visible, inst)
		}
	}
	return visible
}

func (a *App) lookupVisibleInstance(ctx context.Context, actor model.Actor, name string) (model.Instance, error) {
	inst, err := a.store.GetInstance(ctx, name)
	if err != nil {
		return model.Instance{}, err
	}
	if !a.canAccessInstance(actor, inst) {
		return model.Instance{}, sql.ErrNoRows
	}
	return inst, nil
}

func trimNodeName(primary, fallback string) string {
	if primary != "" {
		return strings.TrimSuffix(primary, ".")
	}
	return strings.TrimSuffix(fallback, ".")
}

func parseResizeArgs(args []string) (string, provision.CreateOptions, error) {
	name, opts, err := parseSizedInstanceArgs(args, resizeUsage())
	if err != nil {
		return "", provision.CreateOptions{}, err
	}
	if opts == (provision.CreateOptions{}) {
		return "", provision.CreateOptions{}, fmt.Errorf("resize requires at least one of --cpus, --ram, --pool, --fixed-memory, or --rootfs-size\n%s", resizeUsage())
	}
	if opts.FixedMemory && opts.MemoryPoolName != "" {
		return "", provision.CreateOptions{}, errors.New("--pool and --fixed-memory are mutually exclusive")
	}
	return name, opts, nil
}

func parseBackupArgs(args []string) (string, string, string, error) {
	if len(args) < 2 {
		return "", "", "", errors.New(backupUsage())
	}
	switch args[1] {
	case "create", "list":
		if len(args) != 3 {
			return "", "", "", errors.New(backupUsage())
		}
		return args[1], args[2], "", nil
	case "delete", "verify-local":
		if len(args) != 4 {
			return "", "", "", errors.New(backupUsage())
		}
		return args[1], args[2], args[3], nil
	default:
		return "", "", "", fmt.Errorf("unknown backup action %q\n%s", args[1], backupUsage())
	}
}

func parseRestoreArgs(args []string) (string, string, map[string]string, error) {
	if len(args) < 3 || strings.TrimSpace(args[2]) == "" || strings.HasPrefix(args[2], "--") {
		return "", "", nil, errors.New(restoreUsage())
	}
	targets, rest, err := parseVolumeTargets(args[3:], "")
	if err != nil {
		return "", "", nil, err
	}
	if len(rest) == 2 && rest[0] == "--storage" && validIntegrationName.MatchString(rest[1]) {
		if targets == nil {
			targets = make(map[string]string)
		}
		targets["@rootfs"] = rest[1]
	} else if len(rest) != 0 {
		return "", "", nil, errors.New(restoreUsage())
	}
	return args[1], args[2], targets, nil
}

func parseExportArgs(args []string) (string, error) {
	if len(args) != 2 || strings.TrimSpace(args[1]) == "" {
		return "", errors.New(exportUsage())
	}
	return args[1], nil
}

func parseImportArgs(args []string) error {
	_, err := parseImportOptions(args)
	return err
}

func parseSizedInstanceArgs(args []string, usage string) (string, provision.CreateOptions, error) {
	if len(args) < 2 {
		return "", provision.CreateOptions{}, errors.New(usage)
	}

	var (
		name           string
		opts           provision.CreateOptions
		seenCPUs       bool
		seenRAM        bool
		seenPool       bool
		seenRootFSSize bool
	)

	for i := 1; i < len(args); i++ {
		arg := args[i]
		if !strings.HasPrefix(arg, "--") {
			if name != "" {
				return "", provision.CreateOptions{}, fmt.Errorf("unexpected argument %q\n%s", arg, usage)
			}
			name = arg
			continue
		}

		key, value, hasValue := strings.Cut(arg, "=")
		if key == "--fixed-memory" {
			if hasValue {
				return "", provision.CreateOptions{}, fmt.Errorf("%s does not take a value\n%s", key, usage)
			}
			if opts.FixedMemory {
				return "", provision.CreateOptions{}, fmt.Errorf("%s specified more than once\n%s", key, usage)
			}
			opts.FixedMemory = true
			continue
		}
		if !hasValue {
			i++
			if i >= len(args) {
				return "", provision.CreateOptions{}, fmt.Errorf("missing value for %s\n%s", key, usage)
			}
			value = args[i]
		}

		switch key {
		case "--cpus":
			if seenCPUs {
				return "", provision.CreateOptions{}, fmt.Errorf("%s specified more than once\n%s", key, usage)
			}
			seenCPUs = true
			parsed, err := strconv.ParseInt(value, 10, 64)
			if err != nil {
				return "", provision.CreateOptions{}, fmt.Errorf("parse %s: %w\n%s", key, err, usage)
			}
			opts.VCPUCount = parsed
		case "--ram":
			if seenRAM {
				return "", provision.CreateOptions{}, fmt.Errorf("%s specified more than once\n%s", key, usage)
			}
			seenRAM = true
			parsed, err := parseSize(value, mib)
			if err != nil {
				return "", provision.CreateOptions{}, fmt.Errorf("parse %s: %v\n%s", key, err, usage)
			}
			opts.MemoryMiB = bytesToMiBCeil(parsed)
		case "--pool":
			if seenPool {
				return "", provision.CreateOptions{}, fmt.Errorf("%s specified more than once\n%s", key, usage)
			}
			seenPool = true
			opts.MemoryPoolName = strings.TrimSpace(value)
			if opts.MemoryPoolName == "" {
				return "", provision.CreateOptions{}, fmt.Errorf("%s cannot be empty\n%s", key, usage)
			}
		case "--rootfs-size":
			if seenRootFSSize {
				return "", provision.CreateOptions{}, fmt.Errorf("%s specified more than once\n%s", key, usage)
			}
			seenRootFSSize = true
			parsed, err := parseSize(value, mib)
			if err != nil {
				return "", provision.CreateOptions{}, fmt.Errorf("parse %s: %v\n%s", key, err, usage)
			}
			opts.RootFSSizeBytes = parsed
		default:
			return "", provision.CreateOptions{}, fmt.Errorf("unknown option %q\n%s", key, usage)
		}
	}

	if name == "" {
		return "", provision.CreateOptions{}, errors.New(usage)
	}
	return name, opts, nil
}

func exportUsage() string {
	return "usage: export <name>"
}

func importUsage() string {
	return "usage: import [--storage POOL|btrfs] [--pool TARGET_POOL | --fixed-memory]"
}

const newOptions = "<name> [--image NAME] [--template ID] [--cpus N] [--ram SIZE] [--pool NAME] [--rootfs-size SIZE] [--integration NAME] [--guest-network tailnet|host|external-only] [--storage POOL|btrfs]"

func newUsage() string {
	return "usage: new " + newOptions
}

func resizeUsage() string {
	return "usage: resize <name> [--cpus N] [--ram SIZE] [--pool NAME | --fixed-memory] [--rootfs-size SIZE]"
}

func backupUsage() string {
	return "usage: backup <create|list> <name> | backup <delete|verify-local> <name> <backup-id>"
}

func restoreUsage() string {
	return "usage: restore <name> <backup-id> [--storage POOL|btrfs]" + volumeTargetUsage
}

var parseSize = format.ParseSize

func bytesToMiBCeil(sizeBytes int64) int64 {
	return (sizeBytes + mib - 1) / mib
}

func effectiveInstanceVCPUCount(inst model.Instance, cfg config.Config) int64 {
	if inst.VCPUCount > 0 {
		return inst.VCPUCount
	}
	return cfg.VCPUCount
}

func effectiveInstanceMemoryMiB(inst model.Instance, cfg config.Config) int64 {
	if inst.MemoryMiB > 0 {
		return inst.MemoryMiB
	}
	return cfg.MemoryMiB
}

func effectiveInstanceRootFSSizeBytes(inst model.Instance) int64 {
	if inst.RootFSSizeBytes > 0 {
		return inst.RootFSSizeBytes
	}
	info, err := os.Stat(inst.RootFSPath)
	if err != nil {
		return 0
	}
	return info.Size()
}

func formatStatusInstanceSummary(instances statusInstancesJSON) string {
	parts := []string{
		fmt.Sprintf("%d total", instances.Total),
		fmt.Sprintf("%d running", instances.Running),
		fmt.Sprintf("%d stopped", instances.Stopped),
		fmt.Sprintf("%d failed", instances.Failed),
	}
	for _, state := range []string{model.StateDeleting} {
		if count := instances.ByState[state]; count > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", count, state))
		}
	}
	return strings.Join(parts, ", ")
}

func formatStatusUsageLine(unit string, allocated, budget int64, pct int) string {
	switch unit {
	case "vcpu":
		return fmt.Sprintf("%d/%d vCPU [%d%%]", allocated, budget, pct)
	case "bytes":
		return formatStatusByteUsageLine(allocated, budget, pct)
	default:
		return fmt.Sprintf("%d/%d [%d%%]", allocated, budget, pct)
	}
}

func formatStatusResourceLine(resource statusResourceJSON, pct int) string {
	valueLine := formatStatusUsageLine(resource.Unit, resource.Allocated, resource.Budget, pct)
	if note := formatStatusInlineNote(resource); note != "" {
		return valueLine + " - " + note
	}
	return valueLine
}

func formatStatusInlineNote(resource statusResourceJSON) string {
	if resource.Advisory {
		return "overcommit allowed"
	}
	if resource.Reserve > 0 && resource.Unit == "bytes" {
		return format.BinarySize(resource.Reserve) + " host reserve"
	}
	return ""
}

func formatStatusByteUsageLine(allocated, budget int64, pct int) string {
	unit, divisor := statusByteUnit(maxInt64(absInt64(allocated), absInt64(budget)))
	return fmt.Sprintf("%s/%s %s [%d%%]",
		formatStatusUsageNumber(float64(allocated)/divisor),
		formatStatusUsageNumber(float64(budget)/divisor),
		unit,
		pct,
	)
}

func statusByteUnit(sizeBytes int64) (string, float64) {
	for _, unit := range []struct {
		name    string
		divisor float64
	}{
		{"TiB", 1024 * 1024 * 1024 * 1024},
		{"GiB", 1024 * 1024 * 1024},
		{"MiB", 1024 * 1024},
		{"KiB", 1024},
	} {
		if sizeBytes >= int64(unit.divisor) {
			return unit.name, unit.divisor
		}
	}
	return "B", 1
}

func formatStatusUsageNumber(value float64) string {
	return strings.TrimRight(strings.TrimRight(strconv.FormatFloat(value, 'f', 2, 64), "0"), ".")
}

func absInt64(value int64) int64 {
	if value < 0 {
		return -value
	}
	return value
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

func formatStatusLoadBar(width, logicalCores int, load float64) string {
	total := int64(logicalCores) * 100
	if total <= 0 {
		total = 100
	}
	return formatStatusBar(width, int64(math.Round(load*100)), total)
}

func formatStatusBar(width int, used, total int64) string {
	bar := format.BarWide(width, used, total)
	bar = strings.TrimPrefix(bar, "[")
	bar = strings.TrimSuffix(bar, "]")
	return bar
}

func missingInstanceResult(command, name string, err error) (commandResult, error) {
	if errors.Is(err, sql.ErrNoRows) {
		err = fmt.Errorf("instance %q does not exist", name)
	}
	return commandResult{stderr: fmt.Sprintf("%s %s: %v\n", command, name, err), exitCode: 1}, err
}

func inspectDebugHint(inst model.Instance) string {
	if inst.State == model.StateAwaitingGuest {
		return "guest readiness is unconfirmed; check the serial log, then retry start to verify the existing guest"
	}
	if inst.State == model.StateAwaitingTailnet {
		return "tailnet readiness is unconfirmed; check the serial log, then retry start to verify the existing guest"
	}
	if inst.State == model.StateFailed || inst.LastError != "" {
		return "boot and runtime failures usually show up first in the serial log, then in the Firecracker log"
	}
	return ""
}

func instanceDebugHints(hostname string, inst model.Instance) string {
	return fmt.Sprintf("inspect: ssh %s inspect %s\nlogs-serial: ssh %s logs %s serial\nlogs-firecracker: ssh %s logs %s firecracker\n", hostname, inst.Name, hostname, inst.Name, hostname, inst.Name)
}

func formatLogOutput(inst model.Instance, target logTarget) (string, error) {
	sections := make([]string, 0, 2)
	if target == logTargetAll || target == logTargetSerial {
		section, err := formatLogSection("serial", inst.SerialLogPath)
		if err != nil {
			return "", err
		}
		sections = append(sections, section)
	}
	if target == logTargetAll || target == logTargetFirecracker {
		section, err := formatLogSection("firecracker", inst.LogPath)
		if err != nil {
			return "", err
		}
		sections = append(sections, section)
	}
	return strings.Join(sections, "\n"), nil
}

func ensureHostSigner(path string) (ssh.Signer, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	if _, err := os.Stat(path); err == nil {
		key, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read host key: %w", err)
		}
		return ssh.ParsePrivateKey(key)
	}

	_, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate host key: %w", err)
	}
	pkcs8, err := x509.MarshalPKCS8PrivateKey(privateKey)
	if err != nil {
		return nil, fmt.Errorf("marshal host key: %w", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8})
	if err := os.WriteFile(path, pemBytes, 0o600); err != nil {
		return nil, fmt.Errorf("write host key: %w", err)
	}
	return ssh.ParsePrivateKey(pemBytes)
}

// enableWazuhMonitoring enrolls opted-in ready tailnet guests with the Wazuh
// manager when SRV_WAZUH_API_URL is set (see wazuh.ConfigFromEnv). The controller
// reaches each guest over the tailnet with Tailscale SSH, so the tailnet
// policy must let this node's tags SSH as root to guests without check mode.
func (a *App) enableWazuhMonitoring(ctx context.Context) error {
	if !wazuh.Configured(os.Getenv) {
		return nil
	}
	cfg, err := wazuh.ConfigFromEnv(os.Getenv)
	if err != nil {
		return err
	}
	coordinator, err := cfg.Coordinator()
	if err != nil {
		return err
	}
	a.provisioner.SetWazuhMonitoring(ctx, provision.WazuhMonitoring{
		Coordinator: coordinator,
		AssetPrefix: cfg.AssetPrefix,
		OpenGuest: func(ctx context.Context, addr, hostKey string) (wazuh.Guest, io.Closer, error) {
			client, err := wazuh.DialGuest(ctx, a.tailscale.Dial, addr, hostKey, nil)
			if err != nil {
				return nil, nil, err
			}
			return wazuh.CommandGuest{Run: wazuh.SSHRunner(client)}, client, nil
		},
	})
	a.log.Info("wazuh monitoring enabled", "manager", cfg.ManagerAddress, "state", cfg.StatePath)
	return nil
}
