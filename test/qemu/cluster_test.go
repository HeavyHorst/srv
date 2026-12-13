//go:build srv_qemu_front && linux

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// Only the serial console controls the client. Every request, including direct
// backend recovery, goes through tsnet and a pinned SSH server.
func TestClusterClient(t *testing.T) {
	control, client, login := testTailnet(t, "cluster-store")
	fmt.Println("CONTROL", control.HTTPTestServer.URL, login)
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
