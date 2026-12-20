package service

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"srv/internal/model"
)

func TestColdRootAdmin(t *testing.T) {
	a := App{store: newServiceTestStore(t)}
	a.cfg.AdminUsers = []string{"ops"}
	i := serviceTestInstance("managed", model.StateStopped, time.Now().UTC())
	i.ID = uuid.NewString()
	if err := a.store.CreateInstance(t.Context(), i); err != nil {
		t.Fatal(err)
	}
	if err := a.store.UpdateRootFS(t.Context(), &i, model.RootFSBinding{Pool: "fast", Token: uuid.NewString()}, "", i.RootFSSizeBytes); err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"offload", "hydrate", "purge"} {
		_, err := a.dispatch(t.Context(), model.Actor{UserLogin: i.CreatedByUser}, commandRequest{args: []string{"disk", action, i.Name}})
		if !errors.Is(err, errBlockAdmin) {
			t.Fatalf("disk %s: %v", action, err)
		}
	}
}
