package offsite

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestPublicationPolicyGate(t *testing.T) {
	for _, mode := range []string{"live", "stopped"} {
		t.Run(mode, func(t *testing.T) {
			s := liveStore(t)
			changed := errors.New("policy changed")
			var recorded, approved bool
			opts := CreateOptions{SeriesID: uuid.NewString(), Slot: 1, PolicyHash: "daily"}
			if mode == "live" {
				opts.Live = &LivePublication{
					CapturedAt: time.Now,
					Record: func(i Info, digest string) error {
						recorded = i.ID != "" && digestPattern.MatchString(digest)
						return nil
					},
					BeforePublish: func(context.Context, Info) error {
						approved = recorded
						return nil
					},
				}
			}
			opts.CheckPolicy = func() error {
				if mode == "live" && !approved || s.objects.(*directoryObjects).lock == nil {
					t.Fatal("policy checked before journal and owner or outside lock")
				}
				return changed
			}
			i, err := s.CreateFullSeries(t.Context(), "vm", s.storeID, opts, liveDisk)
			ids, listErr := s.manifestIDs(t.Context())
			if !errors.Is(err, changed) || i.ID != "" || listErr != nil || len(ids) != 0 {
				t.Fatal(i, err, ids, listErr)
			}
		})
	}
}
