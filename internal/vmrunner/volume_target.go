package vmrunner

import (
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
		!q.validBlockRequest() || q.Action != "target" ||
		q.SizeBytes <= 0 || q.SizeBytes != r.ContentLength || q.SizeBytes != q.Block.SizeBytes {
		respondError(w, http.StatusBadRequest, errors.New("invalid volume target or stream length"))
		return
	}
	ctx, unlock := s.lockBlock(w, r, q.Name, true)
	if unlock == nil {
		return
	}
	defer unlock()
	var write thinWrite
	defer write.close()
	f, err := (blockRegistry{blockDir, loadBlockState}).openVolumeTarget(ctx, q, &write)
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

// The VM lock pins the claim through verification. Release the registry
// after publishing the write and opening the verified exclusive device FD.
func (r blockRegistry) openVolumeTarget(ctx context.Context, q BlockRequest, write *thinWrite) (*os.File, error) {
	var f *os.File
	err := r.withLock(ctx, unix.LOCK_EX, true, func(ctx context.Context, p blockPolicy, claims blockClaims) error {
		c, err := claims.volumeTarget(p, q)
		if err != nil {
			return err
		}
		if err := write.begin(ctx, r.dir, c); err != nil {
			return err
		}
		f, err = c.open(ctx, true)
		return err
	})
	return f, err
}

func (claims blockClaims) volumeTarget(p blockPolicy, q BlockRequest) (blockClaim, error) {
	id, err := uuid.Parse(q.OperationID)
	if err != nil || id == uuid.Nil || id.String() != q.OperationID || q.Action != "target" || !q.validBlockRequest() ||
		q.Device != q.Block.Device || q.Storage != q.Block.Storage || q.SizeBytes != q.Block.SizeBytes {
		return blockClaim{}, errors.New("invalid volume target")
	}
	c, err := claims.lookup(p, q)
	if err != nil {
		return blockClaim{}, err
	}
	if c.OperationID != q.OperationID || rootID(q.ID) && (!c.Image || c.RequestedBytes != q.SizeBytes) {
		return blockClaim{}, errors.New("volume target operation does not match claim")
	}
	return c, nil
}

// Both drives belong to the same locked VM. Pin them together but never
// hold the global claims lock while waiting for transfer grants.
func copyRoot(ctx context.Context, q BlockRequest) error {
	var src, dst *os.File
	var write thinWrite
	defer write.close()
	err := withBlockRegistry(ctx, unix.LOCK_EX, true, func(ctx context.Context, p blockPolicy, claims blockClaims) error {
		from, to, err := claims.rootMove(p, q)
		if err != nil {
			return err
		}
		if err := write.begin(ctx, blockDir, to); err != nil {
			return err
		}
		src, err = from.open(ctx, false)
		if err != nil {
			return err
		}
		dst, err = to.open(ctx, true)
		if err != nil {
			src.Close()
		}
		return err
	})
	if err != nil {
		return err
	}
	image := transfer.Reader(ctx, src, transfer.Read, q.Source.Storage)
	return errors.Join(writeVerifiedImage(ctx, dst, image, q.Block), dst.Close(), src.Close())
}

func (claims blockClaims) rootMove(p blockPolicy, q BlockRequest) (blockClaim, blockClaim, error) {
	if q.Action != "copy-root" || !q.validBlockRequest() {
		return blockClaim{}, blockClaim{}, errors.New("invalid root move")
	}
	from, err := claims.lookup(p, BlockRequest{Name: q.Name, ID: q.ID, Action: "copy", Block: *q.Source})
	if err != nil {
		return blockClaim{}, blockClaim{}, err
	}
	q.Action, q.Source = "target", nil
	to, err := claims.volumeTarget(p, q)
	if err != nil {
		return blockClaim{}, blockClaim{}, err
	}
	if from.Target == to.Target || from.Identity == to.Identity {
		return blockClaim{}, blockClaim{}, errors.New("root move requires distinct devices and pools")
	}
	return from, to, nil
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
	return transfer.VerifyReadback(ctx, f, b.SizeBytes, b.Storage, want.Sum(nil))
}
