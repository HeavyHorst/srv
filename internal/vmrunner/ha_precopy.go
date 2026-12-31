package vmrunner

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"golang.org/x/sys/unix"
	"srv/internal/storage"
)

func preCopyStep(action string) string {
	switch action {
	case "precopy-check":
		return "checked"
	case "precopy-reserve":
		return "reserved"
	case "precopy-status":
		return "reservation-confirmed"
	case "precopy-abort-check":
		return "abort-checked"
	case "precopy-abort":
		return "aborted"
	case "precopy-release":
		return "released"
	}
	return ""
}

func (q HARequest) validatePreCopy(node int) error {
	p := q.PreCopy
	if node == 2 || p == nil || p.Version != 1 || preCopyStep(q.Action) == "" || q.Rejoin != nil ||
		!canonicalColdUUID(p.Series) || strings.TrimSpace(p.Actor) == "" || p.Owner.RequestID == "" ||
		!canonicalColdUUID(p.Owner.BootID) || p.Owner.PID <= 1 || p.Owner.Ticks == 0 {
		return errors.New("invalid HA pre-copy identity or version")
	}
	if hash, err := hex.DecodeString(p.Binding); err != nil || len(hash) != 32 {
		return errors.New("invalid HA pre-copy binding")
	}
	if q.Action == "precopy-abort-check" && (node != q.Set.Source || p.Direction != "enable") {
		return errors.New("only the enable source may recover HA placement")
	}
	if q.Action == "precopy-release" && p.Direction != "disable" {
		return errors.New("invalid HA release action")
	}
	if q.Action == "precopy-abort" || q.Action == "precopy-abort-check" || q.Action == "precopy-release" {
		if !canonicalColdUUID(p.AbortID) || p.AbortID == q.OperationID {
			return errors.New("invalid HA pre-copy abort ID")
		}
	} else if p.AbortID != "" {
		return errors.New("unexpected HA pre-copy abort ID")
	}
	if node != q.Set.Source {
		for _, d := range q.Disks {
			if d.Block != (BlockVolume{SizeBytes: d.Block.SizeBytes}) {
				return errors.New("unexpected peer HA pre-copy claim")
			}
		}
	}
	switch p.Direction {
	case "enable":
		if q.Generation != 1 || q.Set.RequestID != q.OperationID || p.Previous != "" || !reflect.DeepEqual(q.Set.Nodes, [3]HAPlacement{}) {
			return errors.New("invalid HA pre-copy enable placement")
		}
	case "disable":
		if !canonicalColdUUID(p.Previous) || p.Previous == q.OperationID || q.Set.RequestID == q.OperationID {
			return errors.New("invalid HA pre-copy disable predecessor")
		}
	default:
		return errors.New("invalid HA pre-copy direction")
	}
	return nil
}

// One atomic replacement both releases the name and permanently closes the
// job. Even aborts received before reserve must survive later jobs and boots.
type preCopyJournal struct {
	Version int
	Name    string
	Active  *HARequest
	Aborted map[string]preCopyAbort
	Return  *haReturnState `json:",omitempty"`
	Disable *HARequest     `json:",omitempty"`
}

type preCopyAbort struct {
	Digest, AbortID string
	Verified        string `json:",omitempty"`
}

func (s *Server) preCopyPath(name string) string {
	return filepath.Join(s.receiptDir(name), "ha-precopy-v1")
}

func (s *Server) readPreCopy(name string) (preCopyJournal, error) {
	var j preCopyJournal
	path := s.preCopyPath(name)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return preCopyJournal{Version: 1, Name: name, Aborted: make(map[string]preCopyAbort)}, nil
	}
	if err != nil || !info.Mode().IsRegular() {
		return j, errors.New("unreadable HA pre-copy journal")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return j, err
	}
	if json.Unmarshal(b, &j) != nil || j.Name != name || j.Aborted == nil ||
		j.Disable == nil && j.Return == nil && j.Version != 1 || j.Return != nil && (j.Version != 2 || !j.Return.valid(j.Active)) ||
		j.Active != nil && (j.Active.Name != name || j.Active.PreCopy == nil || j.Active.PreCopy.Version != 1) {
		return j, errors.New("invalid HA pre-copy journal")
	}
	if job := j.Disable; job != nil {
		closed := j.Aborted[job.OperationID]
		_, bindingErr := j.checkAbort(*job, closed.AbortID)
		digest, err := hex.DecodeString(closed.Verified)
		if j.Version != 3 || j.Active != nil || j.Return != nil || job.Name != name || job.Action != "precopy-reserve" ||
			job.PreCopy == nil || job.PreCopy.Direction != "disable" || !canonicalColdUUID(closed.AbortID) || bindingErr != nil || err != nil || len(digest) != 32 {
			return j, errors.New("invalid HA disable fence")
		}
	}
	return j, nil
}

func (s *Server) checkPreCopyFence(name string) error {
	j, err := s.readPreCopy(name)
	if err != nil {
		return err
	}
	if j.Active != nil || j.Disable != nil {
		return errors.New("HA pre-copy reservation blocks operation")
	}
	return nil
}

// A sealed return is no longer a live reservation, but the old owner must
// never be admitted again, even if SQLite still reports it as current.
func (j preCopyJournal) admitDisable(q HARequest, r haRecord, node int) error {
	if j.Disable == nil {
		// Purge first checks backup clearance on the retired owner.
		allowed := q.Action == "retire" || q.Action == "backup-check" || q.Action == "purge"
		if r.Disable != nil && (r.Step != "retired" || !allowed || j.Aborted[r.Request.OperationID] != *r.Disable) {
			return errors.New("missing HA disable journal")
		}
		return nil
	}
	job := *j.Disable
	if r.Disable == nil || *r.Disable != j.Aborted[job.OperationID] {
		return errors.New("conflicting HA disable decision")
	}
	if r.Pending == "precopy-release" {
		if r.Request.OperationID != job.PreCopy.Previous || node == job.Set.Source && (r.Step != "owned" || q.Action != "restore") ||
			node != job.Set.Source && (r.Step != "standby" || q.Action != "down") {
			return errors.New("unexpected HA disable predecessor or action")
		}
	} else if r.Request.OperationID != job.OperationID {
		return errors.New("HA disable operation changed")
	}
	if node != job.Set.Source {
		if q.Action != "down" && q.Action != "retire" {
			return errors.New("committed HA disable blocks standby operation")
		}
		// Peer reservations contain sizes only. The ordinary HA transition
		// checks the full local block identities against its standby record.
		q.Disks = slices.Clone(q.Disks)
		for i := range q.Disks {
			q.Disks[i].Block = BlockVolume{SizeBytes: q.Disks[i].Block.SizeBytes}
		}
	} else if r.BootID != job.PreCopy.Owner.BootID || r.Pending != "precopy-release" && r.Digest != r.Disable.Verified {
		return errors.New("HA disable owner or digest changed")
	}
	job.Action, job.PreCopy = q.Action, nil
	if q.disableStep() && reflect.DeepEqual(job, q) {
		return nil
	}
	return errors.New("committed HA disable blocks operation")
}

func (s *Server) applyPreCopy(ctx context.Context, node int, q HARequest) (HAResult, error) {
	// Same order as HA handoff and backup. Disable abort must also see an
	// interrupted release, even if the name journal has rolled back.
	if q.PreCopy.Direction == "disable" {
		lock, err := lockHADir(ctx, filepath.Join(s.haRoot(), q.Set.ResourceID))
		if err != nil {
			return HAResult{}, err
		}
		defer lock.Close()
		ctx = storage.WithInheritedLock(ctx, lock)
	}
	if q.Action == "precopy-check" || q.Action == "precopy-status" {
		lock, err := storage.OpenNoSymlinks(filepath.Join(s.receiptDir(q.Name), "lock"), unix.O_RDONLY|unix.O_NONBLOCK)
		if err == nil {
			defer lock.Close()
			if err := unix.Flock(int(lock.Fd()), unix.LOCK_SH|unix.LOCK_NB); err != nil {
				return HAResult{}, err
			}
		} else if !errors.Is(err, os.ErrNotExist) || q.Action == "precopy-status" || node == q.Set.Source || q.PreCopy.Direction != "enable" {
			return HAResult{}, err
		}
	} else {
		locked, unlock, err := s.lockNameInherited(ctx, q.Name)
		if err != nil {
			return HAResult{}, err
		}
		defer unlock()
		ctx = locked
	}
	if q.Action == "precopy-abort-check" {
		return s.preCopyAbortCheck(q)
	}
	if err := s.preCopyLocked(ctx, node, q); err != nil {
		return HAResult{}, err
	}
	return HAResult{Set: q.Set, Step: preCopyStep(q.Action), PreCopy: q.PreCopy}, nil
}

// Disable jobs share a replica set. Its identity alone cannot distinguish
// an earlier reservation or abort from the current one.
func (q HARequest) MatchesPreCopy(result HAResult) bool {
	if q.Action == "precopy-abort-check" {
		result.Set.Nodes = [3]HAPlacement{}
	}
	return q.PreCopy != nil && q.PreCopy.Version == 1 && result.PreCopy != nil && *q.PreCopy == *result.PreCopy &&
		result.Step != "" && result.Step == preCopyStep(q.Action) && reflect.DeepEqual(result.Set, q.Set)
}

// The source database can predate the first sync. Recover only placement,
// never a copy base. A purged target can outlive the active name receipt.
func (s *Server) preCopyAbortCheck(q HARequest) (HAResult, error) {
	result := HAResult{Step: preCopyStep(q.Action), Set: q.Set, PreCopy: q.PreCopy}
	p := *q.PreCopy
	p.AbortID = ""
	q.Action, q.PreCopy = "precopy-reserve", &p
	j, err := s.readPreCopy(q.Name)
	if err != nil {
		return HAResult{}, err
	}
	if _, err := j.checkAbort(q, result.PreCopy.AbortID); err != nil {
		return HAResult{}, err
	}
	dir := filepath.Join(s.haRoot(), q.Set.ResourceID)
	if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		return result, nil // abort before reserve is also valid
	}
	r, err := readHARecord(dir)
	if err != nil || !r.matchesPreCopyTarget(q, result.PreCopy.AbortID) {
		return HAResult{}, errors.New("HA pre-copy target binding mismatch")
	}
	if r.Step == "synced" {
		state, err := readHARoundJournal(dir, HARoundRequest{Job: q, Action: "cleanup"})
		if err != nil || state.Final != nil {
			return HAResult{}, errors.Join(err, errors.New("cannot abort HA handoff; check the original commit receipt"))
		}
	}
	purged := r.Step == "purged" && r.Pending == "" && r.RoundTarget.AbortID == result.PreCopy.AbortID
	if !reflect.DeepEqual(j.Active, &q) && !(purged && j.Aborted[q.OperationID].AbortID == result.PreCopy.AbortID) {
		return HAResult{}, errors.New("missing HA pre-copy target reservation")
	}
	// Allow partial placement during reserve. Only an abort-before-reserve
	// tombstone can lack a source placement altogether.
	r.Request.Action = "reserve"
	if r.Request.validate(s.config.HA, q.Set.Source) != nil || !purged && r.Request.Set.Nodes[q.Set.Source].Port == 0 {
		return HAResult{}, errors.New("invalid HA pre-copy target placement")
	}
	result.Set = r.Request.Set
	return result, nil
}

func (r haRecord) matchesPreCopyTarget(q HARequest, abortID string) bool {
	if r.RoundTarget == nil || r.RetainedLocal || r.Digest != "" || r.RoundTarget.AbortID != "" && r.RoundTarget.AbortID != abortID {
		return false
	}
	r.Request.Action, r.Request.Set.Nodes = q.Action, [3]HAPlacement{}
	q.PreCopy = nil
	return reflect.DeepEqual(r.Request, q)
}

// Fence the old role before removing candidates or replacing the name
// journal. Pending also makes older runners reject the former owner/standby.
// The receipt binds the entire reservation, commit ID and final disk digest.
func (s *Server) sealDisable(node int, q HARequest, closed preCopyAbort) error {
	if digest, err := hex.DecodeString(closed.Verified); err != nil || len(digest) != 32 {
		return errors.New("invalid HA release digest")
	}
	dir := filepath.Join(s.haRoot(), q.Set.ResourceID)
	r, err := readHARecord(dir)
	if err != nil {
		return err
	}
	boot, err := hostBootID()
	if err != nil || r.BootID != boot || r.RoundTarget != nil || r.Request.OperationID != q.PreCopy.Previous ||
		node == q.Set.Source && (r.Step != "owned" || q.PreCopy.Owner.BootID != boot) || node != q.Set.Source && r.Step != "standby" {
		return errors.New("HA disable predecessor changed")
	}
	if err := s.matchHAFence(q); err != nil {
		return err
	}
	if r.Disable != nil {
		if *r.Disable != closed || r.Pending != "precopy-release" {
			return errors.New("conflicting HA disable release")
		}
		r.Pending = ""
	}
	q.PreCopy, q.Action = nil, "restore"
	if node != q.Set.Source {
		if err := matchBackupDisks(r.Request, q); err != nil {
			return err
		}
		q.Action, q.Disks = "down", r.Request.Disks
	}
	if _, err := r.next(q, node); err != nil {
		return err
	}
	if r.Disable != nil {
		return syncDirectory(dir)
	}
	r.Disable, r.Pending = &closed, "precopy-release"
	return r.write(dir)
}

func (s *Server) preCopyLocked(ctx context.Context, node int, q HARequest) error {
	j, err := s.readPreCopy(q.Name)
	if err != nil {
		return err
	}
	action, p := q.Action, *q.PreCopy
	proof := q.ReturnProof
	q.ReturnProof = nil
	abortID := p.AbortID
	p.AbortID = ""
	q.Action, q.PreCopy = "precopy-reserve", &p
	release := action == "precopy-release"
	if j.Disable != nil && (!release || !reflect.DeepEqual(j.Disable, &q)) {
		return errors.New("committed HA disable blocks pre-copy")
	}
	if !release && p.Direction == "disable" {
		r, err := readHARecord(filepath.Join(s.haRoot(), q.Set.ResourceID))
		if err != nil || r.Disable != nil || r.Pending == "precopy-release" {
			return errors.Join(err, errors.New("HA disable decision blocks pre-copy"))
		}
	}
	if release {
		closed, err := j.checkAbort(q, abortID)
		if err != nil {
			return err
		}
		if j.Disable == nil && !reflect.DeepEqual(j.Active, &q) {
			return errors.New("missing HA disable reservation")
		}
		if node != q.Set.Source {
			if proof == nil || proof.Commit != abortID || j.Return != nil || j.Disable != nil && closed.Verified != proof.Digest {
				return errors.New("missing or conflicting peer HA release")
			}
			closed.Verified = proof.Digest
		} else if j.Disable == nil {
			if j.Return == nil || j.Return.Parent == "" || j.Return.Dirty || j.Return.ID != abortID ||
				j.Return.Closing != "" && j.Return.Closing != receiptKey("release:"+abortID) {
				return errors.New("missing sealed HA return")
			}
			closed.Verified = j.Return.Data.Digest
		}
		if err := s.sealDisable(node, q, closed); err != nil {
			return err
		}
		return s.finishPreCopy(j, q, closed, true)
	}
	if action == "precopy-abort" {
		if p.Direction == "enable" {
			dir := filepath.Join(s.haRoot(), q.Set.ResourceID)
			if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
				r, err := readHARecord(dir)
				if err != nil || r.Step != "purged" || r.Pending != "" || !r.matchesPreCopyTarget(q, abortID) || r.RoundTarget.AbortID != abortID {
					return errors.New("HA pre-copy target still reserved")
				}
			}
		}
		return s.abortPreCopy(j, q, abortID)
	}
	if _, ok := j.Aborted[q.OperationID]; ok {
		return errors.New("HA pre-copy already aborted")
	}
	if action == "precopy-status" {
		// The resource may already have sealed a disable while the name
		// journal still shows Active. Check both before confirming the rename.
		if !reflect.DeepEqual(j.Active, &q) || j.Return != nil {
			return errors.New("unconfirmed HA pre-copy reservation")
		}
		if err := s.checkPreCopy(ctx, node, q); err != nil {
			return err
		}
		return syncColdStateDir(s.receiptDir(q.Name))
	}
	if j.Active != nil {
		if !reflect.DeepEqual(*j.Active, q) {
			return errors.New("conflicting HA pre-copy reservation")
		}
		if action == "precopy-reserve" {
			if p.Direction == "enable" {
				if _, err := os.Lstat(filepath.Join(s.haRoot(), q.Set.ResourceID)); !errors.Is(err, os.ErrNotExist) {
					return errors.New("HA pre-copy target already exists")
				}
			}
			return syncDirectory(s.receiptDir(q.Name))
		}
	}
	leave, err := s.receives.Enter(nil)
	if err != nil {
		return err
	}
	defer leave()
	if err := s.checkPreCopy(ctx, node, q); err != nil || action == "precopy-check" {
		return err
	}
	if q.PreCopy.Direction == "disable" {
		if err := s.dropHAReference(ctx, filepath.Join(s.haRoot(), q.Set.ResourceID), false); err != nil {
			return err
		}
	}
	j.Active = &q
	return atomicColdJSON(s.preCopyPath(q.Name), j, 0600)
}

func (j preCopyJournal) checkAbort(q HARequest, abortID string) (preCopyAbort, error) {
	b, err := json.Marshal(q)
	if err != nil {
		return preCopyAbort{}, err
	}
	closed := preCopyAbort{Digest: receiptKey(string(b)), AbortID: abortID}
	if old, ok := j.Aborted[q.OperationID]; ok && (old.Digest != closed.Digest || old.AbortID != "" && old.AbortID != abortID) {
		return preCopyAbort{}, errors.New("conflicting HA pre-copy abort")
	}
	closed.Verified = j.Aborted[q.OperationID].Verified
	if j.Active != nil && j.Active.OperationID == q.OperationID && !reflect.DeepEqual(*j.Active, q) {
		return preCopyAbort{}, errors.New("HA pre-copy abort binding mismatch")
	}
	return closed, nil
}

func (s *Server) abortPreCopy(j preCopyJournal, q HARequest, abortID string) error {
	closed, err := j.checkAbort(q, abortID)
	if err != nil {
		return err
	}
	return s.finishPreCopy(j, q, closed, false)
}

func (s *Server) finishPreCopy(j preCopyJournal, q HARequest, closed preCopyAbort, release bool) error {
	abortID := closed.AbortID
	if j.Active != nil && j.Active.OperationID == q.OperationID {
		if j.Return != nil {
			// Even a crash after the first unlink must exclude a receipt
			// replay. A displaced owner may be closed without a client ID.
			closing := receiptKey(abortID)
			if release {
				closing = receiptKey("release:" + abortID)
			}
			if j.Return.Closing != "" && j.Return.Closing != closing && abortID != "" {
				return errors.New("conflicting HA return cleanup")
			}
			j.Return.Closing = closing
			if err := s.saveHAReturn(j); err != nil {
				return err
			}
			if err := s.removeHAReturn(q); err != nil {
				return err
			}
			j.Return, j.Version = nil, 1
		}
		j.Active = nil
	}
	if release {
		// Publish the successor fence atomically with clearing Active on both hosts.
		j.Disable, j.Version = &q, 3
	}
	j.Aborted[q.OperationID] = closed
	return atomicColdJSON(s.preCopyPath(q.Name), j, 0600)
}

// Only after the ordinary fenced takeover checks, before promotion. The
// coordinator can still attach its abort ID to this exact tombstone later.
func (s *Server) invalidatePreCopy(q HARequest) error {
	j, err := s.readPreCopy(q.Name)
	if err != nil || j.Active == nil {
		return err
	}
	if j.Active.PreCopy.Direction != "disable" || j.Active.fence() != q.fence() || j.Active.Generation+1 != q.Generation {
		return errors.New("HA takeover pre-copy binding mismatch")
	}
	return s.abortPreCopy(j, *j.Active, "")
}

var checkPreCopyPeerClaims = haSourceRequest.checkClaims

func (s *Server) checkPreCopy(ctx context.Context, node int, q HARequest) error {
	if _, err := os.Lstat(s.ramStateDir(q.Name)); !errors.Is(err, os.ErrNotExist) {
		return errors.New("HA pre-copy requires absent RAM state")
	}
	if err := s.coldDeletionFence(ColdRequest{Name: q.Name, InstanceID: q.InstanceID}); err != nil {
		return err
	}
	// Migration streams can outlive their name lock. Probe without waiting
	// under that lock, since new streams acquire the locks in reverse order.
	for _, file := range []string{"migration-source.lock", "migration-target.lock"} {
		f, err := storage.OpenNoSymlinks(filepath.Join(s.receiptDir(q.Name), file), unix.O_RDONLY|unix.O_NONBLOCK)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		defer f.Close()
		if err := unix.Flock(int(f.Fd()), unix.LOCK_SH|unix.LOCK_NB); err != nil {
			return err
		}
	}
	boot, err := hostBootID()
	if err != nil {
		return err
	}
	if q.PreCopy.Direction == "disable" {
		dir := filepath.Join(s.haRoot(), q.Set.ResourceID)
		r, err := readHARecord(dir)
		if err != nil {
			return err
		}
		old := r.Request
		if r.BootID != boot || r.Pending != "" || old.OperationID != q.PreCopy.Previous || old.Generation != q.Generation ||
			old.fence() != q.fence() || matchBackupDisks(old, q) != nil {
			return errors.New("HA pre-copy ownership or standby mismatch")
		}
		if node == q.Set.Source {
			if r.Step != "owned" || !slices.Equal(old.Disks, q.Disks) || old.Action != "owned" && old.Action != "acquire" && old.Action != "recover-owner" {
				return errors.New("HA pre-copy requires the current owner")
			}
		} else if r.Step != "standby" || old.Action != "standby" && old.Action != "switch-standby" && old.Action != "recover-standby" {
			return errors.New("HA pre-copy requires the current standby")
		}
		if err := s.matchHAFence(q); err != nil {
			return err
		}
		if err := s.recoverBackupIntent(dir, true); err != nil {
			return err
		}
	} else {
		if _, err := os.Lstat(filepath.Join(s.haRoot(), q.Set.ResourceID)); !errors.Is(err, os.ErrNotExist) {
			return errors.New("HA pre-copy requires a fresh resource")
		}
		if _, err := os.Lstat(s.haFencePath(q.Name)); !errors.Is(err, os.ErrNotExist) {
			return errors.New("existing HA start fence")
		}
	}
	if node != q.Set.Source {
		peer := haSourceRequest{Name: q.Name, Blocks: map[string]BlockVolume{}}
		if _, err := os.Stat(s.receiptDir(q.Name)); errors.Is(err, os.ErrNotExist) {
			return s.verifyHASource(ctx, peer)
		}
		if err := s.storageIdleLocked(q.Name); err != nil || q.PreCopy.Direction != "enable" {
			return err
		}
		return checkPreCopyPeerClaims(peer, ctx, nil, 0)
	}
	return s.checkPreCopyGuest(ctx, q, boot)
}

func (s *Server) checkPreCopyGuest(ctx context.Context, q HARequest, boot string) error {
	guest, err := s.activeReceipt(q.Name)
	if err != nil {
		return err
	}
	if q.PreCopy.Direction == "enable" {
		q.Set.ResourceID, q.Generation = "", 0
	}
	if !q.PreCopy.Owner.matches(guest, q, boot) || guest.SaveState || guest.RAMCache || guest.CacheStopID != "" {
		return errors.New("HA pre-copy live start mismatch")
	}
	if q.PreCopy.Direction == "enable" {
		root := q.Disks[0].Block
		if guest.RootLV != (root.Token != "") || guest.RootLV && (guest.RootFS == nil || *guest.RootFS != root) {
			return errors.New("HA pre-copy root mismatch")
		}
	}
	var volumes []string
	for _, d := range q.Disks[1:] {
		if d.Attached {
			volumes = append(volumes, d.ID)
		}
	}
	if !slices.Equal(guest.Volumes, volumes) {
		return errors.New("HA pre-copy attached disk mismatch")
	}
	if err := s.validateRuntime(*guest); err != nil || q.PreCopy.Direction == "disable" {
		return err
	}
	jail, err := resolveJailerRuntimePaths(s.config.JailerBaseDir, s.config.FirecrackerBinary, q.Name)
	if err != nil {
		return err
	}
	mounted := make(map[string]string)
	for _, d := range q.Disks {
		if d.Attached {
			mounted[d.ID] = filepath.Join(jail.RootDir, fmt.Sprintf("drive-%d", len(mounted)))
		}
	}
	return q.sourceClaims().checkClaims(ctx, mounted, guest.PID)
}
