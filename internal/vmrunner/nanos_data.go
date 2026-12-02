package vmrunner

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

func NanosDataPath(instancesDir, app string) string {
	return filepath.Join(filepath.Dir(instancesDir), "state", "nanos-data", app, "data.img")
}

// The caller holds the volume lock until launch returns. The durable owner
// covers runner crashes and separate mount namespaces: a different attempt
// may write only after the previous receipt is closed or its host rebooted.
func (s *Server) claimNanosData(dir string, next StartResultRequest) error {
	b, err := os.ReadFile(filepath.Join(dir, "owner"))
	if err == nil {
		var owner StartResultRequest
		if err := json.Unmarshal(b, &owner); err != nil || owner.Validate() != nil {
			return errors.New("invalid Nanos volume owner")
		}
		if owner.HostBootID == next.HostBootID {
			r, err := s.readReceipt(owner)
			if err != nil {
				return err
			}
			// A missing receipt means launch never reached the accepted state.
			// The owner was fsynced before the accepted receipt and before launch.
			if r != nil && r.State != "closed" {
				return fmt.Errorf("Nanos data is still held by %s", owner.Name)
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	b, err = json.Marshal(next)
	if err != nil {
		return err
	}
	return writeReceiptFile(dir, "owner", b)
}
