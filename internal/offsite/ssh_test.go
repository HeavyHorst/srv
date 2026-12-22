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
	"testing/synctest"
	"time"

	"github.com/folbricht/desync"

	"srv/internal/transfer"
)

func TestSSHStalledStoreWithHealthyTransport(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conn, peer := net.Pipe()
		stop := watchSSH(conn, func() error { return nil })
		defer stop()
		defer conn.Close()
		defer peer.Close()
		s := &sshObjects{conn: conn, r: bufio.NewReader(conn), w: conn}
		go io.Copy(io.Discard, peer)
		ctx, cancel := context.WithTimeout(t.Context(), 7*time.Hour)
		defer cancel()
		start := time.Now()
		if _, err := s.Has(ctx, "srv-store-v1"); !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != 6*time.Hour {
			t.Fatalf("stalled command: %v after %s", err, time.Since(start))
		}
	})
}

func TestSSHRemoteBudgetWait(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		conn, peer := net.Pipe()
		stop := watchSSH(conn, func() error { return nil })
		defer stop()
		defer conn.Close()
		defer peer.Close()
		ctx := transfer.WithGrant(t.Context(), func(_ context.Context, r transfer.Request) error {
			switch r.Direction {
			case transfer.Read, transfer.Write, transfer.Receive:
				time.Sleep(11 * time.Minute)
			}
			return nil
		}, "vault")
		done := make(chan error, 1)
		go func() {
			done <- serveSSH(ctx, "vault", dir, "full", "srv-store-v1 vault", peer, peer)
			peer.Close()
		}()
		s := &sshObjects{conn: conn, r: bufio.NewReader(conn), w: conn}
		if _, err := readLine(s.r); err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		if err := s.Put(t.Context(), "srv-store-v1", []byte("data")); err != nil || time.Since(start) != 22*time.Minute {
			t.Fatalf("remote receive and disk write: %v after %s", err, time.Since(start))
		}
		start = time.Now()
		if got, err := s.Get(t.Context(), "srv-store-v1", 4); err != nil || string(got) != "data" || time.Since(start) != 11*time.Minute {
			t.Fatalf("remote disk read: %q, %v after %s", got, err, time.Since(start))
		}
		if _, err := io.WriteString(conn, "end\n"); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
}

func TestSSHExchangeIdleTimeout(t *testing.T) {
	for _, mode := range []string{"progress", "throttled", "stalled", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				conn, peer := net.Pipe()
				closed := make(chan struct{})
				stop := watchSSH(conn, func() error {
					if mode == "stalled" {
						// An unanswered probe must not renew the deadline.
						<-closed
						return net.ErrClosed
					}
					return nil
				})
				defer stop()
				defer close(closed)
				defer conn.Close()
				defer peer.Close()
				s := &sshObjects{conn: conn, r: bufio.NewReader(conn), w: conn}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if mode == "throttled" {
					ctx = transfer.WithGrant(ctx, func(context.Context, transfer.Request) error {
						time.Sleep(11 * time.Minute)
						return nil
					}, "slow")
				}
				done := make(chan struct{})
				go func() {
					defer close(done)
					if _, err := readLine(bufio.NewReader(peer)); err != nil {
						return
					}
					io.WriteString(peer, "data 3\na")
					switch mode {
					case "stalled":
						return
					case "cancel":
						cancel()
						return
					}
					for _, b := range []string{"b", "c"} {
						time.Sleep(6 * time.Minute)
						io.WriteString(peer, b)
					}
				}()
				start := time.Now()
				got, err := s.Get(ctx, "key", 3)
				conn.Close()
				<-done
				switch mode {
				case "stalled":
					if !errors.Is(err, os.ErrDeadlineExceeded) || time.Since(start) != 10*time.Minute {
						t.Fatalf("stall: %v after %s", err, time.Since(start))
					}
				case "cancel":
					if !errors.Is(err, context.Canceled) || time.Since(start) != 0 {
						t.Fatalf("cancel: %v after %s", err, time.Since(start))
					}
				default:
					if err != nil || string(got) != "abc" {
						t.Fatalf("get: %q, %v", got, err)
					}
				}
			})
		})
	}
}

func TestSSHThrottledUpload(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conn, peer := net.Pipe()
		stop := watchSSH(conn, func() error { return nil })
		defer stop()
		defer conn.Close()
		defer peer.Close()
		s := &sshObjects{conn: conn, r: bufio.NewReader(conn), w: conn}
		ctx := transfer.WithGrant(t.Context(), func(context.Context, transfer.Request) error {
			time.Sleep(11 * time.Minute)
			return nil
		}, "slow")
		data := make([]byte, transfer.Chunk+1)
		go func() {
			r := bufio.NewReader(peer)
			if _, err := readLine(r); err != nil {
				return
			}
			if _, err := io.CopyN(io.Discard, r, int64(len(data))); err == nil {
				io.WriteString(peer, "ok\n")
			}
		}()
		if err := s.Put(ctx, "key", data); err != nil {
			t.Fatal(err)
		}
	})
}

func TestSSHPayloadBudgets(t *testing.T) {
	for name, priority := range map[string]transfer.Priority{"manual": transfer.Manual, "backup": transfer.Backup, "restore": transfer.Restore} {
		t.Run(name, func(t *testing.T) { testSSHPayloadBudgets(t, priority) })
	}
}

func testSSHPayloadBudgets(t *testing.T, priority transfer.Priority) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	charged := map[transfer.Direction]int{}
	ctx := transfer.WithGrant(t.Context(), func(_ context.Context, req transfer.Request) error {
		if req.Priority != priority {
			t.Errorf("request %+v, want priority %d", req, priority)
		}
		charged[req.Direction] += req.Bytes
		return nil
	}, "vault")
	s := &sshObjects{name: "vault"}
	client := transfer.WithPriority(ctx, priority)
	command := s.command(client)
	if s.command(transfer.WithPriority(ctx, transfer.Cutover)) != "srv-store-v1 vault" {
		t.Fatal("forwarded cutover priority")
	}
	const key = "srv-store-v1"
	request := "put srv-store-v1 4\ndata" + "get srv-store-v1 4\nend\n"
	var reply bytes.Buffer
	if err := serveSSH(ctx, "vault", dir, "full", command, strings.NewReader(request), &reply); err != nil {
		t.Fatal(err)
	}
	if charged[transfer.Read] != 4 || charged[transfer.Write] != 4 || charged[transfer.Send] != 4 || charged[transfer.Receive] != 4 {
		t.Fatalf("server payload charges: %v", charged)
	}
	clear(charged)
	conn, peer := net.Pipe()
	defer conn.Close()
	defer peer.Close()
	s.conn, s.r, s.w = conn, bufio.NewReader(&reply), io.Discard
	if hello, err := readLine(s.r); err != nil || hello != command+" full" {
		t.Fatalf("greeting %q, %v", hello, err)
	}
	if err := s.Put(client, key, []byte("data")); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Get(client, key, 4); err != nil || string(got) != "data" {
		t.Fatalf("get: %q, %v", got, err)
	}
	if len(charged) != 2 || charged[transfer.Send] != 4 || charged[transfer.Receive] != 4 {
		t.Fatalf("client payload charges: %v", charged)
	}
}

func TestSSHChunkBatches(t *testing.T) {
	// The full batch is present. The last chunk needs a PUT before the index.
	replies := "has " + strings.Repeat("1", sshBatch) + "\nhas 0\nok\nok\n"
	conn, peer := net.Pipe()
	defer conn.Close()
	defer peer.Close()
	var requests bytes.Buffer
	s := &Store{objects: &sshObjects{conn: conn, r: bufio.NewReader(strings.NewReader(replies)), w: &requests}, converters: desync.Converters{desync.Compressor{}}}
	m := manifest{Disks: make(map[string]disk)}
	err := s.newDeltaWriter(t.Context(), &m, nil).save("rootfs", -1, func(_ context.Context, w io.Writer) error {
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
	if err != nil || m.UploadedBytes == 0 {
		t.Fatalf("uploaded %d bytes: %v", m.UploadedBytes, err)
	}
	key := s.chunkKey(desync.Digest.Sum([]byte("tail")))
	if !strings.Contains(requests.String(), "\nhas "+key+"\nput "+key+" ") {
		t.Fatal("did not check and upload the final chunk")
	}
}

func TestSSHStoreRoles(t *testing.T) {
	t.Setenv("SRV_TRANSFER_STANDALONE", "1")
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
	t.Setenv("SRV_TRANSFER_STANDALONE", "1")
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
	for _, cmd := range []string{"", "srv-store-v1 other", "srv-store-v1 v full", "srv-store-v1 v cutover", "srv-store-v1 v 0", "srv-store-v1 v restore backup"} {
		if serve(cmd) == nil {
			t.Fatalf("accepted %q", cmd)
		}
	}
	if err := serve("srv-store-v1 v"); err != nil {
		t.Fatal(err)
	}
}
