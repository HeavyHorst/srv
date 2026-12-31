package vmrunner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"golang.org/x/sys/unix"
	"srv/internal/diskhash"
	"srv/internal/storage"
)

func (s *Server) returnPath(q HARequest, i int) string {
	return filepath.Join(s.receiptDir(q.Name), fmt.Sprintf("ha-return-%s-%d", q.OperationID, i))
}

func (s *Server) removeHAReturn(q HARequest) error {
	j, err := s.readPreCopy(q.Name)
	if err != nil || !reflect.DeepEqual(j.Active, &q) || j.Return == nil || j.Return.Closing == "" {
		return errors.Join(err, errors.New("missing HA return cleanup intent"))
	}
	// The name lock serializes changes in the private receipt directory.
	// Replay may encounter disks already removed under this closing intent.
	for i := range q.Disks {
		path := s.returnPath(q, i)
		if err := j.Return.checkCandidate(path, i); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return err
		}
		if err := unix.Unlink(path); err != nil {
			return err
		}
	}
	return syncDirectory(s.receiptDir(q.Name))
}

func (r *haReturnState) checkCandidate(path string, i int) error {
	f, err := storage.OpenNoSymlinks(path, unix.O_PATH)
	if err != nil {
		return err
	}
	id, err := haImageID(f)
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	if i >= len(r.Candidates) || id != r.Candidates[i] {
		return fmt.Errorf("unowned HA return candidate at disk %d", i)
	}
	return nil
}

func (s *Server) checkReturnCandidates(q HARequest, r *haReturnState) error {
	for i := range q.Disks {
		if err := r.checkCandidate(s.returnPath(q, i), i); err != nil {
			return err
		}
	}
	return nil
}

// Only admission includes a full candidate rewrite; restore follows cleanup.
// Resolve the actual fenced paths and claims, but never open them for write.
func (s *Server) returnCapacity(ctx context.Context, q HARequest, candidates bool) (err error) {
	local := make([]haCopyFile, len(q.Disks))
	defer func() { err = errors.Join(err, closeHACopyFiles(local)) }()
	if err := s.haPinLocal(ctx, q, local, false); err != nil {
		return err
	}
	demand := make(haDiskDemand)
	hasLV := false
	for i, d := range local {
		if candidates {
			if err := demand.charge(s.receiptDir(q.Name), q.Set.Sizes[i], 1); err != nil {
				return err
			}
		}
		if q.Disks[i].Block.Token != "" {
			hasLV = true
			continue
		}
		if err := demand.charge(d.file.Name(), q.Set.Sizes[i], 1); err != nil {
			return err
		}
	}
	if !hasLV {
		return nil
	}
	return withBlockRegistry(ctx, unix.LOCK_SH, true, func(ctx context.Context, p blockPolicy, claims blockClaims) error {
		holds, err := readPoolHolds(blockDir)
		if err != nil {
			return err
		}
		charge, finish := haPoolBudget(ctx, blockDir, func(free int64, target string) int64 { return holds.available(free, target, "", true) })
		for _, d := range q.Disks {
			if d.Block.Token == "" {
				continue
			}
			c, err := claims.haSnapshotOrigin(p, BlockRequest{Name: q.Name, ID: d.ID, Block: d.Block, Action: "snapshot"})
			if err != nil {
				return err
			}
			if strings.Contains(c.Target, "/") {
				if _, err := charge(c.Target, d.Block.SizeBytes, false); err != nil {
					return err
				}
			}
		}
		return finish()
	})
}

// The ordinary restore transition still owns the pending write intent and
// retire still reopens the entire set. A closed return contributes only the
// expected digest, never permission to skip the stopped Primary or readback.
func (s *Server) restoreHAReturn(ctx context.Context, q HARequest, j preCopyJournal, synced func(context.Context) error, begin func() error) (digest string, err error) {
	want := j.Aborted[q.OperationID].Verified
	if want == "" {
		if _, closed := j.Aborted[q.OperationID]; closed || j.Disable != nil {
			return "", errors.New("unverified HA return cannot authorize restore")
		}
		return s.haTransfer(ctx, q, synced, begin)
	}
	if j.Disable == nil || j.Disable.OperationID != q.OperationID || begin == nil {
		return "", errors.New("missing HA disable intent")
	}
	layout, err := haCopyLayout(q)
	if err != nil {
		return "", err
	}
	if s.transfers != nil {
		ctx = s.transfers.Budget.Context(ctx, "")
	}
	leave, err := s.receives.Enter(nil)
	if err != nil {
		return "", err
	}
	defer leave()
	ctx, release, err := storage.TryPayload(ctx, filepath.Dir(s.config.InstancesDir))
	if err != nil {
		return "", err
	}
	defer release()
	err = withHAReturnDisks(s, ctx, q, synced, func(ctx context.Context, src, local []haCopyFile) error {
		// Both scans can take minutes. Recheck the pinned Primary after
		// hashing it, immediately before the first write on every attempt.
		data, err := compareHAReturn(ctx, layout, src, local, "", want, func() error {
			if err := synced(ctx); err != nil {
				return err
			}
			return begin()
		})
		digest = data.Digest
		return err
	})
	if err != nil {
		return "", err
	}
	return digest, nil
}

var withHAReturnDisks = func(s *Server, ctx context.Context, q HARequest, synced func(context.Context) error, use func(context.Context, []haCopyFile, []haCopyFile) error) (err error) {
	if err := s.returnCapacity(ctx, q, false); err != nil {
		return err
	}
	local := make([]haCopyFile, len(q.Disks))
	defer func() { err = errors.Join(err, closeHACopyFiles(local)) }()
	if err := s.haPinLocal(ctx, q, local, true); err != nil {
		return err
	}
	err = s.withHAPrimary(ctx, q, synced, func(ctx context.Context, src []haCopyFile) error {
		return use(ctx, src, local)
	})
	if err != nil {
		return err
	}
	return s.haPinLocal(ctx, q, local, true)
}

func (s *Server) copyHAReturn(ctx context.Context, j preCopyJournal, src []haCopyFile, parent string) (data HADataResult, err error) {
	q := *j.Active
	layout, err := haCopyLayout(q)
	if err != nil || len(layout) != len(src) {
		return data, errors.New("invalid HA return disk set")
	}
	dst := make([]haCopyFile, len(layout))
	defer func() { err = errors.Join(err, closeHACopyFiles(dst)) }()
	for i, d := range layout {
		path := s.returnPath(q, i)
		if parent == "" {
			dst[i].file, err = os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
		} else {
			dst[i].file, err = storage.OpenNoSymlinks(path, unix.O_RDWR|unix.O_NONBLOCK)
		}
		if err != nil {
			return data, err
		}
		id, err := haImageID(dst[i].file)
		if err != nil {
			return data, err
		}
		if parent == "" {
			// Record each exclusive create before attempting the next disk.
			// A crash before this save leaves an unknown path, never a claim.
			j.Return.Candidates = append(j.Return.Candidates, id)
			if err := s.saveHAReturn(j); err != nil {
				return data, err
			}
			if err := dst[i].file.Truncate(d.Size); err != nil {
				return data, err
			}
		} else if i >= len(j.Return.Candidates) || id != j.Return.Candidates[i] {
			return data, errors.New("HA return candidate replaced")
		}
		var st unix.Stat_t
		if unix.Fstat(int(dst[i].file.Fd()), &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1 || st.Size != d.Size || st.Mode&0777 != 0600 {
			return data, errors.New("invalid private HA return candidate")
		}
	}
	data, err = compareHAReturn(ctx, layout, src, dst, parent, "", nil)
	if err != nil {
		return data, err
	}
	return data, syncDirectory(s.receiptDir(q.Name))
}

// Build a fresh comparison index from the actual destination. Never inherit
// hashes from a peer bitmap or an earlier round. The source and the flushed
// destination are hashed independently in full, including zeroes and tails.
func compareHAReturn(ctx context.Context, layout []diskhash.Disk, src, dst []haCopyFile, parent, want string, begin func() error) (HADataResult, error) {
	var data HADataResult
	var index bytes.Buffer
	if parent != "" || begin != nil {
		actual, _, err := diskhash.Build(ctx, haCopyReader{ctx, layout, dst, nil}, layout, nil, nil, &index)
		if err != nil || parent != "" && actual != parent {
			return data, errors.Join(err, errors.New("HA return candidate changed"))
		}
	}
	if begin != nil {
		// Refuse a changed Primary before authorizing writes to originals.
		actual, _, err := diskhash.Build(ctx, haCopyReader{ctx, layout, src, nil}, layout, nil, nil, io.Discard)
		if err != nil || actual != want {
			return data, errors.Join(err, errors.New("HA return Primary changed after verification"))
		}
		if err := begin(); err != nil {
			return data, err
		}
	}
	for _, d := range layout {
		data.Disks = append(data.Disks, HADataDisk{ID: d.ID})
	}
	reader := &haRoundReader{ctx: ctx, layout: layout, files: src, targets: dst, parent: index.Bytes(), stats: data.Disks}
	digest, _, err := diskhash.Build(ctx, reader, layout, nil, nil, io.Discard)
	for _, d := range dst {
		err = errors.Join(err, d.file.Sync())
	}
	if err != nil || want != "" && want != digest {
		return data, errors.Join(err, errors.New("HA return source mismatch"))
	}
	verify := dst // local LVs must remain exclusively pinned
	if begin == nil {
		verify = make([]haCopyFile, len(dst))
		defer closeHACopyFiles(verify)
		for i, d := range dst {
			if err := unix.Fadvise(int(d.file.Fd()), 0, 0, unix.FADV_DONTNEED); err != nil {
				return data, err
			}
			f, err := storage.OpenNoSymlinks(d.file.Name(), unix.O_RDONLY|unix.O_NONBLOCK)
			if err != nil {
				return data, err
			}
			verify[i].file = f
			before, e1 := d.file.Stat()
			after, e2 := f.Stat()
			if e1 != nil || e2 != nil || !os.SameFile(before, after) || after.Size() != layout[i].Size {
				return data, errors.New("HA return candidate replaced")
			}
		}
	}
	actual, _, err := diskhash.Build(ctx, &haRoundReader{ctx: ctx, layout: layout, files: verify, stats: data.Disks}, layout, nil, nil, io.Discard)
	if err != nil || actual != digest {
		return data, errors.Join(err, errors.New("HA return readback mismatch"))
	}
	data.Digest = digest
	return data, ctx.Err()
}
