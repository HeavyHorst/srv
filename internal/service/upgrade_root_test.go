package service

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"srv/internal/model"
)

func TestManagedTemplateUpgradeRequiresAdmin(t *testing.T) {
	ctx := t.Context()
	a := App{store: newServiceTestStore(t), cfg: loadServiceTestConfig(t, nil)}
	i := serviceTestInstance("pg", model.StateStopped, time.Now().UTC())
	if err := a.store.CreateInstance(ctx, i); err != nil {
		t.Fatal(err)
	}
	if err := a.store.UpdateRootFS(ctx, &i, model.RootFSBinding{Pool: "thin", Token: uuid.NewString()}, "", i.RootFSSizeBytes); err != nil {
		t.Fatal(err)
	}
	for _, command := range []string{"project-template create pg prepared", "project-template verify pg prepared", "upgrade pg", "upgrade pg --rollback", "upgrade pg --finalize"} {
		if _, err := a.dispatch(ctx, model.Actor{UserLogin: i.CreatedByUser}, commandRequest{args: strings.Fields(command)}); !errors.Is(err, errBlockAdmin) {
			t.Fatalf("%s: %v", command, err)
		}
	}
}
