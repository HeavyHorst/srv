package vmrunner

// HASet is the immutable placement agreed by both runners and the witness.
// Disk zero is the root. IDs and attachment information stay on data hosts.
type HASet struct {
	ResourceID string         `json:"resource_id"`
	RequestID  string         `json:"request_id"`
	Source     int            `json:"source"`
	Topology   string         `json:"topology"`
	ConfigHash string         `json:"config_hash"`
	Sizes      []int64        `json:"sizes"`
	Nodes      [3]HAPlacement `json:"nodes"`
}

type HAPlacement struct {
	Port   int   `json:"port"`
	Minors []int `json:"minors"`
}

type HADisk struct {
	ID       string      `json:"id"`
	Attached bool        `json:"attached"`
	Block    BlockVolume `json:"block"`
}

type HAReturnProof struct {
	Commit string `json:"commit"`
	Digest string `json:"digest"`
}

type HARequest struct {
	ReturnProof  *HAReturnProof `json:"return_proof,omitempty"`
	Action       string         `json:"action"`
	Set          HASet          `json:"set"`
	Name         string         `json:"name,omitempty"`
	InstanceID   string         `json:"instance_id,omitempty"`
	Disks        []HADisk       `json:"disks,omitempty"`
	OperationID  string         `json:"operation_id"`
	Generation   int64          `json:"generation"`
	TakeoverBoot string         `json:"takeover_boot,omitempty"`
	Rejoin       *HARejoin      `json:"rejoin,omitempty"`
	PreCopy      *HAPreCopy     `json:"pre_copy,omitempty"`
}

type HAPreCopy struct {
	Version   int         `json:"version"`
	Direction string      `json:"direction"`
	Owner     HALiveOwner `json:"owner"`
	Series    string      `json:"series"`
	Previous  string      `json:"previous,omitempty"`
	Actor     string      `json:"actor"`
	Binding   string      `json:"binding"`
	AbortID   string      `json:"abort_id,omitempty"`
}

// The runner persists the start identity, never a sample of DRBD state.
type HALiveOwner struct {
	RequestID string `json:"request_id"`
	BootID    string `json:"boot_id"`
	PID       int    `json:"pid"`
	Ticks     uint64 `json:"ticks"`
}

// Only an isolated owner returns a grant. Preflight observations cannot
// authorize a connection, even when the disk generations still match.
type HALiveGrant struct {
	OperationID string         `json:"operation_id"`
	Generation  int64          `json:"generation"`
	Owner       HALiveOwner    `json:"owner"`
	Stopped     bool           `json:"stopped,omitempty"`
	Lineage     []HAGeneration `json:"lineage"`
}

// The coordinator can reconstruct a lost SQLite reservation only on the
// original boots and for the administrator who requested it.
type HALiveReservation struct {
	Actor string    `json:"actor"`
	Boots [3]string `json:"boots"`
}

type HARejoin struct {
	Reservation  *HALiveReservation `json:"reservation,omitempty"`
	Version      int                `json:"version,omitempty"`
	Stopped      bool               `json:"stopped,omitempty"`
	ExpectedBoot string             `json:"expected_boot,omitempty"`
	Previous     string             `json:"previous"`
	Resources    []string           `json:"resources"`
	Owner        []HAGeneration     `json:"owner,omitempty"`
	Returning    []HAGeneration     `json:"returning,omitempty"`
	Live         *HALiveOwner       `json:"live,omitempty"`
	Grant        *HALiveGrant       `json:"grant,omitempty"`
}

type HAResult struct {
	Data          *HADataResult      `json:"data,omitempty"`
	RoundID       string             `json:"round_id,omitempty"`
	RoundAction   string             `json:"round_action,omitempty"`
	WitnessFirst  bool               `json:"witness_first,omitempty"`
	PoolAdmission bool               `json:"pool_admission,omitempty"`
	MoreLinks     bool               `json:"more_links,omitempty"`
	RejoinVersion int                `json:"rejoin_version,omitempty"`
	PreCopy       *HAPreCopy         `json:"pre_copy,omitempty"`
	Reservation   *HALiveReservation `json:"reservation,omitempty"`
	ReservedOwner *HALiveOwner       `json:"reserved_owner,omitempty"`
	Set           HASet              `json:"set"`
	Step          string             `json:"step"`
	Previous      string             `json:"previous_operation,omitempty"`
	RestoreID     string             `json:"restore_id,omitempty"`
	Rejection     string             `json:"rejection,omitempty"`
	Digest        string             `json:"digest,omitempty"`
	BootID        string             `json:"boot_id,omitempty"`
	OwnerAbsent   bool               `json:"owner_absent,omitempty"`
	Lineage       []HAGeneration     `json:"lineage,omitempty"`
	Grant         *HALiveGrant       `json:"grant,omitempty"`
}

type haLV struct {
	Path string `json:"path"`
	UUID string `json:"uuid"`
	Size int64  `json:"size"`
}
