package provision

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"math"

	"srv/internal/model"
	"srv/internal/vmrunner"
)

// The portable layout commits to the order of data.img and backup.img without
// exporting any local claim. The source additionally pins those claims below.
func migrationLayout(rootBytes int64, vols []VolumeInfo) (string, int64, error) {
	if rootBytes <= 0 {
		return "", 0, errors.New("invalid migration root size")
	}
	h := sha256.New()
	fmt.Fprintf(h, "v2:65536:%d\n", rootBytes)
	total := vmrunner.MigrationSpan(rootBytes)
	if total <= 0 {
		return "", 0, errors.New("migration root too large")
	}
	seen := make(model.DiskInventory)
	for _, v := range vols {
		if err := seen.AddVolume(v.ID, v.SizeBytes); err != nil {
			return "", 0, err
		}
		fmt.Fprintf(h, "%s:%d:%t:%t\n", v.ID, v.SizeBytes, v.Attached, v.Backup)
		for range v.images() {
			span := vmrunner.MigrationSpan(v.SizeBytes)
			if span <= 0 || span > math.MaxInt64-total {
				return "", 0, errors.New("migration disk set too large")
			}
			total += span
		}
	}
	return fmt.Sprintf("%x", h.Sum(nil)), total, nil
}

func (p *Provisioner) migrationPlan(i model.Instance, j model.PreCopy) (*vmrunner.MigrationPlan, error) {
	if i.RootFSMove != "" {
		return nil, rootPending(i)
	}
	if !j.DiskSets {
		if j.Storage != "" {
			return nil, errors.New("pre-copy storage requires disk-set support on both hosts")
		}
		return nil, requireImageRoot(i)
	}
	vols, err := p.ListVolumes(i.Name)
	if err != nil {
		return nil, err
	}
	if i.RootFSBinding.Managed() && j.Storage == "" {
		return nil, errors.New("managed root requires --storage POOL or --storage btrfs")
	}
	if len(vols) == 0 && !i.RootFSBinding.Managed() && (j.Storage == "" || j.Storage == "btrfs") && j.Inventory == "" {
		return nil, nil // Keep the native single-root snapshot path.
	}
	layout, size, err := migrationLayout(i.RootFSSizeBytes, vols)
	if err != nil {
		return nil, err
	}
	plan := &vmrunner.MigrationPlan{Layout: layout, Size: size, Job: j.ID, Start: j.StartID, Storage: j.Storage}
	plan.BlockVerify = j.BlockVerify
	plan.Sparse = j.Sparse
	root := vmrunner.MigrationPart{Size: i.RootFSSizeBytes}
	if i.RootFSBinding.Managed() {
		root.Block = rootVolume(i, i.RootFSBinding).Block
	}
	plan.Parts = append(plan.Parts, root)
	for _, v := range vols {
		if v.Block.Device != "" {
			return nil, fmt.Errorf("RAW volume %s has no safe online snapshot; use --cold", v.ID)
		}
		plan.Parts = append(plan.Parts, vmrunner.MigrationPart{ID: v.ID, Size: v.SizeBytes, Block: v.Block})
		if v.Backup {
			plan.Parts = append(plan.Parts, vmrunner.MigrationPart{ID: v.ID, Size: v.SizeBytes, Backup: true})
		}
	}
	if j.Inventory != "" && plan.Identity() != j.Inventory {
		return nil, errors.New("pre-copy disk inventory changed; abort and prepare again")
	}
	return plan, nil
}
