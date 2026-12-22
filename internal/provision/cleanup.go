package provision

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"
	"srv/internal/model"
	"srv/internal/nethelper"
	"srv/internal/storage"
	"srv/internal/store"
	"srv/internal/vmrunner"
)

func absentPath(path string) error {
	_, err := os.Lstat(path)
	if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("cleanup path present or unreadable %s: %v", path, err)
	}
	return nil
}

// SetCleanup configures service-owned gateway teardown before serving commands.
func (p *Provisioner) SetCleanup(backendID string, closeGateways func(context.Context, model.Instance) error) {
	p.backendID, p.closeGateways = backendID, closeGateways
}

// DiscardMigrationTarget requires direct admin authorization and the instance
// lock. Commit the decision before cleanup: a late confirmation or peer start
// requires an imported receipt and cannot take ownership after this point.
func (p *Provisioner) DiscardMigrationTarget(ctx context.Context, name, token, id string) (model.CleanupReceipt, error) {
	var empty model.CleanupReceipt
	if err := p.store.CheckHAFence(ctx, name); err != nil {
		return empty, err
	}
	inst, err := p.store.GetInstance(ctx, name)
	if err != nil {
		return empty, err
	}
	if parsed, err := uuid.Parse(id); err != nil || parsed == uuid.Nil || parsed.String() != id || inst.ID != id {
		return empty, errors.New("migration destination UUID mismatch")
	}
	r, err := p.store.GetImportReceipt(ctx, id)
	if err != nil {
		return empty, err
	}
	if token == "" || r.Token != token || r.MigrationPeer == "" || r.SourceInstanceID == "" || r.BackupSeriesID == "" || inst.BackupSeriesID != "" {
		return empty, errors.New("no matching unconfirmed migration target")
	}
	if r.Phase == "discarding" && inst.State == model.StateDeleted {
		return p.store.CleanupReceiptForInstance(ctx, id)
	}
	if inst.KindName() != model.KindVM || inst.FirecrackerPID != 0 || inst.StartRequestID != "" || inst.StartBootID != "" || inst.TailnetNodeID != "" || inst.RootFSMove != "" ||
		inst.State != model.StateStopped && !(r.Phase == "discarding" && inst.State == model.StateDeleting) {
		return empty, errors.New("discard requires a never-started, stopped migration target")
	}
	if r.Phase == "imported" {
		if err := p.store.CheckCleanupFence(ctx, id); err != nil {
			return empty, err
		}
		if err := p.store.CheckPreCopyFence(ctx, id); err != nil {
			return empty, err
		}
		if _, err := p.store.GetMigration(ctx, id); !errors.Is(err, sql.ErrNoRows) {
			return empty, errors.New("cannot discard a migration source")
		}
		if err := p.ramStateFence(name); err != nil {
			return empty, err
		}
		r.Phase = "discarding"
		if err := p.store.PutImportReceipt(ctx, r); err != nil {
			return empty, err
		}
	} else if r.Phase != "discarding" {
		return empty, errors.New("migration target is not fully imported")
	}
	if _, err := p.Delete(ctx, name); err != nil {
		return empty, err
	}
	return p.store.CleanupReceiptForInstance(ctx, id)
}

// Delete selects the current instance once. All subsequent work, including
// background retries, uses the same durable request and incarnation binding.
func (p *Provisioner) Delete(ctx context.Context, name string) (model.Instance, error) {
	if err := p.store.CheckHAFence(ctx, name); err != nil {
		return model.Instance{}, err
	}
	inst, err := p.store.GetInstance(ctx, name)
	if err != nil {
		return inst, err
	}
	if inst.State == model.StateDeleted {
		return inst, fmt.Errorf("instance %q is already deleted", name)
	}
	request, err := p.store.CleanupRequest(ctx, inst.ID)
	if errors.Is(err, sql.ErrNoRows) {
		// Stable across preflight failures, before a cleanup fence exists.
		id := uuid.NewSHA1(uuid.NameSpaceOID, []byte("srv-delete:"+inst.ID)).String()
		args, _ := json.Marshal([]string{inst.ID, inst.Name, inst.CreatedAt.Format(time.RFC3339Nano), p.backendID, inst.ImageName()})
		request = store.LifecycleRequest{ID: id, Actor: inst.CreatedByUser, Command: "delete", Name: inst.Name, Arguments: string(args)}
		_, err = p.store.AdmitLifecycleRequest(ctx, request)
	}
	if err != nil {
		return inst, err
	}
	var identity []string
	if err := json.Unmarshal([]byte(request.Arguments), &identity); err != nil {
		return inst, err
	}
	if request.Command == "delete-proof" {
		if len(identity) != 7 || identity[0] != request.Command || identity[1] != request.ID || identity[2] != inst.Name {
			return inst, errors.New("cleanup request binding changed")
		}
		identity = []string{identity[3], identity[2], identity[4], identity[5], identity[6]}
	}
	if len(identity) != 5 || request.Name != inst.Name || identity[0] != inst.ID || identity[1] != inst.Name || identity[3] != p.backendID || identity[4] != inst.ImageName() {
		return inst, errors.New("cleanup incarnation or backend binding changed")
	}
	created, err := time.Parse(time.RFC3339Nano, identity[2])
	if err != nil || !created.Equal(inst.CreatedAt) {
		return inst, errors.New("cleanup creation binding changed")
	}
	_, err = p.DeleteWithProof(ctx, inst, request.ID, request.Actor, p.backendID, p.closeGateways)
	current, readErr := p.store.GetInstance(ctx, name)
	if readErr == nil {
		inst = current
		if err != nil && inst.State == model.StateDeleting {
			inst.LastError = "delete failed: " + err.Error()
			inst.UpdatedAt = time.Now().UTC()
			err = errors.Join(err, p.store.UpdateInstance(ctx, inst))
		}
	}
	return inst, errors.Join(err, readErr)
}

// DeleteWithProof is the single deletion engine, under the service instance lock.
// A retry retains the original request and incarnation fence, and repeats only
// idempotent cleanup.
// Shared snapshots and project templates are outside this deletion's scope.
func (p *Provisioner) DeleteWithProof(ctx context.Context, inst model.Instance, requestID, actor, backendID string, closeGateways func(context.Context, model.Instance) error) (model.CleanupReceipt, error) {
	var r model.CleanupReceipt
	if err := p.store.CheckHAFence(ctx, inst.Name); err != nil {
		return r, err
	}
	if err := p.store.CheckPreCopyFence(ctx, inst.ID); err != nil {
		return r, err
	}
	migration, err := p.store.GetMigration(ctx, inst.ID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return r, err
	}
	moved := err == nil && migration.Phase == "completed"
	if err == nil && !moved && migration.Phase != "aborted" {
		return r, errors.New("active migration excludes deletion")
	}
	importReceipt, err := p.store.GetImportReceipt(ctx, inst.ID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return r, err
	}
	if err == nil && importReceipt.Phase == "imported" && importReceipt.MigrationPeer != "" && inst.BackupSeriesID == "" {
		return r, errors.New("unconfirmed migration target requires migration discard-target")
	}
	// Like an interrupted import, a discarded target has only imported image
	// volumes and no independent tailnet identity. Remove the whole tree.
	partialImport := err == nil && (importReceipt.Phase == "importing" || importReceipt.Phase == "discarding")
	if inst.RootFSMove != "" && (!partialImport || moved) {
		return r, rootPending(inst)
	}
	// An interrupted upgrade can own two root claims on either side of
	// the SQLite switch. Keep rollback available until it settles both.
	if inst.RootFSBinding.Managed() {
		if err := p.upgradeFence(inst.Name); err != nil {
			return r, err
		}
	}
	if !moved && !partialImport {
		if err := p.CheckNoVolumes(inst.Name); err != nil {
			return r, err
		}
	}
	if closeGateways == nil {
		return r, errors.New("gateway quiescence proof unavailable")
	}
	if (inst.KindName() != model.KindOrb && inst.KindName() != model.KindVM) || backendID == "" {
		return r, errors.New("cleanup requires a supported instance and backend identity")
	}
	if inst.KindName() == model.KindOrb {
		if _, err := p.store.EnrollmentKey(ctx, inst.ID); !errors.Is(err, sql.ErrNoRows) || inst.TailnetNodeID != "" {
			return r, errors.New("native orb enrollment history is not empty")
		}
	}
	network, ok := p.networkHelper.(interface {
		FinalizeInstanceNetwork(context.Context, nethelper.FinalizeRequest) error
	})
	if !ok {
		return r, errors.New("network finalization helper unavailable")
	}
	runtimeProof, ok := p.vmRunner.(interface {
		VerifyInstanceAbsent(context.Context, vmrunner.StartResultRequest) error
		ColdDisk(context.Context, vmrunner.ColdRequest) (vmrunner.ColdStatus, error)
	})
	if !ok {
		return r, errors.New("runtime proof helper unavailable")
	}
	backups, err := p.instanceBackupsDir(inst.Name)
	if err != nil {
		return r, err
	}
	dir, err := p.instanceDir(inst.Name)
	if err != nil {
		return r, err
	}
	pending, err := p.store.HasExecutingOrbCacheStop(ctx, inst.Name, inst.StartRequestID, inst.StartBootID)
	if err != nil {
		return r, err
	}
	if pending {
		// Decide before fencing: a live cache stop needs its original command
		// to be able to resume. Absence permits deletion, not pause completion.
		result, err := p.startResult(ctx, inst)
		if err != nil {
			return r, err
		}
		if result.Outcome != vmrunner.StartAbsent {
			return r, errors.New("resume the original cache stop before deleting this runtime")
		}
	}
	if inst.RootFSMove != "" {
		if err := p.reconcileImportRoot(ctx, &inst, dir, requestID, actor); err != nil {
			return r, err
		}
	}
	if err := p.store.BeginCleanup(ctx, requestID, actor, inst); err != nil {
		return r, err
	}
	if err := closeGateways(ctx, inst); err != nil {
		return r, err
	}
	if !pending && inst.StartRequestID != "" {
		// Resolve a persisted but never-submitted start into a closed attempt.
		// Unlike ordinary reconciliation, do not run unfenced network cleanup.
		result, err := p.startResult(ctx, inst)
		if err != nil {
			return r, err
		}
		if result.Outcome != vmrunner.StartAbsent && result.Outcome != vmrunner.StartRunning {
			return r, fmt.Errorf("runtime outcome remains uncertain: %s", result.Reason)
		}
	}
	if !pending {
		if err := p.stopFirecracker(ctx, inst); err != nil {
			return r, err
		}
	}
	// This removes remote generations without hydration, and fences delayed
	// starts/offloads even when there is no local rootfs or start receipt.
	if err := p.cleanupColdForRemoval(ctx, inst); err != nil {
		return r, err
	}
	if err := runtimeProof.VerifyInstanceAbsent(ctx, vmrunner.StartResultRequest{Name: inst.Name, InstanceID: inst.ID, RequestID: inst.StartRequestID, HostBootID: inst.StartBootID}); err != nil {
		return r, err
	}
	if err := p.releaseBlock(ctx, inst.Name, rootVolume(inst, inst.RootFSBinding)); err != nil {
		return r, err
	}
	if moved {
		root, err := p.volumesDir(inst.Name)
		if err != nil {
			return r, err
		}
		if op, err := readBlockOperation(root, inst.Name); err != nil {
			return r, err
		} else if op != nil {
			if op.Request.Action != "delete" {
				return r, errors.New("unexpected pending operation on migrated source")
			}
			if err := p.finishDelete(ctx, root, *op); err != nil {
				return r, err
			}
		}
		volumes, err := p.ListVolumes(inst.Name)
		if err != nil {
			return r, err
		}
		for _, v := range volumes {
			if v.Block.Token == "" {
				continue
			}
			if err := p.deleteBlock(ctx, root, inst.Name, v); err != nil {
				return r, err
			}
		}
	}
	// No runner admission while holding payload: hydration/drain can otherwise
	// form a lock cycle. Match import's payload -> admission order. Surviving
	// Btrfs children retain it until their destructive work ends.
	ctx, release, err := p.acquirePayload(ctx, nil)
	if err != nil {
		return r, err
	}
	defer release()
	p.admissionMu.Lock()
	defer p.admissionMu.Unlock()
	// Only an initial hint: retries use nethelper's durable original binding,
	// even when the default route has changed or can no longer be queried.
	outbound, _ := p.outboundInterface(ctx)
	if err := network.FinalizeInstanceNetwork(ctx, nethelper.FinalizeRequest{RequestID: requestID, CleanupRequest: nethelper.CleanupRequest{InstanceID: inst.ID, TapDevice: inst.TapDevice, NetworkCIDR: inst.NetworkCIDR, OutboundInterface: outbound}}); err != nil {
		return r, err
	}
	tailnetDisposition := "absent"
	if inst.TailnetNodeID != "" {
		tailnetDisposition = "retained"
		if !moved && !partialImport {
			if p.tsClient == nil {
				return r, errors.New("tailnet API required to delete this instance's identity")
			}
			devices, err := listTailnetDevices(ctx, p.tsClient)
			if err != nil {
				return r, err
			}
			for _, device := range devices {
				if device.NodeID == inst.TailnetNodeID {
					if err := p.tsClient.Devices().Delete(ctx, deviceIdentifier(device)); err != nil {
						return r, err
					}
				}
			}
			tailnetDisposition = "removed"
		}
	}
	if moved {
		// All block releases are durable. Atomically retire the remaining
		// image inventory before recursive removal can leave a half-deleted
		// volume. Retries still validate any live inventory and pending op.
		root := filepath.Join(dir, "volumes")
		retired := filepath.Join(dir, ".released-volumes")
		if err := unix.Renameat2(unix.AT_FDCWD, root, unix.AT_FDCWD, retired, unix.RENAME_NOREPLACE); err != nil && !errors.Is(err, os.ErrNotExist) {
			return r, err
		}
		if err := storage.SyncPath(dir); err != nil && !errors.Is(err, os.ErrNotExist) {
			return r, err
		}
	}
	if err := removeTree(ctx, dir); err != nil {
		return r, fmt.Errorf("remove instance directory for %q (%s): %w", inst.Name, dir, err)
	}
	parent := filepath.Dir(dir)
	if _, err := os.Lstat(parent); errors.Is(err, os.ErrNotExist) {
		parent = filepath.Dir(parent)
	}
	// Also sync on retry after a crash between unlink and directory fsync.
	if err := syncTemplatePath(parent); err != nil {
		return r, err
	}
	if err := absentPath(dir); err != nil {
		return r, err
	}
	if err := absentPath(inst.RootFSPath); err != nil {
		return r, err
	}
	authDisposition := "not-asserted"
	if inst.KindName() == model.KindOrb {
		authDisposition = "never-minted"
	}
	r = model.CleanupReceipt{Version: 5, BackendID: backendID, Kind: inst.KindName(), Image: inst.ImageName(), RequestID: requestID, Actor: actor, InstanceID: inst.ID, Name: inst.Name, CreatedAt: inst.CreatedAt, CreatedByUser: inst.CreatedByUser, CreatedByNode: inst.CreatedByNode, AuthKeyDisposition: authDisposition, TailnetNodeID: inst.TailnetNodeID, TailnetDisposition: tailnetDisposition, IngressClosed: true, GatewaysAbsent: true, RuntimeAbsent: true, JailerAbsent: true, CgroupAbsent: true, NetworkAbsent: true, TapDevice: inst.TapDevice, NetworkCIDR: inst.NetworkCIDR, InstanceDir: dir, RootFSPath: inst.RootFSPath, BackupsDir: backups, StorageAbsent: true, DeletedAt: time.Now().UTC()}
	if err := p.store.CommitCleanup(ctx, r); err != nil {
		return model.CleanupReceipt{}, err
	}
	return r, nil
}
