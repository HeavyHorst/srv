package hostbackup

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"

	"golang.org/x/sys/unix"

	"srv/internal/offsite"
	"srv/internal/storage"
	"srv/internal/transfer"
)

// The sender never supplies filenames. After a length-prefixed JSON header,
// each stream consists of bounded blocks ending in zero, then one final
// receipt commits the whole set only after every producer exited successfully.
const blockSize = 1 << 20

// Both endpoints of a local relay share the caller's disk budget, but the
// pipe carries no network traffic.
type localRelay struct{}

type blocks struct{ out io.Writer }

func (b blocks) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if len(p) > blockSize {
		return 0, errors.New("oversize block")
	}
	if err := binary.Write(b.out, binary.BigEndian, uint32(len(p))); err != nil {
		return 0, err
	}
	return b.out.Write(p)
}

func send(ctx context.Context, out io.Writer, dir string, g *generation, parent generation, hook string) error {
	header, err := json.Marshal(g)
	if err != nil {
		return err
	}
	if len(header) > maxManifest {
		return errors.New("oversize header")
	}
	if err := binary.Write(out, binary.BigEndian, uint32(len(header))); err != nil {
		return err
	}
	if _, err := out.Write(header); err != nil {
		return err
	}
	produce := func(name string, args ...string) error {
		cmd := exec.Command(name, args...)
		h := sha256.New()
		var payload io.Writer = blocks{out}
		if ctx.Value(localRelay{}) == nil {
			payload = transfer.Writer(ctx, payload, transfer.Send, "")
		}
		cmd.Stdout = transfer.Writer(ctx, io.MultiWriter(payload, h), transfer.Read, "")
		cmd.Stderr = os.Stderr
		if err := offsite.RunProducer(ctx, cmd); err != nil {
			return err
		}
		g.Hashes = append(g.Hashes, hex.EncodeToString(h.Sum(nil)))
		return binary.Write(out, binary.BigEndian, uint32(0))
	}
	if err := g.produce(dir, parent, hook, produce); err != nil {
		return err
	}
	_, err = io.WriteString(out, g.receipt())
	return err
}

func (g generation) produce(dir string, parent generation, hook string, produce func(string, ...string) error) error {
	// Ordinals can shift when a VM is deleted. A replacement at the same
	// path is a new disk and must be sent in full.
	bases := map[string]string{}
	if g.Parent != "" {
		for _, c := range parent.Components {
			bases[c.SourceUUID] = filepath.Join(dir, parent.ID, c.Path)
		}
	}
	if hook != "" {
		if err := produce(hook); err != nil {
			return fmt.Errorf("database dump: %w", err)
		}
	}
	for _, c := range g.Components {
		args := []string{"send", "-q"}
		if base := bases[c.SourceUUID]; base != "" {
			args = append(args, "-p", base)
		}
		args = append(args, filepath.Join(dir, g.ID, c.Path))
		if err := produce("btrfs", args...); err != nil {
			return fmt.Errorf("send %s: %w", c.Source, err)
		}
	}
	return nil
}

func receiveFile(ctx context.Context, in io.Reader, path string) (string, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	dst := io.MultiWriter(transfer.Writer(ctx, f, transfer.Write, ""), h)
	buf := make([]byte, 32<<10)
	block := &io.LimitedReader{R: in}
	var payload io.Reader = block
	if ctx.Value(localRelay{}) == nil {
		payload = transfer.Reader(ctx, block, transfer.Receive, "")
	}
	for {
		var n uint32
		if err := binary.Read(in, binary.BigEndian, &n); err != nil {
			return "", err
		}
		if n == 0 {
			break
		}
		if n > blockSize {
			return "", errors.New("oversize block")
		}
		block.N = int64(n)
		written, err := io.CopyBuffer(dst, payload, buf)
		if err != nil {
			return "", err
		}
		if written != int64(n) {
			return "", io.ErrUnexpectedEOF
		}
	}
	if err := f.Sync(); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func store(ctx context.Context, dir string, in io.Reader, out io.Writer) error {
	var n uint32
	if err := binary.Read(in, binary.BigEndian, &n); err != nil {
		return err
	}
	if n > maxManifest {
		return errors.New("oversize manifest")
	}
	raw := make([]byte, n)
	if _, err := io.ReadFull(in, raw); err != nil {
		return err
	}
	var g generation
	if err := json.Unmarshal(raw, &g); err != nil {
		return err
	}
	if err := g.validate(); err != nil {
		return err
	}
	if len(g.Hashes) != 0 {
		return errors.New("unexpected hashes in header")
	}
	var parent generation
	if g.Parent != "" {
		chain, err := (archive{dir: dir}).chainFor(g.Parent, g.ParentReceipt)
		if err != nil {
			return err
		}
		for _, base := range chain {
			if err := verify(ctx, filepath.Join(dir, base.ID), base); err != nil {
				return fmt.Errorf("incomplete base %s: %w", base.ID, err)
			}
		}
		parent = chain[len(chain)-1]
	}
	if err := g.checkParent(parent); err != nil {
		return err
	}
	target := filepath.Join(dir, g.ID)
	if _, err := os.Lstat(target); !os.IsNotExist(err) {
		return fmt.Errorf("backup %s already exists or inaccessible", g.ID)
	}
	stage, err := os.MkdirTemp(dir, ".incomplete-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	for _, name := range g.files() {
		hash, err := receiveFile(ctx, in, filepath.Join(stage, name))
		if err != nil {
			return fmt.Errorf("receive %s: %w", name, err)
		}
		g.Hashes = append(g.Hashes, hash)
	}
	token, err := io.ReadAll(io.LimitReader(in, 65))
	if err != nil {
		return err
	}
	if string(token) != g.receipt() {
		return errors.New("missing or mismatched receipt")
	}
	if err := writeJSON(filepath.Join(stage, "backup.json"), g); err != nil {
		return err
	}
	var saved generation
	if err := readJSON(filepath.Join(stage, "backup.json"), &saved); err != nil {
		return err
	}
	if saved.receipt() != g.receipt() {
		return errors.New("stored manifest mismatch")
	}
	if err := verify(ctx, stage, saved); err != nil {
		return err
	}
	if err := unix.Renameat2(unix.AT_FDCWD, stage, unix.AT_FDCWD, target, unix.RENAME_NOREPLACE); err != nil {
		return err
	}
	if err := storage.SyncPath(dir); err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, g.ID, g.receipt())
	return err
}

func writeJSON(path string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if len(data) > maxManifest {
		return errors.New("oversize metadata")
	}
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".metadata-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return err
	}
	return storage.SyncPath(dir)
}
