package config

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"srv/internal/identity"
	"srv/internal/transfer"
)

const (
	defaultDataDir             = "/var/lib/srv"
	defaultHostname            = "srv"
	defaultListenAddr          = ":22"
	defaultNetHelperSocket     = "/run/srv/net-helper.sock"
	defaultVMRunnerSocket      = "/run/srv-vm-runner/vm-runner.sock"
	defaultFirecrackerBin      = "/usr/bin/firecracker"
	defaultVMNetworkCIDR       = "172.28.0.0/16"
	defaultZenBaseURL          = "https://opencode.ai/zen"
	defaultZenGatewayPort      = 11434
	defaultDeepSeekBaseURL     = "https://api.deepseek.com"
	defaultDeepSeekGatewayPort = 11436
	defaultIntegrationPort     = 11435
	defaultAmpConnectPort      = 3128
	defaultGuestAuthExpiry     = 15 * time.Minute
	defaultGuestReadyTimout    = 2 * time.Minute
	MaxVCPUCount               = 32
	MinMemoryMiB               = 128
)

type Config struct {
	DataDir                string
	Hostname               string
	ListenAddr             string
	MetricsAddr            string
	TailscalePort          int
	TailscaleAuthKey       string
	TailscaleClientID      string
	TailscaleClientSecret  string
	TailscaleControlURL    string
	TailscaleAPIBaseURL    string
	TailscaleAdvertiseTags []string
	Tailnet                string
	AllowedUsers           []string
	AdminUsers             []string
	TrustedFrontends       []string
	MigrationHostsFile     string
	MigrationSources       []string
	HA                     *HA
	HAPreCopyAdmission     string
	Transfers              transfer.Limits
	ProviderNodes          identity.Providers

	BaseKernelPath           string
	BaseInitrdPath           string
	BaseRootFSPath           string
	Images                   map[string]Image
	NetHelperSocketPath      string
	VMRunnerSocketPath       string
	FirecrackerBinary        string
	OutboundInterface        string
	ExternalUplinks          []string
	ExternalDenyCIDRs        []string
	VMNetworkCIDR            string
	VMDNSServers             []string
	VCPUCount                int64
	MemoryMiB                int64
	GuestAuthExpiry          time.Duration
	GuestReadyTimeout        time.Duration
	GuestAuthTags            []string
	GuestUserAuthTags        map[string]string
	GuestTailscaleControlURL string
	GuestTailscaleAuthOnce   bool
	ExtraKernelArgs          string
	ZenAPIKey                string
	ZenBaseURL               string
	ZenGatewayPort           int
	DeepSeekAPIKey           string
	DeepSeekBaseURL          string
	DeepSeekGatewayPort      int
	IntegrationGatewayPort   int
	AmpConnectGatewayPort    int

	ColdStorageHost      string
	ColdStorageAfterStop bool
	ColdStorageRetention time.Duration

	LogLevel string

	dataDirAbs string
}

type Image struct {
	Kernel string `json:"kernel"`
	Initrd string `json:"initrd,omitempty"`
	RootFS string `json:"rootfs"`
}

var imageName = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)

func (c Config) ResolveImage(name string) (Image, error) {
	if name == "" {
		name = "arch"
	}
	if image, ok := c.Images[name]; ok {
		return image, nil
	}
	if name == "arch" {
		return Image{Kernel: c.BaseKernelPath, Initrd: c.BaseInitrdPath, RootFS: c.BaseRootFSPath}, nil
	}
	return Image{}, fmt.Errorf("unknown image %q; configure it in SRV_IMAGES_FILE", name)
}

func Load() (Config, error) {
	var cfg Config
	haFile := flag.String("ha-file", os.Getenv("SRV_HA_FILE"), "JSON file describing the fixed HA data pair and witness")
	flag.StringVar(&cfg.HAPreCopyAdmission, "ha-precopy-admission", getenv("SRV_HA_PRECOPY_ADMISSION", "both"), "allow new HA pre-copy jobs: both, enable, disable or none")
	providerNodes := flag.String("provider-nodes", os.Getenv("SRV_PROVIDER_NODES"), "JSON object mapping stable Tailscale node IDs to service owner names")
	imagesFile := flag.String("images-file", os.Getenv("SRV_IMAGES_FILE"), "JSON file mapping image names to kernel, initrd and rootfs paths")

	flag.StringVar(&cfg.DataDir, "data-dir", getenv("SRV_DATA_DIR", defaultDataDir), "service state directory (except on a witness, must be a btrfs subvolume root; requires btrfs-progs and user_subvol_rm_allowed)")
	flag.StringVar(&cfg.Hostname, "hostname", getenv("SRV_HOSTNAME", defaultHostname), "tailscale hostname for the control plane")
	flag.StringVar(&cfg.ListenAddr, "listen-addr", getenv("SRV_LISTEN_ADDR", defaultListenAddr), "tailnet TCP listen address for the SSH API")
	flag.StringVar(&cfg.MetricsAddr, "metrics-addr", getenv("SRV_METRICS_ADDR", ""), "Prometheus listen address (disabled when empty)")
	flag.IntVar(&cfg.TailscalePort, "tailscale-port", getenvInt("SRV_TAILSCALE_PORT", 0), "UDP port for the embedded Tailscale node (0 selects automatically)")
	flag.StringVar(&cfg.TailscaleAuthKey, "tailscale-auth-key", os.Getenv("TS_AUTHKEY"), "tailscale auth key for the control-plane node")
	flag.StringVar(&cfg.TailscaleClientID, "tailscale-client-id", getenv("TS_CLIENT_ID", os.Getenv("TS_API_CLIENT_ID")), "tailscale OAuth client id")
	flag.StringVar(&cfg.TailscaleClientSecret, "tailscale-client-secret", getenv("TS_CLIENT_SECRET", os.Getenv("TS_API_CLIENT_SECRET")), "tailscale OAuth client secret")
	flag.StringVar(&cfg.TailscaleControlURL, "tailscale-control-url", os.Getenv("TS_CONTROL_URL"), "alternate tailscale coordination server")
	flag.StringVar(&cfg.TailscaleAPIBaseURL, "tailscale-api-base-url", getenv("TS_API_BASE_URL", getenv("TS_BASE_URL", "https://api.tailscale.com")), "tailscale control API base URL")
	flag.StringVar(&cfg.Tailnet, "tailnet", os.Getenv("TS_TAILNET"), "tailnet name used for API operations")
	allowedUsers := flag.String("allowed-users", getenv("SRV_ALLOWED_USERS", ""), "comma separated tailscale user logins allowed to invoke commands")
	adminUsers := flag.String("admin-users", getenv("SRV_ADMIN_USERS", ""), "comma separated tailscale user logins allowed to view and manage every instance")
	trustedFrontends := flag.String("trusted-frontends", getenv("SRV_TRUSTED_FRONTENDS", ""), "comma separated stable Tailscale node IDs allowed to forward user identities")
	flag.StringVar(&cfg.MigrationHostsFile, "migration-hosts-file", os.Getenv("SRV_MIGRATION_HOSTS_FILE"), "JSON file of pinned migration destinations")
	migrationSources := flag.String("migration-sources", os.Getenv("SRV_MIGRATION_SOURCES"), "comma separated stable Tailscale node IDs trusted for incoming migrations")
	advertiseTags := flag.String("advertise-tags", getenv("SRV_ADVERTISE_TAGS", ""), "comma separated tailscale tags to advertise for the control-plane node")

	flag.StringVar(&cfg.BaseKernelPath, "base-kernel", getenv("SRV_BASE_KERNEL", ""), "path to the Firecracker kernel image")
	flag.StringVar(&cfg.BaseInitrdPath, "base-initrd", getenv("SRV_BASE_INITRD", ""), "path to the optional initrd image")
	flag.StringVar(&cfg.BaseRootFSPath, "base-rootfs", getenv("SRV_BASE_ROOTFS", ""), "path to the base rootfs image stored on the same btrfs filesystem as the SRV_DATA_DIR subvolume")
	flag.StringVar(&cfg.NetHelperSocketPath, "net-helper-socket", getenv("SRV_NET_HELPER_SOCKET", defaultNetHelperSocket), "unix socket used to reach the privileged network helper")
	flag.StringVar(&cfg.VMRunnerSocketPath, "vm-runner-socket", getenv("SRV_VM_RUNNER_SOCKET", defaultVMRunnerSocket), "unix socket used to reach the Firecracker runner helper")
	flag.StringVar(&cfg.FirecrackerBinary, "firecracker-bin", getenv("SRV_FIRECRACKER_BIN", defaultFirecrackerBin), "firecracker binary path")
	flag.StringVar(&cfg.OutboundInterface, "outbound-interface", getenv("SRV_OUTBOUND_IFACE", ""), "host network interface used for VM NAT")
	externalUplinks := flag.String("external-uplinks", getenv("SRV_EXTERNAL_UPLINKS", ""), "comma separated host interfaces through which external-only guests may forward; empty disables external-only guests")
	externalDeny := flag.String("external-deny-cidrs", getenv("SRV_EXTERNAL_DENY_CIDRS", ""), "comma separated IPv4 CIDRs external-only guests must not reach, in addition to private, special-purpose and VM ranges")
	flag.StringVar(&cfg.VMNetworkCIDR, "vm-network-cidr", getenv("SRV_VM_NETWORK_CIDR", defaultVMNetworkCIDR), "IPv4 network reserved for VM /30 allocations")
	vmDNS := flag.String("vm-dns", getenv("SRV_VM_DNS", "1.1.1.1,1.0.0.1"), "comma separated guest nameservers")
	guestTags := flag.String("guest-auth-tags", getenv("SRV_GUEST_AUTH_TAGS", ""), "comma separated tags applied to one-off guest auth keys")
	guestUserTags := flag.String("guest-user-auth-tags", getenv("SRV_GUEST_USER_AUTH_TAGS", ""), "comma separated tailscale-login=tag mappings that replace the default guest auth tags")
	guestExpiry := flag.String("guest-auth-expiry", getenv("SRV_GUEST_AUTH_EXPIRY", defaultGuestAuthExpiry.String()), "one-off guest auth key TTL")
	guestReadyTimeout := flag.String("guest-ready-timeout", getenv("SRV_GUEST_READY_TIMEOUT", defaultGuestReadyTimout.String()), "time to wait for a guest to join the tailnet")
	flag.StringVar(&cfg.GuestTailscaleControlURL, "guest-tailscale-control-url", getenv("SRV_GUEST_TAILSCALE_CONTROL_URL", os.Getenv("TS_CONTROL_URL")), "optional alternate control URL injected into the guest bootstrap contract")
	flag.StringVar(&cfg.ExtraKernelArgs, "extra-kernel-args", getenv("SRV_EXTRA_KERNEL_ARGS", ""), "additional kernel arguments appended to the guest boot line")
	flag.StringVar(&cfg.ZenAPIKey, "zen-api-key", getenv("SRV_ZEN_API_KEY", ""), "optional OpenCode Zen API key used by the host-side guest gateway")
	flag.StringVar(&cfg.ZenBaseURL, "zen-base-url", getenv("SRV_ZEN_BASE_URL", defaultZenBaseURL), "base URL for the upstream OpenCode Zen API")
	flag.IntVar(&cfg.ZenGatewayPort, "zen-gateway-port", getenvInt("SRV_ZEN_GATEWAY_PORT", defaultZenGatewayPort), "TCP port exposed on each VM host/gateway IP for the host-side OpenCode Zen proxy")
	flag.StringVar(&cfg.DeepSeekAPIKey, "deepseek-api-key", getenv("SRV_DEEPSEEK_API_KEY", ""), "optional DeepSeek API key used by the host-side guest gateway")
	flag.StringVar(&cfg.DeepSeekBaseURL, "deepseek-base-url", getenv("SRV_DEEPSEEK_BASE_URL", defaultDeepSeekBaseURL), "base URL for the upstream DeepSeek API")
	flag.IntVar(&cfg.DeepSeekGatewayPort, "deepseek-gateway-port", getenvInt("SRV_DEEPSEEK_GATEWAY_PORT", defaultDeepSeekGatewayPort), "TCP port exposed on each VM host/gateway IP for the host-side DeepSeek proxy")
	flag.IntVar(&cfg.IntegrationGatewayPort, "integration-gateway-port", getenvInt("SRV_INTEGRATION_GATEWAY_PORT", defaultIntegrationPort), "TCP port exposed on each VM host/gateway IP for the host-side generic integration proxy")
	flag.IntVar(&cfg.AmpConnectGatewayPort, "amp-connect-gateway-port", getenvInt("SRV_AMP_CONNECT_GATEWAY_PORT", defaultAmpConnectPort), "TCP port exposed on each VM host/gateway IP for the Amp HTTP CONNECT gateway")
	flag.Int64Var(&cfg.VCPUCount, "vm-vcpus", getenvInt64("SRV_VM_VCPUS", 1), "number of guest vCPUs")
	flag.Int64Var(&cfg.MemoryMiB, "vm-memory-mib", getenvInt64("SRV_VM_MEMORY_MIB", 1024), "guest memory in MiB")
	flag.StringVar(&cfg.ColdStorageHost, "cold-storage-host", os.Getenv("SRV_COLD_STORAGE_HOST"), "optional SSH destination for cold disks; runner must use the same setting")
	flag.BoolVar(&cfg.ColdStorageAfterStop, "cold-storage-after-stop", os.Getenv("SRV_COLD_STORAGE_AFTER_STOP") == "true", "attempt cold offload after an explicit successful stop (requires cold-storage-host)")
	coldRetention := flag.String("cold-storage-retention", getenv("SRV_COLD_STORAGE_RETENTION", "0"), "offload instances after this stopped duration, e.g. 48h (0 disables; requires cold-storage-host)")
	flag.StringVar(&cfg.LogLevel, "log-level", getenv("SRV_LOG_LEVEL", "info"), "log level")

	flag.Parse()
	if flag.NArg() != 0 {
		return Config{}, errors.New("srv accepts flags only, no positional arguments")
	}

	var err error
	cfg.dataDirAbs, err = filepath.Abs(cfg.DataDir)
	if err != nil {
		return Config{}, fmt.Errorf("resolve data dir: %w", err)
	}
	cfg.TailscaleAdvertiseTags = splitCSV(*advertiseTags)
	if *haFile != "" {
		cfg.HA, err = loadHA(*haFile)
		if err != nil {
			return Config{}, err
		}
		if cfg.IsWitness() {
			if err := cfg.Validate(); err != nil {
				return Config{}, err
			}
			return cfg, nil
		}
	}
	cfg.AllowedUsers = splitCSV(*allowedUsers)
	cfg.AdminUsers = splitCSV(*adminUsers)
	cfg.TrustedFrontends = splitCSV(*trustedFrontends)
	cfg.MigrationSources = splitCSV(*migrationSources)
	cfg.VMDNSServers = splitCSV(*vmDNS)
	cfg.ExternalUplinks = splitCSV(*externalUplinks)
	cfg.ExternalDenyCIDRs = splitCSV(*externalDeny)
	cfg.GuestAuthTags = splitCSV(*guestTags)
	cfg.GuestTailscaleAuthOnce = true

	if cfg.Transfers, err = transfer.Environment(); err != nil {
		return Config{}, err
	}
	if cfg.ColdStorageRetention, err = time.ParseDuration(*coldRetention); err != nil {
		return Config{}, fmt.Errorf("parse cold storage retention: %w", err)
	}
	if *providerNodes != "" {
		if err := json.Unmarshal([]byte(*providerNodes), &cfg.ProviderNodes); err != nil {
			return Config{}, fmt.Errorf("parse provider nodes: %w", err)
		}
	}
	if *imagesFile != "" {
		data, err := os.ReadFile(*imagesFile)
		if err != nil {
			return Config{}, fmt.Errorf("read images file: %w", err)
		}
		if err := json.Unmarshal(data, &cfg.Images); err != nil {
			return Config{}, fmt.Errorf("parse images file: %w", err)
		}
	}
	if cfg.GuestUserAuthTags, err = parseGuestUserAuthTags(*guestUserTags); err != nil {
		return Config{}, err
	}
	if cfg.GuestAuthExpiry, err = time.ParseDuration(*guestExpiry); err != nil {
		return Config{}, fmt.Errorf("parse guest auth expiry: %w", err)
	}
	if cfg.GuestReadyTimeout, err = time.ParseDuration(*guestReadyTimeout); err != nil {
		return Config{}, fmt.Errorf("parse guest ready timeout: %w", err)
	}

	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}

	return cfg, nil
}

func (c Config) Validate() error {
	if c.TailscalePort < 0 || c.TailscalePort > 65535 {
		return errors.New("tailscale port must be between 0 and 65535")
	}
	if c.Hostname == "" {
		return errors.New("hostname is required")
	}
	if c.ListenAddr == "" {
		return errors.New("listen address is required")
	}
	if c.DataDir == "" {
		return errors.New("data dir is required")
	}
	switch c.HAPreCopyAdmission {
	case "", "both", "enable", "disable", "none":
	default:
		return errors.New("ha-precopy-admission must be both, enable, disable or none")
	}
	if c.HA != nil {
		if err := c.HA.validate(c.Hostname); err != nil {
			return err
		}
		if c.IsWitness() {
			return nil
		}
	}
	if c.ColdStorageAfterStop && c.ColdStorageHost == "" {
		return errors.New("cold-storage-after-stop requires cold-storage-host")
	}
	if c.ColdStorageRetention < 0 {
		return errors.New("cold-storage-retention must not be negative")
	}
	if c.ColdStorageRetention > 0 && c.ColdStorageHost == "" {
		return errors.New("cold-storage-retention requires cold-storage-host")
	}
	if err := c.ProviderNodes.Validate(c.AdminUsers); err != nil {
		return err
	}
	for _, node := range c.MigrationSources {
		if _, provider := c.ProviderNodes[node]; provider || node == "*" {
			return errors.New("migration sources require explicit non-provider node IDs")
		}
		for _, frontend := range c.TrustedFrontends {
			if node == frontend {
				return errors.New("migration sources cannot also be trusted frontends")
			}
		}
	}
	for _, node := range c.TrustedFrontends {
		if _, provider := c.ProviderNodes[node]; provider {
			return errors.New("provider nodes cannot also be trusted frontends")
		}
	}
	for name, image := range c.Images {
		if !imageName.MatchString(name) {
			return fmt.Errorf("invalid image name %q", name)
		}
		if !filepath.IsAbs(image.Kernel) || !filepath.IsAbs(image.RootFS) || (image.Initrd != "" && !filepath.IsAbs(image.Initrd)) {
			return fmt.Errorf("image %q requires absolute kernel and rootfs paths and an optional absolute initrd path", name)
		}
	}
	if c.NetHelperSocketPath == "" {
		return errors.New("network helper socket path is required")
	}
	if c.VMRunnerSocketPath == "" {
		return errors.New("vm runner socket path is required")
	}
	if err := ValidateMachineShape(c.VCPUCount, c.MemoryMiB); err != nil {
		return err
	}
	if c.GuestAuthExpiry <= 0 {
		return errors.New("guest auth expiry must be positive")
	}
	if c.GuestReadyTimeout <= 0 {
		return errors.New("guest ready timeout must be positive")
	}
	if c.ZenGatewayPort < 1 || c.ZenGatewayPort > 65535 {
		return errors.New("zen gateway port must be between 1 and 65535")
	}
	if c.DeepSeekGatewayPort < 1 || c.DeepSeekGatewayPort > 65535 {
		return errors.New("deepseek gateway port must be between 1 and 65535")
	}
	if c.IntegrationGatewayPort < 1 || c.IntegrationGatewayPort > 65535 {
		return errors.New("integration gateway port must be between 1 and 65535")
	}
	if c.AmpConnectGatewayPort < 1 || c.AmpConnectGatewayPort > 65535 {
		return errors.New("amp connect gateway port must be between 1 and 65535")
	}
	if strings.TrimSpace(c.ZenBaseURL) == "" {
		return errors.New("zen base url is required")
	}
	if _, err := parseProviderBaseURL(c.ZenBaseURL); err != nil {
		return err
	}
	if strings.TrimSpace(c.DeepSeekBaseURL) == "" {
		return errors.New("deepseek base url is required")
	}
	if _, err := parseProviderBaseURL(c.DeepSeekBaseURL); err != nil {
		return err
	}
	return nil
}

func ValidateMachineShape(vcpus, memoryMiB int64) error {
	if vcpus < 1 {
		return errors.New("vm vcpu count must be >= 1")
	}
	if vcpus > MaxVCPUCount {
		return fmt.Errorf("vm vcpu count must be <= %d", MaxVCPUCount)
	}
	if vcpus != 1 && vcpus%2 != 0 {
		return errors.New("vm vcpu count must be 1 or an even number")
	}
	if memoryMiB < MinMemoryMiB {
		return fmt.Errorf("vm memory must be at least %d MiB", MinMemoryMiB)
	}
	return nil
}

func (c Config) DataDirAbs() string {
	return c.dataDirAbs
}

func (c Config) StateDir() string {
	return filepath.Join(c.dataDirAbs, "state")
}

func (c Config) DatabasePath() string {
	return filepath.Join(c.StateDir(), "app.db")
}

func (c Config) TSNetDir() string {
	return filepath.Join(c.StateDir(), "tsnet")
}

func (c Config) HostKeyPath() string {
	return filepath.Join(c.StateDir(), "host_key")
}

func (c Config) ImagesDir() string {
	return filepath.Join(c.dataDirAbs, "images")
}

func (c Config) InstancesDir() string {
	return filepath.Join(c.dataDirAbs, "instances")
}

func (c Config) BackupsDir() string {
	return filepath.Join(c.dataDirAbs, "backups")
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

func getenvInt(key string, fallback int) int {
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	parsed, err := strconv.Atoi(v)
	if err != nil {
		return fallback
	}
	return parsed
}

func parseProviderBaseURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errors.New("base url is required")
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("parse base url: %w", err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", errors.New("base url must use http or https")
	}
	if parsed.Host == "" {
		return "", errors.New("base url must include a host")
	}
	parsed.Path = strings.TrimRight(parsed.Path, "/")
	return parsed.String(), nil
}

func splitCSV(v string) []string {
	if v == "" {
		return nil
	}
	parts := strings.Split(v, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part != "" {
			out = append(out, part)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func parseGuestUserAuthTags(value string) (map[string]string, error) {
	entries := splitCSV(value)
	if len(entries) == 0 {
		return nil, nil
	}
	mappings := make(map[string]string, len(entries))
	for _, entry := range entries {
		login, tag, found := strings.Cut(entry, "=")
		login = strings.ToLower(strings.TrimSpace(login))
		tag = strings.ToLower(strings.TrimSpace(tag))
		if !found || login == "" || strings.Contains(tag, "=") || !strings.HasPrefix(tag, "tag:") || len(tag) == len("tag:") {
			return nil, fmt.Errorf("invalid SRV_GUEST_USER_AUTH_TAGS entry %q; expected tailscale-login=tag:name", entry)
		}
		if _, exists := mappings[login]; exists {
			return nil, fmt.Errorf("duplicate SRV_GUEST_USER_AUTH_TAGS login %q", login)
		}
		mappings[login] = tag
	}
	return mappings, nil
}
