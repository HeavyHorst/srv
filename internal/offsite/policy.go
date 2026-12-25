package offsite

import (
	"context"
	"crypto/sha256"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"
)

const StoresPath = "/etc/srv/backup-stores.json"
const identityKey = "srv-series-v1"

var ErrSlotConflict = errors.New("backup slot already published under a different policy")

func (s *Store) identity(ctx context.Context) (string, error) {
	b, err := s.Get(ctx, identityKey, 256)
	if err != nil {
		return "", err
	}
	id, err := s.decode(identityKey, b)
	if err != nil || !validGenerationID(string(id)) {
		return "", errors.New("invalid backup store identity")
	}
	return string(id), nil
}

// Initialize is the only operation allowed to assign an identity. A second
// host must read the same random value, even for identically named mounts.
func (s *Store) Initialize(ctx context.Context) (string, error) {
	var id string
	err := s.locked(ctx, true, func() error {
		var err error
		id, err = s.identity(ctx)
		if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if err = s.Put(ctx, identityKey, s.encode(identityKey, []byte(uuid.NewString()))); err != nil {
			return err
		}
		id, err = s.identity(ctx)
		return err
	})
	return id, err
}

func privateJSON(path string, v any) error {
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0077 != 0 {
		return errors.New("backup configuration must be a private regular file")
	}
	// Reject duplicate policy names and never include secret values in audits.
	if json.UnmarshalRead(f, v, json.RejectUnknownMembers(true)) != nil {
		return errors.New("invalid backup configuration")
	}
	return nil
}

// ReferenceStores includes manual destinations even when scheduling is disabled.
func ReferenceStores(path string) (images, thin []string, err error) {
	var stores map[string]*Config
	if err := privateJSON(path, &stores); err != nil {
		return nil, nil, err
	}
	if stores == nil {
		return nil, nil, errors.New("missing backup stores")
	}
	for _, c := range stores {
		if c == nil || !validImageMode(c.ImageMode) {
			return nil, nil, errors.New("invalid backup store")
		}
		opts := c.CaptureOptions()
		if (c.StoreID != "" || opts.ImageMode == "delta" || opts.Incremental) && !validGenerationID(c.StoreID) {
			return nil, nil, errors.New("invalid backup store identity")
		}
		if opts.ImageMode == "delta" {
			images = append(images, c.StoreID)
		}
		if opts.Incremental {
			thin = append(thin, c.StoreID)
		}
	}
	return images, thin, nil
}

func ReadStore(path, name string) (Config, error) {
	var stores map[string]*Config
	if err := privateJSON(path, &stores); err != nil {
		return Config{}, err
	}
	if stores[name] == nil {
		return Config{}, errors.New("unknown backup store")
	}
	return *stores[name], nil
}

type Policy struct {
	Store      string `json:"store"`
	EveryHours int    `json:"every_hours"`
	KeepDays   int    `json:"keep_days"`
	TestDays   int    `json:"restore_test_days"`
	Freeze     bool   `json:"freeze"`
}

type Schedule struct {
	Default   string            `json:"default"`
	Policies  map[string]Policy `json:"policies"`
	Overrides map[string]string `json:"overrides"`
}

func ReadSchedule(storesPath string) (*Schedule, error) {
	var s Schedule
	err := privateJSON(filepath.Join(filepath.Dir(storesPath), "backup-policies.json"), &s)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	for name, p := range s.Policies {
		if name == "" || name == "exclude" || p.Store == "" || p.EveryHours < 1 || p.EveryHours > 8760 || p.KeepDays < 7 || p.KeepDays > 365000 || p.TestDays < 1 || p.TestDays > 3650 {
			return nil, errors.New("invalid backup policy")
		}
	}
	if _, ok := s.Policies[s.Default]; !ok {
		return nil, errors.New("unknown default backup policy")
	}
	for vm, name := range s.Overrides {
		if _, ok := s.Policies[name]; vm == "" || !ok && name != "exclude" {
			return nil, errors.New("unknown backup policy override")
		}
	}
	return &s, nil
}

type Assignment struct {
	Policy
	Name, Hash string
	Config     Config
}

func (s *Schedule) Resolve(path, vm string) (Assignment, error) {
	name := s.Default
	if n, ok := s.Overrides[vm]; ok {
		name = n
	}
	a := Assignment{Name: name, Policy: s.Policies[name]}
	if name != "exclude" {
		cfg, err := ReadStore(path, a.Store)
		if err != nil {
			return a, err
		}
		if !validGenerationID(cfg.StoreID) {
			return a, errors.New("policy requires an initialized backup store")
		}
		if a.Freeze && (len(cfg.FreezeCommand) == 0 || !filepath.IsAbs(cfg.FreezeCommand[0])) {
			return a, errors.New("policy requires an absolute freeze_command")
		}
		if !a.Freeze {
			cfg.FreezeCommand = nil
		}
		a.Config = cfg
	}
	// Never transmit hook arguments or credentials. Hook changes require the
	// same rollout as policy changes; read mode can be switched independently.
	b, err := json.Marshal([]any{name, a.Policy, a.Config.StoreID, a.Config.DumpCommand, a.Config.FreezeCommand})
	if err != nil {
		return a, err
	}
	a.Hash = fmt.Sprintf("%x", sha256.Sum256(b))
	return a, nil
}

func (p Policy) Slot(now time.Time) int64 {
	seconds := int64(p.EveryHours) * 3600
	return now.Unix() / seconds * seconds
}

func BindingFor(ctx context.Context, name string) (string, error) {
	return bindingFor(ctx, StoresPath, name)
}

func bindingFor(ctx context.Context, path, name string) (string, error) {
	s, err := ReadSchedule(path)
	if err != nil || s == nil {
		return "", err
	}
	a, err := s.Resolve(path, name)
	if err != nil {
		return "", err
	}
	if a.Name != "exclude" {
		store, err := openStore(a.Config, false)
		if err != nil {
			return "", errors.New("cannot confirm backup store identity")
		}
		if dir, ok := store.objects.(*directoryObjects); ok {
			defer dir.root.Close()
		}
		if store.verifyIdentity(ctx) != nil {
			return "", errors.New("cannot confirm backup store identity")
		}
	}
	return a.Hash, nil
}

// Both markers are immutable after initialization. Handoff must not depend on
// the mutation lock being free, especially after the source has completed.
func (s *Store) verifyIdentity(ctx context.Context) (err error) {
	if remote, ok := s.objects.(*sshObjects); ok {
		closeSession, openErr := remote.connect(ctx, sshCommand+remote.name+" identity")
		if openErr != nil {
			return openErr
		}
		defer func() { err = errors.Join(err, closeSession()) }()
	}
	return s.checkMarkers(ctx, false)
}
