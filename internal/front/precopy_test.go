package front

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"testing"

	"srv/internal/model"
	"srv/internal/vmrunner"
)

func TestPreCopyCleanupRetry(t *testing.T) {
	for _, tc := range []struct {
		name      string
		cutover   bool
		completed bool
		wantDrops []string
	}{
		{"A", false, false, []string{"parent", "parent"}},
		{"C", true, false, []string{"job", "parent", "job", "parent"}},
		{"C-completed", true, true, []string{"parent", "parent"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			live := model.PreCopy{ID: "job", InstanceID: "vm", StartID: "boot", Target: "b", Sparse: true, Inventory: "set", Confirmed: "parent"}
			journal := live
			journal.Aborting, journal.SparseCutover, journal.Completed = true, tc.cutover, tc.completed
			var drops []string
			removed := false
			r := Router{Hosts: []Host{{Name: "b"}}}
			r.Transport = scheduleTransport(func(args []string, out io.Writer) error {
				data, err := base64.RawURLEncoding.DecodeString(args[1])
				var q vmrunner.MigrationDiskRequest
				if err != nil || json.Unmarshal(data, &q) != nil {
					t.Fatalf("bad request: %v", args)
				}
				switch q.Action {
				case "pre-status", "pre-abort":
					return json.NewEncoder(out).Encode(journal)
				case "drop-precopy":
					drops = append(drops, q.Token)
					if len(drops) == 1 {
						return io.ErrUnexpectedEOF // Lost reply after deletion.
					}
				case "cleanup":
					if q.Token != live.Confirmed {
						t.Fatalf("unexpected source cleanup: %s", q.Token)
					}
				case "pre-remove":
					removed = true
				default:
					t.Fatalf("unexpected action: %s", q.Action)
				}
				return json.NewEncoder(out).Encode(model.PreCopy{})
			})
			s := preCopySession{router: &r, source: Host{Name: "a"}, job: live}
			if err := s.remove(t.Context()); !errors.Is(err, io.ErrUnexpectedEOF) || removed {
				t.Fatalf("lost reply: removed=%t err=%v", removed, err)
			}
			s.job = model.PreCopy{ID: live.ID, Aborting: true}
			if err := s.advance(t.Context(), "pre-status"); err != nil {
				t.Fatal(err)
			}
			if err := s.remove(t.Context()); err != nil || !removed || !slices.Equal(drops, tc.wantDrops) {
				t.Fatalf("retry: drops=%v removed=%t err=%v", drops, removed, err)
			}
		})
	}
}
