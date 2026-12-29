package vmrunner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"
	"srv/internal/coldstore"
	"srv/internal/storage"
	"srv/internal/transfer"
)

func (r *coldDiskRecord) matchRoot(q ColdRequest) error {
	if r == nil || r.Root == nil && q.Root == nil {
		return nil
	}
	if r.Root != nil && q.Root != nil {
		want := *r.Root
		// A retained generation does not constrain later offline growth.
		if (r.Phase == coldHot || r.Phase == coldPurged) && q.Root.SizeBytes > want.SizeBytes {
			want.SizeBytes = q.Root.SizeBytes
		}
		if want == *q.Root {
			return nil
		}
	}
	return errors.New("cold generation belongs to a different root disk")
}

type coldRootDevice interface {
	local(context.Context, ColdRequest, *coldDiskRecord) (target string, present bool, err error)
	copyTo(context.Context, ColdRequest, *os.File) error
	release(context.Context, ColdRequest) error
	restore(context.Context, ColdRequest, *coldDiskRecord, *os.File) error
}

// The name lock spans the entire operation. The local journal pins the pool
// mapping and claim token; the cold host receives an ordinary image object.
func (s *Server) coldRootLocked(ctx context.Context, q ColdRequest, r *coldDiskRecord, dev coldRootDevice) (ColdStatus, error) {
	hot := ColdStatus{Phase: "hot"}
	if r == nil {
		if _, err := os.Lstat(s.coldMarker(q.Name)); !errors.Is(err, os.ErrNotExist) {
			return ColdStatus{}, errors.New("cold marker without authoritative runner journal")
		}
		if q.Action == "delete" || q.Action == "fence-delete" {
			return hot, os.Remove(s.coldStageDir(q.Name))
		}
	}
	if r != nil && q.Action == "delete" {
		// An interrupted allocation is not yet a normal, releasable claim.
		if r.Phase == coldRestoring {
			if _, _, err := dev.local(ctx, q, r); err != nil {
				return ColdStatus{}, err
			}
		}
		return hot, s.purgeCold(ctx, q, r)
	}
	target, local, err := dev.local(ctx, q, r)
	if err != nil {
		return ColdStatus{}, err
	}
	if !local {
		if r == nil || !r.Remote || r.Object.Size != q.Root.SizeBytes {
			return ColdStatus{}, errors.New("authoritative root LV unavailable; refusing stale remote fallback")
		}
		switch q.Action {
		case "offload":
			if err := s.advanceCold(q, r, coldEvicted); err != nil {
				return ColdStatus{}, err
			}
			return r.status(), s.cleanColdStages(ctx, q)
		case "hydrate":
			if err := s.hydrateRoot(transfer.WithPriority(ctx, transfer.Restore), q, r, dev); err != nil {
				return ColdStatus{}, err
			}
		default:
			return ColdStatus{}, errors.New("hydrate the cold disk before purging its remote copy")
		}
	}
	if r != nil {
		// The old claim survived eviction, or the verified replacement was
		// committed before the runner could acknowledge hydration.
		if r.Phase == coldPurged {
			if err := s.finishColdPurge(q); err != nil {
				return ColdStatus{}, err
			}
		} else {
			if err := s.advanceCold(q, r, coldLocal); err != nil {
				return ColdStatus{}, err
			}
			if q.Action == "hydrate" {
				return r.status(), s.cleanColdStages(ctx, q)
			}
			if err := s.purgeCold(ctx, q, r); err != nil {
				return ColdStatus{}, err
			}
		}
	}
	if q.Action != "offload" {
		return hot, nil
	}
	if s.config.ColdStorage.Host == "" {
		return ColdStatus{}, errors.New("cold storage is disabled")
	}
	if err := os.Mkdir(s.coldStageDir(q.Name), 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return ColdStatus{}, err
	}
	if err := os.MkdirAll(s.coldDir(q.Name), 0700); err != nil {
		return ColdStatus{}, err
	}
	if err := storage.SyncPath(s.receiptDir(q.Name)); err != nil {
		return ColdStatus{}, err
	}
	r = &coldDiskRecord{Version: 2, InstanceID: q.InstanceID, Host: s.config.ColdStorage.Host,
		Root: q.Root, Target: target, Object: coldstore.Object{ID: uuid.NewString()}}
	if err := s.advanceCold(q, r, coldBegin); err != nil {
		return ColdStatus{}, err
	}
	if err := s.uploadRoot(ctx, q, r, dev); err != nil {
		// No release has been attempted, even after a lost upload reply.
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		return ColdStatus{}, errors.Join(err, s.advanceCold(q, r, coldLocal), s.cleanColdStages(cleanup, q))
	}
	if err := s.advanceCold(q, r, coldUploadAck); err != nil {
		return ColdStatus{}, err
	}
	if err := dev.release(ctx, q); err != nil {
		return ColdStatus{}, err
	}
	if err := s.advanceCold(q, r, coldEvicted); err != nil {
		return ColdStatus{}, err
	}
	return r.status(), s.cleanColdStages(ctx, q)
}

func (s *Server) uploadRoot(ctx context.Context, q ColdRequest, r *coldDiskRecord, dev coldRootDevice) error {
	remote, err := s.coldRemote(r)
	if err != nil {
		return err
	}
	stage := s.coldStageDir(q.Name)
	if err := storage.CheckDiskSpace(stage, q.Root.SizeBytes); err != nil {
		return err
	}
	work, send := filepath.Join(stage, "candidate"), filepath.Join(stage, "send")
	if err := storage.CreateSubvolume(ctx, work); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(work, "rootfs.img"), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	if err := errors.Join(dev.copyTo(ctx, q, f), f.Close()); err != nil {
		return err
	}
	if err := storage.SnapshotSubvolume(ctx, work, send, true); err != nil {
		return err
	}
	obj, err := coldObject(ctx, r.Object.ID, send)
	if err != nil {
		return err
	}
	if obj.Size != q.Root.SizeBytes {
		return errors.New("incomplete cold root image")
	}
	r.Object, r.Remote = obj, true
	if err := s.writeCold(q, r); err != nil {
		return err
	}
	return remote.Put(ctx, obj, send, "")
}

func (s *Server) hydrateRoot(ctx context.Context, q ColdRequest, r *coldDiskRecord, dev coldRootDevice) error {
	if _, err := r.Phase.next(coldRestore, r.Remote); err != nil {
		return err
	}
	remote, err := s.coldRemote(r)
	if err != nil {
		return err
	}
	if err := s.cleanColdStages(ctx, q); err != nil {
		return err
	}
	if err := storage.CheckDiskSpace(s.coldStageDir(q.Name), r.Object.Size); err != nil {
		return err
	}
	if err := s.advanceCold(q, r, coldRestore); err != nil {
		return err
	}
	receive := filepath.Join(s.coldStageDir(q.Name), "receive")
	if err := os.Mkdir(receive, 0700); err != nil {
		return err
	}
	path, err := remote.Get(ctx, r.Object, receive, "")
	if err != nil {
		return err
	}
	if filepath.Dir(path) != filepath.Join(receive, r.Object.ID) {
		return errors.New("received root escaped private staging directory")
	}
	// Get verifies the immutable object's UUID, length and SHA256.
	f, err := storage.OpenNoSymlinks(filepath.Join(path, "rootfs.img"), unix.O_RDONLY)
	if err != nil {
		return err
	}
	defer f.Close()
	return dev.restore(ctx, q, r, f)
}

type coldRootRegistry struct{ blockRegistry }

func (q ColdRequest) rootRequest(action string) BlockRequest {
	return BlockRequest{Name: q.Name, ID: RootClaimID(q.InstanceID), Action: action, Block: *q.Root}
}

// Reconcile the two durable decisions: eviction may only finish after the
// remote ACK, and a replacement is local only after the registry commit.
func (d coldRootRegistry) local(ctx context.Context, q ColdRequest, r *coldDiskRecord) (string, bool, error) {
	var target string
	var present bool
	err := d.withLock(ctx, unix.LOCK_EX, true, func(ctx context.Context, p blockPolicy, claims blockClaims) error {
		var err error
		target, err = p.target(*q.Root)
		if err != nil || r != nil && r.Target != target {
			return errors.New("cold root pool mapping missing or changed")
		}
		request := q.rootRequest("verify-root")
		for token, c := range claims {
			if c.Name == q.Name && c.ID == request.ID && token != q.Root.Token {
				return errors.New("another root claim exists; finish pending disk operation first")
			}
		}
		c, ok := claims[q.Root.Token]
		if !ok {
			return nil
		}
		if c.Name != q.Name || c.ID != request.ID || c.Block != *q.Root || target != c.Target ||
			r != nil && (r.Phase == coldStored || r.Phase == coldRestoring && c.OperationID != r.Object.ID) {
			return errors.New("unexpected root claim alongside cold generation")
		}
		if r != nil && r.Remote && (r.Phase == coldEvicting && c.State == "releasing" ||
			r.Phase == coldRestoring && (c.State == "creating" || c.State == "releasing")) {
			return claims.release(ctx, c, filepath.Join(d.dir, "claims.json"))
		}
		if _, err := claims.lookup(p, request); err != nil {
			return err
		}
		f, err := c.open(ctx, false)
		if err != nil {
			return err
		}
		present = true
		return f.Close()
	})
	return target, present, err
}

func (d coldRootRegistry) copyTo(ctx context.Context, q ColdRequest, f *os.File) error {
	_, src, err := d.apply(ctx, q.rootRequest("copy"))
	if err != nil {
		return err
	}
	return errors.Join(writeVerifiedImage(ctx, f, src, BlockVolume{SizeBytes: q.Root.SizeBytes}), src.Close())
}

func (d coldRootRegistry) release(ctx context.Context, q ColdRequest) error {
	_, _, err := d.apply(ctx, q.rootRequest("release"))
	return err
}

// Preserve the logical binding, not the old LV identity. Only the root-owned
// journal can request reuse of a token. A creating claim is never mountable.
// Do not hold the global registry lock during the copy and readback.
func (d coldRootRegistry) restore(ctx context.Context, q ColdRequest, r *coldDiskRecord, src *os.File) error {
	c := blockClaim{Name: q.Name, ID: RootClaimID(q.InstanceID), Target: r.Target, Block: *r.Root,
		OperationID: r.Object.ID, State: "creating", Image: true, RequestedBytes: r.Object.Size}
	registry := filepath.Join(d.dir, "claims.json")
	var dst *os.File
	var write thinWrite
	defer write.close()
	err := d.withLock(ctx, unix.LOCK_EX, true, func(ctx context.Context, p blockPolicy, claims blockClaims) error {
		target, err := p.target(c.Block)
		if err != nil || target != c.Target {
			return errors.New("cold root destination mapping changed")
		}
		if err := checkHAPoolFence(d.dir, target); err != nil {
			return err
		}
		if err := admitPoolSpace(ctx, d.dir, target, c.RequestedBytes); err != nil {
			return err
		}
		for token, other := range claims {
			if token == c.Block.Token || other.OperationID == c.OperationID || other.Name == c.Name && other.ID == c.ID {
				return errors.New("conflicting cold root destination claim")
			}
		}
		if present, err := c.lvPresent(ctx, claims); err != nil {
			return err
		} else if present {
			return errors.New("cold root destination LV already exists")
		}
		if err := c.checkPool(ctx, c.RequestedBytes); err != nil {
			return err
		}
		claims[c.Block.Token] = c
		if err := atomicColdJSON(registry, claims, 0600); err != nil {
			return err
		}
		delete(claims, c.Block.Token)
		if err := c.createLV(ctx, c.RequestedBytes, claims); err != nil {
			return err
		}
		if err := write.begin(ctx, d.dir, c); err != nil {
			return err
		}
		dst, err = c.open(ctx, true)
		return err
	})
	if err != nil {
		return err
	}
	image := transfer.Reader(ctx, src, transfer.Read, "")
	if err := errors.Join(writeVerifiedImage(ctx, dst, image, c.Block), dst.Close()); err != nil {
		return err
	}
	return d.withLock(ctx, unix.LOCK_EX, true, func(ctx context.Context, p blockPolicy, claims blockClaims) error {
		old := claims[c.Block.Token]
		target, err := p.target(c.Block)
		if err != nil || target != c.Target || old.Target != c.Target || old.State != "creating" ||
			old.Name != c.Name || old.ID != c.ID || old.Block != c.Block || old.OperationID != c.OperationID {
			return errors.New("cold root allocation changed during hydration")
		}
		delete(claims, c.Block.Token)
		if err := claims.available(c); err != nil {
			return err
		}
		c.State = ""
		claims[c.Block.Token] = c
		return atomicColdJSON(registry, claims, 0600)
	})
}
