package service

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"srv/internal/model"
	"srv/internal/provision"
)

func TestRootFSStorageCommands(t *testing.T) {
	ctx := t.Context()
	if _, opts, err := parseResizeArgs(strings.Fields("resize demo --rootfs-size 6442450944B")); err != nil || opts.RootFSSizeBytes != 6<<30 {
		t.Fatal("grow recovery size", opts, err)
	}
	a := App{store: newServiceTestStore(t)}
	a.cfg.AdminUsers = []string{"ops"}
	admin := model.Actor{UserLogin: "ops"}
	owner := model.Actor{UserLogin: "alice@example.com"}
	for _, storage := range []string{"thin", "btrfs"} {
		_, opts, _, err := parseNewArgs(strings.Fields("new pg --ram 1G --pool memory --storage=" + storage))
		if err != nil || opts.Storage != storage || opts.MemoryPoolName != "memory" {
			t.Fatalf("storage %s: %+v, %v", storage, opts, err)
		}
		for _, prefix := range []string{"new", "create", "placement", "disk move"} {
			args := strings.Fields(prefix + " pg --storage " + storage)
			if res, err := a.dispatch(ctx, owner, commandRequest{args: args}); !errors.Is(err, errBlockAdmin) || res.exitCode != 1 {
				t.Fatalf("%v: %+v, %v", args, res, err)
			}
		}
	}
	for _, prefix := range []string{"new pg", "disk move pg"} {
		for _, suffix := range []string{"", " raw:db", " /dev/vda", " thin --storage fast", " raw:db --confirm-raw-overwrite"} {
			args := strings.Fields(prefix + " --storage" + suffix)
			if res, err := a.dispatch(ctx, admin, commandRequest{args: args}); err == nil || res.exitCode != 2 {
				t.Fatalf("%v: %+v, %v", args, res, err)
			}
		}
	}
	orb := serviceTestInstance("worker", model.StateStopped, time.Now().UTC())
	orb.Kind = model.KindOrb
	if err := a.store.CreateInstance(ctx, orb); err != nil {
		t.Fatal(err)
	}
	for _, command := range []string{"orb new other --storage thin", "disk move worker --storage btrfs"} {
		res, err := a.dispatch(ctx, admin, commandRequest{args: strings.Fields(command)})
		if err == nil || !strings.Contains(res.stderr, "VM") {
			t.Fatalf("%s: %+v, %v", command, res, err)
		}
	}
}

func TestRootFSStorageInspectAndSnapshot(t *testing.T) {
	ctx := t.Context()
	a := App{store: newServiceTestStore(t), cfg: loadServiceTestConfig(t, nil)}
	inst := serviceTestInstance("pg", model.StateStopped, time.Now().UTC())
	inst.ID = uuid.NewString()
	if err := a.store.CreateInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	binding := model.RootFSBinding{Pool: "thin", Token: uuid.NewString()}
	if err := a.store.UpdateRootFS(ctx, &inst, binding, "", inst.RootFSSizeBytes); err != nil {
		t.Fatal(err)
	}
	a.backendID = "host"
	expected := strings.Join([]string{"delete pg --expect", uuid.NewString(), inst.ID, inst.CreatedAt.Format(time.RFC3339Nano), a.backendID, inst.ImageName()}, " ")
	for _, cmd := range []string{"resize pg --rootfs-size 8G", "fsck pg", "delete pg", expected} {
		_, err := a.dispatch(ctx, model.Actor{UserLogin: inst.CreatedByUser}, commandRequest{args: strings.Fields(cmd)})
		if !errors.Is(err, errBlockAdmin) {
			t.Fatalf("%s: %v", cmd, err)
		}
	}
	for format, want := range map[outputFormat]string{outputFormatText: "rootfs-storage: thin\n", outputFormatJSON: `"rootfs_storage": "thin"`} {
		res, err := a.cmdInspect(ctx, model.Actor{UserLogin: inst.CreatedByUser}, []string{"inspect", inst.Name}, format)
		if err != nil || !strings.Contains(res.stdout, want) || strings.Contains(res.stdout, binding.Token) {
			t.Fatalf("inspect: %+v, %v", res, err)
		}
	}
	p, err := provision.New(a.cfg, nil, a.store)
	if err != nil {
		t.Fatal(err)
	}
	a.provisioner = p
	if instances, err := p.SnapshotInstances(ctx); err != nil || len(instances) != 1 || instances[0].RootFSBinding != binding {
		t.Fatalf("managed snapshot inventory: %+v, %v", instances, err)
	}
	if err := a.store.UpdateRootFS(ctx, &inst, binding, "grow:8589934592", inst.RootFSSizeBytes); err != nil {
		t.Fatal(err)
	}
	for _, command := range []string{"snapshot create", "snapshot create --automatic"} {
		_, want := p.SnapshotInstances(ctx)
		if want == nil {
			t.Fatalf("%s passed the pending journal check", command)
		}
		lease, err := a.beginCommand()
		if err != nil {
			t.Fatal(err)
		}
		res, err := a.cmdSnapshot(ctx, strings.Fields(command), lease)
		lease.Release()
		if err == nil || !strings.Contains(res.stderr, want.Error()) || res.stdout != "" || res.exitCode != 1 {
			t.Fatalf("snapshot: %+v, %v", res, err)
		}
		if command == "snapshot create" {
			// A switch back to the image still has pending LV cleanup.
			prev, err := a.store.GetInstance(ctx, inst.Name)
			if err != nil {
				t.Fatal(err)
			}
			if err := a.store.UpdateRootFS(ctx, &prev, model.RootFSBinding{}, `{}`, prev.RootFSSizeBytes); err != nil {
				t.Fatal(err)
			}
		}
	}
}
