package coldstore

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"

	"srv/internal/storage"
)

// ValidateRoot checks trust and filesystem without taking the receive lock.
// A sender must not wait for an unrelated incoming stream before producing
// bytes: opposite-direction migrations could otherwise deadlock. Operations
// on the object namespace still lock and recover stages through withServer.
func ValidateRoot(root string) error {
	if os.Geteuid() != 0 {
		return errors.New("cold store must run as root")
	}
	if err := trustedRoot(root, os.Lstat); err != nil {
		return err
	}
	return storage.RequireBtrfs(root)
}

// Receive publishes a trusted btrfs stream using the same validation, locking,
// and durable immutable publication as the SSH server. root is an existing
// administrator-chosen private btrfs directory, never a peer-supplied path.
// An exact existing object is retained and the redundant stream is consumed,
// allowing concurrent same-base transfers and lost-ack retries to succeed.
func Receive(ctx context.Context, root string, o Object, in io.Reader) error {
	if err := o.validate(); err != nil {
		return err
	}
	return receive(ctx, root, o, in, nil, 0)
}

// ReceiveIndexed independently derives a packed generation's block index.
func ReceiveIndexed(ctx context.Context, root string, o Object, in io.Reader, spec IndexSpec, age time.Duration) error {
	if err := spec.Validate(o); err != nil {
		return err
	}
	if age <= 0 {
		return errors.New("invalid full verification age")
	}
	return receive(ctx, root, o, in, &spec, age)
}

func receive(ctx context.Context, root string, o Object, in io.Reader, spec *IndexSpec, age time.Duration) error {
	ctx, cancel := bounded(ctx, 0)
	defer cancel()
	return withServer(ctx, root, func(s server) error {
		s.indexed = spec != nil
		if actual, err := s.stat(ctx, o.ID); err == nil {
			if actual != o {
				return errors.New("immutable object already exists with different metadata")
			}
			_, err = io.Copy(io.Discard, contextReader{ctx, in})
			if err == nil && spec != nil {
				return CheckIndex(ctx, s.path(o.ID), o, *spec, age)
			}
			return err
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return s.receive(ctx, o, in, "", spec, age)
	})
}

// LocalStat checks a published object's manifest and immutable disk identity.
// Like remote Stat, it does not rescan already-verified disk contents.
func LocalStat(ctx context.Context, root, id string) (Object, error) {
	if !validID(id) {
		return Object{}, errors.New("invalid object ID")
	}
	ctx, cancel := bounded(ctx, 0)
	defer cancel()
	var o Object
	err := withServer(ctx, root, func(s server) error {
		var err error
		s.indexed = true
		o, err = s.stat(ctx, id)
		return err
	})
	return o, err
}

// Clone verifies the exact stored object, including its contents, then creates
// a new writable snapshot at dest. dest is a runner-chosen absent path on the
// same btrfs filesystem, not a peer-supplied path. The stored object is retained.
// A failure after snapshot creation may leave dest published; never remove the
// stored object on failure. The caller owns destination recovery/publication.
func Clone(ctx context.Context, root string, o Object, dest string) error {
	if err := o.validate(); err != nil {
		return err
	}
	return clone(ctx, root, o, dest, nil, 0)
}

// CloneIndexed is only for immediate packed migration import. Hold both
// namespace and generation locks from proof verification through snapshot.
func CloneIndexed(ctx context.Context, root string, o Object, dest string, spec IndexSpec, age time.Duration) error {
	if err := spec.Validate(o); err != nil {
		return err
	}
	return clone(ctx, root, o, dest, &spec, age)
}

func clone(ctx context.Context, root string, o Object, dest string, spec *IndexSpec, age time.Duration) error {
	ctx, cancel := bounded(ctx, 0)
	defer cancel()
	return withServer(ctx, root, func(s server) error {
		s.indexed = spec != nil
		ctx := storage.WithInheritedLock(ctx, s.namespaceLock)
		actual, err := s.stat(ctx, o.ID)
		if err != nil {
			return err
		}
		if actual != o {
			return errors.New("stored object metadata mismatch")
		}
		disk := filepath.Join(s.path(o.ID), "disk")
		if spec != nil {
			pin, err := LockGeneration(ctx, s.path(o.ID))
			if err != nil {
				return err
			}
			defer pin.Close()
			ctx = storage.WithInheritedLock(ctx, pin)
			if _, err := checkIndex(ctx, s.path(o.ID), o, *spec, age); err != nil {
				return err
			}
		} else if err := verifyDisk(ctx, disk, o, true); err != nil {
			return err
		}
		return storage.SnapshotSubvolume(ctx, disk, dest, false)
	})
}

// CancelReceive fences a delayed stream when no receipt has been created.
// Without a receipt we cannot authorize deletion of an existing object.
func CancelReceive(ctx context.Context, root, id string) error {
	if !validID(id) {
		return errors.New("invalid object ID")
	}
	return withServer(ctx, root, func(s server) error {
		if _, err := os.Lstat(s.path(id)); !errors.Is(err, os.ErrNotExist) {
			return errors.New("cannot cancel an unbound object")
		}
		_, err := s.deletionRecord(id, true)
		return err
	})
}

// Remove explicitly deletes an object, retaining all other objects. Referenced
// parents cannot be removed. Like remote Delete, retries are safe and the ID
// is permanently fenced against late receives, even when it was absent.
func Remove(ctx context.Context, root, id string) error {
	if !validID(id) {
		return errors.New("invalid object ID")
	}
	ctx, cancel := bounded(ctx, 0)
	defer cancel()
	return withServer(ctx, root, func(s server) error {
		s.indexed = true
		return s.delete(ctx, id)
	})
}

// Send streams an original or previously received read-only snapshot without SSH.
// The parent, if supplied, must also be a read-only disk snapshot. Object.Parent
// names the receiving store's dependency, not a local path or subvolume UUID.
func Send(ctx context.Context, o Object, snapshotPath, parentPath string, out io.Writer) error {
	if o.BlockHash != "" {
		if err := o.validateIndexed(); err != nil {
			return err
		}
	} else if err := o.validate(); err != nil {
		return err
	}
	if (parentPath == "") != (o.Parent == "") {
		return errors.New("parent path and object parent must be supplied together")
	}
	ctx, cancel := bounded(ctx, 0)
	defer cancel()
	if o.BlockHash != "" {
		return sendIndexed(ctx, o, snapshotPath, parentPath, out)
	}
	id, err := storage.InspectSubvolume(ctx, snapshotPath)
	if err != nil {
		return err
	}
	// btrfs send emits received_uuid when present, otherwise the local UUID.
	if err := verifyDiskIdentity(ctx, snapshotPath, o, id.ReceivedUUID != ""); err != nil {
		return err
	}
	if parentPath != "" {
		if _, err := diskStructure(ctx, parentPath); err != nil {
			return err
		}
		if err := readonly(parentPath); err != nil {
			return err
		}
	}
	return sendLocal(ctx, snapshotPath, parentPath, out)
}

// Pin the local migration protocol to the bounded receiver's decoder.
func sendLocal(ctx context.Context, path, parent string, out io.Writer) error {
	return pipeline(ctx, nil, out, append([]string{"btrfs"}, sendArgs(path, parent)...))
}

func sendArgs(snapshotPath, parentPath string) []string {
	args := []string{"send", "--proto", "2"}
	if parentPath != "" {
		args = append(args, "-p", parentPath)
	}
	return append(args, "--", snapshotPath)
}
