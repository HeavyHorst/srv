package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/anmitsu/go-shlex"
	"golang.org/x/sys/unix"

	"srv/internal/model"
)

// Exercise the executable contract, including process restarts and SSH argv /
// stdin boundaries. The stand-in server retains VM disks across invocations.
func TestMain(m *testing.M) {
	switch os.Getenv("SRV_ORB_TEST_MODE") {
	case "dispatch":
		main()
		os.Exit(0)
	case "ssh":
		if err := fakeSSH(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			var code exitCode
			if errors.As(err, &code) {
				os.Exit(int(code))
			}
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// exitCode makes the stand-in server exit with a specific SSH status.
type exitCode int

func (c exitCode) Error() string { return fmt.Sprintf("exit status %d", int(c)) }

// Keep the server's wire schema independent of the dispatcher's response types.
type testVM struct {
	ID         string `json:"id"`
	CreatedAt  string `json:"created_at"`
	BackendID  string `json:"backend_id"`
	Generation int64  `json:"bootstrap_generation"`
	Name       string `json:"name"`
	Kind       string `json:"kind"`
	Image      string `json:"image"`
	State      string `json:"state"`
	Proxy      string `json:"amp_connect_gateway"`
	Migration  string `json:"migration_phase"`
}

type testServer struct {
	Results              map[string]map[string]any
	Proof                map[string]any
	ProofVersion         int
	ProxyBypass          *string
	CPUs                 string
	RAM                  string
	RootFS               string
	Creates              int
	CreateAttempts       int
	LateStop             bool
	InterruptedCacheStop bool
	CanResumeCacheStop   bool
	// srv's reconciliation finishes the stop between the dispatcher's
	// operation-result read and its resume.
	ReconcileFirst       bool
	LoseBootstrap        bool
	VM                   *testVM
	Disk                 string
	Pool                 string
	Templates            map[string]string
	LoseTemplate         bool
	LoseTemplateDelete   bool
	WrongTemplateOwner   bool
	WrongTemplateBackend bool
	Environment          string
	Host                 string
	Unreachable          bool
	OtherDown            bool
	LoseCreate           bool
	RejectCreate         bool
	RefuseCreate         bool
	RejectStart          bool
	LoseStop             bool
	RejectStop           bool
	Stops                int
	SaveStops            int
	SavedState           bool
	Restores             int
	LoseDelete           bool
	RejectDelete         bool
	DeleteRequestID      string
	BadInventory         bool
	FailGuest            bool
}

func fakeSSH() error {
	if os.Getenv("ORB_TOKEN") != "" || os.Getenv("AMP_ORB_PROVIDER_TOKEN") != "" {
		return fmt.Errorf("credential leaked into SSH environment")
	}
	if _, ok := os.LookupEnv("SRV_ORB_PROXY_BYPASS"); ok {
		return fmt.Errorf("provider configuration leaked into SSH environment")
	}
	path := os.Getenv("SRV_ORB_TEST_SERVER")
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var s testServer
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	write := func() error {
		b, err := json.Marshal(s)
		if err != nil {
			return err
		}
		return os.WriteFile(path, b, 0600)
	}
	destination, command := os.Args[len(os.Args)-2], os.Args[len(os.Args)-1]
	if destination != "srv" {
		return fmt.Errorf("dispatcher must not connect to guest SSH")
	}
	args, err := shlex.Split(command, true)
	if err != nil {
		return err
	}
	if len(args) >= 2 && args[0] == "orb" && args[1] == "bootstrap" {
		args = append([]string{"--json"}, args...)
	}
	if len(args) < 2 || args[0] != "--json" {
		return fmt.Errorf("expected --json")
	}
	if args[1] == "orb" {
		args = append(args[:1], args[2:]...)
	} else if args[1] == "new" || args[1] == "list" {
		return fmt.Errorf("dispatcher used ordinary VM inventory or creation")
	}
	host := ""
	for i, a := range args {
		if a == "--host" {
			host = args[i+1]
			args = args[:i]
			break
		}
	}
	if s.Unreachable || (s.OtherDown && host == "") {
		return fmt.Errorf("host unavailable")
	}
	if host != "" && host != s.Host {
		return fmt.Errorf("wrong host")
	}
	emit := func(v any) error { return json.NewEncoder(os.Stdout).Encode(v) }
	finish := func(operation string, generation int64) error {
		if len(args) != 9 || args[3] != "--expect" || s.VM == nil || args[5] != s.VM.ID || args[6] != s.VM.CreatedAt || args[7] != s.VM.BackendID || args[8] != s.VM.Image {
			return fmt.Errorf("unbound mutation")
		}
		if s.Results == nil {
			s.Results = map[string]map[string]any{}
		}
		if _, ok := s.Results[args[4]]; ok {
			return fmt.Errorf("duplicate request")
		}
		binding := append([]string{operation, s.VM.Name}, args[5:]...)
		if operation == "bootstrap" {
			binding = append(binding, strconv.FormatInt(generation, 10))
		}
		encoded, _ := json.Marshal(binding)
		s.Results[args[4]] = map[string]any{"id": args[4], "name": s.VM.Name, "command": operation, "arguments": string(encoded), "phase": "done", "exit_code": 0}
		return nil
	}
	switch args[1] {
	case "operation-result":
		result, ok := s.Results[args[2]]
		if !ok {
			return fmt.Errorf("request missing")
		}
		return emit(result)
	case "cleanup-receipt":
		key, value := "request_id", args[2]
		if len(args) == 4 && args[2] == "--instance" {
			key, value = "instance_id", args[3]
		}
		if s.Proof == nil || s.Proof[key] != value {
			return fmt.Errorf("receipt missing")
		}
		return emit(s.Proof)
	case "bootstrap":
		var req struct {
			Token       string `json:"token"`
			AMPURL      string `json:"amp_url"`
			Proxy       string `json:"proxy"`
			ProxyBypass string `json:"proxy_bypass"`
			Generation  int64  `json:"generation"`
		}
		var keys map[string]any
		payload, err := io.ReadAll(os.Stdin)
		decoder := json.NewDecoder(bytes.NewReader(payload))
		decoder.DisallowUnknownFields()
		if err != nil || decoder.Decode(&req) != nil || json.Unmarshal(payload, &keys) != nil || req.Token == "" || s.VM == nil || args[2] != s.VM.Name || req.Generation <= s.VM.Generation {
			return fmt.Errorf("invalid bootstrap")
		}
		if value, ok := keys["proxy_bypass"]; ok {
			text, _ := value.(string)
			s.ProxyBypass = &text
		} else {
			s.ProxyBypass = nil
		}
		if strings.Contains(command, req.Token) {
			return fmt.Errorf("token leaked in argv")
		}
		s.Environment = fmt.Sprintf("ORB_TOKEN=%q\nAMP_URL=%q\nHTTPS_PROXY=%q", req.Token, req.AMPURL, req.Proxy)
		s.VM.Generation = req.Generation
		if s.FailGuest {
			if err := write(); err != nil {
				return err
			}
			return fmt.Errorf("guest accidentally printed %s", s.Environment)
		}
		if err := finish("bootstrap", req.Generation); err != nil {
			return err
		}
		if err := write(); err != nil {
			return err
		}
		if s.LoseBootstrap {
			return fmt.Errorf("lost bootstrap reply")
		}
	case "list":
		if s.BadInventory {
			fmt.Println(`{"hosts":[{"host":"b","data":{}}]}`)
			return nil
		}
		vs := []testVM{}
		if s.VM != nil {
			vs = append(vs, *s.VM)
		}
		data := map[string]any{"instances": vs}
		if s.Host == "" || host != "" {
			return emit(data)
		}
		return emit(map[string]any{"hosts": []any{
			map[string]any{"host": "a", "data": map[string]any{"instances": []testVM{}}},
			map[string]any{"host": s.Host, "data": data},
		}})
	case "new":
		s.CreateAttempts++
		if err := write(); err != nil {
			return err
		}
		if s.RejectCreate {
			return fmt.Errorf("create rejected")
		}
		if s.RefuseCreate {
			return exitCode(model.ExitCreateRejected)
		}
		if s.VM != nil {
			return fmt.Errorf("duplicate VM")
		}
		s.Creates++
		s.VM = &testVM{ID: fmt.Sprintf("12345678-1234-4234-8234-%012x", s.Creates), CreatedAt: "2026-01-02T03:04:05Z", BackendID: "backend-one", Name: args[2], Kind: "orb", State: "ready", Proxy: "http://10.0.0.1:8080"}
		s.Disk = "fresh disk"
		s.Pool = ""
		for i, arg := range args {
			if arg == "--image" {
				s.VM.Image = args[i+1]
			}
			if arg == "--cpus" {
				s.CPUs = args[i+1]
			}
			if arg == "--ram" {
				s.RAM = args[i+1]
			}
			if arg == "--rootfs-size" {
				s.RootFS = args[i+1]
			}
			if arg == "--pool" {
				s.Pool = args[i+1]
			}
			if arg == "--template" {
				var ok bool
				s.Disk, ok = s.Templates[args[i+1]]
				if !ok {
					return fmt.Errorf("missing template")
				}
			}
		}
		if err := write(); err != nil {
			return err
		}
		if s.LoseCreate {
			return fmt.Errorf("connection lost after creation")
		}
	case "project-template":
		const owner = "service:amp-orbs"
		if args[2] == "identify" {
			if len(args) != 5 || host != s.Host || args[4] != "12345678-1234-4234-8234-000000000001" {
				return fmt.Errorf("unexpected template identification target")
			}
			if _, ok := s.Templates[args[3]]; !ok || s.WrongTemplateOwner {
				return fmt.Errorf("template not found for authenticated owner")
			}
			return emit(map[string]string{"action": "identify", "template": args[3], "owner": owner, "backend_id": "backend-one"})
		}
		if args[2] == "delete" {
			if len(args) != 10 || host != s.Host || args[4] != "--expect-owner" || args[5] != owner || args[6] != "--expect-source" || args[7] != "12345678-1234-4234-8234-000000000001" || args[8] != "--expect-backend" || args[9] != "backend-one" {
				return fmt.Errorf("unexpected template deletion target")
			}
			if s.WrongTemplateOwner {
				return fmt.Errorf("authenticated template owner does not match --expect-owner")
			}
			if s.WrongTemplateBackend {
				return fmt.Errorf("backend ID does not match --expect-backend")
			}
			delete(s.Templates, args[3])
			if err := write(); err != nil {
				return err
			}
			if s.LoseTemplateDelete {
				return fmt.Errorf("lost template deletion reply")
			}
			return emit(map[string]string{"action": "delete", "template": args[3], "owner": owner, "backend_id": "backend-one"})
		}
		if (args[2] != "create" && args[2] != "verify") || s.VM == nil || s.VM.State != "stopped" || s.VM.Name != args[3] {
			return fmt.Errorf("template needs a stopped source")
		}
		if s.Templates == nil {
			s.Templates = map[string]string{}
		}
		if _, ok := s.Templates[args[4]]; !ok {
			if args[2] == "verify" {
				return fmt.Errorf("published template missing")
			}
			s.Templates[args[4]] = s.Disk
		}
		if err := write(); err != nil {
			return err
		}
		if s.LoseTemplate {
			return fmt.Errorf("connection lost after template publication")
		}
	case "inspect":
		return emit(map[string]any{"instance": s.VM})
	case "stop":
		if len(args) == 10 && args[3] == "--resume-cache-stop" {
			r := s.Results[args[5]]
			binding, _ := json.Marshal(append([]string{"stop", args[2]}, args[6:]...))
			if s.ReconcileFirst {
				s.VM.State = "stopped"
				r["phase"] = "done"
				if err := write(); err != nil {
					return err
				}
				return fmt.Errorf("no matching executing stop to resume")
			}
			if !s.CanResumeCacheStop || args[4] != "--expect" || r["command"] != "stop" || r["phase"] != "executing" || r["arguments"] != string(binding) {
				return fmt.Errorf("original cache stop cannot resume")
			}
			s.VM.State = "stopped"
			r["phase"] = "done"
			return write()
		}
		saveState := len(args) > 3 && args[3] == "--cache-state"
		if saveState {
			args = append(args[:3:3], args[4:]...)
			s.SaveStops++
		}
		s.Stops++
		if err := finish("stop", 0); err != nil {
			return err
		}
		if saveState && s.InterruptedCacheStop {
			s.Results[args[4]]["phase"] = "executing"
			if err := write(); err != nil {
				return err
			}
			return fmt.Errorf("runner could not complete cache stop")
		}
		if s.RejectStop {
			s.Results[args[4]]["phase"], s.Results[args[4]]["exit_code"] = "failed", 1
			if err := write(); err != nil {
				return err
			}
			return fmt.Errorf("stop failed")
		}
		if s.VM.State == "stopped" {
			return fmt.Errorf("already stopped")
		}
		s.SavedState = saveState
		s.VM.State = "stopped"
		if s.LateStop {
			s.Results[args[4]]["phase"] = "executing"
		}
		if err := write(); err != nil {
			return err
		}
		if s.LoseStop {
			return fmt.Errorf("connection lost after stop")
		}
	case "start":
		if err := finish("start", 0); err != nil {
			return err
		}
		if s.RejectStart {
			s.Results[args[4]]["phase"], s.Results[args[4]]["exit_code"] = "rejected", 1
			if err := write(); err != nil {
				return err
			}
			return fmt.Errorf("insufficient host memory")
		}
		if s.VM.State != "stopped" {
			return fmt.Errorf("already running")
		}
		if s.SavedState {
			s.Restores++
			s.SavedState = false
		}
		s.VM.State = "ready"
	case "delete":
		if len(args) == 3 && s.VM != nil && args[2] == s.VM.Name {
			// Model ordinary SSH deletion independently of provider state.
			args = append(args, "--expect", fmt.Sprintf("abcdefab-1234-4234-8234-%012x", s.Creates), s.VM.ID, s.VM.CreatedAt, s.VM.BackendID, s.VM.Image)
		}
		if len(args) != 9 || args[3] != "--expect" || s.VM == nil || args[2] != s.VM.Name || args[5] != s.VM.ID || args[6] != s.VM.CreatedAt || args[7] != s.VM.BackendID || args[8] != s.VM.Image {
			return fmt.Errorf("unbound delete")
		}
		if s.DeleteRequestID != "" && s.DeleteRequestID != args[4] {
			return fmt.Errorf("deletion request changed on retry")
		}
		s.DeleteRequestID = args[4]
		if s.RejectDelete {
			if err := write(); err != nil {
				return err
			}
			return fmt.Errorf("cleanup preflight failed")
		}
		s.Proof = map[string]any{"version": 3, "gateways_absent": true, "kind": "orb", "image": s.VM.Image, "backend_id": s.VM.BackendID, "request_id": args[4], "instance_id": s.VM.ID, "name": s.VM.Name, "created_at": s.VM.CreatedAt, "deleted_at": "2026-01-02T04:04:05Z", "auth_key_disposition": "never-minted", "retained_templates": []string{}, "ingress_closed": true, "runtime_absent": true, "jailer_absent": true, "cgroup_absent": true, "network_absent": true, "storage_absent": true, "backups_absent": true, "snapshots_absent": true}
		if s.ProofVersion >= 4 {
			s.Proof["version"], s.Proof["snapshots_absent"], s.Proof["retained_templates"] = s.ProofVersion, false, nil
		}
		if s.ProofVersion == 5 {
			s.Proof["backups_absent"] = false
		}
		s.VM, s.Disk, s.Environment = nil, "", ""
		s.DeleteRequestID = ""
		if err := write(); err != nil {
			return err
		}
		if s.LoseDelete {
			return fmt.Errorf("connection lost after deletion")
		}
	default:
		return fmt.Errorf("unexpected operation")
	}
	return write()
}

type harness struct {
	t       *testing.T
	dir     string
	program string
}

func newHarness(t *testing.T, host string) harness {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	h := harness{t, t.TempDir(), exe}
	if err := initialize(config{directory: filepath.Join(h.dir, "state"), endpoint: "srv"}); err != nil {
		t.Fatal(err)
	}
	h.write(testServer{Host: host})
	// ssh is the only external transport. Run our standalone server fixture.
	if err := os.WriteFile(filepath.Join(h.dir, "ssh"), []byte("#!/bin/sh\nexport SRV_ORB_TEST_MODE=ssh\nexec "+quote(exe)+" \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	return h
}

func (h harness) read() testServer {
	h.t.Helper()
	b, err := os.ReadFile(filepath.Join(h.dir, "server.json"))
	if err != nil {
		h.t.Fatal(err)
	}
	var s testServer
	if err := json.Unmarshal(b, &s); err != nil {
		h.t.Fatal(err)
	}
	return s
}

func (h harness) write(s testServer) {
	h.t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.dir, "server.json"), b, 0600); err != nil {
		h.t.Fatal(err)
	}
}

func (h harness) run(operation, token string, extra ...string) (string, error) {
	return h.runArgs(nil, operation, token, extra...)
}

func (h harness) runArgs(args []string, operation, token string, extra ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, h.program, args...)
	cmd.Env = os.Environ()
	cmd.Env = append(cmd.Env,
		"PATH="+h.dir+":"+os.Getenv("PATH"), "SRV_ORB_TEST_MODE=dispatch",
		"SRV_ORB_TEST_SERVER="+filepath.Join(h.dir, "server.json"),
		"SRV_ORB_STATE_DIR="+filepath.Join(h.dir, "state"), "SRV_ORB_ENDPOINT=srv", "SRV_ORB_HOST=",
		"SRV_ORB_IMAGE=amp-orb", "ORB_IMAGE=amp-orb", "ORB_OPERATION="+operation,
		"ORB_SNAPSHOT_ID=", "ORB_TYPE=", "SRV_ORB_TYPES_FILE=",
		"ORB_ID=amp-thread/with spaces and 'quotes'", "ORB_TOKEN="+token,
		"AMP_ORB_PROVIDER_TOKEN=provider-secret", "AMP_URL=https://amp.example.test",
	)
	cmd.Env = append(cmd.Env, extra...)
	b, err := cmd.CombinedOutput()
	return string(b), err
}

func (h harness) must(operation, token string, extra ...string) {
	h.t.Helper()
	if out, err := h.run(operation, token, extra...); err != nil {
		h.t.Fatalf("%s failed: %v\n%s", operation, err, out)
	}
}

func (h harness) ssh(args ...string) (string, error) {
	args = append([]string{"--json"}, args...)
	if host := h.read().Host; host != "" {
		args = append(args, "--host", host)
	}
	for i := range args {
		args[i] = quote(args[i])
	}
	cmd := exec.Command(h.program, "srv", strings.Join(args, " "))
	cmd.Env = []string{"SRV_ORB_TEST_MODE=ssh", "SRV_ORB_TEST_SERVER=" + filepath.Join(h.dir, "server.json")}
	b, err := cmd.CombinedOutput()
	return string(b), err
}

func TestDispatchRetriesRejectedStart(t *testing.T) {
	for _, phase := range []string{"rejected", "failed", "executing", "interrupted", "wrong-binding"} {
		t.Run(phase, func(t *testing.T) {
			h := newHarness(t, "")
			h.must("spawn", "initial-token")
			h.must("pause", "")
			s := h.read()
			s.RejectStart, s.Disk = true, "saved workspace"
			h.write(s)
			if _, err := h.run("spawn", "rejected-token"); err == nil {
				t.Fatal("rejected start reported success")
			}
			s = h.read()
			var rejectedID string
			for id, result := range s.Results {
				if result["command"] == "start" {
					rejectedID = id
					if phase == "wrong-binding" {
						result["arguments"] = `[]`
					} else {
						result["phase"] = phase
					}
				}
			}
			if rejectedID == "" {
				t.Fatal("missing start request")
			}
			s.RejectStart = false
			h.write(s)
			_, err := h.run("spawn", "retry-token")
			if (err == nil) != (phase == "rejected") {
				t.Fatal("incorrect retry disposition", err)
			}
			s = h.read()
			starts := 0
			for id, result := range s.Results {
				if result["command"] == "start" {
					starts++
					if id != rejectedID && result["phase"] != "done" {
						t.Fatal("new start did not finish")
					}
				}
			}
			wantStarts, wantState := 1, "stopped"
			if phase == "rejected" {
				wantStarts, wantState = 2, "ready"
			}
			if starts != wantStarts || s.VM.State != wantState || s.Creates != 1 || s.Disk != "saved workspace" {
				t.Fatal("retry replayed or replaced the workspace", starts, s.VM)
			}
		})
	}
}

func TestOrbNamesFitDefaultSocketPaths(t *testing.T) {
	h := newHarness(t, "")
	dir, err := os.MkdirTemp("", "sock-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	// Match the default jailer prefix length, but bind in disposable storage.
	prefix := filepath.Join(dir, strings.Repeat("j", len("/var/lib/srv/jailer/firecracker")-len(dir)-1))
	for cycle := 0; cycle < 2; cycle++ {
		h.must("spawn", "token")
		path := filepath.Join(prefix, h.read().VM.Name, "root", "firecracker.sock")
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		listener, err := net.Listen("unix", path)
		if err != nil {
			t.Fatalf("generated Orb name cannot bind default-length API socket (%d bytes): %v", len(path), err)
		}
		conn, err := net.Dial("unix", path)
		listener.Close()
		if err != nil {
			t.Fatal("cannot dial API socket", err)
		}
		conn.Close()
		h.must("delete", "")
	}
}

func TestLegacyOrbNamesKeepStateAndLock(t *testing.T) {
	for _, scenario := range []string{"managed", "missing-record", "missing-all", "new-record"} {
		t.Run(scenario, func(t *testing.T) {
			h := newHarness(t, "")
			h.must("spawn", "initial-token")
			id := "amp-thread/with spaces and 'quotes'"
			// Independent reproduction of the previous naming algorithm.
			legacyName := fmt.Sprintf("orb-%x", sha256.Sum256([]byte(id)))[:60]
			s := h.read()
			oldPath := filepath.Join(h.dir, "state", s.VM.Name+".json")
			legacyPath := filepath.Join(h.dir, "state", legacyName+".json")
			data, err := os.ReadFile(oldPath)
			var r record
			if err != nil || json.Unmarshal(data, &r) != nil {
				t.Fatal("cannot read state", err)
			}
			r.Name, s.VM.Name = legacyName, legacyName
			s.Disk = "legacy workspace"
			h.write(s)
			if err := os.Rename(oldPath+".lock", legacyPath+".lock"); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(oldPath); err != nil {
				t.Fatal(err)
			}
			if scenario != "managed" {
				if scenario == "missing-all" {
					if err := os.Remove(legacyPath + ".lock"); err != nil {
						t.Fatal(err)
					}
				} else if scenario == "new-record" {
					r = record{OrbID: id, Endpoint: "srv", Name: legacyName, Phase: "new"}
					if err := save(legacyPath, r); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := h.run("spawn", "blocked"); err == nil {
					t.Fatal("lost legacy record was recreated")
				}
				if current := h.read(); current.CreateAttempts != s.CreateAttempts || current.VM.ID != s.VM.ID || current.Disk != "legacy workspace" {
					t.Fatal("state loss submitted a create or changed existing compute", current.CreateAttempts)
				}
				return
			}
			if err := save(legacyPath, r); err != nil {
				t.Fatal(err)
			}
			h.must("pause", "")
			h.must("spawn", "resume-token")
			if s := h.read(); s.Creates != 1 || s.VM.Name != legacyName || s.Disk != "legacy workspace" {
				t.Fatal("legacy instance was renamed or recreated")
			}
			h.must("delete", "")
			h.must("spawn", "fresh-token")
			if s := h.read(); s.Creates != 2 || len(s.VM.Name) > 53 {
				t.Fatal("legacy deletion did not produce a shorter successor")
			}
			if _, err := os.Stat(oldPath); !os.IsNotExist(err) {
				t.Fatal("provider root record moved", err)
			}
		})
	}
}

func TestDispatchLifecycle(t *testing.T) {
	for _, host := range []string{"", "b"} {
		t.Run("host="+host, func(t *testing.T) {
			h := newHarness(t, host)
			h.must("pause", "") // No VM yet.
			h.must("spawn", "first-token")
			s := h.read()
			name := s.VM.Name
			if s.Pool != "" {
				t.Fatalf("unset SRV_ORB_POOL created a pooled VM in %q", s.Pool)
			}
			s.Disk = "uncommitted work survives pause"
			s.OtherDown = host != ""
			h.write(s)
			h.must("spawn", "second-token") // Must not start an already running VM.
			h.must("pause", "")
			h.must("pause", "")
			if h.read().VM.State != "stopped" {
				t.Fatal("pause did not stop VM")
			}
			// Changed placement config must not move an existing orb.
			h.must("spawn", "fresh-token", "SRV_ORB_HOST=other")
			s = h.read()
			if s.VM.Name != name || s.VM.State != "ready" || s.Disk != "uncommitted work survives pause" {
				t.Fatalf("resume replaced or failed to start the disk: %+v", s)
			}
			if !strings.Contains(s.Environment, `ORB_TOKEN="fresh-token"`) || !strings.Contains(s.Environment, `AMP_URL="https://amp.example.test"`) || !strings.Contains(s.Environment, `HTTPS_PROXY="http://10.0.0.1:8080"`) {
				t.Fatalf("missing fresh bootstrap configuration: %s", s.Environment)
			}
			files, _ := filepath.Glob(filepath.Join(h.dir, "state", "*.json"))
			for _, file := range files {
				b, _ := os.ReadFile(file)
				info, _ := os.Stat(file)
				if strings.Contains(string(b), "token") || info.Mode().Perm() != 0600 {
					t.Fatal("credentials or unsafe permissions in dispatch state")
				}
			}
			h.must("delete", "")
			h.must("delete", "")
			h.must("pause", "")
			if h.read().VM != nil || h.read().Disk != "" {
				t.Fatal("delete retained VM disk")
			}
			h.must("spawn", "later-token", "SRV_ORB_HOST="+host, "SRV_ORB_POOL=orbs")
			if s := h.read(); s.VM.Name == name || s.Creates != 2 || s.Disk != "fresh disk" {
				t.Fatal("spawn after delete did not create a distinct fresh workspace")
			}
			if s := h.read(); s.Pool != "orbs" {
				t.Fatalf("SRV_ORB_POOL not passed to orb new: %q", s.Pool)
			}
		})
	}
}

// Saving RAM is the provider's choice. A project snapshot never saves it.
func TestDispatchPauseKeepsRAMOnlyWhenProviderOptsIn(t *testing.T) {
	for _, host := range []string{"", "b"} {
		for _, policy := range []string{"default", "ram-cache", "ram-cache-off", "snapshot"} {
			t.Run(host+"/"+policy, func(t *testing.T) {
				h := newHarness(t, host)
				h.must("spawn", "first-token", "SRV_ORB_HOST="+host)
				name := h.read().VM.Name
				s := h.read()
				s.Disk = "retained workspace"
				s.OtherDown = host != ""
				h.write(s)
				options := []string{"SRV_ORB_HOST=a"}
				switch policy {
				case "ram-cache":
					options = append(options, "SRV_ORB_RAM_CACHE=true")
				case "ram-cache-off":
					options = append(options, "SRV_ORB_RAM_CACHE=false")
				case "snapshot":
					options = append(options, "SRV_ORB_RAM_CACHE=true", "ORB_SNAPSHOT_ID=prepared-project")
				}
				h.must("pause", "", options...)
				h.must("pause", "", options...)
				s = h.read()
				wantSave := policy == "ram-cache"
				if s.Stops != 1 || s.SavedState != wantSave || (s.SaveStops == 1) != wantSave || s.VM.State != "stopped" {
					t.Fatalf("wrong pause behavior: stops=%d saved=%t save-stops=%d state=%s", s.Stops, s.SavedState, s.SaveStops, s.VM.State)
				}
				if policy == "snapshot" && len(s.Templates) != 1 {
					t.Fatal("snapshot pause did not publish a disk template")
				}
				h.must("spawn", "fresh-token", "SRV_ORB_HOST=a")
				s = h.read()
				wantRestores := 0
				if wantSave {
					wantRestores = 1
				}
				if s.Restores != wantRestores || s.VM.Name != name || s.VM.Generation != 2 || s.Disk != "retained workspace" || !strings.Contains(s.Environment, `ORB_TOKEN="fresh-token"`) {
					t.Fatalf("wake did not retain the orb and refresh bootstrap: %+v", s)
				}
			})
		}
	}
}

func TestDispatchSaveStateLostReply(t *testing.T) {
	h := newHarness(t, "b")
	h.must("spawn", "first-token", "SRV_ORB_HOST=b")
	s := h.read()
	s.LoseStop = true
	h.write(s)
	if _, err := h.run("pause", "", "SRV_ORB_RAM_CACHE=true"); err == nil {
		t.Fatal("lost save-state stop reply was not reported")
	}
	h.must("pause", "", "SRV_ORB_RAM_CACHE=true")
	s = h.read()
	if s.Stops != 1 || s.SaveStops != 1 || !s.SavedState {
		t.Fatal("retry changed or repeated the committed save-state stop")
	}
	h.must("spawn", "fresh-token")
	if s := h.read(); s.Restores != 1 || s.VM.Generation != 2 {
		t.Fatal("lost-reply reconciliation did not permit normal wake")
	}
}

func TestDispatchFailedStopStaysFenced(t *testing.T) {
	h := newHarness(t, "")
	h.must("spawn", "first-token")
	s := h.read()
	s.RejectStop = true
	h.write(s)
	for attempt := 0; attempt < 2; attempt++ {
		if _, err := h.run("pause", ""); err == nil {
			t.Fatal("failed stop was accepted")
		}
	}
	if _, err := h.run("spawn", "fresh-token"); err == nil {
		t.Fatal("failed stop allowed a fresh bootstrap")
	}
	s = h.read()
	if s.Stops != 1 || s.VM.State != "ready" || s.VM.Generation != 1 {
		t.Fatal("stop failure was retried as another stop or lost its fence")
	}
}

func TestDispatchFailedCachePauseRequiresOriginalTerminalReceipt(t *testing.T) {
	h := newHarness(t, "")
	h.must("spawn", "first-token")
	s := h.read()
	originalID, originalName := s.VM.ID, s.VM.Name
	s.InterruptedCacheStop = true
	h.write(s)
	if _, err := h.run("pause", "", "SRV_ORB_RAM_CACHE=true"); err == nil {
		t.Fatal("cache stop failure was not reported")
	}
	s = h.read()
	var requestID string
	for id, receipt := range s.Results {
		if receipt["command"] == "stop" {
			requestID = id
		}
	}
	if requestID == "" || s.SaveStops != 1 {
		t.Fatal("missing original bound cache stop")
	}
	// Model the VM stopping before the service can prove how it stopped.
	s.VM.State = "stopped"
	receipt := s.Results[requestID]
	h.write(s)
	if _, err := h.run("spawn", "premature"); err == nil {
		t.Fatal("observed stopped VM cleared the pending stop")
	}
	// A receipt for the wrong operation binding must not release the fence.
	binding := receipt["arguments"]
	receipt["phase"], receipt["arguments"] = "done", "[]"
	h.write(s)
	if _, err := h.run("spawn", "wrong-binding"); err == nil {
		t.Fatal("unbound terminal receipt cleared the pending stop")
	}
	if got := h.read(); got.Stops != 1 || got.VM.Generation != 1 || got.VM.State != "stopped" {
		t.Fatalf("dispatcher replayed the stop or woke without proof: %+v", got)
	}
	// The backend can now finish the same executing request. Require the
	// dispatcher to send that request, then read its terminal receipt.
	receipt["phase"], receipt["arguments"] = "executing", binding
	s.CanResumeCacheStop = true
	h.write(s)
	h.must("spawn", "after-terminal")
	if got := h.read(); got.Results[requestID]["phase"] != "done" || got.Stops != 1 || got.Creates != 1 || got.VM.ID != originalID || got.VM.Name != originalName || got.VM.State != "ready" || got.VM.Generation != 2 || !strings.Contains(got.Environment, "after-terminal") {
		t.Fatalf("terminal receipt did not wake the original Orb: %+v", got)
	}
}

func TestDispatchAcceptsCachePauseFinishedByReconciliation(t *testing.T) {
	h := newHarness(t, "")
	h.must("spawn", "first-token")
	s := h.read()
	s.InterruptedCacheStop = true
	h.write(s)
	if _, err := h.run("pause", "", "SRV_ORB_RAM_CACHE=true"); err == nil {
		t.Fatal("cache stop failure was not reported")
	}
	s = h.read()
	s.InterruptedCacheStop, s.ReconcileFirst = false, true
	h.write(s)
	h.must("spawn", "after-reconcile")
	if got := h.read(); got.Stops != 1 || got.VM.State != "ready" || got.VM.Generation != 2 {
		t.Fatalf("spawn after reconciliation finished the pause: %+v", got)
	}
}

func TestRetryPauseDoesNotStopRestartedOrb(t *testing.T) {
	for _, snapshot := range []bool{false, true} {
		t.Run(fmt.Sprintf("snapshot=%v", snapshot), func(t *testing.T) {
			h := newHarness(t, "")
			h.must("spawn", "first-token")
			s := h.read()
			s.LoseStop = true
			h.write(s)
			if _, err := h.run("pause", ""); err == nil {
				t.Fatal("expected lost stop reply")
			}
			s = h.read()
			if s.VM.State != "stopped" || s.Stops != 1 {
				t.Fatalf("original stop did not finish: %+v", s)
			}
			path := filepath.Join(h.dir, "state", s.VM.Name+".json")
			readRecord := func() record {
				t.Helper()
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				var r record
				if err := json.Unmarshal(data, &r); err != nil {
					t.Fatal(err)
				}
				return r
			}
			r := readRecord()
			proof := s.Results[r.RequestID]
			if r.Pending != "stop" || proof["phase"] != "done" {
				t.Fatal("lost reply must leave a pending stop with a committed receipt")
			}
			// Each dispatch is a fresh process. Start through fake SSH, without
			// resolving or modifying the dispatcher's durable pending intent.
			if out, err := h.ssh(append([]string{"start", r.Name, "--expect", "10000000-0000-4000-8000-000000000001"}, identity(r)...)...); err != nil {
				t.Fatalf("external start: %v: %s", err, out)
			}
			s = h.read()
			delete(s.Results, r.RequestID)
			var options []string
			if snapshot {
				options = []string{"ORB_SNAPSHOT_ID=prepared-project"}
			}
			for _, receipt := range []string{"missing", "stale"} {
				if receipt == "stale" {
					proof["id"] = "20000000-0000-4000-8000-000000000002"
					s.Results[r.RequestID] = proof
				}
				h.write(s)
				if _, err := h.run("pause", "", options...); err == nil {
					t.Fatalf("retry accepted %s receipt", receipt)
				}
				if after := readRecord(); after.Pending != "stop" || after.RequestID != r.RequestID {
					t.Fatalf("%s receipt released or replaced pending stop", receipt)
				}
				s = h.read()
				if s.Stops != 1 || s.VM.State != "ready" || len(s.Templates) != 0 {
					t.Fatalf("retry mutated restarted orb with %s receipt", receipt)
				}
			}
			proof["id"] = r.RequestID
			s.Results[r.RequestID] = proof
			h.write(s)
			if snapshot {
				out, err := h.run("pause", "", "ORB_SNAPSHOT_ID=prepared-project")
				if err == nil || !strings.Contains(out, "orb restarted after the original pause") {
					t.Fatalf("snapshot retry should reject the restarted Orb: %s (%v)", out, err)
				}
			} else {
				h.must("pause", "")
			}
			if after := readRecord(); after.Pending != "" || after.RequestID != "" {
				t.Fatal("matching receipt did not release original stop")
			}
			if got := h.read(); got.Stops != 1 || got.VM.State != "ready" || len(got.Templates) != 0 {
				t.Fatalf("retry stopped the successor: %+v", got)
			}
		})
	}
}

func TestDispatchSnapshotAfterSaveStatePause(t *testing.T) {
	h := newHarness(t, "")
	h.must("spawn", "first-token")
	s := h.read()
	s.Disk = "prepared disk"
	h.write(s)
	h.must("pause", "", "SRV_ORB_RAM_CACHE=true")
	h.must("pause", "", "ORB_SNAPSHOT_ID=prepared-project")
	s = h.read()
	if s.Stops != 1 || !s.SavedState || s.Disk != "prepared disk" || len(s.Templates) != 1 {
		t.Fatal("snapshot pause changed the stopped source or issued another stop")
	}
	for _, disk := range s.Templates {
		if disk != "prepared disk" {
			t.Fatal("template did not retain prepared disk contents")
		}
	}
	h.must("spawn", "fresh-token")
	if h.read().Restores != 1 {
		t.Fatal("snapshot pause discarded the source's saved RAM")
	}
}

func TestDispatchAdmissionRefusedCreate(t *testing.T) {
	h := newHarness(t, "b")
	s := h.read()
	s.RefuseCreate = true
	h.write(s)
	if _, err := h.run("spawn", "token", "SRV_ORB_HOST=b"); err == nil {
		t.Fatal("refused create not reported")
	}
	// A refusal allocated nothing, so delete needs no VM and no receipt.
	h.must("delete", "")
	if _, err := h.run("spawn", "token", "SRV_ORB_HOST=b"); err == nil {
		t.Fatal("refused create not reported after delete")
	}
	s = h.read()
	s.RefuseCreate = false
	h.write(s)
	h.must("spawn", "retry-token", "SRV_ORB_HOST=b")
	if s := h.read(); s.CreateAttempts != 3 || s.Creates != 1 || s.VM == nil {
		t.Fatal("retry after admission refusal did not create exactly one orb", s.CreateAttempts, s.Creates)
	}
}

func TestDispatchUncertainOutcomes(t *testing.T) {
	for _, accepted := range []bool{false, true} {
		t.Run(fmt.Sprint(accepted), func(t *testing.T) {
			h := newHarness(t, "b")
			s := h.read()
			s.RejectCreate, s.LoseCreate = !accepted, accepted
			h.write(s)
			if _, err := h.run("spawn", "token", "SRV_ORB_HOST=b"); err == nil {
				t.Fatal("create failure not reported")
			}
			s = h.read()
			s.RejectCreate, s.LoseCreate = false, false
			h.write(s)
			if accepted {
				if _, err := h.run("spawn", "fresh-token"); err == nil {
					t.Fatal("unknown create adopted automatically")
				}
				cmd := exec.Command(h.program, "bind", "amp-thread/with spaces and 'quotes'", s.VM.ID)
				cmd.Env = append(os.Environ(), "PATH="+h.dir+":"+os.Getenv("PATH"), "SRV_ORB_TEST_MODE=dispatch", "SRV_ORB_TEST_SERVER="+filepath.Join(h.dir, "server.json"), "SRV_ORB_STATE_DIR="+filepath.Join(h.dir, "state"), "SRV_ORB_ENDPOINT=srv", "SRV_ORB_IMAGE=amp-orb")
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatal(err, string(out))
				}
				h.must("spawn", "fresh-token")
				s = h.read()
				s.Disk = "work saved before pause"
				s.LoseStop = true
				h.write(s)
				if _, err := h.run("pause", ""); err == nil {
					t.Fatal("lost stop response not reported")
				}
				h.must("pause", "") // Read terminal request, not stopped-state inference.
				s = h.read()
				if s.VM.State != "stopped" || s.Disk != "work saved before pause" {
					t.Fatal("pause retry did not preserve the stopped VM and its disk")
				}
				s.LoseDelete = true
				h.write(s)
				if _, err := h.run("delete", ""); err == nil {
					t.Fatal("lost delete response not reported")
				}
				h.must("delete", "") // Read committed receipt, not inventory absence.
			} else {
				if out, err := h.run("spawn", "token"); err == nil || !strings.Contains(out, "unknown") {
					t.Fatalf("uncertain create was retried: %v %s", err, out)
				}
				if h.read().VM != nil {
					t.Fatal("retry allocated another VM")
				}
			}
		})
	}
}

func TestDispatchResumesSameDeleteIntent(t *testing.T) {
	for _, failure := range []string{"before-submit", "preflight"} {
		t.Run(failure, func(t *testing.T) {
			h := newHarness(t, "")
			h.must("spawn", "token")
			s := h.read()
			name := s.VM.Name
			s.RejectDelete = true
			h.write(s)
			if _, err := h.run("delete", ""); err == nil {
				t.Fatal("expected rejection")
			}
			original := h.read().DeleteRequestID
			if original == "" {
				t.Fatal("no bound request")
			}
			s = h.read()
			s.RejectDelete = false
			// v3 remains exercised by the other lifecycle tests.
			s.ProofVersion = 4
			if failure == "before-submit" {
				s.DeleteRequestID = ""
				s.ProofVersion = 5
			}
			s.LoseDelete = true
			h.write(s)
			h.must("delete", "") // A separate receipt lookup confirms the lost reply.
			s = h.read()
			if s.VM != nil || s.Proof["request_id"] != original {
				t.Fatal("retry lost binding or failed to delete")
			}
			h.must("delete", "")
			data, err := os.ReadFile(filepath.Join(h.dir, "state", name+".json"))
			var r record
			if err != nil || json.Unmarshal(data, &r) != nil || r.Phase != "deleted" || r.RequestID != original {
				t.Fatal("not finalized", string(data), err)
			}
			h.must("spawn", "after-cleanup-token")
			if s := h.read(); s.Creates != 2 || s.VM.Name == name || s.Disk != "fresh disk" {
				t.Fatal("valid v4/v5 receipt did not permit fresh compute")
			}
		})
	}
}

func TestDispatchProviderProxyBypass(t *testing.T) {
	// Unset keeps the payload byte-compatible with older backends and guest
	// images: no proxy_bypass key is sent at all.
	h := newHarness(t, "")
	h.must("spawn", "token")
	if s := h.read(); s.ProxyBypass != nil {
		t.Fatalf("unset SRV_ORB_PROXY_BYPASS was sent: %q", *s.ProxyBypass)
	}
	h.must("spawn", "fresh-token", "SRV_ORB_PROXY_BYPASS=.tail1234.ts.net")
	if s := h.read(); s.ProxyBypass == nil || *s.ProxyBypass != ".tail1234.ts.net" {
		t.Fatalf("provider bypass destination not forwarded: %+v", s.ProxyBypass)
	}
	h.must("spawn", "list-token", "SRV_ORB_PROXY_BYPASS=.corp.example,.tail1234.ts.net")
	if s := h.read(); s.ProxyBypass == nil || *s.ProxyBypass != ".corp.example,.tail1234.ts.net" {
		t.Fatalf("provider bypass list not forwarded verbatim: %+v", s.ProxyBypass)
	}
	h.must("spawn", "fqdn-token", "SRV_ORB_PROXY_BYPASS=.example.com.")
	if s := h.read(); s.ProxyBypass == nil || *s.ProxyBypass != ".example.com." {
		t.Fatalf("FQDN bypass destination not forwarded verbatim: %+v", s.ProxyBypass)
	}
	nine := strings.Join([]string{"e1.example", "e2.example", "e3.example", "e4.example", "e5.example", "e6.example", "e7.example", "e8.example", "e9.example"}, ",")
	limit := strings.Repeat("a,", 255) + "aa" // Exactly 512 bytes, all valid tokens.
	for _, accepted := range []string{".x.com,.x.com", "localhost,127.0.0.1,169.254.169.254,.ts.net", nine, limit} {
		h.must("spawn", "accepted-token", "SRV_ORB_PROXY_BYPASS="+accepted)
		if s := h.read(); s.ProxyBypass == nil || *s.ProxyBypass != accepted {
			t.Fatalf("bypass list not forwarded verbatim: want %q, got %+v", accepted, s.ProxyBypass)
		}
	}
	for _, invalid := range []string{"", "a b", "a*b", `a"b`, "a\\b", "a\nb", "a:b", "a/b", "a?b", "a#b", "a@b", ".", "..", "-", "_", "http://internal", strings.Repeat("x", 254),
		",a", "a,", "a,,b", "a, b", "::1", "100.64.0.0/10", "höst", limit + "a"} {
		// A bootstrapped orb keeps its generation and never sees the invalid value.
		h := newHarness(t, "")
		h.must("spawn", "first")
		before := h.read()
		out, err := h.run("spawn", "second", "SRV_ORB_PROXY_BYPASS="+invalid)
		if err == nil || !strings.Contains(out, "SRV_ORB_PROXY_BYPASS") {
			t.Fatalf("invalid SRV_ORB_PROXY_BYPASS %q accepted: %v %s", invalid, err, out)
		}
		after := h.read()
		if after.VM == nil || after.VM.Generation != before.VM.Generation || after.ProxyBypass != nil {
			t.Fatalf("invalid SRV_ORB_PROXY_BYPASS %q reached bootstrap", invalid)
		}
	}
}

func TestProxyBypassRejectedBeforeComputeChanges(t *testing.T) {
	for _, state := range []string{"new", "stopped", "deleted"} {
		t.Run(state, func(t *testing.T) {
			h := newHarness(t, "")
			if state != "new" {
				h.must("spawn", "initial")
				if state == "stopped" {
					h.must("pause", "")
				} else {
					h.must("delete", "")
				}
			}
			before, err := os.ReadFile(filepath.Join(h.dir, "server.json"))
			if err != nil {
				t.Fatal(err)
			}
			invalid := "SRV_ORB_PROXY_BYPASS=http://internal"
			out, err := h.run("spawn", "invalid-config", invalid)
			if err == nil || !strings.Contains(out, "SRV_ORB_PROXY_BYPASS") {
				t.Fatalf("invalid bypass was not rejected: %v %s", err, out)
			}
			after, err := os.ReadFile(filepath.Join(h.dir, "server.json"))
			if err != nil || !bytes.Equal(before, after) {
				t.Fatalf("invalid bypass changed backend state before rejection: %v", err)
			}
			// Correcting the configuration permits a normal retry. The invalid
			// setting must never prevent stopping or deleting existing compute.
			h.must("spawn", "corrected", "SRV_ORB_PROXY_BYPASS=.corp.example")
			if s := h.read(); s.VM == nil || s.VM.State != "ready" || s.ProxyBypass == nil || *s.ProxyBypass != ".corp.example" {
				t.Fatal("corrected spawn did not bootstrap compute")
			}
			h.must("pause", "", invalid)
			h.must("delete", "", invalid)
			if h.read().VM != nil {
				t.Fatal("invalid bypass prevented deletion")
			}
		})
	}
}

func TestObservedStoppedDoesNotResolveLateOperation(t *testing.T) {
	h := newHarness(t, "")
	h.must("spawn", "original")
	s := h.read()
	s.LateStop = true
	h.write(s)
	if _, err := h.run("pause", ""); err == nil {
		t.Fatal("unfinished operation succeeded")
	}
	s = h.read()
	if s.VM.State != "stopped" {
		t.Fatal("fixture must expose stopped before operation completes")
	}
	for _, operation := range []string{"spawn", "pause", "delete"} {
		if _, err := h.run(operation, "premature"); err == nil {
			t.Fatal("observation cleared pending", operation)
		}
	}
	if h.read().Environment != s.Environment {
		t.Fatal("fresh token delivered while old stop could still land")
	}
	// The old execution completes AFTER those observations. Its exact terminal
	// receipt, not another inspect, is the first admissible recovery evidence.
	for _, result := range s.Results {
		if result["command"] == "stop" {
			result["phase"] = "done"
		}
	}
	s.LateStop = false
	h.write(s)
	h.must("spawn", "after-terminal")
	if h.read().VM.State != "ready" || !strings.Contains(h.read().Environment, "after-terminal") {
		t.Fatal("terminal recovery failed")
	}
}

func TestBootstrapLostRepliesAndMonotonicRecovery(t *testing.T) {
	for _, terminal := range []bool{false, true} {
		t.Run(fmt.Sprint(terminal), func(t *testing.T) {
			h := newHarness(t, "")
			s := h.read()
			s.FailGuest, s.LoseBootstrap = !terminal, terminal
			h.write(s)
			if _, err := h.run("spawn", "old"); err == nil {
				t.Fatal("lost reply not reported")
			}
			s = h.read()
			if s.VM.Generation != 1 {
				t.Fatal("first generation not admitted")
			}
			s.FailGuest, s.LoseBootstrap = false, false
			h.write(s)
			h.must("spawn", "new")
			if s = h.read(); s.VM.Generation != 2 || !strings.Contains(s.Environment, `ORB_TOKEN="new"`) {
				t.Fatal("new generation not applied")
			}
			path := filepath.Join(h.dir, "state", s.VM.Name+".json")
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var state map[string]any
			if err := json.Unmarshal(data, &state); err != nil {
				t.Fatal(err)
			}
			for _, bad := range []any{nil, float64(1)} {
				state["bootstrap_generation"] = bad
				if err := save(path, state); err != nil {
					t.Fatal(err)
				}
				if _, err := h.run("spawn", "rollback"); err == nil {
					t.Fatal("provider counter loss/rollback adopted")
				}
			}
			// Crash after fsync of generation 3 but before SSH: no srv row is
			// evidence of neither execution nor cancellation. Allocate 4, not 3.
			state["bootstrap_generation"], state["bootstrap_floor"] = 3, 2
			state["pending"], state["request_id"] = "bootstrap", "12345678-1111-4222-8333-123456789abc"
			if err := save(path, state); err != nil {
				t.Fatal(err)
			}
			h.must("spawn", "after-crash")
			s = h.read()
			if s.VM.Generation != 4 {
				t.Fatal("unsent generation reused", s.VM.Generation)
			}
			// Provider survives another process restart. Lower backend state is
			// not adopted, and higher backend state is not silently caught up.
			for _, bad := range []int64{0, 5} {
				s.VM.Generation = bad
				h.write(s)
				if _, err := h.run("spawn", "rollback"); err == nil {
					t.Fatal("rollback adopted", bad)
				}
			}
		})
	}
}

func TestDispatchRejectsUnsafeInputsAndInventory(t *testing.T) {
	for _, scenario := range []string{"unreachable", "bad-inventory", "wrong-image", "missing-token", "guest-error"} {
		t.Run(scenario, func(t *testing.T) {
			h := newHarness(t, "b")
			s := h.read()
			s.Unreachable = scenario == "unreachable"
			s.BadInventory = scenario == "bad-inventory"
			s.FailGuest = scenario == "guest-error"
			h.write(s)
			extra := []string{}
			if scenario == "wrong-image" {
				extra = append(extra, "ORB_IMAGE=unprepared")
			}
			if scenario == "missing-token" {
				extra = append(extra, "ORB_TOKEN=")
			}
			out, err := h.run("spawn", "private-token", extra...)
			if err == nil || strings.Contains(out, "private-token") {
				t.Fatalf("expected credential-safe failure: %v %s", err, out)
			}
			if scenario != "guest-error" && h.read().VM != nil {
				t.Fatal("invalid request allocated VM")
			}
		})
	}
}

func TestDispatchSerializesSameOrb(t *testing.T) {
	h := newHarness(t, "b")
	results := make(chan error, 2)
	for range 2 {
		go func() {
			out, err := h.run("spawn", "token")
			if err != nil {
				err = fmt.Errorf("%w: %s", err, out)
			}
			results <- err
		}()
	}
	for range 2 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	if h.read().VM == nil || h.read().Disk != "fresh disk" {
		t.Fatal("concurrent spawn did not leave one usable VM")
	}
}

func TestDispatchDoesNotReplaceMissingDisk(t *testing.T) {
	h := newHarness(t, "b")
	h.must("spawn", "token")
	s := h.read()
	s.VM, s.Disk = nil, ""
	h.write(s)
	if out, err := h.run("spawn", "token"); err == nil || !strings.Contains(out, "missing") {
		t.Fatalf("expected missing-disk error: %v %s", err, out)
	}
	if h.read().VM != nil {
		t.Fatal("lost orb was silently replaced with a fresh VM")
	}
}

func TestExternalDeleteCompute(t *testing.T) {
	for _, scenario := range []string{"running", "paused", "lost-reply", "pending-bootstrap", "pending-stop", "pending-delete", "failed-delete"} {
		t.Run(scenario, func(t *testing.T) {
			host := "b"
			if scenario == "paused" {
				host = ""
			}
			h := newHarness(t, host)
			if scenario == "pending-bootstrap" {
				s := h.read()
				s.FailGuest = true
				h.write(s)
			}
			if out, err := h.run("spawn", "token", "SRV_ORB_HOST="+host); (err != nil) != (scenario == "pending-bootstrap") {
				t.Fatalf("unexpected bootstrap result: %v %s", err, out)
			}
			if scenario == "paused" {
				h.must("pause", "")
			}
			s := h.read()
			id, name := s.VM.ID, s.VM.Name
			if scenario == "pending-stop" {
				s.LateStop = true
				h.write(s)
				if _, err := h.run("pause", ""); err == nil {
					t.Fatal("expected uncertain stop")
				}
				s = h.read()
			}
			s.Disk = "work deliberately discarded"
			s.OtherDown = host != "" // Reconciliation must use the recorded backend.
			s.LoseDelete = scenario == "lost-reply"
			s.RejectDelete = scenario == "failed-delete"
			h.write(s)
			path := filepath.Join(h.dir, "state", name+".json")
			if scenario == "pending-delete" {
				// Crash after saving provider intent, before submitting it.
				data, err := os.ReadFile(path)
				var r record
				if err != nil || json.Unmarshal(data, &r) != nil {
					t.Fatal("cannot read provider state", err)
				}
				r.Phase, r.RequestID = "deleting", "aaaaaaaa-1234-4234-8234-123456789abc"
				if err := save(path, r); err != nil {
					t.Fatal(err)
				}
			}
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if out, err := h.ssh("delete", name); (err != nil) != (s.LoseDelete || s.RejectDelete) {
				t.Fatal("unexpected SSH deletion result", err, out)
			}
			after, err := os.ReadFile(path)
			if err != nil || string(before) != string(after) {
				t.Fatal("manual deletion must leave provider state untouched", err)
			}
			if scenario == "failed-delete" {
				// Model a failure after fencing but before receipt publication.
				s = h.read()
				s.VM.State = "deleting"
				h.write(s)
				if _, err := h.run("spawn", "blocked-token"); err == nil || h.read().Creates != 1 {
					t.Fatal("unfinished manual deletion allowed fresh compute")
				}
				s.RejectDelete = false
				h.write(s)
				if out, err := h.ssh("delete", name); err != nil {
					t.Fatal("manual deletion retry failed", err, out)
				}
			}
			s = h.read()
			s.FailGuest, s.LateStop = false, false
			h.write(s)
			if scenario == "paused" {
				h.must("pause", "") // Reconcile without allocating anything.
				h.must("pause", "")
			} else if scenario == "lost-reply" {
				h.must("delete", "")
				h.must("delete", "")
			}
			if h.read().VM != nil {
				t.Fatal("pause/delete recreated manually deleted compute")
			}
			h.must("spawn", "new-token", "SRV_ORB_HOST="+host)
			h.must("spawn", "repeat-token")
			if s := h.read(); s.Creates != 2 || s.VM.ID == id || s.VM.Name == name || s.Disk != "fresh disk" {
				t.Fatal("manual deletion did not yield exactly one fresh successor")
			}
			data, err := os.ReadFile(path + ".cleanup")
			var proof map[string]any
			if err != nil || json.Unmarshal(data, &proof) != nil || proof["instance_id"] != id || proof["request_id"] != s.Proof["request_id"] {
				t.Fatal("external cleanup receipt was not retained", err)
			}
		})
	}
}

func TestExternalDeleteRequiresBoundReceipt(t *testing.T) {
	for _, failure := range []string{"missing", "backend", "uuid", "created-at", "partial", "unreachable", "name-reused", "local-write"} {
		t.Run(failure, func(t *testing.T) {
			h := newHarness(t, "")
			h.must("spawn", "old-token")
			old := *h.read().VM
			path := filepath.Join(h.dir, "state", old.Name+".json")
			if out, err := h.ssh("delete", old.Name); err != nil {
				t.Fatal(err, out)
			}
			original := h.read()
			s := h.read()
			switch failure {
			case "missing":
				s.Proof = nil
			case "backend":
				s.Proof["backend_id"] = "other-backend"
			case "uuid":
				s.Proof["instance_id"] = "22222222-2222-4222-8222-222222222222"
			case "created-at":
				s.Proof["created_at"] = "2025-01-02T03:04:05Z"
			case "partial":
				s.Proof["storage_absent"] = false
			case "unreachable":
				s.Unreachable = true
			case "name-reused":
				s.VM = &old
				s.VM.ID = "22222222-2222-4222-8222-222222222222"
				s.Disk = "another instance must not be touched"
			case "local-write":
				if err := os.Mkdir(path+".cleanup", 0700); err != nil {
					t.Fatal(err)
				}
			}
			h.write(s)
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := h.run("spawn", "blocked-token"); err == nil {
				t.Fatal("unproven deletion or lost local receipt accepted")
			}
			after, err := os.ReadFile(path)
			if err != nil || string(after) != string(before) || h.read().Creates != 1 {
				t.Fatal("failed reconciliation replaced the recorded incarnation", err)
			}
			if failure == "name-reused" && (h.read().VM.ID != s.VM.ID || h.read().Disk != s.Disk) {
				t.Fatal("replacement with reused name was changed")
			}
			if failure == "local-write" {
				if err := os.Remove(path + ".cleanup"); err != nil {
					t.Fatal(err)
				}
			}
			h.write(original)
			h.must("spawn", "recovered-token")
			h.must("spawn", "repeated-token")
			if s := h.read(); s.Creates != 2 || s.VM.Name == old.Name || s.Disk != "fresh disk" {
				t.Fatal("retry did not leave exactly one fresh successor")
			}
		})
	}
}

func TestRetireCommandRemoved(t *testing.T) {
	for _, scenario := range []string{"command", "env-only", "unknown-orb"} {
		t.Run(scenario, func(t *testing.T) {
			h := newHarness(t, "")
			h.must("spawn", "token")
			s := h.read()
			args := []string{"retire", "amp-thread/with spaces and 'quotes'", s.VM.ID}
			operation := "delete"
			switch scenario {
			case "env-only":
				args, operation = nil, "retire"
			case "unknown-orb":
				args[1] = "unknown-orb"
			}
			before, err := os.ReadFile(filepath.Join(h.dir, "server.json"))
			if err != nil {
				t.Fatal(err)
			}
			// A malformed operator invocation must not fall back to an Amp
			// delete job inherited from the environment.
			if out, err := h.runArgs(args, operation, ""); err == nil {
				t.Fatal("removed retirement command succeeded", out)
			}
			after, err := os.ReadFile(filepath.Join(h.dir, "server.json"))
			if err != nil || string(before) != string(after) {
				t.Fatal("rejected retirement changed server state", err)
			}
			if scenario == "unknown-orb" {
				// A typo must not leave a lock-only record that poisons a later
				// legitimate first spawn for that ID.
				h.must("delete", "")
				h.must("spawn", "new-token", "ORB_ID=unknown-orb")
			}
		})
	}
}

func TestFreshComputeRejectsWaitingProviderJobs(t *testing.T) {
	for _, operation := range []string{"spawn", "pause", "delete"} {
		t.Run(operation, func(t *testing.T) {
			h := newHarness(t, "b")
			h.must("spawn", "first-token", "SRV_ORB_HOST=b")
			old := h.read().VM
			orbID := "amp-thread/with spaces and 'quotes'"
			h.must("delete", "")
			path := filepath.Join(h.dir, "state", old.Name+".json")
			lock, err := os.OpenFile(path+".lock", os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Close()
			if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX); err != nil {
				t.Fatal(err)
			}
			fd, err := unix.InotifyInit1(unix.IN_CLOEXEC)
			if err != nil {
				t.Fatal(err)
			}
			defer unix.Close(fd)
			if _, err := unix.InotifyAddWatch(fd, path+".lock", unix.IN_OPEN); err != nil {
				t.Fatal(err)
			}
			result := make(chan error, 1)
			go func() {
				out, err := h.run(operation, "stale-token")
				if err == nil || !strings.Contains(out, "refusing a stale local job") {
					result <- fmt.Errorf("expected stale-job rejection, got %v: %s", err, out)
					return
				}
				result <- nil
			}()
			// Opening the lock follows reading the admitted identity. Observe
			// that event while holding the lock, rather than guessing with sleeps.
			poll := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
			if n, err := unix.Poll(poll, 10000); err != nil || n != 1 {
				t.Fatalf("provider did not reach the held lock: %d, %v", n, err)
			}
			// Simulate a concurrent spawn having published its successor while
			// the old job waits. It must not bootstrap, stop or delete that VM.
			if err := save(path, record{OrbID: orbID, Endpoint: "srv", Name: orbName(orbID, old.ID), Host: "b", Phase: "new", PreviousInstanceID: old.ID}); err != nil {
				t.Fatal(err)
			}
			read := func(path string) string {
				t.Helper()
				b, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				return string(b)
			}
			serverPath := filepath.Join(h.dir, "server.json")
			wantState, wantServer := read(path), read(serverPath)
			if err := unix.Flock(int(lock.Fd()), unix.LOCK_UN); err != nil {
				t.Fatal(err)
			}
			if err := <-result; err != nil {
				t.Fatal(err)
			}
			if read(path) != wantState || read(serverPath) != wantServer {
				t.Fatal("stale provider job changed successor state or backend")
			}
		})
	}
}

func TestFreshComputeLifecycle(t *testing.T) {
	for _, template := range []bool{false, true} {
		t.Run(fmt.Sprint(template), func(t *testing.T) {
			h := newHarness(t, "b")
			h.must("spawn", "first-token", "SRV_ORB_HOST=b")
			statePath := filepath.Join(h.dir, "state", h.read().VM.Name+".json")
			snapshot := "ORB_SNAPSHOT_ID="
			wantDisk := "fresh disk"
			if template {
				s := h.read()
				s.Disk = "prepared project"
				h.write(s)
				snapshot += "prepared-project"
				h.must("pause", "", snapshot)
				h.must("spawn", "template-token", snapshot)
				wantDisk = "prepared project"
			}
			for cycle := 0; cycle < 2; cycle++ {
				s := h.read()
				oldID, oldName := s.VM.ID, s.VM.Name
				s.Disk = "uncommitted work deliberately discarded"
				h.write(s)
				if cycle == 0 {
					if out, err := h.ssh("delete", oldName); err != nil {
						t.Fatal(err, out)
					}
				} else {
					h.must("delete", "")
				}
				// Reconcile both entry points without creating compute yet.
				h.must("delete", "")
				h.must("delete", "")
				if h.read().VM != nil {
					t.Fatal("delete retry recreated compute")
				}
				proofPath := filepath.Join(h.dir, "state", oldName+".json.cleanup")
				proof, err := os.ReadFile(proofPath)
				if err != nil {
					t.Fatal(err)
				}
				h.must("spawn", "fresh-token", snapshot)
				s = h.read()
				if s.Creates != cycle+2 || s.VM.ID == oldID || s.VM.Name == oldName || s.VM.Generation != 1 || s.Disk != wantDisk || !strings.Contains(s.Environment, `ORB_TOKEN="fresh-token"`) {
					t.Fatalf("fresh spawn did not create an independent workspace: %+v", s.VM)
				}
				// A damaged old archive must not block a healthy successor. No
				// archive is created by the new lifecycle in the first place.
				archive := statePath + ".retired-" + oldID
				if _, err := os.Stat(archive); !os.IsNotExist(err) {
					t.Fatal("unexpected predecessor archive", err)
				}
				if err := os.WriteFile(archive, []byte("legacy damaged archive"), 0600); err != nil {
					t.Fatal(err)
				}
				newID := s.VM.ID
				s.Disk = "new work survives resume"
				h.write(s)
				h.must("spawn", "repeat-token")
				h.must("pause", "")
				if err := os.Remove(archive); err != nil {
					t.Fatal(err)
				}
				h.must("spawn", "resume-token")
				s = h.read()
				if s.Creates != cycle+2 || s.VM.ID != newID || s.Disk != "new work survives resume" {
					t.Fatal("fresh workspace was reset instead of resumed")
				}
				retained, err := os.ReadFile(proofPath)
				if err != nil || string(retained) != string(proof) {
					t.Fatal("prior cleanup receipt was overwritten", err)
				}
			}
			h.must("delete", "")
		})
	}
}

func TestSpawnResumesDeletion(t *testing.T) {
	for _, phase := range []string{"deleting", "retiring"} {
		t.Run(phase, func(t *testing.T) {
			h := newHarness(t, "")
			h.must("spawn", "token")
			s := h.read()
			old := *s.VM
			s.RejectDelete = true
			h.write(s)
			if _, err := h.run("delete", ""); err == nil {
				t.Fatal("expected cleanup failure")
			}
			request := h.read().DeleteRequestID
			path := filepath.Join(h.dir, "state", old.Name+".json")
			data, err := os.ReadFile(path)
			var r record
			if err != nil || json.Unmarshal(data, &r) != nil {
				t.Fatal("cannot read pending deletion", err)
			}
			r.Phase = phase // Also exercise records left by older dispatchers.
			if err := save(path, r); err != nil {
				t.Fatal(err)
			}
			if _, err := h.run("spawn", "blocked-token"); err == nil {
				t.Fatal("spawn ignored cleanup failure")
			}
			s = h.read()
			if s.Creates != 1 || s.VM.ID != old.ID || s.VM.Generation != old.Generation || s.DeleteRequestID != request {
				t.Fatal("failed cleanup changed compute or its owning request")
			}
			s.RejectDelete, s.LoseDelete = false, true
			h.write(s)
			h.must("spawn", "lost-reply-token")
			if s := h.read(); s.Creates != 2 || s.Proof["request_id"] != request {
				t.Fatal("spawn did not finish the original deletion before replacement")
			}
			h.must("spawn", "repeat-token")
			if s := h.read(); s.Creates != 2 || s.VM.ID == old.ID || s.VM.Name == old.Name || s.Disk != "fresh disk" {
				t.Fatal("cleanup retry did not leave exactly one successor")
			}
		})
	}
}

func TestFreshComputeRequiresCleanupProof(t *testing.T) {
	for _, scenario := range []string{"missing-proof", "partial-proof", "wrong-id", "wrong-request", "missing-binding"} {
		t.Run(scenario, func(t *testing.T) {
			h := newHarness(t, "")
			h.must("spawn", "token")
			s := h.read()
			name := s.VM.Name
			path := filepath.Join(h.dir, "state", name+".json")
			h.must("delete", "")
			original, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			s = h.read()
			switch scenario {
			case "wrong-id":
				s.Proof["instance_id"] = "22222222-2222-4222-8222-222222222222"
			case "wrong-request":
				s.Proof["request_id"] = "22222222-2222-4222-8222-222222222222"
			case "missing-proof":
				if err := os.Remove(path + ".cleanup"); err != nil {
					t.Fatal(err)
				}
			case "partial-proof":
				delete(s.Proof, "gateways_absent")
			case "missing-binding":
				data, err := os.ReadFile(path)
				var r record
				if err != nil || json.Unmarshal(data, &r) != nil {
					t.Fatal("cannot read deletion", err)
				}
				r.InstanceID, r.RequestID = "", ""
				if err := save(path, r); err != nil {
					t.Fatal(err)
				}
			}
			if scenario != "missing-proof" {
				if err := save(path+".cleanup", s.Proof); err != nil {
					t.Fatal(err)
				}
			}
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			server, err := os.ReadFile(filepath.Join(h.dir, "server.json"))
			if err != nil {
				t.Fatal(err)
			}
			if out, err := h.run("spawn", "blocked-token"); err == nil {
				t.Fatal("unproven fresh compute accepted", out)
			}
			after, err := os.ReadFile(path)
			if err != nil || string(before) != string(after) {
				t.Fatal("rejection changed current incarnation", err)
			}
			after, err = os.ReadFile(filepath.Join(h.dir, "server.json"))
			if err != nil || string(server) != string(after) {
				t.Fatal("rejection changed backend state", err)
			}
			// Restoring the original evidence permits the same spawn to retry.
			if err := os.WriteFile(path, original, 0600); err != nil {
				t.Fatal(err)
			}
			if err := save(path+".cleanup", h.read().Proof); err != nil {
				t.Fatal(err)
			}
			h.must("spawn", "recovered-token")
			if s := h.read(); s.Creates != 2 || s.Disk != "fresh disk" {
				t.Fatal("restored evidence did not permit fresh compute")
			}
		})
	}
}

func TestFreshComputeRecovery(t *testing.T) {
	for _, scenario := range []string{"legacy-retired", "published", "unreachable", "lost-create", "rejected-create", "lost-bootstrap"} {
		t.Run(scenario, func(t *testing.T) {
			h := newHarness(t, "b")
			h.must("spawn", "first-token", "SRV_ORB_HOST=b")
			old := *h.read().VM
			path := filepath.Join(h.dir, "state", old.Name+".json")
			h.must("delete", "")
			data, err := os.ReadFile(path)
			var r record
			if err != nil || json.Unmarshal(data, &r) != nil {
				t.Fatal("cannot read completed deletion", err)
			}
			if scenario == "legacy-retired" {
				r.Phase = "retired"
			} else if scenario == "published" {
				// Crash after durable successor publication, before create. This
				// is also the state left by the removed fresh-start command.
				r = record{OrbID: r.OrbID, Endpoint: "srv", Name: orbName(r.OrbID, old.ID), Host: "b", Phase: "new", PreviousInstanceID: old.ID}
			}
			if err := save(path, r); err != nil {
				t.Fatal(err)
			}
			if scenario == "legacy-retired" {
				if out, err := h.runArgs([]string{"fresh-start", r.OrbID, old.ID}, "delete", ""); err == nil || !strings.Contains(out, "usage:") {
					t.Fatal("removed command accepted or fell through to inherited job", err, out)
				}
				if _, err := h.run("fresh-start", ""); err == nil {
					t.Fatal("removed operation accepted through environment")
				}
			}
			s := h.read()
			s.Unreachable = scenario == "unreachable"
			s.LoseCreate = scenario == "lost-create"
			s.RejectCreate = scenario == "rejected-create"
			s.LoseBootstrap = scenario == "lost-bootstrap"
			h.write(s)
			out, err := h.run("spawn", "new-token", "SRV_ORB_HOST=b")
			if (err != nil) != (scenario != "legacy-retired" && scenario != "published") {
				t.Fatal("unexpected first spawn result", err, out)
			}
			s = h.read()
			s.Unreachable, s.LoseCreate, s.RejectCreate, s.LoseBootstrap = false, false, false, false
			h.write(s)
			if scenario == "lost-create" || scenario == "rejected-create" {
				if _, err := h.run("spawn", "retry-token"); err == nil || h.read().Creates != s.Creates {
					t.Fatal("uncertain successor creation was adopted or retried")
				}
				if scenario == "rejected-create" {
					if s.VM != nil || s.Creates != 1 {
						t.Fatal("rejected create unexpectedly allocated a successor")
					}
					return // Unknown outcome remains fenced; no safe automatic retry.
				}
				if out, err := h.runArgs([]string{"bind", r.OrbID, s.VM.ID}, "", ""); err != nil {
					t.Fatal("cannot bind reconciled successor", err, out)
				}
			}
			h.must("spawn", "retry-token")
			s = h.read()
			if s.Creates != 2 || s.VM.ID == old.ID || s.VM.Name == old.Name || s.Disk != "fresh disk" || !strings.Contains(s.Environment, `ORB_TOKEN="retry-token"`) {
				t.Fatal("retry did not leave one independently bound successor")
			}
		})
	}
}

func TestDeleteBeforeFirstSpawn(t *testing.T) {
	for _, phase := range []string{"current", "deleted", "new"} {
		t.Run(phase, func(t *testing.T) {
			h := newHarness(t, "")
			h.must("delete", "")
			h.must("delete", "")
			if phase != "current" {
				id := "amp-thread/with spaces and 'quotes'"
				name := fmt.Sprintf("orb-%x", sha256.Sum256([]byte(id)))[:60]
				r := record{OrbID: id, Endpoint: "srv", Name: name, Phase: phase}
				path := filepath.Join(h.dir, "state", orbName(id, "")+".json")
				legacyPath := filepath.Join(h.dir, "state", name+".json")
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(path+".lock", legacyPath+".lock"); err != nil {
					t.Fatal(err)
				}
				if err := save(legacyPath, r); err != nil {
					t.Fatal(err)
				}
			}
			h.must("spawn", "first-token")
			h.must("spawn", "repeat-token")
			if s := h.read(); s.Creates != 1 || s.Disk != "fresh disk" || len(s.VM.Name) > 53 {
				t.Fatal("delete of unallocated orb prevented or duplicated creation")
			}
		})
	}
}

func TestFreshComputeDoesNotClaimOldSnapshots(t *testing.T) {
	for _, phase := range []string{"ready", "creating", "legacy-creating"} {
		t.Run(phase, func(t *testing.T) {
			h := newHarness(t, "")
			h.must("spawn", "token")
			h.must("pause", "", "ORB_SNAPSHOT_ID=old-template")
			paths, err := filepath.Glob(filepath.Join(h.dir, "state", "project-*.json"))
			if err != nil || len(paths) != 1 {
				t.Fatal("expected one snapshot mapping", err)
			}
			data, err := os.ReadFile(paths[0])
			if err != nil {
				t.Fatal(err)
			}
			var mapping map[string]any
			if err := json.Unmarshal(data, &mapping); err != nil {
				t.Fatal(err)
			}
			if phase != "ready" {
				mapping["phase"] = "creating"
				if phase == "legacy-creating" {
					delete(mapping, "source_instance_id")
				}
				if err := save(paths[0], mapping); err != nil {
					t.Fatal(err)
				}
			}
			if out, err := h.ssh("delete", h.read().VM.Name); err != nil {
				t.Fatal(err, out)
			}
			h.must("spawn", "new-token")
			s := h.read()
			s.Templates = nil // Never fill a missing old template from new work.
			s.Disk = "new workspace contents"
			h.write(s)
			if out, err := h.run("pause", "", "ORB_SNAPSHOT_ID=old-template"); err == nil || !strings.Contains(out, "source incarnation") {
				t.Fatal("replacement claimed old snapshot", err, out)
			}
			if len(h.read().Templates) != 0 {
				t.Fatal("old template recreated")
			}
			h.must("pause", "", "ORB_SNAPSHOT_ID=new-template")
			if len(h.read().Templates) != 1 {
				t.Fatal("replacement cannot publish its own snapshot")
			}
		})
	}
}

func TestSnapshotGCDryRun(t *testing.T) {
	h := newHarness(t, "")
	c := config{directory: filepath.Join(h.dir, "state"), endpoint: "srv"}
	now := time.Now().UTC().Truncate(time.Second)
	old := now.Add(-48 * time.Hour)
	for _, fixture := range []struct {
		id, phase string
		updated   time.Time
	}{
		{"old-ready", "ready", old},
		{"recent-ready", "ready", now.Add(-time.Hour)},
		{"old-creating", "creating", old},
	} {
		path := snapshotPath(c, fixture.id)
		if err := save(path, snapshotRecord{ID: fixture.id, Name: snapshotName(fixture.id), Endpoint: c.endpoint, Host: "a", Image: "amp-orb", Source: "source", Phase: fixture.phase}); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, fixture.updated, fixture.updated); err != nil {
			t.Fatal(err)
		}
	}
	args := []string{"snapshot-gc", "--dry-run", "--older-than", "24h"}
	// No backend may be needed for an offline preview.
	out, err := h.runArgs(args, "", "", "PATH="+filepath.Join(h.dir, "no-tools"))
	if err != nil {
		t.Fatal(err, out)
	}
	var report struct {
		DryRun     bool                         `json:"dry_run"`
		Candidates []map[string]json.RawMessage `json:"candidates"`
	}
	if err := json.Unmarshal([]byte(out), &report); err != nil || !report.DryRun || len(report.Candidates) != 1 {
		t.Fatalf("expected one old ready candidate: %v\n%s", err, out)
	}
	for key, want := range map[string]string{
		"snapshot_id": `"old-ready"`, "template": strconv.Quote(snapshotName("old-ready")),
		"host": `"a"`, "mapping_updated_at": strconv.Quote(old.Format(time.RFC3339)), "last_used_at": "null",
	} {
		if got := string(report.Candidates[0][key]); got != want {
			t.Errorf("%s = %s, want %s", key, got, want)
		}
	}
	entries, err := os.ReadDir(c.directory)
	if err != nil || len(entries) != 4 {
		t.Fatalf("dry run changed state directory: %v %v", entries, err)
	}
	for _, id := range []string{"old-ready", "recent-ready", "old-creating"} {
		if record, err := loadSnapshot(c, id); err != nil || record == nil {
			t.Fatalf("mapping %s missing or invalid after dry run: %v", id, err)
		}
	}
	if out, err := h.runArgs(args, "", "", "SRV_ORB_ENDPOINT=other"); err == nil || !strings.Contains(out, "endpoint changed") {
		t.Fatalf("expected wrong provider to fail: %v\n%s", err, out)
	}
}

func TestSnapshotGCAuto(t *testing.T) {
	h := newHarness(t, "b")
	c := config{directory: filepath.Join(h.dir, "state"), endpoint: "srv"}
	const id = "automatic"
	h.must("spawn", "initial")
	h.must("pause", "", "ORB_SNAPSHOT_ID="+id)
	s, err := loadSnapshot(c, id)
	if err != nil || s == nil || s.PublishedAt == nil {
		t.Fatalf("missing publication: %v", err)
	}
	now := time.Now().UTC()
	old := now.Add(-72 * time.Hour)
	put := func(record snapshotRecord) {
		t.Helper()
		path := snapshotPath(c, record.ID)
		if err := save(path, record); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	s.PublishedAt = &old
	put(*s)
	for _, other := range []string{"legacy", "recent-use", "recent-publication", "manual"} {
		record := *s
		record.ID, record.Name = other, snapshotName(other)
		switch other {
		case "legacy":
			record.PublishedAt = nil
		case "recent-use":
			record.LastUsedAt = &now
		case "recent-publication":
			record.PublishedAt = &now
		case "manual":
			record.Phase, record.QuarantinedAt = "quarantined", &old
		}
		put(record)
	}
	run := func(age, output string, success bool) {
		t.Helper()
		out, err := h.runArgs([]string{"snapshot-gc", "--auto"}, "", "", "SRV_ORB_SNAPSHOT_GC_OLDER_THAN="+age)
		if (err == nil) != success || (output == "" && out != "") || !strings.Contains(out, output) {
			t.Fatalf("retention %q: %v\n%s", age, err, out)
		}
	}
	run("", "", true)
	run("0s", "positive Go duration", false)
	run("48h", `snapshot "automatic": quarantined`, true)
	run("48h", "", true)
	if len(h.read().Templates) != 1 {
		t.Fatal("quarantine reclaimed the template too soon")
	}
	q, err := loadSnapshot(c, id)
	if err != nil || q == nil || q.Phase != "quarantined" {
		t.Fatalf("snapshot not quarantined: %+v %v", q, err)
	}
	q.QuarantinedAt = &old
	put(*q)
	state := h.read()
	state.LoseTemplateDelete = true
	h.write(state)
	run("48h", "deletion not confirmed", false)
	state = h.read()
	state.LoseTemplateDelete = false
	h.write(state)
	run("", "", true)
	run("48h", `snapshot "automatic": deleted`, true)
	run("48h", "", true)
	for name, want := range map[string]string{id: "deleted", "legacy": "ready", "recent-use": "ready", "recent-publication": "ready", "manual": "quarantined"} {
		s, err := loadSnapshot(c, name)
		if err != nil || s == nil || s.Phase != want {
			t.Fatalf("%s: want %s, got %+v (%v)", name, want, s, err)
		}
	}
	if len(h.read().Templates) != 0 {
		t.Fatal("template still exists after automatic deletion")
	}
}

func TestSnapshotGC(t *testing.T) {
	h := newHarness(t, "b")
	c := config{directory: filepath.Join(h.dir, "state"), endpoint: "srv"}
	id := "test-snapshot"
	opt := "ORB_SNAPSHOT_ID=" + id
	gc := func(action, want string, success bool) {
		t.Helper()
		out, err := h.runArgs([]string{"snapshot-gc", action, id}, "", "")
		if (err == nil) != success || !strings.Contains(out, want) {
			t.Fatalf("%s: %v\n%s", action, err, out)
		}
	}
	read := func() *snapshotRecord {
		t.Helper()
		s, err := loadSnapshot(c, id)
		if err != nil || s == nil {
			t.Fatalf("read snapshot: %v", err)
		}
		return s
	}
	h.must("spawn", "initial")
	s := h.read()
	s.Disk = "prepared disk"
	h.write(s)
	h.must("pause", "", opt)
	first := read()
	if first.PublishedAt == nil || first.LastUsedAt != nil {
		t.Fatal("publication must record its time, but is not a clone")
	}
	h.must("spawn", "resume", opt)
	if read().LastUsedAt != nil {
		t.Fatal("resuming an existing orb counted as template use")
	}
	h.must("delete", "")
	h.must("spawn", "clone", opt)
	cloned := read()
	if h.read().Disk != "prepared disk" || cloned.LastUsedAt == nil || !cloned.PublishedAt.Equal(*first.PublishedAt) {
		t.Fatal("clone did not retain publication time and record use")
	}
	gc("--delete", "quarantine it first", false)
	gc("--quarantine", "quarantined", true)
	gc("--delete", "quarantined until", false)
	gc("--restore", "ready", true)
	gc("--quarantine", "quarantined", true)
	if out, err := h.run("pause", "", opt); err == nil || !strings.Contains(out, "snapshot is retired") {
		t.Fatalf("retired snapshot capture was not rejected: %v %s", err, out)
	}
	h.must("spawn", "resume-quarantined", opt)
	if h.read().Disk != "prepared disk" {
		t.Fatal("quarantine changed an existing orb's disk")
	}
	h.must("delete", "")
	h.must("spawn", "fallback", opt)
	if h.read().Disk != "fresh disk" || !read().LastUsedAt.Equal(*cloned.LastUsedAt) {
		t.Fatal("quarantine did not fall back without recording a clone")
	}
	record := read()
	old := time.Now().UTC().Add(-25 * time.Hour)
	record.QuarantinedAt = &old
	if err := save(snapshotPath(c, id), record); err != nil {
		t.Fatal(err)
	}
	s = h.read()
	s.Templates["unrelated-template"] = "unrelated disk"
	s.WrongTemplateOwner = true
	h.write(s)
	gc("--delete", "cannot identify template", false)
	if read().Phase != "quarantined" || h.read().Templates[first.Name] != "prepared disk" {
		t.Fatal("identification failure did not preserve quarantine and template")
	}
	s.WrongTemplateOwner = false
	s.LoseTemplateDelete = true
	h.write(s)
	gc("--delete", "not confirmed", false)
	gc("--restore", "deleting", false)
	s = h.read()
	s.LoseTemplateDelete = false
	s.WrongTemplateOwner = true
	h.write(s)
	gc("--delete", "owner does not match", false)
	if read().Phase != "deleting" {
		t.Fatal("wrong owner confirmed a deletion")
	}
	s.WrongTemplateOwner = false
	s.WrongTemplateBackend = true
	h.write(s)
	gc("--delete", "backend ID does not match", false)
	if read().Phase != "deleting" {
		t.Fatal("wrong backend confirmed a deletion")
	}
	s.WrongTemplateBackend = false
	h.write(s)
	gc("--delete", "deleted", true)
	gc("--delete", "deleted", true)
	if s = h.read(); len(s.Templates) != 1 || s.Templates["unrelated-template"] != "unrelated disk" || s.Disk != "fresh disk" {
		t.Fatal("delete removed the wrong template or changed the orb disk")
	}
}

func TestProjectSnapshotLifecycle(t *testing.T) {
	for _, host := range []string{"", "b"} {
		t.Run("host="+host, func(t *testing.T) {
			h := newHarness(t, host)
			snapshot := "ORB_SNAPSHOT_ID=project/with spaces:revision"
			h.must("spawn", "initial", snapshot) // Unknown snapshot falls back to base.
			s := h.read()
			s.Disk = "repository and installed dependency"
			s.LoseTemplate = true
			h.write(s)
			if _, err := h.run("pause", "", snapshot); err == nil {
				t.Fatal("lost template response was not reported")
			}
			s = h.read()
			s.LoseTemplate = false
			h.write(s)
			h.must("pause", "", snapshot)
			h.must("spawn", "resumed", snapshot)
			s = h.read()
			s.Disk = "later thread work, not part of the template"
			h.write(s)
			h.must("pause", "", snapshot) // Retrying does not overwrite prepared template.
			s = h.read()
			saved := s.Templates
			s.Templates = nil
			h.write(s)
			if _, err := h.run("pause", "", snapshot); err == nil {
				t.Fatal("lost published template recreated from later source contents")
			}
			s = h.read()
			if len(s.Templates) != 0 {
				t.Fatal("missing template was replaced")
			}
			s.Templates = saved
			h.write(s)
			h.must("delete", "")
			s = h.read()
			s.OtherDown = host != ""
			h.write(s)
			h.must("spawn", "new-thread", snapshot, "ORB_ID=second-thread", "SRV_ORB_HOST=other", "SRV_ORB_IMAGE=deb13", "ORB_IMAGE=deb13")
			if s = h.read(); s.Disk != "repository and installed dependency" || s.VM.Image != "amp-orb" || s.VM.State != "ready" || !strings.Contains(s.Environment, `ORB_TOKEN="new-thread"`) {
				t.Fatalf("new thread did not reuse the prepared disk with fresh bootstrap: %+v", s)
			}
			if _, err := h.run("pause", "", snapshot, "ORB_ID=second-thread"); err == nil {
				t.Fatal("different orb overwrote immutable snapshot ID")
			}
		})
	}
}

func TestRefusedSnapshotRetryUsesCurrentDefaults(t *testing.T) {
	h := newHarness(t, "b")
	const snapshot = "ORB_SNAPSHOT_ID=project"
	h.must("spawn", "initial")
	h.must("pause", "", snapshot)
	h.must("delete", "")
	s := h.read()
	s.RefuseCreate = true
	h.write(s)
	if out, err := h.run("spawn", "clone", snapshot, "SRV_ORB_HOST=b"); err == nil || !strings.Contains(out, "create rejected") {
		t.Fatalf("expected admission refusal: %v: %s", err, out)
	}
	s = h.read()
	s.Host, s.RefuseCreate = "a", false
	h.write(s)
	h.must("spawn", "retry", "SRV_ORB_HOST=a", "SRV_ORB_IMAGE=deb13", "ORB_IMAGE=deb13")
	if s = h.read(); s.VM.Image != "deb13" || s.Disk != "fresh disk" {
		t.Fatal("retry retained the refused clone's image or disk")
	}
}

func TestLegacyBindRequiresOriginalDefault(t *testing.T) {
	h := newHarness(t, "")
	name := orbName("legacy", "")
	r := record{OrbID: "legacy", Endpoint: "srv", Name: name, Phase: "creating"}
	if err := save(filepath.Join(h.dir, "state", name+".json"), r); err != nil {
		t.Fatal(err)
	}
	vm := &testVM{ID: "12345678-1234-4234-8234-000000000001", Name: name, Kind: "orb", Image: "deb12", CreatedAt: "2026-01-02T03:04:05Z", BackendID: "backend-one"}
	h.write(testServer{VM: vm})
	bind := []string{"bind", "legacy", vm.ID}
	if _, err := h.runArgs(bind, "", ""); err == nil {
		t.Fatal("bound a legacy create with a different default")
	}
	if out, err := h.runArgs(bind, "", "", "SRV_ORB_IMAGE=deb12"); err != nil {
		t.Fatalf("bind with original default: %v: %s", err, out)
	}
}

func TestSnapshotImageAfterLostCreate(t *testing.T) {
	h := newHarness(t, "")
	const snapshot = "ORB_SNAPSHOT_ID=project"
	h.must("spawn", "initial", "SRV_ORB_IMAGE=deb12", "ORB_IMAGE=deb12")
	h.must("pause", "", snapshot)
	h.must("delete", "")
	s := h.read()
	s.LoseCreate = true
	h.write(s)
	if _, err := h.run("spawn", "clone", snapshot, "ORB_ID=clone"); err == nil {
		t.Fatal("lost create reply was not reported")
	}
	s = h.read()
	if s.VM == nil || s.VM.Image != "deb12" {
		t.Fatal("clone did not request the snapshot image")
	}
	bind := []string{"bind", "clone", s.VM.ID}
	s.VM.Image = "amp-orb"
	h.write(s)
	if _, err := h.runArgs(bind, "", ""); err == nil {
		t.Fatal("bound the default image instead of the requested snapshot image")
	}
	s.VM.Image = "deb12"
	s.LoseCreate = false
	h.write(s)
	if out, err := h.runArgs(bind, "", ""); err != nil {
		t.Fatalf("bind without snapshot environment: %v: %s", err, out)
	}
	h.must("spawn", "resume", "ORB_ID=clone")
	h.must("delete", "", "ORB_ID=clone")
	h.must("spawn", "fresh", "ORB_ID=clone")
	if s = h.read(); s.Creates != 3 || s.VM.Image != "amp-orb" || s.Disk != "fresh disk" {
		t.Fatal("fresh allocation did not use the current default")
	}
}

func TestDeleteReceiptGatewayCompatibility(t *testing.T) {
	for _, scenario := range []string{"v2-pending", "v3-missing-proof", "v2-finalized"} {
		t.Run(scenario, func(t *testing.T) {
			h := newHarness(t, "")
			h.must("spawn", "synthetic")
			s := h.read()
			name := s.VM.Name
			s.LoseDelete = true
			h.write(s)
			if _, err := h.run("delete", ""); err == nil {
				t.Fatal("expected lost reply")
			}
			s = h.read()
			delete(s.Proof, "gateways_absent")
			if scenario != "v3-missing-proof" {
				s.Proof["version"] = 2
			}
			h.write(s)
			path := filepath.Join(h.dir, "state", name+".json")
			if scenario == "v2-finalized" {
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				var r record
				if err := json.Unmarshal(data, &r); err != nil {
					t.Fatal(err)
				}
				r.Phase = "deleted"
				if err := save(path, r); err != nil {
					t.Fatal(err)
				}
				if err := save(path+".cleanup", s.Proof); err != nil {
					t.Fatal(err)
				}
			}
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			_, err = h.run("delete", "")
			if (err == nil) != (scenario == "v2-finalized") {
				t.Fatal("unexpected receipt acceptance", err)
			}
			after, err := os.ReadFile(path)
			if err != nil || string(before) != string(after) {
				t.Fatal("historical/fenced state changed", err)
			}
			if scenario == "v2-finalized" {
				data, err := os.ReadFile(path + ".cleanup")
				if err != nil {
					t.Fatal(err)
				}
				var proof map[string]any
				if err := json.Unmarshal(data, &proof); err != nil {
					t.Fatal(err)
				}
				if proof["version"] != float64(2) || proof["gateways_absent"] != nil {
					t.Fatal("v2 proof upgraded", proof)
				}
				if _, err := h.run("spawn", "late"); err == nil {
					t.Fatal("historical deletion resurrected")
				}
			}
		})
	}
}
