// Package front routes authenticated commands without maintaining a VM registry.
package front

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/google/uuid"

	"srv/internal/format"
	"srv/internal/host"
	"srv/internal/identity"
	"srv/internal/model"
	"srv/internal/transfer"
	"srv/internal/vmrunner"
)

// errNoEligibleHost means placement refused a create before any host received it.
var errNoEligibleHost = errors.New("no eligible host")

type Host struct {
	Name             string `json:"name"`
	Address          string `json:"address"`
	HostKey          string `json:"host_key"`
	SourceMigrations bool   `json:"source_migrations,omitempty"`
}
type Config struct {
	Hostname      string             `json:"hostname"`
	DataDir       string             `json:"data_dir"`
	ListenAddr    string             `json:"listen_addr"`
	AllowedUsers  []string           `json:"allowed_users"`
	Hosts         []Host             `json:"hosts"`
	ProviderNodes identity.Providers `json:"provider_nodes,omitempty"`
}

// Transport must terminate streams when ctx is cancelled and report remote exit failures.
type Transport interface {
	Run(context.Context, Host, model.Actor, []string, io.Reader, io.Writer, io.Writer) error
}
type Router struct {
	LocalHost        string
	Hosts            []Host
	Transport        Transport
	Timeout          time.Duration
	LocalInstance    func(context.Context, model.Actor, string) (model.Instance, error)
	activeMigrations sync.Map
	schedules        *syncSchedules
}
type Result struct {
	Host  string          `json:"host"`
	Data  json.RawMessage `json:"data,omitempty"`
	Error string          `json:"error,omitempty"`
}

func (r *Router) query(ctx context.Context, h Host, a model.Actor, args []string) (json.RawMessage, error) {
	d := r.Timeout
	if d == 0 {
		d = 5 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	return r.commandJSON(ctx, h, a, args)
}

func (r *Router) commandJSON(ctx context.Context, h Host, a model.Actor, args []string) (json.RawMessage, error) {
	var b bytes.Buffer
	var e bytes.Buffer
	err := r.Transport.Run(ctx, h, a, args, nil, &b, &e)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", err, e.String())
	}
	if !json.Valid(b.Bytes()) {
		return nil, fmt.Errorf("invalid backend JSON")
	}
	return b.Bytes(), nil
}
func (r *Router) all(ctx context.Context, a model.Actor, args []string) []Result {
	out := make([]Result, len(r.Hosts))
	var wg sync.WaitGroup
	for i, h := range r.Hosts {
		wg.Add(1)
		go func(i int, h Host) {
			defer wg.Done()
			data, err := r.query(ctx, h, a, args)
			out[i] = Result{Host: h.Name, Data: data}
			if err != nil {
				out[i].Error = err.Error()
			}
		}(i, h)
	}
	wg.Wait()
	return out
}
func (r *Router) host(name string) (Host, error) {
	for _, h := range r.Hosts {
		if h.Name == name {
			return h, nil
		}
	}
	return Host{}, fmt.Errorf("unknown host %q", name)
}
func (r *Router) resolve(ctx context.Context, a model.Actor, name string) (Host, string, error) {
	if h, n, ok := strings.Cut(name, "/"); ok {
		host, err := r.host(h)
		if n == "" || strings.Contains(n, "/") {
			err = fmt.Errorf("invalid canonical name")
		}
		return host, n, err
	}
	var matches []Host
	for _, res := range r.all(ctx, a, []string{"--json", "list", "--all"}) {
		if res.Error != "" {
			return Host{}, "", fmt.Errorf("cannot resolve %s: host %s: %s", name, res.Host, res.Error)
		}
		var p struct {
			Instances []struct {
				Name           string `json:"name"`
				HA             string `json:"ha"`
				MigrationPhase string `json:"migration_phase"`
			} `json:"instances"`
		}
		if err := json.Unmarshal(res.Data, &p); err != nil {
			return Host{}, "", err
		}
		for _, v := range p.Instances {
			if v.Name == name && v.MigrationPhase != "completed" && (v.HA == "" || v.HA == "owned") {
				h, _ := r.host(res.Host)
				matches = append(matches, h)
			}
		}
	}
	if len(matches) != 1 {
		return Host{}, "", fmt.Errorf("name %q resolves to %d hosts; use host/name", name, len(matches))
	}
	return matches[0], name, nil
}

type placement struct {
	Eligible bool   `json:"eligible"`
	Reason   string `json:"reason"`
	Memory   int64  `json:"memory_left_mib"`
	Disk     int64  `json:"disk_left_bytes"`
}

func (r *Router) choose(ctx context.Context, a model.Actor, args []string) (Host, error) {
	type candidate struct {
		h Host
		p placement
	}
	var candidates []candidate
	var failures []string
	for _, v := range r.all(ctx, a, append([]string{"--json", "placement"}, args...)) {
		var p placement
		if v.Error != "" {
			failures = append(failures, v.Host+": "+v.Error)
			continue
		}
		if err := json.Unmarshal(v.Data, &p); err != nil {
			continue
		}
		if p.Eligible {
			h, _ := r.host(v.Host)
			candidates = append(candidates, candidate{h, p})
		} else {
			failures = append(failures, v.Host+": "+p.Reason)
		}
	}
	sort.Slice(candidates, func(i, j int) bool {
		x, y := candidates[i], candidates[j]
		if x.p.Memory != y.p.Memory {
			return x.p.Memory > y.p.Memory
		}
		if x.p.Disk != y.p.Disk {
			return x.p.Disk > y.p.Disk
		}
		return x.h.Name < y.h.Name
	})
	if len(candidates) == 0 {
		return Host{}, fmt.Errorf("%w: %s", errNoEligibleHost, strings.Join(failures, "; "))
	}
	return candidates[0].h, nil
}

var offsiteHostActions = []string{"restore", "verify", "restore-test", "vacuum", "purge", "status", "watch", "init", "schedule"}

type BackupRoute int

const (
	LocalBackup BackupRoute = iota
	OffsiteVM
	OffsiteList // The VM may be gone: require --host or HOST/NAME.
	OffsiteHost
)

// ClassifyBackup keeps frontend routing and backend admin checks in sync.
func ClassifyBackup(args []string) BackupRoute {
	if len(args) < 2 || args[0] != "backup" {
		return LocalBackup
	}
	if slices.Contains(offsiteHostActions, args[1]) {
		return OffsiteHost
	}
	if !slices.Contains(args[2:], "--store") {
		return LocalBackup
	}
	if args[1] == "list" {
		return OffsiteList
	}
	return OffsiteVM
}

// Run accepts argv, not shell text. --host is a frontend-only option.
func (r *Router) Run(ctx context.Context, a model.Actor, args []string, in io.Reader, out, stderr io.Writer) error {
	var hostName string
	var clean []string
	asJSON := false
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--host":
			i++
			if i == len(args) || args[i] == "" || hostName != "" {
				return fmt.Errorf("--host requires one nonempty value")
			}
			hostName = args[i]
		case strings.HasPrefix(args[i], "--host="):
			if hostName != "" || args[i] == "--host=" {
				return fmt.Errorf("--host requires one nonempty value")
			}
			hostName = strings.TrimPrefix(args[i], "--host=")
		case args[i] == "--json":
			asJSON = true
		default:
			clean = append(clean, args[i])
		}
	}
	args = clean
	if len(args) == 0 {
		return fmt.Errorf("command required")
	}
	cmd := args[0]
	if cmd == "create" {
		cmd, args[0] = "new", "new"
	}
	orb := cmd == "orb"
	if orb {
		if len(args) < 2 || (args[1] != "new" && args[1] != "list" && args[1] != "bootstrap") {
			return fmt.Errorf("usage: orb new NAME [options] | orb list | orb bootstrap NAME")
		}
		args = args[1:]
		cmd = args[0]
		if cmd == "bootstrap" && ((len(args) != 2 && len(args) != 8) || asJSON) {
			return fmt.Errorf("usage: orb bootstrap NAME (without --json)")
		}
	}
	if cmd == "help" && hostName == "" && !asJSON {
		if len(args) > 1 {
			return fmt.Errorf("use help COMMAND [ACTION] --host HOST for backend permissions")
		}
		_, err := fmt.Fprintf(out, `srv-front: [--json] COMMAND [--host HOST]

help [COMMAND [ACTION]] --host HOST   Backend syntax and your permissions
--json help                           Discover commands and permissions per host
node list                            Server CPU, RAM and disk overview
list / status                        Query all hosts
new NAME [--storage POOL|btrfs] ...   Automatically choose a host (alias: create; --storage requires admin)
disk move NAME --storage POOL|btrfs   Move a stopped VM's system disk (admin only)
inspect / start / stop / restart NAME Route to the owning host
resize / fsck / delete NAME           Manage a VM
policy NAME [options]                 Show or change VM restart and shutdown policy
volume ACTION NAME [id] [options]     Manage VM data volumes
upgrade NAME [--rollback | --finalize] Upgrade, roll back, or discard the rollback disk
logs [-f] NAME [serial|firecracker]   Read or follow logs
backup create|list NAME               Manage backups on the owning host
backup delete NAME ID / restore NAME ID
backup create NAME --store STORE     Offsite backup on the owning host
backup list NAME --store STORE       Require --host or HOST/NAME
backup %s  Require --host
disk status|offload|hydrate|purge NAME Manage optional cold storage
export NAME / import --host HOST [--storage POOL|btrfs]  Stream portable VM artifacts
migrate NAME --to HOST [--cold | --pre-copy | --max-downtime DURATION] [--storage POOL|btrfs] [--bandwidth RATE]
migrate NAME --to HOST --prepare [--storage POOL|btrfs] [--sync-interval DURATION] [--max-downtime DURATION] [--bandwidth RATE]
migrate status|verify|sync|commit|abort HOST/NAME  Manage staged disk generations
migrate commit HOST/NAME --sparse                Allow local reboot on failure before release
migrate confirm-series HOST/NAME                Retry backup handoff after source completion
migrate abort HOST/NAME --job-id ID               Retry a pending cleanup from migrate status
pool / integration                    Require --host
project-template create|delete        Require --host
migration status|receipt NAME         Require --host

Use HOST/NAME when a name is ambiguous or another host is unavailable.
Use direct backend SSH for top/PTY and migration recovery mutations.
`, strings.Join(offsiteHostActions, "|"))
		return err
	}
	if cmd == "forward" || cmd == "migration-disk" || cmd == "migration-stream" {
		return fmt.Errorf("reserved command")
	}
	if cmd == "migration" && (len(args) != 3 || (args[1] != "status" && args[1] != "receipt") || hostName == "") {
		return fmt.Errorf("only migration status/receipt NAME --host HOST are supported; recovery mutations require direct backend access")
	}
	if cmd == "top" {
		return fmt.Errorf("top/PTY is not supported by srv-front")
	}
	if ((cmd == "list" || cmd == "status" || cmd == "help") && hostName == "") || cmd == "node" {
		queryArgs := append([]string{"--json"}, args...)
		if orb {
			queryArgs = append([]string{"--json", "orb"}, args...)
		}
		queryRouter := r
		if cmd == "node" {
			if len(args) != 2 || args[1] != "list" {
				return fmt.Errorf("usage: node list [--host HOST] [--json]")
			}
			queryArgs = []string{"--json", "status"}
			if hostName != "" {
				h, err := r.host(hostName)
				if err != nil {
					return err
				}
				queryRouter = &Router{Hosts: []Host{h}, Transport: r.Transport, Timeout: r.Timeout}
			}
		}
		results := queryRouter.all(ctx, a, queryArgs)
		var err error
		if asJSON {
			response := map[string]any{"hosts": results}
			if cmd == "help" {
				requiresHost := []string{"import", "pool", "integration", "project-template", "migration status", "migration receipt", "cleanup-receipt", "operation-result", "operation-cancel", "new --template", "delete --expect", "backup list --store"}
				for _, action := range offsiteHostActions {
					requiresHost = append(requiresHost, "backup "+action)
				}
				response["frontend"] = map[string]any{
					"commands":      []string{"node list [--host HOST]", "migrate NAME --to HOST [--cold | --pre-copy | --prepare [--sync-interval DURATION]] [--storage POOL|btrfs] [--max-downtime DURATION] [--bandwidth RATE] [--pool POOL | --fixed-memory] (no --json)", "migrate status|sync|commit|abort HOST/NAME", "migrate abort HOST/NAME --job-id ID"},
					"requires_host": requiresHost,
					"direct_only":   []string{"top", "migration prepare", "migration complete", "migration abort", "placement", "import-placement"},
				}
			}
			err = json.NewEncoder(out).Encode(response)
		} else if cmd == "node" {
			err = renderNodes(out, results)
		} else {
			err = renderAggregate(out, cmd, results)
		}
		for _, v := range results {
			if v.Error != "" {
				fmt.Fprintf(stderr, "%s: %s\n", v.Host, v.Error)
				err = fmt.Errorf("partial response: one or more hosts failed")
			}
		}
		return err
	}
	if cmd == "migrate" {
		if asJSON {
			return fmt.Errorf("migrate does not support --json")
		}
		return r.migrate(ctx, a, args, hostName, out, stderr, nil)
	}
	var h Host
	var err error
	switch cmd {
	case "new":
		for _, arg := range args[1:] {
			if orb && (arg == "--storage" || strings.HasPrefix(arg, "--storage=")) {
				return fmt.Errorf("--storage is only supported for VMs")
			}
			if (arg == "--template" || strings.HasPrefix(arg, "--template=")) && hostName == "" {
				return fmt.Errorf("new --template requires --host; templates are host-local")
			}
		}
		if len(args) < 2 || strings.HasPrefix(args[1], "-") {
			return fmt.Errorf("new requires NAME before its options")
		}
		if strings.Contains(args[1], "/") {
			canonical, n, e := r.resolve(ctx, a, args[1])
			if e != nil {
				return e
			}
			h = canonical
			args[1] = n
			if hostName != "" && hostName != h.Name {
				return fmt.Errorf("conflicting host")
			}
		} else if hostName == "" {
			h, err = r.choose(ctx, a, args[1:])
		}
	case "inspect", "start", "stop", "restart", "delete", "resize", "upgrade", "policy", "volume", "fsck", "restore", "backup", "disk", "logs", "export", "bootstrap", "wazuh":
		route := ClassifyBackup(args)
		if route == OffsiteHost {
			if hostName == "" {
				return fmt.Errorf("backup %s requires --host", args[1])
			}
			break
		}
		if cmd == "delete" && len(args) > 2 && args[2] == "--expect" && hostName == "" {
			return fmt.Errorf("delete --expect requires --host")
		}
		if cmd == "bootstrap" && !orb {
			return fmt.Errorf("use orb bootstrap NAME")
		}
		nameIndex := 1
		if cmd == "backup" || cmd == "disk" || cmd == "wazuh" || cmd == "volume" {
			nameIndex = 2
		}
		if cmd == "logs" {
			nameIndex = -1
			for i, arg := range args[1:] {
				if !strings.HasPrefix(arg, "-") && arg != "serial" && arg != "firecracker" {
					nameIndex = i + 1
					break
				}
			}
		}
		if nameIndex < 0 || len(args) <= nameIndex {
			return fmt.Errorf("%s requires name", cmd)
		}
		if route == OffsiteList && hostName == "" && !strings.Contains(args[nameIndex], "/") {
			return fmt.Errorf("backup list --store requires --host or HOST/NAME")
		}
		if hostName == "" || strings.Contains(args[nameIndex], "/") {
			h, args[nameIndex], err = r.resolve(ctx, a, args[nameIndex])
			if hostName != "" && hostName != h.Name {
				return fmt.Errorf("conflicting host")
			}
		}
	case "list", "status", "pool", "integration", "migration", "import", "project-template", "help", "cleanup-receipt", "operation-result", "operation-cancel":
		if hostName == "" {
			return fmt.Errorf("%s requires --host", cmd)
		}
	default:
		return fmt.Errorf("unsupported command %q", cmd)
	}
	if err != nil {
		return err
	}
	if h.Name == "" {
		h, err = r.host(hostName)
		if err != nil {
			return err
		}
	}
	if orb {
		args = append([]string{"orb"}, args...)
	}
	if asJSON {
		args = append([]string{"--json"}, args...)
	}
	if cmd == "new" {
		fmt.Fprintf(stderr, "host: %s\n", h.Name)
	}
	if cmd != "import" && !(orb && cmd == "bootstrap") {
		in = nil
	}
	if err = r.Transport.Run(ctx, h, a, args, in, out, stderr); err != nil {
		return fmt.Errorf("host %s: outcome may be uncertain; not retried: %w", h.Name, err)
	}
	return nil
}
func (r *Router) migrate(ctx context.Context, a model.Actor, args []string, override string, out, stderr io.Writer, scheduled *syncTask) (err error) {
	var operation, reference, destination, cleanupID string
	var expectedTarget, storage string
	var interval, budget time.Duration
	var bandwidth int64
	var cold bool
	var policy []string
	sparse := len(args) == 4 && args[1] == "commit" && args[3] == "--sparse" && scheduled == nil
	if sparse {
		operation, reference = "commit", args[2]
	} else if len(args) == 5 && args[1] == "abort" && args[3] == "--job-id" && args[4] != "" {
		operation, reference, cleanupID = args[1], args[2], args[4]
	} else if len(args) == 3 && slices.Contains([]string{"status", "verify", "sync", "commit", "abort", "confirm-series"}, args[1]) && args[2] != "--to" {
		operation, reference = args[1], args[2]
	} else if len(args) >= 4 && args[2] == "--to" {
		reference, destination = args[1], args[3]
		for i := 4; i < len(args); i++ {
			flag := args[i]
			switch flag {
			case "--expect-target-key":
				i++
				if r.LocalHost == "" || i == len(args) || args[i] == "" || expectedTarget != "" {
					return errors.New("invalid expected destination key")
				}
				expectedTarget = args[i]
			case "--prepare", "--pre-copy", "--cold":
				if cold || operation != "" {
					return errors.New("choose one migration mode")
				}
				if flag == "--prepare" {
					operation = "prepare"
				} else if flag == "--pre-copy" {
					operation = "auto"
				} else {
					cold = true
				}
			case "--bandwidth":
				i++
				if i == len(args) || bandwidth != 0 {
					return errors.New("specify --bandwidth once with a positive rate")
				}
				bandwidth, err = transfer.ParseRate(args[i])
				if err != nil || bandwidth <= 0 {
					return errors.New("--bandwidth requires a positive rate, e.g. 50MiB/s")
				}
			case "--sync-interval", "--max-downtime":
				i++
				if i == len(args) {
					return fmt.Errorf("%s requires a duration", flag)
				}
				value, e := time.ParseDuration(args[i])
				if e != nil || value <= 0 {
					return fmt.Errorf("%s requires a positive duration", flag)
				}
				if flag == "--sync-interval" {
					if interval != 0 || value < time.Second || value > 30*24*time.Hour {
						return errors.New("specify --sync-interval once, between 1s and 720h")
					}
					interval = value
				} else {
					if budget != 0 {
						return errors.New("duplicate --max-downtime")
					}
					budget = value
				}
			case "--storage":
				i++
				if i == len(args) || storage != "" || args[i] == "" || strings.HasPrefix(args[i], "-") {
					return errors.New("specify --storage once with a pool alias or btrfs")
				}
				storage = args[i]
			case "--pool":
				i++
				if i == len(args) {
					return errors.New("--pool requires a name")
				}
				policy = append(policy, flag, args[i])
			case "--fixed-memory":
				policy = append(policy, flag)
			default:
				return fmt.Errorf("unknown migration option %s", flag)
			}
		}
		if interval != 0 && operation != "prepare" {
			return errors.New("--sync-interval requires --prepare")
		}
		if budget != 0 && cold {
			return errors.New("--cold cannot enforce --max-downtime")
		}
		if budget != 0 && operation == "" {
			operation = "auto"
		}
	} else {
		return fmt.Errorf("usage: migrate NAME --to HOST [--cold | --pre-copy | --prepare [--sync-interval DURATION]] [--storage POOL|btrfs] [--max-downtime DURATION] [--bandwidth RATE] [--pool TARGET_POOL | --fixed-memory] or migrate status|sync|commit|abort HOST/NAME")
	}
	pool := ""
	fixed := false
	if len(policy) == 1 && policy[0] == "--fixed-memory" {
		fixed = true
	} else if len(policy) == 2 && policy[0] == "--pool" && policy[1] != "" && !strings.HasPrefix(policy[1], "--") {
		pool = policy[1]
	} else if len(policy) != 0 {
		return fmt.Errorf("specify either --pool TARGET_POOL or --fixed-memory")
	}
	if r.LocalHost != "" {
		if override != "" && override != r.LocalHost {
			return errors.New("migration must run on the source host")
		}
		override = r.LocalHost
	}
	if override != "" && !strings.Contains(reference, "/") {
		reference = override + "/" + reference
	}
	source, name, err := r.resolve(ctx, a, reference)
	if err != nil {
		return err
	}
	if override != "" && override != source.Name {
		return fmt.Errorf("conflicting source host")
	}
	// Delegated commands queue only at the source, alongside scheduled syncs.
	if r.LocalHost == "" && source.SourceMigrations {
		forward := slices.Clone(args)
		if destination != "" {
			target, err := r.host(destination)
			if err != nil {
				return err
			}
			forward[1] = name
			forward = append(forward, "--expect-target-key", target.pinDigest())
		} else {
			forward[2] = name
		}
		return r.Transport.Run(ctx, source, a, forward, nil, out, stderr)
	}
	if interval != 0 && r.schedules == nil {
		return errors.New("periodic sync requires migration on the source host")
	}
	session := preCopySession{router: r, actor: a, source: source, name: name, scheduled: scheduled != nil}
	if cleanupID != "" {
		session.job = model.PreCopy{ID: cleanupID, Aborting: true}
	}
	if operation == "status" {
		return session.list(ctx, out)
	}
	if operation == "confirm-series" {
		data, err := r.query(ctx, source, a, []string{"--json", "migration", "status", name})
		if err != nil {
			return err
		}
		var completed struct {
			model.Migration
			Series string `json:"backup_series_id"`
		}
		if json.Unmarshal(data, &completed) != nil || completed.Phase != "completed" || completed.InstanceID == "" || completed.Token == "" || completed.Series == "" {
			return errors.New("no completed source handoff")
		}
		target, err := r.host(completed.Target)
		if err != nil {
			return err
		}
		data, err = r.query(ctx, target, a, []string{"--json", "migration", "receipt", name, completed.Token})
		if err != nil {
			return err
		}
		var receipt model.ImportReceipt
		if json.Unmarshal(data, &receipt) != nil || receipt.Phase != "imported" || receipt.Token != completed.Token || receipt.SourceInstanceID != completed.InstanceID || receipt.BackupSeriesID != completed.Series || receipt.InstanceID == "" || receipt.InstanceID == completed.InstanceID {
			return errors.New("target backup series receipt mismatch")
		}
		_, err = r.commandJSON(ctx, target, a, []string{"--json", "migration", "confirm-series", name, completed.Token, completed.InstanceID, receipt.InstanceID})
		return err
	}
	existing := operation == "sync" || operation == "commit" || operation == "abort" || operation == "verify"
	if scheduled == nil {
		var bind *preCopySession
		if existing {
			bind = &session
		}
		unlock, e := r.lockMigration(ctx, source.Name+"/"+name, bind)
		if e != nil {
			return e
		}
		defer unlock()
	}
	if existing {
		if err := session.advance(ctx, "pre-status"); err != nil {
			return err
		}
		if scheduled != nil && (session.job.ID != scheduled.ID || session.job.Interval == 0 || !session.job.Phase().Active()) {
			return r.schedules.remove(scheduled.ID)
		}
		if operation != "abort" && session.job.Interval > 0 {
			if r.schedules == nil || session.job.Scheduler != r.schedules.binding(&session) {
				return errors.New("resume periodic sync on the source host with the original login")
			}
			if err := r.checkScheduledStart(ctx, &session); err != nil {
				return err
			}
		}
		if sparse && (!session.job.Sparse || session.job.Inventory == "") {
			return errors.New("--sparse requires a new packed pre-copy on compatible hosts")
		}
		if operation == "commit" && session.job.Interval > 0 {
			if err := session.advance(ctx, "pre-pause"); err != nil {
				return err
			}
			if r.schedules != nil {
				if err := r.schedules.remove(session.job.ID); err != nil {
					return err
				}
			}
		}
		budget = session.job.Budget
		bandwidth = session.job.Bandwidth
		storage = session.job.Storage
		destination, pool, fixed = session.job.Target, session.job.Pool, session.job.Fixed
		if fixed {
			policy = []string{"--fixed-memory"}
		} else if pool != "" {
			policy = []string{"--pool", pool}
		}
	}
	if storage != "" {
		policy = append(policy, "--storage", storage)
	}
	if operation == "abort" {
		if err := session.remove(ctx); err != nil {
			return err
		}
		fmt.Fprintf(out, "pre-copy removed: %s/%s\n", source.Name, name)
		return nil
	}
	target, err := r.host(destination)
	if err != nil {
		return err
	}
	if source.Name == target.Name {
		return fmt.Errorf("source and target are identical")
	}
	if expectedTarget != "" && expectedTarget != target.pinDigest() {
		return errors.New("frontend and source disagree on destination host key")
	}
	session.target = target
	if session.job.ID != "" && session.job.HostKey != target.HostKey {
		return errors.New("pre-copy target host key changed")
	}
	if operation == "verify" {
		if session.indexed() && session.job.Confirmed == "" && session.job.Pending != "" {
			return errors.New("no confirmed parent; if the first snapshot expired, abort and prepare again")
		}
		if !session.indexed() || session.job.Confirmed == "" {
			return errors.New("no confirmed indexed disk set")
		}
		if err := session.verify(ctx, "index-refresh", session.job.Confirmed, 0, out); err != nil {
			return err
		}
		if session.job.Pending != "" {
			if err := session.advance(ctx, "pre-retire-pending"); err != nil {
				return err
			}
			fmt.Fprintln(out, "discarding unfinished round; run migrate sync to take a fresh snapshot")
		}
		return session.prune(ctx)
	}
	data, err := r.query(ctx, source, a, []string{"--json", "inspect", name})
	if err != nil {
		return err
	}
	var inspect struct {
		Instance struct {
			ID      string `json:"id"`
			Owner   string `json:"created_by_user"`
			State   string `json:"state"`
			Kind    string `json:"kind"`
			Image   string `json:"image"`
			CPUs    int64  `json:"vcpu_count"`
			RAM     int64  `json:"memory_mib"`
			Disk    int64  `json:"rootfs_size_bytes"`
			Storage string `json:"rootfs_storage"`
			Pool    string `json:"memory_pool"`
			Mode    string `json:"memory_mode"`
		}
		Integrations []json.RawMessage `json:"integrations"`
	}
	if err = json.Unmarshal(data, &inspect); err != nil {
		return err
	}
	v := inspect.Instance
	if v.Storage != "" && v.Storage != "btrfs" && storage == "" {
		return errors.New("managed root requires --storage POOL or --storage btrfs")
	}
	if storage != "" && v.Kind == model.KindOrb {
		return errors.New("--storage requires a VM")
	}
	if operation != "" && (v.State != model.StateReady || v.Kind != model.KindVM) {
		return errors.New("pre-copy requires a ready VM")
	}
	if session.job.ID != "" && session.job.InstanceID != v.ID {
		return errors.New("pre-copy source changed")
	}
	if len(inspect.Integrations) > 0 {
		return fmt.Errorf("migration of integrations is not supported")
	}
	if (v.Pool != "" || v.Mode == "pool") && pool == "" && !fixed {
		return fmt.Errorf("pooled source requires --pool TARGET_POOL or --fixed-memory")
	}
	if v.ID == "" || v.Image == "" || v.CPUs <= 0 || v.RAM <= 0 || v.Disk <= 0 {
		return fmt.Errorf("source inspect lacks migration shape")
	}
	preflight := []string{"--json", "import-placement", name, "--image", v.Image, "--cpus", fmt.Sprint(v.CPUs), "--ram", fmt.Sprintf("%dMiB", v.RAM), "--rootfs-size", fmt.Sprintf("%dB", v.Disk)}
	if pool != "" {
		preflight = append(preflight, "--pool", pool)
	}
	token := uuid.NewString()
	q := vmrunner.MigrationDiskRequest{Action: "check", DirectBtrfs: true, BoundReceipts: true, Name: name, InstanceID: v.ID, Token: token, Bandwidth: bandwidth}
	var rootRates model.MigrationRootRates
	var logReserve int64
	checkPlacement := func(packed bool, estimate int64) error {
		measure := q
		measure.Action = "remaining-bytes"
		measure.SparseLive = packed
		data, err := r.query(ctx, source, a, migrationDiskArgs(measure))
		if err != nil {
			return err
		}
		var remaining int64 = -1
		if json.Unmarshal(data, &remaining) != nil || remaining < 0 {
			return errors.New("invalid source migration payload size")
		}
		flag := "--remaining-bytes"
		if packed {
			flag = "--pack-bytes"
			logReserve = remaining
			if estimate < 0 || estimate > math.MaxInt64-remaining {
				return errors.New("invalid pack estimate")
			}
			remaining += estimate
		}
		args := append(preflight, flag, fmt.Sprint(remaining))
		if v.Owner != "" {
			args = append(args, "--artifact-owner", v.Owner)
		}
		data, err = r.query(ctx, target, a, args)
		if err != nil {
			return err
		}
		var p placement
		if err := json.Unmarshal(data, &p); err != nil {
			return err
		}
		if !p.Eligible {
			return fmt.Errorf("target ineligible: %s", p.Reason)
		}
		if storage != "" {
			// A legacy receiver must fail here, before source shutdown.
			data, err := r.commandJSON(ctx, target, a, []string{"migration-disk", "check-storage", name, storage, fmt.Sprint(v.Disk)})
			if err != nil {
				return err
			}
			var support struct {
				PortableRoot bool                     `json:"portable_root"`
				RootRates    model.MigrationRootRates `json:"root_rates"`
			}
			if json.Unmarshal(data, &support) != nil || !support.PortableRoot {
				return errors.New("target lacks portable root support")
			}
			if budget > 0 && storage != "btrfs" {
				if missing := support.RootRates.Missing(); missing != "" {
					return fmt.Errorf("cannot estimate downtime for disk=rootfs pool=%s: unknown %s rate", storage, missing)
				}
				if session.job.ID != "" && session.job.RootRates != support.RootRates {
					return fmt.Errorf("target I/O limits changed for disk=rootfs pool=%s; abort and prepare again", storage)
				}
				rootRates = support.RootRates
			}
		}
		return nil
	}
	sparsePacks := operation != "" && (!existing || session.job.Sparse)
	diskSets := true
	mode := "incremental"
	var binding string
	for _, h := range []Host{source, target} {
		probe := q
		probe.CheckVolumes = sparsePacks && h.Name == source.Name && (v.Storage == "" || v.Storage == "btrfs") && (storage == "" || storage == "btrfs")
		capabilities, err := r.commandJSON(ctx, h, a, migrationDiskArgs(probe))
		if err != nil {
			return fmt.Errorf("host %s native migration unavailable (source not prepared): %w", h.Name, err)
		}
		var result struct {
			vmrunner.MigrationDiskResult
			Binding string `json:"offsite_binding"`
		}
		if json.Unmarshal(capabilities, &result) != nil || !result.DirectBtrfs || !result.SerializedPayload {
			return fmt.Errorf("host %s requires direct Btrfs migration support (source not prepared)", h.Name)
		}
		if !result.PeerMigration || !result.BoundReceipts {
			return fmt.Errorf("host %s lacks authenticated migration start support (source not prepared)", h.Name)
		}
		if h.Name == source.Name {
			binding = result.Binding
			if binding != "disabled" {
				if _, err := hex.DecodeString(binding); err != nil || len(binding) != 64 || strings.ToLower(binding) != binding {
					return errors.New("unknown source offsite store or policy (source not prepared)")
				}
			}
		} else if binding != result.Binding {
			return errors.New("offsite store or policy mismatch (source not prepared)")
		}
		sparsePacks = sparsePacks && result.SparsePacks && result.DiskSets
		if bandwidth != 0 && !result.BandwidthSupport {
			return fmt.Errorf("host %s lacks --bandwidth support (source not prepared)", h.Name)
		}
		if h.Name == target.Name && !result.CutoverAdmission && (operation == "" || operation == "commit" || operation == "auto") {
			return fmt.Errorf("host %s lacks cutover admission (source not prepared)", h.Name)
		}
		if operation != "" && (!result.PreCopy || !result.Generations || (budget != 0 || interval != 0) && !result.BudgetSupport) {
			return fmt.Errorf("host %s lacks Btrfs pre-copy support (source not prepared)", h.Name)
		}
		if result.BlockVerify != "incremental" && result.BlockVerify != "shadow" {
			mode = ""
		} else if mode != "" && result.BlockVerify == "shadow" {
			mode = "shadow"
		}
		if operation != "" && !result.DiskSets {
			if storage != "" || session.job.DiskSets {
				return fmt.Errorf("host %s lacks disk set pre-copy support (source not prepared); use --cold", h.Name)
			}
			diskSets = false
		}
	}
	if existing && session.job.Sparse && !sparsePacks {
		return errors.New("sparse pack support changed; source remains online")
	}
	if err := checkPlacement(sparsePacks, 0); err != nil {
		return fmt.Errorf("migration placement failed (source not prepared): %w", err)
	}
	// Frontend reachability does not imply the source can dial the destination.
	// Exercise the same pinned SSH path and one-use ticket as a real transfer.
	probeSend, probeReceive := q, q
	probeSend.Action, probeReceive.Action = "send-probe", "receive-probe"
	if err := r.migrationStream(ctx, a, source, target, migrationDiskArgs(probeSend), migrationDiskArgs(probeReceive), io.Discard, stderr); err != nil {
		return fmt.Errorf("direct migration check %s -> %s failed (source not prepared): %w", source.Name, target.Name, err)
	}
	if operation != "" {
		if !diskSets {
			mode = ""
		}
		if session.indexed() && (mode == "" || mode == "shadow" && session.job.BlockVerify != "shadow") {
			return errors.New("block verification policy unavailable; source remains online")
		}
		if operation == "prepare" || operation == "auto" {
			session.job = model.PreCopy{InstanceID: v.ID, Target: target.Name, HostKey: target.HostKey, Pool: pool, Fixed: fixed, Storage: storage, RootRates: rootRates, DiskSets: diskSets, Interval: interval, Budget: budget, Bandwidth: bandwidth}
			session.job.BlockVerify = mode
			session.job.Sparse = sparsePacks
			if interval > 0 {
				session.job.Scheduler = r.schedules.binding(&session)
			}
		}
		// Commit takes one fresh live delta to check both parents and the
		// direct path before entering the stopped migration protocol.
		if operation == "commit" && !session.job.Phase().CanCutover() {
			return errors.New("finish pending pre-copy with migrate sync before commit")
		}
		if err := session.runRounds(ctx, operation, stderr); err != nil {
			return fmt.Errorf("pre-copy failed (source not prepared); check migrate status %s/%s: %w", source.Name, name, err)
		}
		if operation == "auto" {
			operation = "commit"
		}
		if operation != "commit" {
			session.status(ctx, out)
			return nil
		}
		token = session.job.ID
		q.Token, q.Previous = token, session.job.Confirmed
	}
	prepare := []string{"--json", "migration", "prepare", name, target.Name, token, "--expect", v.ID}
	if operation == "commit" {
		prepare = append(prepare, "--expect-start", session.job.StartID, "--expect-generation", q.Previous)
	}
	if sparse {
		prepare = append(prepare, "--sparse")
		q.SparseCutover = true
		q.EstimatedBytes = max(session.job.Sample.Bytes, session.job.Sample.PackWrites)
		if q.EstimatedBytes <= 0 {
			return errors.New("missing live pack measurement; source remains online")
		}
	}
	// A live round can consume target space while logs continue to grow.
	// Recheck both hosts before fencing, including for cold migrations.
	packed := session.job.Sparse && session.job.Inventory != ""
	if err := checkPlacement(packed, q.EstimatedBytes); err != nil {
		return fmt.Errorf("migration placement failed (source not prepared): %w", err)
	}
	if packed {
		q.OfflineBytes = logReserve
	}
	parentCtx := ctx
	transferCtx, cancelTransfer := context.WithCancelCause(parentCtx)
	defer cancelTransfer(nil)
	// Keep the two control connections independent: after the receipt,
	// losing one must not release the other or cancel the remaining RPCs.
	releaseTarget, err := r.reserveCutover(parentCtx, target, a, q, "reserve-cutover", cancelTransfer)
	if err != nil {
		return fmt.Errorf("cutover admission failed (source not prepared): %w", err)
	}
	// Reserve the source even for local transfers to exclude other payload writers.
	releaseSource, err := r.reserveCutover(parentCtx, source, a, q, "reserve-source", cancelTransfer)
	if err != nil {
		releaseTarget()
		return fmt.Errorf("source cutover admission failed (source not prepared): %w", err)
	}
	release := sync.OnceFunc(func() {
		releaseTarget()
		releaseSource()
	})
	defer release()
	if cause := context.Cause(transferCtx); cause != nil {
		return fmt.Errorf("cutover admission failed (source not prepared): %w", cause)
	}
	ctx = transferCtx
	if packed {
		check := q
		check.Binding, check.TargetIndex = session.job.Inventory, true
		if _, err := r.commandJSON(ctx, target, a, migrationDiskArgs(check)); err != nil {
			return fmt.Errorf("pack target capacity (source not prepared): %w", err)
		}
	}
	if session.indexed() {
		// Placement and reservation can take time while the guest keeps writing.
		// Ask the source for a fresh estimate without replacing the journal.
		current := session
		if err := current.advance(ctx, "pre-window"); err != nil {
			return fmt.Errorf("refresh cutover estimate (source not prepared): %w", err)
		}
		if err := session.verify(ctx, "index-check", session.job.Confirmed, current.job.VerifyWindow(), stderr); err != nil {
			return fmt.Errorf("block verification before cutover (source not prepared): %w", err)
		}
	}
	// The last live round can run for minutes. Refresh the target now;
	// prepare checks the source again under its instance lock.
	probe := vmrunner.MigrationDiskRequest{Action: "check", DirectBtrfs: true, BoundReceipts: true, Name: name, InstanceID: v.ID, Token: token}
	data, err = r.commandJSON(ctx, target, a, migrationDiskArgs(probe))
	if err != nil {
		return fmt.Errorf("offsite target check (source not prepared): %w", err)
	}
	var current struct {
		Binding string `json:"offsite_binding"`
	}
	if json.Unmarshal(data, &current) != nil || current.Binding != binding {
		return errors.New("target offsite store or policy changed (source not prepared)")
	}
	prepare = append(prepare, "--expect-offsite", binding)
	canReturn := sparse
	defer func() {
		if err != nil {
			if cause := context.Cause(ctx); cause != nil && !errors.Is(cause, ctx.Err()) {
				err = errors.Join(err, cause)
			}
			if canReturn {
				release()
				if back := session.returnSource(ctx, stderr); back == nil {
					err = fmt.Errorf("sparse migration aborted; source retained locally: %w", err)
					return
				} else {
					err = errors.Join(err, back)
				}
			}
			err = fmt.Errorf("migration source=%s target=%s name=%s token=%s: %w; do not retry automatically; inspect migration status on source and receipt on target and recover manually; do not start source while target may exist", source.Name, target.Name, name, token, err)
		}
	}()
	fmt.Fprintf(stderr, "migration %s/%s -> %s token=%s: prepare\n", source.Name, name, target.Name, token)
	cutover := time.Now()
	data, err = r.commandJSON(ctx, source, a, append(prepare, policy...))
	if err != nil {
		return err
	}
	var prepared struct {
		model.Migration
		BackupSeriesID string `json:"backup_series_id"`
	}
	if err = json.Unmarshal(data, &prepared); err != nil {
		return err
	}
	phase := "prepared"
	if sparse {
		phase = "sealed"
	}
	if prepared.InstanceID != v.ID || prepared.Token != token || prepared.Target != target.Name || prepared.Phase != phase {
		return fmt.Errorf("prepare response mismatch")
	}
	fmt.Fprintf(stderr, "migration: source preparation %s\n", time.Since(cutover))
	portable := storage != "" && operation == ""
	if portable {
		q.Action = "portable"
	} else {
		final, err := r.copyMigrationDisk(ctx, a, source, target, q, stderr)
		if err != nil {
			return err
		}
		q.Transfer = final.Transfer
		q.Previous = ""
		if sparse {
			if q.Transfer.ReleaseHash == "" || q.Transfer.SetID != session.job.Inventory || q.Transfer.Previous != session.job.Confirmed {
				return errors.New("unbound sparse final pack")
			}
			if err := checkPlacement(true, 0); err != nil {
				return fmt.Errorf("final import capacity: %w", err)
			}
			q.Action, q.EstimatedBytes = "stage-ready", logReserve
			ack, err := r.commandJSON(ctx, target, a, migrationDiskArgs(q))
			if err != nil {
				return err
			}
			var ready vmrunner.MigrationDiskResult
			if json.Unmarshal(ack, &ready) != nil || !reflect.DeepEqual(ready.Transfer, q.Transfer) {
				return errors.New("sealed target receipt mismatch")
			}
			q.Action = "sparse-release"
			// Once sent, even an unanswered release may have committed.
			canReturn = false
			if _, err := r.commandJSON(ctx, source, a, migrationDiskArgs(q)); err != nil {
				return err
			}
		}
		q.Action = "metadata"
	}
	importStart := time.Now()
	importArgs := []string{"migration-disk", "import"}
	if prepared.WasRunning {
		importArgs = append(importArgs, "--grant-start")
	}
	if bandwidth > 0 {
		importArgs = append(importArgs, "--bandwidth", fmt.Sprintf("%dB/s", bandwidth))
	}
	if err = r.migrationStream(ctx, a, source, target, migrationDiskArgs(q), append(importArgs, policy...), io.Discard, stderr); err != nil {
		return err
	}
	receiptArgs := []string{"--json", "migration", "receipt", name, token}
	data, err = r.query(ctx, target, a, receiptArgs)
	if err != nil {
		return err
	}
	var receipt model.ImportReceipt
	if err = json.Unmarshal(data, &receipt); err != nil {
		return err
	}
	if prepared.InstanceID == "" || receipt.SourceInstanceID != prepared.InstanceID || receipt.Token != prepared.Token || receipt.Phase != "imported" {
		return fmt.Errorf("target import receipt mismatch")
	}
	if receipt.InstanceID == "" || receipt.InstanceID == v.ID || receipt.BackupSeriesID == "" || receipt.BackupSeriesID != prepared.BackupSeriesID {
		return errors.New("target backup series receipt mismatch")
	}
	// Keep both reservations through completion and the target start attempt.
	ctx = parentCtx
	fmt.Fprintf(stderr, "migration: import and receipt %s\n", time.Since(importStart))
	fmt.Fprintln(stderr, "migration: completing source")
	data, err = r.commandJSON(ctx, source, a, []string{"--json", "migration", "complete", name, token})
	if err != nil {
		if operation == "commit" {
			fmt.Fprintf(stderr, "if source completion is confirmed, retry cleanup with migrate abort %s/%s --job-id %s\n", source.Name, name, token)
		}
		return err
	}
	var completed model.Migration
	if json.Unmarshal(data, &completed) != nil || completed.InstanceID != v.ID || completed.Token != token || completed.Target != target.Name || completed.Phase != "completed" {
		return errors.New("source completion mismatch; target backup series remains fenced")
	}
	if _, err := r.commandJSON(ctx, target, a, []string{"--json", "migration", "confirm-series", name, token, v.ID, receipt.InstanceID}); err != nil {
		return fmt.Errorf("source completed; verify target backup series confirmation: %w", err)
	}
	// Don't spend the target's start grant on snapshot removal. For staged
	// migrations pre-remove cleans the final snapshot before retiring the job.
	defer func() {
		release()
		if portable {
			return // Portable transfers create no native source snapshot.
		}
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		defer cancel()
		if operation == "commit" {
			if cleanupErr := session.remove(cleanupCtx); cleanupErr != nil {
				fmt.Fprintf(stderr, "migration committed; retry pre-copy cleanup with migrate abort %s/%s --job-id %s: %v\n", source.Name, name, token, cleanupErr)
			}
			return
		}
		q.Action = "cleanup"
		if _, cleanupErr := r.commandJSON(cleanupCtx, source, a, migrationDiskArgs(q)); cleanupErr != nil {
			fmt.Fprintf(stderr, "migration committed; source transfer snapshot needs cleanup: %v\n", cleanupErr)
		}
	}()
	if prepared.WasRunning {
		start := time.Now()
		startArgs := []string{"start", name, "--migration-token", token}
		err = r.Transport.Run(ctx, target, a, startArgs, nil, out, stderr)
		if err != nil {
			return err
		}
		started := time.Now()
		elapsed := started.Sub(cutover)
		release()
		fmt.Fprintf(stderr, "migration: target start %s, cutover %s\n", started.Sub(start), elapsed)
		report := vmrunner.MigrationDiskRequest{Action: "cutover-report", Name: name, InstanceID: v.ID, Token: token, Sample: &model.PreCopySample{Elapsed: elapsed}}
		if _, reportErr := r.commandJSON(ctx, source, a, migrationDiskArgs(report)); reportErr != nil {
			fmt.Fprintf(stderr, "migration committed; could not record cutover: %v\n", reportErr)
		}
	}
	fmt.Fprintf(out, "migrated: %s/%s\n", target.Name, name)
	return nil
}

func (r *Router) copyMigrationDisk(ctx context.Context, a model.Actor, source, target Host, q vmrunner.MigrationDiskRequest, stderr io.Writer) (vmrunner.MigrationDiskResult, error) {
	var transfer vmrunner.MigrationDiskResult
	roundStart := time.Now()
	started := roundStart
	q.Action = "prepare"
	data, err := r.commandJSON(ctx, source, a, migrationDiskArgs(q))
	if err != nil {
		return transfer, err
	}
	if err := json.Unmarshal(data, &transfer); err != nil {
		return transfer, err
	}
	if transfer.Transfer.Disk.ID != q.Token {
		return transfer, fmt.Errorf("native source transfer token mismatch")
	}
	if q.PreCopy && transfer.StartRequestID == "" {
		return transfer, errors.New("missing pre-copy start binding")
	}
	fmt.Fprintf(stderr, "migration: snapshot and hashing %s\n", time.Since(started))
	for _, disk := range transfer.Disks {
		fmt.Fprintf(stderr, "migration: disk=%s method=%s read=%d bytes written=%d bytes elapsed=%s\n", disk.ID, disk.Method, disk.Read, disk.Written, disk.Elapsed)
		if disk.Logical > 0 {
			fmt.Fprintf(stderr, "migration: disk=%s logical=%d estimate=%d via=%s punched=%d min-free=%d reserve=%d\n", disk.ID, disk.Logical, disk.EstimatedBytes, disk.EstimateSource, disk.Punched, disk.MinFree, disk.Reserve)
		}
	}
	started = time.Now()
	q.Transfer = transfer.Transfer
	receive := q
	receive.Job = nil // The source journal is private to the source.
	receive.Action = "base-present"
	data, err = r.commandJSON(ctx, target, a, migrationDiskArgs(receive))
	if err != nil {
		return transfer, err
	}
	var base vmrunner.MigrationDiskResult
	if err := json.Unmarshal(data, &base); err != nil {
		return transfer, err
	}
	if q.Transfer.Base != nil && !base.BasePresent {
		fmt.Fprintln(stderr, "migration: transferring shared base")
		q.Action = "send-base"
		receive.Action = "receive-base"
		if err := r.migrationStream(ctx, a, source, target, migrationDiskArgs(q), migrationDiskArgs(receive), io.Discard, stderr); err != nil {
			return transfer, err
		}
	}
	label, content := "rootfs", "disk snapshot"
	if len(transfer.Disks) > 0 || transfer.Transfer.Layout != "" {
		label, content = "disk set", "disk set snapshot"
	}
	if q.Previous != "" {
		content = "final delta"
		if q.PreCopy {
			content = "live delta"
		}
	}
	fmt.Fprintf(stderr, "migration: transferring %s directly with Btrfs\n", content)
	q.Action = "send-disk"
	receive.Action = "receive-disk"
	var report bytes.Buffer
	if err := r.migrationStream(ctx, a, source, target, migrationDiskArgs(q), migrationDiskArgs(receive), &report, stderr); err != nil {
		return transfer, err
	}
	if report.Len() > 0 {
		if err := json.Unmarshal(report.Bytes(), &transfer.Sample); err != nil {
			return transfer, err
		}
		transfer.Sample.Acknowledged = time.Since(started)
		transfer.Sample.Elapsed = time.Since(roundStart)
		if q.PreCopy {
			fmt.Fprintf(stderr, "migration: %s stream %d bytes transfer_ns=%d\n", label, transfer.Sample.Bytes, transfer.Sample.Transfer)
		} else {
			fmt.Fprintf(stderr, "migration: final-stream=%d bytes\n", transfer.Sample.Bytes)
		}
	}
	fmt.Fprintf(stderr, "migration: transfer and verification %s\n", time.Since(started))
	return transfer, nil
}

func (h Host) pinDigest() string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(strings.TrimSpace(h.HostKey))))
}

// Closing the control connection releases admission after coordinator failure.
func (r *Router) reserveCutover(ctx context.Context, h Host, actor model.Actor, q vmrunner.MigrationDiskRequest, action string, cancelTransfer context.CancelCauseFunc) (func(), error) {
	q.Action = action
	ctx, cancel := context.WithCancel(ctx)
	rd, wr := io.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		var stderr bytes.Buffer
		err := r.Transport.Run(ctx, h, actor, migrationDiskArgs(q), nil, wr, &stderr)
		if err != nil {
			err = fmt.Errorf("%w: %s", err, stderr.String())
		}
		if err == nil {
			err = io.ErrUnexpectedEOF
		}
		cancelTransfer(fmt.Errorf("lost cutover reservation on %s: %w", h.Name, err))
		wr.CloseWithError(err)
	}()
	release := func() { cancel(); rd.Close(); <-done }
	var ready [6]byte
	if _, err := io.ReadFull(rd, ready[:]); err != nil {
		release()
		return nil, err
	}
	if string(ready[:]) != "ready\n" {
		release()
		return nil, errors.New("invalid cutover acknowledgement")
	}
	return release, nil
}

func migrationDiskArgs(q vmrunner.MigrationDiskRequest) []string {
	data, _ := json.Marshal(q) // This concrete struct contains no unsupported JSON types.
	return []string{"migration-disk", base64.RawURLEncoding.EncodeToString(data)}
}

func (r *Router) migrationStream(ctx context.Context, actor model.Actor, source, target Host, send, receive []string, report, stderr io.Writer) error {
	streamErrors := &lockedWriter{writer: stderr}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	rd, wr := io.Pipe()
	defer rd.Close()
	defer wr.Close()
	done := make(chan error, 1)
	// Only a random one-use ticket flows from target to source via the
	// frontend. The source uses the same pinned target as this router.
	peer, _ := json.Marshal(target)
	go func() {
		err := r.Transport.Run(ctx, target, actor, receive, nil, wr, streamErrors)
		wr.CloseWithError(err)
		if err != nil {
			cancel()
		}
		done <- err
	}()
	err := r.Transport.Run(ctx, source, actor, send, io.MultiReader(bytes.NewReader(append(peer, '\n')), rd), report, streamErrors)
	rd.CloseWithError(err)
	if err != nil {
		cancel()
	}
	return errors.Join(<-done, err)
}

type lockedWriter struct {
	mu     sync.Mutex
	writer io.Writer
}

func (w *lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.writer.Write(p)
}

func renderAggregate(out io.Writer, cmd string, results []Result) error {
	if cmd == "status" {
		for _, res := range results {
			fmt.Fprintf(out, "Host %s:\n", res.Host)
			if res.Error != "" {
				fmt.Fprintf(out, "  ERROR: %s\n", res.Error)
				continue
			}
			var summary host.CapacitySummary
			if err := json.Unmarshal(res.Data, &summary); err != nil {
				return err
			}
			fmt.Fprintf(out, "  %s (%s), %d running / %d instances\n", summary.Hostname, summary.Version, summary.Instances.Running, summary.Instances.Total)
			w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
			fmt.Fprintln(w, "  RESOURCE\tALLOCATED\tBUDGET\tLEFT\tNOTE")
			for _, resource := range summary.Capacity {
				values := []string{fmt.Sprint(resource.Allocated), fmt.Sprint(resource.Budget), fmt.Sprint(resource.Left)}
				if resource.Unit == "bytes" {
					values = []string{format.BinarySize(resource.Allocated), format.BinarySize(resource.Budget), format.BinarySize(resource.Left)}
				}
				fmt.Fprintf(w, "  %s\t%s\t%s\t%s\t%s\n", resource.Resource, values[0], values[1], values[2], resource.Note)
			}
			if err := w.Flush(); err != nil {
				return err
			}
		}
		return nil
	}
	w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "HOST\tNAME\tKIND\tSTATE\tCPU\tRAM\tDISK\tMIGRATION")
	for _, res := range results {
		if res.Error != "" {
			fmt.Fprintf(w, "%s\tERROR: %s\n", res.Host, res.Error)
			continue
		}
		var p struct {
			Instances []struct {
				Name            string `json:"name"`
				Kind            string `json:"kind"`
				State           string `json:"state"`
				CPU             int64  `json:"vcpu_count"`
				RAM             int64  `json:"memory_mib"`
				Disk            int64  `json:"rootfs_size_bytes"`
				HA              string `json:"ha"`
				MigrationPhase  string `json:"migration_phase"`
				MigrationTarget string `json:"migration_target"`
			} `json:"instances"`
		}
		if err := json.Unmarshal(res.Data, &p); err != nil {
			return err
		}
		for _, v := range p.Instances {
			migration := ""
			if v.HA != "" {
				v.State += " (HA: " + v.HA + ")"
			}
			if v.MigrationPhase != "" {
				migration = v.MigrationPhase + " -> " + v.MigrationTarget
			}
			kind := (model.Instance{Kind: v.Kind}).KindName()
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%d\t%s\t%s\t%s\n", res.Host, v.Name, kind, v.State, v.CPU, format.BinarySize(v.RAM*format.MiB), format.BinarySize(v.Disk), migration)
		}
	}
	return w.Flush()
}

func renderNodes(out io.Writer, results []Result) error {
	w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "HOST\tSTATE\tINSTANCES (running/total)\tCPU (vCPU/budget)\tLOAD (1m)\tRAM (reserved/budget)\tDISK (reserved/budget)\tDISK AVAILABLE")
	for _, res := range results {
		if res.Error != "" {
			fmt.Fprintf(w, "%s\tERROR: %s\t-\t-\t-\t-\t-\t-\n", res.Host, res.Error)
			continue
		}
		var summary host.CapacitySummary
		if err := json.Unmarshal(res.Data, &summary); err != nil {
			return err
		}
		cpu, memory, disk, available := "-", "-", "-", "-"
		for _, resource := range summary.Capacity {
			switch resource.Resource {
			case "cpu":
				cpu = fmt.Sprintf("%d / %d", resource.Allocated, resource.Budget)
			case "memory":
				memory = format.BinarySize(resource.Allocated) + " / " + format.BinarySize(resource.Budget)
			case "disk":
				disk = format.BinarySize(resource.Allocated) + " / " + format.BinarySize(resource.Budget)
				if resource.Filesystem != nil {
					available = format.BinarySize(resource.Filesystem.Available)
				}
			}
		}
		fmt.Fprintf(w, "%s\tok\t%d / %d\t%s\t%.2f\t%s\t%s\t%s\n", res.Host, summary.Instances.Running, summary.Instances.Total, cpu, summary.CPU.Load1m, memory, disk, available)
	}
	return w.Flush()
}
