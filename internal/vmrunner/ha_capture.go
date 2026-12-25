package vmrunner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/google/uuid"
)

const haCaptureEndpoint = "/vm/ha-capture-v1"
const haCutWindow = 12 * time.Second

// This exchange holds both locks on one connection. A successful cut is
// discarded after thaw until the offsite reader can consume the pinned set.
type haCut struct {
	Step     string
	Manifest string
	Nonce    string
	Expires  time.Time
	Captured time.Time
}

// CaptureHA never receives a command, guest path or credential. The caller
// owns the guest channel; even a broken runner connection must release it.
func (c *Client) CaptureHA(ctx context.Context, b HALiveBackup, freeze func(context.Context) (func() error, error)) (time.Time, error) {
	if !b.valid() || b.ManifestID == "" || freeze == nil {
		return time.Time{}, errors.New("invalid HA capture request")
	}
	if _, err := haCopyLayout(b.Binding); err != nil {
		return time.Time{}, err
	}
	first, err := json.Marshal(b)
	if err != nil {
		return time.Time{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	reader, writer := io.Pipe()
	defer writer.Close()
	defer reader.Close()
	// MultiReader hides the pipe from Transport.Close. Unblock both the
	// transport and the producer even if cancellation races a pending write.
	stop := context.AfterFunc(ctx, func() { reader.CloseWithError(ctx.Err()) })
	defer stop()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+haCaptureEndpoint, io.MultiReader(bytes.NewReader(first), reader))
	if err != nil {
		return time.Time{}, err
	}
	req.Close = true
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
	d := json.NewDecoder(io.LimitReader(resp.Body, 4096))
	d.DisallowUnknownFields()
	var cut haCut
	if d.Decode(&cut) != nil || cut.Step != "freeze" || cut.Manifest != b.ManifestID || !canonicalColdUUID(cut.Nonce) || !cut.Captured.IsZero() {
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
		err := d.Decode(&result)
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
	if result.Manifest != cut.Manifest || result.Nonce != cut.Nonce || result.Expires != cut.Expires || result.Step != "thaw" || !result.Captured.Before(cut.Expires) {
		return time.Time{}, errors.New("invalid HA snapshot response")
	}
	result.Step = "thawed"
	if err := json.NewEncoder(writer).Encode(result); err != nil {
		return time.Time{}, err
	}
	if !stopCut() || !time.Now().Before(cut.Expires) {
		return time.Time{}, context.DeadlineExceeded
	}
	writer.Close()
	var done haCut
	result.Step = "released"
	if d.Decode(&done) != nil || done != result || done.Captured.IsZero() || d.Decode(new(any)) != io.EOF {
		return time.Time{}, errors.New("HA snapshot set or cleanup not confirmed")
	}
	return done.Captured, ctx.Err()
}

func (s *Server) handleHACapture(w http.ResponseWriter, r *http.Request) {
	rc := http.NewResponseController(w)
	if r.Method != http.MethodPost || rc.EnableFullDuplex() != nil {
		respondError(w, 400, errors.New("HA capture requires duplex POST"))
		return
	}
	w.Header().Set("Connection", "close")
	ctx, cancel := context.WithTimeout(r.Context(), time.Minute)
	defer cancel()
	deadline, _ := ctx.Deadline()
	if rc.SetReadDeadline(deadline) != nil || rc.SetWriteDeadline(deadline) != nil {
		respondError(w, 400, errors.New("cannot bound HA capture"))
		return
	}
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	d.DisallowUnknownFields()
	var b HALiveBackup
	if d.Decode(&b) != nil || !b.valid() || b.ManifestID == "" {
		respondError(w, 400, errors.New("invalid HA capture binding"))
		return
	}
	cut := haCut{Manifest: b.ManifestID, Nonce: uuid.NewString()}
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
	err := s.liveBackup(ctx, b, func(ctx context.Context, intent *haBackupIntent) error {
		return s.withHACapacity(ctx, intent, func(ctx context.Context, pin func(context.Context) ([]pinnedSnapshot, error)) error {
			// The guest watchdog has its own independent 15 second limit.
			limit := time.Now().Add(haCutWindow)
			if deadline.Before(limit) {
				return errors.New("insufficient HA reservation time")
			}
			deadline = limit
			if err := rc.SetReadDeadline(limit); err != nil {
				return err
			}
			return captureSet(ctx, intent, pin, &cut, exchange, limit)
		})
	})
	if err != nil {
		if cut.Step == "" {
			respondError(w, 409, err)
		} else {
			s.log.Error("HA capture aborted", "name", b.Binding.Name, "job", b.JobID, "err", err)
		}
		return
	}
	cut.Step = "released"
	_ = enc.Encode(cut)
}

func captureSet(ctx context.Context, intent *haBackupIntent, pin func(context.Context) ([]pinnedSnapshot, error), cut *haCut, exchange func(string, string) error, limit time.Time) error {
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
		}
	}
	if e := intent.releaseCapture(path, pinned, exchange("thaw", "thawed")); e != nil {
		return errors.Join(err, e)
	}
	if cut.Captured.IsZero() {
		err = errors.Join(err, errors.New("incomplete or late HA snapshot set"))
	}
	if e := os.Remove(path); e != nil {
		return errors.Join(err, e)
	}
	return errors.Join(err, ctx.Err(), syncDirectory(d.dir))
}

// Leave the capturing record intact without a receipt. A failed journal
// transition must not skip LV cleanup or authorize removal of the fence.
func (intent *haBackupIntent) releaseCapture(path string, pinned []pinnedSnapshot, thawErr error) error {
	if thawErr == nil {
		intent.Phase = "cleanup_pending"
		intent.Expires = time.Now().UTC().Add(time.Minute)
		thawErr = atomicColdJSON(path, intent, 0600)
	}
	return errors.Join(thawErr, closeHASnapshots(pinned))
}
