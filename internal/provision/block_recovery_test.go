package provision

import (
	"errors"
	"io"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"srv/internal/vmrunner"
)

func TestBlockTransitions(t *testing.T) {
	for _, tc := range []struct {
		action                  string
		kind                    blockKind
		phase                   blockPhase
		verify, cancel, inspect string
	}{
		{"target", blockTarget, blockPending, "target-verified", "target-cancel", ""},
		{"target-verified", blockTarget, blockVerified, "", "target-cancel", ""},
		{"target-cancel", blockTarget, blockCancelling, "", "target-cancel", ""},
		{"create", blockCreate, blockPending, "", "cancel", ""},
		{"claim", blockClaim, blockPending, "", "cancel", ""},
		{"cancel", blockCreate, blockCancelling, "", "cancel", ""},
		{"cancel", blockClaim, blockCancelling, "", "cancel", ""},
		{"grow", blockGrow, blockPending, "", "", "inspect-grow"},
		{"delete", blockDelete, blockPending, "", "", ""},
		{"restore", blockRestore, blockPending, "", "", ""},
		{"restore-vm", blockRestoreVM, blockPending, "", "", ""},
		{"inspect-grow", blockGrow, blockInspecting, "", "", ""},
		{"unknown", "", blockPending, "", "", ""},
	} {
		op := blockOperation{Request: vmrunner.BlockRequest{Action: tc.action}}
		if tc.kind == blockClaim {
			op.Request.Device = "disk"
		}
		if k, phase := op.state(); k != tc.kind || phase != tc.phase {
			t.Fatalf("%s: got %s/%d", tc.action, k, phase)
		}
		if (op.markerKind() == "") != (tc.kind == "" || tc.phase == blockInspecting) {
			t.Fatalf("unexpected marker kind for %s", tc.action)
		}
		for phase, want := range map[blockPhase]string{blockPending: "", blockVerified: tc.verify, blockCancelling: tc.cancel, blockInspecting: tc.inspect} {
			next, err := op.next(phase)
			if (err != nil) != (want == "") || next.Request.Action != want {
				t.Fatalf("%s -> %d: got %q, %v; want %q", tc.action, phase, next.Request.Action, err, want)
			}
		}
	}
}

func TestBlockRecoveryRetry(t *testing.T) {
	for _, tc := range []struct{ action, startup, retry string }{
		{"grow", "inspect-grow", "grow"},
		{"claim", "cancel", "cancel"},
	} {
		r := &targetRunner{claimErr: io.ErrUnexpectedEOF}
		p := &Provisioner{vmRunner: r}
		root := t.TempDir()
		q := vmrunner.BlockRequest{Name: "demo", ID: "a", Action: tc.action, OperationID: uuid.NewString()}
		if tc.action == "claim" {
			q.Device = "disk"
		}
		op := blockOperation{Request: q}
		if err := op.save(root); err != nil {
			t.Fatal(err)
		}
		if _, err := p.recoverBlock(t.Context(), root, op, vmrunner.BlockRequest{}); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatal(err)
		}
		pending, err := readBlockOperation(root, q.Name)
		if err != nil || pending == nil || pending.Request.Action != tc.retry {
			t.Fatalf("lost intent: %+v, %v", pending, err)
		}
		if tc.action == "claim" {
			if _, err := p.recoverBlock(t.Context(), root, *pending, q); err == nil {
				t.Fatal("resumed cancelled claim")
			}
			q.Action = "delete"
		}
		if _, err := p.recoverBlock(t.Context(), root, *pending, q); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatal(err)
		}
		if len(r.requests) != 2 || r.requests[0].Action != tc.startup || r.requests[1].Action != tc.retry || r.requests[1].OperationID != q.OperationID {
			t.Fatal(r.requests)
		}
	}
}

func FuzzBlockTargetSequence(f *testing.F) {
	f.Add([]byte{0, 1, 0, 2, 1, 2, 0})
	f.Fuzz(func(t *testing.T, steps []byte) {
		p, dir := volumeFixture(t)
		r := &targetRunner{cleanupRunner: p.vmRunner.(cleanupRunner), size: 512, writeErr: io.ErrShortWrite}
		p.vmRunner = r
		writeVolumeFixture(t, dir, "volumes/a/data.img", "A")
		if err := p.ApplyVolumeTargets(t.Context(), "demo", map[string]string{"a": "raw:disk"}); !errors.Is(err, io.ErrShortWrite) {
			t.Fatal(err)
		}
		root := filepath.Join(dir, "volumes")
		r.writeErr = nil
		p.vmRunner = replayRunner{r, "A"}
		for _, step := range steps[:min(len(steps), 16)] {
			op, err := readBlockOperation(root, "demo")
			if err != nil || op == nil {
				t.Fatal("lost RAW intent", err)
			}
			phase := blockPhase(step % 4)
			want := op.Request
			if phase != blockPending {
				allowed := phase == blockCancelling || phase == blockVerified && op.Request.Action == "target"
				if err := op.transition(root, phase); (err == nil) != allowed {
					t.Fatalf("%s -> %d: %v", op.Request.Action, phase, err)
				}
				if phase == blockCancelling {
					want.Action = "target-cancel"
				} else if allowed {
					want.Action = "target-verified"
				}
			}
			pending, err := readBlockOperation(root, "demo")
			if err != nil || pending == nil || pending.Request != want {
				t.Fatalf("expected durable %s: %+v, %v", want.Action, pending, err)
			}
			if done, err := p.recoverBlock(t.Context(), root, *pending, vmrunner.BlockRequest{}); !done || err == nil {
				t.Fatal("startup accepted RAW replay")
			}
			after, err := readBlockOperation(root, "demo")
			if err != nil || after == nil || after.Request != pending.Request || len(r.requests) != 1 || len(r.writes) != 1 {
				t.Fatal("startup changed RAW intent or contacted runner", err)
			}
			checkVolumeFixture(t, dir, "volumes/a/data.img", "A")
		}
	})
}
