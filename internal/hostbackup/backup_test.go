package hostbackup

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"srv/internal/transfer"
)

func TestRunSnapshotPriority(t *testing.T) {
	t.Setenv("SRV_TRANSFER_STANDALONE", "1")
	bin := t.TempDir()
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte("#!/bin/sh\necho \"$*\" >\"$COMMAND\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	ctx := transfer.WithGrant(t.Context(), nil, "host-backup")
	for _, flag := range []string{"", " --automatic"} {
		path := filepath.Join(t.TempDir(), "command")
		t.Setenv("COMMAND", path)
		args := append(strings.Fields("run"+flag), t.TempDir(), t.TempDir(), "admin", "vault")
		if err := Run(ctx, args, nil, io.Discard); err == nil || !strings.Contains(err.Error(), "unexpected snapshot response") {
			t.Fatalf("expected empty SSH response, got %v", err)
		}
		got, err := os.ReadFile(path)
		if err != nil || !strings.HasSuffix(string(got), " admin snapshot create"+flag+"\n") {
			t.Fatalf("run%s: SSH command %q, %v", flag, got, err)
		}
	}
}

func TestRetentionCalendarAndDependencies(t *testing.T) {
	var all []generation
	// Dec 31 and Jan 1 are in the same ISO week, but different months.
	for _, s := range []string{"2025-12-21 10", "2025-12-28 10", "2025-12-31 10", "2026-01-01 01", "2026-01-01 04", "2026-01-05 01"} {
		tm, err := time.Parse("2006-01-02 15", s)
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, generation{Manifest: Manifest{ID: tm.Format(layout), CreatedAt: tm}})
	}
	for _, tc := range []struct {
		policy retention
		drop   []int
	}{
		{retention{daily: 2}, []int{3, 2, 1, 0}},
		{retention{weekly: 3}, []int{3, 2, 0}},
		{retention{monthly: 2}, []int{4, 3, 1, 0}},
		{retention{2, 3, 2}, []int{3, 0}},
	} {
		got, err := tc.policy.expired(all)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != len(tc.drop) {
			t.Fatalf("%v: expired %v", tc.policy, got)
		}
		for i, n := range tc.drop {
			if got[i].ID != all[n].ID {
				t.Fatalf("%v: unexpected deletion %s", tc.policy, got[i].ID)
			}
		}
	}
	for _, p := range []retention{{}, {-1, 1, 1}} {
		if _, err := p.expired(all); err == nil {
			t.Fatal("accepted", p)
		}
	}
	all[5].Parent = all[4].ID
	all[4].Parent = all[2].ID
	got, err := (retention{daily: 1}).expired(all)
	if err != nil || len(got) != 3 || got[0].ID != all[3].ID || got[1].ID != all[1].ID || got[2].ID != all[0].ID {
		t.Fatal("lost transitive dependency or kept unrelated branch", got, err)
	}
}

func fixture(t *testing.T) generation {
	t.Helper()
	t.Setenv("SRV_TRANSFER_STANDALONE", "1")
	bin := t.TempDir()
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	if err := os.WriteFile(filepath.Join(bin, "btrfs"), []byte("#!/bin/sh\nprintf '%s' \"$*\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	tm := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	g := generation{Manifest: Manifest{Version: 1, CreatedAt: tm, ID: tm.Format(layout)}}
	for _, c := range []Component{{Source: ".", Path: "root"}, {Source: "instances/db/disk", Path: "disk-000000"}, {Source: "instances/web/disk", Path: "disk-000001"}} {
		c.SourceUUID, c.SnapshotUUID = uuid.NewString(), uuid.NewString()
		g.Components = append(g.Components, c)
	}
	return g
}

func TestTransferArchiveBlockQuotas(t *testing.T) {
	s, err := transfer.New(transfer.Limits{Rates: [4]int64{transfer.Receive: 1 << 30}}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var wire bytes.Buffer
	buf := make([]byte, 32<<10)
	for range 64 {
		if _, err := (blocks{&wire}).Write(buf); err != nil {
			t.Fatal(err)
		}
	}
	wire.Write(make([]byte, 4))
	var calls int
	b := s.Budget
	b.Acquire = func(ctx context.Context, r transfer.Request) (time.Time, error) { calls++; return s.Acquire(ctx, r) }
	if _, err := receiveFile(b.Context(t.Context(), "archive"), &wire, filepath.Join(t.TempDir(), "payload")); err != nil {
		t.Fatal(err)
	}
	if calls == 0 || calls > 10 || wire.Len() != 0 {
		t.Fatalf("64 blocks: %d grants, %d unread bytes", calls, wire.Len())
	}
}

func TestArchivePayloadBudgets(t *testing.T) {
	g := fixture(t)
	charged := map[transfer.Direction]int{}
	ctx := transfer.WithGrant(t.Context(), func(_ context.Context, r transfer.Request) error {
		charged[r.Direction] += r.Bytes
		return nil
	}, "archive")
	var wire bytes.Buffer
	if err := send(ctx, &wire, "/snapshots", &g, generation{}, ""); err != nil {
		t.Fatal(err)
	}
	n := charged[transfer.Send]
	if n == 0 || n != charged[transfer.Read] || len(charged) != 2 {
		t.Fatalf("sender charges: %v", charged)
	}
	clear(charged)
	if err := Run(ctx, []string{"store", t.TempDir()}, &wire, io.Discard); err != nil {
		t.Fatal(err)
	}
	// The vault reads back each stream before publishing the generation.
	if charged[transfer.Receive] != n || charged[transfer.Write] != n || charged[transfer.Read] != n || len(charged) != 3 {
		t.Fatalf("vault charges for %d payload bytes: %v", n, charged)
	}
}

func TestArchiveRoundTripAndParentBinding(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	parent := fixture(t)
	save := func(g *generation, prev generation) {
		t.Helper()
		var wire, reply bytes.Buffer
		if err := send(ctx, &wire, "/snapshots", g, prev, ""); err != nil {
			t.Fatal(err)
		}
		data := bytes.Clone(wire.Bytes())
		if err := Run(ctx, []string{"store", dir}, &wire, &reply); err != nil {
			t.Fatal(err)
		}
		if reply.String() != fmt.Sprintln(g.ID, g.receipt()) {
			t.Fatal(reply.String())
		}
		if err := Run(ctx, []string{"store", dir}, bytes.NewReader(data), io.Discard); err == nil {
			t.Fatal("replaced published generation")
		}
		if err := Run(ctx, []string{"verify", dir, g.ID, g.receipt()}, nil, io.Discard); err != nil {
			t.Fatal(err)
		}
	}
	save(&parent, generation{})
	child := fixture(t)
	child.CreatedAt = child.CreatedAt.Add(time.Hour)
	child.ID = child.CreatedAt.Format(layout)
	child.Depth, child.Parent, child.ParentReceipt = 1, parent.ID, parent.receipt()
	child.Components[0].SourceUUID = parent.Components[0].SourceUUID
	child.Components[1].SourceUUID = parent.Components[2].SourceUUID
	save(&child, parent)
	for _, c := range child.Components {
		b, err := os.ReadFile(filepath.Join(dir, child.ID, c.Path+".send"))
		if err != nil {
			t.Fatal(err)
		}
		expected := "send -q "
		if c.Path == "root" {
			expected += "-p /snapshots/" + parent.ID + "/root "
		}
		if c.Path == "disk-000000" {
			expected += "-p /snapshots/" + parent.ID + "/disk-000001 "
		}
		if string(b) != expected+"/snapshots/"+child.ID+"/"+c.Path {
			t.Fatal(string(b))
		}
	}
	var out bytes.Buffer
	if err := Run(ctx, []string{"maintain", dir, "/unused"}, nil, &out); err != nil || out.Len() != 0 {
		t.Fatal(err, out.String())
	}
	if err := os.WriteFile(filepath.Join(dir, parent.ID, "root.send"), []byte("corrupted"), 0600); err != nil {
		t.Fatal(err)
	}
	next := fixture(t)
	next.CreatedAt = child.CreatedAt.Add(time.Hour)
	next.ID = next.CreatedAt.Format(layout)
	next.Depth, next.Parent, next.ParentReceipt = 2, child.ID, child.receipt()
	next.Components[0].SourceUUID = parent.Components[0].SourceUUID
	var wire bytes.Buffer
	if err := send(ctx, &wire, "/snapshots", &next, child, ""); err != nil {
		t.Fatal(err)
	}
	if err := Run(ctx, []string{"store", dir}, &wire, &out); err == nil || !strings.Contains(err.Error(), "checksum mismatch") || out.Len() != 0 {
		t.Fatalf("corrupt ancestor: %v, reply %q", err, out.String())
	}
	if err := os.Remove(filepath.Join(dir, parent.ID, "root.send")); err != nil {
		t.Fatal(err)
	}
	if err := Run(ctx, []string{"verify", dir, child.ID, child.receipt()}, nil, io.Discard); err == nil {
		t.Fatal("accepted missing parent stream")
	}
	if err := os.Remove(filepath.Join(dir, parent.ID, "backup.json")); err != nil {
		t.Fatal(err)
	}
	if err := Run(ctx, []string{"maintain", "--apply", dir, "/unused"}, nil, io.Discard); err == nil {
		t.Fatal("accepted missing parent metadata")
	}
}

func TestInterruptedUploadAndHook(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	g := fixture(t)
	g.Dump = true
	hook := filepath.Join(t.TempDir(), "dump")
	for _, body := range []string{"echo partial; exit 1", "exit 0", "printf dump"} {
		if err := os.WriteFile(hook, []byte("#!/bin/sh\n"+body+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
		var wire bytes.Buffer
		g.Hashes = nil
		err := send(ctx, &wire, "/snapshots", &g, generation{}, hook)
		if (err != nil) != strings.Contains(body, "exit 1") {
			t.Fatal(body, err)
		}
		data := wire.Bytes()
		if body == "printf dump" {
			data = data[:len(data)-1]
		}
		if err := Run(ctx, []string{"store", dir}, bytes.NewReader(data), io.Discard); err == nil {
			t.Fatal("published failed or truncated upload")
		}
		if entries, err := os.ReadDir(dir); err != nil || len(entries) > 0 {
			t.Fatal(entries, err)
		}
		if body == "printf dump" {
			if err := Run(ctx, []string{"store", dir}, &wire, io.Discard); err != nil {
				t.Fatal(err)
			}
			b, err := os.ReadFile(filepath.Join(dir, g.ID, "database.dump"))
			if err != nil || string(b) != "dump" {
				t.Fatal(string(b), err)
			}
		}
	}
}

func TestRejectInvalidSnapshot(t *testing.T) {
	g := fixture(t)
	for _, change := range []func(*Component){
		func(c *Component) { c.Source = "instances/../disk" }, func(c *Component) { c.Path = "../root" },
		func(c *Component) { c.Source = g.Components[2].Source }, func(c *Component) { c.SnapshotUUID = g.Components[0].SourceUUID },
	} {
		m := g.Manifest
		m.Components = slices.Clone(m.Components)
		change(&m.Components[1])
		if m.validate() == nil {
			t.Fatal(m)
		}
	}
}
