package vmrunner

import (
	"context"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"
)

func haBootRequest(t *testing.T) StartRequest {
	r := receiptRequest(t)
	r.Kind, r.InstanceID = "vm", uuid.NewString()
	r.HAResource, r.HAGeneration = uuid.NewString(), 1
	r.Volumes = []string{"data"}
	return r
}

func TestHABootEndpoint(t *testing.T) {
	r := haBootRequest(t)
	old := receiptHTTPClient(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/vm/start-ha-v1" {
			t.Errorf("HA start downgraded to %s", req.URL.Path)
		}
		http.NotFound(w, req)
	}))
	if err := r.Validate(); err != nil {
		t.Fatal(err)
	}
	if _, err := old.StartInstanceVM(t.Context(), r); err == nil {
		t.Fatal("old runner accepted HA start")
	}
	s, _, _ := newRunnerShutdownTestServer(t)
	c := receiptHTTPClient(t, s.Handler())
	if err := c.post(t.Context(), "/vm/start-root-lv-v1", r, nil); err == nil || !strings.Contains(err.Error(), "HA binding") {
		t.Fatalf("HA request on local endpoint: %v", err)
	}
	if err := c.post(t.Context(), haStartEndpoint, receiptRequest(t), nil); err == nil || !strings.Contains(err.Error(), "HA binding") {
		t.Fatalf("local request on HA endpoint: %v", err)
	}
	for _, mutate := range []func(*StartRequest){
		func(r *StartRequest) { r.HAResource = "" }, func(r *StartRequest) { r.HAGeneration = 0 },
		func(r *StartRequest) { r.RequestID = "" }, func(r *StartRequest) { r.DiscardState = true },
		func(r *StartRequest) {
			r.RootFS = &BlockVolume{Storage: "thin", Token: uuid.NewString(), SizeBytes: 4096, FS: "ext4"}
		},
	} {
		bad := haBootRequest(t)
		mutate(&bad)
		if bad.Validate() == nil {
			t.Fatal("unsafe HA request accepted")
		}
	}
}

func TestHABootDriveOrder(t *testing.T) {
	r := haBootRequest(t)
	q := HARequest{Disks: []HADisk{{ID: RootClaimID(r.InstanceID)}, {ID: "archive"}, {ID: "data", Attached: true}}}
	q.Set.Source, q.Set.Sizes = 1, []int64{1024, 2048, 4096}
	q.Set.Nodes[1].Minors = []int{900, 32, 21}
	drives, err := haBootDrives(r, q)
	if err != nil || len(drives) != 2 || drives[0].Rdev != unix.Mkdev(147, 900) || drives[1].Rdev != unix.Mkdev(147, 21) || drives[1].Block.SizeBytes != 4096 {
		t.Fatalf("unexpected DRBD mapping: %v, %v", drives, err)
	}
	s := &Server{}
	r.haPins = drives
	if _, err := s.blockDrives(r); err == nil {
		t.Fatal("unpinned HA drives fell back to local disks")
	}
	f, err := os.CreateTemp(t.TempDir(), "not-drbd")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := drives[0].inspectDRBD(int(f.Fd())); err == nil {
		t.Fatal("accepted regular file as DRBD drive")
	}
	for _, ids := range [][]string{nil, {"archive"}, {"archive", "data"}, {"data", "extra"}} {
		bad := r
		bad.Volumes = ids
		if _, err := haBootDrives(bad, q); err == nil {
			t.Fatalf("accepted wrong attached disks %v", ids)
		}
	}
	q.Set.Nodes[1].Minors[2] = 900
	if _, err := haBootDrives(r, q); err == nil {
		t.Fatal("accepted reused root minor")
	}
}

func TestHABootRequiresFenceAndOwnership(t *testing.T) {
	s, _, _ := newRunnerShutdownTestServer(t)
	s.start = func(context.Context, StartRequest) (StartResponse, error) {
		t.Error("unverified HA start reached launch")
		return StartResponse{}, nil
	}
	r := haBootRequest(t)
	c := receiptHTTPClient(t, s.Handler())
	if _, err := c.StartInstanceVM(t.Context(), r); err == nil || !strings.Contains(err.Error(), "HA start fence") {
		t.Fatalf("missing fence: %v", err)
	}
	if err := s.installHAStartFence(t.Context(), haStartFence{r.Name, r.InstanceID, r.HAResource, uuid.NewString()}); err != nil {
		t.Fatal(err)
	}
	if resp, err := c.StartInstanceVM(t.Context(), r); err != nil || resp.Outcome != StartAbsent {
		t.Fatalf("fence without ownership: %+v, %v", resp, err)
	}
	r.RequestID = uuid.NewString()
	if err := os.MkdirAll(s.ramStateDir(r.Name), 0700); err != nil {
		t.Fatal(err)
	}
	if resp, err := c.StartInstanceVM(t.Context(), r); err != nil || resp.Outcome != StartAbsent || !strings.Contains(resp.Reason, "RAM state") {
		t.Fatalf("RAM state not rejected: %+v, %v", resp, err)
	}
}

func TestHABootRejectsRAMStopsAfterRestart(t *testing.T) {
	s, _, _ := newRunnerShutdownTestServer(t)
	r := haBootRequest(t)
	unlock, err := s.lockName(r.Name)
	if err != nil {
		t.Fatal(err)
	}
	err = s.writeReceipt(startReceipt{StartResultRequest: resultRequest(r), HAResource: r.HAResource, State: "accepted", Digest: receiptKey("start")})
	unlock()
	if err != nil {
		t.Fatal(err)
	}
	s = NewServer(s.log, s.config)
	for _, stop := range []StopRequest{{SaveState: true}, {CacheState: true}, {CacheStopID: uuid.NewString()}} {
		stop.Name, stop.InstanceID, stop.RequestID, stop.HostBootID = r.Name, r.InstanceID, r.RequestID, r.HostBootID
		if err := s.receiptStop(t.Context(), stop); err == nil || !strings.Contains(err.Error(), "disk-only") {
			t.Fatalf("expected HA stop refusal: %v", err)
		}
	}
}
