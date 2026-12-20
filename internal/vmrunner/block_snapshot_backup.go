package vmrunner

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"golang.org/x/sys/unix"
	"srv/internal/transfer"
)

const (
	backupBlocksEndpoint  = "/vm/backup-blocks-v1"
	confirmBackupEndpoint = "/vm/confirm-backup-v1"
	releaseBackupEndpoint = "/vm/release-backup-v1"
	backupRegistry        = blockDir + "/claims.json"
)

type backupRequest struct {
	snapshotBlocksRequest
	Generation string            `json:"generation"`
	Parents    map[string]string `json:"parents,omitempty"`
}

func (b backupRequest) valid() bool {
	if _, err := b.size(); err != nil || !canonicalColdUUID(b.Generation) {
		return false
	}
	n := 0
	for _, q := range b.Requests {
		if parent, ok := b.Parents[q.ID]; ok {
			if !canonicalColdUUID(parent) || parent == b.Generation {
				return false
			}
			n++
		}
	}
	return n == len(b.Parents)
}

// Frames are ordered by request, then byte offset. Negative lengths encode
// zero runs. A size,0 frame ends a disk; only a final generation echo commits
// the group, after all snapshots passed their post-read checks.
type backupRange struct{ Offset, Length int64 }

// BackupBlocks requires a fresh generation and an exact immutable clone for
// each supplied parent. consume must drain data; nil means overwrite with zeros.
func (c *Client) BackupBlocks(ctx context.Context, name, generation string, requests []BlockRequest, parents map[string]string, consume func(id string, offset, length int64, data io.Reader) error) error {
	b := backupRequest{snapshotBlocksRequest{name, requests}, generation, parents}
	if !b.valid() || consume == nil {
		return errors.New("invalid block backup request")
	}
	resp, err := c.postBlock(ctx, backupBlocksEndpoint, b)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	for _, q := range requests {
		var end int64
		for {
			var f backupRange
			if err := binary.Read(resp.Body, binary.BigEndian, &f); err != nil {
				return err
			}
			if f.Length == 0 && f.Offset == q.Block.SizeBytes && (parents[q.ID] != "" || end == f.Offset) {
				break
			}
			zero := f.Length < 0
			if zero {
				f.Length = -f.Length
			}
			if f.Offset < end || parents[q.ID] == "" && f.Offset != end || f.Length <= 0 || f.Offset > q.Block.SizeBytes-f.Length {
				return fmt.Errorf("invalid backup range for %s", q.ID)
			}
			var data io.Reader
			r := io.LimitedReader{R: resp.Body, N: f.Length}
			if !zero {
				data = &r
			}
			if err := consume(q.ID, f.Offset, f.Length, data); err != nil {
				return err
			}
			if !zero && r.N != 0 {
				return io.ErrUnexpectedEOF
			}
			end = f.Offset + f.Length
		}
	}
	return b.committed(resp.Body)
}

func (b backupRequest) committed(body io.Reader) error {
	got, err := io.ReadAll(io.LimitReader(body, int64(len(b.Generation)+1)))
	if err != nil {
		return err
	}
	if string(got) != b.Generation {
		return errors.New("missing block backup commit")
	}
	return nil
}

// ConfirmBackup advances only a matching pending generation after publication.
func (c *Client) ConfirmBackup(ctx context.Context, name, generation string, requests []BlockRequest) error {
	b := backupRequest{snapshotBlocksRequest{name, requests}, generation, nil}
	if !b.valid() {
		return errors.New("invalid block backup confirmation")
	}
	resp, err := c.postBlock(ctx, confirmBackupEndpoint, b)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return b.committed(resp.Body)
}

type releaseBackupRequest struct {
	Name       string `json:"name"`
	Generation string `json:"generation"`
	Invalidate bool   `json:"invalidate"`
}

func (b releaseBackupRequest) valid() bool {
	return validName.MatchString(b.Name) && canonicalColdUUID(b.Generation)
}

// ReleaseBackup abandons pending snapshots only. Invalidate also retires
// confirmed snapshots and must only be used when deleting the local image.
func (c *Client) ReleaseBackup(ctx context.Context, name, generation string, invalidate bool) error {
	b := releaseBackupRequest{name, generation, invalidate}
	if !b.valid() {
		return errors.New("invalid backup release")
	}
	resp, err := c.postBlock(ctx, releaseBackupEndpoint, b)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return (backupRequest{Generation: generation}).committed(resp.Body)
}

func (s *Server) handleReleaseBackup(w http.ResponseWriter, r *http.Request) {
	var b releaseBackupRequest
	if r.Method != http.MethodPost || json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&b) != nil || !b.valid() {
		respondError(w, http.StatusBadRequest, errors.New("invalid backup release"))
		return
	}
	ctx, unlock := s.lockBlock(w, r, b.Name, false)
	if unlock == nil {
		return
	}
	defer unlock()
	if err := b.release(ctx); err != nil {
		respondBlockError(w, err)
		return
	}
	_, _ = io.WriteString(w, b.Generation)
}

func (s *Server) handleBackupBlocks(w http.ResponseWriter, r *http.Request) {
	var b backupRequest
	if r.Method != http.MethodPost || json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&b) != nil || !b.valid() {
		respondError(w, http.StatusBadRequest, errors.New("invalid backup request"))
		return
	}
	ctx, unlock := s.lockBlock(w, r, b.Name, false)
	if unlock == nil {
		return
	}
	defer unlock()
	for i := range b.Requests {
		b.Requests[i].Action, b.Requests[i].Name = "snapshot", b.Name
	}
	if r.URL.Path == confirmBackupEndpoint {
		if err := withBlockRegistry(ctx, unix.LOCK_EX, true, func(ctx context.Context, p blockPolicy, claims blockClaims) error {
			return b.confirm(ctx, p, claims, backupRegistry)
		}); err != nil {
			respondBlockError(w, err)
			return
		}
	} else {
		var disks []*backupDisk
		defer func() {
			for _, d := range disks {
				if d.pinned {
					var closeErr error
					if d.file != nil {
						closeErr = d.file.Close()
					}
					if err := errors.Join(closeErr, finishSnapshot(context.WithoutCancel(ctx), d.request)); err != nil {
						s.log.Warn("cleanup block backup", "name", b.Name, "volume", d.request.ID, "err", err)
					}
				}
			}
		}()
		for _, q := range b.Requests {
			d := &backupDisk{request: q, parent: b.Parents[q.ID], generation: b.Generation}
			disks = append(disks, d)
			if err := withBlockRegistry(ctx, unix.LOCK_EX, true, d.pin); err != nil {
				respondBlockError(w, err)
				return
			}
		}
		// A completed disk may already be pending when a later stream fails.
		// Keep the VM lock through cleanup, including on ErrAbortHandler.
		committed := false
		defer func() {
			if !committed {
				b := releaseBackupRequest{Name: b.Name, Generation: b.Generation}
				if err := b.release(context.WithoutCancel(ctx)); err != nil {
					s.log.Warn("abandon block backup", "name", b.Name, "err", err)
				}
			}
		}()
		w.Header().Set("Content-Type", "application/octet-stream")
		for _, d := range disks {
			if err := d.stream(ctx, w); err != nil {
				s.log.Warn("stream block backup", "name", b.Name, "volume", d.request.ID, "err", err)
				panic(http.ErrAbortHandler)
			}
		}
		n, err := io.WriteString(w, b.Generation)
		committed = err == nil && n == len(b.Generation) && ctx.Err() == nil
		return
	}
	_, _ = io.WriteString(w, b.Generation)
}

type backupDisk struct {
	probe              backupProbe
	request            BlockRequest
	parent, generation string
	file               *os.File
	pinned             bool
	ref                backupRef
	ranges             []backupRange
}

func (d *backupDisk) pin(ctx context.Context, p blockPolicy, claims blockClaims) error {
	q := d.request
	c, err := claims.lookup(p, q)
	if err != nil {
		return err
	}
	if !q.validBlockRequest() || c.Block.Device != "" || c.ConfirmedBackup.Generation == d.generation || c.PendingBackup.Generation == d.generation {
		return errors.New("invalid or reused backup request")
	}
	if err := claims.dropRef(ctx, &c, &c.PendingBackup, backupRegistry); err != nil {
		return err
	}
	thin := strings.Contains(c.Target, "/")
	track := thin && p.trackBackup(c.Target)
	var pool thinPool
	if thin {
		pool, err = c.backupPool(ctx)
		if err != nil {
			return err
		}
		if pool.pressure || !track {
			if err := claims.dropBackups(ctx, &c, backupRegistry); err != nil {
				return err
			}
			if pool.pressure {
				return errors.New("thin pool data or metadata pressure")
			}
		}
	}
	_, d.file, err = claims.apply(ctx, p, q, backupRegistry)
	if err != nil {
		return err
	}
	d.pinned = true
	d.ranges = []backupRange{{0, q.Block.SizeBytes}}
	if !track {
		return nil
	}
	c = claims[q.Block.Token]
	d.ref, err = c.backupIdentity(ctx, pool, d.generation, true)
	return err
}

// Wait until every disk is pinned before doing any metadata comparisons.
func (d *backupDisk) compare(ctx context.Context, p blockPolicy, claims blockClaims) error {
	defer d.probe.registryLocked()()
	c, err := claims.lookup(p, d.request)
	if err != nil {
		return err
	}
	if d.parent != c.ConfirmedBackup.Generation || c.backupRole(c.ConfirmedBackup) != backupConfirmed {
		return nil
	}
	pool, err := c.backupPool(ctx)
	if err != nil {
		return err
	}
	if pool.pressure {
		return errors.New("thin pool pressure before comparison")
	}
	old := c
	old.SnapshotToken = c.ConfirmedBackup.Token
	left, err := old.backupIdentity(ctx, pool, d.parent, false)
	if err != nil || left != c.ConfirmedBackup || left.ThinID == d.ref.ThinID {
		return nil
	}
	// Don't deactivate either origin. Only the newly created private LV
	// can change activation state while the registry and VM are locked.
	if err := d.file.Close(); err != nil {
		return err
	}
	d.file = nil
	if err := c.setBackupActive(ctx, pool, d.ref, false); err != nil {
		return err
	}
	ranges, ok, err := pool.delta(ctx, blockDir, left, d.ref, &d.probe)
	if err != nil {
		return err
	}
	if err := c.setBackupActive(ctx, pool, d.ref, true); err != nil {
		return err
	}
	snap := c.snapshotLV()
	snap.Identity = d.ref.Identity
	f, err := snap.open(ctx, false)
	if err != nil {
		return err
	}
	d.file = f
	if ok {
		d.ranges = ranges
	}
	return nil
}

func (d *backupDisk) stream(ctx context.Context, w io.Writer) error {
	if d.ref.Token != "" && d.parent != "" {
		if err := withBlockRegistry(ctx, unix.LOCK_EX, true, d.compare); err != nil {
			return err
		}
	}
	source := d.probe.reader(d.file)
	for _, f := range d.ranges {
		if err := binary.Write(w, binary.BigEndian, f); err != nil {
			return err
		}
		if f.Length > 0 {
			r := io.NewSectionReader(source, f.Offset, f.Length)
			if _, err := io.CopyN(w, transfer.Reader(ctx, r, transfer.Read, d.request.Block.Storage), f.Length); err != nil {
				return err
			}
		}
	}
	if err := d.probe.checkSnapshot(d); err != nil {
		return err
	}
	if err := d.file.Close(); err != nil {
		return err
	}
	d.file = nil
	if err := withBlockRegistry(ctx, unix.LOCK_EX, true, d.finish); err != nil {
		return err
	}
	d.pinned = false
	return binary.Write(w, binary.BigEndian, backupRange{d.request.Block.SizeBytes, 0})
}

func (d *backupDisk) finish(ctx context.Context, p blockPolicy, claims blockClaims) error {
	c, err := claims.lookup(p, d.request)
	if err != nil {
		return err
	}
	if strings.Contains(c.Target, "/") {
		pool, err := c.backupPool(ctx)
		if err != nil {
			return err
		}
		if pool.pressure {
			return errors.New("thin pool pressure during backup")
		}
		if d.ref.Token != "" {
			if err := c.setBackupActive(ctx, pool, d.ref, false); err != nil {
				return err
			}
			c.PendingBackup, c.SnapshotToken = d.ref, ""
			claims[c.Block.Token] = c
			return atomicColdJSON(backupRegistry, claims, 0600)
		}
	}
	return claims.removeSnapshot(ctx, &c, backupRegistry, true)
}
