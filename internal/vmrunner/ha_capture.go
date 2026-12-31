package vmrunner

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"time"

	"github.com/google/uuid"
	"srv/internal/transfer"
)

const haCaptureEndpoint = "/vm/ha-capture-v1"
const haCaptureV2Endpoint = "/vm/ha-capture-v2"
const haCutWindow = 12 * time.Second

// Private returns and legacy streams keep their fixed timeout.
const HAStreamTimeout = 30 * time.Minute
const maxHAReadWindow = 2 * time.Hour

type HAReadWindow struct {
	Remote      bool
	MeasuredBPS int64
	Duration    time.Duration
}

// PlanHARead counts the guest payload, including detached volumes. Capacity
// admission independently charges the larger backing LVs and COW space.
func PlanHARead(ctx context.Context, pool string, sizes []int64, remote bool, measured int64, supported bool) (*HAReadWindow, error) {
	var total int64
	for _, n := range sizes {
		if n <= 0 || total+n <= total {
			return nil, errors.New("invalid HA read size")
		}
		total += n
	}
	if total == 0 || measured < 0 {
		return nil, errors.New("invalid HA read forecast")
	}
	dest := transfer.Write
	if remote {
		dest = transfer.Send
	}
	rate := measured
	for _, limit := range []int64{transfer.Rate(ctx, transfer.Read, pool), transfer.Rate(ctx, dest, "")} {
		if limit > 0 && (rate == 0 || limit < rate) {
			rate = limit
		}
	}
	ceiling := maxHAReadWindow
	if measured == 0 || !supported {
		ceiling = HAStreamTimeout
	}
	duration := HAStreamTimeout
	if rate > 0 {
		// With 25% headroom each minute buys 48 seconds of payload.
		// Round up without multiplying a disk size or unbounded rate.
		units := (total-1)/48 + 1
		minutes := (units-1)/rate + 1
		if minutes > int64(ceiling/time.Minute) {
			need := (units-1)/int64(ceiling/time.Minute) + 1
			return nil, fmt.Errorf("HA full scan needs %d minutes at %d B/s; %s window requires at least %d B/s (measurement=%d B/s, window support=%t)", minutes, rate, ceiling, need, measured, supported)
		}
		duration = max(duration, time.Duration(minutes)*time.Minute)
	}
	if !supported {
		return nil, nil // preserve the exact legacy request and control records
	}
	return &HAReadWindow{Remote: remote, MeasuredBPS: measured, Duration: duration}, nil
}

type haCaptureRequest struct {
	HALiveBackup
	Nonce     string
	Stream    bool
	PeerCheck bool `json:",omitempty"`
}

// Keep the comparison request out of both the v1 decoder and the journal.
type haCaptureRequestV2 struct {
	haCaptureRequest
	Delta *HADeltaRequest
}

// Newline-framed control records bracket the exact-length binary payload.
type haCut struct {
	Step      string
	JobID     string
	Manifest  string
	Nonce     string
	Expires   time.Time
	Captured  time.Time
	ReadUntil time.Time `json:",omitzero"`
}

// CaptureHA never receives a command, guest path or credential. The caller
// owns the guest channel; even a broken runner connection must release it.
func (c *Client) CaptureHA(ctx context.Context, b HALiveBackup, freeze func(context.Context) (func() error, error), consume func(time.Time, time.Time, io.Reader) error) (time.Time, error) {
	if !b.valid() || b.ManifestID == "" || freeze == nil {
		return time.Time{}, errors.New("invalid HA capture request")
	}
	if _, err := haCopyLayout(b.Binding); err != nil {
		return time.Time{}, err
	}
	if b.Window != nil && consume == nil {
		return time.Time{}, errors.New("invalid HA stream window")
	}
	if err := checkHAPeer(ctx, b.Binding); err != nil {
		return time.Time{}, err
	}
	// Strict older decoders reject this field before creating any fence.
	request := haCaptureRequest{b, uuid.NewString(), consume != nil, ctx.Value(haPeerCheckKey{}) != nil}
	endpoint := haCaptureEndpoint
	var wire any = request
	if b.Delta != nil {
		if consume == nil || !b.Delta.valid(b) {
			return time.Time{}, errors.New("invalid HA delta request")
		}
		endpoint, wire = haCaptureV2Endpoint, haCaptureRequestV2{request, b.Delta}
	}
	first, err := json.Marshal(wire)
	if err != nil {
		return time.Time{}, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	reservation := time.AfterFunc(time.Minute, cancel)
	defer reservation.Stop()
	reader, writer := io.Pipe()
	defer writer.Close()
	defer reader.Close()
	// MultiReader hides the pipe from Transport.Close. Unblock both the
	// transport and the producer even if cancellation races a pending write.
	stop := context.AfterFunc(ctx, func() { reader.CloseWithError(ctx.Err()) })
	defer stop()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+endpoint, io.MultiReader(bytes.NewReader(first), reader))
	if err != nil {
		return time.Time{}, err
	}
	req.Close = true
	if b.RetainReference && consume != nil && b.Binding.PreCopy == nil {
		req.Header.Set("Srv-HA-Reference", "1")
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return time.Time{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		var msg errorResponse
		if json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&msg) == nil && msg.Error != "" {
			return time.Time{}, fmt.Errorf("%w: %s", ErrBlockRejected, msg.Error)
		}
		return time.Time{}, fmt.Errorf("HA capture rejected: %s", resp.Status)
	}
	body := bufio.NewReader(resp.Body)
	receive := func(cut *haCut) error {
		line, err := body.ReadSlice('\n')
		if err != nil {
			return err
		}
		if err := json.Unmarshal(line, cut); err != nil {
			return err
		}
		// Do not let JSON absorb extra payload bytes as whitespace.
		canonical, err := json.Marshal(cut)
		if err != nil || !bytes.Equal(line[:len(line)-1], canonical) {
			return errors.New("invalid HA capture record")
		}
		return nil
	}
	var cut haCut
	if request.PeerCheck {
		// Preparation can include a delta fallback. Recheck after it but
		// before the runner authorizes freeze or starts the guest deadline.
		want := haCut{Step: "peer-check", JobID: b.JobID, Manifest: b.ManifestID, Nonce: request.Nonce}
		if receive(&cut) != nil || cut != want {
			return time.Time{}, errors.New("missing HA peer check request")
		}
		if err := checkHAPeer(ctx, b.Binding); err != nil {
			return time.Time{}, err
		}
		cut.Step = "peer-ready"
		if err := json.NewEncoder(writer).Encode(cut); err != nil {
			return time.Time{}, err
		}
	}
	if receive(&cut) != nil || cut.Step != "freeze" || cut.JobID != b.JobID || cut.Manifest != b.ManifestID || cut.Nonce != request.Nonce || !cut.Captured.IsZero() || !cut.ReadUntil.IsZero() {
		return time.Time{}, errors.New("missing HA freeze authorization")
	}
	if remaining := time.Until(cut.Expires); remaining <= 0 || remaining > haCutWindow {
		return time.Time{}, errors.New("invalid HA freeze deadline")
	}
	cutCtx, endCut := context.WithDeadline(ctx, cut.Expires)
	defer endCut()
	// Interrupt blocked HTTP reads and writes, not the independent guest thaw.
	stopCut := context.AfterFunc(cutCtx, cancel)
	defer stopCut()
	if err := cutCtx.Err(); err != nil {
		return time.Time{}, err
	}
	// Detect a lost runner even while the guest has not yet sent FROZEN.
	var result haCut
	response := make(chan error, 1)
	go func() {
		err := receive(&result)
		if err != nil {
			endCut()
		}
		response <- err
	}()
	thaw, err := freeze(cutCtx)
	if err != nil {
		cancel()
		return time.Time{}, err
	}
	cut.Step = "frozen"
	err = cutCtx.Err()
	if err == nil {
		err = json.NewEncoder(writer).Encode(cut)
	}
	if err == nil {
		err = <-response
	} else {
		cancel()
	}
	// Do not wait for cleanup or any further RPC before thawing.
	if err = errors.Join(err, thaw(), cutCtx.Err()); err != nil {
		return time.Time{}, err
	}
	if result.JobID != cut.JobID || result.Manifest != cut.Manifest || result.Nonce != cut.Nonce || result.Expires != cut.Expires || result.Step != "thaw" || !result.Captured.Before(cut.Expires) {
		return time.Time{}, errors.New("invalid HA snapshot response")
	}
	readUntil := result.Captured.Add(HAStreamTimeout)
	if b.Window != nil && !result.Captured.IsZero() {
		readUntil = result.Captured.Add(b.Window.Duration)
		if result.ReadUntil != readUntil {
			return time.Time{}, errors.New("wrong HA stream deadline")
		}
	} else if !result.ReadUntil.IsZero() {
		return time.Time{}, errors.New("unexpected HA stream deadline")
	}
	result.Step = "thawed"
	if err := json.NewEncoder(writer).Encode(result); err != nil {
		return time.Time{}, err
	}
	if result.Captured.IsZero() {
		// A failed cut still needs the thaw receipt to release the pool.
		// Let HTTP flush it before canceling, bounded by the cut deadline.
		writer.Close()
		_, _ = body.ReadByte()
		return time.Time{}, errors.New("incomplete HA snapshot set")
	}
	if !stopCut() || !reservation.Stop() || !time.Now().Before(cut.Expires) {
		return time.Time{}, context.DeadlineExceeded
	}
	writer.Close()
	if result.Captured.Location() != time.UTC || result.Captured.Before(cut.Expires.Add(-haCutWindow)) || result.Captured.After(time.Now()) {
		return time.Time{}, errors.New("invalid HA capture time")
	}
	timeout := time.Minute
	if consume != nil {
		timeout = time.Until(readUntil)
	} else if b.Binding.PreCopy != nil {
		// Private copies have no payload boundary here. The runner enforces
		// the copy deadline; allow teardown before it sends the release.
		timeout = time.Until(result.Captured.Add(HAStreamTimeout + time.Minute))
	}
	timer := time.AfterFunc(timeout, cancel)
	defer timer.Stop()
	if consume != nil {
		var start haCut
		result.Step = "streaming"
		if receive(&start) != nil || start != result || ctx.Err() != nil {
			return time.Time{}, errors.New("HA stream not authorized")
		}
		var complete bool
		if b.Delta != nil {
			frames := &haFrameReader{body: body, backup: b, at: start.Captured}
			err = consume(start.Captured, readUntil, frames)
			complete = frames.complete
		} else {
			payload := &io.LimitedReader{R: body}
			for _, size := range b.Binding.Set.Sizes { // overflow checked by haCopyLayout
				payload.N += size
			}
			err = consume(start.Captured, readUntil, payload)
			complete = payload.N == 0
		}
		if err != nil {
			return time.Time{}, err
		}
		if !complete || !timer.Stop() || !time.Now().Before(readUntil) {
			return time.Time{}, errors.New("incomplete or late HA stream")
		}
		timer.Reset(time.Minute) // separate bounded teardown window
	}
	var done haCut
	result.Step = "released"
	if receive(&done) != nil || done != result {
		return time.Time{}, errors.New("HA snapshot set or cleanup not confirmed")
	}
	if _, err := body.ReadByte(); err != io.EOF || !timer.Stop() || ctx.Err() != nil {
		return time.Time{}, errors.New("invalid HA stream termination")
	}
	if transfer.QEMUHAProbe {
		fmt.Printf("HA-RELEASED %s since_cut_us=%d\n", done.Manifest, time.Since(done.Captured).Microseconds())
	}
	return done.Captured, nil
}

func (s *Server) handleHACapture(w http.ResponseWriter, r *http.Request) {
	rc := http.NewResponseController(w)
	if r.Method != http.MethodPost || rc.EnableFullDuplex() != nil {
		respondError(w, 400, errors.New("HA capture requires duplex POST"))
		return
	}
	w.Header().Set("Connection", "close")
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	reservation := time.AfterFunc(time.Minute, cancel)
	defer reservation.Stop()
	deadline := time.Now().Add(time.Minute)
	if rc.SetReadDeadline(deadline) != nil || rc.SetWriteDeadline(deadline) != nil {
		respondError(w, 400, errors.New("cannot bound HA capture"))
		return
	}
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	d.DisallowUnknownFields()
	var req haCaptureRequestV2
	b := &req.haCaptureRequest
	var wire any = b
	v2 := r.URL.Path == haCaptureV2Endpoint
	if v2 {
		wire = &req
	}
	if d.Decode(wire) != nil || !b.valid() || b.ManifestID == "" || !canonicalColdUUID(b.Nonce) ||
		v2 && (!b.Stream || !req.Delta.valid(b.HALiveBackup)) {
		respondError(w, 400, errors.New("invalid HA capture binding"))
		return
	}
	b.Delta = req.Delta // liveBackup needs the offer before reserving the parent.
	// A v1 request without a window describes no destination. Keep its
	// original deadline; never assume it writes to a local directory.
	if requested := b.Window; requested != nil {
		node, err := s.haNode()
		if !b.Stream || err != nil || node != b.Binding.Set.Source || node >= len(s.config.HA.Data) {
			respondError(w, 409, errors.New("invalid HA stream placement"))
			return
		}
		plan, err := PlanHARead(ctx, s.config.HA.Data[node].Pool, b.Binding.Set.Sizes, requested.Remote, requested.MeasuredBPS, true)
		if err != nil || *plan != *requested {
			respondError(w, 409, errors.Join(err, errors.New("HA read window rejected")))
			return
		}
	}
	cut := haCut{JobID: b.JobID, Manifest: b.ManifestID, Nonce: b.Nonce}
	enc := json.NewEncoder(w)
	exchange := func(step, reply string) error {
		cut.Step = step
		if err := enc.Encode(cut); err != nil {
			return err
		}
		if err := rc.Flush(); err != nil {
			return err
		}
		var got haCut
		cut.Step = reply
		if d.Decode(&got) != nil || got != cut || !time.Now().Before(deadline) {
			return fmt.Errorf("missing HA %s receipt", reply)
		}
		return nil
	}
	var local func(context.Context, []pinnedSnapshot) error
	capture := func(ctx context.Context, intent *haBackupIntent) error {
		intent.keepReference = b.Stream && b.Binding.PreCopy == nil && r.Header.Get("Srv-HA-Reference") == "1"
		registry := blockRegistry{blockDir, loadBlockState}
		return registry.runHACapture(ctx, s.haRoot(), intent, func(ctx context.Context, pin func(context.Context) ([]pinnedSnapshot, error)) error {
			if b.PeerCheck {
				if err := exchange("peer-check", "peer-ready"); err != nil {
					return err
				}
			}
			// The guest watchdog has its own independent 15 second limit.
			limit := time.Now().Add(haCutWindow)
			if deadline.Before(limit) {
				return errors.New("insufficient HA reservation time")
			}
			deadline = limit
			if err := errors.Join(rc.SetReadDeadline(limit), rc.SetWriteDeadline(limit)); err != nil {
				return err
			}
			return captureSet(ctx, intent, pin, &cut, exchange, limit, func(pins []pinnedSnapshot) error {
				if d.Decode(new(any)) != io.EOF || !reservation.Stop() || !time.Now().Before(limit) {
					return errors.New("invalid HA capture request termination")
				}
				if err := errors.Join(rc.SetReadDeadline(time.Time{}), rc.SetWriteDeadline(time.Now().Add(time.Minute))); err != nil {
					return err
				}
				if !b.Stream && local == nil {
					return nil
				}
				// The stream owns teardown now. Transfer only verified readers.
				for i := range pins {
					pins[i].finish = nil
				}
				intent.pins = pins
				return nil
			})
		}, func() error {
			cut.Step = "streaming"
			return s.streamHACapture(ctx, w, intent, intent.pins, cut, local)
		})
	}
	var err error
	if b.Binding.PreCopy != nil {
		err = s.captureHAReturn(ctx, *b, func(ctx context.Context, intent *haBackupIntent, copySet func(context.Context, []pinnedSnapshot) error) error {
			local = copySet
			return capture(ctx, intent)
		})
	} else {
		err = s.liveBackup(ctx, b.HALiveBackup, capture)
	}
	if err != nil {
		if cut.Step == "" {
			if transfer.QEMUHAProbe {
				fmt.Printf("HA-REJECTED %s %v\n", b.ManifestID, err)
			}
			respondError(w, 409, err)
		} else {
			s.log.Error("HA capture aborted", "name", b.Binding.Name, "job", b.JobID, "err", err)
		}
		return
	}
	cut.Step = "released"
	_ = enc.Encode(cut)
}

func captureSet(ctx context.Context, intent *haBackupIntent, pin func(context.Context) ([]pinnedSnapshot, error), cut *haCut, exchange func(string, string) error, limit time.Time, afterThaw func([]pinnedSnapshot) error) error {
	d := intent.guard
	path := filepath.Join(d.dir, "backup-v1.json")
	intent.Phase = "capturing"
	intent.Expires = limit.UTC()
	cut.Expires = intent.Expires
	if err := atomicColdJSON(path, intent, 0600); err != nil {
		return err
	}
	if !time.Now().Before(limit) || ctx.Err() != nil {
		return errors.New("HA freeze authorization expired")
	}
	if err := exchange("freeze", "frozen"); err != nil {
		return errors.Join(err, errors.New("guest thaw unconfirmed; manual recovery required"))
	}
	var frozen time.Time
	if transfer.QEMUHAProbe {
		frozen = time.Now()
	}
	var pinned []pinnedSnapshot
	cutCtx, cancel := context.WithDeadline(ctx, limit)
	defer cancel()
	err := d.inspect(cutCtx, "backup-live")
	if err == nil {
		pinned, err = pin(cutCtx)
	}
	if err == nil && len(pinned) == len(intent.Origins) {
		err = d.inspect(cutCtx, "backup-live")
		if err == nil && time.Now().Before(limit) {
			cut.Captured = time.Now().UTC()
			if intent.Window != nil {
				cut.ReadUntil = cut.Captured.Add(intent.Window.Duration)
			}
		}
	}
	thawErr := exchange("thaw", "thawed")
	if transfer.QEMUHAProbe && thawErr == nil {
		fmt.Printf("HA-THAW %s frozen_us=%d\n", cut.Manifest, time.Since(frozen).Microseconds())
	}
	if cut.Captured.IsZero() {
		err = errors.Join(err, errors.New("incomplete or late HA snapshot set"))
	}
	if err == nil && thawErr == nil && ctx.Err() == nil {
		err = afterThaw(pinned)
		if intent.pins != nil {
			return err // The stream now owns teardown, including on cancellation.
		}
	}
	if e := intent.releaseCapture(path, pinned, thawErr); e != nil {
		return errors.Join(err, e)
	}
	intent.Cleared = true // The fence is released under a fresh registry lock.
	return errors.Join(err, ctx.Err())
}

// Without confirmed thaw close our readers, but leave the entire set fenced.
func (intent *haBackupIntent) releaseCapture(path string, pinned []pinnedSnapshot, thawErr error) error {
	if thawErr != nil {
		for _, pin := range pinned {
			if pin.file != nil {
				thawErr = errors.Join(thawErr, pin.file.Close())
			}
		}
		return thawErr
	}
	return errors.Join(intent.markCleanup(path), closeHASnapshots(pinned))
}

func (intent *haBackupIntent) markCleanup(path string) error {
	intent.Phase = "cleanup_pending"
	intent.Expires = time.Now().UTC().Add(time.Minute)
	return atomicColdJSON(path, intent, 0600)
}
