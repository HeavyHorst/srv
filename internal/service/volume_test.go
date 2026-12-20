package service

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"srv/internal/model"
	"srv/internal/provision"
)

func TestVolumeArgs(t *testing.T) {
	for _, tc := range []struct {
		args string
		size int64
		opts provision.VolumeOptions
	}{
		{"create vm data 64", 64 << 20, provision.VolumeOptions{}},
		{"create vm data 2GiB --storage thin --fs xfs", 2 << 30, provision.VolumeOptions{Storage: "thin", FS: "xfs"}},
		{"create vm data --fs ext4 --size 1G --storage fast", 1 << 30, provision.VolumeOptions{Storage: "fast", FS: "ext4"}},
		{"attach vm data --device db", 0, provision.VolumeOptions{Device: "db"}},
		{"create vm data --backup snapshot --size 1G", 1 << 30, provision.VolumeOptions{BackupPolicy: "snapshot"}},
		{"attach vm data --backup offline --device db", 0, provision.VolumeOptions{Device: "db", BackupPolicy: "offline"}},
		{"policy vm data --backup exclude", 0, provision.VolumeOptions{BackupPolicy: "exclude"}},
		{"policy vm data --backup default", 0, provision.VolumeOptions{BackupPolicy: "default"}},
		{"move vm data --storage fast", 0, provision.VolumeOptions{Storage: "fast"}},
		{"move vm data --storage btrfs", 0, provision.VolumeOptions{Storage: "btrfs"}},
		{"move vm data --storage raw:db --confirm-raw-overwrite", 0, provision.VolumeOptions{Storage: "raw:db"}},
		{"grow vm data --size 3G", 3 << 30, provision.VolumeOptions{}},
	} {
		size, opts, err := parseVolumeArgs(strings.Fields("volume " + tc.args))
		if err != nil || size != tc.size || opts != tc.opts {
			t.Errorf("%s: %d %+v %v", tc.args, size, opts, err)
		}
	}
	for _, args := range []string{
		"create vm data 1G --size 1G", "create vm data --fs xfs", "create vm data 1G --storage",
		"create vm data 1G --storage btrfs",
		"create vm data 1G --fs btrfs", "create vm data 1G --fs xfs --fs ext4", "create vm data 1G --storage a --storage b",
		"create vm data 1G --device db", "attach vm data --device /dev/vdb", "attach vm data --device db --fs ext4",
		"grow vm data --size 0", "grow vm data 1G", "grow vm data --size 1G --storage fast",
		"policy vm data", "policy vm data --backup none", "policy vm data --backup offline --backup exclude",
		"attach vm data --backup offline", "create vm data 1G --backup default", "move vm data --storage raw:db",
		"move vm data --storage fast --storage thin", "move vm data --volume-storage data=fast",
	} {
		if _, _, err := parseVolumeArgs(strings.Fields("volume " + args)); err == nil {
			t.Errorf("accepted %s", args)
		}
	}
}

func TestRestoreVolumeTargets(t *testing.T) {
	args := strings.Fields("restore vm backup --storage thin --volume-storage data=fast --confirm-raw-overwrite --volume-storage db=raw:ssd --volume-storage logs=btrfs")
	_, _, targets, err := parseRestoreArgs(args)
	if err != nil || len(targets) != 4 || targets["@rootfs"] != "thin" || targets["db"] != "raw:ssd" || targets["data"] != "fast" || targets["logs"] != "btrfs" {
		t.Fatalf("targets: %v, %v", targets, err)
	}
	for _, flags := range []string{
		"--volume-storage", "--volume-storage data", "--volume-storage data=", "--volume-storage =fast",
		"--volume-storage 1bad=fast", "--volume-storage data=fast=slow", "--volume-storage data=/dev/sda",
		"--volume-storage data=fast --volume-storage data=slow", "--volume-storage data=raw:db",
		"--volume-storage data=raw: --confirm-raw-overwrite", "--confirm-raw-overwrite",
		"--volume-storage data=raw:db --volume-storage other=raw:db --confirm-raw-overwrite",
		"--volume-storage data=raw:db --confirm-raw-overwrite --confirm-raw-overwrite", "--storage raw:db", "--storage fast --storage thin", "--pool memory",
	} {
		if _, _, _, err := parseRestoreArgs(strings.Fields("restore vm backup " + flags)); err == nil {
			t.Errorf("accepted %s", flags)
		}
	}
	app := &App{}
	if res, err := app.cmdRestore(t.Context(), model.Actor{UserLogin: "owner"}, args, outputFormatText); err == nil || res.exitCode != 1 || !strings.Contains(res.stderr, "admin") {
		t.Fatalf("non-admin restore: %+v, %v", res, err)
	}
}

func TestOwnerRestoreRetry(t *testing.T) {
	ctx := t.Context()
	a := &App{store: newServiceTestStore(t), cfg: loadServiceTestConfig(t, nil)}
	a.cfg.VMRunnerSocketPath = serviceTestColdRunner(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/vm/storage-idle-v1":
			w.WriteHeader(http.StatusNoContent)
		case "/vm/cold-disk-v1":
			_, _ = w.Write([]byte(`{"phase":"hot","remote":false,"journal_present":false}`))
		default:
			t.Errorf("unexpected runner call: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	})
	p, err := provision.New(a.cfg, nil, a.store)
	if err != nil {
		t.Fatal(err)
	}
	a.provisioner = p
	inst := serviceTestInstance("alpha", model.StateStopped, time.Now().UTC())
	inst.ID = uuid.NewString()
	dir := filepath.Join(a.cfg.InstancesDir(), inst.Name)
	inst.RootFSPath = filepath.Join(dir, "disk", "rootfs.img")
	inst.RootFSSizeBytes = 512
	if err := a.store.CreateInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	id := uuid.NewString()
	if err := a.store.CommitRestore(ctx, inst, id); err != nil {
		t.Fatal(err)
	}
	owner := model.Actor{UserLogin: inst.CreatedByUser}
	root := filepath.Join(dir, "volumes")
	backup := filepath.Join(a.cfg.BackupsDir(), inst.Name, "backup")
	// Distinct contents make a second restore observable on either disk.
	live := map[string]string{"disk/rootfs.img": strings.Repeat("r", 512), "volumes/db/data.img": strings.Repeat("v", 512)}
	for rel, data := range live {
		writeSparseServiceTestFile(t, filepath.Join(backup, rel), 512)
		path := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	manifest, err := json.Marshal(map[string]any{
		"version": 2, "id": "backup", "instance": inst, "created_at": inst.CreatedAt,
		"files":   map[string]string{"rootfs": "disk/rootfs.img"},
		"volumes": []provision.VolumeInfo{{ID: "db", SizeBytes: 512}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(backup, "manifest.json"), manifest, 0600); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(root, ".block-operation.json")
	request := `{"Request":{"operation_id":"` + id + `","name":"alpha","id":"backup","action":"restore-vm"}`
	if err := os.WriteFile(marker, []byte(request+`,"Releases":{"db":{"token":"claim"}},"ImageSizes":{"db":512}}`), 0600); err != nil {
		t.Fatal(err)
	}
	args := []string{"restore", "alpha", "backup"}
	if _, err := a.cmdRestore(ctx, owner, args, outputFormatJSON); !errors.Is(err, errBlockAdmin) {
		t.Fatalf("pending native release: %v", err)
	}
	imageOnly := request + `}`
	if err := os.WriteFile(marker, []byte(imageOnly), 0600); err != nil {
		t.Fatal(err)
	}
	for _, cmd := range [][]string{{"restore", "alpha", "other"}, append(args, "--volume-storage", "db=fast")} {
		if _, err := a.cmdRestore(ctx, owner, cmd, outputFormatJSON); err == nil {
			t.Fatalf("accepted %v", cmd)
		}
		if _, err := os.Stat(marker); err != nil {
			t.Fatalf("%v changed pending restore: %v", cmd, err)
		}
	}
	unlock := a.lockInstance(inst.Name)
	err = a.checkRestoreAccess(owner, inst.Name, "backup")
	unlock()
	if err != nil {
		t.Fatalf("image-only retry: %v", err)
	}
	if data, err := os.ReadFile(marker); err != nil || string(data) != imageOnly {
		t.Fatalf("access check changed restore marker: %q, %v", data, err)
	}
	res, err := a.dispatch(ctx, owner, commandRequest{args: args, format: outputFormatJSON})
	if err != nil || res.exitCode != 0 {
		t.Fatalf("restore retry: %+v, %v", res, err)
	}
	if _, err := os.Lstat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("restore marker not cleared: %v", err)
	}
	for rel, want := range live {
		if got, err := os.ReadFile(filepath.Join(dir, rel)); err != nil || string(got) != want {
			t.Fatalf("retry changed live %s: %v", rel, err)
		}
	}
}

func TestExternalRestoreVolumeTargets(t *testing.T) {
	app := &App{store: newServiceTestStore(t), cfg: loadServiceTestConfig(t, nil)}
	app.cfg.AdminUsers = []string{"ops"}
	inst := serviceTestInstance("alpha", model.StateStopped, time.Now())
	if err := app.store.CreateInstance(t.Context(), inst); err != nil {
		t.Fatal(err)
	}
	for flags, want := range map[string]string{
		"--volume-storage data=fast --pool memory --volume-storage logs=btrfs": "refuses to replace",
		"--fixed-memory --volume-storage data=raw:db":                          "requires --confirm-raw-overwrite",
		"--fixed-memory --volume-storage data=fast --pool memory":              "memory policy",
	} {
		args := strings.Fields("restore-vm id receipt alpha " + flags)
		sess := newServiceTestSession(t.Context(), "", false, args)
		if err := app.externalBackup(sess, model.Actor{UserLogin: "ops"}, args, nil); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %s", flags, err, want)
		}
	}
}

func TestVolumeBlockAccess(t *testing.T) {
	ctx := t.Context()
	st := newServiceTestStore(t)
	inst := serviceTestInstance("alpha", model.StateReady, time.Now().UTC())
	inst.ID = uuid.NewString()
	if err := st.CreateInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	a := &App{store: st, cfg: loadServiceTestConfig(t, nil), backendID: "host"}
	a.cfg.AdminUsers = []string{"ops"}
	p, err := provision.New(a.cfg, nil, st)
	if err != nil {
		t.Fatal(err)
	}
	a.provisioner = p
	owner := model.Actor{UserLogin: inst.CreatedByUser}
	for path, data := range map[string]string{
		"raw/device.json":     `{"device":"db","size_bytes":512,"token":"private-raw"}`,
		"lv/device.json":      `{"storage":"fast","fs":"xfs","size_bytes":512,"token":"private-lv"}`,
		"image/data.img":      strings.Repeat("x", 512),
		"image/backup-policy": "exclude",
	} {
		file := filepath.Join(a.cfg.InstancesDir(), inst.Name, "volumes", path)
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, cmd := range []string{
		"volume create alpha new 1G --storage fast", "volume attach alpha new --device db", "volume grow alpha lv --size 1G",
		"volume create alpha new 1G --backup exclude", "volume policy alpha image --backup default", "volume move alpha image --storage fast",
		"volume attach alpha raw", "volume detach alpha lv", "volume backup alpha lv", "volume restore alpha raw", "volume delete alpha lv --confirm",
		"restore alpha 20260331T120000Z", "delete alpha",
		strings.Join([]string{"delete alpha --expect", uuid.NewString(), inst.ID, inst.CreatedAt.Format(time.RFC3339Nano), a.backendID, inst.ImageName()}, " "),
	} {
		res, err := a.dispatch(ctx, owner, commandRequest{args: strings.Fields(cmd)})
		if !errors.Is(err, errBlockAdmin) || res.exitCode == 0 {
			t.Errorf("%s: %+v %v", cmd, res, err)
		}
	}
	for _, f := range []outputFormat{outputFormatText, outputFormatJSON} {
		res, err := a.cmdVolume(ctx, owner, strings.Fields("volume list alpha"), f)
		if !strings.Contains(res.stdout, "exclude") {
			t.Errorf("missing policy: %+v", res)
		}
		if err != nil || strings.Contains(res.stdout, "private-") || !strings.Contains(res.stdout, "fast") || !strings.Contains(res.stdout, "db") || !strings.Contains(res.stdout, "xfs") {
			t.Errorf("list: %+v %v", res, err)
		}
	}
	// Allowed changes reach the stopped-VM check even on a mixed-storage VM.
	for cmd, actor := range map[string]model.Actor{
		"volume attach alpha image": owner, "volume create alpha new 1G --fs xfs": owner,
		"volume attach alpha raw": {UserLogin: "ops"}, "volume create alpha new 1G --storage fast": {UserLogin: "ops"},
		"volume policy alpha image --backup default": {UserLogin: "ops"}, "volume move alpha image --storage fast": {UserLogin: "ops"},
	} {
		res, err := a.cmdVolume(ctx, actor, strings.Fields(cmd), outputFormatJSON)
		if err == nil || !strings.Contains(res.stderr, "stopped VM") {
			t.Errorf("%s: %+v %v", cmd, res, err)
		}
	}
}

func TestVolumeCommand(t *testing.T) {
	ctx := t.Context()
	st := newServiceTestStore(t)
	inst := serviceTestInstance("alpha", model.StateReady, time.Now())
	if err := st.CreateInstance(ctx, inst); err != nil {
		t.Fatal(err)
	}
	a := &App{store: st, cfg: loadServiceTestConfig(t, nil)}
	owner := model.Actor{UserLogin: inst.CreatedByUser}
	// Invalid and unauthorized requests must never reach the provisioner.
	for _, cmd := range []string{"volume", "volume list alpha extra", "volume delete alpha data", "volume delete alpha data --force", "volume create alpha data --size 0", "volume create alpha data"} {
		res, err := a.cmdVolume(ctx, owner, strings.Fields(cmd), outputFormatJSON)
		if err == nil || res.exitCode != 2 {
			t.Fatalf("%s: %+v %v", cmd, res, err)
		}
	}
	for _, cmd := range []string{"volume list alpha", "volume create alpha data --size 1G", "volume delete alpha data --confirm", "volume attach alpha data", "volume detach alpha data", "volume backup alpha data", "volume restore alpha data"} {
		res, err := a.cmdVolume(ctx, model.Actor{UserLogin: "bob@example.com"}, strings.Fields(cmd), outputFormatJSON)
		if err == nil || res.exitCode != 1 {
			t.Fatalf("%s: %+v %v", cmd, res, err)
		}
	}
	p, err := provision.New(a.cfg, nil, st)
	if err != nil {
		t.Fatal(err)
	}
	a.provisioner = p
	res, err := a.cmdVolume(ctx, owner, strings.Fields("volume list alpha"), outputFormatJSON)
	if err != nil || strings.TrimSpace(res.stdout) != "[]" {
		t.Fatalf("list: %+v %v", res, err)
	}
	res, err = a.cmdVolume(ctx, owner, strings.Fields("volume create alpha data --size 1G"), outputFormatJSON)
	if err == nil || !strings.Contains(res.stderr, "stopped VM") {
		t.Fatalf("create: %+v %v", res, err)
	}
}

func TestVolumeSnapshotBarrier(t *testing.T) {
	a := &App{snapshotOn: true}
	sess := newServiceTestSession(t.Context(), "", false, strings.Fields("volume delete demo data --confirm"))
	a.handleSession(sess)
	if !strings.Contains(sess.stderr.String(), errSnapshotInProgress.Error()) {
		t.Fatal(sess.stderr.String())
	}
}
