//go:build srv_qemu_front && linux

package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"tailscale.com/tsnet"
	"tailscale.com/types/key"

	"srv/internal/front"
	"srv/internal/model"
)

// Read the entire confirmed pack, including holes, independently of the
// runner's change ranges, index and receipts. BusyBox SHA is slow at 100 GiB.
func TestClusterPack(t *testing.T) {
	path := os.Getenv("CLUSTER_PACK")
	if path == "" {
		t.Skip("cluster backend only")
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	h := sha256.New()
	if n, err := io.Copy(h, f); err != nil || n != (102400+80)<<20 {
		t.Fatalf("pack size=%d err=%v", n, err)
	}
	fmt.Printf("PACK-HASH %x\n", h.Sum(nil))
}

func TestClusterClean(t *testing.T) {
	if os.Getenv("SRV_DATA_DIR") != "/disk/data" {
		t.Skip("cluster backend only")
	}
	tables := map[string]string{"app": "pre_copies", "precopy": "schedules"}
	if os.Getenv("SRV_MIGRATION_SOURCES") != "" {
		tables = map[string]string{"app": "migration_starts"}
	}
	for file, table := range tables {
		db, err := sql.Open("sqlite", "file:/disk/data/state/"+file+".db?mode=ro")
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		var count int
		if err := db.QueryRow("SELECT count(*) FROM " + table).Scan(&count); err != nil || count != 0 {
			t.Fatalf("%s: %d rows, err=%v", table, count, err)
		}
	}
}

// After stopping srv on A, reuse its actual tsnet state. A replay from the
// ordinary cluster client would be denied even with an unused grant.
func TestClusterReplay(t *testing.T) {
	if os.Getenv("TOKEN") == "" {
		t.Skip("cluster replay only")
	}
	peer := &tsnet.Server{Dir: "/disk/data/state/tsnet", Hostname: "node-a", ControlURL: os.Getenv("TS_CONTROL_URL")}
	defer peer.Close()
	status, err := peer.Up(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile("/migration.json")
	if err != nil {
		t.Fatal(err)
	}
	var hosts []front.Host
	if err := json.Unmarshal(data, &hosts); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	tr := front.SSHTransport{Dial: peer.Dial}
	err = tr.Run(t.Context(), hosts[0], model.Actor{UserLogin: os.Getenv("LOGIN")}, []string{"start", "direct", "--migration-token", os.Getenv("TOKEN")}, nil, io.Discard, &stderr)
	if err == nil || !strings.Contains(stderr.String(), "unused peer grant") {
		t.Fatalf("replay: %v: %s", err, stderr.String())
	}
	fmt.Println("REPLAY-DENIED", status.Self.ID, stderr.String())
}

// Stop the real router after receipt validation, before the completion RPC
// can leave the guest. Observing SSH progress alone would race that RPC.
type cutBeforeComplete struct {
	front.SSHTransport
	resume *bufio.Scanner
}

func (tr cutBeforeComplete) Run(ctx context.Context, h front.Host, a model.Actor, args []string, in io.Reader, out, stderr io.Writer) error {
	if h.Name == "a" && len(args) == 5 && strings.Join(args[:3], " ") == "--json migration complete" {
		fmt.Println("BEFORE-COMPLETE", args[3], args[4])
		if tr.resume == nil {
			<-ctx.Done()
			return ctx.Err()
		}
		if !tr.resume.Scan() || tr.resume.Text() != "resume "+args[4] {
			return errors.New("missing migration resume")
		}
	}
	return tr.SSHTransport.Run(ctx, h, a, args, in, out, stderr)
}

// Only the serial console controls the client. Every request, including direct
// backend recovery, goes through tsnet and a pinned SSH server.
func TestClusterClient(t *testing.T) {
	control, client, login := testTailnet(t, "cluster-store")
	status, err := client.Up(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	// The client doubles as a second trusted frontend for the completion cut.
	fmt.Println("CONTROL", control.HTTPTestServer.URL, login, status.Self.ID)
	scanner := bufio.NewScanner(os.Stdin)
	sshTimeout := 65 * time.Second
	if _, err := os.Stat("/benchmark"); err == nil {
		sshTimeout = 175 * time.Second
	}
	if _, err := os.Stat("/benchmark-sparse"); err == nil {
		sshTimeout = 30 * time.Minute
	}
	run := func(host, cmd string) ([]byte, error) {
		ctx, cancel := context.WithTimeout(t.Context(), sshTimeout)
		defer cancel()
		pub, err := os.ReadFile("/" + host + ".pub")
		if err != nil {
			t.Fatal(err)
		}
		key, _, _, _, err := ssh.ParseAuthorizedKey(pub)
		if err != nil {
			t.Fatal(err)
		}
		var addr string
		for _, node := range control.AllNodes() {
			if node.Hostinfo.Hostname() == host {
				addr = node.Addresses[0].Addr().String() + ":22"
			}
		}
		if addr == "" {
			return nil, fmt.Errorf("%s not registered", host)
		}
		raw, err := client.Dial(ctx, "tcp", addr)
		if err != nil {
			return nil, err
		}
		defer raw.Close()
		deadline, _ := ctx.Deadline()
		raw.SetDeadline(deadline)
		conn, ch, req, err := ssh.NewClientConn(raw, addr, &ssh.ClientConfig{User: "admin", HostKeyCallback: ssh.FixedHostKey(key)})
		if err != nil {
			return nil, err
		}
		c := ssh.NewClient(conn, ch, req)
		defer c.Close()
		s, err := c.NewSession()
		if err != nil {
			return nil, err
		}
		defer s.Close()
		if cmd == "transfer-load" {
			// Use independent SSH channels on the same backend. Launch the
			// cutover while the backup and live copy are already in flight.
			commands := []string{
				"migrate syncing --to b --prepare --bandwidth 2MiB/s",
				"backup create saving --store load --automatic --wait",
				"migrate moving --to b --cold",
			}
			var results, diagnostics [3]bytes.Buffer
			var sessions []*ssh.Session
			start := time.Now()
			for i, command := range commands {
				if i > 0 && (!scanner.Scan() || scanner.Text() != "continue") {
					t.Fatal("missing load barrier")
				}
				ch, err := c.NewSession()
				if err != nil {
					return nil, err
				}
				defer ch.Close()
				ch.Stdout, ch.Stderr = &results[i], &diagnostics[i]
				if err := ch.Start(command); err != nil {
					return nil, err
				}
				sessions = append(sessions, ch)
			}
			for i, ch := range sessions {
				err := ch.Wait()
				if i == 0 {
					if err == nil {
						return nil, fmt.Errorf("held live receive completed instead of yielding")
					}
					continue
				}
				if err != nil {
					return nil, fmt.Errorf("%s: %w (%s %s)", commands[i], err, results[i].String(), diagnostics[i].String())
				}
			}
			return fmt.Appendf(nil, "load elapsed=%s %s%s%s", time.Since(start), results[0].String(), results[1].String(), results[2].String()), nil
		}
		if command, overlap := strings.CutPrefix(cmd, "overlap "); overlap {
			var first, second bytes.Buffer
			s.Stderr = &first
			if err := s.Start(command); err != nil {
				return nil, err
			}
			// The driver waits for B to hold the first receive before
			// requesting another command on a separate SSH channel.
			if !scanner.Scan() {
				t.Fatal("expected concurrent command")
			}
			other, err := c.NewSession()
			if err != nil {
				return nil, err
			}
			defer other.Close()
			other.Stderr = &second
			if err := other.Start(scanner.Text()); err != nil {
				return nil, err
			}
			fmt.Println("OVERLAP", scanner.Text())
			firstErr, secondErr := s.Wait(), other.Wait()
			return append(first.Bytes(), second.Bytes()...), errors.Join(firstErr, secondErr)
		}
		if command, cut := strings.CutPrefix(cmd, "interrupt "); cut {
			s.Stderr = os.Stderr
			if err := s.Start(command); err != nil {
				return nil, err
			}
			if !scanner.Scan() || scanner.Text() != "disconnect" {
				t.Fatal("expected disconnect")
			}
			raw.Close()
			return nil, s.Wait()
		}
		if command, lose := strings.CutPrefix(cmd, "lose "); lose {
			// Close before reading the success reply, after the frontend has
			// checked the committed import receipt on the target.
			progress, err := s.StderrPipe()
			if err != nil {
				return nil, err
			}
			if err := s.Start(command); err != nil {
				return nil, err
			}
			lines := bufio.NewScanner(progress)
			for lines.Scan() {
				if lines.Text() == "migration: completing source" {
					raw.Close()
					return []byte("import confirmed"), fmt.Errorf("client disconnected")
				}
			}
			return nil, fmt.Errorf("did not reach commit: %v", s.Wait())
		}
		return s.CombinedOutput(cmd)
	}
	for scanner.Scan() {
		if action := scanner.Text(); action == "block-direct" || action == "allow-direct" {
			// Deny new connections from A at B, including over DERP, without
			// interrupting either frontend control connection.
			var a, b key.NodePublic
			for _, node := range control.AllNodes() {
				switch node.Hostinfo.Hostname() {
				case "node-a":
					a = node.Key
				case "node-b":
					b = node.Key
				}
			}
			if a.IsZero() || b.IsZero() {
				t.Fatal("missing cluster backend")
			}
			control.SetJailed(b, a, action == "block-direct")
			fmt.Println("DONE", action)
			continue
		}
		host, cmd, ok := strings.Cut(scanner.Text(), " ")
		if !ok {
			t.Fatal("missing command", host)
		}
		var data []byte
		switch host {
		case "router", "delegated":
			// Use the store's stable forwarding identity for every generation,
			// including the cleanup after the control plane has restarted.
			config, readErr := os.ReadFile("/front.json")
			if readErr != nil {
				t.Fatal(readErr)
			}
			var cfg front.Config
			if err := json.Unmarshal(config, &cfg); err != nil {
				t.Fatal(err)
			}
			tr := front.SSHTransport{Dial: client.Dial}
			cfg.Hosts[0].SourceMigrations = host == "delegated"
			router := front.Router{Hosts: cfg.Hosts, Transport: tr}
			actor := model.Actor{UserLogin: login}
			if command, cut := strings.CutPrefix(cmd, "cut-complete "); cut {
				router.Transport = cutBeforeComplete{SSHTransport: tr}
				err = router.Run(t.Context(), actor, strings.Fields(command), nil, os.Stdout, os.Stderr)
				t.Fatalf("migration returned before crash: %v", err)
			}
			if command, hold := strings.CutPrefix(cmd, "hold-complete "); hold {
				router.Transport = cutBeforeComplete{SSHTransport: tr, resume: scanner}
				cmd = command
			}
			var out, progress bytes.Buffer
			err = router.Run(t.Context(), actor, strings.Fields(cmd), nil, &out, &progress)
			if err != nil {
				fmt.Fprintln(&progress, err)
			}
			data = append(progress.Bytes(), out.Bytes()...)
		case "front", "node-a", "node-b":
			data, err = run(host, cmd)
		case "extract-dump":
			extract := exec.CommandContext(t.Context(), "/srv-store", "--extract-dump", "/disk/shared", cmd)
			extract.Env = append(os.Environ(), "SRV_TRANSFER_STANDALONE=1")
			data, err = extract.CombinedOutput()
		default:
			t.Fatal("unexpected command", host)
		}
		result, _ := json.Marshal([]string{fmt.Sprint(err), string(data)})
		fmt.Printf("RESULT %s\n", result)
	}
	t.Fatal(scanner.Err())
}
