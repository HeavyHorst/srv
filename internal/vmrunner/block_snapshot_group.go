package vmrunner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strconv"

	"golang.org/x/sys/unix"
)

const snapshotBlocksEndpoint = "/vm/snapshot-blocks-v1"
const checkSnapshotBlocksEndpoint = "/vm/check-snapshot-blocks-v1"

type snapshotBlocksRequest struct {
	Name     string         `json:"name"`
	Requests []BlockRequest `json:"requests"`
}

func (g snapshotBlocksRequest) size() (int64, error) {
	if !validName.MatchString(g.Name) || len(g.Requests) == 0 {
		return 0, errors.New("invalid snapshot group")
	}
	var total int64
	seen := make(map[string]bool)
	for _, q := range g.Requests {
		if (q.Name != "" && q.Name != g.Name) || (!dataVolumeID.MatchString(q.ID) && !rootID(q.ID)) || seen[q.ID] ||
			q.Block.SizeBytes <= 0 || q.Block.SizeBytes > math.MaxInt64-total {
			return 0, fmt.Errorf("invalid or duplicate snapshot volume %q", q.ID)
		}
		seen[q.ID] = true
		total += q.Block.SizeBytes
	}
	return total, nil
}

// CheckSnapshotBlocks checks the whole group before freeze. It grants no
// lease: pinning still checks each cut against fresh space after freeze.
func (c *Client) CheckSnapshotBlocks(ctx context.Context, name string, requests []BlockRequest) error {
	g := snapshotBlocksRequest{Name: name, Requests: requests}
	if _, err := g.size(); err != nil {
		return err
	}
	return c.postBackup(ctx, checkSnapshotBlocksEndpoint, g, name)
}

func (g snapshotBlocksRequest) checkSpace(ctx context.Context, r blockRegistry) error {
	return r.withLock(ctx, unix.LOCK_SH, true, func(ctx context.Context, p blockPolicy, claims blockClaims) error {
		byTarget := make(map[string][]int64)
		for _, q := range g.Requests {
			q.Name, q.Action = g.Name, "snapshot"
			if !q.validBlockRequest() || q.Block.SizeBytes%512 != 0 {
				return errors.New("invalid snapshot request")
			}
			c, err := claims.lookup(p, q)
			if err != nil {
				return err
			}
			if err := c.checkSnapshotOrigin(); err != nil {
				return err
			}
			byTarget[c.Target] = append(byTarget[c.Target], c.snapshotBytes())
		}
		for target, sizes := range byTarget {
			if err := checkHAPoolFence(r.dir, target); err != nil {
				return err
			}
			if err := admitPoolSpace(ctx, r.dir, target, sizes...); err != nil {
				return err
			}
		}
		return nil
	})
}

// SnapshotBlocks calls ready once all snapshots are pinned, before reading
// any disk. Each consume call must read its entire disk before returning.
func (c *Client) SnapshotBlocks(ctx context.Context, name string, requests []BlockRequest, ready func() error, consume func(id string, size int64, r io.Reader) error) error {
	g := snapshotBlocksRequest{Name: name, Requests: requests}
	total, err := g.size()
	if err != nil {
		return err
	}
	if ready == nil || consume == nil {
		return errors.New("missing snapshot callback")
	}
	body, err := c.openBlockStream(ctx, snapshotBlocksEndpoint, g, total)
	if err != nil {
		return err
	}
	defer body.Close()
	if err := ready(); err != nil {
		return err
	}
	for _, q := range requests {
		r := &io.LimitedReader{R: body, N: q.Block.SizeBytes}
		if err := consume(q.ID, r.N, r); err != nil {
			return err
		}
		if r.N != 0 {
			return fmt.Errorf("snapshot %q missing %d bytes: %w", q.ID, r.N, io.ErrUnexpectedEOF)
		}
	}
	return nil
}

func (s *Server) handleSnapshotBlocks(w http.ResponseWriter, r *http.Request) {
	var g snapshotBlocksRequest
	if r.Method != http.MethodPost || json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&g) != nil {
		respondError(w, http.StatusBadRequest, errors.New("invalid snapshot request"))
		return
	}
	s.serveSnapshots(w, r, g)
}

func (s *Server) serveSnapshots(w http.ResponseWriter, r *http.Request, g snapshotBlocksRequest) {
	total, err := g.size()
	if err != nil {
		respondError(w, http.StatusBadRequest, err)
		return
	}
	ctx, unlock := s.lockBlock(w, r, g.Name, false)
	if unlock == nil {
		return
	}
	defer unlock()
	if r.URL.Path == checkSnapshotBlocksEndpoint {
		if err := g.checkSpace(ctx, blockRegistry{blockDir, loadBlockState}); err != nil {
			respondBlockError(w, err)
			return
		}
		_, _ = io.WriteString(w, g.Name)
		return
	}
	g.stream(w, total, s.log, func(q BlockRequest) (pinnedSnapshot, error) {
		d := backupDisk{request: q}
		if err := withBlockRegistry(ctx, unix.LOCK_EX, true, d.pinSnapshot); err != nil {
			d.cow.close()
			return pinnedSnapshot{}, err
		}
		f := blockReader(ctx, d.file, q.Block.Storage)
		return pinnedSnapshot{f, func() error {
			defer d.cow.close()
			return finishSnapshot(context.WithoutCancel(ctx), q)
		}}, nil
	})
}

type pinnedSnapshot struct {
	file   io.ReadCloser
	finish func() error
}

func (g snapshotBlocksRequest) stream(w http.ResponseWriter, total int64, log *slog.Logger, pin func(BlockRequest) (pinnedSnapshot, error)) {
	var pinned []pinnedSnapshot
	next := 0
	var setupErr error
	defer func() {
		// Covers partial setup, failed flush and disks not yet streamed
		// when a previous disk fails or the client disconnects.
		for i := next; i < len(pinned); i++ {
			p := pinned[i]
			if err := errors.Join(p.file.Close(), p.finish()); err != nil {
				id := g.Requests[i].ID
				log.Warn("clean up pinned snapshot", "name", g.Name, "volume", id, "err", err)
				if setupErr != nil {
					setupErr = errors.Join(setupErr, fmt.Errorf("clean up snapshot %s: %w", id, err))
				}
			}
		}
		if setupErr != nil {
			respondBlockError(w, setupErr)
		}
	}()
	for _, q := range g.Requests {
		q.Name, q.Action = g.Name, "snapshot"
		p, err := pin(q)
		if err != nil {
			setupErr = err
			return
		}
		pinned = append(pinned, p)
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(total, 10))
	w.WriteHeader(http.StatusOK)
	if err := http.NewResponseController(w).Flush(); err != nil {
		panic(http.ErrAbortHandler)
	}
	for _, q := range g.Requests {
		// streamSnapshot takes ownership and commits each disk separately.
		p := pinned[next]
		next++
		if err := streamSnapshot(w, p.file, q.Block.SizeBytes, p.finish); err != nil {
			log.Warn("stream block snapshot", "name", g.Name, "volume", q.ID, "err", err)
			panic(http.ErrAbortHandler)
		}
	}
}
