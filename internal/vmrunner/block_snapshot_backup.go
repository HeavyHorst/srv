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
	"time"

	"golang.org/x/sys/unix"
	"srv/internal/diskhash"
	"srv/internal/transfer"
)

const (
	backupBlocksEndpoint   = "/vm/backup-blocks-v1"
	confirmBackupEndpoint  = "/vm/confirm-backup-v1"
	releaseBackupEndpoint  = "/vm/release-backup-v1"
	offsiteBlocksEndpoint  = "/vm/offsite-blocks-v1"
	confirmOffsiteEndpoint = "/vm/confirm-offsite-v1"
	releaseOffsiteEndpoint = "/vm/release-offsite-v1"
	offsiteProducerTimeout = 10 * time.Minute
	backupRegistry         = blockDir + "/claims.json"
)

type backupRequest struct {
	snapshotBlocksRequest
	Generation string            `json:"generation"`
	Parents    map[string]string `json:"parents,omitempty"`
	Scope      string            `json:"scope,omitempty"`
}

func (b backupRequest) valid() bool {
	if _, err := b.size(); err != nil || !canonicalColdUUID(b.Generation) || b.Scope != "" && !canonicalColdUUID(b.Scope) {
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
	b := backupRequest{snapshotBlocksRequest{name, requests}, generation, parents, ""}
	return c.streamBackup(ctx, b, nil, nil, consume)
}

// OffsiteBlocks thaws the guest once the group is pinned. begin precedes
// every disk, even an unchanged one. Only incremental disks may have gaps;
// consume must drain each range, including discarded blocks read from the LV.
func (c *Client) OffsiteBlocks(ctx context.Context, name, scope, generation string, requests []BlockRequest, parents map[string]string, thaw func() error, begin func(id string, size int64, incremental bool) error, consume func(id string, offset, length int64, data io.Reader) error) error {
	if scope == "" || thaw == nil || begin == nil {
		return errors.New("invalid offsite backup request")
	}
	b := backupRequest{snapshotBlocksRequest{name, requests}, generation, parents, scope}
	return c.streamBackup(ctx, b, thaw, begin, consume)
}

// Arm the RPC watchdog only while waiting for bytes. Uploads (including
// their transfer grants) and the thaw and begin callbacks have no such limit.
type offsiteBody struct {
	io.ReadCloser
	timer *time.Timer
}

func (r offsiteBody) Read(p []byte) (int, error) {
	r.timer.Reset(offsiteProducerTimeout)
	for {
		n, err := r.ReadCloser.Read(p)
		if n == 0 && err == nil && len(p) != 0 {
			continue
		}
		if !r.timer.Stop() {
			return 0, context.DeadlineExceeded
		}
		return n, err
	}
}

func (c *Client) streamBackup(ctx context.Context, b backupRequest, thaw func() error, begin func(string, int64, bool) error, consume func(string, int64, int64, io.Reader) error) error {
	if !b.valid() || consume == nil {
		return errors.New("invalid block backup request")
	}
	endpoint := backupBlocksEndpoint
	if b.Scope != "" {
		endpoint = offsiteBlocksEndpoint
	}
	return c.readBackup(ctx, endpoint, b, b, thaw, begin, consume)
}

func (c *Client) readBackup(ctx context.Context, endpoint string, request any, b backupRequest, thaw func() error, begin func(string, int64, bool) error, consume func(string, int64, int64, io.Reader) error) error {
	var timer *time.Timer
	if b.Scope != "" {
		var cancel context.CancelCauseFunc
		ctx, cancel = context.WithCancelCause(ctx)
		defer cancel(nil)
		// Bound the initial wait for the pinned group as well as body reads.
		timer = time.AfterFunc(offsiteProducerTimeout, func() { cancel(context.DeadlineExceeded) })
	}
	resp, err := c.postBlock(ctx, endpoint, request)
	if timer != nil && !timer.Stop() {
		if resp != nil {
			resp.Body.Close()
		}
		return context.DeadlineExceeded
	}
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if b.Scope != "" {
		resp.Body = offsiteBody{resp.Body, timer}
	}
	if thaw != nil {
		if err := thaw(); err != nil {
			return err
		}
	}
	for _, q := range b.Requests {
		incremental := b.Parents[q.ID] != ""
		if b.Scope != "" {
			var mode [1]byte
			if _, err := io.ReadFull(resp.Body, mode[:]); err != nil {
				return err
			}
			if mode[0] > 1 || mode[0] == 1 && !incremental {
				return errors.New("invalid offsite backup mode")
			}
			incremental = mode[0] == 1
			if err := begin(q.ID, q.Block.SizeBytes, incremental); err != nil {
				return err
			}
		}
		var end int64
		for {
			var f backupRange
			if err := binary.Read(resp.Body, binary.BigEndian, &f); err != nil {
				return err
			}
			if f.Length == 0 && f.Offset == q.Block.SizeBytes && (incremental || end == f.Offset) {
				break
			}
			zero := f.Length < 0
			if zero {
				f.Length = -f.Length
			}
			if f.Offset < end || !incremental && f.Offset != end || f.Length <= 0 || f.Offset > q.Block.SizeBytes-f.Length {
				return fmt.Errorf("invalid backup range for %s", q.ID)
			}
			if b.Scope != "" && (zero || f.Offset%diskhash.BlockSize != 0 || f.Length%diskhash.BlockSize != 0 && f.Offset+f.Length != q.Block.SizeBytes) {
				return fmt.Errorf("invalid offsite range for %s", q.ID)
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
	return checkBackupEcho(resp.Body, b.Generation)
}

func (c *Client) postBackup(ctx context.Context, endpoint string, request any, echo string) error {
	resp, err := c.postBlock(ctx, endpoint, request)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return checkBackupEcho(resp.Body, echo)
}

func checkBackupEcho(body io.Reader, want string) error {
	got, err := io.ReadAll(io.LimitReader(body, int64(len(want)+1)))
	if err != nil {
		return err
	}
	if want == "" || string(got) != want {
		return errors.New("missing block backup commit")
	}
	return nil
}

// ConfirmBackup advances only a matching pending generation after publication.
func (c *Client) ConfirmBackup(ctx context.Context, name, generation string, requests []BlockRequest) error {
	return c.confirmBlocks(ctx, confirmBackupEndpoint, backupRequest{snapshotBlocksRequest{name, requests}, generation, nil, ""})
}

// FinishOffsiteBlocks releases only pending candidates. A lost confirmation
// reply cannot invalidate a parent already promoted by the runner.
func (c *Client) FinishOffsiteBlocks(ctx context.Context, name, scope, generation string, requests []BlockRequest, published bool) error {
	var err error
	if published {
		confirm, cancel := context.WithTimeout(ctx, time.Minute)
		err = c.confirmBlocks(confirm, confirmOffsiteEndpoint, backupRequest{snapshotBlocksRequest{name, requests}, generation, nil, scope})
		cancel()
		if err == nil {
			return nil
		}
	}
	release, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	return errors.Join(err, c.releaseBlocks(release, releaseOffsiteEndpoint, releaseBackupRequest{name, generation, false, scope}))
}

func (c *Client) confirmBlocks(ctx context.Context, endpoint string, b backupRequest) error {
	if !b.valid() || (endpoint == confirmOffsiteEndpoint) != (b.Scope != "") {
		return errors.New("invalid block backup confirmation")
	}
	return c.postBackup(ctx, endpoint, b, b.Generation)
}

type releaseBackupRequest struct {
	Name       string `json:"name"`
	Generation string `json:"generation"`
	Invalidate bool   `json:"invalidate"`
	Scope      string `json:"scope,omitempty"`
}

func (b releaseBackupRequest) valid() bool {
	return validName.MatchString(b.Name) && canonicalColdUUID(b.Generation) && (b.Scope == "" || !b.Invalidate && canonicalColdUUID(b.Scope))
}

// ReleaseBackup abandons pending snapshots only. Invalidate also retires
// confirmed snapshots and must only be used when deleting the local image.
func (c *Client) ReleaseBackup(ctx context.Context, name, generation string, invalidate bool) error {
	return c.releaseBlocks(ctx, releaseBackupEndpoint, releaseBackupRequest{name, generation, invalidate, ""})
}

func (c *Client) releaseBlocks(ctx context.Context, endpoint string, b releaseBackupRequest) error {
	if !b.valid() || (endpoint == releaseOffsiteEndpoint) != (b.Scope != "") {
		return errors.New("invalid backup release")
	}
	return c.postBackup(ctx, endpoint, b, b.Generation)
}

func (s *Server) handleReleaseBackup(w http.ResponseWriter, r *http.Request) {
	var b releaseBackupRequest
	if r.Method != http.MethodPost || json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&b) != nil || !b.valid() || (r.URL.Path == releaseOffsiteEndpoint) != (b.Scope != "") {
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
	offsite := r.URL.Path == offsiteBlocksEndpoint || r.URL.Path == confirmOffsiteEndpoint
	if r.Method != http.MethodPost || json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&b) != nil || !b.valid() || offsite != (b.Scope != "") {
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
	if r.URL.Path == confirmBackupEndpoint || r.URL.Path == confirmOffsiteEndpoint {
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
				defer d.cow.close()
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
			d := &backupDisk{request: q, parent: b.Parents[q.ID], generation: b.Generation, scope: b.Scope}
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
				b := releaseBackupRequest{Name: b.Name, Generation: b.Generation, Scope: b.Scope}
				if err := b.release(context.WithoutCancel(ctx)); err != nil {
					s.log.Warn("abandon block backup", "name", b.Name, "err", err)
				}
			}
		}()
		w.Header().Set("Content-Type", "application/octet-stream")
		var output io.Writer = w
		if offsite {
			// Let the client thaw before it waits for thin_delta or any data.
			w.WriteHeader(http.StatusOK)
			if err := http.NewResponseController(w).Flush(); err != nil {
				panic(http.ErrAbortHandler)
			}
			output = &offsiteWriter{w, time.Now()}
		}
		for _, d := range disks {
			if err := d.stream(ctx, output); err != nil {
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

// A very low disk-read budget can take longer than the watchdog interval
// to fill net/http's buffer. Expose real progress without sending heartbeats.
type offsiteWriter struct {
	w         http.ResponseWriter
	lastFlush time.Time
}

func (w *offsiteWriter) Write(p []byte) (int, error) {
	n, err := w.w.Write(p)
	if err == nil && time.Since(w.lastFlush) >= time.Minute {
		err = http.NewResponseController(w.w).Flush()
		w.lastFlush = time.Now()
	}
	return n, err
}

type backupDisk struct {
	probe              backupProbe
	cow                thinWrite
	request            BlockRequest
	parent, generation string
	scope              string
	file               *os.File
	pinned             bool
	ref                backupRef
	ranges             []backupRange
	delta              bool
}

func (d *backupDisk) pin(ctx context.Context, p blockPolicy, claims blockClaims) error {
	q := d.request
	c, err := claims.lookup(p, q)
	if err != nil {
		return err
	}
	slots := c.slots(d.scope)
	if !q.validBlockRequest() || c.Block.Device != "" || slots.Confirmed.Generation == d.generation || slots.Pending.Generation == d.generation {
		return errors.New("invalid or reused backup request")
	}
	if err := claims.dropRef(ctx, &c, d.scope, slots.Pending, backupRegistry); err != nil {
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
	if err := d.pinSnapshot(ctx, p, claims); err != nil {
		return err
	}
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
	parent := c.slots(d.scope).Confirmed
	if d.parent != parent.Generation || c.backupRole(d.scope, parent) != backupConfirmed {
		return nil
	}
	return d.compareParent(ctx, c, parent)
}

func (d *backupDisk) compareParent(ctx context.Context, c blockClaim, parent backupRef) error {
	pool, err := c.backupPool(ctx)
	if err != nil {
		return err
	}
	if pool.pressure {
		return errors.New("thin pool pressure before comparison")
	}
	old := c
	old.SnapshotToken = parent.Token
	left, err := old.backupIdentity(ctx, pool, d.parent, false)
	if err != nil || left != parent || left.ThinID == d.ref.ThinID {
		if c.SnapshotMigration != "" {
			return errors.New("thin migration parent unavailable or changed")
		}
		return nil
	}
	// Don't deactivate either origin. Only the newly created private LV
	// can change activation state while the registry and VM are locked.
	if d.file != nil {
		if err := d.file.Close(); err != nil {
			return err
		}
		d.file = nil
		if err := c.setBackupActive(ctx, pool, d.ref, false); err != nil {
			return err
		}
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
		d.delta = true
	}
	return nil
}

func (d *backupDisk) stream(ctx context.Context, w io.Writer) error {
	if d.ref.Token != "" && d.parent != "" {
		if err := withBlockRegistry(ctx, unix.LOCK_EX, true, d.compare); err != nil {
			return err
		}
	}
	if err := d.writeRanges(ctx, w); err != nil {
		return err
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

func (d *backupDisk) writeRanges(ctx context.Context, w io.Writer) error {
	if d.scope != "" {
		if d.delta {
			d.ranges = offsiteRanges(d.ranges, d.request.Block.SizeBytes)
		}
		if err := binary.Write(w, binary.BigEndian, d.delta); err != nil {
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
	return nil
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
			slots := c.slots(d.scope)
			slots.Pending = d.ref
			c.setSlots(d.scope, slots)
			c.SnapshotToken = ""
			claims[c.Block.Token] = c
			return atomicColdJSON(backupRegistry, claims, 0600)
		}
	}
	return claims.removeSnapshot(ctx, &c, backupRegistry, true)
}
