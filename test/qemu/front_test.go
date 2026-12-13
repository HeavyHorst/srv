//go:build srv_qemu_front && linux

package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"tailscale.com/derp/derpserver"
	"tailscale.com/tailcfg"
	"tailscale.com/tsnet"
	"tailscale.com/tstest/integration/testcontrol"
	"tailscale.com/types/key"
	"tailscale.com/types/logger"

	"srv/internal/front"
)

func hostKey(t *testing.T, path string) ssh.PublicKey {
	t.Helper()
	pub, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(private, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if err := pem.Encode(f, block); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	k, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func testTailnet(t *testing.T, mode string) (*testcontrol.Server, *tsnet.Server, string) {
	t.Helper()
	cmdline, err := os.ReadFile("/proc/cmdline")
	if err != nil || !slices.Contains(strings.Fields(string(cmdline)), "srv.mode="+mode) {
		t.Skip("requires the disposable QEMU " + mode + " guest")
	}
	relay := derpserver.New(key.NewNode(), logger.Discard)
	t.Cleanup(func() { relay.Close() })
	ip := "127.0.0.1"
	if mode == "cluster-store" {
		ip = "192.0.2.2"
	}
	listen := func(handler http.Handler) *httptest.Server {
		s := httptest.NewUnstartedServer(handler)
		s.Listener.Close()
		ln, err := net.Listen("tcp4", ip+":0")
		if err != nil {
			t.Fatal(err)
		}
		s.Listener = ln
		return s
	}
	server := listen(derpserver.Handler(relay))
	server.StartTLS()
	t.Cleanup(server.Close)
	node := &tailcfg.DERPNode{Name: "local", RegionID: 1, HostName: ip, IPv4: ip, IPv6: "none", DERPPort: server.Listener.Addr().(*net.TCPAddr).Port, STUNPort: -1, InsecureForTests: true}
	control := &testcontrol.Server{DERPMap: &tailcfg.DERPMap{Regions: map[tailcfg.DERPRegionID]*tailcfg.DERPRegion{1: {RegionID: 1, RegionCode: "local", Nodes: []*tailcfg.DERPNode{node}}}}, MagicDNSDomain: "srv.test", DNSConfig: &tailcfg.DNSConfig{Proxied: true}}
	control.HTTPTestServer = listen(control)
	control.HTTPTestServer.Start()
	t.Cleanup(control.HTTPTestServer.Close)
	t.Setenv("TS_CONTROL_URL", control.HTTPTestServer.URL)
	t.Setenv("TS_AUTHKEY", "test-key")
	ctx := t.Context()
	client := &tsnet.Server{Hostname: "client", Dir: t.TempDir(), ControlURL: control.HTTPTestServer.URL, AuthKey: "test-key"}
	status, err := client.Up(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Close() })
	return control, client, status.User[status.Self.UserID].LoginName
}

func TestFrontBackends(t *testing.T) {
	control, client, login := testTailnet(t, "front")
	ctx := t.Context()
	cfg := front.Config{Hostname: "front", DataDir: t.TempDir(), ListenAddr: ":22", AllowedUsers: []string{login}}
	frontKey := hostKey(t, filepath.Join(cfg.DataDir, "ssh_host_ed25519_key"))
	for _, name := range []string{"a", "b"} {
		key := hostKey(t, "/disk/"+name+"/state/host_key")
		cfg.Hosts = append(cfg.Hosts, front.Host{Name: name, Address: "srv-" + name + ".srv.test:22", HostKey: string(ssh.MarshalAuthorizedKey(key))})
	}
	config, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(cfg.DataDir, "front.json")
	if err := os.WriteFile(path, config, 0600); err != nil {
		t.Fatal(err)
	}
	start := func(bin string, args ...string) {
		t.Helper()
		cmd := exec.Command(bin, args...)
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	}
	start("/srv-front", "-config", path)
	var frontNode *tailcfg.Node
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline) && frontNode == nil; {
		for _, n := range control.AllNodes() {
			if n.Hostinfo.Hostname() == cfg.Hostname {
				frontNode = n
				break
			}
		}
		if frontNode == nil {
			time.Sleep(100 * time.Millisecond)
		}
	}
	if frontNode == nil {
		t.Fatal("frontend did not register")
	}
	for _, h := range cfg.Hosts {
		start("/srv", "-data-dir", "/disk/"+h.Name, "-hostname", "srv-"+h.Name, "-allowed-users", login, "-admin-users", login, "-trusted-frontends", string(frontNode.StableID))
	}
	addr := frontNode.Addresses[0].Addr().String() + ":22"
	query := func(command string) ([]byte, error) {
		ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		raw, err := client.Dial(ctx, "tcp", addr)
		if err != nil {
			return nil, err
		}
		defer raw.Close()
		deadline, _ := ctx.Deadline()
		raw.SetDeadline(deadline)
		conn, ch, req, err := ssh.NewClientConn(raw, addr, &ssh.ClientConfig{User: "unrelated-ssh-user", HostKeyCallback: ssh.FixedHostKey(frontKey)})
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
		return s.CombinedOutput(command)
	}
	for _, tc := range []struct {
		command string
		hosts   []string
	}{
		{"--json node list", []string{"a", "b"}}, {"--json node list --host b", []string{"b"}},
	} {
		var output []byte
		for deadline := time.Now().Add(45 * time.Second); ; {
			output, err = query(tc.command)
			if err == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: %v: %s", tc.command, err, output)
			}
			time.Sleep(250 * time.Millisecond)
		}
		var result struct {
			Hosts []struct {
				Host, Error string
				Data        struct{ Hostname string }
			}
		}
		if err := json.Unmarshal(output, &result); err != nil {
			t.Fatalf("%s: %v: %s", tc.command, err, output)
		}
		want := map[string]bool{}
		for _, h := range tc.hosts {
			want[h] = true
		}
		for _, r := range result.Hosts {
			if !want[r.Host] || r.Error != "" || r.Data.Hostname != "srv-"+r.Host {
				t.Fatalf("%s: unexpected host: %+v", tc.command, r)
			}
			delete(want, r.Host)
		}
		if len(want) != 0 {
			t.Fatalf("%s: missing hosts %v", tc.command, want)
		}
	}
}
