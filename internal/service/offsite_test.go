package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"srv/internal/model"
	"srv/internal/offsite"
	"srv/internal/provision"
	"srv/internal/transfer"
)

func TestOffsiteArgumentsAndPermissions(t *testing.T) {
	a := &App{}
	const id = "01d5dbaf-90a3-43c5-a3c3-431590e772fd"
	const purge = "purge --store archive --instance-id " + id
	for _, cmd := range []string{
		"create vm --store archive --freeze --wait", "list vm --store archive",
		"create vm --store archive --automatic --wait", "restore-test id --store archive --automatic",
		"restore id new --volume-storage data=raw:disk --store archive --confirm-raw-overwrite --wait",
		"verify id --store archive --wait", "restore-test id --store archive --wait",
		"vacuum --keep-days 365000 --store archive",
		"vacuum --keep-days 7 --wait --store archive --dry-run", "status job", "watch job",
		purge + " --dry-run --wait", purge + " --confirm",
	} {
		args := strings.Fields("backup " + cmd)
		r, err := parseOffsite(args)
		if err != nil || r.wait != strings.Contains(cmd, "--wait") || r.automatic != strings.Contains(cmd, "--automatic") {
			t.Fatalf("%s: %+v, %v", cmd, r, err)
		}
		if r.action == "restore" && (r.name != "new" || r.targets["data"] != "raw:disk") {
			t.Fatalf("lost restore target: %+v", r)
		}
		if r.action == "purge" && (r.instanceID != id || r.name != "" || r.dryRun != strings.Contains(cmd, "--dry-run")) {
			t.Fatalf("incorrect purge request: %+v", r)
		}
		res, err := a.cmdBackup(t.Context(), model.Actor{}, args, outputFormatJSON)
		if err == nil || res.exitCode != 1 || !strings.Contains(res.stderr, "admin") {
			t.Fatalf("%s: non-admin got %+v, %v", cmd, res, err)
		}
	}
	for _, cmd := range []string{
		"restore id new --store s --volume-storage data=raw:disk", "restore id new --store s --confirm-raw-overwrite",
		"vacuum --store s", "vacuum --store s --keep-days 6", "verify id --store s --freeze",
		"vacuum --store s --keep-days 365001",
		"create vm --store s --automatic --automatic", "restore id new --store s --automatic",
		purge, purge + " --dry-run --confirm", purge + " --confirm --confirm", purge + " --dry-run --dry-run",
		purge + " --instance-id " + id + " --confirm", purge + " --confirm --keep-days 7",
		"purge --instance-id " + id + " --confirm", "purge --store s --confirm", "purge vm --store s --confirm",
		"purge --store s --instance-id vm --confirm", "purge --store s --instance-id 00000000-0000-0000-0000-000000000000 --confirm",
		"vacuum --store s --keep-days 7 --confirm", "list vm --store s --instance-id " + id,
		"create name --store --wait", "create name --store a --store b", "watch job --wait", "restore-test id",
	} {
		if _, err := parseOffsite(strings.Fields("backup " + cmd)); err == nil {
			t.Errorf("accepted %s", cmd)
		}
	}
	res, err := a.cmdHelp(model.Actor{}, []string{"backup", "create"}, outputFormatJSON)
	var help struct{ Commands []commandHelp }
	if err != nil || json.Unmarshal([]byte(res.stdout), &help) != nil || len(help.Commands) != 2 || !help.Commands[0].Allowed || !help.Commands[1].AdminOnly || help.Commands[1].Allowed || !help.Commands[1].SupportsJSON {
		t.Fatalf("unexpected local/offsite permissions: %+v, %v", res, err)
	}
}

func TestOffsiteStoreConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stores.json")
	if err := os.WriteFile(path, []byte(`{"archive":{"directory":"/archive"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if c, err := offsite.ReadStore(path, "archive"); err != nil || c.Directory != "/archive" {
		t.Fatalf("named store not loaded: %v", err)
	}
	if err := os.Symlink(path, path+".link"); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{path + ".link", filepath.Dir(path)} {
		if _, err := offsite.ReadStore(p, "archive"); err == nil {
			t.Errorf("accepted non-regular file %s", p)
		}
	}
	if err := os.WriteFile(path, []byte(`{"archive":{"secret-value":true}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := offsite.ReadStore(path, "archive"); err == nil || strings.Contains(err.Error(), "secret-value") {
		t.Errorf("invalid config not rejected safely")
	}
	if err := os.Chmod(path, 0640); err != nil {
		t.Fatal(err)
	}
	if _, err := offsite.ReadStore(path, "archive"); err == nil || !strings.Contains(err.Error(), "private") {
		t.Errorf("accepted group-readable file: %v", err)
	}
}

func TestOffsiteDirectoryCommands(t *testing.T) {
	cfg := offsite.Config{Directory: t.TempDir()}
	path := filepath.Join(t.TempDir(), "stores.json")
	data, err := json.Marshal(map[string]offsite.Config{"archive": cfg})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	s, err := offsite.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	capture := func(save offsite.SaveDisk) (json.RawMessage, error) {
		if err := save("volume-db", 512, func(_ context.Context, w io.Writer) error {
			_, err := w.Write(make([]byte, 512))
			return err
		}); err != nil {
			return nil, err
		}
		return json.RawMessage(`{"version":6,"exported_at":"2026-01-02T00:00:00Z","files":{"rootfs":"rootfs.img"},
			"volumes":[{"id":"db","size_bytes":512}],"instance":{"id":"01d5dbaf-90a3-43c5-a3c3-431590e772fd",
			"name":"gone","created_at":"2026-01-01T00:00:00Z","rootfs_size_bytes":4}}`), save("rootfs", 4, func(_ context.Context, w io.Writer) error {
				_, err := io.WriteString(w, "disk")
				return err
			})
	}
	info, err := s.Create(t.Context(), "gone", capture)
	if err != nil {
		t.Fatal(err)
	}
	a := &App{}
	a.cfg.AdminUsers = []string{"admin"}
	defer a.backupJobs.shutdown()
	command := func(cmd string, dest any) {
		t.Helper()
		res, err := a.cmdOffsiteBackup(t.Context(), model.Actor{UserLogin: "admin"}, strings.Fields("backup "+cmd), outputFormatJSON, path)
		if err != nil || res.exitCode != 0 || json.Unmarshal([]byte(res.stdout), dest) != nil {
			t.Fatalf("%s: %+v, %v", cmd, res, err)
		}
	}
	var list struct{ Backups []offsite.Info }
	command("list gone --store archive", &list)
	if len(list.Backups) != 1 || list.Backups[0].ID != info.ID {
		t.Fatalf("list: %+v", list)
	}
	plain, err := a.cmdOffsiteBackup(t.Context(), model.Actor{UserLogin: "admin"}, strings.Fields("backup list gone --store archive"), outputFormatText, path)
	_, row, _ := strings.Cut(plain.stdout, "\n")
	cols := strings.Split(strings.TrimSpace(row), "\t")
	if err != nil || len(cols) != 5 || cols[0] != info.ID || cols[3] != strconv.FormatInt(info.UploadedBytes, 10) || cols[4] != info.InstanceID {
		t.Fatalf("plain list: %+v, %v", plain, err)
	}
	var start, done, verify, vacuum backupResult
	command("restore-test "+info.ID+" --store archive", &start)
	command("watch "+start.JobID, &done)
	command("verify "+info.ID+" --wait --store archive", &verify)
	command("vacuum --keep-days 7 --dry-run --store archive --wait", &vacuum)
	if done.Status != "succeeded" || done.ID != info.ID || verify.JobID != "" || verify.Status != "succeeded" || vacuum.Report == nil || !vacuum.Report.DryRun {
		t.Fatalf("watch: %+v, verify: %+v, vacuum: %+v", done, verify, vacuum)
	}
	purge := "purge --store archive --instance-id " + info.InstanceID
	var preview, job, result backupResult
	command(purge+" --dry-run --wait", &preview)
	if preview.InstanceID != info.InstanceID || preview.Report == nil || !preview.Report.DryRun || len(preview.Report.Expired) != 1 || preview.Report.Expired[0] != info.ID {
		t.Fatalf("purge preview: %+v", preview)
	}
	command(purge+" --confirm", &job)
	command("watch "+job.JobID, &result)
	if job.InstanceID != info.InstanceID || result.InstanceID != info.InstanceID || result.Status != "succeeded" || result.Report == nil || result.Report.DryRun || len(result.Report.Expired) != 1 || result.Report.Expired[0] != info.ID {
		t.Fatalf("purge job: %+v, result: %+v", job, result)
	}
	command("list gone --store archive", &list)
	if len(list.Backups) != 0 {
		t.Fatalf("backups after purge: %+v", list)
	}
	// Intact chunks do not make a version 5 manifest with volumes restorable.
	info, err = s.Create(t.Context(), "gone", capture)
	if err != nil {
		t.Fatal(err)
	}
	latest, err := s.Create(t.Context(), "gone", capture)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{info.ID, latest.ID} {
		file := filepath.Join(cfg.Directory, "manifests", id+".json")
		b, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		text := string(b)
		if id == info.ID {
			text = strings.Replace(text, info.CreatedAt.Format(time.RFC3339Nano), time.Now().UTC().AddDate(0, 0, -30).Format(time.RFC3339Nano), 1)
		} else {
			text = strings.Replace(text, `"version":6`, `"version":5`, 1)
		}
		if text == string(b) {
			t.Fatal("fixture did not change")
		}
		if err := os.WriteFile(file, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, action := range []string{"verify " + latest.ID, "restore-test " + latest.ID, "vacuum --keep-days 7"} {
		args := strings.Fields("backup " + action + " --store archive --wait")
		if _, err := a.cmdOffsiteBackup(t.Context(), model.Actor{UserLogin: "admin"}, args, outputFormatJSON, path); err == nil {
			t.Fatalf("%s accepted a non-restorable generation", action)
		}
	}
	command("verify "+info.ID+" --wait --store archive", &verify)
}

func TestOffsiteBusyInstance(t *testing.T) {
	a := &App{}
	defer a.lockInstance("demo")()
	for _, action := range []string{"create", "restore"} {
		done := make(chan error, 1)
		go func() {
			r := offsiteRequest{action: action, name: "demo"}
			done <- a.runOffsite(t.Context(), model.Actor{}, nil, r, &backupResult{})
		}()
		select {
		case err := <-done:
			if err == nil || !strings.Contains(err.Error(), "busy") {
				t.Fatalf("%s: %v", action, err)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("%s blocked behind another operation", action)
		}
	}
}

func TestOffsiteForegroundShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &App{}
		a.cfg.AdminUsers = []string{"admin"}
		session, disconnect := context.WithCancel(t.Context())
		ctx, done, err := a.backupJobs.beginForeground(session)
		if err != nil {
			t.Fatal(err)
		}
		disconnect()
		if ctx.Err() != context.Canceled {
			t.Error("session cancellation did not reach foreground operation")
		}
		done()

		ctx, done, err = a.backupJobs.beginForeground(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		stopped := make(chan struct{})
		go func() {
			a.backupJobs.shutdown()
			close(stopped)
		}()
		synctest.Wait()
		if ctx.Err() != context.Canceled {
			t.Error("shutdown did not cancel foreground operation")
		}
		select {
		case <-stopped:
			t.Error("shutdown returned before foreground cleanup")
		default:
		}
		done()
		<-stopped
		for _, cmd := range []string{"backup list vm --store s", "backup create vm --store s --wait"} {
			_, err := a.cmdOffsiteBackup(t.Context(), model.Actor{UserLogin: "admin"}, strings.Fields(cmd), outputFormatText, "")
			if err == nil || !strings.Contains(err.Error(), "shutting down") {
				t.Errorf("%s bypassed shutdown admission: %v", cmd, err)
			}
		}
	})
}

func TestOffsiteReadWindowBackoff(t *testing.T) {
	r := backupResult{Action: "create"}
	r.finish(r.created(offsite.Info{}, errors.Join(provision.ErrHAReadWindow, offsite.ErrUnlock, errors.New("secret-url"))))
	if r.blocked != "read_window_insufficient" || !strings.Contains(r.Error, "store lock") || strings.Contains(r.Error, "secret-url") {
		t.Fatal(r)
	}
}

func TestOffsiteThawWarning(t *testing.T) {
	for _, lockErr := range []error{nil, offsite.ErrUnlock} {
		r := backupResult{Action: "create"}
		r.finish(r.created(offsite.Info{}, errors.Join(errors.New("secret-url"), provision.ErrThawUnconfirmed, lockErr)))
		if r.Status != "failed" || !strings.Contains(r.Error, "thaw not confirmed") || strings.Contains(r.Error, "secret-url") || strings.Contains(r.Error, "store lock") != (lockErr != nil) {
			t.Fatalf("missing or unsafe warning: %+v", r)
		}
	}
}

func TestOffsitePostCommitFailure(t *testing.T) {
	for _, lockErr := range []error{nil, offsite.ErrUnlock} {
		r := backupResult{Action: "create"}
		r.finish(r.created(offsite.Info{ID: "pending-id"}, errors.Join(offsite.ErrPublishUnknown, errors.New("secret-url"), lockErr)))
		if r.Status != "failed" || r.ID != "pending-id" || r.Backup != nil || !strings.Contains(r.Error, "unconfirmed") || strings.Contains(r.Error, "committed") || strings.Contains(r.Error, "secret-url") || strings.Contains(r.Error, "store lock") != (lockErr != nil) {
			t.Fatal(r)
		}
		r = backupResult{Action: "create"}
		r.finish(r.created(offsite.Info{ID: "committed-id"}, errors.Join(provision.ErrHAPublishReceipt, errors.New("private-path"), lockErr)))
		res, err := r.render(outputFormatText)
		if err == nil || r.Status != "failed" || r.Backup == nil || !strings.Contains(res.stdout, "backup-id: committed-id") ||
			!strings.Contains(res.stderr, "backup committed") || !strings.Contains(res.stderr, "publication receipt") ||
			strings.Contains(res.stderr, "full scan") || strings.Contains(res.stdout+res.stderr, "private-path") || strings.Contains(res.stderr, "store lock") != (lockErr != nil) {
			t.Fatal(res, err)
		}
	}
	r := backupResult{Action: "create"}
	r.finish(r.created(offsite.Info{ID: "committed-id"}, errors.New("secret-url")))
	res, err := r.render(outputFormatText)
	if err == nil || !strings.Contains(res.stdout, "backup-id: committed-id") || !strings.Contains(res.stderr, "backup committed; local reference") || strings.Contains(res.stdout+res.stderr, "secret-url") {
		t.Fatal(res, err)
	}
}

func TestOffsiteUnlockFailure(t *testing.T) {
	unlock := errors.Join(errors.New("secret-url"), offsite.ErrUnlock)
	created := backupResult{Action: "create"}
	created.finish(created.created(offsite.Info{ID: "committed-id"}, unlock))
	for _, format := range []outputFormat{outputFormatText, outputFormatJSON} {
		res, err := created.render(format)
		if err == nil || res.exitCode != 1 || !strings.Contains(res.stderr, "backup committed") || !strings.Contains(res.stderr, "store lock") || strings.Contains(res.stdout+res.stderr, "secret-url") {
			t.Fatalf("unsafe or missing commit warning: %+v, %v", res, err)
		}
		if format == outputFormatJSON {
			var result backupResult
			if json.Unmarshal([]byte(res.stdout), &result) != nil || result.ID != "committed-id" || result.Backup == nil || result.Backup.ID != result.ID {
				t.Fatalf("missing committed backup: %s", res.stdout)
			}
		} else if !strings.Contains(res.stdout, "\nbackup-id: committed-id\n") {
			t.Fatalf("missing committed ID: %s", res.stdout)
		}
	}
	for _, action := range []string{"restore", "create", "verify"} {
		result := backupResult{Action: action, Name: "demo"}
		err := result.storeError(unlock, false)
		if err == nil || !strings.Contains(err.Error(), "store lock") || strings.Contains(err.Error(), "secret-url") || strings.Contains(err.Error(), "committed") || strings.Contains(err.Error(), "exists") {
			t.Errorf("%s unlock failed without commit: %v", action, err)
		}
	}
	result := backupResult{Action: "restore", Name: "demo"}
	err := result.storeError(unlock, true)
	if err == nil || !strings.Contains(err.Error(), "demo exists stopped") || !strings.Contains(err.Error(), "volume targets skipped") || !strings.Contains(err.Error(), "recover the store lock") || strings.Contains(err.Error(), "secret-url") {
		t.Errorf("missing or unsafe post-import warning: %v", err)
	}
}

func TestOffsiteJobLifecycle(t *testing.T) {
	a := &App{}
	a.cfg.AdminUsers = []string{"admin"}
	actor := model.Actor{UserLogin: "admin"}
	defer a.backupJobs.shutdown()
	r := offsiteRequest{action: "create", name: "demo", store: "archive"}
	parent, disconnect := context.WithCancel(transfer.WithGrant(t.Context(), nil, "original"))
	disconnect()
	started := make(chan struct{})
	j, err := a.startBackupJob(parent, r, func(ctx context.Context, out *backupResult) error {
		if id, priority := transfer.Identity(ctx); id != "original" || priority != transfer.Manual || ctx.Err() != nil {
			t.Errorf("detached job lost transfer context: %q, %v, %v", id, priority, ctx.Err())
		}
		close(started)
		<-ctx.Done()
		return ctx.Err()
	})
	if err != nil {
		t.Fatal(err)
	}
	<-started
	args := []string{"backup", "status", j.initial.JobID}
	res, err := a.cmdBackup(t.Context(), actor, args, outputFormatJSON)
	var status backupResult
	if err != nil || json.Unmarshal([]byte(res.stdout), &status) != nil || status.Status != "running" || status.JobID == "" {
		t.Fatalf("status: %+v, %v", res, err)
	}
	args[1] = "watch"
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := a.cmdBackup(ctx, actor, args, outputFormatText); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled watch: %v", err)
	}
	// Fill history behind the active job without launching a worker for every slot.
	done := make(chan struct{})
	close(done)
	for i := 1; i < maxBackupJobs; i++ {
		a.backupJobs.jobs = append(a.backupJobs.jobs, &backupJob{initial: backupResult{JobID: strconv.Itoa(i)}, done: done, cancel: func() {}})
	}
	completed, err := a.startBackupJob(t.Context(), r, func(context.Context, *backupResult) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	<-completed.done
	if a.backupJobs.find("1") != nil || a.backupJobs.find("2") == nil || a.backupJobs.find(j.initial.JobID) != j {
		t.Fatal("history must evict completed jobs, not active jobs")
	}
	a.backupJobs.shutdown()
	for _, action := range []string{"watch", "status"} {
		args[1] = action
		res, err := a.cmdBackup(t.Context(), actor, args, outputFormatJSON)
		if err == nil || res.exitCode != 1 || json.Unmarshal([]byte(res.stdout), &status) != nil || status.Status != "failed" || status.Error == "" {
			t.Fatalf("%s did not propagate failure: %+v, %v", action, res, err)
		}
	}
	if _, err := a.startBackupJob(t.Context(), r, nil); err == nil {
		t.Fatal("accepted job after shutdown")
	}
}

func TestOffsiteJobLimitAndCreateOutput(t *testing.T) {
	a := &App{}
	for i := range maxBackupJobs {
		a.backupJobs.jobs = append(a.backupJobs.jobs, &backupJob{initial: backupResult{JobID: strconv.Itoa(i)}, done: make(chan struct{})})
	}
	r := offsiteRequest{action: "create", store: "archive", name: "demo", wait: true}
	if _, err := a.startBackupJob(t.Context(), r, nil); err == nil {
		t.Fatal("accepted job with full history of active jobs")
	}
	out := r.result()
	out.ID = "generation"
	out.finish(nil)
	res, err := out.render(outputFormatText)
	if err != nil || !strings.Contains(res.stdout, "\nbackup-id: generation\n") || strings.Contains(res.stdout, "job-id:") {
		t.Fatalf("create --wait: %+v, %v", res, err)
	}
}
