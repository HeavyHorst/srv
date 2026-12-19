package service

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"srv/internal/model"
	"srv/internal/provision"
	"srv/internal/storage"
	"srv/internal/store"
	"srv/internal/vmrunner"
)

type migrationTicketReader func()

func (r migrationTicketReader) Read([]byte) (int, error) {
	r()
	return 0, io.EOF
}

func TestPreCopyRunnerRPCDoesNotHoldInstanceLock(t *testing.T) {
	ctx := t.Context()
	inst := serviceTestInstance("demo", model.StateReady, time.Now().UTC())
	inst.StartRequestID = "boot"
	inst.RootFSPath = filepath.Join(t.TempDir(), "rootfs.img")
	if err := os.WriteFile(inst.RootFSPath, []byte("disk"), 0600); err != nil {
		t.Fatal(err)
	}
	inspect := storage.InspectSubvolume
	t.Cleanup(func() { storage.InspectSubvolume = inspect })
	storage.InspectSubvolume = func(context.Context, string) (storage.SubvolumeIdentity, error) {
		return storage.SubvolumeIdentity{UUID: "disk"}, nil
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.CreateInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	a := &App{cfg: loadServiceTestConfig(t, nil), store: st, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	checkUnlocked := func() {
		if release := a.acquireInstance(inst.Name, false); release == nil {
			t.Error("live transfer blocked lifecycle")
		} else {
			release()
		}
	}
	a.cfg.VMRunnerSocketPath = serviceTestColdRunner(t, func(w http.ResponseWriter, r *http.Request) {
		checkUnlocked()
		io.WriteString(w, "{}")
	})
	a.provisioner, err = provision.New(a.cfg, a.log, st)
	if err != nil {
		t.Fatal(err)
	}
	j, err := a.provisioner.AdvancePreCopy(ctx, inst, "pre-create", model.PreCopy{InstanceID: inst.ID, Target: "other", CoordinatorLogin: inst.CreatedByUser}, nil)
	if err != nil {
		t.Fatal(err)
	}
	q := vmrunner.MigrationDiskRequest{Name: inst.Name, InstanceID: inst.ID, Action: "prepare", PreCopy: true, Token: j.Pending, Job: &j}
	actor := model.Actor{UserLogin: inst.CreatedByUser}
	if _, err := a.migrationDisk(ctx, actor, q, nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	q.Action = "send-disk"
	read := false
	ticket := migrationTicketReader(func() {
		read = true
		checkUnlocked()
	})
	if _, err := a.migrationDisk(ctx, actor, q, ticket, io.Discard); err == nil || !read {
		t.Fatalf("expected incomplete peer ticket, read=%t err=%v", read, err)
	}
	j, err = a.provisioner.AdvancePreCopy(ctx, inst, "pre-abort", j, nil)
	if err != nil {
		t.Fatal(err)
	}
	// A replacement job for the same incarnation must not hide or lend
	// its token to the old job's deferred cleanup.
	next, err := a.provisioner.AdvancePreCopy(ctx, inst, "pre-create", model.PreCopy{InstanceID: inst.ID, Target: "other"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	q.Action = "cleanup"
	if _, err := a.migrationDisk(ctx, actor, q, nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	q.Token = next.Pending
	if _, err := a.migrationDisk(ctx, actor, q, nil, io.Discard); err == nil {
		t.Fatal("old cleanup authorized a replacement job's token")
	}
}
