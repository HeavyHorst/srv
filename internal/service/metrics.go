package service

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"srv/internal/model"
)

func (a *App) runMetrics(ctx context.Context) error {
	addr := strings.TrimSpace(a.cfg.MetricsAddr)
	if addr == "" || ctx.Err() != nil {
		return nil
	}
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen for Prometheus scrapes: %w", err)
	}
	server := &http.Server{
		Handler: a.metricsHandler(), ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout: 10 * time.Second, IdleTimeout: 30 * time.Second,
		BaseContext: func(net.Listener) context.Context { return ctx },
	}
	stop := context.AfterFunc(ctx, func() { _ = server.Close() })
	defer stop()
	if err := server.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func (a *App) metricsHandler() http.Handler {
	mux := http.NewServeMux()
	busy := make(chan struct{}, 1)
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, r *http.Request) {
		select {
		case busy <- struct{}{}:
			defer func() { <-busy }()
		default:
			http.Error(w, "scrape in progress", http.StatusServiceUnavailable)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
		defer cancel()
		metrics, err := a.collectMetrics(ctx)
		if err != nil {
			http.Error(w, "metrics unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		for _, name := range slices.Sorted(maps.Keys(metrics)) {
			kind := "gauge"
			if strings.HasSuffix(name, "_total") {
				kind = "counter"
			}
			fmt.Fprintf(w, "# TYPE srv_%s %s\n", name, kind)
			for _, sample := range metrics[name] {
				fmt.Fprintf(w, "srv_%s%s\n", name, sample)
			}
		}
	})
	return mux
}

// Prometheus text format requires all samples of a family to be contiguous.
type metricFamilies map[string][]string

func (m metricFamilies) add(name, labels string, value any) {
	if b, ok := value.(bool); ok {
		value = 0
		if b {
			value = 1
		}
	}
	if labels != "" {
		labels = "{" + labels + "}"
	}
	m[name] = append(m[name], fmt.Sprintf("%s %v", labels, value))
}

var metricEscape = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)

func (a *App) collectMetrics(ctx context.Context) (metricFamilies, error) {
	instances, err := a.store.ListInstances(ctx, false)
	if err != nil {
		return nil, err
	}
	restarts, err := a.store.RestartCounts(ctx)
	if err != nil {
		return nil, err
	}
	jobs, oldest, err := a.store.MigrationSnapshotStats(ctx)
	if err != nil {
		return nil, err
	}
	metrics := metricFamilies{}
	a.poolMonitor.collect(metrics, time.Now())
	a.migrationMetrics.collect(metrics, jobs, oldest)
	metrics.btrfs(a.cfg.DataDirAbs())
	perVM := make([]metricFamilies, len(instances))
	var group errgroup.Group
	group.SetLimit(8)
	var ha sync.WaitGroup
	if a.cfg.HA != nil {
		ha.Go(func() {
			maps.Copy(metrics, a.haMetrics(ctx, instances))
		})
	}
	for i, inst := range instances {
		if ctx.Err() != nil {
			break
		}
		group.Go(func() error {
			perVM[i] = a.vmMetrics(ctx, inst, restarts[inst.ID])
			return nil
		})
	}
	group.Wait()
	ha.Wait()
	for _, vm := range perVM {
		for name, samples := range vm {
			metrics[name] = append(metrics[name], samples...)
		}
	}
	return metrics, ctx.Err()
}

func (a *App) vmMetrics(ctx context.Context, inst model.Instance, restarts int64) metricFamilies {
	m := metricFamilies{}
	labels := `vm="` + metricEscape.Replace(inst.Name) + `"`
	m.add("vm_state", labels+`,state="`+metricEscape.Replace(inst.State)+`"`, 1)
	m.add("vm_unexpected_restarts_total", labels, restarts)
	m.add("vm_vcpus", labels, effectiveInstanceVCPUCount(inst, a.cfg))
	m.add("vm_memory_configured_bytes", labels, effectiveInstanceMemoryMiB(inst, a.cfg)*mib)
	if inst.FirecrackerPID <= 0 {
		return m
	}
	if rx, tx, ok := readInterfaceByteCounters(inst.TapDevice); ok {
		// Host TAP transmit is guest receive, as in srv top.
		m.add("vm_network_receive_bytes_total", labels, tx)
		m.add("vm_network_transmit_bytes_total", labels, rx)
	}
	m.diskIO(labels, inst)
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	live, err := a.provisioner.ReadInstanceMetrics(ctx, inst.Name)
	if err != nil {
		m.add("vm_runner_metrics_up", labels, 0)
		return m
	}
	m.add("vm_runner_metrics_up", labels, 1)
	m.add("vm_cpu_seconds_total", labels, float64(live.CPUUsageUsec)/1e6)
	m.add("vm_memory_current_bytes", labels, live.MemoryCurrentBytes)
	if live.MemoryLimitBytes > 0 {
		m.add("vm_memory_limit_bytes", labels, live.MemoryLimitBytes)
	}
	return m
}
