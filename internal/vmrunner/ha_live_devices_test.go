package vmrunner

import (
	"os"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestLiveHADevicesExactOpens(t *testing.T) {
	req := haBootRequest(t)
	q := HARequest{Disks: []HADisk{{ID: RootClaimID(req.InstanceID)}, {ID: "offline"}, {ID: "data", Attached: true}}}
	q.Set.Sizes = []int64{4096, 4096, 4096}
	q.Set.Nodes[0].Minors = []int{7, 8, 9}
	drives, err := haBootDrives(req, q)
	if err != nil {
		t.Fatal(err)
	}
	detached := unix.Mkdev(drbdMajor, 8)
	devices := map[uint64]bool{drives[0].Rdev: true, detached: true, drives[1].Rdev: true}
	r := startReceipt{StartResultRequest: StartResultRequest{InstanceID: req.InstanceID}, Volumes: req.Volumes, HADiskSeq: []uint64{52, 54}}
	root := liveHAOpen{st: unix.Stat_t{Dev: 1, Ino: 3, Rdev: drives[0].Rdev}, size: 4096, seq: 52, current: 52}
	data := liveHAOpen{st: unix.Stat_t{Dev: 1, Ino: 4, Rdev: drives[1].Rdev}, size: 4096, seq: 54, current: 54}
	jail := []unix.Stat_t{root.st, data.st}
	opens := []liveHAOpen{data, root}
	if err := matchLiveHAOpens(devices, r, drives, jail, opens); err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*liveHAOpen){
		"detached":         func(o *liveHAOpen) { o.st.Rdev = detached },
		"foreign":          func(o *liveHAOpen) { o.st.Rdev = unix.Mkdev(drbdMajor, 100) },
		"alias":            func(o *liveHAOpen) { o.st.Ino++ },
		"other filesystem": func(o *liveHAOpen) { o.st.Dev++ },
		"size":             func(o *liveHAOpen) { o.size *= 2 },
		"reused minor":     func(o *liveHAOpen) { o.current++ },
		"replacement disk": func(o *liveHAOpen) { o.seq++; o.current++ },
	} {
		bad := data
		mutate(&bad)
		if matchLiveHAOpens(devices, r, drives, jail, []liveHAOpen{bad, root}) == nil {
			t.Errorf("accepted %s", name)
		}
	}
	for _, bad := range [][]liveHAOpen{{root}, {root, root}, {data, root, root}} {
		if matchLiveHAOpens(devices, r, drives, jail, bad) == nil {
			t.Error("accepted missing, duplicate or extra opens")
		}
	}
	if matchLiveHAOpens(devices, r, drives, []unix.Stat_t{data.st, root.st}, opens) == nil {
		t.Error("accepted swapped jail nodes")
	}
	for _, seq := range [][]uint64{nil, {52}, {52, 0}, {54, 52}, {52, 54, 56}} {
		r.HADiskSeq = seq
		if matchLiveHAOpens(devices, r, drives, jail, opens) == nil {
			t.Errorf("accepted launch sequences %v", seq)
		}
	}
}

func TestLiveHADevicesStalePID(t *testing.T) {
	ticks, err := processTicks(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	r := startReceipt{PID: os.Getpid(), Ticks: ticks + 1}
	if err := checkLiveHADevices(nil, r, nil); err == nil || !strings.Contains(err.Error(), "process identity changed") {
		t.Fatalf("expected stale process rejection, got %v", err)
	}
}
