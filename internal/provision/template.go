package provision

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"

	"srv/internal/model"
	"srv/internal/storage"
	"srv/internal/vmrunner"
)

type templateManifest struct {
	Version      int
	ID           string
	Owner        string
	SourceID     string
	Image        string
	Kind         string
	KernelDigest string `json:",omitempty"`
	InitrdDigest string `json:",omitempty"`
}

func (p *Provisioner) templatePath(id string, actor model.Actor) (string, error) {
	if !validName.MatchString(id) || strings.TrimSpace(actor.UserLogin) == "" {
		return "", errors.New("template requires a valid srv name and authenticated owner")
	}
	owner := fmt.Sprintf("%x", sha256.Sum256([]byte(strings.ToLower(actor.UserLogin))))
	return filepath.Join(p.cfg.DataDirAbs(), "templates", owner, id), nil
}

func (p *Provisioner) readTemplate(id string, actor model.Actor) (string, templateManifest, error) {
	dir, err := p.templatePath(id, actor)
	var m templateManifest
	if err != nil {
		return "", m, err
	}
	b, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		return "", m, err
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return "", m, err
	}
	if (m.Version != 1 && m.Version != 2 && m.Version != 3) || m.ID != id || !strings.EqualFold(m.Owner, actor.UserLogin) || m.SourceID == "" || m.Image == "" {
		return "", m, errors.New("invalid template manifest or owner")
	}
	return dir, m, nil
}

// CheckTemplateSource confirms a published template belongs to this owner and
// source incarnation without opening its disk or looking up the original VM.
func (p *Provisioner) CheckTemplateSource(id, sourceID string, actor model.Actor) error {
	_, m, err := p.readTemplate(id, actor)
	if err != nil {
		return err
	}
	if m.SourceID != sourceID {
		return errors.New("template belongs to a different source incarnation")
	}
	return nil
}

// CreateTemplate snapshots a stopped disk, not RAM. The caller must hold the
// instance lifecycle lock and serialize template creation/deletion with Create.
// Existing IDs are immutable: a retry only succeeds for the same instance ID
// and image, and never refreshes the original snapshot.
// Templates are confidential artifacts for the same trust domain as their
// source: cleanup removes active identity files, not arbitrary project secrets
// or recoverable contents in ext4 free blocks/journals. It is not secure erasure.
func (p *Provisioner) CreateTemplate(ctx context.Context, name, templateID string, actor model.Actor) error {
	return p.createTemplate(ctx, name, templateID, actor, false)
}

// VerifyTemplate checks a previously published template without recreating it.
func (p *Provisioner) VerifyTemplate(ctx context.Context, name, templateID string, actor model.Actor) error {
	return p.createTemplate(ctx, name, templateID, actor, true)
}

func (p *Provisioner) createTemplate(ctx context.Context, name, templateID string, actor model.Actor, mustExist bool) error {
	dest, err := p.templatePath(templateID, actor)
	if err != nil {
		return err
	}
	if err := p.migrationFence(ctx, name); err != nil {
		return err
	}
	inst, err := p.store.GetInstance(ctx, name)
	if err != nil {
		return err
	}
	if !strings.EqualFold(inst.CreatedByUser, actor.UserLogin) {
		return errors.New("template source belongs to another owner")
	}
	if err := p.resolveRuntime(ctx, &inst); err != nil {
		return err
	}
	if inst.State != model.StateStopped || (inst.FirecrackerPID > 0 && processExists(inst.FirecrackerPID)) {
		return errors.New("template source must be stopped")
	}
	if err := p.hydrateColdDisk(ctx, inst); err != nil {
		return err
	}
	// Payload precedes admission, as for import/delete. Never wait on a
	// payload transfer while holding the global admission lock.
	if inst.RootFSBinding.Managed() && !mustExist {
		if err := p.offlineStorageFence(ctx, inst, false); err != nil {
			return err
		}
		if err := p.checkManagedRootOperation(inst); err != nil {
			return err
		}
		var release func()
		ctx, release, err = p.acquirePayload(ctx, nil)
		if err != nil {
			return err
		}
		defer release()
	}
	p.admissionMu.Lock()
	defer p.admissionMu.Unlock()
	if _, old, err := p.readTemplate(templateID, actor); err == nil {
		if old.SourceID == inst.ID && old.Image == inst.ImageName() && (model.Instance{Kind: old.Kind}).KindName() == inst.KindName() {
			info, err := os.Stat(templateDiskPath(dest, old))
			if err != nil {
				return fmt.Errorf("published template disk unavailable: %w", err)
			}
			if !info.Mode().IsRegular() || info.Size() == 0 {
				return errors.New("published template disk is invalid")
			}
			if old.Version == 3 {
				if _, err := templateBootFiles(ctx, dest, old); err != nil {
					return err
				}
			}
			// Also finish a publication whose final directory fsync failed.
			for _, path := range []string{filepath.Dir(dest), filepath.Dir(filepath.Dir(dest)), p.cfg.DataDirAbs()} {
				if err := syncTemplatePath(path); err != nil {
					return err
				}
			}
			return nil
		}
		return errors.New("template ID already belongs to a different source instance or image")
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if mustExist {
		return errors.New("published template is missing; refusing to recreate it")
	}
	if err := p.checkDiskBudget(0); err != nil {
		return err
	}
	parent := filepath.Dir(dest)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return err
	}
	stage, err := os.MkdirTemp(parent, ".template-")
	if err != nil {
		return err
	}
	defer removePathAll(stage)
	writable := filepath.Join(stage, "writable")
	disk := filepath.Join(writable, "rootfs.img")
	if inst.RootFSBinding.Managed() {
		if err := storage.CreateSubvolume(ctx, writable); err != nil {
			return err
		}
		// Only the private stage is written during transfer. Keep the caller's
		// lifecycle lock and payload slot, but let unrelated admissions proceed.
		err := func() error {
			p.admissionMu.Unlock()
			defer p.admissionMu.Lock()
			return p.materializeRoot(ctx, inst, disk)
		}()
		if err != nil {
			return err
		}
		current, err := p.store.GetInstance(ctx, name)
		if err != nil {
			return err
		}
		if current != inst {
			return errors.New("template source changed during rootfs copy")
		}
		if err := p.offlineStorageFence(ctx, current, false); err != nil {
			return err
		}
		if err := p.checkManagedRootOperation(current); err != nil {
			return err
		}
		if err := absentPath(dest); err != nil {
			return fmt.Errorf("template destination changed during rootfs copy: %w", err)
		}
		if err := p.checkDiskBudget(0); err != nil {
			return err
		}
	} else {
		if err := p.ensureDiskLayout(ctx, &inst); err != nil {
			return err
		}
		if err := storage.SnapshotSubvolume(ctx, filepath.Dir(inst.RootFSPath), writable, false); err != nil {
			return err
		}
	}
	if err := sanitizeTemplateDisk(ctx, disk, inst.GuestNetwork != model.GuestNetworkTailnet); err != nil {
		return fmt.Errorf("sanitize template: %w", err)
	}
	if err := storage.SyncPath(disk); err != nil {
		return err
	}
	if err := storage.SnapshotSubvolume(ctx, writable, filepath.Join(stage, "disk"), true); err != nil {
		return err
	}
	if err := removePathAll(writable); err != nil {
		return err
	}
	disk = filepath.Join(stage, "disk", "rootfs.img")
	m := templateManifest{Version: 3, ID: templateID, Owner: actor.UserLogin, SourceID: inst.ID, Image: inst.ImageName(), Kind: inst.KindName()}
	resolver, ok := p.vmRunner.(interface {
		ResolveBootArtifacts(context.Context, vmrunner.StartRequest) (vmrunner.BootFiles, error)
	})
	if !ok {
		return errors.New("template creation requires runner boot-artifact resolution")
	}
	boot, err := resolver.ResolveBootArtifacts(ctx, vmrunner.StartRequest{Name: name, KernelPath: inst.KernelPath, InitrdPath: inst.InitrdPath})
	if err != nil {
		return err
	}
	for _, file := range []struct {
		source, name string
		digest       *string
	}{
		{boot.KernelPath, "vmlinux", &m.KernelDigest},
		{boot.InitrdPath, "old-initrd", &m.InitrdDigest},
	} {
		if file.source == "" && file.name == "old-initrd" {
			continue
		}
		target := filepath.Join(stage, file.name)
		if err := cloneUpgradeFile(ctx, file.source, target, false); err != nil {
			return err
		}
		if *file.digest, err = diskDigest(ctx, target); err != nil {
			return err
		}
	}
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	manifest := filepath.Join(stage, "manifest.json")
	if err := os.WriteFile(manifest, b, 0o400); err != nil {
		return err
	}
	for _, path := range []string{disk, manifest, stage} {
		if err := syncTemplatePath(path); err != nil {
			return err
		}
	}
	// A published directory is nonempty, so rename cannot replace an existing ID.
	if err := os.Rename(stage, dest); err != nil {
		return err
	}
	for _, path := range []string{parent, filepath.Dir(parent), p.cfg.DataDirAbs()} {
		if err := syncTemplatePath(path); err != nil {
			return err
		}
	}
	return nil
}

// DeleteTemplate is owner-scoped and idempotent. It never removes a source VM.
func (p *Provisioner) DeleteTemplate(ctx context.Context, templateID string, actor model.Actor) error {
	return p.DeleteTemplateFromSource(ctx, templateID, "", actor)
}

// DeleteTemplateFromSource also checks the source incarnation if one was supplied.
func (p *Provisioner) DeleteTemplateFromSource(ctx context.Context, templateID, sourceID string, actor model.Actor) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p.admissionMu.Lock()
	defer p.admissionMu.Unlock()
	dir, err := p.templatePath(templateID, actor)
	if err != nil {
		return err
	}
	parent := filepath.Dir(dir)
	if err := storage.ValidatePath(parent); err != nil {
		return err
	}
	if _, m, err := p.readTemplate(templateID, actor); err == nil {
		if sourceID != "" && m.SourceID != sourceID {
			return errors.New("template belongs to a different source incarnation")
		}
		// Unpublish before reclaiming files so a partial removal cannot leave
		// a visible template with a missing manifest or disk.
		trash := filepath.Join(parent, ".deleted-"+uuid.NewString())
		if err := os.Rename(dir, trash); err != nil {
			return err
		}
		if err := syncTemplatePath(parent); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	entries, err := os.ReadDir(parent)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	// UUID trash in this owner's private namespace was already unpublished
	// for deletion. Resume old attempts too, even if their manifest is gone.
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), ".deleted-") {
			continue
		}
		if _, err := uuid.Parse(strings.TrimPrefix(entry.Name(), ".deleted-")); err != nil {
			continue
		}
		if err := removePathAll(filepath.Join(parent, entry.Name())); err != nil {
			return err
		}
	}
	return syncTemplatePath(parent)
}

func templateDiskPath(dir string, m templateManifest) string {
	if m.Version >= 2 {
		return filepath.Join(dir, "disk", "rootfs.img")
	}
	return filepath.Join(dir, "rootfs.img")
}

// Fixed filenames and digests bind a snapshot to its source's boot pair, not
// whatever kernel the mutable image catalog selects when a clone is created.
func templateBootFiles(ctx context.Context, dir string, m templateManifest) (vmrunner.BootFiles, error) {
	files := vmrunner.BootFiles{KernelPath: filepath.Join(dir, "vmlinux")}
	if m.KernelDigest == "" {
		return files, errors.New("template has no kernel binding")
	}
	if m.InitrdDigest != "" {
		files.InitrdPath = filepath.Join(dir, "old-initrd")
	}
	for path, want := range map[string]string{files.KernelPath: m.KernelDigest, files.InitrdPath: m.InitrdDigest} {
		if path == "" {
			continue
		}
		if err := storage.ValidatePath(path); err != nil {
			return files, err
		}
		got, err := diskDigest(ctx, path)
		if err != nil {
			return files, err
		}
		if got != want {
			return files, errors.New("template boot artifact checksum mismatch")
		}
	}
	return files, nil
}

func syncTemplatePath(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}
