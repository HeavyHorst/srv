package offsite

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestImageStores(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stores.json")
	const id = "1c78144c-3e5d-45ee-b06d-762b52a44ffc"
	for _, mode := range []string{"", "delta", "full", "invalid"} {
		data := fmt.Sprintf(`{"one":{"image_mode":%q,"store_id":%q},"two":{"directory":"/archive"}}`, mode, id)
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		ids, thin, err := ReferenceStores(path)
		if err == nil && (len(thin) != 1 || thin[0] != id) {
			t.Fatal(mode, thin)
		}
		if (err != nil) != (mode == "invalid") || (mode == "" || mode == "delta") != (len(ids) == 1 && ids[0] == id) {
			t.Fatal(mode, ids, err)
		}
	}
}

func TestPolicyStoreIdentity(t *testing.T) {
	ctx := t.Context()
	base := t.TempDir()
	path := filepath.Join(base, "stores.json")
	write := func(name, data string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(base, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if s, err := ReadSchedule(path); s != nil || err != nil {
		t.Fatal(s, err)
	}
	const rules = `{"default":"daily","overrides":{"tmp":"exclude"},"policies":{"daily":{"store":"db","keep_days":30,"every_hours":24,"restore_test_days":7}}}`
	for _, invalid := range []string{strings.Replace(rules, "30", "6", 1), strings.Replace(rules, "exclude", "missing", 1), strings.Replace(rules, "24", "0", 1), strings.Replace(rules, `"keep_days":30`, `"keep_days":7,"keep_days":30`, 1)} {
		write("backup-policies.json", invalid)
		if _, err := ReadSchedule(path); err == nil {
			t.Fatalf("accepted %s", invalid)
		}
	}
	write("backup-policies.json", rules)
	plan, err := ReadSchedule(path)
	if err != nil {
		t.Fatal(err)
	}
	if a, err := plan.Resolve(path, "tmp"); err != nil || a.Name != "exclude" || a.Hash == "" {
		t.Fatal(a, err)
	}
	var prior string
	for range 2 {
		cfg := Config{Directory: t.TempDir()}
		s, err := Open(cfg)
		if err != nil {
			t.Fatal(err)
		}
		id, err := s.Initialize(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if retry, err := s.Initialize(ctx); err != nil || retry != id {
			t.Fatal(retry, err)
		}
		write("stores.json", fmt.Sprintf(`{"db":{"directory":%q,"store_id":%q}}`, cfg.Directory, id))
		a, err := plan.Resolve(path, "prod")
		if err != nil || a.Hash == prior {
			t.Fatal(a, err)
		}
		if a.Slot(time.Unix(86400*3-1, 0)) != 86400*2 {
			t.Fatal("slot did not round down")
		}
		unlock, err := s.Lock(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := bindingFor(ctx, path, "prod"); err != nil || got != a.Hash {
			t.Fatalf("binding during mutation: %q, %v", got, err)
		}
		for _, key := range []string{identityKey, "srv-store-v1"} {
			if err := s.Put(ctx, key, []byte(gcVM(1))); err != nil {
				t.Fatal(err)
			}
			if _, err := bindingFor(ctx, path, "prod"); err == nil {
				t.Fatalf("accepted wrong %s", key)
			}
			if err := s.Put(ctx, identityKey, []byte(id)); err != nil {
				t.Fatal(err)
			}
		}
		if err := unlock(); err != nil {
			t.Fatal(err)
		}
		prior = a.Hash
		cfg.StoreID = id
		cfg.Directory = t.TempDir()
		other, err := Open(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := other.Initialize(ctx); err == nil {
			t.Fatal("initialized missing shared mount")
		}
		if entries, err := os.ReadDir(cfg.Directory); err != nil || len(entries) != 0 {
			t.Fatal(entries, err)
		}
		missing := filepath.Join(cfg.Directory, "unmounted")
		write("stores.json", fmt.Sprintf(`{"db":{"directory":%q,"store_id":%q}}`, missing, id))
		if _, err := bindingFor(ctx, path, "prod"); err == nil {
			t.Fatal("accepted missing archive")
		}
		cfg.Directory = missing
		if _, err := Open(cfg); !os.IsNotExist(err) {
			t.Fatal("opened missing pinned archive", err)
		}
		if _, err := os.Stat(missing); !os.IsNotExist(err) {
			t.Fatal("created a local directory for a missing archive", err)
		}
	}
}
