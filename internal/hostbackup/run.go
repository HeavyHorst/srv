package hostbackup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"

	"srv/internal/storage"
	"srv/internal/transfer"
)

var alias = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)

func ssh(ctx context.Context, host string, args ...string) *exec.Cmd {
	opts := []string{"-T", "-oBatchMode=yes", "-oStrictHostKeyChecking=yes", "-oConnectTimeout=30", "-oServerAliveInterval=30", host}
	cmd := exec.CommandContext(ctx, "ssh", append(opts, args...)...)
	cmd.Stderr = os.Stderr
	return cmd
}

func capture(ctx context.Context, root, admin string) (Manifest, error) {
	var m Manifest
	args := []string{"snapshot", "create"}
	if _, priority := transfer.Identity(ctx); priority == transfer.Backup {
		args = append(args, "--automatic")
	}
	out, err := ssh(ctx, admin, args...).Output()
	if err != nil {
		return m, fmt.Errorf("snapshot create: %w", err)
	}
	lines := strings.Split(string(out), "\n")
	id := strings.TrimPrefix(lines[0], "snapshot-created: ")
	dir := filepath.Join(root, id)
	if len(lines) < 2 || !validID(id) || lines[0] != "snapshot-created: "+id || lines[1] != "path: "+dir {
		return m, errors.New("unexpected snapshot response or SRV_DATA_DIR")
	}
	if err := readJSON(filepath.Join(dir, "manifest.json"), &m); err != nil {
		return m, err
	}
	if m.ID != id {
		return m, errors.New("snapshot ID mismatch")
	}
	return m, checkLocal(ctx, root, m)
}

// Check the immutable bundle, not the live VM paths. Keep this separate from
// identity checks so a previous, malformed checkpoint can still be retired.
func checkLocal(ctx context.Context, root string, m Manifest) error {
	if err := checkLocalIdentity(ctx, root, m); err != nil {
		return err
	}
	return checkBundleLayout(ctx, filepath.Join(root, m.ID), m)
}

func checkBundleLayout(ctx context.Context, dir string, m Manifest) error {
	data := filepath.Join(dir, "root")
	disks := make(map[string]bool)
	for _, c := range m.Components[1:] {
		if _, err := storage.ValidateDiskSubvolume(ctx, filepath.Join(dir, c.Path)); err != nil {
			return fmt.Errorf("snapshot disk %s: %w", c.Source, err)
		}
		disks[filepath.Join(data, c.Source)] = true
	}
	return checkStorageLayout(data, disks)
}

func checkLocalIdentity(ctx context.Context, root string, m Manifest) error {
	if err := m.validate(); err != nil {
		return err
	}
	dir := filepath.Join(root, m.ID)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	if len(entries) != len(m.Components)+1 {
		return fmt.Errorf("snapshot inventory mismatch: %s", dir)
	}
	return checkComponents(ctx, dir, m, false)
}

// Only offline imports may use received copies, never local retirement.
func checkComponents(ctx context.Context, dir string, m Manifest, allowReceived bool) error {
	for _, c := range m.Components {
		path := filepath.Join(dir, c.Path)
		id, err := storage.InspectSubvolume(ctx, path)
		if err != nil {
			return err
		}
		original := id.UUID == c.SnapshotUUID && id.ParentUUID == c.SourceUUID
		if !original && !(allowReceived && id.ReceivedUUID == c.SnapshotUUID) {
			return fmt.Errorf("snapshot identity changed: %s", path)
		}
		if err := storage.RequireReadonly(ctx, path); err != nil {
			return err
		}
	}
	return nil
}

// Remove only the previous acknowledged job snapshot, never manual bundles.
func retire(ctx context.Context, root string, m Manifest) error {
	if err := checkLocalIdentity(ctx, root, m); err != nil {
		return err
	}
	dir := filepath.Join(root, m.ID)
	for _, c := range m.Components {
		path := filepath.Join(dir, c.Path)
		id, err := storage.InspectSubvolume(ctx, path)
		if err != nil {
			return err
		}
		if id.UUID != c.SnapshotUUID {
			return errors.New("snapshot changed before retirement")
		}
		if err := storage.DeleteSubvolume(ctx, path, id); err != nil {
			return err
		}
	}
	if err := os.Remove(filepath.Join(dir, "manifest.json")); err != nil {
		return err
	}
	if err := os.Remove(dir); err != nil {
		return err
	}
	return storage.SyncPath(root)
}

type checkpoint struct {
	Root string
	Host string
	Last generation
}

func upload(ctx context.Context, host, root, hook string, g *generation, prev generation, out io.Writer) error {
	var ack bytes.Buffer
	if filepath.IsAbs(host) {
		return direct(ctx, host, root, hook, g, prev, out)
	}
	args := []string{"store"}
	if _, p := transfer.Identity(ctx); p == transfer.Backup {
		args = append(args, "--automatic")
	}
	cmd := ssh(ctx, host, args...)
	cmd.Stdout = &ack
	w, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	err = send(ctx, w, root, g, prev, hook)
	if err = errors.Join(err, w.Close(), cmd.Wait()); err != nil {
		return fmt.Errorf("upload: %w", err)
	}
	if ack.String() != fmt.Sprintln(g.ID, g.receipt()) {
		return errors.New("unconfirmed backup receipt")
	}
	return nil
}

func run(ctx context.Context, state, data, admin, host, hook string, fullEvery int, out io.Writer) error {
	if !alias.MatchString(admin) || (!alias.MatchString(host) && !filepath.IsAbs(host)) || fullEvery < 1 || (hook != "" && !filepath.IsAbs(hook)) {
		return errors.New("require admin SSH alias, destination alias or absolute path, positive full interval and absolute hook path")
	}
	if err := storage.ValidatePath(data); err != nil {
		return err
	}
	root := filepath.Join(data, ".snapshots")
	path := filepath.Join(state, "last.json")
	var before checkpoint
	err := readJSON(path, &before)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err == nil {
		if err := before.Last.validateInventory(before.Last.ID); err != nil {
			return err
		}
	}
	var prev generation
	if err == nil && before.Host == host && before.Root == root {
		prev = before.Last
		var local Manifest
		err = readJSON(filepath.Join(root, prev.ID, "manifest.json"), &local)
		if errors.Is(err, os.ErrNotExist) {
			prev = generation{}
		} else if err != nil {
			return err
		} else if !reflect.DeepEqual(local, prev.Manifest) {
			return errors.New("local base manifest changed")
		}
	}
	m, err := capture(ctx, root, admin)
	if err != nil {
		return err
	}
	fmt.Fprintln(out, "local snapshot:", m.ID)
	g := generation{Manifest: m, Dump: hook != ""}
	if prev.ID >= g.ID {
		return errors.New("snapshot timestamp did not advance")
	}
	if prev.ID != "" && prev.Depth < fullEvery-1 && prev.Components[0].SourceUUID == g.Components[0].SourceUUID {
		if err := checkLocal(ctx, root, prev.Manifest); err != nil {
			return err
		}
		g.Parent, g.ParentReceipt, g.Depth = prev.ID, prev.receipt(), prev.Depth+1
	}
	if err := upload(ctx, host, root, hook, &g, prev, out); err != nil {
		// The checkpoint still refers to the old snapshot. Only retire this
		// attempt before publication, never after an ambiguous state sync.
		return errors.Join(err, retire(context.WithoutCancel(ctx), root, m))
	}
	receipt := g.receipt()
	fmt.Fprintln(out, "stored", g.ID, receipt)
	if err := writeJSON(path, checkpoint{root, host, g}); err != nil {
		return err
	}
	if prev.ID != "" {
		return retire(ctx, root, prev.Manifest)
	}
	return nil
}
