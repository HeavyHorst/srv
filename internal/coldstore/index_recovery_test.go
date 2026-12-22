package coldstore

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"srv/internal/transfer"
)

func TestRecoverEpochs(t *testing.T) {
	index := filepath.Join(t.TempDir(), "index")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.Mkdir(index, 0700))
	var p indexProof
	must(p.startEpoch(index))
	other := t.TempDir()
	must(os.Link(p.epoch(index), p.epoch(other)))
	// Interrupted before proof rename: partial new epoch and temp proof.
	for _, name := range []string{"hashes", "proof", "epoch-123", ".proof-231"} {
		must(os.WriteFile(filepath.Join(index, name), nil, 0600))
	}
	for _, name := range []string{"unknown", "epoch-01", ".proof-not-temp"} {
		path := filepath.Join(index, name)
		must(os.WriteFile(path, nil, 0600))
		if p.recoverEpochs(index) == nil {
			t.Fatalf("accepted %s", name)
		}
		must(os.Remove(path))
	}
	unsafe := filepath.Join(index, "epoch-99")
	must(os.Symlink(p.epoch(index), unsafe))
	if p.recoverEpochs(index) == nil {
		t.Fatal("accepted symlink")
	}
	must(os.Remove(unsafe))
	must(os.Mkdir(unsafe, 0700))
	if p.recoverEpochs(index) == nil {
		t.Fatal("accepted nested directory")
	}
	must(os.Remove(unsafe))
	if entries, err := os.ReadDir(index); err != nil || len(entries) != 5 {
		t.Fatal("modified layout before validation", err)
	}
	must(p.recoverEpochs(index))
	must(p.checkEpoch(index))
	// Interrupted after proof rename: remove only this generation's old link.
	var next indexProof
	must(next.startEpoch(index))
	for range 2 {
		must(next.recoverEpochs(index))
	}
	must(next.checkEpoch(index))
	must(p.checkEpoch(other))
	if entries, err := os.ReadDir(index); err != nil || len(entries) != 3 {
		t.Fatal("unexpected recovered files", entries, err)
	}
}

func TestInterruptedParentVerification(t *testing.T) {
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	index := filepath.Join(t.TempDir(), "index")
	must(os.Mkdir(index, 0700))
	var parent indexProof
	must(parent.startEpoch(index))
	children := make(map[string]indexProof)
	for range 2 {
		dir := t.TempDir()
		child := indexProof{Verified: parent.Verified, EpochInode: parent.EpochInode, Depth: 1}
		must(os.Link(parent.epoch(index), child.epoch(dir)))
		children[dir] = child
		suspended, err := parent.beginVerification(index)
		must(err)
		must(parent.finishVerification(t.Context(), index, suspended))
		for path, p := range children {
			must(p.checkEpoch(path))
		}
	}
	// Lose the in-memory cutoffs, as if killed during the next scan.
	_, err := parent.beginVerification(index)
	must(err)
	if parent.checkEpoch(index) == nil {
		t.Fatal("interrupted parent remained trusted")
	}
	suspended, err := parent.beginVerification(index)
	must(err)
	must(parent.finishVerification(t.Context(), index, suspended))
	must(parent.checkEpoch(index))
	for path, p := range children {
		if p.checkEpoch(path) == nil {
			t.Fatal("repair revived a revoked child")
		}
	}
}

// Exercise real proof reloads and admission on the final source pair.
func testParentRefresh(t *testing.T, parent, child string) {
	t.Helper()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx := t.Context()
	a, err := readProof(parent)
	must(err)
	b, err := readProof(child)
	must(err)
	must(RefreshIndex(ctx, parent, a.Object, a.Spec))
	must(CheckIndex(ctx, parent, a.Object, a.Spec, time.Hour))
	stamp, err := IndexTime(child)
	must(err)
	if !stamp.Equal(b.Verified) {
		t.Fatal("parent refresh changed child verification time")
	}
	failed := transfer.WithGrant(ctx, func(context.Context, transfer.Request) error {
		for _, dir := range []string{parent, child} {
			if _, err := IndexTime(dir); err == nil {
				t.Fatal("scan started before revocation", dir)
			}
		}
		return unix.ENOSPC
	}, "refresh")
	if err := RefreshIndex(failed, parent, a.Object, a.Spec); !errors.Is(err, unix.ENOSPC) {
		t.Fatalf("expected interrupted refresh: %v", err)
	}
	if CheckIndex(ctx, parent, a.Object, a.Spec, time.Hour) == nil || CheckIndex(ctx, child, b.Object, b.Spec, time.Hour) == nil {
		t.Fatal("interrupted scan left usable proof")
	}
	must(RefreshIndex(ctx, parent, a.Object, a.Spec))
	if _, err := IndexTime(child); err == nil {
		t.Fatal("parent repair revived child")
	}
	wrong := b.Object
	wrong.BlockHash = strings.Repeat("0", 64)
	if RefreshIndex(ctx, child, wrong, b.Spec) == nil {
		t.Fatal("repair replaced expected digest")
	}
	must(RefreshIndex(ctx, child, b.Object, b.Spec))
	must(CheckIndex(ctx, child, b.Object, b.Spec, time.Hour))
}

// Called with a real received generation by TestBtrfsIndexedMigration.
func testFutureProof(t *testing.T, dir string, o Object, spec IndexSpec) {
	t.Helper()
	index := filepath.Join(dir, "index")
	p, err := readProof(dir)
	if err != nil {
		t.Fatal(err)
	}
	old := p.epoch(index)
	p.Verified = time.Now().UTC().Add(time.Hour)
	if err := os.Link(old, p.epoch(index)); err != nil {
		t.Fatal(err)
	}
	if err := writeProof(index, p); err != nil {
		t.Fatal(err)
	}
	if _, err := IndexTime(dir); err == nil {
		t.Fatal("future status timestamp accepted")
	}
	if err := CheckIndex(t.Context(), dir, o, spec, 2*time.Hour); err == nil {
		t.Fatal("future proof admitted")
	}
	wrong := o
	wrong.BlockHash = strings.Repeat("0", 64)
	if err := RefreshIndex(t.Context(), dir, wrong, spec); err == nil {
		t.Fatal("refresh accepted foreign digest")
	}
	if err := RefreshIndex(t.Context(), dir, o, spec); err != nil {
		t.Fatal(err)
	}
	if err := CheckIndex(t.Context(), dir, o, spec, time.Hour); err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(index); err != nil || len(entries) != 3 {
		t.Fatal("orphan epoch after refresh", entries, err)
	}
}

func testDiscardIndexedParent(t *testing.T, root, id string) {
	t.Helper()
	dir := filepath.Join(root, "objects", id)
	discard := func() error { return DiscardObjects(t.Context(), root, []string{id}) }
	pin, err := LockGeneration(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	err = discard()
	pin.Close()
	if !errors.Is(err, unix.EWOULDBLOCK) {
		t.Fatalf("discard of pinned generation: %v", err)
	}
	foreign := filepath.Join(dir, "index", "epoch-123")
	if err := os.Symlink("proof", foreign); err != nil {
		t.Fatal(err)
	}
	if discard() == nil {
		t.Fatal("discard accepted symlink")
	}
	if _, err := os.Lstat(filepath.Join(root, "deleted", id)); !os.IsNotExist(err) {
		t.Fatalf("premature fence: %v", err)
	}
	if err := os.Remove(foreign); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"manifest.json", "index/proof"} {
		if err := os.Truncate(filepath.Join(dir, path), 1); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if err := discard(); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Fatalf("discard left generation: %v", err)
	}
	if _, err := LocalStat(t.Context(), root, id); !errors.Is(err, errObjectDeleted) {
		t.Fatalf("missing deletion fence: %v", err)
	}
}
