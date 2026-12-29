package vmrunner

import (
	"context"
	"errors"
	"os"
	"reflect"
	"slices"

	"golang.org/x/sys/unix"
)

type haFinalReceipt struct {
	Binding string
	Data    HADataResult
}

// The jail disappears on stop. Bind the original files (including detached
// images), not the reflinks, on the same host boot as the live parent.
type haImageIdentity struct {
	Dev, Inode uint64
	Birth      unix.StatxTimestamp
}

func haImageID(f *os.File) (haImageIdentity, error) {
	var st unix.Statx_t
	const fields = unix.STATX_INO | unix.STATX_BTIME
	if err := unix.Statx(int(f.Fd()), "", unix.AT_EMPTY_PATH, fields, &st); err != nil || st.Mask&fields != fields {
		return haImageIdentity{}, errors.Join(err, errors.New("missing HA image identity"))
	}
	return haImageIdentity{unix.Mkdev(st.Dev_major, st.Dev_minor), st.Ino, st.Btime}, nil
}

func (s *Server) haRoundOrigins(q HARequest, prev []haImageIdentity, stopped bool) ([]haImageIdentity, error) {
	ids := make([]haImageIdentity, len(q.Disks))
	for i, disk := range q.Disks {
		if disk.Block.Token != "" {
			continue
		}
		f, err := s.openHARoundImage(q, i, stopped)
		if err != nil {
			return nil, err
		}
		ids[i], err = haImageID(f)
		if err := errors.Join(err, f.Close()); err != nil {
			return nil, err
		}
	}
	if (stopped || prev != nil) && !slices.Equal(prev, ids) {
		return nil, errors.New("HA source image identity changed")
	}
	return ids, nil
}

func (s *Server) checkHARoundGuest(ctx context.Context, q HARequest, boot string, stopped bool) error {
	if !stopped {
		return s.checkPreCopyGuest(ctx, q, boot)
	}
	if err := s.storageIdleLocked(q.Name); err != nil {
		return err
	}
	o := q.PreCopy.Owner
	r, err := s.readReceipt(StartResultRequest{Name: q.Name, InstanceID: q.InstanceID, RequestID: o.RequestID, HostBootID: boot})
	if err != nil || r == nil || r.State != "closed" || o.BootID != boot || r.PID != o.PID || r.Ticks != o.Ticks || r.HAResource != "" || r.HAGeneration != 0 || r.SaveState || r.RAMCache || r.CacheStopID != "" {
		return errors.New("original HA pre-copy guest not proven stopped")
	}
	if ticks, err := processTicks(o.PID); !errors.Is(err, os.ErrNotExist) && (err != nil || ticks == o.Ticks) {
		return errors.New("original HA pre-copy process may still be running")
	}
	if _, err := os.Lstat(s.ramStateDir(q.Name)); !errors.Is(err, os.ErrNotExist) {
		return errors.New("HA final round requires absent RAM state")
	}
	source := haSourceRequest{Name: q.Name, Blocks: make(map[string]BlockVolume)}
	for _, disk := range q.Disks {
		if disk.Block.Token != "" {
			source.Blocks[disk.ID] = disk.Block
		}
	}
	return source.checkClaims(ctx, nil, 0)
}

// Reopen all minors after flushing, with fresh exclusive descriptors. Only
// the final round hashes every target byte without using the parent index.
// Later admission checks still have to prove the same kernel identities.
func (d haDRBD) verifyHAFinal(ctx context.Context, job HARequest, seq []uint64, result *HADataResult) (err error) {
	minors := d.set.Nodes[d.node].Minors
	if len(seq) != len(minors) {
		return errors.New("missing HA target pins")
	}
	targets := make([]haCopyFile, len(seq))
	defer func() { err = errors.Join(err, closeHACopyFiles(targets)) }()
	for i := range seq {
		targets[i].seq = seq[i]
	}
	if err := d.pinCopyFiles(targets, unix.O_RDONLY); err != nil {
		return err
	}
	if err := d.synced(ctx); err != nil || result == nil {
		return err
	}
	layout, err := haCopyLayout(job)
	if err != nil {
		return err
	}
	digest, err := haCopyVerified(ctx, layout, targets, nil)
	if err != nil || digest != result.Digest {
		return errors.Join(err, errors.New("final HA target digest mismatch"))
	}
	if err := d.checkCopyFiles(targets); err != nil {
		return err
	}
	for i := range minors {
		result.Disks[i].VerifiedBytes = d.set.Sizes[i]
	}
	return d.synced(ctx)
}

func (state haRoundJournal) verifyProof(dir string, job HARequest) error {
	layout, err := haCopyLayout(job)
	if err != nil {
		return err
	}
	key, err := haRoundBinding(job, state.Parent)
	if err != nil {
		return err
	}
	proof, _, err := loadHARound(haRoundPath(dir, state.Parent), key, layout, state.Sequences)
	if err != nil || proof.Digest != state.Digest {
		return errors.Join(err, errors.New("HA round proof mismatch"))
	}
	return nil
}

func (s *Server) replayHAFinal(ctx context.Context, req HARoundRequest, r haRecord, state haRoundJournal, dir string) (HAResult, error) {
	var zero HAResult
	boot, err := hostBootID()
	q := req.Job
	q.Set, q.PreCopy, q.Action = req.Set, nil, "synced"
	if err != nil || boot != r.BootID || r.Step != "synced" || r.RoundTarget.AbortID != "" || !reflect.DeepEqual(q, r.Request) || state.Parent != req.ID || state.Round != req.Round || q.validate(s.config.HA, q.Set.Source) != nil {
		return zero, errors.New("stale final HA receipt")
	}
	if err := s.checkHARoundGuest(ctx, req.Job, boot, true); err != nil {
		return zero, err
	}
	if _, err := s.haRoundOrigins(req.Job, state.Origins, true); err != nil {
		return zero, err
	}
	if err := state.verifyProof(dir, req.Job); err != nil {
		return zero, err
	}
	d := haDRBD{h: s.config.HA, node: q.Set.Source, set: q.Set, lvs: r.LVs, dir: dir}
	if err := inspectHandoff(d, ctx, r, state.Sequences, nil); err != nil {
		return zero, err
	}
	return HAResult{Set: q.Set, Step: "verified", BootID: boot, Data: &state.Final.Data}, syncDirectory(dir)
}
