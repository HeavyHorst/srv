package offsite

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"os"
	"strings"
	"testing"

	gssh "github.com/gliderlabs/ssh"
	"golang.org/x/crypto/ssh"
)

func testSSHClient(t *testing.T, handler gssh.Handler) *sshObjects {
	t.Helper()
	_, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	server := &gssh.Server{HostSigners: []gssh.Signer{signer}, Handler: handler}
	go server.Serve(ln)
	t.Cleanup(func() { server.Close() })
	return &sshObjects{name: "vault", addr: ln.Addr().String(), config: &ssh.ClientConfig{User: "full", HostKeyCallback: ssh.FixedHostKey(signer.PublicKey())}}
}

func TestSSHIdentityAndRestoreTestRoles(t *testing.T) {
	ctx, dir, series := t.Context(), t.TempDir(), gcVM(2)
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	cfg := Config{Directory: dir, EncryptionKey: base64.StdEncoding.EncodeToString(make([]byte, 32))}
	local, err := Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	cfg.StoreID, err = local.Initialize(ctx)
	if err != nil {
		t.Fatal(err)
	}
	latest := maintenanceGeneration(t, local, "destination", series, "daily", 0, 2)
	client := testSSHClient(t, func(sess gssh.Session) {
		if sess.User() == "legacy" {
			if sess.RawCommand() != "srv-store-v1 vault observe" {
				t.Errorf("unexpected fallback: %s", sess.RawCommand())
			}
			sess.Exit(1)
			return
		}
		if err := serveSSH(ctx, "vault", dir, sess.User(), sess.RawCommand(), sess, sess); err != nil {
			sess.Exit(1)
		}
	})
	remote, err := Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	remote.objects = client
	unlock, err := local.Lock(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.verifyIdentity(ctx); err != nil {
		t.Fatal("identity probe blocked by mutation", err)
	}
	remote.storeID = gcVM(1)
	if err := remote.verifyIdentity(ctx); err == nil {
		t.Fatal("accepted wrong SSH store")
	}
	remote.storeID = cfg.StoreID
	status, err := remote.observeSchedule(ctx, []string{series})
	if err != nil || status[series].Err != nil || status[series].Latest.ID != latest.ID {
		t.Fatal("SSH observer blocked by writer", status, err)
	}
	if _, err := remote.SeriesStatuses(ctx, []string{series}); err == nil {
		t.Fatal("ordinary status bypassed writer lock")
	}
	for _, request := range []string{"delete srv-series-v1", "put srv-store-v1 0", "sync", "clean", "fence", "has srv-store-v1", "list chunks/", "list restore-tests/", "get " + indexKey(latest.ID, "rootfs") + " 1024", "get " + receiptKey(series) + " 1025"} {
		if err := serveSSH(ctx, "vault", dir, "full", "srv-store-v1 vault observe", strings.NewReader(request+"\nend\n"), io.Discard); err == nil {
			t.Fatalf("observer accepted %q", request)
		}
	}
	for _, request := range []string{"delete srv-series-v1", "put srv-store-v1 0", "list manifests/", "get srv-series-v1 257", "sync"} {
		if err := serveSSH(ctx, "vault", dir, "full", "srv-store-v1 vault identity", strings.NewReader(request+"\nend\n"), io.Discard); err == nil {
			t.Fatalf("unlocked SSH accepted %q", request)
		}
	}
	if err := unlock(); err != nil {
		t.Fatal(err)
	}
	client.config.User = "legacy"
	if _, err := remote.observeSchedule(ctx, []string{series}); err == nil {
		t.Fatal("accepted incompatible server")
	}
	var receipt []byte
	for _, role := range []string{"full", "read", "append"} {
		client.config.User = role
		validated := false
		err := remote.RestoreTest(ctx, latest.ID, func(meta json.RawMessage) error {
			validated = true
			if client.canMaintain() != (role == "full") {
				t.Fatalf("incorrect maintenance permission for %s", role)
			}
			return validateFixture(meta)
		})
		if err != nil || !validated || client.canMaintain() {
			t.Fatalf("restore-test as %s: validated=%t, err=%v", role, validated, err)
		}
		got, err := local.Get(ctx, receiptKey(series), 4096)
		if err != nil || len(got) == 0 || receipt != nil && !bytes.Equal(receipt, got) {
			t.Fatalf("unexpected receipt after %s: %v", role, err)
		}
		receipt = got
	}
}
