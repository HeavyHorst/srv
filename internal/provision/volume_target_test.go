package provision

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"srv/internal/vmrunner"
)

type targetRunner struct {
	cleanupRunner
	requests, writes   []vmrunner.BlockRequest
	size               int64
	claimErr, writeErr error
}

func (r *targetRunner) BlockVolume(_ context.Context, q vmrunner.BlockRequest) (vmrunner.BlockVolume, error) {
	r.requests = append(r.requests, q)
	return vmrunner.BlockVolume{Token: "token", Storage: q.Storage, Device: q.Device, SizeBytes: r.size, FS: q.FS}, r.claimErr
}

func (r *targetRunner) WriteVolumeTarget(_ context.Context, q vmrunner.BlockRequest, image io.Reader) error {
	r.writes = append(r.writes, q)
	b, err := io.ReadAll(image)
	if err != nil || string(b) != strings.Repeat("A", 512) || q.Block.Token != "token" || q.OperationID == "" || q.OperationID != r.requests[len(r.requests)-1].OperationID {
		return errors.New("unexpected source or claim")
	}
	return r.writeErr
}

func TestVolumeTargetImageFilesystem(t *testing.T) {
	ext := strings.Repeat("\x00", 1080) + "\x53\xef" + strings.Repeat("\x00", 38)
	for _, tc := range []struct{ data, want string }{
		{"XFSB", "xfs"},
		{ext + "\xc2", "ext4"},
		{ext + "\x02", "unknown"},
		{strings.Repeat("\x00", 1080) + "\xef\x53", "unknown"},
		{strings.Repeat("A", 512), "unknown"},
	} {
		got, err := imageFilesystem(strings.NewReader(tc.data), int64(len(tc.data)))
		if err != nil || got != tc.want {
			t.Fatalf("got %q, %v; want %q", got, err, tc.want)
		}
	}
}

func TestVolumeTargetRetry(t *testing.T) {
	p, dir := volumeFixture(t)
	r := &targetRunner{cleanupRunner: p.vmRunner.(cleanupRunner), size: 512, claimErr: io.ErrUnexpectedEOF}
	p.vmRunner = r
	for _, id := range []string{"a", "b", "c"} {
		writeVolumeFixture(t, dir, "volumes/"+id+"/data.img", "A")
		if err := writeVolumePolicy(filepath.Join(dir, "volumes", id), "snapshot"); err != nil {
			t.Fatal(err)
		}
	}
	writeVolumeFixture(t, dir, "volumes/a/backup.img", "B")
	writeVolumeFixture(t, dir, "volumes/a/attached", "")
	targets := map[string]string{"a": "raw:disk", "b": "fast", "c": "btrfs"}
	apply := func() error { return p.ApplyVolumeTargets(t.Context(), "demo", targets) }
	if err := apply(); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatal(err)
	}
	// Losing the claim response must not authorize a fresh RAW claim on boot.
	r.claimErr = nil
	root := filepath.Join(dir, "volumes")
	op, err := readBlockOperation(root, "demo")
	if err != nil || op == nil || op.Request.Block.Token != "" || op.Request.Device != "disk" {
		t.Fatalf("expected unresolved RAW claim: %+v, %v", op, err)
	}
	if done, err := p.recoverBlock(t.Context(), root, *op, vmrunner.BlockRequest{}); !done || err == nil {
		t.Fatal("startup accepted unresolved RAW claim")
	}
	after, err := readBlockOperation(root, "demo")
	if err != nil || after == nil || after.Request != op.Request || len(r.requests) != 1 || len(r.writes) != 0 {
		t.Fatal("startup changed unresolved claim or contacted runner", err)
	}
	checkVolumeFixture(t, dir, "volumes/a/data.img", "A")
	r.writeErr = io.ErrShortWrite
	if err := apply(); !errors.Is(err, io.ErrShortWrite) {
		t.Fatal(err)
	}
	if _, err := p.ListVolumes("demo"); err == nil {
		t.Fatal("interrupted conversion did not fence inventory")
	}
	checkVolumeFixture(t, dir, "volumes/a/data.img", "A")
	r.writeErr = nil
	for _, wrong := range []string{"disk", "raw:other"} {
		if err := p.ApplyVolumeTargets(t.Context(), "demo", map[string]string{"a": wrong}); err == nil || len(r.writes) != 1 {
			t.Fatalf("retried raw write with %s: %v", wrong, err)
		}
	}
	for range 2 {
		if err := apply(); err != nil {
			t.Fatal(err)
		}
	}
	if len(r.requests) != 3 || r.requests[0] != r.requests[1] || r.requests[0].Action != "claim" || r.requests[0].SizeBytes != 0 || r.requests[2].Action != "create" || len(r.writes) != 3 || r.writes[0] != r.writes[1] {
		t.Fatalf("requests=%+v writes=%+v", r.requests, r.writes)
	}
	if r.requests[0].Image || !r.requests[2].Image || r.requests[2].FS != "unknown" {
		t.Fatalf("incorrect image allocation: %+v", r.requests)
	}
	vols, err := p.ListVolumes("demo")
	if err != nil || len(vols) != 3 || vols[0].Block.Device != "disk" || !vols[0].Attached || !vols[0].Backup || vols[0].BackupPolicy != "" || vols[1].Block.Storage != "fast" || vols[1].Attached || vols[1].BackupPolicy != "snapshot" || vols[2].Block.Token != "" {
		t.Fatalf("volumes=%+v err=%v", vols, err)
	}
	checkVolumeFixture(t, dir, "volumes/a/backup.img", "B")
}

func TestVolumeTargetAbort(t *testing.T) {
	for _, target := range []string{"raw:disk", "fast"} {
		t.Run(target, func(t *testing.T) {
			p, dir := volumeFixture(t)
			r := &targetRunner{cleanupRunner: p.vmRunner.(cleanupRunner), size: 512, writeErr: io.ErrShortWrite}
			p.vmRunner = r
			writeVolumeFixture(t, dir, "volumes/a/data.img", "A")
			writeVolumeFixture(t, dir, "volumes/a/backup.img", "B")
			writeVolumeFixture(t, dir, "volumes/a/attached", "")
			if err := writeVolumePolicy(filepath.Join(dir, "volumes/a"), "snapshot"); err != nil {
				t.Fatal(err)
			}
			apply := func(dest string) error {
				return p.ApplyVolumeTargets(t.Context(), "demo", map[string]string{"a": dest})
			}
			if err := apply(target); !errors.Is(err, io.ErrShortWrite) {
				t.Fatal(err)
			}
			for _, wrong := range []map[string]string{{"b": "btrfs"}, {"a": "btrfs", "b": "fast"}} {
				if err := p.ApplyVolumeTargets(t.Context(), "demo", wrong); err == nil {
					t.Fatal("accepted unrelated or multi-target abort")
				}
			}
			if err := os.Truncate(filepath.Join(dir, "volumes/a/data.img"), 1); err != nil {
				t.Fatal(err)
			}
			if err := apply("btrfs"); err == nil || len(r.requests) != 1 {
				t.Fatal("released claim with truncated source")
			}
			writeVolumeFixture(t, dir, "volumes/a/data.img", "A")
			r.claimErr = io.ErrUnexpectedEOF
			if err := apply("btrfs"); !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatal(err)
			}
			op, err := readBlockOperation(filepath.Join(dir, "volumes"), "demo")
			if err != nil || op == nil || op.Request.Action != "target-cancel" {
				t.Fatalf("missing cancellation intent: %+v, %v", op, err)
			}
			r.claimErr, r.writeErr = nil, nil
			if err := apply(target); err == nil {
				t.Fatal("resumed write after cancellation")
			}
			for range 2 {
				if err := apply("btrfs"); err != nil {
					t.Fatal(err)
				}
			}
			want := r.requests[0]
			want.Action = "cancel"
			if len(r.requests) != 3 || r.requests[1] != want || r.requests[2] != want || len(r.writes) != 1 {
				t.Fatalf("requests=%+v writes=%+v", r.requests, r.writes)
			}
			vols, err := p.ListVolumes("demo")
			if err != nil || len(vols) != 1 || vols[0].Block.Token != "" || !vols[0].Attached || vols[0].BackupPolicy != "snapshot" {
				t.Fatalf("volumes=%+v err=%v", vols, err)
			}
			checkVolumeFixture(t, dir, "volumes/a/data.img", "A")
			checkVolumeFixture(t, dir, "volumes/a/backup.img", "B")
		})
	}
}

func TestVolumeTargetAbortLostClaim(t *testing.T) {
	p, dir := volumeFixture(t)
	r := &targetRunner{cleanupRunner: p.vmRunner.(cleanupRunner), claimErr: io.ErrUnexpectedEOF}
	p.vmRunner = r
	writeVolumeFixture(t, dir, "volumes/a/data.img", "XFSB")
	if err := p.ApplyVolumeTargets(t.Context(), "demo", map[string]string{"a": "fast"}); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatal(err)
	}
	r.claimErr = nil
	// Recovery can cancel a lost allocation even without write capability.
	type allocator interface {
		BlockVolume(context.Context, vmrunner.BlockRequest) (vmrunner.BlockVolume, error)
	}
	p.vmRunner = struct {
		cleanupRunner
		allocator
	}{r.cleanupRunner, r}
	if err := p.ApplyVolumeTargets(t.Context(), "demo", map[string]string{"a": "fast"}); err == nil || len(r.requests) != 1 {
		t.Fatalf("retried allocation without a writer: %v, %+v", err, r.requests)
	}
	if err := p.ApplyVolumeTargets(t.Context(), "demo", map[string]string{"a": "btrfs"}); err != nil {
		t.Fatal(err)
	}
	want := r.requests[0]
	want.Action = "cancel"
	if len(r.requests) != 2 || r.requests[1] != want || !want.Image || want.FS != "xfs" || len(r.writes) != 0 {
		t.Fatalf("requests=%+v writes=%+v", r.requests, r.writes)
	}
	checkVolumeFixture(t, dir, "volumes/a/data.img", "XFSB")
}

type replayRunner struct {
	*targetRunner
	content string
}

func (r replayRunner) CopyBlock(_ context.Context, q vmrunner.BlockRequest, dst io.Writer) error {
	if q.Block != r.writes[0].Block || q.Action != "copy" {
		return errors.New("wrong claim")
	}
	_, err := io.WriteString(dst, strings.Repeat(r.content, 512))
	return err
}

func TestVolumeTargetVerifiedOffline(t *testing.T) {
	p, dir := volumeFixture(t)
	r := &targetRunner{cleanupRunner: p.vmRunner.(cleanupRunner), size: 512, writeErr: io.ErrShortWrite}
	p.vmRunner = r
	writeVolumeFixture(t, dir, "volumes/a/data.img", "A")
	targets := map[string]string{"a": "raw:disk"}
	if err := p.ApplyVolumeTargets(t.Context(), "demo", targets); !errors.Is(err, io.ErrShortWrite) {
		t.Fatal(err)
	}
	op := blockOperation{Request: r.writes[0]}
	op.Request.Action = "target-verified"
	if err := op.save(filepath.Join(dir, "volumes")); err != nil {
		t.Fatal(err)
	}
	for _, runner := range []vmRunner{r.cleanupRunner, replayRunner{r, "B"}} {
		p.vmRunner = runner
		if err := p.ApplyVolumeTargets(t.Context(), "demo", targets); err == nil {
			t.Fatal("published missing or changed target")
		}
		checkVolumeFixture(t, dir, "volumes/a/data.img", "A")
	}
	p.vmRunner = replayRunner{r, "A"}
	if err := p.ApplyVolumeTargets(t.Context(), "demo", targets); err != nil {
		t.Fatal(err)
	}
	vols, err := p.ListVolumes("demo")
	if err != nil || len(vols) != 1 || vols[0].Block != op.Request.Block {
		t.Fatalf("volumes=%+v err=%v", vols, err)
	}
}

func TestVolumeTargetCancelDuringPublication(t *testing.T) {
	p, dir := volumeFixture(t)
	r := &targetRunner{cleanupRunner: p.vmRunner.(cleanupRunner), size: 512, writeErr: io.ErrShortWrite}
	p.vmRunner = r
	writeVolumeFixture(t, dir, "volumes/a/data.img", "A")
	if err := p.ApplyVolumeTargets(t.Context(), "demo", map[string]string{"a": "raw:disk"}); !errors.Is(err, io.ErrShortWrite) {
		t.Fatal(err)
	}
	op := blockOperation{Request: r.writes[0], BackupPolicy: "snapshot"}
	op.Request.Action = "target-verified"
	root := filepath.Join(dir, "volumes")
	if err := op.save(root); err != nil {
		t.Fatal(err)
	}
	cancel := func() error { return p.ApplyVolumeTargets(t.Context(), "demo", map[string]string{"a": "btrfs"}) }
	b := op.Request.Block
	b.Token = "different"
	if err := writeBinding(filepath.Join(root, "a"), b); err != nil {
		t.Fatal(err)
	}
	if err := cancel(); err == nil || len(r.requests) != 1 {
		t.Fatal("cancelled mismatched claim")
	}
	if err := writeBinding(filepath.Join(root, "a"), op.Request.Block); err != nil {
		t.Fatal(err)
	}
	if err := cancel(); err != nil {
		t.Fatal(err)
	}
	vols, err := p.ListVolumes("demo")
	if err != nil || len(vols) != 1 || vols[0].BackupPolicy != "snapshot" || vols[0].Block.Token != "" || len(r.requests) != 2 || r.requests[1].Action != "cancel" {
		t.Fatalf("volumes=%+v requests=%+v err=%v", vols, r.requests, err)
	}
	checkVolumeFixture(t, dir, "volumes/a/data.img", "A")
}

func TestVolumeTargetRefusals(t *testing.T) {
	p, dir := volumeFixture(t)
	r := &targetRunner{cleanupRunner: p.vmRunner.(cleanupRunner), size: 1024}
	p.vmRunner = r
	writeVolumeFixture(t, dir, "volumes/a/data.img", "A")
	for _, targets := range []map[string]string{{"a": "raw:/dev/foo"}, {"a": "raw:"}, {"a": "raw:disk", "b": "fast"}} {
		if err := p.ApplyVolumeTargets(t.Context(), "demo", targets); err == nil || len(r.requests) != 0 {
			t.Fatalf("invalid targets %v: %v", targets, err)
		}
	}
	if err := p.ApplyVolumeTargets(t.Context(), "demo", map[string]string{"a": "raw:disk"}); !errors.Is(err, vmrunner.ErrBlockRejected) || len(r.writes) != 0 || len(r.requests) != 2 || r.requests[1].Action != "cancel" {
		t.Fatalf("wrong size: %v, %+v", err, r.requests)
	}
	if _, err := p.ListVolumes("demo"); err != nil {
		t.Fatal(err)
	}
	checkVolumeFixture(t, dir, "volumes/a/data.img", "A")
}
