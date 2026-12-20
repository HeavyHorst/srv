package model

import "time"

// PreCopySample measures one live round. Elapsed includes source hashing,
// the direct stream and target receive verification, but not the second
// verification at final publish.
type PreCopySample struct {
	Bytes    int64         `json:"bytes"`
	Elapsed  time.Duration `json:"elapsed"`
	Transfer time.Duration `json:"transfer"`
}

// PreCopy is the source's durable live transfer journal. The stopped migration
// uses ID as its token, never a snapshot token.
type PreCopy struct {
	ID               string        `json:"id"`
	Name             string        `json:"name"`
	Owner            string        `json:"owner"`
	InstanceID       string        `json:"instance_id"`
	StartID          string        `json:"start_id"`
	Target           string        `json:"target"`
	HostKey          string        `json:"host_key"`
	Pool             string        `json:"pool"`
	Fixed            bool          `json:"fixed"`
	Generation       int           `json:"generation"`
	Confirmed        string        `json:"confirmed"`
	ConfirmedAt      string        `json:"confirmed_at"`
	Pending          string        `json:"pending"`
	Retired          string        `json:"retired"`
	Aborting         bool          `json:"aborting"`
	Completed        bool          `json:"completed,omitempty"`
	Interval         time.Duration `json:"interval,omitempty"`
	Scheduler        string        `json:"scheduler,omitempty"`
	Coordinator      string        `json:"coordinator,omitempty"`
	CoordinatorLogin string        `json:"coordinator_login,omitempty"`
	Budget           time.Duration `json:"budget,omitempty"`
	Bandwidth        int64         `json:"bandwidth,omitempty"`
	RoundStarted     int64         `json:"round_started,omitempty"`
	LastStarted      int64         `json:"last_started,omitempty"`
	Sample           PreCopySample `json:"sample"`
	BulkSample       PreCopySample `json:"bulk_sample"`
	BulkConfirmedAt  string        `json:"bulk_confirmed_at,omitempty"`
	Estimate         time.Duration `json:"estimate,omitempty"`
	RemainingBytes   int64         `json:"remaining_bytes,omitempty"`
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
	InstanceID       string `json:"instance_id"`
	Token            string `json:"token"`
	SourceInstanceID string `json:"source_instance_id"`
	ExportedAt       string `json:"exported_at"`
	Phase            string `json:"phase"`
}
