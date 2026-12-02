package service

import (
	"bytes"
	"context"
	"database/sql"
	"debug/elf"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"srv/internal/config"
	"srv/internal/model"
	"srv/internal/provision"
	"srv/internal/store"
	"srv/internal/vmrunner"
)

const maxNanosBinary = 64 << 20
const maxNanosConfigBytes = 256 << 10
const nanosSizeFlags = "[--cpus N] [--ram SIZE] [--pool NAME | --fixed-memory]"
const nanosDeployUsage = "deploy APP [--port PORT] [--health-path PATH] " + nanosSizeFlags + " [--data-size SIZE] [--env KEY=VALUE ...] < binary"

var nanosAppName = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
var nanosConfigName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`)
var nanosEnvName = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]{0,63}$`)

func nanosReleaseOptions(args []string, active store.NanosRelease, shape *provision.CreateOptions, dataSize *int64) (store.NanosRelease, error) {
	next := store.NanosRelease{Port: active.Port, HealthPath: active.HealthPath, Env: make(map[string]string), Files: active.Files}
	maps.Copy(next.Env, active.Env)
	sizeArgs := []string{"resize", "app"}
	seenData := false
	if next.HealthPath == "" {
		next.HealthPath = "/healthz"
	}
	for len(args) != 0 {
		if args[0] == "--fixed-memory" {
			sizeArgs = append(sizeArgs, args[0])
			args = args[1:]
			continue
		}
		if len(args) < 2 {
			return next, fmt.Errorf("missing value for %q", args[0])
		}
		switch args[0] {
		case "--port":
			var err error
			next.Port, err = strconv.Atoi(args[1])
			if err != nil {
				return next, errors.New("--port must be an integer between 1 and 65535")
			}
		case "--health-path":
			next.HealthPath = args[1]
		case "--cpus", "--ram", "--pool":
			sizeArgs = append(sizeArgs, args[0], args[1])
		case "--data-size":
			if seenData {
				return next, errors.New("--data-size specified more than once")
			}
			seenData = true
			size, err := parseSize(args[1], mib)
			if err != nil || size < 64*mib || size > 64<<30 || size%mib != 0 {
				return next, errors.New("--data-size must be a whole number of MiB between 64 MiB and 64 GiB")
			}
			if (active.ID != "" || *dataSize != 0) && size != *dataSize {
				return next, errors.New("--data-size is set on the first deploy and cannot be changed")
			}
			*dataSize = size
		case "--env":
			key, value, ok := strings.Cut(args[1], "=")
			if !ok || !nanosEnvName.MatchString(key) || key == "RADAR_KEY" || len(value) > 4096 || strings.ContainsRune(value, 0) || !utf8.ValidString(value) {
				return next, errors.New("--env requires an application KEY=VALUE (value at most 4096 UTF-8 bytes, no NUL; RADAR_KEY is reserved by OPS)")
			}
			next.Env[key] = value
		default:
			return next, fmt.Errorf("unknown deploy option %q", args[0])
		}
		args = args[2:]
	}
	if next.Port < 1 || next.Port > 65535 {
		return next, errors.New("--port is required on the first deploy and must be between 1 and 65535")
	}
	if !strings.HasPrefix(next.HealthPath, "/") || strings.ContainsAny(next.HealthPath, "?#\r\n") || len(next.HealthPath) > 1024 {
		return next, errors.New("--health-path must be an absolute HTTP path without a query or fragment")
	}
	if len(next.Env) > 64 {
		return next, errors.New("at most 64 app environment variables are supported")
	}
	if len(sizeArgs) > 2 {
		opts, err := parseNanosSize(sizeArgs, "usage: "+nanosDeployUsage)
		if err != nil {
			return next, err
		}
		if opts.VCPUCount > 0 {
			shape.VCPUCount = opts.VCPUCount
		}
		if opts.MemoryMiB > 0 {
			shape.MemoryMiB = opts.MemoryMiB
		}
		if opts.MemoryPoolName != "" || opts.FixedMemory {
			shape.MemoryPoolName = opts.MemoryPoolName
			shape.FixedMemory = opts.FixedMemory
		}
	}
	return next, nil
}

func parseNanosSize(args []string, usage string) (provision.CreateOptions, error) {
	if len(args) < 3 {
		return provision.CreateOptions{}, errors.New(usage)
	}
	for i := 2; i < len(args); {
		if args[i] == "--fixed-memory" {
			i++
			continue
		}
		if i+1 == len(args) || (args[i] != "--cpus" && args[i] != "--ram" && args[i] != "--pool") || strings.HasPrefix(args[i+1], "--") {
			return provision.CreateOptions{}, errors.New(usage)
		}
		if args[i] == "--cpus" {
			if n, err := strconv.ParseInt(args[i+1], 10, 64); err != nil || n < 1 {
				return provision.CreateOptions{}, errors.New("--cpus must be a positive integer")
			}
		}
		i += 2
	}
	_, opts, err := parseSizedInstanceArgs(args, usage)
	if err == nil && opts.FixedMemory && opts.MemoryPoolName != "" {
		return provision.CreateOptions{}, errors.New("--pool and --fixed-memory are mutually exclusive")
	}
	if err == nil && opts.MemoryMiB < 0 {
		return provision.CreateOptions{}, errors.New("--ram is too large")
	}
	return opts, err
}

// Stage files in app metadata so a failed deploy or a restart does not lose
// them. Only successful activation consumes the overrides.
func (a *App) putNanosConfig(ctx context.Context, args []string, src io.Reader) error {
	if a.cfg.NanosDeployPort == 0 || runtime.GOARCH != "amd64" {
		return errors.New("Nanos deployment is not enabled on this backend")
	}
	if len(args) != 5 || args[1] != "config" || args[2] != "put" || !nanosAppName.MatchString(args[3]) || !nanosConfigName.MatchString(args[4]) {
		return errors.New("usage: app config put APP FILE < config (FILE must be a basename)")
	}
	name, file := args[3], args[4]
	var content bytes.Buffer
	if err := readNanosUpload(ctx, &content, src, maxNanosConfigBytes); err != nil {
		return err
	}
	if content.Len() > maxNanosConfigBytes {
		return errors.New("app config file exceeds 256 KiB")
	}
	if !a.nanosMu.TryLock() {
		return errors.New("another Nanos release operation is in progress; retry shortly")
	}
	defer a.nanosMu.Unlock()
	app, err := a.store.NanosApp(ctx, name)
	if errors.Is(err, sql.ErrNoRows) {
		app.Name = name
	} else if err != nil {
		return err
	}
	if app.ConfigUploads == nil {
		app.ConfigUploads = make(map[string][]byte)
	}
	app.ConfigUploads[file] = content.Bytes()
	if _, err := nanosConfigFiles(app); err != nil {
		return err
	}
	return a.store.SaveNanosApp(ctx, app)
}

func nanosConfigFiles(app store.NanosApp) (map[string][]byte, error) {
	if len(app.ConfigUploads) == 0 {
		return app.Active.Files, nil
	}
	files := make(map[string][]byte)
	maps.Copy(files, app.Active.Files)
	maps.Copy(files, app.ConfigUploads)
	size := 0
	for _, data := range files {
		size += len(data)
	}
	if len(files) > 32 || size > maxNanosConfigBytes {
		return nil, errors.New("app config is limited to 32 files and 256 KiB total")
	}
	return files, nil
}

func (a *App) showNanosConfig(ctx context.Context, args []string) (commandResult, error) {
	if len(args) != 4 || !nanosAppName.MatchString(args[3]) {
		return commandResult{}, errors.New("usage: app config show APP")
	}
	app, err := a.store.NanosApp(ctx, args[3])
	if errors.Is(err, sql.ErrNoRows) {
		return commandResult{}, fmt.Errorf("app %q does not exist", args[3])
	}
	if err != nil {
		return commandResult{}, err
	}
	return jsonResult(struct {
		App         string            `json:"app"`
		Release     string            `json:"release,omitempty"`
		Env         map[string]string `json:"env,omitempty"`
		Files       []string          `json:"files,omitempty"`
		StagedFiles []string          `json:"staged_files,omitempty"`
	}{app.Name, app.Active.ID, app.Active.Env, slices.Sorted(maps.Keys(app.Active.Files)), slices.Sorted(maps.Keys(app.ConfigUploads))})
}

func (a *App) cmdNanosApp(ctx context.Context, args []string) (commandResult, error) {
	const usage = "usage: app list | app inspect APP | app start APP | app stop APP | app resize APP " + nanosSizeFlags
	if len(args) == 2 && args[1] == "list" {
		apps, err := a.store.ListNanosApps(ctx)
		if err != nil {
			return commandResult{}, err
		}
		names := make([]string, 0, len(apps))
		for _, app := range apps {
			if app.Active.ID != "" {
				names = append(names, app.Name)
			}
		}
		slices.Sort(names)
		return jsonResult(names)
	}
	if len(args) < 3 || !nanosAppName.MatchString(args[2]) {
		return commandResult{}, errors.New(usage)
	}
	action, name := args[1], args[2]
	var opts provision.CreateOptions
	switch action {
	case "resize":
		var err error
		opts, err = parseNanosSize(args[1:], usage)
		if err != nil {
			return commandResult{}, err
		}
	case "inspect", "start", "stop":
		if len(args) != 3 {
			return commandResult{}, errors.New(usage)
		}
	default:
		return commandResult{}, errors.New(usage)
	}
	if action != "inspect" {
		if !a.nanosMu.TryLock() {
			return commandResult{}, errors.New("another Nanos release operation is in progress; retry shortly")
		}
		defer a.nanosMu.Unlock()
	}
	app, err := a.store.NanosApp(ctx, name)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && app.Active.ID == "") {
		return commandResult{}, fmt.Errorf("app %q has no active release", name)
	}
	if err != nil {
		return commandResult{}, err
	}
	if action != "inspect" {
		unlock := a.lockInstance(app.Active.Name)
		defer unlock()
	}
	inst, err := a.nanosReleaseInstance(ctx, app.Active)
	if err != nil {
		return commandResult{}, err
	}
	switch action {
	case "start":
		inst, err = a.provisioner.Start(ctx, inst.Name)
	case "stop":
		if err := a.store.ClearNanosRestore(ctx, inst.ID); err != nil {
			return commandResult{}, err
		}
		inst, err = a.provisioner.Stop(ctx, inst.Name)
	case "resize":
		inst, err = a.provisioner.Resize(ctx, inst.Name, opts)
	}
	if err != nil {
		return commandResult{}, err
	}
	a.nanosProxyMu.Lock()
	var appURL string
	if proxy := a.nanosProxies[name]; proxy != nil && proxy.closing == nil {
		appURL = proxy.url
	}
	a.nanosProxyMu.Unlock()
	return jsonResult(struct {
		App      string              `json:"app"`
		URL      string              `json:"url,omitempty"`
		Release  string              `json:"release"`
		Previous string              `json:"previous_release,omitempty"`
		DataSize int64               `json:"data_size_bytes,omitempty"`
		VM       instanceSummaryJSON `json:"vm"`
	}{name, appURL, app.Active.ID, app.Previous.ID, app.DataSize, instanceSummaryPayload(a.cfg, inst, false)})
}

// The release lock serializes deploy, rollback and retirement, not HTTP reads.
func (a *App) changeNanosRelease(ctx context.Context, actor model.Actor, args []string, src io.Reader) (string, error) {
	if a.cfg.NanosDeployPort == 0 || runtime.GOARCH != "amd64" {
		return "", errors.New("Nanos deployment is not enabled on this backend")
	}
	if len(args) < 2 || !nanosAppName.MatchString(args[1]) || (args[0] == "rollback" && len(args) != 2) {
		return "", errors.New("usage: " + nanosDeployUsage + " | rollback APP")
	}
	if !a.nanosMu.TryLock() {
		return "", errors.New("another Nanos release operation is in progress; retry shortly")
	}
	defer a.nanosMu.Unlock()
	app, err := a.store.NanosApp(ctx, args[1])
	if errors.Is(err, sql.ErrNoRows) {
		app.Name = args[1]
	} else if err != nil {
		return "", err
	}
	var shape provision.CreateOptions
	var poolID string
	if app.Active.ID != "" {
		active, err := a.nanosReleaseInstance(ctx, app.Active)
		if err != nil {
			return "", err
		}
		shape.VCPUCount, shape.MemoryMiB = effectiveInstanceVCPUCount(active, a.cfg), effectiveInstanceMemoryMiB(active, a.cfg)
		poolID = active.MemoryPoolID
		if active.UsesMemoryPool() {
			pool, err := a.store.GetMemoryPoolByID(ctx, poolID)
			if err != nil {
				return "", err
			}
			shape.MemoryPoolName = pool.Name
		} else {
			shape.FixedMemory = true
		}
	}
	var next store.NanosRelease
	if args[0] == "rollback" {
		next = app.Previous
		if next.ID == "" {
			return "", errors.New("no previous release to roll back to")
		}
	} else {
		next, err = nanosReleaseOptions(args[2:], app.Active, &shape, &app.DataSize)
		if err != nil {
			return "", err
		}
		next.Files, err = nanosConfigFiles(app)
		if err != nil {
			return "", err
		}
		next.Name = "nanos-" + uuid.NewString()
	}
	if err := a.retireNanosReleases(ctx, &app); err != nil {
		return "", fmt.Errorf("retire prior Nanos releases: %w", err)
	}
	if args[0] == "deploy" {
		app.Pending = next.Name
		if err := a.store.SaveNanosApp(ctx, app); err != nil {
			return "", err
		}
	}
	// A failed candidate stays non-routable. Retry cleanup in the background
	// if the caller disconnected or a VM/network helper was unavailable.
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		current, err := a.store.NanosApp(cleanup, app.Name)
		if err == nil {
			err = a.retireNanosReleases(cleanup, &current)
		}
		if err != nil {
			a.log.Warn("retire Nanos releases", "app", app.Name, "err", err)
		}
	}()
	dataApp := ""
	if app.DataSize != 0 {
		dataApp = app.Name
	}
	var disk string
	if args[0] == "deploy" {
		disk, err = a.packageNanosRelease(ctx, app, next, src)
		if err != nil {
			return "", err
		}
		if dataApp != "" && !app.DataInitialized {
			app.DataInitialized = true
			if err := a.store.SaveNanosApp(ctx, app); err != nil {
				return "", err
			}
		}
	}
	if dataApp != "" && app.Active.ID != "" {
		if err := a.stopNanosWriter(ctx, app); err != nil {
			return "", err
		}
	}
	inst, err := func() (model.Instance, error) {
		unlock := a.lockInstance(next.Name)
		defer unlock()
		if args[0] == "rollback" {
			previous, err := a.nanosReleaseInstance(ctx, next)
			if err != nil {
				return model.Instance{}, err
			}
			if shape.VCPUCount != effectiveInstanceVCPUCount(previous, a.cfg) || shape.MemoryMiB != effectiveInstanceMemoryMiB(previous, a.cfg) || poolID != previous.MemoryPoolID {
				if _, err := a.provisioner.Resize(ctx, next.Name, shape); err != nil {
					return model.Instance{}, err
				}
			}
			return a.provisioner.Start(ctx, next.Name)
		}
		inst, err := a.provisioner.CreateNanosRelease(ctx, next.Name, actor, config.Image{
			Kernel: a.cfg.NanosDeployKernel, RootFS: disk, NanosReadyPort: next.Port,
		}, shape, dataApp)
		return inst, errors.Join(err, os.RemoveAll(a.nanosStage(next.Name)))
	}()
	if err != nil {
		return "", err
	}
	next.ID = inst.ID
	appURL, err := a.activateNanosRelease(ctx, app, next, provision.NanosEndpoint)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s\nRelease: %s\n", appURL, inst.ID), nil
}

// Record restart intent before stopping the active writer. Failed or
// interrupted switches keep the old route; reconciliation can then start it
// after retiring the candidate. An explicitly stopped app has no such intent.
func (a *App) stopNanosWriter(ctx context.Context, app store.NanosApp) error {
	unlock := a.lockInstance(app.Active.Name)
	defer unlock()
	inst, err := a.nanosReleaseInstance(ctx, app.Active)
	if err != nil {
		return err
	}
	if inst.State == model.StateStopped && inst.FirecrackerPID == 0 {
		return nil
	}
	if inst.State == model.StateReady || inst.State == model.StateProvisioning || inst.State == model.StateAwaitingGuest {
		if err := a.store.SaveNanosRestore(ctx, inst.ID, app.Name); err != nil {
			return err
		}
	}
	_, err = a.provisioner.Stop(ctx, inst.Name)
	return err
}

type nanosEndpoint func(model.Instance) (string, func(context.Context, string, string) (net.Conn, error), error)

func (a *App) activateNanosRelease(ctx context.Context, app store.NanosApp, next store.NanosRelease, endpoint nanosEndpoint) (string, error) {
	appURL, err := a.ensureNanosProxy(ctx, &app)
	if err != nil {
		return "", err
	}
	unlock := a.lockInstance(next.Name)
	defer unlock()
	inst, err := a.nanosReleaseInstance(ctx, next)
	if err != nil {
		return "", err
	}
	if inst.State != model.StateReady {
		return "", fmt.Errorf("candidate release is not ready: %s", inst.State)
	}
	addr, dial, err := endpoint(inst)
	if err != nil {
		return "", err
	}
	probeCtx, cancel := context.WithTimeout(ctx, a.cfg.GuestReadyTimeout)
	defer cancel()
	if err := waitNanosHTTP(probeCtx, addr, next.HealthPath, dial); err != nil {
		return "", err
	}
	if app.Pending == next.Name {
		app.Pending = app.Previous.Name
		app.ConfigUploads = nil
	}
	app.Previous, app.Active = app.Active, next
	return appURL, a.store.SaveNanosApp(ctx, app)
}

type nanosDial func(context.Context, string, string) (net.Conn, error)

func nanosTransport(dial nanosDial) *http.Transport {
	return &http.Transport{DialContext: dial, DisableKeepAlives: true, ResponseHeaderTimeout: 5 * time.Second}
}

func waitNanosHTTP(ctx context.Context, addr, path string, dial nanosDial) error {
	endpoint := (&url.URL{Scheme: "http", Host: addr, Path: path}).String()
	transport := nanosTransport(dial)
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return err
		}
		// RoundTrip deliberately never follows a redirect from the candidate.
		if response, requestErr := transport.RoundTrip(req); requestErr != nil {
			err = requestErr
		} else {
			_ = response.Body.Close()
			if response.StatusCode >= 200 && response.StatusCode < 300 {
				return nil
			}
			err = fmt.Errorf("HTTP status %d", response.StatusCode)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("Nanos health check %s: %w", path, errors.Join(err, ctx.Err()))
		case <-time.After(time.Second):
		}
	}
}

func (a *App) nanosReleaseInstance(ctx context.Context, release store.NanosRelease) (model.Instance, error) {
	inst, err := a.store.GetInstance(ctx, release.Name)
	if err == nil && (inst.Image != "nanos-release" || (release.ID != "" && inst.ID != release.ID)) {
		return model.Instance{}, errors.New("Nanos release instance changed")
	}
	return inst, err
}

func (a *App) retireNanosReleases(ctx context.Context, app *store.NanosApp) error {
	if app.Pending != "" {
		if err := os.RemoveAll(a.nanosStage(app.Pending)); err != nil {
			return err
		}
		if err := a.retireNanosInstance(ctx, store.NanosRelease{Name: app.Pending}, true); err != nil {
			return err
		}
		app.Pending = ""
		if err := a.store.SaveNanosApp(ctx, *app); err != nil {
			return err
		}
	}
	return a.retireNanosInstance(ctx, app.Previous, false)
}

func (a *App) retireNanosInstance(ctx context.Context, release store.NanosRelease, remove bool) error {
	if release.Name == "" {
		return nil
	}
	unlock := a.lockInstance(release.Name)
	defer unlock()
	inst, err := a.nanosReleaseInstance(ctx, release)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && inst.State == model.StateDeleted) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := a.store.ClearNanosRestore(ctx, inst.ID); err != nil {
		return err
	}
	if remove {
		_, err = a.provisioner.Delete(ctx, inst.Name)
	} else if inst.State != model.StateStopped || inst.FirecrackerPID != 0 {
		_, err = a.provisioner.Stop(ctx, inst.Name)
	}
	return err
}

func (a *App) reconcileNanosApps(ctx context.Context) {
	lease, err := a.beginCommand()
	if err != nil {
		return
	}
	defer lease.Release()
	if !a.nanosMu.TryLock() {
		return
	}
	defer a.nanosMu.Unlock()
	apps, err := a.store.ListNanosApps(ctx)
	if err != nil {
		a.log.Warn("list Nanos apps", "err", err)
		return
	}
	for _, app := range apps {
		attempt, cancel := context.WithTimeout(ctx, 30*time.Second)
		err := a.retireNanosReleases(attempt, &app)
		cancel()
		if err != nil && ctx.Err() == nil {
			a.log.Warn("retire Nanos releases", "app", app.Name, "err", err)
		}
		if app.Active.ID != "" && a.cfg.NanosDeployPort != 0 {
			if _, err := a.ensureNanosProxy(ctx, &app); err != nil && ctx.Err() == nil {
				a.log.Warn("restore Nanos proxy", "app", app.Name, "err", err)
			}
		}
	}
}

// Only called before commands are served. Once a runtime check records
// stopped, startup can no longer distinguish it from an explicit stop.
func (a *App) admitNanosStartupRestores(ctx context.Context) error {
	apps, err := a.store.ListNanosApps(ctx)
	if err != nil {
		return err
	}
	for _, app := range apps {
		if app.Active.ID == "" {
			continue
		}
		inst, err := a.store.GetInstance(ctx, app.Active.Name)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		if inst.ID != app.Active.ID || inst.Image != "nanos-release" {
			continue
		}
		switch inst.State {
		case model.StateReady, model.StateProvisioning, model.StateAwaitingGuest:
			if err := a.store.SaveNanosRestore(ctx, inst.ID, app.Name); err != nil {
				return err
			}
		}
	}
	return nil
}

// Called under the release and instance locks. Do not recreate intent that
// an explicit stop cleared after startup admission.
func (a *App) restoreNanosAtStartup(ctx context.Context, candidate model.Instance) error {
	inst, err := a.store.GetInstance(ctx, candidate.Name)
	if err != nil || inst.ID != candidate.ID {
		return err
	}
	if _, err := a.store.NanosRestoreApp(ctx, inst.ID); errors.Is(err, sql.ErrNoRows) {
		return nil
	} else if err != nil {
		return err
	}
	return a.resumeNanosRestore(ctx, inst)
}

// Called under the instance lock, so a stop cannot clear intent concurrently.
func (a *App) reconcileNanosInstance(ctx context.Context, candidate model.Instance) error {
	appName, err := a.store.NanosRestoreApp(ctx, candidate.ID)
	if errors.Is(err, sql.ErrNoRows) {
		_, err = a.provisioner.ReconcileInstance(ctx, candidate.Name)
		return err
	}
	if err != nil {
		return err
	}
	// Serialize with release switches without waiting in reverse lock order.
	if !a.nanosMu.TryLock() {
		return nil
	}
	defer a.nanosMu.Unlock()
	app, err := a.store.NanosApp(ctx, appName)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && app.Active.ID != candidate.ID) {
		return a.store.ClearNanosRestore(ctx, candidate.ID)
	}
	if err != nil {
		return err
	}
	inst, err := a.store.GetInstance(ctx, candidate.Name)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && inst.ID != candidate.ID) {
		return a.store.ClearNanosRestore(ctx, candidate.ID)
	}
	if err != nil {
		return err
	}
	return a.resumeNanosRestore(ctx, inst)
}

func (a *App) resumeNanosRestore(ctx context.Context, inst model.Instance) error {
	if inst.State != model.StateDeleting && inst.State != model.StateDeleted {
		if err := a.provisioner.RetryNanosStartupRestore(ctx, inst); err != nil {
			return err
		}
	}
	return a.store.ClearNanosRestore(ctx, inst.ID)
}

func (a *App) nanosStage(name string) string {
	return filepath.Join(a.cfg.StateDir(), "nanos-builds", name)
}

func readNanosUpload(ctx context.Context, dst io.Writer, src io.Reader, limit int64) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	stop := func() bool { return true }
	if closer, ok := src.(io.Closer); ok {
		stop = context.AfterFunc(ctx, func() { _ = closer.Close() })
	}
	_, err := io.Copy(dst, io.LimitReader(src, limit+1))
	stop()
	return errors.Join(err, ctx.Err())
}

func (a *App) packageNanosRelease(ctx context.Context, app store.NanosApp, release store.NanosRelease, src io.Reader) (string, error) {
	stage := a.nanosStage(release.Name)
	if err := os.MkdirAll(stage, 0o700); err != nil {
		return "", err
	}
	binary := filepath.Join(stage, "app")
	f, err := os.OpenFile(binary, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o700)
	if err != nil {
		return "", err
	}
	if err := errors.Join(readNanosUpload(ctx, f, src, maxNanosBinary), f.Close()); err != nil {
		return "", err
	}
	info, err := os.Stat(binary)
	if err != nil {
		return "", err
	}
	if info.Size() > maxNanosBinary {
		return "", errors.New("deploy binary exceeds 64 MiB")
	}
	if err := validateNanosBinary(binary); err != nil {
		return "", err
	}
	buildCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	out := filepath.Join(stage, "image")
	args := []string{out, binary}
	if len(release.Env) != 0 || len(release.Files) != 0 || app.DataSize != 0 {
		// OPS resolves these relative paths alongside its config and uses the
		// same paths in the guest. Never accept an OPS config from the caller.
		cfg := struct {
			Env                 map[string]string            `json:",omitempty"`
			Files               []string                     `json:",omitempty"`
			Dirs                []string                     `json:",omitempty"`
			ManifestPassthrough map[string]map[string]string `json:",omitempty"`
		}{Env: release.Env}
		if app.DataSize != 0 {
			// OPS rewrites unknown Mounts labels to 9p attachment IDs. We
			// attach a virtio block disk, so compile the TFS label directly.
			cfg.ManifestPassthrough = map[string]map[string]string{"mounts": {"srvdata": "/data"}}
			cfg.Dirs = []string{"data"}
			if err := os.Mkdir(filepath.Join(stage, "data"), 0o700); err != nil {
				return "", err
			}
		}
		if len(release.Files) != 0 {
			if err := os.MkdirAll(filepath.Join(stage, "etc/app"), 0o700); err != nil {
				return "", err
			}
			for _, name := range slices.Sorted(maps.Keys(release.Files)) {
				path := "etc/app/" + name
				if err := os.WriteFile(filepath.Join(stage, path), release.Files[name], 0o600); err != nil {
					return "", err
				}
				cfg.Files = append(cfg.Files, path)
			}
		}
		data, err := json.Marshal(cfg)
		if err != nil {
			return "", err
		}
		path := filepath.Join(stage, "ops.json")
		if err := os.WriteFile(path, data, 0o600); err != nil {
			return "", err
		}
		args = append(args, path)
	}
	var initializeData bool
	if app.DataSize != 0 {
		info, err := os.Lstat(vmrunner.NanosDataPath(a.cfg.InstancesDir(), app.Name))
		if errors.Is(err, os.ErrNotExist) && !app.DataInitialized && app.Active.ID == "" {
			initializeData = true
			args = append(args, strconv.FormatInt(app.DataSize, 10))
		} else if err != nil {
			return "", fmt.Errorf("open Nanos app data: %w", err)
		} else if !info.Mode().IsRegular() || info.Size() != app.DataSize {
			return "", errors.New("Nanos app data has an unexpected type or size")
		}
	}
	cmd := exec.CommandContext(buildCtx, a.cfg.NanosDeployBuilder, args...)
	cmd.Dir = stage
	cmd.Env = []string{"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=" + stage, "TMPDIR=" + stage}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("package Nanos release (check configured builder): %w", errors.Join(err, buildCtx.Err()))
	}
	packaged, err := os.ReadFile(filepath.Join(out, "kernel.img"))
	if err != nil {
		return "", err
	}
	installed, err := os.ReadFile(a.cfg.NanosDeployKernel)
	if err != nil {
		return "", err
	}
	if !bytes.Equal(packaged, installed) {
		return "", errors.New("Nanos builder kernel does not match the installed boot kernel")
	}
	if initializeData {
		if err := publishNanosData(filepath.Join(out, "data.img"), vmrunner.NanosDataPath(a.cfg.InstancesDir(), app.Name), app.DataSize); err != nil {
			return "", err
		}
	}
	return filepath.Join(out, "rootfs.img"), nil
}

func publishNanosData(source, path string, size int64) error {
	info, err := os.Lstat(source)
	if err != nil || !info.Mode().IsRegular() || info.Size() != size {
		return fmt.Errorf("builder did not produce a regular %d-byte Nanos data image: %v", size, err)
	}
	f, err := os.OpenFile(source, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	if err := errors.Join(f.Chmod(0o660), f.Sync(), f.Close()); err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	// Publish without replacing anything, including after an interrupted deploy.
	if err := os.Link(source, path); err != nil {
		return fmt.Errorf("publish Nanos data: %w", err)
	}
	for _, p := range []string{dir, filepath.Dir(dir), filepath.Dir(filepath.Dir(dir))} {
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		if err := errors.Join(f.Sync(), f.Close()); err != nil {
			return err
		}
	}
	return nil
}

func validateNanosBinary(path string) error {
	// Read only the ELF program headers: debug/elf is not hardened against
	// hostile section tables. The uploader never runs on the host.
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	invalid := errors.New("deploy requires a static Linux amd64 ELF executable (build Go with CGO_ENABLED=0 GOOS=linux GOARCH=amd64)")
	var header [64]byte
	le := binary.LittleEndian
	if _, err := io.ReadFull(f, header[:]); err != nil || string(header[:7]) != "\x7fELF\x02\x01\x01" ||
		le.Uint16(header[16:]) != uint16(elf.ET_EXEC) || le.Uint16(header[18:]) != uint16(elf.EM_X86_64) || le.Uint16(header[54:]) != 56 {
		return invalid
	}
	offset, count := le.Uint64(header[32:]), uint64(le.Uint16(header[56:]))
	if offset < 64 || offset > maxNanosBinary || count == 0 || count == 0xffff || offset+56*count > maxNanosBinary {
		return invalid
	}
	var ph [56]byte
	load := false
	for i := uint64(0); i < count; i++ {
		if _, err := f.ReadAt(ph[:], int64(offset+56*i)); err != nil {
			return invalid
		}
		switch elf.ProgType(le.Uint32(ph[:])) {
		case elf.PT_INTERP, elf.PT_DYNAMIC:
			return invalid
		case elf.PT_LOAD:
			load = true
		}
	}
	if !load {
		return invalid
	}
	return nil
}

func (a *App) proxyNanosApp(w http.ResponseWriter, r *http.Request, name string, endpoint nanosEndpoint) {
	release, err := a.store.NanosActiveRelease(r.Context(), name)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && release.ID == "") {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, "app unavailable", http.StatusServiceUnavailable)
		return
	}
	inst, err := a.nanosReleaseInstance(r.Context(), release)
	if err != nil || inst.State != model.StateReady {
		http.Error(w, "release unavailable", http.StatusServiceUnavailable)
		return
	}
	addr, dial, err := endpoint(inst)
	if err != nil {
		http.Error(w, "release unavailable", http.StatusServiceUnavailable)
		return
	}
	proxy := &httputil.ReverseProxy{
		Transport: nanosTransport(dial),
		Rewrite: func(req *httputil.ProxyRequest) {
			req.SetURL(&url.URL{Scheme: "http", Host: addr})
			req.SetXForwarded()
			req.Out.Header.Del("X-Forwarded-Prefix")
		},
	}
	proxy.ServeHTTP(w, r)
}
