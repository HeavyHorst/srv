package hostbackup

import (
	"bytes"
	"database/sql"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"srv/internal/storage"
)

func TestStoreProcess(t *testing.T) {
	if os.Getenv("SRV_BACKUP_TEST_RECEIVER") != "1" {
		t.Skip("only invoked by test SSH transport")
	}
	if err := Run(t.Context(), []string{"store", os.Getenv("VAULT")}, os.Stdin, os.Stdout); err != nil {
		t.Fatal(err)
	}
}

// The QEMU guest has no network. Replace only SSH and the snapshot response;
// exercise real send/receive between two independently formatted filesystems.
func TestHostBackupBtrfs(t *testing.T) {
	src, dst := os.Getenv("COLDSTORE_TEST_SOURCE"), os.Getenv("COLDSTORE_TEST_REMOTE")
	if src == "" || dst == "" {
		t.Skip("requires two disposable Btrfs filesystems")
	}
	t.Setenv("SRV_TRANSFER_STANDALONE", "1")
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	source, err := os.MkdirTemp(src, "backup-")
	must(err)
	remote, err := os.MkdirTemp(dst, "recovery-")
	must(err)
	data := filepath.Join(source, "data")
	must(storage.CreateSubvolume(ctx, data))
	snapshots := filepath.Join(data, ".snapshots")
	must(storage.CreateSubvolume(ctx, snapshots))
	defer func() {
		for _, root := range []string{filepath.Join(remote, "trial/data"), data} {
			for _, rel := range []string{"instances/db/disk", ".snapshots/"} {
				path := filepath.Join(root, rel)
				if rel == ".snapshots/" {
					entries, _ := os.ReadDir(path)
					for _, e := range entries {
						must(storage.RemoveTree(ctx, filepath.Join(path, e.Name())))
					}
				}
				must(storage.RemoveTree(ctx, path))
			}
		}
		must(storage.RemoveTree(ctx, remote))
		must(storage.RemoveTree(ctx, source))
	}()
	state := t.TempDir()
	archive := t.TempDir()
	bin := t.TempDir()
	exe, err := os.Executable()
	must(err)
	t.Setenv("SELF", exe)
	t.Setenv("VAULT", archive)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	must(os.WriteFile(filepath.Join(bin, "ssh"), []byte(`#!/bin/sh
set -eu
case "$*" in
 *"admin snapshot create") printf 'snapshot-created: %s\npath: %s\n' "${SNAP##*/}" "$SNAP" ;;
 *"vault store"*)
   if [ "${NO_ACK:-}" = 1 ]; then cat >/dev/null; exit 0; fi
   SRV_BACKUP_TEST_RECEIVER=1 "$SELF" -test.run '^TestStoreProcess$' | sed '/^PASS$/d' ;;
 *) exit 1 ;;
esac
`), 0700))
	const serviceUID, serviceGID = 12345, 12346
	must(os.Mkdir(filepath.Join(data, "state"), 0755))
	must(os.Chown(filepath.Join(data, "state"), serviceUID, serviceGID))
	db, err := sql.Open("sqlite", filepath.Join(data, "state/app.db"))
	must(err)
	_, err = db.Exec("CREATE TABLE marker(value TEXT)")
	must(err)
	must(db.Close())
	vm := filepath.Join(data, "instances/db")
	volume := filepath.Join(vm, "volumes/mysql/data.img")
	must(os.MkdirAll(filepath.Dir(volume), 0700))
	must(storage.CreateSubvolume(ctx, filepath.Join(vm, "disk")))
	disk := filepath.Join(vm, "disk/rootfs.img")
	must(os.WriteFile(disk, bytes.Repeat([]byte{7}, 1<<20), 0600))
	cli := func(args ...string) string {
		t.Helper()
		var out bytes.Buffer
		must(Run(ctx, args, nil, &out))
		return out.String()
	}
	var gens []generation
	config := filepath.Join(t.TempDir(), "store.json")
	objects := t.TempDir()
	must(writeJSON(config, map[string]string{"directory": objects}))
	var imported struct{ Metadata generation }
	for attempt := 0; len(gens) < 4; attempt++ {
		i := len(gens)
		must(os.WriteFile(volume, bytes.Repeat([]byte{byte(i + 1)}, 4096), 0600))
		must(os.Truncate(volume, 1<<20)) // sparse image materialized in the root
		f, err := os.OpenFile(disk, os.O_WRONLY, 0)
		must(err)
		_, err = f.WriteAt([]byte{byte(i + 1)}, 8192)
		must(err)
		must(f.Close())
		now := time.Date(2026, 1, 1+i, 0, 0, attempt, 0, time.UTC)
		m := Manifest{Version: 1, ID: now.Format(layout), CreatedAt: now, Jailer: "runtime/jailer"}
		var invalid, wantError string
		switch attempt {
		case 2:
			invalid, wantError = filepath.Join(vm, "disk/extra"), "only rootfs.img"
			must(os.WriteFile(invalid, []byte("extra"), 0600))
		case 3:
			invalid, wantError = filepath.Join(vm, "volumes/.create-interrupted"), "unexpected volume entry"
			must(os.Mkdir(invalid, 0700))
		}
		bundle := filepath.Join(snapshots, m.ID)
		must(os.Mkdir(bundle, 0700))
		for _, c := range []Component{{Source: ".", Path: "root"}, {Source: "instances/db/disk", Path: "disk-000000"}} {
			from, to := filepath.Join(data, c.Source), filepath.Join(bundle, c.Path)
			must(storage.SnapshotSubvolume(ctx, from, to, true))
			id, err := storage.InspectSubvolume(ctx, to)
			must(err)
			c.SourceUUID, c.SnapshotUUID = id.ParentUUID, id.UUID
			m.Components = append(m.Components, c)
		}
		must(writeJSON(filepath.Join(bundle, "manifest.json"), m))
		t.Setenv("SNAP", bundle)
		if invalid != "" {
			must(os.Remove(invalid)) // Only the immutable snapshot remains invalid.
			err := Run(ctx, []string{"run", state, data, "admin", "vault"}, nil, io.Discard)
			if err == nil || !strings.Contains(err.Error(), wantError) {
				t.Fatalf("expected %q for %s, got %v", wantError, invalid, err)
			}
			if _, err := os.Stat(filepath.Join(archive, m.ID)); !os.IsNotExist(err) {
				t.Fatal("stored invalid snapshot", err)
			}
			if got := cli("status", state); got != fmt.Sprintln("vault", gens[0].ID, gens[0].receipt()) {
				t.Fatal("advanced checkpoint for invalid snapshot", got)
			}
			must(checkLocal(ctx, snapshots, gens[0].Manifest))
			continue
		}
		if attempt == 1 {
			t.Setenv("NO_ACK", "1")
			if err := Run(ctx, []string{"run", state, data, "admin", "vault"}, nil, io.Discard); err == nil {
				t.Fatal("accepted missing acknowledgement")
			}
			if got := cli("status", state); got != fmt.Sprintln("vault", gens[0].ID, gens[0].receipt()) {
				t.Fatal("advanced checkpoint without acknowledgement", got)
			}
			must(checkLocal(ctx, snapshots, gens[0].Manifest))
			if _, err := os.Stat(bundle); !os.IsNotExist(err) {
				t.Fatal("failed attempt retained snapshot")
			}
			t.Setenv("NO_ACK", "")
			continue
		}
		if i == 0 {
			result := strings.Fields(cli("import-bundle", config, bundle, filepath.Join(bundle, "manifest.json")))
			if len(result) != 3 || result[0] != "stored" || result[1] != m.ID {
				t.Fatal("unexpected bundle import receipt", result)
			}
			must(readJSON(filepath.Join(objects, "manifests", m.ID+".json"), &imported))
			if imported.Metadata.receipt() != result[2] {
				t.Fatal("import receipt mismatch")
			}
		} else if i == 1 {
			directBase := imported.Metadata
			child := generation{Manifest: m, Parent: directBase.ID, ParentReceipt: directBase.receipt(), Depth: 1}
			must(direct(ctx, config, snapshots, "", &child, directBase, io.Discard))
			checkIncompleteInventory(t, config, objects, child.ID)
			cli("restore-test", config, child.ID, child.receipt(), remote)
		}
		result := cli("run", "--full-every", "2", state, data, "admin", "vault")
		var g generation
		must(readJSON(filepath.Join(archive, m.ID, "backup.json"), &g))
		gens = append(gens, g)
		if g.Depth != i%2 || !strings.Contains(result, "stored "+m.ID+" "+g.receipt()) {
			t.Fatal(result, g.Depth)
		}
		if i > 0 {
			if _, err := os.Stat(filepath.Join(snapshots, gens[i-1].ID)); !os.IsNotExist(err) {
				t.Fatal("previous local snapshot not retired")
			}
		}
		st, err := os.Stat(filepath.Join(archive, m.ID, "disk-000000.send"))
		must(err)
		t.Logf("%s depth=%d disk stream=%d bytes", m.ID, g.Depth, st.Size())
		if (i%2 == 1) != (st.Size() < 1<<19) {
			t.Fatal("unexpected full/incremental size")
		}
	}
	last := gens[3]
	args := []string{"maintain", "--apply", "--keep-daily=1", "--keep-weekly=0", "--keep-monthly=0", archive, remote}
	if got := cli(append([]string{"maintain"}, args[2:]...)...); got != "expired "+gens[1].ID+"\nexpired "+gens[0].ID+"\n" {
		t.Fatal("unexpected retention preview", got)
	}
	parent := filepath.Join(archive, gens[2].ID, "root.send")
	original, err := os.ReadFile(parent)
	must(err)
	must(os.WriteFile(parent, []byte("corrupt"), 0600))
	if err := Run(ctx, args, nil, io.Discard); err == nil {
		t.Fatal("corrupt base accepted")
	}
	if _, err := os.Stat(filepath.Join(archive, gens[0].ID)); err != nil {
		t.Fatal("pruned after failed drill")
	}
	must(os.WriteFile(parent, original, 0600))
	t.Log(cli(args...))
	files, err := os.ReadDir(remote)
	must(err)
	if len(files) != 0 {
		t.Fatal("drill leaked files", files)
	}
	listed := cli("list", archive)
	if strings.Count(listed, "\n") != 2 || !strings.Contains(listed, gens[2].ID) {
		t.Fatal(listed)
	}
	target := filepath.Join(remote, "trial")
	cli("restore", archive, last.ID, last.receipt(), target)
	restored := filepath.Join(target, "data", ".snapshots")
	st, err := os.Stat(restored)
	must(err)
	owner := st.Sys().(*syscall.Stat_t)
	if owner.Uid != serviceUID || owner.Gid != serviceGID || st.Mode().Perm() != 0700 {
		t.Fatalf("restored archive: %d:%d %v", owner.Uid, owner.Gid, st.Mode())
	}
	// Allow traversal through the private recovery wrappers, as after cutover.
	must(os.Chmod(remote, 0711))
	must(os.Chmod(target, 0711))
	cmd := exec.CommandContext(ctx, "mkdir", filepath.Join(restored, "next-bundle"))
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: serviceUID, Gid: serviceGID}}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("service cannot create a snapshot bundle: %v: %s", err, out)
	}
	for _, path := range []string{disk, volume} {
		got, err := os.ReadFile(filepath.Join(target, "data", strings.TrimPrefix(path, data)))
		must(err)
		want, err := os.ReadFile(path)
		must(err)
		if !bytes.Equal(got, want) {
			t.Fatalf("restored %s differs", path)
		}
	}
	if got := cli("status", state); got != fmt.Sprintln("vault", last.ID, last.receipt()) {
		t.Fatal(got)
	}
}
