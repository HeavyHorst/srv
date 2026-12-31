package provision

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
	"srv/internal/model"
	"srv/internal/offsite"
	"srv/internal/storage"
	"srv/internal/vmrunner"
)

type haOffsiteRunner interface {
	BackupHA(context.Context, vmrunner.HARequest, func(io.Reader) error) error
}

type haReferenceConfirmer interface {
	ConfirmHAReference(context.Context, vmrunner.HALiveBackup, []string) error
}

type haCapture struct {
	runner haOffsiteRunner
	q      vmrunner.HARequest
	inst   model.Instance
	policy string
	owner  *vmrunner.HALiveOwner
}

// The caller holds the instance lock. Never consult the old local disk layout,
// which may be stale on the original owner and absent after a handoff.
func (p *Provisioner) haOffsite(ctx context.Context, expected model.Instance, freeze []string) (*haCapture, error) {
	h, err := p.haBackupOwner(ctx, expected, freeze)
	if err == nil && h != nil && h.owner != nil {
		return nil, errors.New("live HA backup requires a coordinated capture")
	}
	return h, err
}

func (p *Provisioner) haBackupOwner(ctx context.Context, expected model.Instance, freeze []string) (*haCapture, error) {
	mode := haStoppedCapture
	if len(freeze) > 0 {
		mode = haLiveCapture
	}
	return p.inspectHABackupOwner(ctx, expected, mode)
}

type haBackupMode int

const (
	haStoppedCapture haBackupMode = iota
	haLiveCapture
	haMaintenance
)

func (p *Provisioner) inspectHABackupOwner(ctx context.Context, expected model.Instance, mode haBackupMode) (*haCapture, error) {
	op, err := p.localHA(ctx, expected)
	if err == nil && op.ID == "" {
		// Only in-process runners can lack this method. A production client
		// must check even after both daemons have lost their HA config.
		r, ok := p.vmRunner.(interface {
			CheckHAUnbound(context.Context, string) error
		})
		if !ok && p.cfg.HA != nil || ok && r.CheckHAUnbound(ctx, expected.Name) != nil {
			return nil, errors.New("runner cannot confirm absence of HA backup fence")
		}
	}
	if err != nil || op.ID == "" {
		return nil, err
	}
	inst, err := p.requireBackupVM(ctx, expected.Name)
	if err != nil || inst.ID != expected.ID || inst.BackupSeries() != expected.BackupSeries() || inst.StopSaveState || inst.RootFSMove != "" {
		return nil, errors.New("HA backup owner changed or pending storage operation")
	}
	var owner *vmrunner.HALiveOwner
	if mode == haStoppedCapture || mode == haMaintenance && expected.State == model.StateStopped {
		if inst.State != model.StateStopped || inst.FirecrackerPID != 0 {
			return nil, errors.New("HA backup requires the same stopped owner in a maintenance window")
		}
	} else {
		if inst.State != model.StateReady || inst.FirecrackerPID <= 1 {
			return nil, ErrFreezeStopped
		}
		if expected.State != inst.State || expected.StartRequestID != inst.StartRequestID || expected.StartBootID != inst.StartBootID || expected.FirecrackerPID != inst.FirecrackerPID || inst.StartRequestID == "" || inst.StartBootID == "" {
			return nil, errors.New("live HA start identity changed")
		}
		// Only a new live capture needs the full boot artifact comparison.
		// Maintenance probes the actual running boot before each deletion.
		if mode == haLiveCapture {
			if _, err := p.checkHAStart(ctx, inst, op); err != nil {
				return nil, err
			}
		}
		live, err := vmrunner.ObserveHALiveOwner(inst.StartRequestID, inst.StartBootID, inst.FirecrackerPID)
		if err != nil {
			return nil, errors.New("cannot observe live HA owner")
		}
		owner = &live
	}
	if err := p.checkMigrationOwnership(ctx, inst); err != nil {
		return nil, err
	}
	if err := p.upgradeFence(inst.Name); err != nil {
		return nil, err
	}
	if err := p.ramStateFence(inst.Name); err != nil {
		return nil, err
	}
	var b haEnvelope
	if json.Unmarshal([]byte(op.Payload), &b) != nil {
		return nil, errors.New("invalid HA backup binding")
	}
	q := b.Request
	policy, err := HABackupBinding(inst, q, b.Config)
	if err != nil {
		return nil, err
	}
	if p.cfg.HA == nil || op.Topology != p.cfg.HA.Digest() || q.Set.Topology != op.Topology ||
		q.Set.ResourceID != op.ResourceID || q.Generation != op.Generation ||
		len(q.Disks) == 0 || len(q.Disks) != len(q.Set.Sizes) ||
		q.Set.Sizes[0] != inst.RootFSSizeBytes || q.Disks[0].ID != vmrunner.RootClaimID(inst.ID) {
		return nil, errors.New("HA backup binding changed")
	}
	if owner != nil {
		return &haCapture{q: q, inst: inst, policy: policy, owner: owner}, nil
	}
	r, ok := p.vmRunner.(haOffsiteRunner)
	if !ok {
		return nil, errors.New("runner lacks HA backup support")
	}
	// Probe before opening the store: even an already published slot or a
	// configured dump command requires the current boot's ownership proof.
	if err := r.BackupHA(ctx, q, nil); err != nil {
		return nil, errors.New("runner cannot confirm stopped HA owner")
	}
	return &haCapture{runner: r, q: q, inst: inst, policy: policy}, nil
}

var ErrHAPublishReceipt = errors.New("could not finalize the local HA publication receipt; check the receipt before retrying")

type haPublication struct {
	StoreID, JobID, SHA256 string
	Manifest               offsite.Info
}

// Protect the lookup key too: a damaged manifest ID must never turn a
// completed write into a convincing negative lookup.
type haJournal struct {
	Publication haPublication
	Checksum    string
}

func (pub haPublication) journal() haJournal {
	b, _ := json.Marshal(pub)
	return haJournal{pub, fmt.Sprintf("%x", sha256.Sum256(b))}
}

// Lock the inode before making it visible, and hold it through PUT, any SSH
// reconnect and final cleanup. Recovery never waits on an active writer.
func writeHAJournal(path string, pub haPublication) (*os.File, error) {
	f, err := os.CreateTemp(filepath.Dir(path), ".ha-publish-*")
	if err != nil {
		return nil, err
	}
	defer os.Remove(f.Name())
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err == nil {
		err = json.NewEncoder(f).Encode(pub.journal())
	}
	if err == nil {
		err = f.Sync()
	}
	if err == nil {
		err = os.Link(f.Name(), path) // no replacement of an unresolved receipt
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, storage.SyncPath(filepath.Dir(path))
}

func removeHAJournal(path string, f *os.File) error {
	st, err := f.Stat()
	current, e := os.Lstat(path)
	if err != nil || e != nil || !os.SameFile(st, current) {
		return ErrHAPublishReceipt
	}
	return errors.Join(os.Remove(path), storage.SyncPath(filepath.Dir(path)))
}

func (p *Provisioner) HAPublicationPending(storeID, series string) bool {
	_, err := os.Lstat(p.haPublishReceipt(storeID, series))
	return !errors.Is(err, os.ErrNotExist)
}

// Include manual stores and receipts whose binding has since moved away.
func HAPublicationJournals(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "ha-publish-") && strings.HasSuffix(entry.Name(), ".json") {
			paths = append(paths, filepath.Join(dir, entry.Name()))
		}
	}
	return paths, nil
}

func (p *Provisioner) RecoverHAPublications(ctx context.Context, storesPath string) error {
	paths, result := HAPublicationJournals(p.cfg.StateDir())
	for _, path := range paths {
		if err := p.resolveHAJournal(ctx, path, storesPath, nil); err != nil {
			result = errors.Join(result, fmt.Errorf("%s: %w", filepath.Base(path), err))
		}
	}
	return result
}

// Journals are immutable once linked. Status can identify even a manual
// publication while its writer holds the lock or the store is unavailable.
// A nil result means we cannot exclude a pending publication on this host.
func HAPublicationInstances(paths []string) map[string]bool {
	ids := make(map[string]bool)
	for _, path := range paths {
		f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil
		}
		pub, err := readHAJournal(f)
		f.Close()
		if err != nil || pub.Manifest.InstanceID == "" {
			return nil
		}
		ids[pub.Manifest.InstanceID] = true
	}
	return ids
}

func (p *Provisioner) resolveHAJournal(ctx context.Context, path, storesPath string, s *offsite.Store) error {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return errors.New("HA publication writer active or journal lock unavailable")
	}
	pub, err := readHAJournal(f)
	if err != nil {
		return err
	}
	if s == nil {
		s, err = offsite.OpenPublicationStore(storesPath, pub.StoreID)
		if err != nil {
			return err
		}
	}
	found, err := s.ResolvePublication(ctx, pub.StoreID, pub.Manifest, pub.SHA256)
	if err != nil {
		return fmt.Errorf("unresolved HA publication %s: %w", pub.Manifest.ID, err)
	}
	// The journal proves the store outcome, not the runner's snapshot
	// binding. Leave unconfirmed candidates for disposal before the next cut.
	if err := removeHAJournal(path, f); err != nil {
		return err
	}
	if p.log != nil {
		p.log.Info("resolved HA publication", "manifest", pub.Manifest.ID, "slot", pub.Manifest.Slot, "published", found)
	}
	return nil
}

func readHAJournal(f *os.File) (haPublication, error) {
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0077 != 0 || st.Size() > 64<<10 {
		return haPublication{}, errors.New("invalid HA publication journal file")
	}
	var j haJournal
	b, err := io.ReadAll(io.LimitReader(f, 64<<10))
	if err != nil || int64(len(b)) != st.Size() || json.Unmarshal(b, &j) != nil || j != j.Publication.journal() {
		return haPublication{}, errors.New("invalid or legacy HA publication journal")
	}
	pub := j.Publication
	if filepath.Base(f.Name()) != "ha-publish-"+offsiteScope(pub.StoreID, pub.Manifest.SeriesID)+".json" || uuid.Validate(pub.JobID) != nil {
		return haPublication{}, errors.New("HA publication scope mismatch")
	}
	return pub, nil
}

var ErrHAReadWindow = errors.New("HA read window insufficient")

// Local forecast only. Losing this sample reverts to the 30-minute window;
// neither publication nor recovery depends on it.
type haReadSample struct {
	At  time.Time
	BPS int64
}

func (p *Provisioner) haReadSamplePath(storeID, pool string, remote bool) string {
	scope := offsiteScope(storeID, fmt.Sprintf("%s:%s:%t", p.cfg.Hostname, pool, remote))
	return filepath.Join(p.cfg.StateDir(), "ha-read-"+scope+".json")
}

func measuredHARead(path string) int64 {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return 0
	}
	defer f.Close()
	var sample haReadSample
	data, err := io.ReadAll(io.LimitReader(f, 513))
	if err != nil || len(data) > 512 || json.Unmarshal(data, &sample) != nil || sample.BPS <= 0 || sample.At.After(time.Now()) || time.Since(sample.At) > 7*24*time.Hour {
		return 0
	}
	return sample.BPS
}

// The caller already holds the instance lock. Never reacquire it from the store callback.
func (p *Provisioner) createHAOffsite(ctx context.Context, h *haCapture, freeze []string, s *offsite.Store, storeID string, opts offsite.CreateOptions) (offsite.Info, error) {
	if opts.Slot != 0 {
		if err := h.checkPolicy(opts.PolicyHash); err != nil {
			return offsite.Info{}, OffsiteBlocked{err}
		}
	}
	opts.SeriesID = h.inst.BackupSeries()
	if h.owner == nil {
		return s.CreateFullSeries(ctx, h.inst.Name, storeID, opts, func(_ offsite.Info, save offsite.SaveDisk) (json.RawMessage, error) {
			return h.capture(ctx, save)
		})
	}
	r, ok := p.vmRunner.(liveHARunner)
	if !ok || storeID == "" {
		return offsite.Info{}, OffsiteBlocked{errors.New("live HA backup requires an initialized store and compatible runner")}
	}
	if opts.JobID == "" {
		opts.JobID = uuid.NewString()
	}
	b := vmrunner.HALiveBackup{Binding: h.q, Owner: *h.owner, JobID: opts.JobID, SeriesID: opts.SeriesID, StoreID: storeID, PolicyHash: opts.PolicyHash, Slot: opts.Slot}
	supported, framed, err := r.ProbeHALive(ctx, b)
	if err != nil {
		return offsite.Info{}, OffsiteBlocked{errors.New("runner cannot confirm synchronized live HA owner")}
	}
	if h.q.Set.Source < 0 || h.q.Set.Source >= len(p.cfg.HA.Data) {
		return offsite.Info{}, OffsiteBlocked{errors.New("invalid HA backup source")}
	}
	pool := p.cfg.HA.Data[h.q.Set.Source].Pool
	samplePath := p.haReadSamplePath(storeID, pool, s.Remote())
	if err := CheckHAHook(freeze); err != nil {
		return offsite.Info{}, OffsiteBlocked{err}
	}
	checkOwner := func(ctx context.Context) error {
		current, err := p.haBackupOwner(ctx, h.inst, freeze)
		if err != nil || current == nil || current.owner == nil || *current.owner != b.Owner || !reflect.DeepEqual(current.q, b.Binding) {
			return errors.New("live HA owner changed during backup")
		}
		if b.Slot != 0 {
			return current.checkPolicy(b.PolicyHash)
		}
		return nil
	}
	var captured, confirmed time.Time
	fullScan := true
	var indexes map[string]string
	var publishing *os.File
	journal := p.haPublishReceipt(storeID, opts.SeriesID)
	opts.Live = &offsite.LivePublication{
		BeforeDump: func() error {
			measured := measuredHARead(samplePath)
			window, err := vmrunner.PlanHARead(ctx, pool, b.Binding.Set.Sizes, s.Remote(), measured, supported)
			if err != nil {
				return OffsiteBlocked{fmt.Errorf("%w: %v", ErrHAReadWindow, err)}
			}
			b.Window = window
			if measured == 0 && p.log != nil {
				p.log.Info("no recent HA full scan measurement; using 30-minute read window", "pool", pool, "store", storeID)
			}
			return nil
		},
		Confirmed: func(at time.Time, hashes map[string]string) {
			confirmed, indexes = at, hashes
		},
		CapturedAt: func() time.Time { return captured },
		Record: func(info offsite.Info, digest string) error {
			if captured.IsZero() || !info.CreatedAt.Equal(captured) || info.ID != b.ManifestID || info.InstanceID != h.inst.ID || info.SeriesID != b.SeriesID || info.PolicyHash != b.PolicyHash || info.Slot != b.Slot {
				return errors.New("HA manifest does not match the completed capture")
			}
			var err error
			publishing, err = writeHAJournal(journal, haPublication{storeID, b.JobID, digest, info})
			return err
		},
		BeforePublish: func(ctx context.Context, _ offsite.Info) error {
			if err := checkOwner(ctx); err != nil {
				return err
			}
			probe := b
			probe.ManifestID, probe.Window, probe.Delta = "", nil, nil
			_, _, err := r.ProbeHALive(ctx, probe)
			return err
		},
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	b.RetainReference = opts.Incremental
	for _, size := range b.Binding.Set.Sizes {
		b.RetainReference = b.RetainReference && offsite.FitsIndex(size, true)
	}
	switch {
	case !opts.Incremental:
		opts.Live.FullScanReason = "incremental disabled"
	case !b.RetainReference:
		opts.Live.FullScanReason = "delta index limit exceeded"
	case !framed:
		opts.Live.FullScanReason = "legacy runner"
	}
	opts.Incremental = framed && b.RetainReference
	info, err := s.CreateHASeries(ctx, h.inst.Name, storeID, opts, func(info offsite.Info, save offsite.SaveDisk, delta *offsite.DeltaWriter) (json.RawMessage, error) {
		if err := checkOwner(ctx); err != nil {
			return nil, err
		}
		b.ManifestID = info.ID
		if delta != nil {
			b.Delta = h.deltaRequest(delta)
		}
		at, err := CaptureHALive(ctx, r, b, h.inst.GuestMAC, freeze, func(at, until time.Time, src io.Reader) error {
			// A stalled store may be blocked inside Put, not reading the runner.
			timer := time.AfterFunc(time.Until(until), cancel)
			defer timer.Stop()
			captured = at
			if b.Delta == nil {
				return h.saveDisks(ctx, src, save)
			}
			var full bool
			return vmrunner.ReadHADisks(src, b, at, func(i int, mode string) error {
				full = mode == "full"
				if full {
					return nil
				}
				fullScan = fullScan && mode != "delta"
				return delta.Begin(offsiteKey(h.inst, h.q.Disks[i].ID), h.q.Set.Sizes[i], mode == "delta")
			}, func(i int, offset, length int64, data io.Reader) error {
				if full {
					// ReadHADisks requires exactly one whole-disk range.
					return h.saveDisk(i, data, save)
				}
				return delta.Write(offsiteKey(h.inst, h.q.Disks[i].ID), offset, length, data)
			})
		})
		if err != nil {
			return nil, err
		}
		if at.IsZero() || !at.Equal(captured) {
			return nil, errors.New("missing HA stream completion")
		}
		return h.metadata(at)
	})
	if publishing != nil {
		defer publishing.Close()
		if !errors.Is(err, offsite.ErrPublishUnknown) {
			if cleanup := removeHAJournal(journal, publishing); cleanup != nil {
				err = errors.Join(err, ErrHAPublishReceipt, cleanup)
			}
		}
	}
	// A replay, failed upload or ambiguous publication must never train the
	// forecast. Count logical guest bytes, excluding dumps and dedup savings.
	if err == nil && !captured.IsZero() {
		if elapsed := confirmed.Sub(captured); fullScan && elapsed >= time.Second {
			var total int64
			for _, n := range h.q.Set.Sizes {
				total += n
			}
			sample := haReadSample{At: confirmed, BPS: int64(float64(total) / elapsed.Seconds())}
			if e := publishVolumeJSON(samplePath, samplePath, ".ha-read-", sample); e != nil && p.log != nil {
				p.log.Warn("cannot save HA full scan measurement", "err", e)
			}
		}
		// Never hold the store lock for the optional runner round trip.
		if c, ok := r.(haReferenceConfirmer); ok && b.RetainReference && len(indexes) == len(b.Binding.Disks) {
			hashes := make([]string, len(b.Binding.Disks))
			for i, disk := range b.Binding.Disks {
				hashes[i] = indexes[offsiteKey(h.inst, disk.ID)]
				if hashes[i] == "" {
					return info, nil
				}
			}
			confirmCtx, stop := context.WithTimeout(ctx, 5*time.Second)
			defer stop()
			b.Delta = nil
			if e := c.ConfirmHAReference(confirmCtx, b, hashes); e != nil && p.log != nil {
				p.log.Warn("cannot confirm HA backup reference", "manifest", info.ID, "err", e)
			}
		}
	}
	return info, err
}

// HABackupBinding identifies the configured series even for a running guest.
// It does not check ownership or authorize a capture.
func HABackupBinding(inst model.Instance, q vmrunner.HARequest, data json.RawMessage) (string, error) {
	var c haConfig
	if json.Unmarshal(data, &c) != nil || c.ID != inst.ID || c.Name != inst.Name || c.BackupSeries != inst.BackupSeries() || c.RootBytes != inst.RootFSSizeBytes ||
		q.Name != inst.Name || q.InstanceID != inst.ID || q.Set.ConfigHash != fmt.Sprintf("%x", sha256.Sum256(data)) {
		return "", errors.New("HA backup identity or series mismatch")
	}
	return c.Boot.BackupPolicy, nil
}

func (h *haCapture) checkPolicy(hash string) error {
	if h == nil || hash == "" || hash == "none" || hash == "exclude" || h.policy != hash {
		return errors.New("HA backup policy changed or not enabled")
	}
	return nil
}

func (h *haCapture) capture(ctx context.Context, save offsite.SaveDisk) (json.RawMessage, error) {
	metadata, err := h.metadata(time.Now().UTC())
	if err != nil {
		return nil, err
	}
	return metadata, h.runner.BackupHA(ctx, h.q, func(src io.Reader) error {
		return h.saveDisks(ctx, src, save)
	})
}

func (h *haCapture) metadata(at time.Time) (json.RawMessage, error) {
	m := portableManifestFromInstance(at, h.inst)
	// The backup is a portable copy, not an authorization to reuse the
	// network identity or any local backing LV, even on an older importer.
	m.Version, m.ManagedRoot = 6, false
	m.Instance.ID, m.Instance.GuestNetwork = h.inst.ID, model.GuestNetworkExternalOnly
	m.Instance.TailscaleName, m.Instance.TailscaleIP = "", ""
	for i, d := range h.q.Disks[1:] {
		m.Volumes = append(m.Volumes, VolumeInfo{ID: d.ID, Attached: d.Attached, SizeBytes: h.q.Set.Sizes[i+1]})
	}
	metadata, err := json.Marshal(struct {
		portableManifest
		HA bool `json:"ha"`
	}{m, true})
	if err != nil {
		return nil, err
	}
	return metadata, ValidateOffsite(metadata)
}

func (h *haCapture) deltaRequest(w *offsite.DeltaWriter) *vmrunner.HADeltaRequest {
	var req vmrunner.HADeltaRequest
	for i, disk := range h.q.Disks {
		key := offsiteKey(h.inst, disk.ID)
		hash, at := w.ParentIndex(key, h.q.Set.Sizes[i])
		if hash == "" || i > 0 && req.Parent != w.Parents[key] {
			return &vmrunner.HADeltaRequest{}
		}
		req.Parent = w.Parents[key]
		req.IndexHashes = append(req.IndexHashes, hash)
		req.FullReadAt = append(req.FullReadAt, at)
	}
	return &req
}

func (h *haCapture) saveDisk(i int, src io.Reader, save offsite.SaveDisk) error {
	size := h.q.Set.Sizes[i]
	return save(offsiteKey(h.inst, h.q.Disks[i].ID), size, func(_ context.Context, w io.Writer) error {
		_, err := io.CopyN(w, src, size)
		return err
	})
}

func (h *haCapture) saveDisks(ctx context.Context, src io.Reader, save offsite.SaveDisk) error {
	for i := range h.q.Disks {
		if err := h.saveDisk(i, src, save); err != nil {
			return err
		}
	}
	return ctx.Err()
}
