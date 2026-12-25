package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

const (
	job       = "8e5a100f-4956-4cff-a28e-e4618aab3922"
	nonce     = "0d32214e-4c79-4160-b999-2a766c6109f2"
	tag       = " " + job + " " + nonce + "\n"
	freezeTag = " " + job + " " + nonce + " 6871e6b4-c52b-464d-8721-02fd02820616\n"
	thawTag   = " " + job + " " + nonce + " 2aa2a73d-0eb1-4d38-9ef0-eb73ce09b751\n"
)

func TestHAInventory(t *testing.T) {
	for _, bad := range []string{
		"", "alpha", "alpha db=/db", "alpha @root=raw:/hook",
		"alpha @root=/ @root=/db", "alpha @root=/ db=/", "alpha @root=/ db=/db db=/db2",
		"alpha @root=/ db=raw:hook", "alpha @root=/ db=../db", "alpha @root=/ db:/=/db",
	} {
		if _, err := mappings(strings.Fields(bad)); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	disks, err := mappings([]string{"alpha", "@root=/", "db=/db", "log=raw:/hook"})
	if err != nil || disks[0].device != "/dev/vda" || disks[1].device != "/dev/vdb" || disks[2].device != "/dev/vdc" || !disks[2].raw {
		t.Fatal(disks, err)
	}
	disks[0].size, disks[1].size, disks[2].size = 8589934592, 4096, 512
	const mac = "02:00:00:01:02:03"
	const hello = "HA1 " + job + " " + nonce + " alpha " + mac + " @root:8589934592 db:4096 log:512\n"
	if got, err := checkHello(hello, "alpha", mac, disks); err != nil || got != tag {
		t.Fatal(got, err)
	}
	for from, to := range map[string]string{
		"HA1": "HA2", job: "garbage", nonce: job, mac: "02:00:00:01:02:04", "alpha": "beta",
		"8589934592": "16777216", "4096": "04096", " log:512": "",
		"db:4096 log:512": "log:512 db:4096", "log:512": "db:512", "\n": "\r\n", " db": "  db",
	} {
		if _, err := checkHello(strings.Replace(hello, from, to, 1), "alpha", mac, disks); err == nil {
			t.Errorf("accepted %q instead of %q", to, from)
		}
	}
}

func TestHASession(t *testing.T) {
	const frozen = "freeze2 freeze1 FROZEN "
	const released = "thaw1 thaw2 "
	for _, tc := range []struct{ fail, want string }{
		{"success", frozen + released + "THAWED "},
		{"wrong freeze", ""},
		{"wrong thaw", frozen + released},
		{"reused challenge", frozen + released},
		{"disconnect", frozen + released},
		{"freeze1", "freeze2 freeze1 thaw2 "},
		{"flush", "freeze2 freeze1 " + released},
		{"thaw1", frozen + released},
		{"raw freeze", ""},
		{"raw thaw", frozen + released},
	} {
		t.Run(tc.fail, func(t *testing.T) {
			dir := t.TempDir()
			hook := dir + "/writer"
			script := `#!/bin/sh
echo "$@" >> "$0.log"
if [ "raw $1" = "$FAIL" ]; then echo OK; exit 0; fi
case $1 in freeze) echo FSYNCED;; thaw) echo THAWED;; esac
`
			t.Setenv("FAIL", tc.fail)
			if err := os.WriteFile(hook, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			file, err := os.Create(dir + "/block")
			if err != nil {
				t.Fatal(err)
			}
			defer file.Close()
			if tc.fail == "flush" {
				file.Close()
			}
			disks := []haDisk{{raw: true, path: hook, device: "/dev/vdc", id: "log", block: file}}
			var events strings.Builder
			ioctl := func(fd int, req uint, _ int) error {
				op := fmt.Sprint(map[uint]string{fiFreeze: "freeze", fiThaw: "thaw"}[req], fd)
				events.WriteString(op + " ")
				if op == tc.fail {
					return errors.New(op)
				}
				return nil
			}
			r, w := io.Pipe()
			defer r.Close()
			defer w.Close()
			out := writerFunc(func(p []byte) (int, error) {
				var reply string
				switch string(p) {
				case "READY" + tag:
					reply = "FREEZE" + freezeTag
					if tc.fail == "wrong freeze" {
						reply = strings.Replace(reply, nonce, job, 1)
					}
				case "FROZEN" + freezeTag:
					events.WriteString("FROZEN ")
					if tc.fail == "disconnect" {
						w.Close()
						break
					}
					reply = "THAW" + thawTag
					if tc.fail == "reused challenge" {
						reply = "THAW" + freezeTag
					}
					if tc.fail == "wrong thaw" {
						reply = strings.Replace(reply, job, nonce, 1)
					}
				case "THAWED" + thawTag:
					events.WriteString("THAWED ")
				default:
					t.Errorf("unexpected line %q", p)
				}
				if reply != "" {
					go io.WriteString(w, reply)
				}
				return len(p), nil
			})
			err = session(t.Context(), tag, disks, []mount{{"/", 1}, {"/db", 2}}, ioctl, bufio.NewReader(r), out)
			if (err == nil) != (tc.fail == "success") || events.String() != tc.want {
				t.Fatalf("events %q, error %v", events.String(), err)
			}
			log, _ := os.ReadFile(hook + ".log")
			want := "freeze /dev/vdc\nthaw /dev/vdc\n"
			if tc.fail == "wrong freeze" {
				want = ""
			}
			if string(log) != want {
				t.Fatalf("RAW calls %q", log)
			}
		})
	}
}

func TestHADeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, w := io.Pipe()
		defer r.Close()
		go io.WriteString(w, "FREEZE"+freezeTag)
		var out strings.Builder
		var thawed bool
		ioctl := func(_ int, req uint, _ int) error { thawed = req == fiThaw; return nil }
		start := time.Now()
		err := session(t.Context(), tag, nil, []mount{{"/", 1}}, ioctl, bufio.NewReader(r), &out)
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != 15*time.Second || !thawed || out.String() != "READY"+tag+"FROZEN"+freezeTag {
			t.Fatal(err, time.Since(start), thawed, out.String())
		}
	})
}

// Exercise the actual process boundary without privileged block devices.
func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == "--ha-v1-watchdog" {
		ioctl := func(_ int, req uint, _ int) error {
			if req == fiThaw {
				fmt.Fprintln(os.Stdout, "released")
			}
			return nil
		}
		if session(context.Background(), tag, nil, []mount{{"/", 1}}, ioctl, bufio.NewReader(os.Stdin), os.Stdout) != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestHAHelperDeath(t *testing.T) {
	if os.Getenv("TEST_HA_HELPER") == "1" {
		if superviseHA(t.Context(), nil) != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestHAHelperDeath$")
	cmd.Env = append(os.Environ(), "TEST_HA_HELPER=1")
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	cmd.Stdout = w
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	w.Close()
	defer cmd.Wait()
	defer cmd.Process.Kill()
	if err := r.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(r)
	for _, want := range []string{"READY" + tag, "FROZEN" + freezeTag, "released\n"} {
		if got, err := reader.ReadString('\n'); err != nil || got != want {
			t.Fatal(got, err)
		}
		switch want {
		case "READY" + tag:
			_, err = io.WriteString(in, "FREEZE"+freezeTag)
		case "FROZEN" + freezeTag:
			err = cmd.Process.Kill()
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if extra, err := reader.ReadString('\n'); err != io.EOF || extra != "" {
		t.Fatal(extra, err)
	}
}
