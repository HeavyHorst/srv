package hostbackup

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"srv/internal/transfer"
)

func TestArchiveSSHPriority(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("SRV_BACKUP_RECOVERY", "vault")
	// Record the forced command and upload for replay by a separate vault job.
	if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte(`#!/bin/sh
set -eu
while [ "$1" != vault ]; do shift; done
shift
echo "$*" > "$WIRE.cmd"
if [ "$1" = store ]; then
  cat > "$WIRE"
  echo "$ID $(tail -c 64 "$WIRE")"
else
  printf payload
fi
`), 0700); err != nil {
		t.Fatal(err)
	}
	for _, automatic := range []bool{false, true} {
		g := fixture(t)
		wire := filepath.Join(t.TempDir(), "wire")
		t.Setenv("WIRE", wire)
		t.Setenv("ID", g.ID)
		replay := func(want string) {
			t.Helper()
			cmd, err := os.ReadFile(wire + ".cmd")
			if err != nil || string(cmd) != want+"\n" {
				t.Fatalf("SSH command %q, want %q: %v", cmd, want, err)
			}
			t.Setenv("SSH_ORIGINAL_COMMAND", strings.TrimSuffix(string(cmd), "\n"))
		}
		priority, command := transfer.Manual, "store"
		if automatic {
			priority, command = transfer.Backup, "store --automatic"
		}
		var requests []transfer.Request
		grant := func(_ context.Context, r transfer.Request) error {
			requests = append(requests, r)
			return nil
		}
		check := func(job string, direction transfer.Direction) {
			t.Helper()
			seen := false
			for _, r := range requests {
				if r.Job != job || r.Priority != priority {
					t.Fatalf("request %+v, want %s priority %d", r, job, priority)
				}
				seen = seen || r.Direction == direction
			}
			if !seen {
				t.Fatalf("missing direction %d: %v", direction, requests)
			}
			requests = nil
		}
		client := transfer.WithGrant(t.Context(), grant, "client")
		vault := transfer.WithGrant(t.Context(), grant, "vault")
		if err := upload(transfer.WithPriority(client, priority), "vault", "/snapshots", "", &g, generation{}, io.Discard); err != nil {
			t.Fatal(err)
		}
		check("client", transfer.Send)
		replay(command)
		data, err := os.ReadFile(wire)
		if err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		if err := Run(vault, []string{"store", dir}, bytes.NewReader(data), io.Discard); err != nil {
			t.Fatal(err)
		}
		check("vault", transfer.Receive)

		args := []string{"export-vm", g.ID, g.receipt(), "db"}
		command = strings.Join(args, " ")
		if automatic {
			priority, command = transfer.Restore, command+" --restore"
		}
		if err := Remote(transfer.WithPriority(client, priority), args, io.Discard, io.Discard); err != nil {
			t.Fatal(err)
		}
		check("client", transfer.Receive)
		replay(command)
		// Stop at the first verified stream, before privileged Btrfs recovery.
		stop := errors.New("stop at archive read")
		vault = transfer.WithGrant(t.Context(), func(ctx context.Context, r transfer.Request) error {
			grant(ctx, r)
			return stop
		}, "vault")
		if err := Run(vault, []string{"admin-recovery", dir, t.TempDir()}, nil, io.Discard); !errors.Is(err, stop) {
			t.Fatal(err)
		}
		check("vault", transfer.Read)
	}
}

func TestAdminBackupRoles(t *testing.T) {
	t.Setenv("SRV_TRANSFER_STANDALONE", "1")
	id, hash := "20261213T142055.291852377Z", strings.Repeat("a", 64)
	for _, suffix := range []string{"--restore", "--cutover"} {
		if _, err := role([]string{"export-vm", id, hash, "demo", suffix}); err == nil {
			t.Fatalf("public export accepted %s", suffix)
		}
	}
	source := []string{"admin-source", "--hook", "/dump", "/state", "/data", "admin", "vault"}
	recovery := []string{"admin-recovery", "/archive", "/scratch"}
	maintenance := []string{"admin-maintenance", "--keep-monthly", "2", "/archive", "/scratch"}
	for _, tc := range []struct{ config, request, want []string }{
		{source, []string{"status"}, []string{"status", "/state"}},
		{source, []string{"run"}, append([]string{"run"}, source[1:]...)},
		{recovery, []string{"list"}, []string{"list", "/archive"}},
		{recovery, []string{"verify", id, hash}, []string{"verify", "/archive", id, hash}},
		{recovery, []string{"restore-test", id, hash}, []string{"restore-test", "/archive", id, hash, "/scratch"}},
		{recovery, []string{"export-vm", id, hash, "demo"}, []string{"export-vm", "/archive", id, hash, "/scratch", "demo"}},
		{maintenance, []string{"maintain"}, append([]string{"maintain"}, maintenance[1:]...)},
		{maintenance, []string{"maintain", "--apply"}, append([]string{"maintain", "--apply"}, maintenance[1:]...)},
	} {
		for _, cfg := range [][]string{source, recovery, maintenance} {
			got, err := forcedCommand(cfg, tc.request)
			if cfg[0] != tc.config[0] {
				if err == nil {
					t.Errorf("%v accepted by %s", tc.request, cfg[0])
				}
			} else if err != nil || !slices.Equal(got, tc.want) {
				t.Errorf("%v: got %v, %v", tc.request, got, err)
			}
		}
	}
	for _, bad := range []string{"", "store /tmp", "run --hook /other", "maintain --keep-daily 1", "list /other", "export-vm " + id + " " + hash + " ../demo", "verify " + id + " bad", "restore " + id + " " + hash + " /tmp"} {
		t.Setenv("SSH_ORIGINAL_COMMAND", bad)
		for _, cfg := range [][]string{source, recovery, maintenance} {
			if err := Run(t.Context(), cfg, nil, io.Discard); err == nil {
				t.Errorf("accepted %q", bad)
			}
		}
	}
}
