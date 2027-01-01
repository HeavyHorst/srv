package vmrunner

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestHARoundTargetPurgeRecovery(t *testing.T) {
	const vg = "GrOuP1-0000-1111-2222-3333-4444-555555"
	const id = "VoLuMe-0000-1111-2222-3333-4444-555555"
	d := testDRBD(t, 1)
	t.Setenv("PATH", d.dir)
	log := filepath.Join(d.dir, "removed")
	t.Setenv("LOG", log)
	p := blockPolicy{Pools: map[string]string{"replica": "vg"}}
	c, err := haReplicaClaim(p, "replica", d.set, 0)
	if err != nil {
		t.Fatal(err)
	}
	for cmd, script := range map[string]string{
		"lvm": `if [ -f "$LOG" ]; then echo vg:0; else echo vg:1; fi`,
		"lvs": `case "$*" in
			*vg_name,lv_name*) echo 'vg:` + filepath.Base(c.lv()) + `:` + vg + `:` + id + `';;
			*) echo '` + vg + `:` + id + `:srv.request.` + d.set.RequestID + `,srv.` + c.Block.Token + `:-wi-a-----:::';;
		esac`,
		"lvremove": `echo "$*" >> "$LOG"; exit 5`,
	} {
		if err := os.WriteFile(filepath.Join(d.dir, cmd), []byte("#!/bin/sh\n"+script+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	old := openHAPurgeLV
	t.Cleanup(func() { openHAPurgeLV = old })
	openHAPurgeLV = func(c *blockClaim, _ context.Context, _ bool) (*os.File, error) {
		c.Identity = "dm/uuid:LVM-" + strings.ReplaceAll(vg+id, "-", "")
		return os.Open(os.DevNull)
	}
	reg := blockRegistry{d.dir, func(bool) (blockPolicy, blockClaims, error) { return p, nil, nil }}
	target := &haTargetState{Pool: "vg", Attempted: 1}
	lv := haLV{Path: "/dev/" + c.lv(), Size: 96 << 20}
	purge := func() error { return reg.purgeReplica(t.Context(), "replica", d.set, 0, lv, target) }
	if err := purge(); err == nil || !strings.Contains(err.Error(), "unconfirmed") {
		t.Fatal(err)
	}
	lv.UUID = vg
	if err := purge(); err == nil || !strings.Contains(err.Error(), "UUID changed") {
		t.Fatal(err)
	}
	if _, err := os.Stat(log); !os.IsNotExist(err) {
		t.Fatal("removed foreign LV")
	}
	lv.UUID = id
	if err := purge(); err == nil {
		t.Fatal("lost reply accepted")
	}
	if err := purge(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(log)
	if err != nil || strings.Count(string(data), "lv_uuid="+id) != 1 {
		t.Fatal(string(data), err)
	}
}

func TestHARoundTargetAbortRequiresProof(t *testing.T) {
	d := testDRBD(t, 0)
	q := HARoundRequest{Action: "demote", ID: uuid.NewString(), Job: HARequest{OperationID: d.set.RequestID}}
	r := haRecord{Step: "configured", RoundTarget: &haTargetState{Configuring: true}}
	if _, err := d.cleanupTarget(t.Context(), nil, q, r); err == nil || !strings.Contains(err.Error(), "activation intent") {
		t.Fatal(err)
	}
	r = haRecord{Step: "down", RoundTarget: &haTargetState{AbortID: q.ID}}
	q.Action = "purge"
	if _, err := d.cleanupTarget(t.Context(), nil, q, r); err == nil || !strings.Contains(err.Error(), "not released") {
		t.Fatal(err)
	}
}

func TestHARoundTargetPartialAbort(t *testing.T) {
	s, job := preCopyFixture(t, 0, "enable")
	job.Action = "precopy-reserve"
	job.Disks[1].Block = BlockVolume{SizeBytes: job.Set.Sizes[1]}
	requirePreCopy(t, s, job, "reserved")
	ctx := t.Context()
	q := job
	q.Action, q.PreCopy = "reserve", nil
	q.Set.Nodes[0] = testDRBD(t, 0).set.Nodes[0]
	dir := filepath.Join(s.haRoot(), job.Set.ResourceID)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	r := haRecord{Request: q, Step: "reserved", BootID: job.PreCopy.Owner.BootID, RoundTarget: &haTargetState{}}
	if err := r.write(dir); err != nil {
		t.Fatal(err)
	}
	// The local placement reply was lost. Only the journal knows it.
	req := HARoundRequest{Job: job, Set: job.Set, ID: uuid.NewString(), Action: "demote"}
	abort := job
	p := *job.PreCopy
	p.AbortID = req.ID
	abort.PreCopy, abort.Action = &p, "precopy-abort"
	if _, err := s.applyHA(ctx, abort); err == nil {
		t.Fatal("released active target")
	}
	bad := req
	bad.Set.Nodes[0] = q.Set.Nodes[0]
	bad.Set.Nodes[0].Port++
	if _, err := s.applyHARound(ctx, bad); err == nil {
		t.Fatal("accepted conflicting placement")
	}
	bad = req
	stale := *job.PreCopy
	stale.Owner.Ticks++
	bad.Job.PreCopy = &stale
	if _, err := s.applyHARound(ctx, bad); err == nil {
		t.Fatal("accepted stale owner")
	}
	for _, a := range []string{"purge", "down", "owned"} {
		bad = req
		bad.Action = a
		if _, err := s.applyHARound(ctx, bad); err == nil {
			t.Fatal(a)
		}
	}
	if got, err := readHARecord(dir); err != nil || !reflect.DeepEqual(r, got) {
		t.Fatal(got, err)
	}
	for range 2 {
		for _, pair := range [][2]string{{"cleanup", "clean"}, {"demote", "demoted"}, {"down", "down"}, {"purge", "purged"}} {
			req.Action = pair[0]
			got, err := s.applyHARound(ctx, req)
			if err != nil || got.Step != pair[1] || !reflect.DeepEqual(got.Set, req.Set) {
				t.Fatal(got, err)
			}
		}
	}
	if s.checkPreCopyFence(job.Name) == nil {
		t.Fatal("purge released name")
	}
	requirePreCopy(t, s, abort, "aborted")
	if got, err := s.applyHARound(ctx, req); err != nil || got.Step != "purged" {
		t.Fatal("lost abort acknowledgement", got, err)
	}
	req.ID = uuid.NewString()
	if _, err := s.applyHARound(ctx, req); err == nil {
		t.Fatal("replayed a different abort")
	}
	req.Set.Nodes = testDRBD(t, 0).set.Nodes
	req.Action = "allocate"
	if _, err := s.applyHARound(ctx, req); err == nil {
		t.Fatal("delayed allocation after abort")
	}
}

func TestHARoundTargetWitnessIsolation(t *testing.T) {
	s, q := preCopyFixture(t, 1, "enable")
	s.config.HA.Witness.Name, s.config.HAHost = "witness", "witness"
	q.Set.Topology = s.config.HA.Digest()
	job := HARequest{Action: "precopy-reserve", Set: q.Set, Generation: 1, OperationID: q.OperationID}
	q = job
	q.Action = "reserve"
	q.Set.Nodes[2] = testDRBD(t, 2).set.Nodes[2]
	dir := filepath.Join(s.haRoot(), q.Set.ResourceID)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	boot, err := hostBootID()
	if err != nil {
		t.Fatal(err)
	}
	r := haRecord{Request: q, Step: "reserved", BootID: boot, RoundTarget: &haTargetState{}}
	if err := r.write(dir); err != nil {
		t.Fatal(err)
	}
	q.Set.Nodes = testDRBD(t, 2).set.Nodes
	q.Action = "allocate"
	if _, err := s.applyHA(t.Context(), q); err == nil {
		t.Fatal("ordinary HA advanced witness target")
	}
	req := HARoundRequest{Job: job, Set: q.Set, ID: uuid.NewString(), Action: "allocate"}
	if _, err := s.applyHARound(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	allocated, err := readHARecord(dir)
	if err != nil || allocated.RoundTarget.AllocationID != req.ID {
		t.Fatal("missing durable sync identity", allocated, err)
	}
	pending := allocated
	pending.Step, pending.Pending = "reserved", "allocate"
	for _, record := range []haRecord{pending, allocated} {
		record.RoundTarget.AllocationID = ""
		if err := record.write(dir); err != nil {
			t.Fatal(err)
		}
		if _, err := s.applyHARound(t.Context(), req); err == nil {
			t.Fatal("legacy allocation accepted", record.Step)
		}
		record.RoundTarget.AllocationID = req.ID
		if err := record.write(dir); err != nil {
			t.Fatal(err)
		}
		for field, change := range map[string]func(*HARoundRequest){
			"id":     func(q *HARoundRequest) { q.ID = uuid.NewString() },
			"round":  func(q *HARoundRequest) { q.Round++ },
			"parent": func(q *HARoundRequest) { q.Parent = uuid.NewString() },
			"digest": func(q *HARoundRequest) { q.Digest = strings.Repeat("a", 64) },
		} {
			bad := req
			change(&bad)
			if _, err := s.applyHARound(t.Context(), bad); err == nil {
				t.Fatal(record.Step, "accepted changed", field)
			}
		}
		if current, err := readHARecord(dir); err != nil || !reflect.DeepEqual(current, record) {
			t.Fatal("changed allocation receipt", current, err)
		}
		got, err := s.applyHARound(t.Context(), req)
		if err != nil || got.Step != "allocated" || !reflect.DeepEqual(got.Set, q.Set) {
			t.Fatal(got, err)
		}
	}
	for _, a := range []string{"check", "bootstrap", "standby", "demote", "purge"} {
		req.Action = a
		if _, err := s.applyHARound(t.Context(), req); err == nil {
			t.Fatal(a)
		}
	}
	req.Action = "down"
	if _, err := s.applyHARound(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	req.Action = "purge"
	if _, err := s.applyHARound(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	req.Action = "allocate"
	if _, err := s.applyHARound(t.Context(), req); err == nil {
		t.Fatal("witness resurrected aborted target")
	}
}
