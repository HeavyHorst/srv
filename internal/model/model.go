package model

import (
	"cmp"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
)

const VolumeIDPattern = `[a-z][a-z0-9-]{0,30}`

var VolumeID = regexp.MustCompile(`^` + VolumeIDPattern + `$`)

// DiskInventory uses distinct keys for the root disk and a volume named rootfs.
type DiskInventory map[string]int64

func (d DiskInventory) AddVolume(id string, size int64) error {
	key := "volume-" + id
	if !VolumeID.MatchString(id) || d[key] != 0 || size <= 0 || size%512 != 0 {
		return fmt.Errorf("invalid or duplicate volume %q", id)
	}
	d[key] = size
	return nil
}

const (
	KindVM  = "vm"
	KindOrb = "orb"

	StateProvisioning    = "provisioning"
	StateReady           = "ready"
	StateStopping        = "stopping"
	StateStopped         = "stopped"
	StateFailed          = "failed"
	StateAwaitingTailnet = "awaiting-tailnet"
	StateAwaitingGuest   = "awaiting-guest"
	StateDeleting        = "deleting"
	StateDeleted         = "deleted"

	// Guest network modes of ordinary VMs. The empty default is a Tailscale
	// guest. Host guests do not join the tailnet and otherwise use ordinary VM
	// networking. External-only guests do not join the tailnet either and are
	// confined to the configured external uplinks.
	GuestNetworkTailnet      = ""
	GuestNetworkHost         = "host"
	GuestNetworkExternalOnly = "external-only"

	MemoryModeFixed = "fixed"
	MemoryModePool  = "pool"

	// ExitCreateRejected is the SSH exit status of a create refused at
	// admission, before anything was allocated. srv-front passes it through.
	ExitCreateRejected = 3
)

// StopIntent is derived, never persisted. A cache stop may fall back to
// shutdown; a strict save must produce a resumable image or fail.
type StopIntent uint8

const (
	StopShutdown StopIntent = iota
	StopCache
	StopStrictSave
)

// RequestedStop decodes request flags, not the receipt's nested RAMCache bit.
func RequestedStop(saveState, cacheState bool) StopIntent {
	if saveState {
		return StopStrictSave
	}
	if cacheState {
		return StopCache
	}
	return StopShutdown
}

// StopRetryIntent applies to ordinary reconciliation, restart and migration.
// Bound cache stops have their own lifecycle request, not an instance flag.
func (i Instance) StopRetryIntent() StopIntent {
	return RequestedStop(i.State == StateStopping && i.StopSaveState, false)
}

type Actor struct {
	UserLogin   string
	DisplayName string
	NodeName    string
	RemoteAddr  string
	SSHUser     string
}

func NormalizeMemoryMode(mode string) string {
	if strings.EqualFold(strings.TrimSpace(mode), MemoryModePool) {
		return MemoryModePool
	}
	return MemoryModeFixed
}

// RootFSBinding is local to a host. The zero value selects the image at
// RootFSPath. A portable instance must never carry a runner claim.
type RootFSBinding struct {
	Pool, Token string
}

func (b RootFSBinding) Managed() bool   { return b.Token != "" }
func (b RootFSBinding) Storage() string { return cmp.Or(b.Pool, "btrfs") }

var poolAlias = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

func (b RootFSBinding) Valid() bool {
	if b == (RootFSBinding{}) {
		return true
	}
	id, err := uuid.Parse(b.Token)
	return err == nil && id != uuid.Nil && id.String() == b.Token && b.Pool != "btrfs" && poolAlias.MatchString(b.Pool)
}

type Instance struct {
	ID              string
	BackupSeriesID  string `json:"-"`
	Name            string
	Kind            string
	Image           string
	State           string
	CreatedAt       time.Time
	CreatedByUser   string
	CreatedByNode   string
	VCPUCount       int64
	MemoryMiB       int64
	MemoryMode      string
	MemoryPoolID    string
	RootFSSizeBytes int64
	RootFSPath      string
	RootFSBinding   RootFSBinding `json:"-"`
	RootFSMove      string        `json:"-"`
	KernelPath      string
	InitrdPath      string
	SocketPath      string
	LogPath         string
	SerialLogPath   string
	TapDevice       string
	GuestMAC        string
	NetworkCIDR     string
	HostAddr        string
	GuestAddr       string
	GatewayAddr     string
	FirecrackerPID  int
	StartRequestID  string
	StartBootID     string
	StopSaveState   bool `json:"-"` // Strict RAM save required while stopping.
	TailnetNodeID   string
	TailscaleName   string
	TailscaleIP     string
	LastError       string
	DeletedAt       *time.Time
	UpdatedAt       time.Time
	GuestNetwork    string `json:",omitempty"`
}

// BackupSeries preserves pre-migration history without reusing local IDs.
func (i Instance) BackupSeries() string {
	if i.BackupSeriesID != "" {
		return i.BackupSeriesID
	}
	return i.ID
}

// GuestTailnet reports whether the guest enrolls in the tailnet. Only
// ordinary VMs in the default mode do; readiness then means tailnet presence.
func (i Instance) GuestTailnet() bool {
	return i.KindName() == KindVM && i.GuestNetwork == GuestNetworkTailnet
}

func (i Instance) ExternalOnly() bool {
	return i.GuestNetwork == GuestNetworkExternalOnly
}

func ValidGuestNetwork(mode string) bool {
	return mode == GuestNetworkTailnet || mode == GuestNetworkHost || mode == GuestNetworkExternalOnly
}

// KindName treats records created before workload kinds existed as VMs.
func (i Instance) KindName() string {
	if i.Kind == "" {
		return KindVM
	}
	return i.Kind
}

func (i Instance) NormalizedMemoryMode() string {
	return NormalizeMemoryMode(i.MemoryMode)
}

func (i Instance) ImageName() string {
	if i.Image == "" {
		return "arch"
	}
	return i.Image
}

func (i Instance) UsesMemoryPool() bool {
	return i.NormalizedMemoryMode() == MemoryModePool && strings.TrimSpace(i.MemoryPoolID) != ""
}

type MemoryPool struct {
	ID            string
	Name          string
	ReservedBytes int64
	CreatedAt     time.Time
	UpdatedAt     time.Time
	CreatedByUser string
	CreatedByNode string
}

type InstanceEvent struct {
	ID         int64
	InstanceID string
	CreatedAt  time.Time
	Type       string
	Message    string
	Payload    string
}

type CommandAudit struct {
	CreatedAt        time.Time
	ActorUser        string
	ActorDisplayName string
	ActorNode        string
	RemoteAddr       string
	SSHUser          string
	Command          string
	ArgsJSON         string
	Allowed          bool
	Reason           string
	DurationMS       int64
	ErrorText        string
}

type AuthzDecision struct {
	CreatedAt  time.Time
	ActorUser  string
	ActorNode  string
	RemoteAddr string
	Action     string
	Allowed    bool
	Reason     string
}
