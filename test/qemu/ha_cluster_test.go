//go:build srv_qemu_front && linux

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/sys/unix"
	"srv/internal/fence"
	"tailscale.com/tsnet"
)

// Enroll before generating the topology. srv reopens this exact tsnet state
// and independently verifies its own stable ID and host key at startup.
func TestHAEnroll(t *testing.T) {
	if _, err := os.Stat("/ha.template"); err != nil {
		t.Skip("HA host only")
	}
	node := &tsnet.Server{Hostname: os.Getenv("SRV_HOSTNAME"), Dir: "/disk/data/state/tsnet", ControlURL: os.Getenv("TS_CONTROL_URL"), AuthKey: os.Getenv("TS_AUTHKEY")}
	defer node.Close()
	status, err := node.Up(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	fmt.Println("ENROLLED", status.Self.ID)
}

// Independent admin sessions let a second start race a switch. There is no
// forwarded actor, migration grant or trusted frontend in this cluster.
func TestHAClient(t *testing.T) {
	control, client, login := testTailnet(t, "cluster-store")
	status, err := client.Up(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	manager := &tsnet.Server{Hostname: "manager", Dir: t.TempDir(), ControlURL: control.HTTPTestServer.URL, AuthKey: "test-key"}
	defer manager.Close()
	mgmt, err := manager.Up(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	fmt.Println("CONTROL", control.HTTPTestServer.URL, login, status.Self.ID, mgmt.Self.ID)
	run := func(host, command string) ([]byte, error) {
		pub, err := os.ReadFile("/" + host + ".pub")
		if err != nil {
			return nil, err
		}
		key, _, _, _, err := ssh.ParseAuthorizedKey(pub)
		if err != nil {
			return nil, err
		}
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
		defer cancel()
		addr := host + ".srv.test:22"
		node, user := client, "admin"
		args := strings.Fields(command)
		switch args[0] {
		case "fence":
			if args[1] == "-blocked" {
				// Read-only admin check on the management machine, no SSH relay.
				return invokeFence(ctx, args[1:], map[string]string{"asset": args[3], "fence_probe": "/run/probe"},
					"PROBE_POWER="+strings.TrimPrefix(args[2], "check-"), "PROBE_BLOCKED=true")
			}
			return runFence(ctx, manager, addr, string(pub), args[1:])
		case "ready-off", "replay-off":
			node, user = manager, "srv-fence"
		case "ha":
			// Test the node ID, not a different SSH username. Never print
			// an accidentally accepted admin challenge on the console.
			if len(args) == 5 && args[1] == "takeover" && (args[3] == "--challenge" || args[3] == "--takeover-challenge") {
				user = "srv-fence"
			}
		}
		raw, err := node.Dial(ctx, "tcp", addr)
		if err != nil {
			return nil, err
		}
		defer raw.Close()
		deadline, _ := ctx.Deadline()
		raw.SetDeadline(deadline)
		conn, channels, requests, err := ssh.NewClientConn(raw, addr, &ssh.ClientConfig{User: user, HostKeyCallback: ssh.FixedHostKey(key)})
		if err != nil {
			return nil, err
		}
		c := ssh.NewClient(conn, channels, requests)
		defer c.Close()
		s, err := c.NewSession()
		if err != nil {
			return nil, err
		}
		defer s.Close()
		// The driver sends this only after it has reaped the owner. Keep
		// the management exchange off the serial console, including failures.
		if node == manager {
			asset, name, id, generation := args[1], args[2], args[3], args[4]
			data, err := s.Output("ha takeover " + name + " --challenge " + id)
			if err != nil {
				return nil, fmt.Errorf("challenge: %w", err)
			}
			received := time.Now()
			var ch fence.Challenge
			if json.Unmarshal(data, &ch) != nil || ch.Asset != asset || ch.Name != name || ch.OperationID != id || ch.Target != host ||
				"rack-"+ch.Source != asset || fmt.Sprint(ch.Generation) != generation || ch.NextGeneration != ch.Generation+1 {
				return nil, fmt.Errorf("unexpected challenge binding")
			}
			if args[0] == "ready-off" {
				// No NTP: keep the client 1–2 seconds ahead for the next
				// challenge. The probe waits before returning its timestamp.
				return nil, unix.Settimeofday(&unix.Timeval{Sec: int64(ch.IssuedUnix) + 2})
			}
			// A fresh successful exchange lets us replay identical bytes
			// without intercepting the real client's pinned SSH session.
			obs := fence.Observation{Asset: asset, Power: "off", Inhibited: true, Observed: ch.IssuedUnix + time.Since(received).Seconds()}
			proof, err := json.Marshal(fence.Proof{Challenge: ch, Observation: obs})
			if err != nil {
				return nil, err
			}
			confirm := func() ([]byte, error) {
				session, err := c.NewSession()
				if err != nil {
					return nil, err
				}
				defer session.Close()
				session.Stdin = strings.NewReader(string(proof))
				return session.Output("ha takeover " + name + " --confirm " + id)
			}
			out, err := confirm()
			if err == nil {
				if _, replay := confirm(); replay == nil || replay.Error() != "Process exited with status 1" {
					return nil, fmt.Errorf("unexpected replay result: %v", replay)
				}
			}
			return out, err
		}
		if user == "srv-fence" {
			return nil, s.Run(command)
		}
		if cmd, lose := strings.CutPrefix(command, "lose "); lose {
			// A JSON reply begins only after commit. Cut the connection at
			// the first byte, before the admin gets a usable receipt.
			out, err := s.StdoutPipe()
			if err != nil {
				return nil, err
			}
			if err := s.Start(cmd); err != nil {
				return nil, err
			}
			var first [1]byte
			if _, err := io.ReadFull(out, first[:]); err != nil || first[0] != '{' {
				return nil, fmt.Errorf("no HA reply: %v (%v)", err, s.Wait())
			}
			return []byte("reply lost"), raw.Close()
		}
		return s.CombinedOutput(command)
	}
	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		tag, line, _ := strings.Cut(scanner.Text(), " ")
		host, cmd, _ := strings.Cut(line, " ")
		if host != "a" && host != "b" && host != "witness" {
			t.Fatal("invalid HA host")
		}
		go func() {
			data, err := run(host, cmd)
			result, _ := json.Marshal([]string{fmt.Sprint(err), string(data)})
			if tag == "abandon" {
				// This coordinator is killed with its RPC still outstanding.
				// Keep diagnostics, but don't wait for the dead TCP session.
				fmt.Printf("ABANDONED %s\n", result)
				return
			}
			fmt.Printf("RESULT %s %s\n", tag, result)
		}()
	}
	t.Fatal(scanner.Err())
}

// Forward one opaque TCP stream. Only srv-fence handles SSH and the probe.
func runFence(ctx context.Context, manager *tsnet.Server, addr, pin string, args []string) ([]byte, error) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	defer listener.Close()
	go func() {
		local, err := listener.Accept()
		if err != nil {
			return
		}
		defer local.Close()
		remote, err := manager.Dial(ctx, "tcp", addr)
		if err != nil {
			return
		}
		defer remote.Close()
		go func() {
			io.Copy(remote, local)
			remote.Close()
		}()
		io.Copy(local, remote)
	}()
	return invokeFence(ctx, args, map[string]string{"asset": args[1], "fence_probe": "/run/probe", "host_key": pin, "address": listener.Addr().String()})
}

func invokeFence(ctx context.Context, args []string, settings map[string]string, env ...string) ([]byte, error) {
	asset := settings["asset"]
	config, err := json.Marshal(settings)
	if err != nil {
		return nil, err
	}
	// Each invocation must obtain its own observation, including a retry
	// of the same operation after an interrupted promotion.
	dir, err := os.MkdirTemp("", "fence-probe-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	cmd := exec.CommandContext(ctx, "/srv-fence", args...)
	cmd.Env = append(os.Environ(), "PROBE_ASSET="+asset, "PROBE_LOG="+dir+"/observed")
	cmd.Env = append(cmd.Env, env...)
	cmd.Stdin = strings.NewReader(string(config))
	out, err := cmd.CombinedOutput()
	observed, readErr := os.ReadFile(dir + "/observed")
	if readErr != nil || string(observed) != asset+"\n" {
		return out, fmt.Errorf("expected one fresh probe for %s", asset)
	}
	return out, err
}
