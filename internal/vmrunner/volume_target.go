package vmrunner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"
	"srv/internal/transfer"
)

const volumeTargetEndpoint = "/vm/volume-target-v1"

func (c *Client) WriteVolumeTarget(ctx context.Context, q BlockRequest, image io.Reader) error {
	meta, err := json.Marshal(q)
	if err != nil {
		return err
	}
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+volumeTargetEndpoint, io.LimitReader(image, q.SizeBytes))
	if err != nil {
		return err
	}
	r.Header.Set("Srv-Volume", string(meta))
	r.ContentLength = q.SizeBytes
	resp, err := c.httpClient.Do(r)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		var msg errorResponse
		_ = json.NewDecoder(io.LimitReader(resp.Body, 8192)).Decode(&msg)
		return fmt.Errorf("write volume target: %s: %s", resp.Status, msg.Error)
	}
	return nil
}

func (s *Server) handleVolumeTarget(w http.ResponseWriter, r *http.Request) {
	var q BlockRequest
	meta := r.Header.Get("Srv-Volume")
	if r.Method != http.MethodPost || len(meta) > 8192 || json.Unmarshal([]byte(meta), &q) != nil ||
		!validName.MatchString(q.Name) || !dataVolumeID.MatchString(q.ID) || q.Action != "target" ||
		q.SizeBytes <= 0 || q.SizeBytes != r.ContentLength || q.SizeBytes != q.Block.SizeBytes {
		respondError(w, http.StatusBadRequest, errors.New("invalid volume target or stream length"))
		return
	}
	ctx, unlock := s.lockBlock(w, r, q.Name, true)
	if unlock == nil {
		return
	}
	defer unlock()
	f, err := openVolumeTarget(ctx, q)
	if err != nil {
		respondError(w, http.StatusConflict, err)
		return
	}
	if err := errors.Join(writeVerifiedImage(ctx, f, r.Body, q.Block), f.Close()); err != nil {
		respondError(w, http.StatusInternalServerError, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// The VM lock pins the claim through verification. Hold the registry lock
// only until the verified exclusive device FD is open.
func openVolumeTarget(ctx context.Context, q BlockRequest) (*os.File, error) {
	var f *os.File
	err := withBlockRegistry(ctx, unix.LOCK_SH, true, func(ctx context.Context, p blockPolicy, claims blockClaims) error {
		c, err := claims.volumeTarget(p, q)
		if err != nil {
			return err
		}
		f, err = c.open(ctx, true)
		return err
	})
	return f, err
}

func (claims blockClaims) volumeTarget(p blockPolicy, q BlockRequest) (blockClaim, error) {
	id, err := uuid.Parse(q.OperationID)
	if err != nil || id == uuid.Nil || id.String() != q.OperationID || q.Action != "target" ||
		q.Device != q.Block.Device || q.Storage != q.Block.Storage || q.SizeBytes != q.Block.SizeBytes {
		return blockClaim{}, errors.New("invalid volume target")
	}
	c, err := claims.lookup(p, q)
	if err != nil {
		return blockClaim{}, err
	}
	if c.OperationID != q.OperationID {
		return blockClaim{}, errors.New("volume target operation does not match claim")
	}
	return c, nil
}

func writeVerifiedImage(ctx context.Context, f *os.File, image io.Reader, b BlockVolume) error {
	want := sha256.New()
	dst := transfer.Writer(ctx, f, transfer.Write, b.Storage)
	if _, err := io.CopyN(io.MultiWriter(dst, want), image, b.SizeBytes); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	got := sha256.New()
	src := transfer.Reader(ctx, io.NewSectionReader(f, 0, b.SizeBytes), transfer.Read, b.Storage)
	if _, err := io.CopyN(got, src, b.SizeBytes); err != nil {
		return err
	}
	if !bytes.Equal(got.Sum(nil), want.Sum(nil)) {
		return errors.New("volume target verification failed")
	}
	return nil
}
