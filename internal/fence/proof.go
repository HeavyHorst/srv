// Package fence defines the direct management exchange. A power observation
// says nothing about the freshness of the surviving disks.
package fence

type Observation struct {
	Asset     string  `json:"asset"`
	Power     string  `json:"power"`
	Inhibited bool    `json:"restart_inhibited"`
	Blocked   bool    `json:"replication_paths_blocked"`
	Observed  float64 `json:"observed_unix"`
}

type Challenge struct {
	Promote        bool    `json:"promote,omitempty"`
	Nonce          string  `json:"nonce"`
	Asset          string  `json:"asset"`
	Name           string  `json:"name"`
	OperationID    string  `json:"operation_id"`
	ResourceID     string  `json:"resource_id"`
	InstanceID     string  `json:"instance_id"`
	Source         string  `json:"source"`
	Target         string  `json:"target"`
	BootID         string  `json:"boot_id"`
	Topology       string  `json:"topology"`
	ConfigHash     string  `json:"config_hash"`
	Generation     int64   `json:"generation"`
	NextGeneration int64   `json:"next_generation"`
	IssuedUnix     float64 `json:"issued_unix"`
}

type Proof struct {
	Challenge   Challenge   `json:"challenge"`
	Observation Observation `json:"observation"`
}
