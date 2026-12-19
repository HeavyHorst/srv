package hostbackup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"srv/internal/offsite"
	"srv/internal/transfer"
)

func TestFlatArchiveDiskOnly(t *testing.T) {
	var read, written atomic.Int64
	ctx := transfer.WithGrant(t.Context(), func(_ context.Context, r transfer.Request) error {
		if r.Job != "flat" || r.Priority != transfer.Backup {
			return fmt.Errorf("lost caller context: %+v", r)
		}
		switch r.Direction {
		case transfer.Read:
			read.Add(int64(r.Bytes))
		case transfer.Write:
			written.Add(int64(r.Bytes))
		default:
			return fmt.Errorf("network charge on local pipe: %+v", r)
		}
		return nil
	}, "flat")
	g := fixture(t)
	if err := direct(transfer.WithPriority(ctx, transfer.Backup), t.TempDir(), "/snapshots", "", &g, generation{}, io.Discard); err != nil {
		t.Fatal(err)
	}
	// Source read plus vault readback, with one write in between.
	if written.Load() == 0 || read.Load() != 2*written.Load() {
		t.Fatalf("flat archive: read %d, wrote %d", read.Load(), written.Load())
	}
}

func TestCancelHostDump(t *testing.T) {
	for _, mode := range []string{"relay", "direct"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			hook := filepath.Join(dir, "dump")
			if err := os.WriteFile(hook, []byte("#!/bin/sh\n(sleep 10) &\n: >\"$0.ready\"\nwait\n"), 0700); err != nil {
				t.Fatal(err)
			}
			config := filepath.Join(dir, "config")
			if err := writeJSON(config, map[string]string{"directory": t.TempDir()}); err != nil {
				t.Fatal(err)
			}
			g := fixture(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				if mode == "relay" {
					done <- send(ctx, io.Discard, dir, &g, generation{}, hook)
				} else {
					done <- direct(ctx, config, dir, hook, &g, generation{}, io.Discard)
				}
			}()
			for {
				if _, err := os.Stat(hook + ".ready"); err == nil {
					break
				}
				select {
				case err := <-done:
					t.Fatalf("dump did not start: %v", err)
				case <-time.After(10 * time.Millisecond):
				}
			}
			cancel()
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("expected cancelled backup: %v", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("dump child held stdout after cancellation")
			}
		})
	}
}

func TestPreJailerArchiveAndCheckpoint(t *testing.T) {
	t.Setenv("SRV_TRANSFER_STANDALONE", "1")
	const id = "20260101T000000.000000000Z"
	const stream = "original stream"
	// The original receipt hashes the compact generation in struct field order.
	metadata := fmt.Sprintf(`{"version":1,"id":"%s","created_at":"2026-01-01T00:00:00Z","components":[{"source":".","path":"root","source_uuid":"11111111-1111-1111-1111-111111111111","snapshot_uuid":"22222222-2222-2222-2222-222222222222"}],"depth":0,"sha256":["%x"]}`, id, sha256.Sum256([]byte(stream)))
	receipt := fmt.Sprintf("%x", sha256.Sum256([]byte(metadata)))
	dir, state := t.TempDir(), t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, id), 0700); err != nil {
		t.Fatal(err)
	}
	for path, value := range map[string]string{
		filepath.Join(dir, id, "root.send"):   stream,
		filepath.Join(dir, id, "backup.json"): metadata,
		filepath.Join(state, "last.json"):     `{"Root":"/data/.snapshots","Host":"vault","Last":` + metadata + `}`,
	} {
		if err := os.WriteFile(path, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := Run(t.Context(), []string{"verify", dir, id, receipt}, nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SRV_TRANSFER_STANDALONE", "")
	t.Setenv("SRV_VM_RUNNER_SOCKET", filepath.Join(state, "missing"))
	var out bytes.Buffer
	if err := Run(t.Context(), []string{"status", state}, nil, &out); err != nil || out.String() != fmt.Sprintln("vault", id, receipt) {
		t.Fatal(err, out.String())
	}
}

func TestDirectStreamChain(t *testing.T) {
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	objects, flat := t.TempDir(), t.TempDir()
	config := filepath.Join(t.TempDir(), "store.json")
	must(writeJSON(config, map[string]string{"directory": objects, "encryption_key": "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="}))
	parent := fixture(t)
	parent.Jailer = "runtime/jailer"
	child := fixture(t)
	child.CreatedAt = parent.CreatedAt.Add(time.Hour)
	child.ID = child.CreatedAt.Format(layout)
	child.Components[0].SourceUUID = parent.Components[0].SourceUUID
	var output bytes.Buffer
	save := func(g *generation, prev generation) {
		t.Helper()
		local := *g
		must(direct(ctx, flat, "/snapshots", "", &local, prev, io.Discard))
		must(direct(ctx, config, "/snapshots", "", g, prev, &output))
		if local.receipt() != g.receipt() {
			t.Fatal("direct and flat stream receipts differ")
		}
		must(Run(ctx, []string{"verify", config, g.ID, g.receipt()}, nil, io.Discard))
	}
	save(&parent, generation{})
	child.Depth, child.Parent, child.ParentReceipt = 1, parent.ID, parent.receipt()
	save(&child, parent)
	must(Run(ctx, []string{"list", config}, nil, &output))
	if !strings.Contains(output.String(), "depth=1 parent="+parent.ID) || !strings.Contains(output.String(), "uploaded stream bytes:") {
		t.Fatal(output.String())
	}
	if _, err := os.Stat(filepath.Join(objects, "indexes")); !os.IsNotExist(err) {
		t.Fatal("unexpected indexes", err)
	}
	checkIncompleteInventory(t, config, objects, child.ID)
	must(Run(ctx, []string{"prune-orphans", config}, nil, io.Discard))
	must(Run(ctx, []string{"verify", config, child.ID, child.receipt()}, nil, io.Discard))
	// The fake btrfs executable emits its command line as the send stream.
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte("send -q /snapshots/"+parent.ID+"/root")))
	part := filepath.Join(objects, "parts", hash[:4], hash+".zst")
	b, err := os.ReadFile(part)
	must(err)
	b[len(b)-1] ^= 1
	must(os.WriteFile(part, b, 0600))
	if err := Run(ctx, []string{"verify", config, child.ID, child.receipt()}, nil, io.Discard); err == nil {
		t.Fatal("accepted corrupt parent part")
	}
	if err := direct(ctx, config, "/snapshots", "", &child, parent, io.Discard); err == nil || !strings.Contains(err.Error(), "incomplete base") {
		t.Fatal("did not verify parent before upload", err)
	}
}

// Hide a retained manifest between the planning and collection listings.
// Its payload is still visible and must never be mistaken for orphaned data.
func checkIncompleteInventory(t *testing.T, config, objects, id string) {
	t.Helper()
	s, err := openArchive(config)
	if err != nil {
		t.Fatal(err)
	}
	err = s.WithHost(t.Context(), false, func(store *offsite.HostArchive) error {
		a := archive{store: store}
		all, err := a.inventory()
		if err != nil {
			return err
		}
		path := filepath.Join(objects, "manifests", id+".json")
		hidden := filepath.Join(objects, "hidden")
		if err := os.Rename(path, hidden); err != nil {
			return err
		}
		if err := a.prune(all, nil); err == nil || !strings.Contains(err.Error(), "inventory changed") {
			t.Errorf("prune with missing retained generation: %v", err)
		}
		return os.Rename(hidden, path)
	})
	if err != nil {
		t.Fatal(err)
	}
}
