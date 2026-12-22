package model

import "time"

// MigrationRootRates are effective target limits in bytes/s, not network rates.
type MigrationRootRates struct {
	StagingRead int64 `json:"staging_read"`
	PoolWrite   int64 `json:"pool_write"`
	PoolRead    int64 `json:"pool_read"`
}

func (r MigrationRootRates) Missing() string {
	switch {
	case r.StagingRead <= 0:
		return "target staging read"
	case r.PoolWrite <= 0:
		return "target pool write"
	case r.PoolRead <= 0:
		return "target pool readback"
	}
	return ""
}

type IndexWork struct {
	ReadBytes, DeltaBytes, ShadowBytes int64
	IndexTime, DeltaTime, ShadowTime   time.Duration
}

// PreCopySample measures one live round. Elapsed includes source hashing,
// the direct stream and target receive verification, but not the second
// verification at final publish.
type PreCopySample struct {
	PackWrites   int64         `json:"pack_writes,omitempty"`
	Bytes        int64         `json:"bytes"`
	Elapsed      time.Duration `json:"elapsed"`
	Transfer     time.Duration `json:"transfer"`
	Acknowledged time.Duration `json:"acknowledged,omitempty"`
	SlowestDisk  string        `json:"slowest_disk,omitempty"`
	DiskElapsed  time.Duration `json:"disk_elapsed,omitempty"`
	SourceIndex  IndexWork     `json:"source_index,omitzero"`
	TargetIndex  IndexWork     `json:"target_index,omitzero"`
}

// PreCopy is the source's durable live transfer journal. The stopped migration
// uses ID as its token, never a snapshot token.
type PreCopy struct {
	Sparse           bool               `json:"sparse,omitempty"`
	SparseCutover    bool               `json:"sparse_cutover,omitempty"` // Stopping began with a private final pack, not just sparse live rounds.
	ID               string             `json:"id"`
	Name             string             `json:"name"`
	Owner            string             `json:"owner"`
	InstanceID       string             `json:"instance_id"`
	StartID          string             `json:"start_id"`
	Target           string             `json:"target"`
	HostKey          string             `json:"host_key"`
	Pool             string             `json:"pool"`
	Storage          string             `json:"storage,omitempty"`
	RootRates        MigrationRootRates `json:"root_rates,omitzero"`
	DiskSets         bool               `json:"disk_sets,omitempty"`
	BlockVerify      string             `json:"block_verify,omitempty"`
	Inventory        string             `json:"inventory,omitempty"`
	Fixed            bool               `json:"fixed"`
	Generation       int                `json:"generation"`
	Confirmed        string             `json:"confirmed"`
	ConfirmedAt      string             `json:"confirmed_at"`
	Pending          string             `json:"pending"`
	Retired          string             `json:"retired"`
	Aborting         bool               `json:"aborting"`
	Completed        bool               `json:"completed,omitempty"`
	Interval         time.Duration      `json:"interval,omitempty"`
	Scheduler        string             `json:"scheduler,omitempty"`
	Coordinator      string             `json:"coordinator,omitempty"`
	CoordinatorLogin string             `json:"coordinator_login,omitempty"`
	Budget           time.Duration      `json:"budget,omitempty"`
	Bandwidth        int64              `json:"bandwidth,omitempty"`
	RoundStarted     int64              `json:"round_started,omitempty"`
	LastStarted      int64              `json:"last_started,omitempty"`
	Sample           PreCopySample      `json:"sample"`
	BulkSample       PreCopySample      `json:"bulk_sample"`
	BulkConfirmedAt  string             `json:"bulk_confirmed_at,omitempty"`
	Estimate         time.Duration      `json:"estimate,omitempty"`
	EstimateDetail   string             `json:"estimate_detail,omitempty"`
	RemainingBytes   int64              `json:"remaining_bytes,omitempty"`
}

const PublicationWindow = time.Minute

// Without a budget the last live round still gives a lower bound for cutover.
func (j PreCopy) VerifyWindow() time.Duration {
	return max(15*time.Second, j.Estimate, j.Sample.Elapsed) + PublicationWindow
}

type PreCopyPhase string

const (
	PreCopyInitializing PreCopyPhase = "initializing"
	PreCopySyncing      PreCopyPhase = "syncing"
	PreCopyReady        PreCopyPhase = "ready"
	PreCopyPruning      PreCopyPhase = "pruning"
	PreCopyAborting     PreCopyPhase = "aborting"
	PreCopyCompleted    PreCopyPhase = "completed-cleanup"
	PreCopyInvalid      PreCopyPhase = "invalid"
)

// Phase is derived: SQLite retires a job in the same transaction as cutover.
// Cleanup still owns every recorded token, even after a partial round.
func (j PreCopy) Phase() PreCopyPhase {
	switch {
	case j.Aborting && j.Completed:
		return PreCopyCompleted
	case j.Aborting:
		return PreCopyAborting
	case j.Completed || j.Pending != "" && (j.Retired != "" || j.Pending == j.Confirmed) ||
		j.Retired != "" && (j.Confirmed == "" || j.Retired == j.Confirmed):
		return PreCopyInvalid
	case j.Pending != "":
		return PreCopySyncing
	case j.Retired != "":
		return PreCopyPruning
	case j.Confirmed != "":
		return PreCopyReady
	default:
		return PreCopyInitializing
	}
}

// A retired parent blocks the next sync, not cutover from the confirmed child.
func (p PreCopyPhase) CanCutover() bool { return p == PreCopyReady || p == PreCopyPruning }

func (p PreCopyPhase) Active() bool {
	return p == PreCopyInitializing || p == PreCopySyncing || p.CanCutover()
}

// Migration is host-local control-plane state, never part of a portable artifact.
// Every phase except aborted permanently fences the source incarnation.
type Migration struct {
	OffsiteBinding string `json:"offsite_binding,omitempty"`
	Storage        string `json:"storage,omitempty"`
	ReturnOutcome  string `json:"return_outcome,omitempty"`
	MemoryPoolName string `json:"memory_pool_name,omitempty"`
	FixedMemory    bool   `json:"fixed_memory,omitempty"`
	InstanceID     string `json:"instance_id"`
	Token          string `json:"token"`
	Target         string `json:"target"`
	WasRunning     bool   `json:"was_running"`
	Phase          string `json:"phase"`
}

// ImportReceipt identifies the artifact committed on this host. It is not an
// authorization to un-fence a source and is never exported.
type ImportReceipt struct {
	MigrationPeer    string `json:"-"`
	OffsiteBinding   string `json:"-"`
	BackupSeriesID   string `json:"backup_series_id,omitempty"`
	InstanceID       string `json:"instance_id"`
	Token            string `json:"token"`
	SourceInstanceID string `json:"source_instance_id"`
	ExportedAt       string `json:"exported_at"`
	Phase            string `json:"phase"`
}
