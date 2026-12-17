//go:build srv_qemu_front && linux

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"tailscale.com/types/key"

	"srv/internal/front"
	"srv/internal/model"
)

// Stop the real router after receipt validation, before the completion RPC
// can leave the guest. Observing SSH progress alone would race that RPC.
type cutBeforeComplete struct{ front.SSHTransport }

func (tr cutBeforeComplete) Run(ctx context.Context, h front.Host, a model.Actor, args []string, in io.Reader, out, stderr io.Writer) error {
	if h.Name == "a" && len(args) == 5 && strings.Join(args[:3], " ") == "--json migration complete" {
		fmt.Println("BEFORE-COMPLETE", args[3], args[4])
		<-ctx.Done()
		return ctx.Err()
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
	run := func(host, cmd string) ([]byte, error) {
		ctx, cancel := context.WithTimeout(t.Context(), 65*time.Second)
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
		if command, cut := strings.CutPrefix(cmd, "interrupt "); cut {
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
		if command, cut := strings.CutPrefix(scanner.Text(), "cut-complete "); cut {
			data, err := os.ReadFile("/front.json")
			if err != nil {
				t.Fatal(err)
			}
			var cfg front.Config
			if err := json.Unmarshal(data, &cfg); err != nil {
				t.Fatal(err)
			}
			router := front.Router{Hosts: cfg.Hosts, Transport: cutBeforeComplete{front.SSHTransport{Dial: client.Dial}}}
			err = router.Run(t.Context(), model.Actor{UserLogin: login}, strings.Fields(command), nil, os.Stdout, os.Stderr)
			t.Fatalf("migration returned before crash: %v", err)
		}
		host, cmd, ok := strings.Cut(scanner.Text(), " ")
		if !ok || (host != "front" && host != "node-a" && host != "node-b") {
			t.Fatal("unexpected command", host)
		}
		data, err := run(host, cmd)
		result, _ := json.Marshal([]string{fmt.Sprint(err), string(data)})
		fmt.Printf("RESULT %s\n", result)
	}
	t.Fatal(scanner.Err())
}
