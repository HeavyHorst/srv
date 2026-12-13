//go:build srv_qemu_front && linux

package main

import (
	"net"
	"net/http"
	"os"
	"os/exec"
	"testing"
	"time"

	"srv/internal/model"
	"srv/internal/store"
)

func TestDaemonBackoff(t *testing.T) {
	_, _, login := testTailnet(t, "life-first")
	ctx := t.Context()
	db, err := store.Open("/disk/data/state/app.db")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	vm, err := db.GetInstance(ctx, "demo")
	if err != nil {
		t.Fatal(err)
	}
	policy, err := db.VMPolicy(ctx, vm.ID)
	if err != nil {
		t.Fatal(err)
	}
	// The isolated TAP already exists. No forwarding or NAT in the test hosts.
	listener, err := net.Listen("unix", "/run/net.sock")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	mux := http.NewServeMux()
	for _, path := range []string{"/network/setup-v2", "/network/cleanup-v2"} {
		mux.HandleFunc("POST "+path, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
	}
	go http.Serve(listener, mux)
	for attempt := 0; attempt < 2; attempt++ {
		daemon := exec.CommandContext(ctx, "/srv", "-hostname", "source", "-admin-users", login, "-allowed-users", login, "-metrics-addr", "127.0.0.1:9090", "-net-helper-socket", "/run/net.sock", "-outbound-interface", "eth0")
		daemon.Stdout, daemon.Stderr = os.Stdout, os.Stderr
		if err := daemon.Start(); err != nil {
			t.Fatal(err)
		}
		for {
			conn, err := net.DialTimeout("tcp", "127.0.0.1:9090", time.Second)
			if err == nil {
				conn.Close()
				break
			}
			if time.Now().Unix() >= policy.RestartDue {
				t.Fatal("daemon failed to start during backoff")
			}
			time.Sleep(100 * time.Millisecond)
		}
		for {
			vm, err = db.GetInstance(ctx, "demo")
			if err != nil {
				t.Fatal(err)
			}
			if time.Now().Unix() < policy.RestartDue {
				if vm.State != model.StateStopped || vm.FirecrackerPID != 0 {
					t.Fatal("premature retry", vm.State)
				}
				if attempt == 0 {
					break
				}
			} else if vm.State == model.StateReady && vm.FirecrackerPID > 1 {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		if err := daemon.Process.Kill(); err != nil {
			t.Fatal(err)
		}
		daemon.Wait()
	}
}
