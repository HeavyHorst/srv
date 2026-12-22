package vmrunner

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
)

func TestHAInterruptedSteps(t *testing.T) {
	for node := range 3 {
		d := testDRBD(t, node)
		dir := filepath.Join(d.dir, d.set.ResourceID)
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		q := HARequest{Set: d.set, Generation: 1, OperationID: d.set.RequestID, Action: "reserve"}
		r := haRecord{Request: q, Step: "reserved"}
		actions := []string{"allocate", "configure", "ready"}
		if node == 0 {
			actions = append(actions, "bootstrap", "synced", "copy", "owned", "restore", "demote")
		} else {
			actions = append(actions, "synced", "standby")
		}
		actions = append(actions, "down", "retire", "purge")
		for _, action := range actions {
			q.Action = action
			if action == "restore" || action == "down" && node != 0 || action == "purge" {
				q.OperationID = uuid.NewString()
			}
			step, err := r.next(q, node)
			if err != nil {
				t.Fatal(node, action, err)
			}
			bad := q
			bad.Generation++
			if _, err := r.next(bad, node); err == nil {
				t.Fatal("accepted stale generation", action)
			}
			r.Request, r.Pending = q, action
			if err := r.write(dir); err != nil {
				t.Fatal(err)
			}
			loaded, err := readHARecord(dir)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := loaded.next(q, node); err == nil {
				t.Fatal("replayed interrupted action", action)
			}
			r.Step, r.Pending = step, ""
			if action == "copy" {
				r.Digest = "verified"
			}
			if _, err := r.next(q, node); err == nil {
				t.Fatal("replayed completed action", action)
			}
		}
	}
}
