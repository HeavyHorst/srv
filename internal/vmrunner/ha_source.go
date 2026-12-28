package vmrunner

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
	"srv/internal/storage"
)

const haSourceEndpoint = "/vm/ha-source-v1"

type haSourceRequest struct {
	Name   string                 `json:"name"`
	Blocks map[string]BlockVolume `json:"blocks"`
	Last   *StartResultRequest    `json:"last,omitempty"`
}

type haSourceResponse struct {
	Verified bool `json:"verified"`
}

func (q haSourceRequest) valid() bool {
	if !validName.MatchString(q.Name) || q.Blocks == nil || q.Last != nil && (q.Last.Name != q.Name || q.Last.Validate() != nil) {
		return false
	}
	root := false
	for id, b := range q.Blocks {
		if rootID(id) {
			if root || !b.validRoot() {
				return false
			}
			root = true
		} else if !dataVolumeID.MatchString(id) || !canonicalColdUUID(b.Token) || b.Device != "" ||
			!validName.MatchString(b.Storage) || b.Storage == "btrfs" || b.SizeBytes <= 0 || b.SizeBytes%512 != 0 {
			return false
		}
	}
	return true
}

func (c *Client) VerifyHASource(ctx context.Context, name string, blocks map[string]BlockVolume, last *StartResultRequest) error {
	q := haSourceRequest{Name: name, Blocks: blocks, Last: last}
	if !q.valid() {
		return errors.New("invalid HA source")
	}
	var result haSourceResponse
	if err := c.post(ctx, haSourceEndpoint, q, &result); err != nil {
		return err
	}
	if !result.Verified {
		return errors.New("unverified HA source")
	}
	return nil
}

func (s *Server) handleHASource(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		respondError(w, http.StatusMethodNotAllowed, errors.New("HA source requires POST"))
		return
	}
	var q haSourceRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if dec.Decode(&q) != nil || dec.Decode(new(any)) != io.EOF || !q.valid() {
		respondError(w, http.StatusBadRequest, errors.New("invalid HA source"))
		return
	}
	if err := s.verifyHASource(r.Context(), q); err != nil {
		respondError(w, http.StatusConflict, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(haSourceResponse{Verified: true})
}

func (s *Server) verifyHASource(ctx context.Context, q haSourceRequest) error {
	// Never create lifecycle state for a VM that hasn't started yet. If its
	// first start races the observation, reject the newly created journal.
	dir := s.receiptDir(q.Name)
	lock, err := storage.OpenNoSymlinks(filepath.Join(dir, "lock"), unix.O_RDONLY|unix.O_NONBLOCK)
	if err == nil {
		defer lock.Close()
		if err := unix.Flock(int(lock.Fd()), unix.LOCK_SH|unix.LOCK_NB); err != nil {
			return err
		}
		active, err := s.activeReceipt(q.Name)
		if err != nil || active != nil {
			return errors.New("active or unreadable start receipt")
		}
		if q.Last != nil {
			r, err := s.readReceipt(*q.Last)
			if err != nil || r == nil || r.State != "closed" {
				return errors.New("last start not proven closed")
			}
		}
	} else if q.Last != nil || !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := s.checkPreCopyFence(q.Name); err != nil {
		return err
	}
	if _, err := os.Lstat(s.haFencePath(q.Name)); !errors.Is(err, os.ErrNotExist) {
		return errors.New("HA start fence already present or unreadable")
	}
	root, err := s.delegatedCgroupRoot()
	if err != nil {
		return err
	}
	if _, _, err := resolveFirecrackerCgroupPath(root, q.Name); !errors.Is(err, os.ErrNotExist) {
		return errors.New("VM cgroup not proven absent")
	}
	jail, err := resolveJailerRuntimePaths(s.config.JailerBaseDir, s.config.FirecrackerBinary, q.Name)
	if err != nil {
		return err
	}
	for _, path := range []string{jail.WorkspaceDir, filepath.Join(s.config.InstancesDir, q.Name, "firecracker.sock")} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			return errors.New("VM runtime path not proven absent")
		}
	}
	if err := q.checkClaims(ctx, nil, 0); err != nil {
		return err
	}
	if lock == nil {
		if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
			return errors.New("start journal without verified lock")
		}
	}
	return nil
}

func (q haSourceRequest) checkClaims(ctx context.Context, mounted map[string]string, pid int) error {
	err := withBlockRegistry(ctx, unix.LOCK_SH, len(q.Blocks) != 0, func(ctx context.Context, p blockPolicy, claims blockClaims) error {
		return q.verifyClaims(ctx, p, claims, mounted, pid)
	})
	if len(q.Blocks) == 0 && errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func (q haSourceRequest) verifyClaims(ctx context.Context, p blockPolicy, claims blockClaims, mounted map[string]string, pid int) error {
	for token, c := range claims {
		if c.Name == q.Name && q.Blocks[c.ID].Token != token {
			return errors.New("unexpected HA source claim")
		}
	}
	for id, b := range q.Blocks {
		c, err := claims.lookup(p, BlockRequest{Name: q.Name, ID: id, Block: b})
		if err != nil {
			return err
		}
		// claims.apply may clean up snapshots. Open directly for read-only
		// checks of the kernel size, dm UUID, idle state and LVM ownership.
		if c.SnapshotToken != "" {
			return errors.New("pending HA source snapshot")
		}
		if path := mounted[id]; path != "" {
			// The same preflight as a RAM snapshot verifies the device in
			// Firecracker's jail and its open fd without flushing the guest.
			drive := blockDrive{blockClaim: c}
			_, err := drive.stampRAMLV(ctx, path, pid, true)
			if drive.pin != nil {
				err = errors.Join(err, drive.pin.Close())
			}
			if err != nil {
				return err
			}
			continue
		}
		pin, err := c.open(ctx, false)
		if err != nil {
			return err
		}
		if err := pin.Close(); err != nil {
			return err
		}
	}
	return nil
}
