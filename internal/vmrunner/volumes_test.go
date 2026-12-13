package vmrunner

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDelegatedIOAccounting(t *testing.T) {
	dir := t.TempDir()
	for name, value := range map[string]string{"cgroup.controllers": "cpu memory io pids", "cgroup.subtree_control": "cpu memory pids"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := enableCgroupControllers(dir, "cpu", "memory", "pids"); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "cgroup.subtree_control")); err != nil || string(b) != "+io" {
		t.Fatalf("%q %v", b, err)
	}
}

func TestManagedDataDrives(t *testing.T) {
	q := receiptRequest(t)
	q.Kind = "vm"
	for _, ids := range [][]string{{"../disk"}, {"db_1"}, {"a", "a"}, {"z", "a"}, {"a", "b", "c", "d", "e", "f", "g", "h", "i"}} {
		q.Volumes = ids
		if err := q.Validate(); err == nil {
			t.Fatalf("accepted %q", ids)
		}
	}
	q.Volumes = []string{"db-1", "logs"}
	if err := q.Validate(); err != nil {
		t.Fatal(err)
	}
	d := instanceDrives("/srv/demo/disk/rootfs.img", q.Volumes)
	if len(d) != 3 || !*d[0].IsRootDevice || *d[0].DriveID != "rootfs" {
		t.Fatal(d)
	}
	for i, want := range []string{"data_db_1", "data_logs"} {
		v := d[i+1]
		if *v.IsRootDevice || *v.IsReadOnly || *v.DriveID != want || *v.PathOnHost != "/srv/demo/volumes/"+q.Volumes[i]+"/data.img" {
			t.Fatal(v)
		}
	}
	q.Kind = "orb"
	if err := q.Validate(); err == nil {
		t.Fatal("orb accepted data drives")
	}
}
