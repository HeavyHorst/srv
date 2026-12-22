package front_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"srv/internal/coldstore"
	"srv/internal/front"
	"srv/internal/model"
	"srv/internal/vmrunner"
)

type fake func(front.Host, []string, io.Reader, io.Writer) error

type checkedTransport struct {
	*migrationBackend
	held     sync.Map
	drop     chan struct{}
	transfer context.Context
}

func (b *migrationBackend) router() *front.Router {
	r := router(b.run)
	r.Transport = &checkedTransport{migrationBackend: b, drop: make(chan struct{})}
	return r
}

func (c *checkedTransport) Run(ctx context.Context, h front.Host, a model.Actor, args []string, in io.Reader, out, stderr io.Writer) error {
	if args[0] == "migration-disk" && args[1] != "import" && args[1] != "check-storage" {
		data, _ := base64.RawURLEncoding.DecodeString(args[1])
		var q vmrunner.MigrationDiskRequest
		if err := json.Unmarshal(data, &q); err != nil {
			return err
		}
		if q.Action == "reserve-cutover" || q.Action == "reserve-source" {
			if (h.Name == "a") != (q.Action == "reserve-source") || c.failure == q.Action {
				return errors.New("admission refused")
			}
			c.held.Store(h.Name, ctx)
			defer c.held.Delete(h.Name)
			if _, err := io.WriteString(out, "ready\n"); err != nil {
				return err
			}
			if c.failure == "disconnect-"+h.Name {
				select {
				case <-c.drop:
				case <-ctx.Done():
				}
			} else {
				<-ctx.Done()
			}
			return io.ErrClosedPipe
		}
	}
	mutation := len(args) > 2 && args[0] == "--json" && args[1] == "migration" && (args[2] == "prepare" || args[2] == "complete")
	if mutation || args[0] == "start" {
		for _, host := range []string{"a", "b"} {
			if args[0] == "start" && c.failure == "disconnect-"+host {
				continue
			}
			if control, ok := c.held.Load(host); !ok || control.(context.Context).Err() != nil {
				c.t.Errorf("missing reservation on %s during %v", host, args)
			}
		}
		if mutation && args[2] == "prepare" {
			c.transfer = ctx
		} else if mutation && strings.HasPrefix(c.failure, "disconnect-") {
			close(c.drop)
			select {
			case <-c.transfer.Done():
			case <-time.After(time.Second):
				return errors.New("lost reservation did not cancel transfer context")
			}
		}
		if ctx.Err() != nil {
			c.t.Errorf("admission loss canceled %v", args)
		}
		if _, ok := ctx.Deadline(); ok {
			c.t.Error("migration mutation must not inherit read-only query timeout")
		}
	}
	return c.run(h, args, in, out)
}

func (f fake) Run(_ context.Context, h front.Host, _ model.Actor, args []string, in io.Reader, out, stderr io.Writer) error {
	return f(h, args, in, out)
}
func router(f fake) *front.Router {
	return &front.Router{Hosts: []front.Host{{Name: "a"}, {Name: "b"}}, Transport: f}
}
func run(r *front.Router, args ...string) (string, string, error) {
	var out, stderr bytes.Buffer
	err := r.Run(context.Background(), model.Actor{}, args, nil, &out, &stderr)
	return out.String(), stderr.String(), err
}
func TestSourceMigrationDelegation(t *testing.T) {
	for _, command := range []string{"migrate a/demo --to b --prepare --sync-interval 5m --bandwidth 5MiB/s", "migrate commit a/demo", "migrate abort a/demo --job-id old"} {
		calls := 0
		r := router(func(h front.Host, args []string, _ io.Reader, _ io.Writer) error {
			calls++
			if strings.Contains(command, "--to") {
				if args[len(args)-2] != "--expect-target-key" {
					t.Fatal(args)
				}
				local := &front.Router{LocalHost: "a", Hosts: []front.Host{{Name: "a"}, {Name: "b", HostKey: "different"}}}
				stop, err := local.StartSchedules(t.Context(), t.TempDir(), func(string) error {
					return errors.New("unexpected scheduled sync")
				}, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer stop()
				if _, _, err := run(local, args...); err == nil || !strings.Contains(err.Error(), "disagree") {
					t.Fatal(err)
				}
				args = args[:len(args)-2]
			}
			if h.Name != "a" || strings.Join(args, " ") != strings.Replace(command, "a/demo", "demo", 1) {
				t.Fatal(h, args)
			}
			return nil
		})
		r.Hosts[0].SourceMigrations = true
		r.Hosts[1].HostKey = "original"
		if _, _, err := run(r, strings.Fields(command)...); err != nil || calls != 1 {
			t.Fatal(command, err, calls)
		}
	}
}

func TestHelpPerHost(t *testing.T) {
	r := router(func(h front.Host, args []string, _ io.Reader, out io.Writer) error {
		if !reflect.DeepEqual(args, []string{"--json", "help", "volume"}) {
			return fmt.Errorf("unexpected args: %v", args)
		}
		fmt.Fprintf(out, `{"admin":%t}`, h.Name == "a")
		return nil
	})
	out, _, err := run(r, "--json", "help", "volume")
	if err != nil || !json.Valid([]byte(out)) || !strings.Contains(out, `"frontend"`) || !strings.Contains(out, `"host":"a","data":{"admin":true}`) || !strings.Contains(out, `"host":"b","data":{"admin":false}`) {
		t.Fatal(out, err)
	}
	out, _, err = run(r, "--json", "help", "volume", "--host", "b")
	if err != nil || out != `{"admin":false}` {
		t.Fatal(out, err)
	}
}

func TestAggregatePartialAndUnsafeResolution(t *testing.T) {
	r := router(func(h front.Host, args []string, _ io.Reader, out io.Writer) error {
		if h.Name == "b" {
			return errors.New("offline")
		}
		io.WriteString(out, `{"instances":[{"name":"vm"}]}`)
		return nil
	})
	out, stderr, err := run(r, "--json", "list")
	if err == nil || !strings.Contains(out, `"host":"b"`) || !strings.Contains(stderr, "offline") {
		t.Fatalf("%s %s %v", out, stderr, err)
	}
	out, _, err = run(r, "list")
	if err == nil || !strings.Contains(out, "HOST") || !strings.Contains(out, "STATE") || !strings.Contains(out, "ERROR: ") {
		t.Fatalf("%s %v", out, err)
	}
	if _, _, err := run(r, "inspect", "vm"); err == nil || !strings.Contains(err.Error(), "cannot resolve") {
		t.Fatal(err)
	}
	r.Transport = fake(func(_ front.Host, args []string, _ io.Reader, out io.Writer) error {
		io.WriteString(out, `{"instances":[{"name":"vm"}]}`)
		return nil
	})
	if _, _, err := run(r, "inspect", "vm"); err == nil || !strings.Contains(err.Error(), "2 hosts") {
		t.Fatal(err)
	}
}
func TestHAResolution(t *testing.T) {
	for _, state := range []string{"standby", "recovery_required", "running", "pending"} {
		r := router(func(h front.Host, args []string, _ io.Reader, out io.Writer) error {
			if strings.Join(args, " ") == "--json list --all" {
				role := state
				if h.Name == "b" {
					role = "owned"
				}
				fmt.Fprintf(out, `{"instances":[{"name":"pg","ha":%q}]}`, role)
				return nil
			}
			_, err := io.WriteString(out, h.Name)
			return err
		})
		if out, _, err := run(r, "inspect", "pg"); err != nil || out != "b" {
			t.Fatal(state, out, err)
		}
	}
}

func TestRootFSStorageRouting(t *testing.T) {
	var mutations []string
	r := router(func(h front.Host, args []string, _ io.Reader, out io.Writer) error {
		command := strings.Join(args, " ")
		if strings.HasPrefix(command, "--json placement ") {
			if command != "--json placement pg --pool memory --storage thin" {
				t.Errorf("unexpected placement: %s", command)
			}
			_, err := fmt.Fprintf(out, `{"eligible":%t}`, h.Name == "b")
			return err
		}
		mutations = append(mutations, h.Name+": "+command)
		return nil
	})
	for _, cmd := range []string{"create pg --pool memory --storage thin", "--json disk move b/pg --storage btrfs"} {
		if _, _, err := run(r, strings.Fields(cmd)...); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := run(r, "orb", "new", "pg", "--storage=thin"); err == nil {
		t.Fatal("accepted Orb storage selection")
	}
	if !reflect.DeepEqual(mutations, []string{"b: new pg --pool memory --storage thin", "b: --json disk move pg --storage btrfs"}) {
		t.Fatal(mutations)
	}
}

func TestPlacementEligibilityAndNoRetry(t *testing.T) {
	var mu sync.Mutex
	var creates []string
	r := router(func(h front.Host, args []string, _ io.Reader, out io.Writer) error {
		if args[0] == "--json" {
			if h.Name == "a" {
				io.WriteString(out, `{"eligible":false,"reason":"disk","memory_left_mib":999999,"disk_left_bytes":0}`)
			} else {
				io.WriteString(out, `{"eligible":true,"memory_left_mib":10,"disk_left_bytes":10}`)
			}
			return nil
		}
		mu.Lock()
		creates = append(creates, h.Name)
		mu.Unlock()
		return errors.New("connection lost after submission")
	})
	_, _, err := run(r, "new", "vm")
	if err == nil || !strings.Contains(err.Error(), "not retried") || len(creates) != 1 || creates[0] != "b" {
		t.Fatalf("creates=%v err=%v", creates, err)
	}
	if got := front.ExitStatus(err); got == model.ExitCreateRejected {
		t.Fatal("a lost submission must not report a clean create refusal")
	}
	full := router(func(h front.Host, args []string, _ io.Reader, out io.Writer) error {
		if args[0] != "--json" {
			t.Fatalf("create sent to %s although no host was eligible", h.Name)
		}
		io.WriteString(out, `{"eligible":false,"reason":"memory"}`)
		return nil
	})
	if _, _, err := run(full, "new", "vm"); front.ExitStatus(err) != model.ExitCreateRejected {
		t.Fatalf("placement refusal exit = %d, err=%v", front.ExitStatus(err), err)
	}
}
func TestMigrationPortableRoot(t *testing.T) {
	for _, failure := range []string{"success", "old-target", "missing-storage", "wrong-token"} {
		t.Run(failure, func(t *testing.T) {
			policy := []string{"--fixed-memory", "--storage", "thick"}
			if failure == "missing-storage" {
				policy = policy[:1]
			}
			b := newMigrationBackend(t, policy, failure)
			b.rootStorage = "thin"
			r := b.router()
			r.LocalHost = "a"
			args := append([]string{"migrate", "vm", "--to", "b"}, policy...)
			_, _, err := run(r, args...)
			if (err == nil) != (failure == "success") || b.count("a/disk-prepare") != 0 || b.count("a/cleanup") != 0 {
				t.Fatal(b.events, err)
			}
			if failure == "success" {
				if b.count("a/portable") != 1 || b.count("b/start") != 1 || b.count("b/check-storage") != 2 {
					t.Fatal(b.events)
				}
			} else if b.count("a/complete") != 0 || b.count("b/start") != 0 || (b.count("a/prepare") > 0) != (failure == "wrong-token") {
				t.Fatal(b.events, err)
			}
		})
	}
}

func TestMigrationCompletionOrdering(t *testing.T) {
	for _, policy := range [][]string{nil, {"--fixed-memory"}, {"--pool", "destination"}} {
		for _, failure := range []string{"base-present", "send-base", "receive-base", "send-disk", "receive-disk", "metadata", "import", "complete", "wrong-token", "success"} {
			t.Run(failure, func(t *testing.T) {
				backend := newMigrationBackend(t, policy, failure)
				r := backend.router()
				out, stderr, err := run(r, append([]string{"migrate", "a/vm", "--to", "b"}, policy...)...)
				if failure == "success" {
					if err != nil || backend.count("b/start") != 1 || backend.count("a/start") != 0 || backend.count("a/cleanup") != 1 || backend.count("a/cutover-report") != 1 || strings.Contains(stderr, "could not record cutover") || !strings.Contains(out, "b/vm") {
						t.Fatalf("events=%v out=%s err=%v", backend.events, out, err)
					}
					return
				}
				wantComplete := 0
				if failure == "complete" {
					wantComplete = 1
				}
				if backend.count("a/complete") != wantComplete || backend.count("a/cleanup") != 0 || backend.count("a/prepare") != 1 {
					t.Fatalf("failure must not complete, clean up, or retry migration: events=%v", backend.events)
				}
				if failure == "wrong-token" && (err == nil || !strings.Contains(err.Error(), "receipt mismatch")) {
					t.Fatalf("stale receipt must not complete source: err=%v", err)
				}
				if failure != "wrong-token" {
					host := "a"
					if strings.HasPrefix(failure, "receive-") || failure == "import" || failure == "base-present" {
						host = "b"
					}
					if err == nil || !strings.Contains(err.Error(), failure+" failed") || backend.count(host+"/"+failure) != 1 {
						t.Fatalf("failed action must be attempted once without retry: events=%v err=%v", backend.events, err)
					}
				}
				if err == nil || !strings.Contains(err.Error(), "token=") || !strings.Contains(err.Error(), "recover manually") || !strings.Contains(err.Error(), "do not retry automatically") || backend.count("a/start") != 0 || backend.count("b/start") != 0 || !strings.Contains(stderr, "prepare") {
					t.Fatalf("events=%v stderr=%s err=%v", backend.events, stderr, err)
				}
			})
		}
	}
}

func TestMigrationAdmission(t *testing.T) {
	for _, failure := range []string{"reserve-source", "reserve-cutover", "no-admission", "disconnect-a", "disconnect-b"} {
		t.Run(failure, func(t *testing.T) {
			b := newMigrationBackend(t, nil, failure)
			r := b.router()
			_, _, err := run(r, "migrate", "a/vm", "--to", "b")
			if strings.HasPrefix(failure, "disconnect-") {
				if err != nil || b.count("a/complete") != 1 || b.count("b/start") != 1 {
					t.Fatalf("admission loss after receipt interrupted commit: %v, %v", b.events, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), "source not prepared") || b.count("a/prepare") != 0 {
				t.Fatalf("failed admission reached prepare: %v, %v", b.events, err)
			}
			r.Transport.(*checkedTransport).held.Range(func(host, _ any) bool {
				t.Errorf("reservation leaked on %v", host)
				return true
			})
		})
	}
}

func TestMigrationOffsitePreflight(t *testing.T) {
	for _, failure := range []string{"unknown-offsite", "mismatch-offsite", "changed-offsite"} {
		t.Run(failure, func(t *testing.T) {
			b := newMigrationBackend(t, nil, failure)
			_, _, err := run(b.router(), "migrate", "a/vm", "--to", "b")
			if err == nil || !strings.Contains(err.Error(), "offsite") || b.count("a/prepare") != 0 {
				t.Fatalf("expected offsite refusal before prepare: %v, %v", err, b.events)
			}
		})
	}
}

func TestMigrationLostCommitReplies(t *testing.T) {
	for _, point := range []string{"import", "complete"} {
		t.Run(point, func(t *testing.T) {
			backend := newMigrationBackend(t, nil, "lost-"+point)
			_, _, err := run(backend.router(), "migrate", "a/vm", "--to", "b")
			if err == nil || !strings.Contains(err.Error(), "recover manually") {
				t.Fatalf("expected manual recovery, got %v", err)
			}
			if !backend.imported[backend.tokens["vm"]] || backend.count("b/import") != 1 || backend.completed["vm"] != (point == "complete") {
				t.Fatalf("unexpected committed state after lost %s reply: %v", point, backend.events)
			}
			if backend.count("a/prepare") != 1 || backend.count("a/complete") != backend.count("b/receipt") || backend.count("a/complete") > 1 || backend.count("a/cleanup")+backend.count("a/start")+backend.count("b/start")+backend.count("b/confirm-series") != 0 {
				t.Fatalf("migration continued or retried after lost %s reply: %v", point, backend.events)
			}
			for range 2 {
				_, _, err := run(backend.router(), "migrate", "confirm-series", "a/vm")
				if (err == nil) != (point == "complete") || backend.count("b/start") != 0 || backend.count("b/import") != 1 {
					t.Fatalf("unsafe handoff retry: %v, %v", err, backend.events)
				}
			}
		})
	}
}

// The fake retains a shared base across calls, but every disk and import
// is scoped to the newly prepared token. Stream producers and consumers run
// concurrently, so only the event log is shared between their goroutines.
type migrationBackend struct {
	t           *testing.T
	sparse      bool
	verify      map[string]string
	rootStorage string
	rootRates   model.MigrationRootRates
	policy      []string
	failure     string
	preCopy     string
	job         model.PreCopy
	bandwidth   int64
	mu          sync.Mutex
	events      []string
	tokens      map[string]string
	completed   map[string]bool
	basePresent bool
	disks       map[string]bool
	imported    map[string]bool
}

func newMigrationBackend(t *testing.T, policy []string, failure string) *migrationBackend {
	return &migrationBackend{t: t, policy: policy, failure: failure, tokens: map[string]string{}, completed: map[string]bool{}, disks: map[string]bool{}, imported: map[string]bool{}}
}

func (b *migrationBackend) count(event string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := 0
	for _, got := range b.events {
		if got == event {
			n++
		}
	}
	return n
}

func (b *migrationBackend) run(h front.Host, args []string, in io.Reader, out io.Writer) error {
	cmd := args[0]
	if cmd == "--json" {
		cmd = args[1]
	}
	var q vmrunner.MigrationDiskRequest
	action := cmd
	if cmd == "migration-disk" {
		if len(args) < 2 {
			return errors.New("missing native migration request")
		}
		if args[1] == "import" || args[1] == "check-storage" {
			action = args[1]
		} else {
			if len(args) != 2 {
				return fmt.Errorf("unexpected native migration args: %v", args)
			}
			data, err := base64.RawURLEncoding.DecodeString(args[1])
			if err != nil {
				return err
			}
			if err := json.Unmarshal(data, &q); err != nil {
				return err
			}
			action = q.Action
			switch action {
			case "prepare", "base-present", "send-base", "receive-base", "send-disk", "receive-disk", "metadata":
				if q.Bandwidth != b.bandwidth || q.Scheduled {
					return fmt.Errorf("%s: unexpected bandwidth %d or scheduled=%t", action, q.Bandwidth, q.Scheduled)
				}
			}
			if strings.HasPrefix(action, "pre-") && q.Job != nil && h.Name == "a" {
				j := *q.Job
				switch action {
				case "pre-create":
					j.ID, j.StartID, j.Pending = "job-id", "boot-id", "snapshot-id"
					if b.verify != nil || b.sparse {
						j.Inventory = "inventory"
					}
					if b.failure == "lost-bandwidth" {
						j.Bandwidth = 0
					}
					if b.failure == "lost-storage" {
						j.Storage = ""
					}
					if b.failure == "lost-rates" {
						j.RootRates = model.MigrationRootRates{}
					}
				case "pre-status":
					j = b.job
				case "pre-window":
					if j != b.job || !j.Phase().CanCutover() {
						return errors.New("window for stale job")
					}
					j.Estimate = 45 * time.Second
					return json.NewEncoder(out).Encode(j)
				case "pre-sync":
					j.Pending = fmt.Sprintf("snapshot-%d", j.Generation+1)
				case "pre-confirm":
					if j.Pending != b.preCopy || b.count("b/receive-disk") != j.Generation+1 {
						return errors.New("confirmation without matching transfer")
					}
					j.Retired, j.Confirmed, j.Pending, j.Generation = j.Confirmed, j.Pending, "", j.Generation+1
					j.Sample = *q.Sample
					if j.Budget > 0 && j.Generation > 1 {
						j.LastStarted, j.Estimate = 1, time.Second
					}
				case "pre-prune":
					j.Retired = ""
				case "pre-abort":
					j.Aborting = true
					j.SparseCutover = b.job.SparseCutover
					j.Completed = b.completed[j.Name]
				case "pre-remove":
					drops := j.Generation
					if j.SparseCutover && !j.Completed {
						drops++
					}
					if !j.Aborting || b.count("b/drop-precopy") != drops {
						return errors.New("journal removed before cleanup")
					}
					b.mu.Lock()
					b.events = append(b.events, "a/pre-remove")
					b.mu.Unlock()
				default:
					return errors.New("unexpected transition: " + action)
				}
				b.job = j
				return json.NewEncoder(out).Encode(j)
			}
			if q.InstanceID != "source-id" || q.Name == "" || q.Token == "" {
				return fmt.Errorf("incomplete native request: %+v", q)
			}
			if strings.HasPrefix(action, "index-") {
				if !q.PreCopy || q.TargetIndex != (h.Name == "b") || q.Binding != b.job.Inventory {
					return errors.New("unbound verification")
				}
				if action == "index-confirmed" && q.Token != b.job.Confirmed {
					return errors.New("ack before commit")
				}
				if q.VerifyReserve > 0 && q.VerifyReserve != 45*time.Second+model.PublicationWindow {
					return fmt.Errorf("stale cutover window on %s: %s", h.Name, q.VerifyReserve)
				}
				if q.TargetIndex && q.VerifyReserve > 0 && b.failure == "expired" {
					return errors.New("expired target")
				}
				return json.NewEncoder(out).Encode(vmrunner.MigrationDiskResult{Verification: "ok"})
			}
			if q.PreCopy && action == "prepare" {
				b.preCopy = q.Token
			}
			if q.PreCopy {
				if action == "cleanup" || action == "drop-precopy" {
					if q.Token != b.job.Retired && q.Token != b.job.Confirmed && !(b.job.SparseCutover && b.job.Aborting && q.Token == b.job.ID) {
						return errors.New("unexpected cleanup token")
					}
				} else if q.Token != b.preCopy || q.Previous != b.job.Confirmed {
					return errors.New("pre-copy generation mismatch")
				}
			} else if action != "remaining-bytes" && action != "check" && action != "send-probe" && action != "receive-probe" && q.Token != b.tokens[q.Name] {
				return errors.New("native request token differs from prepare")
			}
			if !q.PreCopy && (action == "send-disk" || action == "receive-disk") && q.Previous != b.preCopy {
				return errors.New("final transfer used wrong parent")
			}
		}
	} else if cmd == "migration" {
		action = args[2]
	}
	event := h.Name + "/" + action
	if cmd == "migration-disk" && action == "prepare" {
		event = h.Name + "/disk-prepare"
	}
	b.mu.Lock()
	b.events = append(b.events, event)
	b.mu.Unlock()
	if action == b.failure || b.failure == "check-"+h.Name && action == "check" {
		return fmt.Errorf("%s failed", action)
	}
	switch cmd {
	case "inspect":
		if h.Name != "a" {
			return errors.New("inspect must run on source")
		}
		mode := "fixed"
		if len(b.policy) > 0 {
			mode = "pool"
		}
		_, err := fmt.Fprintf(out, `{"instance":{"id":"source-id","created_by_user":"owner","state":"ready","kind":"vm","memory_mode":%q,"image":"arch","vcpu_count":1,"memory_mib":512,"rootfs_size_bytes":1000,"rootfs_storage":%q}}`, mode, b.rootStorage)
		return err
	case "import-placement":
		want := []string{"--json", "import-placement", args[2], "--image", "arch", "--cpus", "1", "--ram", "512MiB", "--rootfs-size", "1000B"}
		if len(b.policy) >= 2 && b.policy[0] == "--pool" {
			want = append(want, b.policy[:2]...)
		}
		checks := b.count("b/import-placement")
		flag, remaining := "--remaining-bytes", 5000+b.count("a/remaining-bytes")
		if b.sparse {
			flag = "--pack-bytes"
			if b.job.Generation == 2 && b.count("a/prepare") == 0 {
				remaining += 1234
			}
		}
		want = append(want, flag, fmt.Sprint(remaining), "--artifact-owner", "owner")
		if h.Name != "b" || !reflect.DeepEqual(args, want) {
			return fmt.Errorf("preflight on %s: %v want %v", h.Name, args, want)
		}
		if b.failure == "space-lost" && checks == 2 {
			_, err := io.WriteString(out, `{"eligible":false,"reason":"insufficient available disk"}`)
			return err
		}
		_, err := io.WriteString(out, `{"eligible":true}`)
		return err
	case "migration":
		name := args[3]
		switch action {
		case "prepare":
			expected := []string{"--expect", "source-id"}
			if b.preCopy != "" {
				if b.count("b/receive-disk") != b.job.Generation || args[5] == b.preCopy {
					return errors.New("missing pre-copy or reused live generation")
				}
				expected = append(expected, "--expect-start", "boot-id", "--expect-generation", b.preCopy)
			}
			phase := "prepared"
			if b.sparse {
				expected = append(expected, "--sparse")
				b.job.SparseCutover = true
				phase = "sealed"
			}
			expected = append(expected, "--expect-offsite", strings.Repeat("a", 64))
			if h.Name != "a" || args[4] != "b" || !reflect.DeepEqual(args[6:], append(expected, b.policy...)) {
				return fmt.Errorf("unexpected prepare: %s %v", h.Name, args)
			}
			if b.count("a/check") == 0 || b.count("b/check") == 0 {
				b.t.Error("source fenced before both hosts passed native capability checks")
			}
			if b.count("a/send-probe") == 0 || b.count("b/receive-probe") == 0 {
				b.t.Error("source fenced before direct route check")
			}
			b.tokens[name] = args[5]
			return json.NewEncoder(out).Encode(map[string]any{"instance_id": "source-id", "token": args[5], "target": args[4], "was_running": true, "phase": phase, "backup_series_id": "series"})
		case "return":
			if h.Name != "a" || args[4] != b.job.ID || b.count("a/sparse-release") != 0 {
				return errors.New("unsafe source return")
			}
			return json.NewEncoder(out).Encode(model.Migration{InstanceID: "source-id", Token: b.job.ID, Phase: "aborted"})
		case "receipt":
			if h.Name != "b" || !b.imported[b.tokens[name]] {
				return errors.New("receipt requested before target import")
			}
			token := b.tokens[name]
			if b.failure == "wrong-token" {
				token = "stale-token"
			}
			return json.NewEncoder(out).Encode(model.ImportReceipt{InstanceID: "target-id", SourceInstanceID: "source-id", Phase: "imported", Token: token, BackupSeriesID: "series"})
		case "status":
			phase := "prepared"
			if b.completed[name] {
				phase = "completed"
			}
			return json.NewEncoder(out).Encode(map[string]any{"phase": phase, "instance_id": "source-id", "token": b.tokens[name], "target": "b", "backup_series_id": "series"})
		case "confirm-series":
			if h.Name != "b" || !b.completed[name] || !reflect.DeepEqual(args[4:], []string{b.tokens[name], "source-id", "target-id"}) {
				return errors.New("unbound series confirmation or source not completed")
			}
			return json.NewEncoder(out).Encode(struct{}{})
		case "complete":
			if h.Name != "a" || args[4] != b.tokens[name] || !b.imported[b.tokens[name]] || b.count("b/receipt") == 0 {
				return errors.New("source completion before verified target receipt")
			}
			b.completed[name] = true
			if b.failure == "lost-complete" {
				return io.ErrUnexpectedEOF
			}
			return json.NewEncoder(out).Encode(model.Migration{InstanceID: "source-id", Token: args[4], Target: "b", Phase: "completed"})
		}
	case "migration-disk":
		wantHost := "a"
		if action == "base-present" || action == "receive-probe" || action == "receive-base" || action == "receive-disk" || action == "import" || action == "check-storage" || action == "drop-precopy" || action == "stage-ready" {
			wantHost = "b"
		}
		if action != "check" && h.Name != wantHost {
			return fmt.Errorf("%s on %s, want %s", action, h.Name, wantHost)
		}
		switch action {
		case "check-storage":
			if !reflect.DeepEqual(args[2:], []string{"vm", b.policy[len(b.policy)-1], "1000"}) {
				return errors.New("wrong storage preflight")
			}
			if b.failure == "changed-rates" && b.count("b/check-storage") == 2 {
				b.rootRates.PoolRead++
			}
			return json.NewEncoder(out).Encode(map[string]any{"portable_root": b.failure != "old-target", "root_rates": b.rootRates})
		case "portable":
			data, err := io.ReadAll(in)
			if err != nil || !bytes.HasSuffix(data, []byte("\nmetadata-ticket")) || q.Transfer.Disk.ID != "" {
				return errors.New("invalid portable transfer")
			}
			return nil
		case "cutover-report":
			if !b.completed[q.Name] || b.count("b/start") != 1 || q.InstanceID != "source-id" || q.Sample == nil || q.Sample.Elapsed <= 0 {
				return errors.New("invalid cutover report")
			}
			_, err := io.WriteString(out, `{}`)
			return err
		case "remaining-bytes":
			return json.NewEncoder(out).Encode(5000 + b.count("a/remaining-bytes"))
		case "check":
			if !q.DirectBtrfs {
				return errors.New("missing direct migration capability request")
			}
			if b.failure == "legacy-"+h.Name {
				return json.NewEncoder(out).Encode(vmrunner.MigrationDiskResult{SerializedPayload: true})
			}
			binding := strings.Repeat("a", 64)
			if b.failure == "unknown-offsite" {
				binding = ""
			} else if h.Name == "b" && (b.failure == "mismatch-offsite" || b.failure == "changed-offsite" && b.count("b/check") == 2) {
				binding = strings.Repeat("b", 64)
			}
			result := vmrunner.MigrationDiskResult{SparsePacks: b.sparse, BlockVerify: b.verify[h.Name], DirectBtrfs: true, SerializedPayload: true, PeerMigration: true, BoundReceipts: true, Generations: true, BudgetSupport: true, DiskSets: b.failure != "no-sets-"+h.Name, PreCopy: b.failure != "old-"+h.Name, BandwidthSupport: b.failure != "no-bandwidth-"+h.Name, CutoverAdmission: b.failure != "no-admission"}
			return json.NewEncoder(out).Encode(struct {
				vmrunner.MigrationDiskResult
				Binding string `json:"offsite_binding"`
			}{result, binding})
		case "stage-ready":
			if !q.SparseCutover || !b.disks[q.Token] {
				return errors.New("missing sealed pack")
			}
			return json.NewEncoder(out).Encode(vmrunner.MigrationDiskResult{Transfer: q.Transfer})
		case "sparse-release":
			if b.count("b/stage-ready") != 1 {
				return errors.New("release before target receipt")
			}
			return json.NewEncoder(out).Encode(struct{}{})
		case "receive-probe":
			_, err := io.WriteString(out, "probe-ticket")
			return err
		case "send-probe":
			data, err := io.ReadAll(in)
			if err != nil || !bytes.HasSuffix(data, []byte("\nprobe-ticket")) {
				return errors.New("missing probe ticket")
			}
			return nil
		case "prepare":
			result := vmrunner.MigrationDiskResult{StartRequestID: "boot-id", Transfer: vmrunner.MigrationDisk{
				Disk: coldstore.Object{ID: q.Token, Parent: "shared-base"}, Base: &coldstore.Object{ID: "shared-base"},
			}}
			if b.job.DiskSets {
				result.Disks = []vmrunner.MigrationDiskStat{
					{ID: "root", Method: "full", Read: 1000, Written: 800, Elapsed: time.Second},
					{ID: "data", Method: "delta", Read: 300, Written: 42, Elapsed: time.Millisecond},
				}
				if b.verify != nil && q.Previous == "" {
					result.Disks[1].Method = "thin-full"
				}
			}
			if q.SparseCutover {
				result.Transfer.ReleaseHash, result.Transfer.SetID, result.Transfer.Previous = "locked", b.job.Inventory, b.job.Confirmed
			}
			return json.NewEncoder(out).Encode(result)
		case "base-present":
			if q.Transfer.Base == nil || q.Transfer.Disk.Parent != q.Transfer.Base.ID || q.Transfer.Disk.ID != q.Token {
				return errors.New("source transfer objects not forwarded to destination")
			}
			return json.NewEncoder(out).Encode(vmrunner.MigrationDiskResult{BasePresent: b.basePresent})
		case "send-base", "send-disk", "metadata":
			data, err := io.ReadAll(in)
			if err != nil {
				return err
			}
			if !strings.HasSuffix(string(data), "\n"+action+"-ticket") || q.Transfer.Disk.ID != q.Token || q.Transfer.Base == nil {
				return errors.New("transfer stream or objects mismatch")
			}
			if action == "send-disk" {
				return json.NewEncoder(out).Encode(model.PreCopySample{Bytes: 1234})
			}
			return nil
		case "receive-base":
			b.basePresent = true
			_, err := io.WriteString(out, "send-base-ticket")
			return err
		case "receive-disk":
			if !b.basePresent {
				return errors.New("disk received before shared base")
			}
			if !q.PreCopy {
				b.disks[q.Token] = true
			}
			_, err := io.WriteString(out, "send-disk-ticket")
			return err
		case "import":
			want := []string{"migration-disk", "import", "--grant-start"}
			if b.bandwidth != 0 {
				want = append(want, "--bandwidth", fmt.Sprintf("%dB/s", b.bandwidth))
			}
			if !reflect.DeepEqual(args, append(want, b.policy...)) {
				return errors.New("import policy mismatch")
			}
			if _, err := io.WriteString(out, "metadata-ticket"); err != nil {
				return err
			}
			if b.rootStorage != "" && b.preCopy == "" {
				b.imported[b.tokens["vm"]] = true
				return nil
			}
			var token string
			for id := range b.disks {
				if !b.imported[id] {
					token = id
				}
			}
			if !b.disks[token] {
				return errors.New("metadata imported before disk transfer")
			}
			b.imported[token] = true
			if b.failure == "lost-import" {
				return io.ErrUnexpectedEOF
			}
			return nil
		case "cleanup", "drop-precopy":
			if !q.PreCopy && !b.completed[q.Name] {
				return errors.New("snapshot cleanup before source completion")
			}
			_, err := io.WriteString(out, `{}`)
			return err
		}
	case "start":
		if len(args) != 4 || args[2] != "--migration-token" || args[3] != b.tokens[args[1]] {
			return errors.New("target start lacks matching token")
		}
		if h.Name != "b" || !b.completed[args[1]] || b.count("a/cleanup") >= b.count("b/start")+max(0, b.job.Generation-1) {
			return errors.New("target must start after source completion and before snapshot cleanup")
		}
		return nil
	}
	return fmt.Errorf("unexpected command on %s: %v", h.Name, args)
}

func TestSparseCommitBoundary(t *testing.T) {
	for _, failure := range []string{"", "stage-ready", "sparse-release", "import"} {
		t.Run("failure-"+failure, func(t *testing.T) {
			b := newMigrationBackend(t, nil, failure)
			b.sparse = true
			r := b.router()
			if _, _, err := run(r, "migrate", "a/vm", "--to", "b", "--prepare"); err != nil {
				t.Fatal(err)
			}
			_, _, err := run(r, "migrate", "commit", "a/vm", "--sparse")
			if (err != nil) != (failure != "") || b.count("b/stage-ready") != 1 {
				t.Fatalf("commit: %v %v", err, b.events)
			}
			if (b.count("a/return") == 1) != (failure == "stage-ready") || (b.count("b/start") == 1) != (failure == "") {
				t.Fatalf("wrong source return or start: %v", b.events)
			}
			if failure == "stage-ready" && (b.count("a/sparse-release") != 0 || b.count("b/import") != 0 || b.count("a/pre-remove") != 1) {
				t.Fatalf("unsafe abort: %v %v", err, b.events)
			}
		})
	}
}

func TestMigrationCleanupAfterFailedStart(t *testing.T) {
	for _, mode := range []string{"--cold", "--pre-copy"} {
		t.Run(mode, func(t *testing.T) {
			b := newMigrationBackend(t, nil, "start")
			_, _, err := run(b.router(), "migrate", "a/vm", "--to", "b", mode)
			if err == nil || !strings.Contains(err.Error(), "start failed") || b.count("b/start") != 1 || b.count("a/cleanup") != 1 || b.count("a/cutover-report") != 0 {
				t.Fatalf("events=%v err=%v", b.events, err)
			}
			if mode == "--pre-copy" && b.count("a/pre-remove") != 1 {
				t.Fatalf("missing staged cleanup: %v", b.events)
			}
		})
	}
}

func TestMigrationPlacementRecheckedBeforeFence(t *testing.T) {
	for _, mode := range []string{"--cold", "--pre-copy"} {
		t.Run(mode, func(t *testing.T) {
			b := newMigrationBackend(t, nil, "space-lost")
			_, _, err := run(router(b.run), "migrate", "a/vm", "--to", "b", mode)
			if err == nil || !strings.Contains(err.Error(), "insufficient available disk") || b.count("a/prepare") != 0 || b.count("a/remaining-bytes") != 2 {
				t.Fatalf("expected refusal before fence: %v %v", b.events, err)
			}
			if mode == "--pre-copy" && (b.count("b/receive-disk") != 1 || b.count("b/drop-precopy") != 0) {
				t.Fatalf("expected retained live round: %v", b.events)
			}
		})
	}
}

func TestMigrationBandwidth(t *testing.T) {
	for _, values := range [][]string{nil, {""}, {"0B/s"}, {"-1MiB/s"}, {"1bogus"}, {"1MiB/s", "--bandwidth", "2MiB/s"}} {
		b := newMigrationBackend(t, nil, "")
		args := append([]string{"migrate", "a/vm", "--to", "b", "--bandwidth"}, values...)
		if _, _, err := run(router(b.run), args...); err == nil || !strings.Contains(err.Error(), "--bandwidth") || len(b.events) != 0 {
			t.Fatalf("%v: events=%v err=%v", args, b.events, err)
		}
	}
	for _, failure := range []string{"no-bandwidth-a", "no-bandwidth-b", "lost-bandwidth", ""} {
		b := newMigrationBackend(t, nil, failure)
		b.bandwidth = 2 << 20
		r := b.router()
		r.LocalHost = "a"
		_, _, err := run(r, "migrate", "vm", "--to", "b", "--pre-copy", "--bandwidth", "2MiB/s")
		if failure == "" {
			if err != nil || b.count("b/receive-disk") != 2 || b.count("b/import") != 1 {
				t.Fatalf("events=%v err=%v", b.events, err)
			}
		} else if err == nil || !strings.Contains(err.Error(), "bandwidth") || b.count("a/prepare") != 0 || b.count("a/disk-prepare") != 0 {
			t.Fatalf("%s: events=%v err=%v", failure, b.events, err)
		}
	}
}

func TestMigrationPreCopy(t *testing.T) {
	for _, failure := range []string{"old-a", "old-b", "receive-disk", "success"} {
		t.Run(failure, func(t *testing.T) {
			b := newMigrationBackend(t, []string{"--pool", "shared"}, failure)
			_, progress, err := run(b.router(), "migrate", "a/vm", "--to", "b", "--pre-copy", "--pool", "shared")
			if failure == "success" {
				if err != nil || b.count("a/send-disk") != 2 || b.count("a/send-base") != 1 || b.count("b/start") != 1 || !strings.Contains(progress, "final delta") {
					t.Fatalf("pre-copy: %v %s %v", b.events, progress, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), "source not prepared") || b.count("a/prepare") != 0 || b.count("b/import") != 0 {
				t.Fatalf("pre-copy failure reached cutover: %v %v", b.events, err)
			}
			if failure == "success" && (b.count("b/drop-precopy") != 1 || b.count("a/cleanup") != 1 || b.count("a/pre-remove") != 1) {
				t.Fatalf("missing pre-copy cleanup: %v", b.events)
			}
		})
	}
}

func TestMigrationBlockVerification(t *testing.T) {
	for _, tc := range []struct{ source, target, mode string }{
		{"incremental", "", ""}, {"", "incremental", ""},
		{"incremental", "shadow", "shadow"}, {"shadow", "incremental", "shadow"},
		{"incremental", "incremental", "incremental"},
	} {
		b := newMigrationBackend(t, nil, "expired")
		b.verify = map[string]string{"a": tc.source, "b": tc.target}
		_, _, err := run(b.router(), "migrate", "a/vm", "--to", "b", "--pre-copy")
		if b.job.BlockVerify != tc.mode {
			t.Fatalf("%+v: mode=%q: %v", tc, b.job.BlockVerify, err)
		}
		if tc.mode == "" {
			if err != nil || b.count("b/start") != 1 {
				t.Fatalf("legacy: %v %v", b.events, err)
			}
		} else if err == nil || !strings.Contains(err.Error(), "expired target") || b.count("a/prepare") != 0 || b.job.Generation != 2 {
			t.Fatalf("%+v: generation=%d events=%v err=%v", tc, b.job.Generation, b.events, err)
		}
	}
}

func TestMigrationBudgetedLV(t *testing.T) {
	rates := model.MigrationRootRates{StagingRead: 1000, PoolWrite: 500, PoolRead: 800}
	for _, tc := range []struct{ failure, want string }{
		{"unknown-rates", "unknown target staging read"},
		{"lost-rates", "disk policy changed"},
		{"changed-rates", "target I/O limits changed"},
		{"staged", "target I/O limits changed"},
	} {
		t.Run(tc.failure, func(t *testing.T) {
			b := newMigrationBackend(t, []string{"--pool", "memory", "--storage", "thin"}, tc.failure)
			if tc.failure != "unknown-rates" {
				b.rootRates = rates
			}
			r := b.router()
			r.LocalHost = "a"
			args := []string{"migrate", "vm", "--to", "b", "--pool", "memory", "--storage", "thin", "--max-downtime", "1m"}
			if tc.failure == "staged" {
				args = append(args, "--prepare")
			}
			_, _, err := run(r, args...)
			if tc.failure == "staged" {
				if err != nil || b.job.RootRates != rates {
					t.Fatal(b.job, err)
				}
				if _, _, err = run(r, "migrate", "sync", "a/vm"); err != nil || b.job.Generation != 2 || b.job.Sample.SlowestDisk != "root" {
					t.Fatal(b.job, err)
				}
				b.rootRates.PoolWrite--
				_, _, err = run(r, "migrate", "commit", "a/vm")
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) || b.count("a/prepare") != 0 {
				t.Fatal(b.events, err)
			}
		})
	}
}

func TestMigrationPreCopyStorage(t *testing.T) {
	for _, mode := range []string{"--pre-copy", "--prepare"} {
		t.Run(mode, func(t *testing.T) {
			storage := "thick"
			if mode == "--prepare" {
				storage = "btrfs"
			}
			b := newMigrationBackend(t, []string{"--pool", "memory", "--storage", storage}, "")
			b.rootStorage = "thin"
			r := b.router()
			r.LocalHost = "a"
			out, progress, err := run(r, "migrate", "vm", "--to", "b", "--storage", storage, mode, "--pool", "memory")
			if err != nil || !b.job.DiskSets || b.job.Storage != storage || b.job.Pool != "memory" {
				t.Fatalf("job=%+v events=%v err=%v", b.job, b.events, err)
			}
			rounds := 2
			if mode == "--prepare" {
				if b.count("a/prepare") != 0 || !strings.Contains(out, "storage="+storage) {
					t.Fatal(out, b.events)
				}
				for _, action := range []string{"sync", "commit"} {
					_, report, err := run(r, "migrate", action, "a/vm")
					if err != nil {
						t.Fatal(action, b.events, err)
					}
					progress += report
				}
				rounds = 4
			}
			for event, want := range map[string]int{"b/check-storage": rounds, "a/send-disk": rounds, "b/receive-disk": rounds, "a/portable": 0, "a/metadata": 1, "a/pre-remove": 1, "b/start": 1} {
				if b.count(event) != want {
					t.Errorf("want %d %s: %v", want, event, b.events)
				}
			}
			for line, want := range map[string]int{
				"disk=root method=full read=1000 bytes written=800 bytes elapsed=1s": rounds,
				"disk=data method=delta read=300 bytes written=42 bytes elapsed=1ms": rounds,
				"disk set stream 1234 bytes":                                         rounds - 1,
				"final-stream=1234 bytes":                                            1,
				"transfer and verification":                                          rounds,
			} {
				if strings.Count(progress, line) != want {
					t.Errorf("want %d occurrences of %q: %s", want, line, progress)
				}
			}
		})
	}
}

func TestMigrationDiskSetNegotiation(t *testing.T) {
	for _, failure := range []string{"no-sets-a", "no-sets-b", "lost-storage"} {
		t.Run(failure, func(t *testing.T) {
			policy := []string{"--fixed-memory", "--storage", "thick"}
			b := newMigrationBackend(t, policy, failure)
			_, _, err := run(b.router(), append([]string{"migrate", "a/vm", "--to", "b", "--pre-copy"}, policy...)...)
			if err == nil || !strings.Contains(err.Error(), "source not prepared") || b.count("a/prepare") != 0 || b.count("a/disk-prepare") != 0 {
				t.Fatal(b.events, err)
			}
			if failure == "lost-storage" {
				return
			}
			b = newMigrationBackend(t, nil, failure)
			_, progress, err := run(b.router(), "migrate", "a/vm", "--to", "b", "--pre-copy")
			if err != nil || b.job.DiskSets || !strings.Contains(progress, "rootfs stream") || b.count("a/send-disk") != 2 {
				t.Fatal(b.events, progress, err)
			}
		})
	}
	b := newMigrationBackend(t, nil, "")
	r := b.router()
	if _, _, err := run(r, "migrate", "a/vm", "--to", "b", "--prepare"); err != nil || !b.job.DiskSets {
		t.Fatal(b.job, err)
	}
	b.failure = "no-sets-b"
	if _, _, err := run(r, "migrate", "commit", "a/vm"); err == nil || !strings.Contains(err.Error(), "disk set") || b.count("a/prepare") != 0 {
		t.Fatal(b.events, err)
	}
}

func TestMigrationReusesSharedBase(t *testing.T) {
	backend := newMigrationBackend(t, nil, "")
	r := backend.router()
	for _, name := range []string{"vm-one", "vm-two"} {
		if out, stderr, err := run(r, "migrate", "a/"+name, "--to", "b"); err != nil || !strings.Contains(out, "b/"+name) {
			t.Fatalf("out=%s stderr=%s err=%v", out, stderr, err)
		}
	}
	for event, want := range map[string]int{"a/check": 2, "b/check": 4, "a/prepare": 2, "a/disk-prepare": 2, "b/base-present": 2, "a/send-base": 1, "b/receive-base": 1, "a/send-disk": 2, "b/receive-disk": 2, "a/metadata": 2, "b/import": 2, "a/complete": 2, "b/confirm-series": 2, "a/cleanup": 2, "b/start": 2} {
		if got := backend.count(event); got != want {
			t.Errorf("%s count=%d want=%d; events=%v", event, got, want, backend.events)
		}
	}
	if backend.tokens["vm-one"] == backend.tokens["vm-two"] {
		t.Error("distinct VM migrations reused a transfer token")
	}
}

func TestMigrationRequiresNativeCapabilityBeforePrepare(t *testing.T) {
	for _, host := range []string{"a", "b"} {
		t.Run(host, func(t *testing.T) {
			backend := newMigrationBackend(t, nil, "check-"+host)
			_, _, err := run(router(backend.run), "migrate", "a/vm", "--to", "b")
			if err == nil || !strings.Contains(err.Error(), "check failed") || backend.count(host+"/check") != 1 {
				t.Fatalf("missing capability must fail preflight: events=%v err=%v", backend.events, err)
			}
			for _, event := range []string{"a/prepare", "a/disk-prepare", "a/send-base", "a/send-disk", "b/import", "a/complete", "a/start", "b/start"} {
				if backend.count(event) != 0 {
					t.Errorf("capability failure must not mutate either host: events=%v", backend.events)
				}
			}
		})
	}
}

func TestMigrationRequiresDirectRouteBeforePrepare(t *testing.T) {
	for _, failure := range []string{"send-probe", "receive-probe"} {
		backend := newMigrationBackend(t, nil, failure)
		_, _, err := run(router(backend.run), "migrate", "a/vm", "--to", "b")
		if err == nil || !strings.Contains(err.Error(), "source not prepared") || backend.count("a/prepare") != 0 {
			t.Fatalf("%s: %v, %v", failure, err, backend.events)
		}
	}
}

func TestLegacyMigrationRunnerRejectedBeforePrepare(t *testing.T) {
	for _, host := range []string{"a", "b"} {
		backend := newMigrationBackend(t, nil, "legacy-"+host)
		_, _, err := run(router(backend.run), "migrate", "a/vm", "--to", "b")
		if err == nil || !strings.Contains(err.Error(), "direct Btrfs") || backend.count("a/prepare") != 0 {
			t.Fatalf("legacy host %s: %v, %v", host, err, backend.events)
		}
	}
}

func TestReservedIdentityWrapper(t *testing.T) {
	r := router(func(front.Host, []string, io.Reader, io.Writer) error {
		t.Fatal("must not contact backend")
		return nil
	})
	for _, args := range [][]string{{"forward", "fake"}, {"--json", "--host", "a", "forward", "fake"}, {"migration-stream"}, {"migration-disk", "import"}} {
		if _, _, err := run(r, args...); err == nil || !strings.Contains(err.Error(), "reserved") {
			t.Fatal(err)
		}
	}
}

func TestOffsiteBackendSelection(t *testing.T) {
	r := router(func(h front.Host, args []string, _ io.Reader, out io.Writer) error {
		if reflect.DeepEqual(args, []string{"--json", "help"}) {
			_, err := io.WriteString(out, `{}`)
			return err
		}
		if reflect.DeepEqual(args, []string{"--json", "list", "--all"}) {
			_, err := fmt.Fprintf(out, `{"instances":[{"name":%q}]}`, h.Name+"-vm")
			return err
		}
		_, err := fmt.Fprint(out, h.Name, ":", strings.Join(args, " "))
		return err
	})
	for _, cmd := range []string{"backup list b-vm", "backup create b-vm --store remote", "backup delete b-vm id"} {
		if out, _, err := run(r, strings.Fields(cmd)...); err != nil || out != "b:"+cmd {
			t.Errorf("%s should resolve by VM: %q, %v", cmd, out, err)
		}
	}
	help, _, err := run(r, "--json", "help")
	if err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{
		"list deleted --store remote", "restore id new --store remote", "verify id --store remote", "restore-test id --store remote",
		"vacuum --store remote --keep-days 7", "status job", "watch job",
		"purge --store remote --instance-id 01d5dbaf-90a3-43c5-a3c3-431590e772fd --confirm --wait",
	} {
		args := strings.Fields("backup " + action)
		if _, _, err := run(r, args...); err == nil || !strings.Contains(err.Error(), "requires --host") {
			t.Errorf("%s: expected host requirement, got %v", action, err)
		}
		if out, _, err := run(r, append(args, "--host", "b")...); err != nil || out != "b:backup "+action {
			t.Errorf("%s: %q %v", action, out, err)
		}
		command := "backup " + args[1]
		if args[1] == "list" {
			command += " --store"
		}
		if !strings.Contains(help, `"`+command+`"`) {
			t.Errorf("missing host requirement for %s: %s", action, help)
		}
	}
}

func TestBackendArgumentContracts(t *testing.T) {
	for _, tc := range []struct{ args, want []string }{
		{[]string{"upgrade", "a/demo"}, []string{"upgrade", "demo"}},
		{[]string{"upgrade", "a/demo", "--rollback"}, []string{"upgrade", "demo", "--rollback"}},
		{[]string{"backup", "create", "a/demo"}, []string{"backup", "create", "demo"}},
		{[]string{"backup", "list", "a/demo"}, []string{"backup", "list", "demo"}},
		{[]string{"backup", "create", "a/demo", "--store", "remote"}, []string{"backup", "create", "demo", "--store", "remote"}},
		{[]string{"backup", "list", "a/gone", "--store", "remote"}, []string{"backup", "list", "gone", "--store", "remote"}},
		{[]string{"backup", "delete", "a/demo", "backup-id"}, []string{"backup", "delete", "demo", "backup-id"}},
		{[]string{"disk", "offload", "a/demo"}, []string{"disk", "offload", "demo"}},
		{[]string{"disk", "hydrate", "a/demo"}, []string{"disk", "hydrate", "demo"}},
		{[]string{"logs", "-f", "a/demo", "serial"}, []string{"logs", "-f", "demo", "serial"}},
		{[]string{"logs", "serial", "--follow", "a/demo"}, []string{"logs", "serial", "--follow", "demo"}},
		{[]string{"import", "--host", "a"}, []string{"import"}},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			var got []string
			r := router(func(h front.Host, args []string, _ io.Reader, _ io.Writer) error {
				if h.Name != "a" {
					t.Errorf("host=%s", h.Name)
				}
				got = append([]string(nil), args...)
				return nil
			})
			if _, _, err := run(r, tc.args...); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %q want %q", got, tc.want)
			}
		})
	}
}

func TestNodeListShowsBudgetsAndUnavailableHosts(t *testing.T) {
	r := router(func(h front.Host, args []string, _ io.Reader, out io.Writer) error {
		if !reflect.DeepEqual(args, []string{"--json", "status"}) {
			return errors.New("node list must use authorized backend status")
		}
		if h.Name == "b" {
			return errors.New("offline")
		}
		_, err := io.WriteString(out, `{"hostname":"srv-a","cpu":{"load_1m":1.25},"instances":{"running":2,"total":5},"capacity":[{"resource":"cpu","allocated":6,"budget":8},{"resource":"memory","allocated":3221225472,"budget":8589934592},{"resource":"disk","allocated":10737418240,"budget":107374182400,"filesystem":{"available":75161927680}}]}`)
		return err
	})
	out, stderr, err := run(r, "node", "list")
	if err == nil || !strings.Contains(stderr, "offline") {
		t.Fatalf("partial node failure not reported: %s %v", stderr, err)
	}
	for _, want := range []string{"a", "b", "ERROR:", "6 / 8", "2 / 5", "1.25", "3.0 GiB / 8.0 GiB", "10.0 GiB / 100.0 GiB", "70.0 GiB"} {
		if !strings.Contains(out, want) {
			t.Fatalf("node overview missing %q:\n%s", want, out)
		}
	}
	jsonOut, _, err := run(r, "--json", "node", "list")
	var result struct {
		Hosts []front.Result `json:"hosts"`
	}
	if err == nil || json.Unmarshal([]byte(jsonOut), &result) != nil || len(result.Hosts) != 2 || result.Hosts[0].Error != "" || result.Hosts[1].Error == "" {
		t.Fatalf("invalid partial JSON result: %s %v", jsonOut, err)
	}
	if _, _, err := run(r, "node", "list", "--host", "a"); err != nil {
		t.Fatalf("explicit host should not depend on offline hosts: %v", err)
	}
}

func TestBoundOrbRoutesPreserveIdentityAndRequest(t *testing.T) {
	for _, args := range [][]string{
		{"start", "orb-name", "--expect", "request", "uuid", "created", "backend", "image"},
		{"stop", "orb-name", "--expect", "request", "uuid", "created", "backend", "image"},
		{"orb", "bootstrap", "orb-name", "--expect", "request", "uuid", "created", "backend", "image"},
		{"delete", "orb-name", "--expect", "request", "uuid", "created", "backend", "image"},
		{"cleanup-receipt", "request"},
		{"cleanup-receipt", "--instance", "uuid"},
		{"operation-result", "request"},
		{"operation-cancel", "request", "orb-name", "stop", "uuid", "created", "backend", "image"},
	} {
		calls := 0
		r := router(func(h front.Host, got []string, _ io.Reader, _ io.Writer) error {
			calls++
			if h.Name != "b" || !reflect.DeepEqual(got, args) {
				t.Fatalf("forwarded %s %q, want b %q", h.Name, got, args)
			}
			return nil
		})
		if _, _, err := run(r, append(append([]string{}, args...), "--host", "b")...); err != nil {
			t.Fatal(err)
		}
		if calls != 1 {
			t.Fatal("unexpected routing", calls)
		}
		if args[0] == "delete" || args[0] == "cleanup-receipt" || strings.HasPrefix(args[0], "operation-") {
			if _, _, err := run(r, args...); err == nil {
				t.Fatal("receipt command routed without host")
			}
		}
	}
	r := router(func(front.Host, []string, io.Reader, io.Writer) error {
		t.Fatal("removed delete-proof command reached a backend")
		return nil
	})
	if _, _, err := run(r, "--host", "b", "delete-proof", "request", "orb-name", "uuid", "created", "backend", "image"); err == nil {
		t.Fatal("removed delete-proof command accepted")
	}
}
