package vmrunner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"time"

	"srv/internal/storage"
	"srv/internal/transfer"
)

const haReturnEndpoint = "/vm/ha-return-v1"

type haReturnRequest struct {
	Job    HARequest
	ID     string
	Round  int64
	Parent string // empty for a live receipt; last confirmed digest for final
}

type haReturnState struct {
	ID, Parent string
	Round      int64
	Dirty      bool
	Closing    string
	Candidates []haImageIdentity
	Data       HADataResult
	Checksum   string
}

func (r haReturnState) checksum(job *HARequest) string {
	r.Checksum = ""
	b, _ := json.Marshal([]any{job, r})
	return receiptKey(string(b))
}

func (r haReturnState) valid(job *HARequest) bool {
	return job != nil && job.PreCopy != nil && job.PreCopy.Direction == "disable" && canonicalColdUUID(job.OperationID) &&
		canonicalColdUUID(r.ID) && r.Round >= 0 && r.Checksum == r.checksum(job) &&
		len(r.Candidates) <= len(job.Disks) &&
		(r.Dirty || len(r.Candidates) == len(job.Disks) && len(r.Data.Digest) == 64 && len(r.Data.Disks) == len(job.Disks))
}

func (s *Server) saveHAReturn(j preCopyJournal) error {
	// Older runners must not discard the dirty marker or release the name
	// without cleaning the private files.
	j.Version = 2
	j.Return.Checksum = j.Return.checksum(j.Active)
	return atomicColdJSON(s.preCopyPath(j.Name), j, 0600)
}

func (c *Client) HAReturnReceipt(ctx context.Context, job HARequest, id string, round int64) (*HADataResult, error) {
	return c.haReturn(ctx, haReturnRequest{Job: job, ID: id, Round: round})
}

func (c *Client) FinalHAReturn(ctx context.Context, job HARequest, id string, round int64, digest string) (HADataResult, error) {
	if len(digest) != 64 || round <= 0 {
		return HADataResult{}, errors.New("missing HA return parent")
	}
	data, err := c.haReturn(ctx, haReturnRequest{job, id, round, digest})
	if err != nil || data == nil {
		return HADataResult{}, errors.Join(err, errors.New("missing final HA return receipt"))
	}
	return *data, nil
}

func (c *Client) haReturn(ctx context.Context, req haReturnRequest) (*HADataResult, error) {
	var res HAResult
	if err := c.post(ctx, haReturnEndpoint, req, &res); err != nil {
		return nil, err
	}
	if res.RoundID != req.ID || res.RoundAction != req.Parent || !reflect.DeepEqual(res.Set, req.Job.Set) ||
		res.Data != nil && (len(res.Data.Digest) != 64 || len(res.Data.Disks) != len(req.Job.Disks)) {
		return nil, errors.New("wrong HA return receipt")
	}
	return res.Data, nil
}

func (s *Server) handleHAReturn(w http.ResponseWriter, r *http.Request) {
	var req haReturnRequest
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	d.DisallowUnknownFields()
	if r.Method != http.MethodPost || d.Decode(&req) != nil || d.Decode(new(any)) != io.EOF {
		respondError(w, 400, errors.New("invalid HA return request"))
		return
	}
	data, err := s.runHAReturn(r.Context(), req, nil)
	if err != nil {
		respondError(w, 409, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(HAResult{Set: req.Job.Set, RoundID: req.ID, RoundAction: req.Parent, Data: data})
}

type haReturnCapture func(context.Context, *haBackupIntent, func(context.Context, []pinnedSnapshot) error) error

func (s *Server) captureHAReturn(ctx context.Context, b haCaptureRequest, capture haReturnCapture) error {
	q := b.Binding
	if b.Stream || b.Owner != q.PreCopy.Owner || b.SeriesID != q.PreCopy.Series || b.ManifestID != q.OperationID {
		return errors.New("invalid private HA capture")
	}
	_, err := s.runHAReturn(ctx, haReturnRequest{Job: q, ID: b.JobID, Round: b.Slot}, func(ctx context.Context, dir string, copySet func(context.Context, []haCopyFile) error) error {
		intent := haBackupIntent{HALiveBackup: b.HALiveBackup, Phase: "reserved", Started: time.Now().UTC()}
		current, err := s.inspectHAOwner(ctx, StartRequest{Name: q.Name, InstanceID: q.InstanceID, HAResource: q.Set.ResourceID, HAGeneration: q.Generation}, false, &intent)
		if err != nil {
			return err
		}
		// Recovery requires the real ownership receipt, not the preparation.
		intent.Binding = current
		if err := atomicColdJSON(filepath.Join(dir, "backup-v1.json"), intent, 0600); err != nil {
			return err
		}
		err = capture(ctx, &intent, func(ctx context.Context, pins []pinnedSnapshot) error {
			files := make([]haCopyFile, len(pins))
			for i, pin := range pins {
				f, ok := pin.file.(*os.File)
				if !ok || f == nil {
					return errors.New("missing pinned HA return snapshot")
				}
				files[i] = haCopyFile{file: f, pool: s.config.HA.Data[q.Set.Source].Pool}
			}
			return copySet(ctx, files)
		})
		if intent.Phase == "reserved" {
			return errors.Join(err, s.recoverBackupIntent(dir, false))
		}
		return err
	})
	return err
}

type haReturnSource func(context.Context, string, func(context.Context, []haCopyFile) error) error

// Lock order matches ordinary capture and restore. The name lock also
// serializes abort and fenced takeover with publication of the whole set.
func (s *Server) runHAReturn(ctx context.Context, req haReturnRequest, live haReturnSource) (*HADataResult, error) {
	q := req.Job
	node, err := s.haNode()
	if err != nil || s.haMaintenance || node != q.Set.Source || q.Action != "precopy-reserve" || q.PreCopy == nil || q.PreCopy.Direction != "disable" ||
		q.validate(s.config.HA, node) != nil || !canonicalColdUUID(req.ID) || req.ID == q.OperationID || req.Round < 0 {
		return nil, errors.New("invalid HA return binding")
	}
	dir := filepath.Join(s.haRoot(), q.Set.ResourceID)
	lock, err := lockHADir(ctx, dir)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	ctx, unlock, err := s.lockNameInherited(storage.WithInheritedLock(ctx, lock), q.Name)
	if err != nil {
		return nil, err
	}
	defer unlock()
	j, err := s.readPreCopy(q.Name)
	if err != nil || !reflect.DeepEqual(j.Active, &q) {
		return nil, errors.New("missing HA return reservation")
	}
	if err := s.matchHAFence(q); err != nil {
		return nil, err
	}
	if _, err := os.Lstat(s.ramStateDir(q.Name)); !errors.Is(err, os.ErrNotExist) {
		return nil, errors.New("HA return requires absent RAM state")
	}
	boot, err := hostBootID()
	if err != nil || boot != q.PreCopy.Owner.BootID {
		return nil, errors.New("HA return boot changed")
	}
	r, err := readHARecord(dir)
	if err != nil || r.BootID != boot || r.Step != "owned" || r.Pending != "" || r.Request.OperationID != q.PreCopy.Previous || r.RoundTarget != nil ||
		r.Request.Action != "owned" && r.Request.Action != "acquire" && r.Request.Action != "recover-owner" {
		return nil, errors.New("HA return owner changed")
	}
	old := r.Request
	old.OperationID, old.Action, old.PreCopy = q.OperationID, q.Action, q.PreCopy
	if !reflect.DeepEqual(old, q) {
		return nil, errors.New("HA return mapping changed")
	}
	if err := s.recoverBackupIntent(dir, true); err != nil {
		return nil, err
	}
	final := req.Parent != ""
	if final {
		o := q.PreCopy.Owner
		guest, err := s.readReceipt(StartResultRequest{q.Name, q.InstanceID, o.RequestID, boot})
		if err != nil || guest == nil || guest.State != "closed" || guest.PID != o.PID || guest.Ticks != o.Ticks || guest.HAResource != q.Set.ResourceID || guest.HAGeneration != q.Generation {
			return nil, errors.New("missing stopped HA return owner")
		}
		if ticks, err := processTicks(o.PID); !errors.Is(err, os.ErrNotExist) && (err != nil || ticks == o.Ticks) {
			return nil, errors.New("HA return owner may still be running")
		}
		if err := s.storageIdleLocked(q.Name); err != nil {
			return nil, err
		}
	} else if err := s.checkPreCopyGuest(ctx, q, boot); err != nil {
		return nil, err
	}
	var parent string
	if prev := j.Return; prev != nil {
		if prev.Dirty || prev.Closing != "" {
			return nil, errors.New("interrupted HA return; abort required")
		}
		if err := s.checkReturnCandidates(q, prev); err != nil {
			return nil, err
		}
		if prev.ID == req.ID && prev.Round == req.Round && prev.Parent == req.Parent && live == nil {
			return &prev.Data, syncDirectory(s.receiptDir(q.Name))
		}
		if prev.Parent != "" || prev.ID == req.ID || prev.Round+1 != req.Round {
			return nil, errors.New("stale HA return round")
		}
		parent = prev.Data.Digest
	} else if req.Round != 0 {
		return nil, errors.New("missing HA return round")
	}
	if final && parent != req.Parent {
		return nil, errors.New("wrong HA return parent")
	}
	if !final && live == nil {
		return nil, nil
	}
	if s.transfers != nil {
		if !final {
			pool := s.config.HA.Data[q.Set.Source].Pool
			if err := checkHAReturnDeadline(s.transfers.Budget, pool, q.Set.Sizes, parent != ""); err != nil {
				return nil, err
			}
		}
		ctx = s.transfers.Budget.Context(ctx, "")
	}
	leave, err := s.receives.Enter(nil)
	if err != nil {
		return nil, err
	}
	defer leave()
	acquire := storage.AcquirePayload
	if final {
		acquire = storage.TryPayload
	}
	ctx, release, err := acquire(ctx, filepath.Dir(s.config.InstancesDir))
	if err != nil {
		return nil, err
	}
	defer release()
	if err := s.returnCapacity(ctx, q, true); err != nil {
		return nil, err
	}
	return s.performHAReturn(ctx, req, j, live)
}

// compareHAReturn serializes the candidate scans around the copy, even
// when snapshots and candidates have separate read buckets. During copy
// the independent read and write buckets can refill concurrently.
func checkHAReturnDeadline(b transfer.Budget, pool string, sizes []int64, delta bool) error {
	candidate := b.Rates[""]
	source, ok := b.Rates[pool]
	if !ok {
		source = candidate
	}
	var total int64
	for _, size := range sizes {
		total += size // haCopyLayout validated the packed size
	}
	// Compare exact seconds without multiplying bytes by passes or nanoseconds.
	seconds := func(rate int64) *big.Rat {
		if rate <= 0 {
			return new(big.Rat)
		}
		return big.NewRat(total, rate)
	}
	copyTime := seconds(source[transfer.Read])
	scans := seconds(candidate[transfer.Read]) // flushed readback
	if delta {
		scans.Add(scans, scans) // rebuild parent index; writes may be zero
	} else if write := seconds(candidate[transfer.Write]); write.Cmp(copyTime) > 0 {
		copyTime = write
	}
	if scans.Add(scans, copyTime).Cmp(big.NewRat(int64(HAStreamTimeout), int64(time.Second))) >= 0 {
		return fmt.Errorf("live HA return cannot fit %s stream timeout at configured disk I/O limits", HAStreamTimeout)
	}
	return nil
}

func (s *Server) performHAReturn(ctx context.Context, req haReturnRequest, j preCopyJournal, live haReturnSource) (*HADataResult, error) {
	q := req.Job
	var parent string
	next := &haReturnState{ID: req.ID, Round: req.Round, Parent: req.Parent, Dirty: true}
	if prev := j.Return; prev != nil {
		parent, next.Candidates = prev.Data.Digest, prev.Candidates
	}
	j.Return = next
	if err := s.saveHAReturn(j); err != nil {
		return nil, err
	}
	copySet := func(ctx context.Context, src []haCopyFile) error {
		data, err := s.copyHAReturn(ctx, j, src, parent)
		j.Return.Data = data
		return err
	}
	var err error
	if req.Parent != "" {
		err = s.withHAPrimary(ctx, q, func(ctx context.Context) error {
			_, err := s.haOwned(ctx, StartRequest{Name: q.Name, InstanceID: q.InstanceID, HAResource: q.Set.ResourceID, HAGeneration: q.Generation}, true)
			return err
		}, copySet)
	} else {
		err = live(ctx, filepath.Join(s.haRoot(), q.Set.ResourceID), copySet)
	}
	if err != nil || ctx.Err() != nil || j.Return.Data.Digest == "" {
		return nil, errors.Join(err, ctx.Err(), errors.New("HA return incomplete"))
	}
	if err := s.returnCapacity(ctx, q, true); err != nil {
		return nil, err
	}
	if err := s.checkReturnCandidates(q, j.Return); err != nil {
		return nil, err
	}
	j.Return.Dirty = false
	return &j.Return.Data, s.saveHAReturn(j)
}
