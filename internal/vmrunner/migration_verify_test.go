package vmrunner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"srv/internal/coldstore"
	"srv/internal/diskhash"
	"srv/internal/transfer"
)

func TestMigrationVerificationSchedule(t *testing.T) {
	s := NewServer(nil, ServerConfig{})
	now := time.Now()
	for _, last := range []time.Time{{}, now.Add(time.Minute), now.Add(-time.Hour)} {
		if !s.verificationDue(last, time.Hour, 1) {
			t.Errorf("invalid or expired stamp %v not scheduled", last)
		}
	}
	last := now.Add(-50 * time.Minute)
	s.verification.rate.Store(100 << 20)
	if s.verificationDue(last, time.Hour, 1<<30) {
		t.Fatal("scheduled a small fast scan too early")
	}
	s.verification.rate.Store(1 << 20)
	if !s.verificationDue(last, time.Hour, 1<<30) || s.verificationDue(now, time.Hour, 1<<30) {
		t.Fatal("slow scans must start early but not immediately repeat")
	}
	s.verification.rate.Store(100 << 20)
	s.transfers = &transfer.Scheduler{Budget: transfer.Budget{Rates: map[string][4]int64{"": {1 << 20}}}}
	if !s.verificationDue(last, time.Hour, 1<<30) {
		t.Fatal("ignored pack read budget")
	}
}

func TestMigrationVerificationReceipts(t *testing.T) {
	root := t.TempDir()
	s := NewServer(nil, ServerConfig{JailerBaseDir: t.TempDir(), MigrationStoreDir: root})
	q := MigrationDiskRequest{Action: "index-status", Name: "demo", InstanceID: uuid.NewString(), Token: uuid.NewString(),
		Binding: strings.Repeat("a", 64), ReceiverLogin: "user", ReceiverPeer: "source", TargetIndex: true}
	r := migrationDiskReceipt{Name: q.Name, InstanceID: q.InstanceID, ReceiverLogin: q.ReceiverLogin, ReceiverPeer: q.ReceiverPeer,
		Transfer: MigrationDisk{SetID: q.Binding, Layout: strings.Repeat("b", 64),
			Disk:  coldstore.Object{ID: q.Token, UUID: uuid.NewString(), BlockHash: strings.Repeat("c", 64), Size: 65536},
			Index: &coldstore.IndexSpec{Binding: q.Binding, Mode: "incremental", Disks: []diskhash.Disk{{Role: "root", Size: 65536, Span: 65536}}}}}
	store := func(path string, receipt migrationDiskReceipt) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := atomicColdJSON(path, receipt, 0600); err != nil {
			t.Fatal(err)
		}
	}
	target := filepath.Join(root, ".precopy-"+q.Token)
	source := filepath.Join(root, "sources", receiptKey(q.Name), "pre-"+q.Token, "manifest.json")
	store(source, r)
	store(target, r)
	for _, isTarget := range []bool{false, true} {
		confirm := q
		confirm.Action, confirm.TargetIndex = "index-confirmed", isTarget
		if _, err := s.verifyGeneration(t.Context(), confirm); err == nil || strings.Contains(err.Error(), "invalid migration verification request") {
			t.Fatalf("confirmation without proof on target=%t: %v", isTarget, err)
		}
		path, _ := s.verificationPaths(confirm)
		if saved, err := readVerificationReceipt(path); err != nil || saved.Confirmed {
			t.Fatalf("failed confirmation changed receipt on target=%t: %v", isTarget, err)
		}
	}
	if queue, _ := s.discoverVerification(t.Context()); len(queue) != 0 {
		t.Fatal("unconfirmed receipts scheduled for refresh")
	}
	r.Confirmed = true
	store(source, r)
	store(target, r)
	store(target+".intent", r)
	store(filepath.Join(root, ".incoming-"+q.Token), r)
	store(filepath.Join(root, ".precopy-"+uuid.NewString()), r)
	store(filepath.Join(s.migrationSource(q), "manifest.json"), r)
	legacy := r
	legacy.Transfer.Index = nil
	legacy.Transfer.Disk.ID = uuid.NewString()
	store(filepath.Join(root, ".precopy-"+legacy.Transfer.Disk.ID), legacy)
	queued := map[string]bool{}
	queue, _ := s.discoverVerification(t.Context())
	for _, item := range queue {
		path, _ := s.verificationPaths(item.request)
		if item.request.Action != "index-refresh" || !item.receipt.matchesVerification(item.request) || queued[path] {
			t.Fatalf("invalid discovery for %s", path)
		}
		queued[path] = true
	}
	if len(queued) != 2 || !queued[target] || !queued[source] {
		t.Fatalf("unexpected live receipts: %v", queued)
	}
	res, err := s.verifyGeneration(t.Context(), q)
	if err != nil || !strings.Contains(res.Verification, "blocked:") {
		t.Fatalf("missing proof not visible: %s, %v", res.Verification, err)
	}
	for _, action := range []string{"index-check", "index-confirmed", "index-refresh"} {
		bad := q
		bad.Action = action
		if _, err := s.verifyGeneration(t.Context(), bad); err == nil {
			t.Fatalf("%s accepted missing proof", action)
		} else if action != "index-refresh" && !strings.Contains(err.Error(), "target object unavailable") {
			t.Fatalf("%s skipped target namespace check: %v", action, err)
		}
		bad.VerifyReserve = time.Duration(1<<63 - 1)
		if _, err := s.verifyGeneration(t.Context(), bad); err == nil || !strings.Contains(err.Error(), "reserve") {
			t.Fatalf("%s did not reject cutover longer than lifetime: %v", action, err)
		}
	}
	changed := r
	changed.Transfer.Disk.UUID = uuid.NewString()
	store(target, changed)
	refresh := q
	refresh.Action = "index-refresh"
	if _, err := s.verifyReceipt(t.Context(), refresh, &r); err == nil || !strings.Contains(err.Error(), "receipt mismatch") {
		t.Fatalf("stale worker did not reject replacement: %v", err)
	}
	local := refresh
	local.TargetIndex = false
	src := r
	src.Job = uuid.NewString()
	store(source, src)
	final := s.migrationSource(MigrationDiskRequest{Name: local.Name, Token: src.Job})
	if err := os.Symlink("missing", final); err != nil {
		t.Fatal(err)
	}
	for _, candidate := range []*migrationDiskReceipt{nil, &src} {
		if _, err := s.verifyReceipt(t.Context(), local, candidate); err == nil || !strings.Contains(err.Error(), "verification frozen") {
			t.Fatalf("source refresh ignored final generation: %v", err)
		}
	}
	if err := os.Remove(final); err != nil {
		t.Fatal(err)
	}
	if result, err := s.verifyGeneration(t.Context(), local); err == nil || !strings.Contains(result.Verification, "blocked:") {
		t.Fatalf("expected a proof check after final cleanup: %s, %v", result.Verification, err)
	}

	// Stall the real worker at its object pin. The source lock must neither
	// serialize target refresh nor prevent status from reporting the scan.
	dir := filepath.Join(root, "objects", q.Token)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	pin, err := coldstore.LockGeneration(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer pin.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	_, releaseSource, err := s.lockMigrationSource(ctx, q.Name)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseSource()
	done := make(chan struct{})
	go func() { defer close(done); s.runMigrationVerification(ctx) }()
	defer func() { cancel(); <-done }()
	for {
		if _, ok := s.verification.running.Load(target); ok {
			break
		}
		if ctx.Err() != nil {
			t.Fatal("worker did not start target verification")
		}
		time.Sleep(time.Millisecond)
	}
	res, err = s.verifyGeneration(ctx, q)
	if err != nil || !strings.Contains(res.Verification, "running=true") || !strings.Contains(res.Verification, "due=") {
		t.Fatalf("running status unavailable: %s, %v", res.Verification, err)
	}
	check := q
	check.Action = "index-check"
	if _, err := s.verifyGeneration(ctx, check); err == nil || !strings.Contains(err.Error(), "busy") || ctx.Err() != nil {
		t.Fatalf("admission waited behind the scan: %v", err)
	}
	for _, field := range []string{"binding", "peer", "login", "instance"} {
		bad := q
		switch field {
		case "binding":
			bad.Binding = ""
		case "peer":
			bad.ReceiverPeer, bad.ReceiverAdmin = "other", true
		case "login":
			bad.ReceiverLogin = "other"
		case "instance":
			bad.InstanceID = uuid.NewString()
		}
		if _, err := s.verifyGeneration(ctx, bad); err == nil || !strings.Contains(err.Error(), "receipt mismatch") {
			t.Errorf("running verification did not check %s: %v", field, err)
		}
	}
	short, stop := context.WithTimeout(ctx, 25*time.Millisecond)
	defer stop()
	if _, err := s.verifyGeneration(short, refresh); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("refresh bypassed generation lock: %v", err)
	}
}
