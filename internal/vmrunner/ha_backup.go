package vmrunner

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"time"

	"github.com/google/uuid"
	"srv/internal/transfer"
)

const haBackupEndpoint = "/vm/ha-backup-v1"

type haBackupRequest struct {
	Binding HARequest `json:"binding"`
	Nonce   string    `json:"nonce"`
	Probe   bool      `json:"probe"`
}

type haPeerCheckKey struct{}

// WithHAPeerCheck supplies the coordinator's read-only replication check.
// Only live cuts need it. Stopped backups read directly from the owner,
// including after takeover while the fenced peer is offline.
func WithHAPeerCheck(ctx context.Context, check func(context.Context, HARequest) error) context.Context {
	return context.WithValue(ctx, haPeerCheckKey{}, check)
}

func checkHAPeer(ctx context.Context, q HARequest) error {
	if check, ok := ctx.Value(haPeerCheckKey{}).(func(context.Context, HARequest) error); ok {
		return check(ctx, q)
	}
	return nil
}

// BackupHA streams the complete ordered set, including detached disks. A nil
// consumer only verifies the stopped owner (slot replay and maintenance).
func (c *Client) BackupHA(ctx context.Context, q HARequest, consume func(io.Reader) error) error {
	if _, err := haCopyLayout(q); err != nil {
		return err
	}
	b := haBackupRequest{Binding: q, Nonce: uuid.NewString(), Probe: consume == nil}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	timer := time.AfterFunc(offsiteProducerTimeout, func() { cancel(context.DeadlineExceeded) })
	resp, err := c.postBlock(ctx, haBackupEndpoint, b)
	timer.Stop()
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body := offsiteBody{resp.Body, timer}
	if consume != nil {
		if err := consume(body); err != nil {
			return err
		}
	}
	return checkBackupEcho(body, b.Nonce)
}

func (s *Server) handleHABackup(w http.ResponseWriter, r *http.Request) {
	var b haBackupRequest
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	d.DisallowUnknownFields()
	if r.Method != http.MethodPost || d.Decode(&b) != nil || d.Decode(new(any)) != io.EOF || !canonicalColdUUID(b.Nonce) {
		respondError(w, 400, errors.New("invalid HA backup request"))
		return
	}
	started := false
	err := s.backupHA(r.Context(), b, func() io.Writer {
		started = true
		w.Header().Set("Content-Type", "application/octet-stream")
		return w
	})
	if err != nil {
		// Once streaming, only the final nonce can authorize publication.
		if !started {
			respondError(w, 409, err)
		}
		return
	}
	_, _ = io.WriteString(w, b.Nonce)
}

func matchBackupDisks(current, q HARequest) error {
	if !reflect.DeepEqual(current.Set, q.Set) || len(current.Disks) != len(q.Disks) {
		return errors.New("HA backup placement mismatch")
	}
	for i, disk := range current.Disks {
		if disk.ID != q.Disks[i].ID || disk.Attached != q.Disks[i].Attached {
			return errors.New("HA backup disk mismatch")
		}
	}
	return nil
}

func (s *Server) backupHA(ctx context.Context, b haBackupRequest, begin func() io.Writer) error {
	q := b.Binding
	if _, err := haCopyLayout(q); err != nil {
		return err
	}
	if !canonicalColdUUID(q.Set.ResourceID) {
		return errors.New("invalid HA backup resource")
	}
	if !b.Probe {
		if err := s.recoverHAResource(ctx, filepath.Join(s.haRoot(), q.Set.ResourceID), nil); err != nil {
			return err
		}
	}
	ctx, unlock, err := s.lockNameInherited(ctx, q.Name)
	if err != nil {
		return err
	}
	defer unlock()
	if err := s.checkPreCopyFence(q.Name); err != nil {
		return err
	}
	if err := s.storageIdleLocked(q.Name); err != nil {
		return err
	}
	if _, err := os.Lstat(s.ramStateDir(q.Name)); !errors.Is(err, os.ErrNotExist) {
		return errors.New("HA backup requires absent RAM state")
	}
	verify := func(pinned bool) error {
		current, err := s.haOwned(ctx, StartRequest{Name: q.Name, InstanceID: q.InstanceID, HAResource: q.Set.ResourceID, HAGeneration: q.Generation}, pinned)
		if err != nil {
			return err
		}
		return matchBackupDisks(current, q)
	}
	if err := verify(false); err != nil {
		return err
	}
	if err := s.recoverBackupIntent(filepath.Join(s.haRoot(), q.Set.ResourceID), true); err != nil || b.Probe {
		return err
	}
	return s.withHAPrimary(ctx, q, func(context.Context) error { return verify(true) }, func(ctx context.Context, files []haCopyFile) error {
		w := begin()
		for i, d := range files {
			src := transfer.Reader(ctx, d.file, transfer.Read, d.pool)
			if _, err := io.CopyN(w, src, q.Set.Sizes[i]); err != nil {
				return err
			}
		}
		return nil
	})
}
