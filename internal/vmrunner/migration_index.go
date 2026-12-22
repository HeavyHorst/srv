package vmrunner

import (
	"cmp"
	"context"
	"errors"
	"math"
	"os"
	"time"

	"srv/internal/coldstore"
	"srv/internal/diskhash"
)

func verificationPolicy() (blockPolicy, error) {
	p, err := readBlockPolicy()
	if errors.Is(err, os.ErrNotExist) {
		return blockPolicy{}, nil
	}
	return p, err
}

func FullVerifyAge(pools ...string) (time.Duration, error) {
	p, err := verificationPolicy()
	if err != nil {
		return 0, err
	}
	return p.verifyAge(pools...), nil
}

func (p blockPolicy) verifyAge(pools ...string) time.Duration {
	host := cmp.Or(time.Duration(p.MaxAge), 168*time.Hour)
	if len(pools) == 0 {
		return host
	}
	age := time.Duration(math.MaxInt64)
	for _, pool := range pools {
		age = min(age, cmp.Or(time.Duration(p.Options[pool].MaxAge), host))
	}
	return age
}

func (p MigrationPlan) pools() []string {
	var pools []string
	for _, part := range p.Parts {
		pools = append(pools, part.Block.Storage)
	}
	return pools
}

func (p MigrationPlan) Geometry() []diskhash.Disk {
	disks := make([]diskhash.Disk, len(p.Parts))
	for i, part := range p.Parts {
		role := "data"
		if i == 0 {
			role = "root"
		} else if part.Backup {
			role = "backup"
		}
		disks[i] = diskhash.Disk{Role: role, ID: part.ID, Size: part.Size, Span: MigrationSpan(part.Size)}
	}
	return disks
}

func (d MigrationDisk) ValidateIndex() error {
	if d.Base != nil && d.Base.BlockHash != "" {
		return errors.New("indexed migration base")
	}
	spec := d.Index
	if spec == nil {
		if d.Disk.BlockHash != "" {
			return errors.New("missing block verification layout")
		}
		return nil
	}
	if d.Layout == "" || d.Base != nil || spec.Binding != d.SetID || spec.Previous != d.Previous {
		return errors.New("invalid migration block proof")
	}
	return spec.Validate(d.Disk)
}

func (r migrationDiskReceipt) checkSourceIndex(ctx context.Context, dir string) error {
	d := r.Transfer
	if err := d.ValidateIndex(); err != nil || d.Index == nil {
		return err
	}
	age, err := FullVerifyAge(r.Pools...)
	if err != nil {
		return err
	}
	return coldstore.CheckIndex(ctx, dir, d.Disk, *d.Index, age)
}

func packSpace(size int64, disks []diskhash.Disk, first bool) (int64, error) {
	var extra int64
	if disks != nil {
		n, err := diskhash.Size(disks)
		if err != nil {
			return 0, err
		}
		extra = 2 * n
	}
	copies := int64(1)
	if first {
		copies = 2
	}
	if size <= 0 || size > (math.MaxInt64-extra)/copies {
		return 0, errors.New("migration space overflow")
	}
	return size*copies + extra, nil
}
