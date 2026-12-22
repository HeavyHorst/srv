package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"os/user"
	"path/filepath"
	"strconv"
	"syscall"

	"srv/internal/coldstore"
	"srv/internal/config"
	"srv/internal/format"
	"srv/internal/vmrunner"
)

func main() {
	var (
		socketPath        string
		clientGroup       string
		instancesDir      string
		kernelPath        string
		initrdPath        string
		imagesDir         string
		firecrackerBinary string
		jailerBinary      string
		jailerBaseDir     string
		jailerUser        string
		jailerGroup       string
		vmPIDsMax         int64
		cgroupRoot        string
		drainOnly         bool
		cold              coldstore.Config
		migrationStore    string
		ramCacheSize      string
	)

	defaultDataDir := getenv("SRV_DATA_DIR", "/var/lib/srv")
	haFile := flag.String("ha-file", os.Getenv("SRV_HA_FILE"), "trusted HA topology file")
	haHost := flag.String("ha-host", getenv("SRV_HOSTNAME", "srv"), "local HA node name")
	flag.StringVar(&socketPath, "socket", getenv("SRV_VM_RUNNER_SOCKET", vmrunner.DefaultSocketPath), "unix socket path for the Firecracker runner helper")
	flag.StringVar(&clientGroup, "client-group", getenv("SRV_VM_RUNNER_CLIENT_GROUP", "srv"), "group allowed to connect to the VM runner socket")
	flag.StringVar(&instancesDir, "instances-dir", filepath.Join(defaultDataDir, "instances"), "base directory containing per-instance runtime artifacts")
	flag.StringVar(&kernelPath, "base-kernel", getenv("SRV_BASE_KERNEL", ""), "path to the Firecracker kernel image")
	flag.StringVar(&initrdPath, "base-initrd", getenv("SRV_BASE_INITRD", ""), "path to the optional initrd image")
	flag.StringVar(&imagesDir, "images-dir", getenv("SRV_IMAGES_DIR", filepath.Join(defaultDataDir, "images")), "administrator-managed directory containing allowed boot artifacts")
	flag.StringVar(&firecrackerBinary, "firecracker-bin", getenv("SRV_FIRECRACKER_BIN", "/usr/bin/firecracker"), "firecracker binary path")
	flag.StringVar(&jailerBinary, "jailer-bin", getenv("SRV_JAILER_BIN", "/usr/bin/jailer"), "path to the Firecracker jailer binary")
	flag.StringVar(&jailerBaseDir, "jailer-base-dir", getenv("SRV_JAILER_BASE_DIR", filepath.Join(defaultDataDir, "jailer")), "base directory where Firecracker jailer workspaces are created")
	flag.StringVar(&jailerUser, "jailer-user", getenv("SRV_JAILER_USER", "srv-vm"), "user that the jailer drops the Firecracker process to")
	flag.StringVar(&jailerGroup, "jailer-group", getenv("SRV_JAILER_GROUP", "srv"), "group that the jailer drops the Firecracker process to")
	flag.Int64Var(&vmPIDsMax, "vm-pids-max", getenvInt64("SRV_VM_PIDS_MAX", 512), "maximum tasks allowed in each VM cgroup")
	flag.StringVar(&cgroupRoot, "cgroup-root", getenv("SRV_VM_RUNNER_CGROUP_ROOT", ""), "absolute cgroup v2 root that contains runner-managed VM cgroups")
	flag.BoolVar(&drainOnly, "drain-only", false, "ask the running helper to drain VMs in its mount namespace and exit")
	flag.StringVar(&cold.Host, "cold-storage-host", os.Getenv("SRV_COLD_STORAGE_HOST"), "optional trusted SSH cold-storage destination")
	flag.StringVar(&cold.IdentityFile, "cold-storage-key", os.Getenv("SRV_COLD_STORAGE_KEY"), "root-owned SSH private-key path")
	flag.StringVar(&cold.KnownHostsFile, "cold-storage-known-hosts", os.Getenv("SRV_COLD_STORAGE_KNOWN_HOSTS"), "root-owned pinned SSH known-hosts path")
	flag.DurationVar(&cold.Timeout, "cold-storage-timeout", coldstore.DefaultTimeout, "maximum time for one cold-storage operation, including checksum verification")
	flag.StringVar(&migrationStore, "migration-store", os.Getenv("SRV_MIGRATION_STORE"), "root-owned Btrfs directory for trusted-frontend native migration bases and staging; enables native migration")
	flag.StringVar(&ramCacheSize, "ram-cache-size", os.Getenv("SRV_RAM_CACHE_SIZE"), "host limit for RAM saved by cache stops, such as 64G; empty or zero saves none")
	flag.Parse()

	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	if drainOnly {
		ctx, cancel := context.WithTimeout(context.Background(), vmrunner.DrainClientTimeout)
		defer cancel()
		if err := vmrunner.NewClient(socketPath).Drain(ctx); err != nil {
			logger.Error("drain running vms", "err", err)
			os.Exit(1)
		}
		return
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var topology *config.HA
	if *haFile != "" {
		var err error
		topology, err = config.LoadRunnerHA(*haFile, *haHost)
		if err != nil {
			logger.Error("invalid HA topology", "err", err)
			os.Exit(2)
		}
		if topology.Witness.Name == *haHost {
			s := vmrunner.NewServer(logger, vmrunner.ServerConfig{HA: topology, HAHost: *haHost, JailerBaseDir: jailerBaseDir})
			if err := s.ServeHAWitness(ctx, socketPath, clientGroup); err != nil {
				logger.Error("HA witness helper", "err", err)
				os.Exit(1)
			}
			return
		}
	}
	uid, gid, err := resolveProcessIdentity(jailerUser, jailerGroup)
	if err != nil {
		logger.Error("resolve jailer identity", "err", err)
		os.Exit(2)
	}

	ramCacheBytes, err := format.ParseOptionalSize(ramCacheSize, 1)
	if err != nil {
		logger.Error("invalid RAM cache size", "err", err)
		os.Exit(2)
	}
	cfg := vmrunner.ServerConfig{
		HA: topology, HAHost: *haHost,
		FirecrackerBinary: firecrackerBinary,
		JailerBinary:      jailerBinary,
		JailerBaseDir:     jailerBaseDir,
		JailerUID:         uid,
		JailerGID:         gid,
		InstancesDir:      instancesDir,
		KernelPath:        kernelPath,
		InitrdPath:        initrdPath,
		ImagesDir:         imagesDir,
		VMPIDsMax:         vmPIDsMax,
		CgroupRoot:        cgroupRoot,
		ColdStorage:       cold,
		MigrationStoreDir: migrationStore,
		RAMCacheBytes:     ramCacheBytes,
	}
	if err := cfg.Validate(); err != nil {
		logger.Error("invalid vm runner config", "err", err)
		os.Exit(2)
	}
	server := vmrunner.NewServer(logger, cfg)

	if err := server.ServeUnix(ctx, socketPath, clientGroup); err != nil {
		logger.Error("vm runner exited", "err", err)
		os.Exit(1)
	}
}

func getenv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func getenvInt64(key string, fallback int64) int64 {
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	parsed, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return fallback
	}
	return parsed
}

func resolveProcessIdentity(username, groupName string) (int, int, error) {
	userEntry, err := user.Lookup(username)
	if err != nil {
		return 0, 0, fmt.Errorf("lookup jailer user %q: %w", username, err)
	}
	uid, err := strconv.Atoi(userEntry.Uid)
	if err != nil {
		return 0, 0, fmt.Errorf("parse uid for jailer user %q: %w", username, err)
	}
	groupEntry, err := user.LookupGroup(groupName)
	if err != nil {
		return 0, 0, fmt.Errorf("lookup jailer group %q: %w", groupName, err)
	}
	gid, err := strconv.Atoi(groupEntry.Gid)
	if err != nil {
		return 0, 0, fmt.Errorf("parse gid for jailer group %q: %w", groupName, err)
	}
	return uid, gid, nil
}
