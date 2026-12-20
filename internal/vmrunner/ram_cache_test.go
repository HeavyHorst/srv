package vmrunner

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"srv/internal/model"
)

func TestLiveStopActionMatrix(t *testing.T) {
	for _, tc := range []struct {
		save, cache, accepted bool
		phase                 cacheStopPhase
		want                  stopAction
	}{
		{false, false, false, cacheStopIdle, stopShutdown},
		{false, true, false, cacheStopIdle, stopShutdown}, // RAMCache alone cannot authorize capture.
		{false, false, true, cacheStopShutdown, stopShutdown},
		{true, false, false, cacheStopIdle, stopStrictCapture},
		{true, false, false, cacheStopFreezing, stopStrictCapture},
		{true, true, false, cacheStopIdle, stopFreezeAndCapture},
		{true, true, false, cacheStopFreezing, stopRecoverCapture},
		{true, true, false, cacheStopThaw, stopThawFallback},
		{true, true, true, cacheStopFreezing, stopWaitAcceptedExit},
	} {
		r := startReceipt{SaveState: tc.save, RAMCache: tc.cache, CacheStopAccepted: tc.accepted, CacheStopPhase: tc.phase}
		if got := r.liveStopAction(); got != tc.want {
			t.Errorf("%+v: got action %d", tc, got)
		}
	}
}

func FuzzStopRetries(f *testing.F) {
	for _, seed := range []string{"cfpcspp", "cftspcdsc", "capc", "pac", "spcc"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, steps string) {
		var r startReceipt
		want := model.StopShutdown
		for _, step := range steps[:min(len(steps), 64)] {
			switch step {
			case 'c', 's', 'p': // cache, strict or plain retry, assuming successful preflight
				next, err := r.retryIntent(model.RequestedStop(step == 's', step == 'c'))
				fallback := r.CacheStopPhase == cacheStopThaw || r.CacheStopPhase == cacheStopShutdown
				if (err != nil) != (fallback && step == 's') {
					t.Fatalf("%q: unexpected retry result %v for %+v", steps, err, r)
				}
				if step == 's' && !fallback {
					want = model.StopStrictSave
				} else if step == 'c' && want == model.StopShutdown && !r.CacheStopAccepted && r.CacheStopPhase == cacheStopIdle {
					want = model.StopCache
				}
				if next != want {
					t.Fatalf("%q: got intent %d, want %d", steps, next, want)
				}
				if err == nil {
					r.setStopIntent(next)
				}
			case 'f':
				if r.liveStopAction() == stopFreezeAndCapture {
					r.CacheStopPhase = cacheStopFreezing
				}
			case 't':
				if r.liveStopAction() == stopRecoverCapture {
					r.CacheStopPhase = cacheStopThaw
				}
			case 'd':
				if r.liveStopAction() == stopThawFallback {
					want = model.StopShutdown
					r.setStopIntent(model.StopShutdown)
					r.CacheStopPhase = cacheStopShutdown
				}
			case 'a':
				r.CacheStopAccepted = true
			default:
				continue
			}
			// Restart from the durable receipt after every step.
			data, err := json.Marshal(r)
			if err != nil {
				t.Fatal(err)
			}
			var restored startReceipt
			if err := json.Unmarshal(data, &restored); err != nil || restored.stopIntent() != want || restored.liveStopAction() != r.liveStopAction() {
				t.Fatalf("%q: restart changed action: %s, %v", steps, data, err)
			}
			r = restored
			if r.CacheStopPhase != cacheStopIdle && r.liveStopAction() == stopFreezeAndCapture {
				t.Fatalf("%q: repeated freeze", steps)
			}
		}
	})
}

// Real runner RPC, receipts, locks and process stop. The VMM is the subprocess
// fixture and the guest agent is a socket speaking the Orb vsock protocol.
type ramCacheFixture struct {
	t      *testing.T
	s      *Server
	c      *Client
	mu     sync.Mutex
	guests map[string][]string
	// Guests named here answer freeze with ok:false, like an old image.
	cannotFreeze map[string]bool
	lostThaw     bool
	vmEnv        []string
	exited       map[string]<-chan struct{}
}

func newRAMCacheFixture(t *testing.T, budget int64) *ramCacheFixture {
	t.Helper()
	s, _, _ := newRunnerShutdownTestServer(t)
	groups := ramTestCgroups(t)
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cfg := s.config
	cfg.JailerUID, cfg.JailerGID, cfg.RAMCacheBytes, cfg.FirecrackerBinary = os.Getuid(), os.Getgid(), budget, binary
	s = NewServer(nil, cfg)
	f := &ramCacheFixture{t: t, s: s, guests: map[string][]string{}, cannotFreeze: map[string]bool{}, exited: map[string]<-chan struct{}{}}
	s.start = func(_ context.Context, req StartRequest) (StartResponse, error) {
		jail, err := resolveJailerRuntimePaths(s.config.JailerBaseDir, binary, req.Name)
		if err != nil {
			return StartResponse{}, err
		}
		if err := os.MkdirAll(jail.RootDir, 0700); err != nil {
			return StartResponse{}, err
		}
		// Model the jail's pinned drive inodes without requiring mount privileges.
		if err := os.Link(filepath.Join(f.dir(req.Name), "disk", "rootfs.img"), filepath.Join(jail.RootDir, "drive-0")); err != nil {
			return StartResponse{}, err
		}
		for i, id := range req.Volumes {
			path := filepath.Join(f.dir(req.Name), "volumes", id, "data.img")
			if err := os.Link(path, filepath.Join(jail.RootDir, fmt.Sprintf("drive-%d", i+1))); err != nil {
				return StartResponse{}, err
			}
		}
		env := append([]string{"SRV_RECEIPT_RAM_STAGE=" + filepath.Join(jail.RootDir, "ram-save"),
			"SRV_RECEIPT_PAUSE_MARKER=" + filepath.Join(f.dir(req.Name), "vm-state")}, f.vmEnv...)
		pid, done := startReceiptSocketProcess(t, s.config, req.Name, env...)
		ramTestCgroup(t, groups, req.Name, pid)
		f.exited[req.Name] = done
		return StartResponse{PID: pid}, nil
	}
	f.c = receiptHTTPClient(t, s.Handler())
	return f
}

func (f *ramCacheFixture) dir(name string) string {
	return filepath.Join(f.s.config.InstancesDir, name)
}

// Replay through a fresh runner with only the original filesystem and VMM.
func (f *ramCacheFixture) restartRunner() {
	f.t.Helper()
	f.s = NewServer(nil, f.s.config)
	f.c = receiptHTTPClient(f.t, f.s.Handler())
}

func (f *ramCacheFixture) read(name, file string) string {
	b, err := os.ReadFile(filepath.Join(f.dir(name), file))
	if errors.Is(err, os.ErrNotExist) {
		return ""
	}
	if err != nil {
		f.t.Fatal(err)
	}
	return string(b)
}

func (f *ramCacheFixture) requests(name string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.guests[name])
}

func (f *ramCacheFixture) serveGuest(name string) {
	path := filepath.Join(f.dir(name), "orb.vsock")
	_ = os.Remove(path)
	l, err := net.Listen("unix", path)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			r := bufio.NewReader(c)
			_, _ = r.ReadString('\n')
			fmt.Fprint(c, "OK 1\n")
			line, _ := r.ReadString('\n')
			var req struct{ Action string }
			_ = json.Unmarshal([]byte(line), &req)
			f.mu.Lock()
			f.guests[name] = append(f.guests[name], req.Action)
			ok := req.Action != "freeze" || !f.cannotFreeze[name]
			lost := f.lostThaw && req.Action == "ping" && slices.Contains(f.guests[name], "freeze")
			f.mu.Unlock()
			if !lost {
				fmt.Fprintf(c, "{\"ok\":%t}\n", ok)
			}
			c.Close()
		}
	}()
}

func (f *ramCacheFixture) request(name string) StartRequest {
	q := receiptRequest(f.t)
	q.Name, q.InstanceID, q.RequestID = name, "instance-"+name, uuid.NewString()
	return q
}

func (f *ramCacheFixture) boot(name string, volumes ...string) StartRequest {
	f.t.Helper()
	q := f.request(name)
	if len(volumes) > 0 {
		q.Kind, q.Volumes = "vm", volumes
		for _, id := range volumes {
			dir := filepath.Join(f.dir(name), "volumes", id)
			if err := os.MkdirAll(dir, 0700); err != nil {
				f.t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "data.img"), []byte(id), 0600); err != nil {
				f.t.Fatal(err)
			}
		}
	}
	f.bootRequest(q)
	return q
}

func (f *ramCacheFixture) bootRequest(q StartRequest) {
	f.t.Helper()
	name := q.Name
	if err := os.MkdirAll(filepath.Join(f.dir(name), "disk"), 0700); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.dir(name), "disk", "rootfs.img"), []byte("original guest disk"), 0600); err != nil {
		f.t.Fatal(err)
	}
	resp, err := f.c.StartInstanceVM(context.Background(), q)
	if err != nil || resp.Outcome != StartRunning {
		f.t.Fatalf("start %s: %+v %v", name, resp, err)
	}
	f.serveGuest(name)
}

func (f *ramCacheFixture) stop(q StartRequest, mutate func(*StopRequest)) error {
	stop := StopRequest{Name: q.Name, InstanceID: q.InstanceID, RequestID: q.RequestID, HostBootID: q.HostBootID, CacheState: true}
	if mutate != nil {
		mutate(&stop)
	}
	return f.c.StopInstanceVM(context.Background(), stop)
}

func (f *ramCacheFixture) cached(name string) *ramState {
	f.t.Helper()
	state, err := f.s.readRAMState(name)
	if err != nil {
		f.t.Fatal(err)
	}
	return state
}

// A fallback is an ordinary completed stop: the guest ran again, shut down
// and wrote its disk, and nothing of the save attempt remains.
func (f *ramCacheFixture) mustBeDiskOnlyStop(q StartRequest) {
	f.t.Helper()
	<-f.exited[q.Name]
	if state := f.cached(q.Name); state != nil {
		f.t.Fatalf("fallback kept RAM: %+v", state)
	}
	jail, _ := resolveJailerRuntimePaths(f.s.config.JailerBaseDir, f.s.config.FirecrackerBinary, q.Name)
	if _, err := os.Stat(filepath.Join(jail.RootDir, "ram-save")); !os.IsNotExist(err) {
		f.t.Fatalf("fallback kept a partial image: %v", err)
	}
	if got := f.read(q.Name, "disk/rootfs.img"); got != "guest shutdown changed disk" {
		f.t.Fatalf("guest did not shut down cleanly: disk %q", got)
	}
	r, err := f.s.readReceipt(resultRequest(q))
	if err != nil || r == nil || r.State != "closed" || r.SaveState || r.RAMCache {
		f.t.Fatalf("receipt after fallback: %+v %v", r, err)
	}
	// The next start boots the disk without --discard-state.
	next := q
	next.RequestID = uuid.NewString()
	if resume, err := f.s.checkRAMState(context.Background(), next); resume != nil || err != nil {
		f.t.Fatalf("start after fallback: %+v %v", resume, err)
	}
}

func TestCacheStopSavesEvictableRAMOfAFrozenGuest(t *testing.T) {
	f := newRAMCacheFixture(t, 64*miBBytes)
	q := f.boot("demo")
	stopID := uuid.NewString()
	bound := func(r *StopRequest) { r.CacheStopID = stopID }
	if err := f.stop(q, bound); err != nil {
		t.Fatal(err)
	}
	if err := f.stop(q, bound); err != nil {
		t.Fatal("RAM capture did not prove the original stop:", err)
	}
	<-f.exited["demo"]
	state := f.cached("demo")
	if state == nil || !state.Cache || state.SavedAt.IsZero() {
		t.Fatalf("cache entry: %+v", state)
	}
	if got := f.requests("demo"); !slices.Equal(got, []string{"ping", "freeze"}) {
		t.Fatalf("guest requests %v: the disk must freeze once and stay frozen", got)
	}
	if got := f.read("demo", "vm-state"); got != "Paused" {
		t.Fatalf("VM state %q", got)
	}
	if got := f.read("demo", "disk/rootfs.img"); got != "original guest disk" {
		t.Fatalf("cache stop ran guest shutdown: %q", got)
	}
	next := q
	next.RequestID = uuid.NewString()
	if resume, err := f.s.checkRAMState(context.Background(), next); resume == nil || err != nil {
		t.Fatalf("cached RAM does not resume: %+v %v", resume, err)
	}
}

func TestCacheStopWithoutCacheIsAPlainStop(t *testing.T) {
	f := newRAMCacheFixture(t, 0)
	q := f.boot("demo")
	if err := f.stop(q, nil); err != nil {
		t.Fatal(err)
	}
	f.mustBeDiskOnlyStop(q)
	if got := f.requests("demo"); len(got) != 0 || f.read("demo", "vm-state") != "" {
		t.Fatalf("disabled cache touched the guest: %v", got)
	}
}

func TestStrictAndCacheStopAreExclusive(t *testing.T) {
	f := newRAMCacheFixture(t, 64*miBBytes)
	q := f.boot("demo")
	if err := f.stop(q, func(s *StopRequest) { s.SaveState = true }); err == nil {
		t.Fatal("ambiguous stop accepted")
	}
}

func TestRAMCacheEvictsLeastRecentlySavedFirst(t *testing.T) {
	// The fixture saves 35 bytes for a 1 MiB guest: room for two, not three.
	f := newRAMCacheFixture(t, miBBytes+2*35)
	requests := map[string]StartRequest{}
	for _, name := range []string{"first", "second", "third"} {
		requests[name] = f.boot(name)
		if err := f.stop(requests[name], nil); err != nil {
			t.Fatal(name, err)
		}
		<-f.exited[name]
	}
	if f.cached("first") != nil || f.cached("second") == nil || f.cached("third") == nil {
		t.Fatalf("cache after third save: first=%v second=%v third=%v", f.cached("first"), f.cached("second"), f.cached("third"))
	}
	// The evicted guest boots from its untouched disk, with no operator step.
	next := requests["first"]
	next.RequestID = uuid.NewString()
	if resume, err := f.s.checkRAMState(context.Background(), next); resume != nil || err != nil {
		t.Fatalf("start after eviction: %+v %v", resume, err)
	}
	if got := f.read("first", "disk/rootfs.img"); got != "original guest disk" {
		t.Fatalf("eviction changed the disk: %q", got)
	}
}

// An eviction interrupted by a crash leaves a renamed, half-deleted image.
// The next start removes it and boots from disk.
func TestStartCleansUpAnInterruptedEviction(t *testing.T) {
	f := newRAMCacheFixture(t, 64*miBBytes)
	q := f.boot("demo")
	if err := f.stop(q, nil); err != nil {
		t.Fatal(err)
	}
	<-f.exited["demo"]
	leftover := filepath.Join(f.dir("demo"), ".ram-state-discarded")
	if err := os.Rename(f.s.ramStateDir("demo"), leftover); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(leftover, "state.json")); err != nil {
		t.Fatal(err)
	}
	next := q
	next.RequestID = uuid.NewString()
	if resume, err := f.s.checkRAMState(context.Background(), next); resume != nil || err != nil {
		t.Fatalf("start after interrupted eviction: %+v %v", resume, err)
	}
	if _, err := os.Stat(leftover); !os.IsNotExist(err) {
		t.Fatalf("start kept the half-deleted image: %v", err)
	}
}

func TestCacheStopFallsBackToDiskOnlyStop(t *testing.T) {
	for _, mode := range []string{"no-room", "guest-too-large", "freeze-failure", "snapshot-failure"} {
		t.Run(mode, func(t *testing.T) {
			budget := int64(miBBytes + 35)
			if mode == "guest-too-large" {
				budget = miBBytes - 1
			}
			f := newRAMCacheFixture(t, budget)
			wantGuest := []string{"ping", "freeze", "ping"}
			wantState := "Resumed"
			switch mode {
			case "no-room":
				// The only older entry belongs to a VM that is busy right now.
				other := f.boot("other")
				if err := f.stop(other, nil); err != nil {
					t.Fatal(err)
				}
				unlock, err := f.s.lockName("other")
				if err != nil {
					t.Fatal(err)
				}
				defer unlock()
			case "guest-too-large":
				wantGuest, wantState = nil, ""
			case "freeze-failure":
				f.cannotFreeze["demo"] = true
			case "snapshot-failure":
				f.vmEnv = []string{"SRV_RECEIPT_SNAPSHOT_FAIL=1"}
			}
			q := f.boot("demo")
			if err := f.stop(q, nil); err != nil {
				t.Fatal("best-effort stop failed:", err)
			}
			f.mustBeDiskOnlyStop(q)
			if got := f.requests("demo"); !slices.Equal(got, wantGuest) {
				t.Fatalf("guest requests %v, want %v", got, wantGuest)
			}
			if got := f.read("demo", "vm-state"); got != wantState {
				t.Fatalf("VM state %q before shutdown", got)
			}
			if mode == "no-room" && f.cached("other") == nil {
				t.Fatal("a busy entry was evicted")
			}
		})
	}
}

func TestCacheStopRestartDuringCapture(t *testing.T) {
	for _, point := range []string{"before-publication", "after-publication", "strict-thaw"} {
		t.Run(point, func(t *testing.T) {
			f := newRAMCacheFixture(t, 64*miBBytes)
			q := f.boot("demo")
			r, err := f.s.readReceipt(resultRequest(q))
			if err != nil || r == nil {
				t.Fatal(r, err)
			}
			r.SaveState, r.RAMCache = true, true
			if point == "before-publication" {
				r.CacheStopPhase = "freezing"
				if err := f.s.writeReceipt(*r); err != nil {
					t.Fatal(err)
				}
			} else {
				// Publish the real fixture snapshot but leave the paused VMM alive.
				if err := f.s.saveRAMState(context.Background(), r, stopFreezeAndCapture); err != nil {
					t.Fatal(err)
				}
				if point == "strict-thaw" {
					r.RAMCache, r.CacheStopPhase = false, "thaw"
					if err := f.s.writeReceipt(*r); err != nil {
						t.Fatal(err)
					}
				}
			}
			f.restartRunner()
			err = f.stop(q, nil)
			wantState := "closed"
			if point == "strict-thaw" {
				if err == nil {
					t.Fatal("strict save fell back to disk-only stop")
				}
				wantState = "started"
				select {
				case <-f.exited[q.Name]:
					t.Fatal("strict save rejection terminated its VMM")
				default:
				}
			} else if err != nil {
				t.Fatal(err)
			} else {
				select {
				case <-f.exited[q.Name]:
				case <-time.After(5 * time.Second):
					t.Fatal("successful stop left the original VMM running")
				}
			}
			if got, err := f.s.readReceipt(resultRequest(q)); err != nil || got == nil || got.State != wantState {
				t.Fatalf("expected original receipt %s after replay, got %+v, %v", wantState, got, err)
			}
			if point == "before-publication" {
				f.mustBeDiskOnlyStop(q)
				if got := f.requests(q.Name); !slices.Equal(got, []string{"ping"}) {
					t.Fatalf("expected thaw confirmation without refreeze, got %v", got)
				}
			} else if f.cached(q.Name) == nil || f.read(q.Name, "vm-state") != "Paused" || f.read(q.Name, "disk/rootfs.img") != "original guest disk" || !slices.Equal(f.requests(q.Name), []string{"ping", "freeze"}) {
				t.Fatal("replay discarded the published image or resumed its VM")
			}
		})
	}
}

func TestCacheStopRetriesUnconfirmedThawBeforeShutdown(t *testing.T) {
	f := newRAMCacheFixture(t, 64*miBBytes)
	f.vmEnv = []string{"SRV_RECEIPT_SNAPSHOT_FAIL=1"}
	f.lostThaw = true
	q := f.boot("demo")
	if err := f.stop(q, nil); err == nil || !strings.Contains(err.Error(), "thaw") {
		t.Fatalf("stop with lost thaw reply: %v", err)
	}
	if got := f.read(q.Name, "disk/rootfs.img"); got != "original guest disk" {
		t.Fatalf("shutdown ran before thaw was confirmed: %q", got)
	}
	select {
	case <-f.exited[q.Name]:
		t.Fatal("guest exited before thaw was confirmed")
	default:
	}
	f.mu.Lock()
	f.lostThaw = false
	f.mu.Unlock()
	f.restartRunner()
	// A plain stop retry must recover the recorded fallback, not skip thaw.
	if err := f.stop(q, func(req *StopRequest) { req.CacheState = false }); err != nil {
		t.Fatal(err)
	}
	f.mustBeDiskOnlyStop(q)
	if requests := f.requests(q.Name); !slices.Equal(requests, []string{"ping", "freeze", "ping", "ping"}) {
		t.Fatalf("retry did not confirm thaw without re-freezing: %v", requests)
	}
}

func TestCacheStopRetriesRejectedShutdownWithoutRefreezing(t *testing.T) {
	f := newRAMCacheFixture(t, 64*miBBytes)
	marker := filepath.Join(t.TempDir(), "reject-shutdown")
	if err := os.WriteFile(marker, nil, 0600); err != nil {
		t.Fatal(err)
	}
	f.vmEnv = []string{"SRV_RECEIPT_SNAPSHOT_FAIL=1", "SRV_RECEIPT_REJECT_SHUTDOWN_FILE=" + marker}
	q := f.boot("demo")
	stopID := uuid.NewString()
	bound := func(r *StopRequest) { r.CacheStopID = stopID }
	if err := f.stop(q, bound); err == nil || !strings.Contains(err.Error(), "shutdown rejected") {
		t.Fatalf("stop with rejected shutdown: %v", err)
	}
	select {
	case <-f.exited[q.Name]:
		t.Fatal("runner killed the guest after shutdown was rejected")
	default:
	}
	if got := f.read(q.Name, "disk/rootfs.img"); got != "original guest disk" {
		t.Fatalf("rejected shutdown changed the disk: %q", got)
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	f.restartRunner()
	if err := f.stop(q, bound); err != nil {
		t.Fatal(err)
	}
	f.mustBeDiskOnlyStop(q)
	if err := f.stop(q, bound); err != nil {
		t.Fatal("lost reply could not recover the original stop:", err)
	}
	if err := f.stop(q, func(r *StopRequest) { r.CacheStopID = uuid.NewString() }); err == nil {
		t.Fatal("one stop proved a different stop against the same start")
	}
	if got := f.requests(q.Name); !slices.Equal(got, []string{"ping", "freeze", "ping"}) {
		t.Fatalf("shutdown retry repeated freeze or thaw: %v", got)
	}
}

func TestBoundCacheStopRejectsIndependentExit(t *testing.T) {
	f := newRAMCacheFixture(t, 64*miBBytes)
	marker := filepath.Join(t.TempDir(), "reject-shutdown")
	if err := os.WriteFile(marker, nil, 0600); err != nil {
		t.Fatal(err)
	}
	f.vmEnv = []string{"SRV_RECEIPT_SNAPSHOT_FAIL=1", "SRV_RECEIPT_REJECT_SHUTDOWN_FILE=" + marker}
	q := f.boot("demo")
	stopID := uuid.NewString()
	bound := func(r *StopRequest) { r.CacheStopID = stopID }
	if err := f.stop(q, bound); err == nil || !strings.Contains(err.Error(), "shutdown rejected") {
		t.Fatalf("rejected disk-only shutdown: %v", err)
	}
	if err := f.stop(q, func(r *StopRequest) { r.CacheState = false }); err == nil || !strings.Contains(err.Error(), "owns this runtime") {
		t.Fatalf("unbound stop bypassed the original stop: %v", err)
	}
	start, err := f.c.ResolveInstanceStart(context.Background(), resultRequest(q))
	if err != nil || start.Outcome != StartRunning || start.PID <= 0 {
		t.Fatalf("guest did not survive rejected shutdown: %+v, %v", start, err)
	}
	process, err := os.FindProcess(start.PID)
	if err != nil {
		t.Fatal(err)
	}
	if err := process.Kill(); err != nil {
		t.Fatal(err)
	}
	<-f.exited[q.Name]
	f.restartRunner()
	if err := f.stop(q, bound); err == nil || !strings.Contains(err.Error(), "without proof") {
		t.Fatalf("restart mistook independent exit for an accepted stop: %v", err)
	}
	start, err = f.c.ResolveInstanceStart(context.Background(), resultRequest(q))
	if err != nil || start.Outcome != StartAbsent {
		t.Fatalf("start receipt did not observe independent exit: %+v, %v", start, err)
	}
	if err := f.stop(q, bound); err == nil || !strings.Contains(err.Error(), "without proof") {
		t.Fatalf("a closed start receipt proved the rejected stop: %v", err)
	}
	if got := f.requests(q.Name); !slices.Equal(got, []string{"ping", "freeze", "ping"}) {
		t.Fatalf("guest actions after independent exit: %v", got)
	}
}

func TestBoundCacheStopRetriesAcknowledgedShutdownWithoutExit(t *testing.T) {
	f := newRAMCacheFixture(t, 0)
	marker := filepath.Join(t.TempDir(), "ack-without-exit")
	if err := os.WriteFile(marker, nil, 0600); err != nil {
		t.Fatal(err)
	}
	f.vmEnv = []string{"SRV_RECEIPT_ACK_WITHOUT_EXIT_FILE=" + marker}
	oldExitTimeout := acceptedShutdownExitTimeout
	acceptedShutdownExitTimeout = gracefulStopTimeout / 10
	t.Cleanup(func() { acceptedShutdownExitTimeout = oldExitTimeout })
	q := f.boot("demo")
	stopID := uuid.NewString()
	bound := func(r *StopRequest) { r.CacheStopID = stopID }
	if err := f.stop(q, bound); err == nil || !strings.Contains(err.Error(), errProcessExitTimeout.Error()) {
		t.Fatalf("acknowledgement without exit must time out: %v", err)
	}
	start, err := f.c.ResolveInstanceStart(context.Background(), resultRequest(q))
	if err != nil || start.Outcome != StartRunning {
		t.Fatalf("runner must not force-kill after the timeout: %+v, %v", start, err)
	}
	f.restartRunner()
	// Only the deliberately stuck first attempt needs a short deadline.
	// The race runtime itself waits one second before the helper exits.
	acceptedShutdownExitTimeout = oldExitTimeout
	if err := f.stop(q, bound); err != nil {
		t.Fatal("retry did not reissue shutdown to the live VM:", err)
	}
	f.mustBeDiskOnlyStop(q)
}

func TestBoundCacheStopWaitsForSlowGuestShutdown(t *testing.T) {
	f := newRAMCacheFixture(t, 64*miBBytes)
	exitDelay := gracefulStopTimeout + 2*time.Second
	f.vmEnv = []string{"SRV_RECEIPT_SNAPSHOT_FAIL=1", "SRV_RECEIPT_SHUTDOWN_EXIT_DELAY=" + exitDelay.String()}
	q := f.boot("demo")
	stopID := uuid.NewString()
	if err := f.stop(q, func(r *StopRequest) { r.CacheStopID = stopID }); err != nil {
		t.Fatalf("guest exiting %s after an accepted shutdown left the stop unfinished: %v", exitDelay, err)
	}
	f.mustBeDiskOnlyStop(q)
}

func TestCacheFallbackHonorsVMShutdownTimeout(t *testing.T) {
	old := acceptedShutdownExitTimeout
	acceptedShutdownExitTimeout = time.Second
	t.Cleanup(func() { acceptedShutdownExitTimeout = old })
	f := newRAMCacheFixture(t, 64*miBBytes)
	f.vmEnv = []string{"SRV_RECEIPT_SNAPSHOT_FAIL=1", "SRV_RECEIPT_SHUTDOWN_EXIT_DELAY=2s"}
	q := f.request("demo")
	q.Kind, q.ShutdownTimeoutSeconds = "vm", 120
	f.bootRequest(q)
	if err := f.stop(q, nil); err != nil {
		t.Fatalf("cache fallback ignored the VM shutdown timeout: %v", err)
	}
	f.mustBeDiskOnlyStop(q)
}

func TestBoundCacheStopRecoveryAfterAcceptedShutdown(t *testing.T) {
	for _, reboot := range []bool{false, true} {
		t.Run(fmt.Sprintf("host-reboot=%v", reboot), func(t *testing.T) {
			f := newRAMCacheFixture(t, 64*miBBytes)
			f.vmEnv = []string{"SRV_RECEIPT_SNAPSHOT_FAIL=1"}
			q := f.boot("demo")
			stopID := uuid.NewString()
			bound := func(r *StopRequest) { r.CacheStopID = stopID }
			root, err := f.s.delegatedCgroupRoot()
			if err != nil {
				t.Fatal(err)
			}
			serviceCgroup := cgroupPathOnHost(root)
			cgroup := filepath.Join(firecrackerVMRootCgroupName, q.Name)
			// Prevent rmdir after the shutdown action and PID exit.
			if err := os.WriteFile(filepath.Join(serviceCgroup, cgroup, "busy"), nil, 0600); err != nil {
				t.Fatal(err)
			}
			if err := f.stop(q, bound); err == nil || !strings.Contains(err.Error(), "cleanup firecracker cgroup") {
				t.Fatalf("expected failure after guest exit: %v", err)
			}
			<-f.exited[q.Name]
			if err := os.RemoveAll(filepath.Join(serviceCgroup, cgroup)); err != nil {
				t.Fatal(err)
			}
			if reboot {
				// Emulate a runner loading the same open receipt on a different
				// host boot, where PID absence does not prove the earlier exit.
				r, err := f.s.readReceipt(resultRequest(q))
				if err != nil || r == nil {
					t.Fatalf("read original stop receipt: %+v %v", r, err)
				}
				q.HostBootID = uuid.NewString()
				r.HostBootID = q.HostBootID
				if err := f.s.writeReceipt(*r); err != nil {
					t.Fatal(err)
				}
			}
			f.restartRunner()
			err = f.stop(q, bound)
			if reboot && (err == nil || !strings.Contains(err.Error(), "without proof")) || !reboot && err != nil {
				t.Fatalf("recover stop with reboot=%v: %v", reboot, err)
			}
			if got := f.requests(q.Name); !slices.Equal(got, []string{"ping", "freeze", "ping"}) {
				t.Fatalf("guest actions after accepted exit: %v", got)
			}
		})
	}
}

// What the fixture VMM writes as one image.
const fixtureImageBytes = 37

// Admission deletes other VMs' images, so a save that cannot succeed must be
// refused before it.
func TestFailedCacheStopEvictsNothing(t *testing.T) {
	for _, mode := range []string{"old-guest-agent", "no-guest-agent", "snapshot-format-unknown", "disk-full", "pool-full"} {
		t.Run(mode, func(t *testing.T) {
			f := newRAMCacheFixture(t, miBBytes+35)
			other := f.boot("other")
			if err := f.stop(other, nil); err != nil {
				t.Fatal(err)
			}
			<-f.exited["other"]
			if f.cached("other") == nil {
				t.Fatal("no image to evict")
			}
			q := f.boot("demo")
			switch mode {
			case "old-guest-agent":
				f.cannotFreeze["demo"] = true
			case "no-guest-agent":
				if err := os.Remove(filepath.Join(f.dir("demo"), "orb.vsock")); err != nil {
					t.Fatal(err)
				}
			case "snapshot-format-unknown":
				t.Setenv("SRV_RAM_QUERY_FAIL", "1")
			case "pool-full":
				f.poolGuest(q.Name)
			case "disk-full":
				// Evicting the other image would not free enough either.
				f.s.diskFree = func(string) (int64, error) { return miBBytes + ramStateHeadroom - fixtureImageBytes - 1, nil }
			}
			if err := f.stop(q, nil); err != nil {
				t.Fatal("best-effort stop failed:", err)
			}
			f.mustBeDiskOnlyStop(q)
			if f.cached("other") == nil {
				t.Fatal("a cache stop that saved nothing evicted another VM's RAM")
			}
		})
	}
}

// Evicted images free the disk space their replacement needs.
func TestRAMCacheCountsEvictedSpaceAsFree(t *testing.T) {
	f := newRAMCacheFixture(t, miBBytes+35)
	f.s.diskFree = func(string) (int64, error) { return miBBytes + ramStateHeadroom - fixtureImageBytes, nil }
	other := f.boot("other")
	if err := f.stop(other, nil); err == nil {
		<-f.exited["other"]
	} else {
		t.Fatal(err)
	}
	if f.cached("other") != nil {
		t.Fatal("an image was cached without disk headroom")
	}
	f.s.diskFree = func(string) (int64, error) { return 1 << 40, nil }
	other = f.boot("other")
	if err := f.stop(other, nil); err != nil {
		t.Fatal(err)
	}
	<-f.exited["other"]
	f.s.diskFree = func(string) (int64, error) { return miBBytes + ramStateHeadroom - fixtureImageBytes, nil }
	q := f.boot("demo")
	if err := f.stop(q, nil); err != nil {
		t.Fatal(err)
	}
	<-f.exited["demo"]
	if f.cached("demo") == nil || f.cached("other") != nil {
		t.Fatalf("cache after eviction for space: demo=%v other=%v", f.cached("demo"), f.cached("other"))
	}
}

// Writing guest RAM takes minutes. A second cache stop must not wait for it,
// and must count the image being written against the host limit.
func TestCacheStopDoesNotWaitForAnotherSave(t *testing.T) {
	// Room for the RAM of one guest, or for one saved image and nothing else.
	f := newRAMCacheFixture(t, miBBytes+fixtureImageBytes-1)
	hold := filepath.Join(t.TempDir(), "hold")
	if err := os.WriteFile(hold, nil, 0600); err != nil {
		t.Fatal(err)
	}
	f.vmEnv = []string{"SRV_RECEIPT_SNAPSHOT_HOLD=" + hold}
	slow := f.boot("slow")
	f.vmEnv = nil
	fast := f.boot("fast")
	slowDone, fastDone := make(chan error, 1), make(chan error, 1)
	go func() { slowDone <- f.stop(slow, nil) }()
	for deadline := time.Now().Add(10 * time.Second); f.read("slow", "vm-state") != "Paused"; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the first save never paused its VM")
		}
	}
	go func() { fastDone <- f.stop(fast, nil) }()
	select {
	case err := <-fastDone:
		if err != nil {
			t.Fatal("best-effort stop failed:", err)
		}
	case err := <-slowDone:
		t.Fatal("the held save finished:", err)
	case <-time.After(10 * time.Second):
		t.Fatal("a cache stop waited for another VM's save")
	}
	// The cache holds one image, and that one is still being written.
	f.mustBeDiskOnlyStop(fast)
	if err := os.Remove(hold); err != nil {
		t.Fatal(err)
	}
	if err := <-slowDone; err != nil {
		t.Fatal(err)
	}
	<-f.exited["slow"]
	if f.cached("slow") == nil {
		t.Fatal("the first save was not cached")
	}
	// Once written, the image is an ordinary entry that the next save evicts.
	third := f.boot("third")
	if err := f.stop(third, nil); err != nil {
		t.Fatal(err)
	}
	<-f.exited["third"]
	if f.cached("third") == nil || f.cached("slow") != nil {
		t.Fatalf("cache after a third save: third=%v slow=%v", f.cached("third"), f.cached("slow"))
	}
}

func TestCachedRAMNeverBlocksAStart(t *testing.T) {
	for _, mode := range []string{"changed-disk", "changed-config"} {
		t.Run(mode, func(t *testing.T) {
			for _, strict := range []bool{false, true} {
				f := newRAMCacheFixture(t, 64*miBBytes)
				q := f.boot("demo")
				if err := f.stop(q, func(s *StopRequest) { s.SaveState, s.CacheState = strict, !strict }); err != nil {
					t.Fatal(err)
				}
				<-f.exited["demo"]
				next := q
				next.RequestID = uuid.NewString()
				if mode == "changed-config" {
					next.MemoryMiB++
				} else if err := os.WriteFile(filepath.Join(f.dir("demo"), "disk", "rootfs.img"), []byte("different disk"), 0600); err != nil {
					t.Fatal(err)
				}
				resume, err := f.s.checkRAMState(context.Background(), next)
				if strict {
					if err == nil || !strings.Contains(err.Error(), "--discard-state") || f.cached("demo") == nil {
						t.Fatalf("explicit save was dropped silently: %v", err)
					}
					continue
				}
				if resume != nil || err != nil || f.cached("demo") != nil {
					t.Fatalf("unusable cache entry: resume=%v err=%v", resume, err)
				}
			}
		})
	}
}

func TestExplicitSaveMakesAnInterruptedCacheStopStrict(t *testing.T) {
	f := newRAMCacheFixture(t, 64*miBBytes)
	f.cannotFreeze["demo"] = true
	q := f.boot("demo")
	// A cache stop recorded its intent, then the runner died before saving.
	r, err := f.s.readReceipt(resultRequest(q))
	if err != nil || r == nil {
		t.Fatal(r, err)
	}
	r.SaveState, r.RAMCache = true, true
	if err := f.s.writeReceipt(*r); err != nil {
		t.Fatal(err)
	}
	if err := f.stop(q, func(s *StopRequest) { s.SaveState, s.CacheState = true, false }); err != nil {
		t.Fatal(err)
	}
	<-f.exited["demo"]
	state := f.cached("demo")
	if state == nil || state.Cache {
		t.Fatalf("explicit save stored an evictable image: %+v", state)
	}
	if got := f.requests("demo"); len(got) != 0 {
		t.Fatalf("explicit save used the cache path: %v", got)
	}
}

func TestExplicitSaveAfterClosedCacheStop(t *testing.T) {
	f := newRAMCacheFixture(t, 64*miBBytes)
	q := f.boot("demo")
	if err := f.stop(q, nil); err != nil {
		t.Fatal(err)
	}
	if !f.cached(q.Name).evictable() {
		t.Fatal("expected evictable RAM before strict retry")
	}
	if err := f.stop(q, func(s *StopRequest) { s.SaveState, s.CacheState = true, false }); err != nil {
		t.Fatal(err)
	}
	f.restartRunner()
	if state := f.cached(q.Name); state == nil || state.Cache || state.Attempt != resultRequest(q) {
		t.Fatalf("strict retry did not retain private RAM: %+v", state)
	}
}

// The runner died after a cache stop published its image and before it
// stopped the VM. An explicit save then keeps that image, and must own it.
func TestExplicitSaveKeepsAnImageACrashedCacheStopPublished(t *testing.T) {
	f := newRAMCacheFixture(t, miBBytes+35)
	q := f.boot("demo")
	r, err := f.s.readReceipt(resultRequest(q))
	if err != nil || r == nil {
		t.Fatal(r, err)
	}
	r.SaveState, r.RAMCache = true, true
	if err := f.s.writeReceipt(*r); err != nil {
		t.Fatal(err)
	}
	dir := f.s.ramStateDir("demo")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	disk, err := stampFile(filepath.Join(f.dir("demo"), "disk", "rootfs.img"))
	if err != nil {
		t.Fatal(err)
	}
	published := ramState{Attempt: r.StartResultRequest, Config: r.ResumeConfig, Disk: disk, Cache: true, SavedAt: time.Now().UTC()}
	for _, name := range []string{"memory", "vmstate"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("saved guest "+name), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := atomicColdJSON(filepath.Join(dir, "state.json"), published, 0600); err != nil {
		t.Fatal(err)
	}
	if err := f.stop(q, func(s *StopRequest) { s.SaveState, s.CacheState = true, false }); err != nil {
		t.Fatal(err)
	}
	<-f.exited["demo"]
	state := f.cached("demo")
	if state == nil || state.Cache {
		t.Fatalf("explicit save acknowledged an evictable image: %+v", state)
	}
	// Another Orb's cache stop needs the whole cache and may not take it.
	other := f.boot("other")
	if err := f.stop(other, nil); err != nil {
		t.Fatal(err)
	}
	<-f.exited["other"]
	if f.cached("demo") == nil {
		t.Fatal("a later cache stop evicted the explicit save")
	}
}

func TestColdDiskDiscardsCachedRAMButKeepsExplicitSaves(t *testing.T) {
	for _, cache := range []bool{true, false} {
		f := newColdFixture(t)
		want := f.contents()
		attempt := resultRequest(receiptRequest(t))
		attempt.InstanceID = f.q.InstanceID
		dir := f.s.ramStateDir("demo")
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := atomicColdJSON(filepath.Join(dir, "state.json"), ramState{Attempt: attempt, Config: "config", Cache: cache}, 0600); err != nil {
			t.Fatal(err)
		}
		_, err := f.call("offload")
		if !cache {
			if err == nil || !strings.Contains(err.Error(), "would invalidate saved RAM") {
				t.Fatalf("offload dropped an explicit save: %v", err)
			}
			if _, err := os.Stat(dir); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err != nil {
			t.Fatal("cached RAM blocked cold storage:", err)
		}
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("offload kept cached RAM: %v", err)
		}
		f.must("hydrate", "hot")
		if got := f.contents(); got != want {
			t.Fatalf("restored %q want %q", got, want)
		}
	}
}
