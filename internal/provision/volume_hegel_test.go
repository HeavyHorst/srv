package provision

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"hegel.dev/go/hegel"

	"srv/internal/host"
	"srv/internal/model"
	"srv/internal/store"
	"srv/internal/vmrunner"
	"srv/test/lifecycle"
)

// Keep the runner's claims separate from the expected inventory. A reused ID
// gets a new token so a stale release cannot retire its replacement.
type volumeMachineRunner struct {
	cleanupRunner
	name        string
	claims      map[string]vmrunner.BlockVolume
	data        map[string]string
	failRelease bool
	loseAck     bool
	unacked     *vmrunner.BlockRequest
}

func (r *volumeMachineRunner) BlockVolume(_ context.Context, q vmrunner.BlockRequest) (vmrunner.BlockVolume, error) {
	if q.Name != r.name {
		return vmrunner.BlockVolume{}, fmt.Errorf("wrong owner %q", q.Name)
	}
	if q.Action == "claim" && r.claims[q.ID].Token == "" {
		b := vmrunner.BlockVolume{Token: "claim-" + q.Device, Device: q.Device, SizeBytes: 512}
		r.claims[q.ID] = b
		return b, nil
	}
	if q.Action != "release" || q.Block.Token == "" {
		return vmrunner.BlockVolume{}, fmt.Errorf("unexpected block request: %+v", q)
	}
	if r.unacked != nil && q != *r.unacked {
		return vmrunner.BlockVolume{}, fmt.Errorf("release retry changed: %+v, want %+v", q, *r.unacked)
	}
	current, owned := r.claims[q.ID]
	if !owned && r.unacked != nil {
		r.unacked = nil
		return q.Block, nil
	}
	if current != q.Block {
		return vmrunner.BlockVolume{}, vmrunner.ErrBlockRejected
	}
	if r.failRelease {
		return vmrunner.BlockVolume{}, io.ErrUnexpectedEOF
	}
	delete(r.claims, q.ID)
	delete(r.data, q.ID)
	if r.loseAck {
		r.unacked = &q
		return vmrunner.BlockVolume{}, io.ErrUnexpectedEOF
	}
	return q.Block, nil
}

func (r *volumeMachineRunner) CopyBlock(_ context.Context, q vmrunner.BlockRequest, w io.Writer) error {
	if q.Name != r.name || q.Block.Token == "" || q.Block != r.claims[q.ID] {
		return fmt.Errorf("copy without ownership: %+v", q)
	}
	_, err := io.WriteString(w, r.data[q.ID])
	return err
}

type modeledVolume struct {
	attached           bool
	device, data, slot string
}

type volumeMachine struct {
	p              *Provisioner
	r              *volumeMachineRunner
	root           string
	live, snapshot map[string]modeledVolume
	backupID       string
	version        int
}

func (m *volumeMachine) write(tc hegel.TestCase, id string) {
	m.version++
	v := m.live[id]
	v.data = fmt.Sprintf("%0512d", m.version)
	if v.device != "" {
		m.r.data[id] = v.data
	} else if err := os.WriteFile(filepath.Join(m.root, id, "data.img"), []byte(v.data), 0660); err != nil {
		tc.Errorf("write %s: %v", id, err)
	}
	m.live[id] = v
}

func (m *volumeMachine) change(tc hegel.TestCase, id, action string, interrupt bool) {
	tc.Note(fmt.Sprintf("%s %s interrupt=%t", action, id, interrupt))
	v, exists := m.live[id]
	valid := exists
	var opts VolumeOptions
	cmd := action
	switch action {
	case "claim":
		valid = !exists
		cmd = "attach"
		opts.Device = fmt.Sprintf("%s-%d", id, m.version+1)
		v = modeledVolume{attached: true, device: opts.Device}
	case "attach", "detach":
		v.attached = action == "attach"
	case "backup":
		v.slot = v.data
	case "restore":
		valid = v.slot != ""
		v.data, v.device = v.slot, ""
	case "delete":
		valid = exists && !v.attached
	}
	apply := func() error { return m.p.ChangeVolume(context.Background(), m.r.name, cmd, id, 0, opts) }
	if interrupt {
		lost := hegel.Draw(tc, hegel.Booleans())
		claims := maps.Clone(m.r.claims)
		data := maps.Clone(m.r.data)
		original := claims[id]
		if lost {
			delete(claims, id)
			delete(data, id)
		}
		m.r.failRelease, m.r.loseAck = !lost, lost
		err := apply()
		m.r.failRelease, m.r.loseAck = false, false
		if !errors.Is(err, io.ErrUnexpectedEOF) || (m.r.unacked != nil) != lost {
			tc.Errorf("interrupted release: lost=%t err=%v", lost, err)
		}
		checkPending := func() {
			if _, err := m.p.ListVolumes(m.r.name); err == nil || m.p.CheckNoVolumes(m.r.name) == nil {
				tc.Errorf("pending release did not fence inventory")
			}
			if err := m.p.ChangeVolume(context.Background(), m.r.name, "attach", id, 0); err == nil || !strings.Contains(err.Error(), "pending block operation") {
				tc.Errorf("attach bypassed pending release: %v", err)
			}
			if !maps.Equal(claims, m.r.claims) || !maps.Equal(data, m.r.data) {
				tc.Errorf("pending release changed device data or claims: got %v, want %v", m.r.claims, claims)
			}
			dir := filepath.Join(m.root, id)
			if action == "delete" {
				if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
					tc.Errorf("pending delete still published: %v", err)
				}
			} else {
				for _, file := range []string{"data.img", "backup.img"} {
					if got, err := os.ReadFile(filepath.Join(dir, file)); err != nil || string(got) != v.slot {
						tc.Errorf("pending restore: invalid %s/%s: %v", id, file, err)
					}
				}
			}
		}
		checkPending()
		m.fenceChange(tc, apply)
		checkPending()
		tc.Event("volume-precopy-recovery")
		if lost {
			tc.Event("volume-lost-ack")
			// Another claimant has reused the same name and ID. The old
			// release is only idempotent once that conflict is gone.
			replacement := original
			replacement.Token += "-replacement"
			claims[id], data[id] = replacement, strings.Repeat("R", 512)
			m.r.claims[id], m.r.data[id] = replacement, data[id]
			if err := apply(); !errors.Is(err, vmrunner.ErrBlockRejected) {
				tc.Errorf("expected replacement conflict, got %v", err)
			}
			checkPending()
			delete(m.r.claims, id)
			delete(m.r.data, id)
		}
		tc.Event("volume-retry")
	}
	err := apply()
	if (err == nil) != valid || m.r.unacked != nil {
		tc.Errorf("%s %s: expected success=%t, got %v, unacknowledged=%v", action, id, valid, err, m.r.unacked)
	}
	if !valid {
		return
	}
	if action == "delete" {
		delete(m.live, id)
		return
	}
	m.live[id] = v
	if action == "claim" {
		m.write(tc, id)
	}
}

func (m *volumeMachine) RuleChange(tc hegel.TestCase) {
	id := hegel.Draw(tc, hegel.SampledFrom([]string{"db", "logs"}))
	if _, exists := m.live[id]; !exists {
		m.change(tc, id, "claim", false)
		return
	}
	action := hegel.Draw(tc, hegel.SampledFrom([]string{"detach", "attach", "backup", "restore", "delete", "claim"}))
	m.change(tc, id, action, false)
}

// Model a VM that stopped with a live transfer still outstanding. Aborting
// releases the mutation fence even before remote cleanup finishes.
func (m *volumeMachine) fenceChange(tc hegel.TestCase, apply func() error) {
	ctx := context.Background()
	inst, err := m.p.store.GetInstance(ctx, m.r.name)
	if err != nil {
		tc.Errorf("load instance: %v", err)
	}
	j := model.PreCopy{ID: "transfer", InstanceID: inst.ID, Name: inst.Name, Target: "destination"}
	if err := m.p.store.SavePreCopy(ctx, j); err != nil {
		tc.Errorf("save pre-copy: %v", err)
	}
	if err := apply(); err == nil || !strings.Contains(err.Error(), "active pre-copy") {
		tc.Errorf("disk mutation bypassed active pre-copy: %v", err)
	}
	if _, err := m.p.AdvancePreCopy(ctx, inst, "pre-abort", j, nil); err != nil {
		tc.Errorf("abort pre-copy: %v", err)
	}
}

func (m *volumeMachine) RuleMigrationGrant(tc hegel.TestCase) {
	if len(m.live) == 0 {
		return
	}
	ctx := context.Background()
	inst, err := m.p.store.GetInstance(ctx, m.r.name)
	if err != nil {
		tc.Errorf("load instance: %v", err)
	}
	id := hegel.Draw(tc, hegel.SampledFrom(slices.Sorted(maps.Keys(m.live))))
	v := m.live[id]
	actions := []string{"backup"}
	if v.attached {
		actions = append(actions, "detach")
	} else {
		actions = append(actions, "attach", "delete")
	}
	if v.slot != "" {
		actions = append(actions, "restore")
	}
	action := hegel.Draw(tc, hegel.SampledFrom(actions))
	m.fenceChange(tc, func() error { return m.p.ChangeVolume(ctx, inst.Name, action, id, 0) })
	m.InvariantVolumes(tc)
	tc.Event("volume-precopy-fence")

	r := model.ImportReceipt{InstanceID: inst.ID, Token: "import", Phase: "imported"}
	if err := m.p.store.PutImportReceipt(ctx, r); err != nil {
		tc.Errorf("import receipt: %v", err)
	}
	if err := m.p.store.GrantMigrationStart(ctx, inst, r.Token, "source", inst.CreatedByUser); err != nil {
		tc.Errorf("grant peer start: %v", err)
	}
	m.change(tc, id, action, false)
	if err := m.p.store.ConsumeMigrationStart(ctx, inst, r.Token, "source", inst.CreatedByUser); err == nil {
		tc.Errorf("peer grant survived %s", action)
	}
	if got, err := m.p.store.GetImportReceipt(ctx, inst.ID); err != nil || got != r {
		tc.Errorf("lost import receipt: %+v, %v", got, err)
	}
	tc.Event("volume-grant-revoked")
}

func (m *volumeMachine) RuleWrite(tc hegel.TestCase) {
	id := hegel.Draw(tc, hegel.SampledFrom([]string{"db", "logs"}))
	if _, exists := m.live[id]; exists {
		m.write(tc, id)
	}
}

func (m *volumeMachine) RuleReleaseRetry(tc hegel.TestCase) {
	for _, id := range []string{"db", "logs"} {
		v := m.live[id]
		if v.device == "" {
			continue
		}
		if hegel.Draw(tc, hegel.Booleans()) {
			m.change(tc, id, "detach", false)
			m.change(tc, id, "delete", true)
		} else {
			m.change(tc, id, "backup", false)
			m.write(tc, id)
			m.change(tc, id, "restore", true)
		}
		return
	}
}

func (m *volumeMachine) RuleBackupVM(tc hegel.TestCase) {
	b, err := m.p.CreateBackup(context.Background(), m.r.name)
	if err != nil {
		tc.Errorf("backup: %v", err)
		return
	}
	if m.backupID != "" {
		if _, err := m.p.DeleteBackup(context.Background(), m.r.name, m.backupID); err != nil {
			tc.Errorf("delete predecessor: %v", err)
		}
	}
	if err := m.p.VerifyBackup(context.Background(), m.r.name, b.ID); err != nil {
		tc.Errorf("verify independent backup: %v", err)
	}
	m.backupID, m.snapshot = b.ID, maps.Clone(m.live)
}

func (m *volumeMachine) RuleRestoreVM(tc hegel.TestCase) {
	if m.backupID == "" {
		return
	}
	if _, _, err := m.p.RestoreBackup(context.Background(), m.r.name, m.backupID); err != nil {
		tc.Errorf("restore: %v", err)
	}
	// VM backups carry data and attachment, not host claims or local slots.
	// Volumes added since the snapshot survive unchanged.
	for id, v := range m.snapshot {
		v.device, v.slot = "", m.live[id].slot
		m.live[id] = v
	}
}

func (m *volumeMachine) InvariantVolumes(tc hegel.TestCase) {
	var want []VolumeInfo
	var attached []string
	claims := make(map[string]vmrunner.BlockVolume)
	for _, id := range slices.Sorted(maps.Keys(m.live)) {
		v := m.live[id]
		info := VolumeInfo{ID: id, Attached: v.attached, Backup: v.slot != "", SizeBytes: 512}
		if v.attached {
			attached = append(attached, id)
		}
		check := func(file, expected string) {
			data, err := os.ReadFile(filepath.Join(m.root, id, file))
			if err != nil || string(data) != expected {
				tc.Errorf("%s/%s: expected version %s, got %q (%v)", id, file, strings.TrimLeft(expected, "0"), strings.TrimLeft(string(data), "0"), err)
			}
		}
		if v.device == "" {
			check("data.img", v.data)
		} else {
			info.Block = vmrunner.BlockVolume{Token: "claim-" + v.device, Device: v.device, SizeBytes: 512}
			claims[id] = info.Block
			if m.r.data[id] != v.data {
				tc.Errorf("device data changed for %s", id)
			}
		}
		if v.slot != "" {
			check("backup.img", v.slot)
		}
		want = append(want, info)
	}
	if got, err := m.p.ListVolumes(m.r.name); err != nil || !slices.Equal(got, want) {
		tc.Errorf("inventory: got %+v, want %+v, err=%v", got, want, err)
	}
	// A backup slot travels separately even when its volume is detached.
	if len(want) != 0 {
		plan, err := m.p.migrationPlan(model.Instance{Name: m.r.name, RootFSSizeBytes: 1024}, model.PreCopy{DiskSets: true})
		if len(claims) != 0 {
			if err == nil || !strings.Contains(err.Error(), "RAW") {
				tc.Errorf("unsafe online RAW inventory: %v", err)
			}
		} else {
			size := int64(65536)
			for _, v := range m.live {
				for _, n := range []int{len(v.data), len(v.slot)} {
					size += int64((n + 65535) / 65536 * 65536)
				}
			}
			if err != nil || plan == nil || plan.Size != size {
				tc.Errorf("pre-copy requires %d bytes, got %+v: %v", size, plan, err)
			}
		}
	}
	if got, err := m.p.AttachedVolumes(m.r.name); err != nil || !slices.Equal(got, attached) {
		tc.Errorf("attached: got %v, want %v, err=%v", got, attached, err)
	}
	if err := m.p.CheckNoVolumes(m.r.name); (err == nil) != (len(want) == 0) || !maps.Equal(m.r.claims, claims) {
		tc.Errorf("ownership: got %v, want %v, CheckNoVolumes=%v", m.r.claims, claims, err)
	}
}

func TestVolumeStateMachine(t *testing.T) {
	// Install the package's storage doubles once, outside Hegel generation
	// and replay. This test must not run in parallel.
	cfg := loadProvisionTestConfig(t, nil)
	original := reflinkCloneFile
	t.Cleanup(func() { reflinkCloneFile = original })
	reflinkCloneFile = func(_ context.Context, src, dst string) error {
		data, err := os.ReadFile(src)
		if err != nil {
			return err
		}
		return os.WriteFile(dst, data, 0600)
	}
	if err := os.MkdirAll(cfg.InstancesDir(), 0770); err != nil {
		t.Fatal(err)
	}
	steps, opts := lifecycle.Profile(t, 25, 12, 35)
	hegel.Test(t, func(ht *hegel.T) {
		st, err := store.Open(filepath.Join(ht.TempDir(), "state.db"))
		if err != nil {
			ht.Fatal(err)
		}
		defer st.Close()
		dir, err := os.MkdirTemp(cfg.InstancesDir(), "vm-")
		if err != nil {
			ht.Fatal(err)
		}
		defer os.RemoveAll(dir)
		name := filepath.Base(dir)
		defer os.RemoveAll(filepath.Join(cfg.BackupsDir(), name))
		inst := provisionTestInstance(cfg, name, model.StateStopped, time.Unix(1700000000, 0).UTC())
		if err := st.CreateInstance(t.Context(), inst); err != nil {
			ht.Fatal(err)
		}
		if err := os.Mkdir(filepath.Dir(inst.RootFSPath), 0770); err != nil {
			ht.Fatal(err)
		}
		if err := os.WriteFile(inst.RootFSPath, make([]byte, 512), 0660); err != nil {
			ht.Fatal(err)
		}
		r := &volumeMachineRunner{cleanupRunner: cleanupRunner{verify: func() error { return nil }}, name: name,
			claims: make(map[string]vmrunner.BlockVolume), data: make(map[string]string)}
		p := &Provisioner{cfg: cfg, store: st, vmRunner: r, readFilesystemUsage: func(string) (host.FilesystemUsage, error) {
			return host.FilesystemUsage{Available: 1 << 40}, nil
		}}
		m := &volumeMachine{p: p, r: r, root: filepath.Join(dir, "volumes"), live: make(map[string]modeledVolume)}
		m.change(ht, "db", "claim", false)
		m.change(ht, "logs", "claim", false)
		hegel.RunStateful(ht, m, hegel.WithStatefulStepCount(steps), hegel.WithAlwaysCheckInvariants("InvariantVolumes"))
	}, opts...)
}
