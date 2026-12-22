package provision

import (
	"context"
	"errors"

	"srv/internal/offsite"
)

func haBackupPolicy(path, name string) (string, error) {
	s, err := offsite.ReadSchedule(path)
	if err != nil || s == nil {
		return "none", err
	}
	a, err := s.Resolve(path, name)
	if err != nil {
		return "", err
	}
	if a.Name == "exclude" {
		return "exclude", nil
	}
	if a.Freeze {
		return "", errors.New("HA backup requires a stopped VM and cannot freeze a running guest")
	}
	return a.Hash, nil
}

// Only handoffs depend on the store being reachable. A configured store ID
// alone does not prove that this host mounted the same archive as its peer.
func verifyHABackupPolicy(ctx context.Context, name, policy string) error {
	if policy == "none" || policy == "exclude" {
		return nil
	}
	binding, err := offsite.BindingFor(ctx, name)
	if err != nil {
		return err
	}
	if binding != policy {
		return errors.New("HA backup policy changed during store verification")
	}
	return nil
}
