package offsite

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/folbricht/desync"
)

func TestSSHChunkBatches(t *testing.T) {
	// The full batch is present. The last chunk needs a PUT before the index.
	replies := "has " + strings.Repeat("1", sshBatch) + "\nhas 0\nok\nok\n"
	conn, peer := net.Pipe()
	defer conn.Close()
	defer peer.Close()
	var requests bytes.Buffer
	s := &Store{objects: &sshObjects{conn: conn, r: bufio.NewReader(strings.NewReader(replies)), w: &requests}, converters: desync.Converters{desync.Compressor{}}}
	_, uploaded, err := s.upload(t.Context(), "index", -1, func(_ context.Context, w io.Writer) error {
		buf := make([]byte, chunkSize)
		for i := range sshBatch {
			buf[0] = byte(i)
			if _, err := w.Write(buf); err != nil {
				return err
			}
		}
		_, err := io.WriteString(w, "tail")
		return err
	})
	if err != nil || uploaded == 0 {
		t.Fatalf("uploaded %d bytes: %v", uploaded, err)
	}
	key := s.chunkKey(desync.Digest.Sum([]byte("tail")))
	if !strings.Contains(requests.String(), "\nhas "+key+"\nput "+key+" ") {
		t.Fatal("did not check and upload the final chunk")
	}
}

func TestSSHStoreRoles(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	serve := func(role, request string, wantErr bool) string {
		t.Helper()
		var out bytes.Buffer
		err := ServeSSH("vault", dir, role, "srv-store-v1 vault", strings.NewReader(request+"end\n"), &out)
		if (err != nil) != wantErr {
			t.Fatalf("%s %q: %v, output %q", role, request, err, out.String())
		}
		return out.String()
	}
	const marker = "srv-store-v1"
	serve("append", "put srv-store-v1 4\na\nb\x00", false)
	for _, role := range []string{"read", "append"} {
		for _, op := range []string{"delete srv-store-v1\n", "put srv-store-v1 1\nx", "clean\n", "fence\n"} {
			serve(role, op, true)
		}
	}
	if got := serve("read", "get srv-store-v1 4\n", false); !strings.HasSuffix(got, "data 4\na\nb\x00") {
		t.Fatalf("changed marker %q", got)
	}
	serve("read", "sync\n", true)
	key := "chunks/aaaa/" + strings.Repeat("a", 64) + ".cacnk.xchacha20-poly1305-12345678"
	serve("append", "put "+key+" 3\noldput "+key+" 3\nnew", true)
	if got := serve("full", "put "+key+" 3\noldclean\nget "+key+" 3\nsync\n", false); !strings.HasSuffix(got, "data 3\noldok\n") {
		t.Fatalf("clean lost a pending chunk: %q", got)
	}
	if got := serve("append", "get srv-store-v1 3\nsync\n", false); !strings.HasSuffix(got, "oversize\nok\n") {
		t.Fatalf("cannot continue after oversized object: %q", got)
	}
	for _, req := range []string{"put srv-store-v1 268435457\n", "put ../other 1\nx", "list ../\n", "unknown\n", strings.Repeat("a", 4096) + "\n"} {
		serve("full", req, true)
	}
	if err := ServeSSH("vault", dir, "full", "srv-store-v1 vault", strings.NewReader("put srv-store-v1 7\nshort"), io.Discard); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, marker)); err != nil || string(b) != "a\nb\x00" {
		t.Fatal("partial write replaced the existing object")
	}
	serve("full", "delete srv-store-v1\n", false)
	serve("read", "put srv-store-v1 1\nx", true)
	if got := serve("read", "get srv-store-v1 4\n", false); !strings.HasSuffix(got, "missing\n") {
		t.Fatalf("expected deleted marker: %q", got)
	}
}

func TestSSHStoreSharesDirectoryLock(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	local, err := Open(Config{Directory: dir})
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := local.Lock(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	serve := func(cmd string) error {
		return ServeSSH("v", dir, "full", cmd, strings.NewReader("end\n"), io.Discard)
	}
	if serve("srv-store-v1 v") == nil {
		t.Fatal("ignored local lock")
	}
	if err := unlock(); err != nil {
		t.Fatal(err)
	}
	for _, cmd := range []string{"", "srv-store-v1 other", "srv-store-v1 v full"} {
		if serve(cmd) == nil {
			t.Fatalf("accepted %q", cmd)
		}
	}
	if err := serve("srv-store-v1 v"); err != nil {
		t.Fatal(err)
	}
}
