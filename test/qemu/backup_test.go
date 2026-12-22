//go:build srv_qemu_front && linux

package main

import (
	"io"
	"net"
	"os"
	"os/exec"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"srv/internal/model"
	"srv/internal/store"
)

// OpenSSH can't dial the in-process tailnet. Forward the raw TCP connection
// so the real srv daemon still authenticates and handles VM backup commands.
func TestBackupSource(t *testing.T) {
	control, client, login := testTailnet(t, "backup-a")
	ctx := t.Context()
	key := hostKey(t, "/disk/data/state/host_key")
	if err := os.WriteFile("/etc/admin_hosts", append([]byte("[127.0.0.1]:2222 "), ssh.MarshalAuthorizedKey(key)...), 0600); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open("/disk/data/state/app.db")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	err = db.CreateInstance(ctx, model.Instance{ID: "01d5dbaf-90a3-43c5-a3c3-431590e772fd", Name: "demo", Kind: model.KindVM, State: model.StateStopped, CreatedByUser: login, CreatedAt: now, UpdatedAt: now, VCPUCount: 1, MemoryMiB: 128, RootFSSizeBytes: 32 << 20, RootFSPath: "/disk/data/instances/demo/disk/rootfs.img", KernelPath: "/vmlinux"})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	daemon := exec.CommandContext(ctx, "/srv", "-data-dir", "/disk/data", "-hostname", "source", "-admin-users", login, "-allowed-users", login)
	daemon.Stdout, daemon.Stderr = os.Stdout, os.Stderr
	if err := daemon.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { daemon.Process.Kill(); daemon.Wait() }()
	var addr string
	for deadline := time.Now().Add(25 * time.Second); time.Now().Before(deadline) && addr == ""; {
		for _, node := range control.AllNodes() {
			if node.Hostinfo.Hostname() == "source" {
				addr = node.Addresses[0].Addr().String() + ":22"
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	if addr == "" {
		t.Fatal("source daemon did not register")
	}
	listener, err := net.Listen("tcp", "127.0.0.1:2222")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				remote, err := client.Dial(ctx, "tcp", addr)
				if err != nil {
					return
				}
				defer remote.Close()
				go io.Copy(remote, conn)
				io.Copy(conn, remote)
			}()
		}
	}()
	cmd := exec.CommandContext(ctx, "/bin/sh", "/backup.sh", "send")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
}
