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
	"path/filepath"
	"reflect"
	"slices"
	"time"

	"golang.org/x/sys/unix"
	"srv/internal/transfer"
)

// QEMU measures snapshot reads independently of successful payload writes.
type haReadProbe struct {
	io.ReaderAt
	read, charged int64
}

func (p *haReadProbe) ReadAt(buf []byte, off int64) (int, error) {
	n, err := p.ReaderAt.ReadAt(buf, off)
	p.read += int64(n)
	return n, err
}

func (b *haBackupIntent) startHAStream(ctx context.Context, journal string, cut haCut) (context.Context, context.CancelFunc, error) {
	b.Phase, b.Expires = "streaming", cut.ReadUntil
	if b.Window == nil {
		b.Expires = cut.Captured.Add(HAStreamTimeout)
	}
	if err := atomicColdJSON(journal, b, 0600); err != nil {
		return nil, nil, err
	}
	if transfer.QEMUHAProbe && b.Window != nil {
		fmt.Printf("HA-WINDOW %s minutes=%d measured_bps=%d\n", b.ManifestID, b.Expires.Sub(cut.Captured)/time.Minute, b.Window.MeasuredBPS)
	}
	ctx, stop := context.WithDeadline(ctx, b.Expires)
	return ctx, stop, nil
}

func (s *Server) streamHACapture(ctx context.Context, w http.ResponseWriter, b *haBackupIntent, pins []pinnedSnapshot, cut haCut, local func(context.Context, []pinnedSnapshot) error) error {
	d := b.guard
	if len(pins) == 0 || len(pins) != len(b.disks) || len(pins) != len(d.set.Sizes) {
		return errors.New("incomplete HA stream set")
	}
	fence := haPoolReservation{b.disks[0].origin.Target, filepath.Join(d.dir, "backup-v1.json"), b.JobID}
	ctx, stop, err := b.startHAStream(ctx, fence.Journal, cut)
	if err != nil {
		return err
	}
	defer stop()
	persisted, lastWrite := b.ReserveBytes, time.Now()
	check := func(ctx context.Context) error {
		if err := fence.verify(blockDir); err != nil {
			return err
		}
		// Unlike inspectHAOwner, require precisely our own descendant.
		r, err := readHARecord(d.dir)
		if err != nil || r.Step != "owned" || r.Pending != "" || r.BootID != b.Owner.BootID || !reflect.DeepEqual(r.Request, b.Binding) || !slices.Equal(r.LVs, d.lvs) {
			return errors.Join(err, errors.New("HA stream owner changed"))
		}
		if err := s.matchHAFence(b.Binding); err != nil {
			return err
		}
		guard := *d
		if err := s.bindLiveOwner(&guard, b.Owner, b.Binding, r.BootID); err != nil {
			return err
		}
		if err := checkHACapacity(ctx, s.haRoot(), d.set, b.disks); err != nil {
			return err
		}
		// Probes are serialized. Checkpoint new lows at most once a minute;
		// markCleanup always flushes the final minimum after the monitor joins.
		b.ReserveBytes = min(b.ReserveBytes, b.disks[0].remaining)
		if b.ReserveBytes < persisted && time.Since(lastWrite) >= time.Minute {
			if err := atomicColdJSON(fence.Journal, b, 0600); err != nil {
				return err
			}
			persisted, lastWrite = b.ReserveBytes, time.Now()
		}
		for i, disk := range b.disks {
			_, status, err := disk.status(ctx)
			if err != nil {
				return err
			}
			if err := status.healthy(); err != nil {
				return err
			}
			f, ok := pins[i].file.(*os.File)
			if !ok || f == nil || disk.receipt.SnapshotUUID == "" || d.set.Sizes[i] >= disk.origin.Block.SizeBytes {
				return errors.New("invalid pinned HA snapshot or payload size")
			}
			snap := disk.origin.snapshotLV()
			snap.Identity = status.identity
			if err := snap.inspect(ctx, int(f.Fd()), 0, true, false); err != nil {
				return err
			}
			if ro, err := unix.IoctlGetInt(int(f.Fd()), unix.BLKROGET); err != nil || ro != 1 {
				return errors.New("HA snapshot lost read protection")
			}
		}
		// Includes BLKGETSIZE64 and sysfs sector counts on every DRBD
		// minor, even volumes not attached to the current guest.
		return guard.inspect(ctx, "backup-live")
	}
	if local != nil {
		if err := http.NewResponseController(w).SetWriteDeadline(b.Expires.Add(time.Minute)); err != nil {
			return err
		}
		return monitorHACapture(ctx, w, check, func(ctx context.Context) error { return local(ctx, pins) })
	}
	return monitorHACapture(ctx, w, check, func(ctx context.Context) error {
		plans, err := s.prepareHADelta(ctx, b, cut.Captured)
		if err != nil {
			return err
		}
		return sendHADisks(ctx, w, cut, pins, d.h.Data[d.node].Pool, b.HALiveBackup, plans)
	})
}

// A canceled context alone cannot wake a blocked net/http Write. Expire
// the socket too, and join both the monitor and the interrupt before the
// handler closes descriptors, drops inherited locks or writes a receipt.
func monitorHACapture(ctx context.Context, w http.ResponseWriter, check func(context.Context) error, consume func(context.Context) error) error {
	rc := http.NewResponseController(w)
	ctx, abort := context.WithCancelCause(ctx)
	defer abort(nil)
	interrupted := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		_ = rc.SetWriteDeadline(time.Now())
		close(interrupted)
	})
	defer func() {
		if !stop() {
			<-interrupted
		}
	}()
	probe := func() error {
		watch := time.AfterFunc(15*time.Second, func() { abort(context.DeadlineExceeded) })
		err := check(haProbeContext(ctx))
		if !watch.Stop() {
			return context.DeadlineExceeded
		}
		return errors.Join(err, context.Cause(ctx))
	}
	if err := probe(); err != nil {
		return err
	}
	finished, joined := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(joined)
		tick := time.NewTicker(2 * time.Second)
		defer tick.Stop()
		for {
			select {
			case <-finished:
				return
			case <-ctx.Done():
				return
			case <-tick.C:
				if err := probe(); err != nil {
					abort(err)
					return
				}
			}
		}
	}()
	err := func() error {
		defer func() { close(finished); <-joined }()
		return consume(ctx)
	}()
	if err != nil || ctx.Err() != nil {
		return errors.Join(err, context.Cause(ctx))
	}
	if err := probe(); err != nil {
		return err
	}
	return rc.SetWriteDeadline(time.Now().Add(time.Minute))
}

func sendHADisks(ctx context.Context, w http.ResponseWriter, cut haCut, pins []pinnedSnapshot, pool string, b HALiveBackup, plans []haDiskPlan) error {
	sizes := b.Binding.Set.Sizes
	framed := b.Delta != nil
	if len(sizes) != len(pins) || framed && (len(plans) != len(pins) || len(b.Binding.Disks) != len(pins)) {
		return errors.New("incomplete HA disk plans")
	}
	rc := http.NewResponseController(w)
	write := func(data []byte) error {
		// Check after setting the stall deadline so a concurrent monitor
		// interrupt can never be overwritten before Write, even for frames.
		if err := rc.SetWriteDeadline(time.Now().Add(time.Minute)); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := w.Write(data)
		if n != len(data) {
			return errors.Join(err, io.ErrShortWrite)
		}
		return err
	}
	start, err := json.Marshal(cut)
	if err != nil {
		return err
	}
	if err := write(append(start, '\n')); err != nil {
		return err
	}
	if err := rc.Flush(); err != nil {
		return err
	}
	buf := make([]byte, 256<<10)
	for i, p := range pins {
		file, ok := p.file.(io.ReaderAt)
		if !ok {
			return errors.New("HA snapshot cannot be read at offset")
		}
		var probe haReadProbe
		readCtx := ctx
		if transfer.QEMUHAProbe {
			probe.ReaderAt = file
			file = &probe
			readCtx = transfer.ProbeReadCharges(ctx, &probe.charged)
		}
		size := sizes[i]
		plan := haDiskPlan{mode: "full", ranges: []backupRange{{0, size}}}
		if framed {
			plan = plans[i]
			header, err := haDiskHeader(b, i, plan.mode, cut.Captured)
			if err != nil {
				return err
			}
			if plan.mode != "delta" && len(plan.ranges) != 1 {
				return errors.New("invalid HA full disk plan")
			}
			if err := write(header); err != nil {
				return err
			}
		}
		var next, sent int64
		for _, r := range plan.ranges {
			if framed {
				if !validHARange(r, size, next, plan.mode) {
					return errors.New("invalid HA stream range")
				}
				next = r.Offset + r.Length
				if err := write(haRangeFrame(r)); err != nil {
					return err
				}
			}
			src := transfer.Reader(readCtx, io.NewSectionReader(file, r.Offset, r.Length), transfer.Read, pool)
			for left := r.Length; left > 0; {
				if err := ctx.Err(); err != nil {
					return err
				}
				n, err := io.ReadFull(src, buf[:min(left, int64(len(buf)))])
				if err != nil {
					return err
				}
				if err := write(buf[:n]); err != nil {
					return err
				}
				sent += int64(n)
				left -= int64(n)
			}
		}
		if framed {
			if err := write(haRangeFrame(backupRange{size, 0})); err != nil {
				return err
			}
		}
		if transfer.QEMUHAProbe {
			fmt.Printf("HA-READ %s %d logical=%d read=%d sent=%d charged=%d since_cut_us=%d mode=%s\n", cut.Manifest, i, size, probe.read, sent, probe.charged, time.Since(cut.Captured).Microseconds(), plan.mode)
		}
	}
	return rc.Flush()
}

func haRangeFrame(r backupRange) []byte {
	var frame [16]byte
	binary.BigEndian.PutUint64(frame[:8], uint64(r.Offset))
	binary.BigEndian.PutUint64(frame[8:], uint64(r.Length))
	return frame[:]
}
