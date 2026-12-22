package main

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json/v2"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	gssh "github.com/gliderlabs/ssh"
	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"
	"srv/internal/fence"
)

func testSigner(t *testing.T) ssh.Signer {
	t.Helper()
	_, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return signer
}

func TestConfirm(t *testing.T) {
	signer := testSigner(t)
	for _, tc := range []struct{ name, trace string }{
		{"success", "challenge probe confirm "},
		{"separate deadlines", "challenge probe confirm "},
		{"expiry during probe", "challenge probe "},
		{"unexpected promotion", "challenge "},
		{"takeover", "challenge probe confirm "},
		{"takeover missing promotion", "challenge "},
		{"takeover wrong receipt", "challenge probe confirm "},
		{"takeover lost reply", "challenge probe confirm "},
		{"wrong pin", ""},
		{"wrong asset", "challenge "},
		{"expired", "challenge "},
		{"cached", "challenge probe "},
		{"no inhibition", "challenge probe "},
		{"server error", "challenge probe confirm "},
		{"bad receipt", "challenge probe confirm "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			trace := filepath.Join(t.TempDir(), "trace")
			t.Setenv("TRACE", trace)
			file, err := os.OpenFile(trace, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
			if err != nil {
				t.Fatal(err)
			}
			defer file.Close()
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			id := uuid.NewString()
			action, challenge, confirm := "confirm", "--challenge", "--confirm"
			if strings.HasPrefix(tc.name, "takeover") {
				action, challenge, confirm = "takeover", "--takeover-challenge", "--takeover-confirm"
			}
			ch := fence.Challenge{Nonce: "private-nonce", Asset: "chassis-A", Name: "pg", OperationID: id, Promote: action == "takeover",
				ResourceID: "resource", InstanceID: "instance", Source: "a", Target: "b", BootID: "boot",
				Topology: "topology", ConfigHash: "config", Generation: 7, NextGeneration: 8, IssuedUnix: float64(time.Now().UnixNano()) / 1e9}
			t.Setenv("PROBE_DELAY", "0")
			switch tc.name {
			case "unexpected promotion", "takeover missing promotion":
				ch.Promote = !ch.Promote
			case "separate deadlines":
				t.Setenv("PROBE_DELAY", "1")
			case "expiry during probe":
				ch.IssuedUnix -= 29
				t.Setenv("PROBE_DELAY", "2")
			case "wrong asset":
				ch.Asset = "chassis-B"
			case "expired":
				ch.IssuedUnix -= 31
			case "cached":
				t.Setenv("STAMP", strconv.FormatInt(time.Now().Unix()-10, 10))
			case "no inhibition":
				t.Setenv("INHIBITED", "false")
			}
			server := &gssh.Server{HostSigners: []gssh.Signer{signer}, Handler: func(s gssh.Session) {
				switch s.RawCommand() {
				case "ha takeover pg " + challenge + " " + id:
					file.WriteString("challenge ")
					json.MarshalWrite(s, ch)
				case "ha takeover pg " + confirm + " " + id:
					file.WriteString("confirm ")
					var p fence.Proof
					if json.UnmarshalRead(s, &p) != nil || p.Challenge != ch || p.Observation.Asset != ch.Asset ||
						p.Observation.Power != "off" || !p.Observation.Inhibited || p.Observation.Observed < ch.IssuedUnix {
						t.Error("invalid proof on stdin")
					}
					switch tc.name {
					case "takeover":
						io.WriteString(s, `{"step":"owned"}`)
					case "takeover lost reply":
						s.Close()
					case "server error":
						io.WriteString(s.Stderr(), ch.Nonce)
						s.Exit(1)
					case "bad receipt":
						io.WriteString(s, `{"step":"private-nonce"}`)
					default:
						io.WriteString(s, `{"step":"proof_checked"}`)
					}
				default:
					t.Error("unexpected SSH command")
				}
			}}
			go server.Serve(ln)
			defer server.Close()
			pin := signer.PublicKey()
			if tc.name == "wrong pin" {
				pin = testSigner(t).PublicKey()
			}
			c := config{Asset: "chassis-A", Address: ln.Addr().String(), HostKey: string(ssh.MarshalAuthorizedKey(pin)),
				Command: script(t, "command", `printf 'command ' >>"$TRACE"`), Probe: script(t, "probe", `
printf 'probe ' >>"$TRACE"
sleep "$PROBE_DELAY"
cat <<EOF
{"asset":"chassis-A","power":"off","restart_inhibited":${INHIBITED:-true},"observed_unix":${STAMP:-$(date +%s.%N)}}
EOF
`)}
			data, err := json.Marshal(c)
			if err != nil {
				t.Fatal(err)
			}
			var result any
			if tc.name == "separate deadlines" {
				result, err = c.confirm(t.Context(), "pg", id, false, 500*time.Millisecond)
			} else {
				result, err = run(t.Context(), bytes.NewReader(data), action, c.Asset, false, "pg", id)
			}
			switch tc.name {
			case "success", "separate deadlines":
				if err != nil || result != (receipt{Step: "proof_checked"}) {
					t.Fatal("confirmation failed", err)
				}
			case "takeover":
				if err != nil || result != (receipt{Step: "owned"}) {
					t.Fatal("takeover failed", err)
				}
			default:
				if err == nil || strings.Contains(err.Error(), ch.Nonce) {
					t.Fatal("failure accepted or proof leaked")
				}
				if tc.name == "takeover lost reply" && !strings.Contains(err.Error(), "check operation status") {
					t.Fatal("missing reconciliation advice", err)
				}
			}
			if got, err := os.ReadFile(trace); err != nil || string(got) != tc.trace {
				t.Fatalf("trace %q, want %q: %v", got, tc.trace, err)
			}
		})
	}
}
