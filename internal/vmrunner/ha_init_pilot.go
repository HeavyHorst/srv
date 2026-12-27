//go:build srv_qemu_ha_runner && linux

package vmrunner

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// InitPilot exists only in the disposable QEMU runner. Never advance a real
// ownership step: even a successful experiment ends with a pending journal.
type InitPilot struct {
	server    *Server
	d         haDRBD
	r         haRecord
	blank     bool
	skip      bool
	watch     *pilotWatch
	ScanBytes int64
}

// Measure just BLKZEROOUT. The subsequent mandatory fsync is in allocate.
func MeasurePilotZero() func() time.Duration {
	zero := blockZeroout
	var elapsed time.Duration
	blockZeroout = func(f *os.File, span [2]uint64) error {
		start := time.Now()
		err := zero(f, span)
		elapsed += time.Since(start)
		return err
	}
	return func() time.Duration { blockZeroout = zero; return elapsed }
}

func (s *Server) NewInitPilot(ctx context.Context, q HARequest) (*InitPilot, error) {
	node, err := s.haNode()
	if err != nil || node == 2 || q.Action != "allocate" {
		return nil, errors.New("expected data host allocation")
	}
	dir := filepath.Join(s.haRoot(), q.Set.ResourceID)
	r, err := readHARecord(dir)
	if err != nil {
		return nil, err
	}
	if r.Step != "allocated" || r.Pending != "" || !reflect.DeepEqual(r.Request, q) {
		return nil, errors.New("not a fresh allocation")
	}
	d := haDRBD{h: s.config.HA, node: node, set: q.Set, lvs: r.LVs, dir: dir}
	return &InitPilot{server: s, d: d, r: r}, r.verifyLVs(ctx, d)
}

// Prove runs on the serialized, disposable runner. No
// other writer runs between releasing the pins and drbdmeta's exclusive open.
func (p *InitPilot) Prove(ctx context.Context, beforeSync func(*os.File)) (string, error) {
	p.blank = false
	p.ScanBytes = 0
	r, err := readHARecord(p.d.dir)
	if err != nil || r.Step != "allocated" || !reflect.DeepEqual(r, p.r) {
		return "", errors.New("stale pilot allocation")
	}
	policy, err := readBlockPolicy()
	if err != nil {
		return "", err
	}
	c, err := haReplicaClaim(policy, p.d.h.Data[p.d.node].Pool, p.d.set, 0)
	if err != nil {
		return "", err
	}
	if !strings.Contains(c.Target, "/") {
		result, err := p.Scan(ctx, true)
		p.blank = err == nil && result == "zero"
		return result, err
	}
	if err := r.verifyLVs(ctx, p.d); err != nil {
		return "", err
	}
	pool, err := c.readBackupPool(ctx)
	if err != nil {
		return "", err
	}
	if pool.pressure {
		return "", errors.New("pilot thin pool under pressure")
	}
	if _, err := exec.LookPath("dmsetup"); errors.Is(err, exec.ErrNotFound) {
		return "unproven", nil
	} else if err != nil {
		return "", err
	}
	args := []string{"--noheadings", "--separator", ":", "-o", "lv_uuid,thin_id"}
	for _, lv := range r.LVs {
		args = append(args, lv.Path)
	}
	report, err := blockCommand(ctx, "lvs", args...)
	if err != nil {
		return "", err
	}
	ids := make(map[string]string)
	for _, row := range strings.Split(report, "\n") {
		uuid, id, ok := strings.Cut(strings.TrimSpace(row), ":")
		n, err := strconv.ParseUint(id, 10, 24)
		if !ok || err != nil || n == 0 || ids[uuid] != "" {
			return "unproven", nil
		}
		ids[uuid] = id
	}
	for _, lv := range r.LVs {
		f, err := os.Open(lv.Path)
		if err != nil {
			return "", err
		}
		defer f.Close()
		if err := checkDRBDBacking(lv, f, false); err != nil {
			return "", err
		}
		pin, err := os.OpenFile(fmt.Sprintf("/proc/self/fd/%d", f.Fd()), os.O_RDWR|unix.O_EXCL, 0)
		if err != nil {
			return "", err
		}
		defer pin.Close()
		if beforeSync != nil {
			beforeSync(pin)
			beforeSync = nil
		}
		empty, err := pilotThinEmpty(ctx, pin, lv.Size, ids[lv.UUID], pool.uuid)
		if err != nil {
			return "", err
		}
		if !empty {
			return "unproven", nil
		}
	}
	p.blank = true
	return "thin-empty", nil
}

func pilotThinEmpty(ctx context.Context, pin *os.File, size int64, id, pool string) (bool, error) {
	var st unix.Stat_t
	if err := unix.Fstat(int(pin.Fd()), &st); err != nil {
		return false, err
	}
	// Buffered writes can already be readable while DM still reports 0 -.
	if err := pin.Sync(); err != nil {
		return false, err
	}
	major, minor := strconv.Itoa(int(unix.Major(st.Rdev))), strconv.Itoa(int(unix.Minor(st.Rdev)))
	table, err := blockCommand(ctx, "dmsetup", "table", "-j", major, "-m", minor)
	if err != nil {
		return false, err
	}
	// A sixth field would be an external origin supplying unmapped reads.
	fields := strings.Fields(table)
	prefix := fmt.Sprintf("0 %d thin ", size/512)
	if len(fields) != 5 || id == "" || table != prefix+fields[3]+" "+id || strings.ContainsAny(fields[3], "/.") {
		return false, nil
	}
	uuid, err := os.ReadFile("/sys/dev/block/" + fields[3] + "/dm/uuid")
	if err != nil || strings.TrimSpace(string(uuid)) != pool+"-tpool" {
		return false, err
	}
	status, err := blockCommand(ctx, "dmsetup", "status", "--noflush", "-j", major, "-m", minor)
	return status == prefix+"0 -", err
}

// Full readback never authorizes a skip on its own, even after a resync.
func (p *InitPilot) Scan(ctx context.Context, zero bool) (string, error) {
	d := p.d
	if zero {
		p.blank = false
	}
	if err := p.r.verifyLVs(ctx, d); err != nil {
		return "", err
	}
	files := make([]haCopyFile, len(d.lvs))
	for i, lv := range d.lvs {
		f, err := os.Open(lv.Path)
		if err != nil {
			return "", err
		}
		defer f.Close()
		if err := checkDRBDBacking(lv, f, false); err != nil {
			return "", err
		}
		files[i].file = f
		if zero {
			data := make([]byte, d.set.Sizes[i])
			n, err := f.ReadAt(data, 0)
			p.ScanBytes += int64(n)
			if err != nil {
				return "", err
			}
			if len(bytes.Trim(data, "\x00")) != 0 {
				return "nonzero", nil
			}
		}
	}
	if zero {
		return "zero", nil
	}
	layout, err := haCopyLayout(p.r.Request)
	if err != nil {
		return "", err
	}
	return haCopyVerified(ctx, layout, files, nil)
}

var errPilotLost = errors.New("pilot connection lost")

type pilotWatch struct {
	ctx  context.Context
	kill context.CancelFunc
	done chan struct{}
}

func (w *pilotWatch) stop() {
	// Drain already queued events before accepting the final status.
	w.kill()
	<-w.done
}

// Arm and Bootstrap have separate request contexts. Subscribe before checking
// readiness and keep the same stream across the gap between those requests.
func (p *InitPilot) startWatch(ctx context.Context) error {
	watchCtx, cancel := context.WithCancelCause(context.Background())
	cmdCtx, kill := context.WithCancel(watchCtx)
	w := &pilotWatch{watchCtx, kill, make(chan struct{})}
	cmd := exec.CommandContext(cmdCtx, "drbdsetup", "events2", "--color=never", p.d.name())
	out, err := cmd.StdoutPipe()
	if err != nil || cmd.Start() != nil {
		kill()
		cancel(errPilotLost)
		return errPilotLost
	}
	ready := make(chan struct{})
	go func() {
		defer close(w.done)
		defer cmd.Wait()
		// EOF, scanner errors and invalid events all permanently veto the skip.
		defer cancel(errPilotLost)
		s := bufio.NewScanner(out)
		var initial strings.Builder
		for {
			if !s.Scan() {
				return
			}
			line := s.Text()
			initial.WriteString(line + "\n")
			if line == "exists -" {
				if p.d.checkEvents(initial.String(), "initial") != nil {
					return
				}
				close(ready)
				break
			}
		}
		for s.Scan() {
			fields := strings.Fields(s.Text())
			if len(fields) < 4 || fields[0] != "change" || fields[2] != "name:"+p.d.name() {
				return
			}
			switch fields[1] {
			case "connection":
				if !slices.Contains(fields, "connection:Connected") {
					return
				}
			case "path":
				if !slices.Contains(fields, "established:yes") {
					return
				}
			case "resource", "device", "peer-device":
			default:
				return
			}
		}
		if s.Err() == nil && cmdCtx.Err() != nil {
			cancel(nil) // Expected EOF after stop, not a lost connection.
		}
	}()
	select {
	case <-ready:
		p.watch = w
		return nil
	case <-w.ctx.Done():
		w.stop()
		return errPilotLost
	case <-ctx.Done():
		w.stop()
		return ctx.Err()
	}
}

func (p *InitPilot) Arm(ctx context.Context, skip bool) (err error) {
	d := p.d
	r, err := readHARecord(d.dir)
	if err != nil {
		return err
	}
	want := p.r.Request
	want.Action = "ready"
	if r.Step != "ready" || r.Pending != "" || !reflect.DeepEqual(r.Request, want) || !reflect.DeepEqual(r.LVs, d.lvs) || r.BootID != p.r.BootID || skip && !p.blank {
		return errors.New("pilot not eligible")
	}
	if err := r.verifyLVs(ctx, d); err != nil {
		return err
	}
	if skip && d.node == d.set.Source {
		if err := p.startWatch(ctx); err != nil {
			return err
		}
		defer func() {
			if p.watch.ctx.Err() != nil {
				err = errPilotLost
			}
			if err != nil {
				p.watch.stop()
			}
		}()
	}
	if err := d.ready(ctx); err != nil {
		return err
	}
	r.Pending = "initializing"
	if err := r.write(d.dir); err != nil {
		return err
	}
	p.r = r
	p.skip = skip
	return nil
}

// Single synchronous invocation. The controller sends the go-ahead only
// after both durable receipts. No resume or fallback after consumption.
func (p *InitPilot) Bootstrap(ctx context.Context, afterClear func(int) error) (err error) {
	d := p.d
	if d.node != d.set.Source || p.r.Pending != "initializing" {
		return errors.New("pilot not armed")
	}
	p.r.Pending = "consumed"
	if !p.skip {
		if err := d.bootstrap(ctx); err != nil {
			return err
		}
	} else {
		// Interrupt both haWait loops on loss, even if a reconnect would
		// make the next snapshot look healthy again.
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		defer cancel()
		defer context.AfterFunc(p.watch.ctx, cancel)()
		defer func() {
			p.watch.stop()
			if context.Cause(p.watch.ctx) == errPilotLost {
				p.r.Pending = "consumed"
				err = errPilotLost
			}
		}()
		if p.watch.ctx.Err() != nil {
			return errPilotLost
		}
		if err := p.initializeBlank(ctx, afterClear); err != nil {
			return err
		}
	}
	if err := p.Synced(ctx); err != nil {
		return err
	}
	p.r.Pending = "synced"
	return nil
}

func (p *InitPilot) initializeBlank(ctx context.Context, afterClear func(int) error) error {
	d := p.d
	if err := d.ready(ctx); err != nil {
		return err
	}
	for i, minor := range d.set.Nodes[d.node].Minors {
		inv, err := ReadHAInventory(ctx)
		if err != nil {
			return err
		}
		if len(inv.Resources) != 1 || inv.Resources[0].Name != d.name() {
			return errors.New("unexpected resource")
		}
		r := inv.Resources[0]
		peer := 1 - d.node
		if r.Role != "Secondary" || r.Connections[peer] != "Connected" || r.Connections[2] != "Connected" || len(r.Volumes) != len(d.lvs) {
			return errPilotLost
		}
		v := r.Volumes[i]
		if v.Number != i || v.Minor != minor || v.Quorum != "yes" || v.Disk != "Inconsistent" ||
			v.Peers[peer] != (HAPeerVolume{Disk: "Inconsistent", Replication: "Established"}) ||
			v.Peers[2] != (HAPeerVolume{Disk: "Diskless", Replication: "Established"}) {
			return fmt.Errorf("unexpected fresh volume: %+v", v)
		}
		// Earlier volumes are no longer fresh. Apply the same GI check as
		// freshGenerations only to the volume about to be cleared.
		gi, err := blockCommand(ctx, "drbdsetup", "get-gi", d.name(), strconv.Itoa(peer), strconv.Itoa(i))
		if err != nil {
			return err
		}
		if !strings.HasPrefix(gi, "0000000000000004:0000000000000000:0000000000000000:0000000000000000:") {
			return fmt.Errorf("DRBD volume %d is not new", i)
		}
		if p.watch.ctx.Err() != nil {
			return errPilotLost
		}
		if _, err := blockCommand(ctx, "drbdsetup", "new-current-uuid", strconv.Itoa(minor), "--clear-bitmap"); err != nil {
			return err
		}
		if afterClear != nil {
			if err := afterClear(i); err != nil {
				return err
			}
		}
		if p.watch.ctx.Err() != nil {
			return errPilotLost
		}
	}
	if err := haWait(ctx, 30*time.Second, func(ctx context.Context) error { return d.inspect(ctx, "secondary") }); err != nil {
		return err
	}
	if p.watch.ctx.Err() != nil {
		return errPilotLost
	}
	return d.adm(ctx, "primary")
}

func (p *InitPilot) Synced(ctx context.Context) error {
	if p.watch != nil && context.Cause(p.watch.ctx) == errPilotLost {
		return errPilotLost
	}
	err := haWait(ctx, 30*time.Second, p.d.synced)
	if p.watch != nil && context.Cause(p.watch.ctx) == errPilotLost {
		return errPilotLost
	}
	return err
}

func (p *InitPilot) Copy(ctx context.Context) (string, error) {
	if p.r.Pending != "synced" {
		return "", errors.New("pilot not synchronized")
	}
	p.r.Pending = "consumed"
	r := p.r
	r.Request.Action = "copy"
	err := p.server.executeHA(ctx, &r, p.d)
	return r.Digest, err
}

// PreCopy pins the whole fenced Primary. A failed round consumes the local
// authorization permanently. The on-disk journal stays pending even on success.
func (p *InitPilot) PreCopy(ctx context.Context, final bool, copySet func([]*os.File) error) (string, error) {
	d := p.d
	if !p.skip || d.node != d.set.Source || p.r.Pending != "synced" {
		return "", errors.New("pilot not synchronized")
	}
	p.r.Pending = "consumed"
	pins := make([]haCopyFile, len(d.lvs))
	files := make([]*os.File, len(pins))
	check := func() error {
		for i, minor := range d.set.Nodes[d.node].Minors {
			if err := pins[i].checkDRBD(minor, d.set.Sizes[i]); err != nil {
				return err
			}
		}
		return d.synced(ctx)
	}
	for i, minor := range d.set.Nodes[d.node].Minors {
		f, err := os.OpenFile(fmt.Sprintf("/dev/drbd%d", minor), os.O_RDWR|unix.O_EXCL, 0)
		if err != nil {
			return "", err
		}
		defer f.Close()
		pins[i].file, files[i] = f, f
	}
	if err := check(); err != nil {
		return "", err
	}
	if err := copySet(files); err != nil {
		return "", err
	}
	if err := check(); err != nil {
		return "", err
	}
	if final {
		return p.server.haLocalDigest(ctx, p.r.Request)
	}
	p.r.Pending = "synced"
	return "verified", nil
}

func (p *InitPilot) Down(ctx context.Context) error {
	if p.watch != nil {
		p.watch.stop()
	}
	if p.d.node == p.d.set.Source {
		if err := p.d.demote(ctx); err != nil {
			return err
		}
	}
	return p.d.down(ctx)
}
