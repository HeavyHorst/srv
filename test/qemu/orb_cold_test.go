//go:build srv_qemu_front && linux

package main

import (
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
)

func TestColdVault(t *testing.T) {
	cmdline, err := os.ReadFile("/proc/cmdline")
	if err != nil || !strings.Contains(string(cmdline), "srv.mode=life-vault") {
		t.Skip("requires a disposable QEMU cold store")
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	advance := func() {
		var next string
		_, err := fmt.Scanln(&next)
		must(err)
		if next != "continue" {
			t.Fatal(next)
		}
	}
	_, err = os.Stat("/disk/uploaded")
	download := err == nil
	if !os.IsNotExist(err) {
		must(err)
	}
	ln, err := net.Listen("tcp", ":22")
	must(err)
	defer ln.Close()
	// Let short metadata exchanges through. Only cut the first bulk SSH stream.
	var cut atomic.Bool
	go func() {
		for {
			client, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer client.Close()
				server, err := net.Dial("tcp", "127.0.0.1:2222")
				if err != nil {
					return
				}
				defer server.Close()
				src, dst, direction := client, server, "upload"
				if download {
					src, dst, direction = server, client, "download"
				}
				go func() {
					io.Copy(src, dst)
					src.(*net.TCPConn).CloseWrite()
				}()
				if !cut.Load() {
					if _, err := io.CopyN(dst, src, 1<<20); err != nil {
						return
					}
					if cut.CompareAndSwap(false, true) {
						fmt.Println("CUT", direction)
						return
					}
				}
				io.Copy(dst, src)
			}()
		}
	}()
	fmt.Println("COLD-READY")
	advance()
	if !cut.Load() {
		t.Fatal("transfer was not interrupted")
	}
	if download {
		return
	}
	out, err := exec.Command("dd", "if=/dev/zero", "of=/disk/filler", "bs=1M").CombinedOutput()
	if err == nil || !strings.Contains(strings.ToLower(string(out)), "no space left on device") {
		t.Fatal(string(out), err)
	}
	f, err := os.Stat("/disk/filler")
	must(err)
	must(os.Truncate("/disk/filler", f.Size()-4<<20))
	syscall.Sync()
	fmt.Println("VAULT-FULL")
	advance()
	must(os.Remove("/disk/filler"))
	syscall.Sync()
	fmt.Println("VAULT-FREE")
	advance()
	must(os.WriteFile("/disk/uploaded", nil, 0600))
	syscall.Sync()
}
