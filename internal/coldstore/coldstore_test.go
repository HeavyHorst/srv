package coldstore

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"srv/internal/storage"
	"srv/internal/transfer"
)

const testID = "0e4071d6-9e11-4d1a-b827-e5dbd305ef3b"

func testObject() Object {
	return Object{ID: testID, UUID: testID, SHA256: strings.Repeat("a", 64), Size: 42}
}

func TestProtocol(t *testing.T) {
	for _, r := range []request{{Operation: "put", Object: testObject()}, {Operation: "stat", Object: Object{ID: testID}}, {Operation: "get", Object: Object{ID: testID}}, {Operation: "delete", Object: Object{ID: testID}}, {Operation: "put", Object: testObject(), Compression: "zstd"}, {Operation: "get", Object: Object{ID: testID}, Compression: "zstd"}} {
		encoded, err := encodeRequest(r)
		if err != nil {
			t.Fatal(err)
		}
		got, err := parseRequest(encoded)
		if err != nil || got != r {
			t.Fatalf("roundtrip: %#v %v", got, err)
		}
		for _, suffix := range []string{" ", ";id", "\n", " extra"} {
			if _, err := parseRequest(encoded + suffix); err == nil {
				t.Fatalf("accepted suffix %q", suffix)
			}
		}
	}
	for _, s := range []string{"", "sh -c id", protocol + " ../disk", protocol + " " + strings.Repeat("a", maxMetadata*2)} {
		if _, err := parseRequest(s); err == nil {
			t.Fatalf("accepted %q", s)
		}
	}
	for _, r := range []request{
		{Operation: "put", Object: testObject(), Compression: "gzip"},
		{Operation: "get", Object: Object{ID: testID}, Compression: "gzip"},
		{Operation: "stat", Object: Object{ID: testID}, Compression: "zstd"},
		{Operation: "delete", Object: Object{ID: testID}, Compression: "zstd"},
	} {
		if _, err := encodeRequest(r); err == nil {
			t.Fatalf("accepted invalid compression: %+v", r)
		}
	}
	for _, json := range []string{`{"operation":"stat","object":{"id":"` + testID + `"},"path":"/etc"}`, `{"operation":"exec","object":{"id":"` + testID + `"}}`, `{} {}`} {
		if _, err := parseRequest(protocol + " " + base64.RawURLEncoding.EncodeToString([]byte(json))); err == nil {
			t.Fatalf("accepted %s", json)
		}
	}
}

func TestObjectValidation(t *testing.T) {
	for _, change := range []func(*Object){
		func(o *Object) { o.ID = "../../etc" }, func(o *Object) { o.ID = strings.ToUpper(o.ID) }, func(o *Object) { o.UUID = "" }, func(o *Object) { o.Size = 0 }, func(o *Object) { o.SHA256 = "zz" }, func(o *Object) { o.Parent = o.ID }, func(o *Object) { o.Parent = "bad" },
	} {
		o := testObject()
		change(&o)
		if o.validate() == nil {
			t.Fatalf("accepted %#v", o)
		}
	}
}

func TestSSHArguments(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("root-owned credential trust chain requires root")
	}
	dir, err := os.MkdirTemp("/root", "coldstore-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	key, hosts := filepath.Join(dir, "key"), filepath.Join(dir, "hosts")
	for _, p := range []string{key, hosts} {
		if err := os.WriteFile(p, []byte("test"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	c := Client{Config: Config{Host: "root@example.com", IdentityFile: key, KnownHostsFile: hosts}}
	r := request{Operation: "stat", Object: Object{ID: testID}}
	args, err := c.sshArgs(r)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(args, " ")
	for _, required := range []string{"BatchMode=yes", "StrictHostKeyChecking=yes", "IdentitiesOnly=yes", "ConnectTimeout=15", "UserKnownHostsFile=" + hosts, "-F /dev/null", "IdentityAgent=none"} {
		if !strings.Contains(joined, required) {
			t.Fatalf("missing %s", required)
		}
	}
	for _, host := range []string{"-oProxyCommand=id", "a;id", "a b", "a\nb", "user@host", "$(id)"} {
		c.Config.Host = host
		if _, err := c.sshArgs(r); err == nil {
			t.Fatalf("accepted host %q", host)
		}
	}
	c.Config.Host = "example.com"
	link := filepath.Join(dir, "link")
	if err := os.Symlink(key, link); err != nil {
		t.Fatal(err)
	}
	c.Config.IdentityFile = link
	if _, err := c.sshArgs(r); err == nil {
		t.Fatal("accepted symlink")
	}
}

func TestBoundedMetadata(t *testing.T) {
	var out limitBuffer
	n, err := out.Write([]byte(strings.Repeat("x", maxMetadata*4)))
	if err != nil || n != maxMetadata*4 || out.Len() != maxMetadata || !out.overflow {
		t.Fatalf("invalid bounded write: %d %v", n, err)
	}
	if err := decode(strings.NewReader(strings.Repeat("x", maxMetadata+1)), new(Object)); err == nil {
		t.Fatal("accepted oversized metadata")
	}
}

func TestProcessHelper(t *testing.T) {
	if os.Getenv("COLDSTORE_HELPER") != "1" {
		return
	}
	mode := os.Args[len(os.Args)-1]
	switch mode {
	case "fail":
		fmt.Fprintln(os.Stderr, "intentional failure")
		os.Exit(7)
	case "wait":
		time.Sleep(time.Minute)
		os.Exit(0)
	case "write":
		fmt.Print("stream")
		os.Exit(0)
	case "read":
		b, _ := io.ReadAll(os.Stdin)
		if string(b) != "stream" {
			os.Exit(9)
		}
		os.Exit(0)
	}
	os.Exit(10)
}

func TestPipeline(t *testing.T) {
	t.Setenv("COLDSTORE_HELPER", "1")
	args := func(mode string) []string { return []string{os.Args[0], "-test.run=^TestProcessHelper$", "--", mode} }
	for _, pair := range [][2]string{{"fail", "wait"}, {"wait", "fail"}, {"write", "read"}} {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		start := time.Now()
		err := pipeline(ctx, nil, nil, args(pair[0]), args(pair[1]))
		cancel()
		if pair[0] == "write" {
			if err != nil {
				t.Fatal(err)
			}
		} else if err == nil || !strings.Contains(err.Error(), "intentional failure") {
			t.Fatalf("missing failure: %v", err)
		}
		if time.Since(start) > 4*time.Second {
			t.Fatal("failed to cancel sibling promptly")
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := pipeline(ctx, nil, nil, args("wait"), args("wait")); err == nil {
		t.Fatal("deadline ignored")
	}
	ctx2, cancel2 := context.WithTimeout(context.Background(), time.Second)
	defer cancel2()
	if err := pipeline(ctx2, nil, nil, []string{"/nonexistent-coldstore-test"}, args("wait")); err == nil {
		t.Fatal("startup error ignored")
	}
	for i := range 3 {
		commands := [][]string{args("wait"), args("wait"), args("wait")}
		commands[i] = args("fail")
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		start := time.Now()
		err := pipeline(ctx, nil, nil, commands...)
		cancel()
		if err == nil || !strings.Contains(err.Error(), "intentional failure") || time.Since(start) > 4*time.Second {
			t.Fatalf("stage %d did not cancel its peers promptly: %v", i, err)
		}
	}
}

func TestPipelineDirectFiles(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	// Compare the child's pipe inode with the caller's, not just the bytes:
	// a Go relay would deliver the same payload through a different pipe.
	script := `#!/bin/sh
if [ "$1" = send ]; then
    [ /proc/self/fd/1 -ef "$PIPE" ] || exit 7
    printf disk
else
    [ /proc/self/fd/0 -ef "$PIPE" ] || exit 8
    cat
fi
`
	if err := os.WriteFile(filepath.Join(dir, "btrfs"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	for _, forced := range []string{"", "get", "put"} {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		defer w.Close()
		t.Setenv("PIPE", fmt.Sprintf("/proc/%d/fd/%d", os.Getpid(), r.Fd()))
		ctx := t.Context()
		if forced == "" {
			// A network cap must not wrap local disk streams.
			ctx = transfer.WithBandwidth(ctx, 1)
		}
		if forced == "put" {
			if _, err := w.WriteString("disk"); err != nil {
				t.Fatal(err)
			}
		} else if err := runPipeline(ctx, forced, nil, w, []string{"btrfs", "send"}); err != nil {
			t.Fatalf("%q send: %v", forced, err)
		}
		w.Close()
		var out strings.Builder
		if forced == "get" {
			_, err = io.Copy(&out, r)
		} else {
			err = runPipeline(ctx, forced, r, &out, []string{"btrfs", "receive"})
		}
		if err != nil || out.String() != "disk" {
			t.Fatalf("%q receive: %q, %v", forced, out.String(), err)
		}
	}
}

func TestPipelineMeteredForcedFiles(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	script := "#!/bin/sh\nif [ \"$1\" = send ]; then printf disk; else cat; fi\n"
	if err := os.WriteFile(filepath.Join(dir, "btrfs"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	var got [4]int
	ctx := transfer.WithGrant(t.Context(), func(_ context.Context, req transfer.Request) error {
		got[req.Direction] += req.Bytes
		return nil
	}, "test")
	if err := runPipeline(ctx, "get", nil, w, []string{"btrfs", "send"}); err != nil {
		t.Fatal(err)
	}
	w.Close()
	var out strings.Builder
	if err := runPipeline(ctx, "put", r, &out, []string{"btrfs", "receive"}); err != nil {
		t.Fatal(err)
	}
	if out.String() != "disk" || got != [4]int{4, 4, 4, 4} {
		t.Fatalf("output %q, charges %v", out.String(), got)
	}
}

func TestPipelineTransferBytes(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	for name, script := range map[string]string{
		"btrfs": `if [ "$1" = send ]; then printf disk; else cat; fi`,
		"zstd":  `cat >/dev/null; printf %s "$1"`,
		"ssh":   `if [ "$1" = get ]; then printf net; else cat; fi`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		forced   string
		commands [][]string
		in, out  string
		want     [4]int
	}{
		{"", [][]string{{"btrfs", "send"}}, "", "disk", [4]int{transfer.Read: 4}},
		{"", [][]string{{"btrfs", "receive"}}, "disk", "disk", [4]int{transfer.Write: 4}},
		{"", [][]string{{"btrfs", "send"}, {"zstd", "net"}, {"ssh", "put"}}, "", "net", [4]int{transfer.Read: 4, transfer.Send: 3}},
		{"", [][]string{{"ssh", "get"}, {"zstd", "disk"}, {"btrfs", "receive"}}, "", "disk", [4]int{transfer.Receive: 3, transfer.Write: 4}},
		{"get", [][]string{{"btrfs", "send"}, {"zstd", "net"}}, "", "net", [4]int{transfer.Read: 4, transfer.Send: 3}},
		{"put", [][]string{{"zstd", "disk"}, {"btrfs", "receive"}}, "net", "disk", [4]int{transfer.Receive: 3, transfer.Write: 4}},
		{"get", [][]string{{"btrfs", "send"}}, "", "disk", [4]int{transfer.Read: 4, transfer.Send: 4}},
		{"put", [][]string{{"btrfs", "receive"}}, "disk", "disk", [4]int{transfer.Receive: 4, transfer.Write: 4}},
	} {
		var mu sync.Mutex
		var got [4]int
		ctx := transfer.WithGrant(t.Context(), func(_ context.Context, r transfer.Request) error {
			mu.Lock()
			defer mu.Unlock()
			got[r.Direction] += r.Bytes
			return nil
		}, "test")
		var out strings.Builder
		var in io.Reader
		if tc.in != "" {
			in = strings.NewReader(tc.in)
		}
		if err := runPipeline(ctx, tc.forced, in, &out, tc.commands...); err != nil {
			t.Fatal(err)
		}
		if out.String() != tc.out || got != tc.want {
			t.Fatalf("%v: output %q, charges %v, want %q, %v", tc.commands, out.String(), got, tc.out, tc.want)
		}
	}
	// A failed grant must abort the pipeline, even if downstream helpers
	// accept a truncated stream and exit successfully.
	denied := errors.New("grant denied")
	ctx := transfer.WithGrant(t.Context(), func(context.Context, transfer.Request) error { return denied }, "test")
	if err := pipeline(ctx, nil, nil, []string{"btrfs", "send"}, []string{"zstd", "net"}, []string{"ssh", "put"}); !errors.Is(err, denied) {
		t.Fatalf("lost relay failure: %v", err)
	}
}

func TestPipelineCancelsBlockedGrant(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("READY", filepath.Join(dir, "ready"))
	// Fail only after the final copy is waiting for credit. A Cmd.Wait
	// that also waits for the copy would deadlock until the outer timeout.
	script := "#!/bin/sh\nprintf disk\nwhile [ ! -f \"$READY\" ]; do :; done\nexit 7\n"
	if err := os.WriteFile(filepath.Join(dir, "btrfs"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	throttled := transfer.WithGrant(ctx, func(ctx context.Context, _ transfer.Request) error {
		if err := os.WriteFile(os.Getenv("READY"), nil, 0600); err != nil {
			return err
		}
		<-ctx.Done()
		return ctx.Err()
	}, "test")
	err := pipeline(throttled, nil, io.Discard, []string{"btrfs", "send"})
	if ctx.Err() != nil || !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "exit status 7") {
		t.Fatalf("helper failure did not promptly cancel pending grant: %v", err)
	}
}

type idleBody struct {
	io.Reader
	*http.ResponseController
}

func (r idleBody) CancelRead() { _ = r.SetReadDeadline(time.Now()) }

type idleOutput struct{ *io.PipeWriter }

func (w idleOutput) CancelWrite() { _ = w.CloseWithError(context.Canceled) }

func TestPipelineFailedSendInterruptsIdleOutput(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	if err := os.WriteFile(filepath.Join(dir, "btrfs"), []byte("#!/bin/sh\nprintf disk\nexit 7\n"), 0700); err != nil {
		t.Fatal(err)
	}
	r, w := io.Pipe()
	defer r.Close()
	done := make(chan error, 1)
	go func() { done <- pipeline(t.Context(), nil, idleOutput{w}, []string{"btrfs", "send"}) }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "exit status 7") {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("failed send blocked on output")
	}
}

func TestPipelineFailedReceiveInterruptsIdleHTTP(t *testing.T) {
	done := make(chan error, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := idleBody{r.Body, http.NewResponseController(w)}
		done <- pipeline(r.Context(), body, io.Discard, []string{"sh", "-c", "exit 7"})
	}))
	defer srv.Close()
	r, w := io.Pipe()
	defer w.Close()
	go func() {
		if res, err := http.Post(srv.URL, "application/octet-stream", r); err == nil {
			res.Body.Close()
		}
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "exit status 7") {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("failed receive blocked on HTTP input")
	}
}

func TestPipelineFailedReceiveInterruptsIdleSSH(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	// Keep the sender open without sending any more bytes until the receiver
	// has failed. The forced command cannot wait for EOF from its caller.
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	defer context.AfterFunc(ctx, func() { _ = w.Close() })()
	ctx = transfer.WithGrant(ctx, func(context.Context, transfer.Request) error { return nil }, "test")
	err = runPipeline(ctx, "put", r, io.Discard, []string{"sh", "-c", "exit 7"})
	if ctx.Err() != nil || err == nil || !strings.Contains(err.Error(), "exit status 7") {
		t.Fatalf("receiver failure did not interrupt idle input: %v", err)
	}
}

func TestServeRejectsBeforeIO(t *testing.T) {
	err := Serve(context.Background(), "/does/not/exist", "sh -c id", strings.NewReader(""), io.Discard)
	if err == nil || !strings.Contains(err.Error(), "protocol") {
		t.Fatalf("wrong error: %v", err)
	}
	ctx, cancel := bounded(context.Background(), time.Millisecond)
	defer cancel()
	<-ctx.Done()
	if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Fatal(ctx.Err())
	}
}

func TestLocalContractsRejectBeforeIO(t *testing.T) {
	ctx := context.Background()
	bad := testObject()
	bad.ID = "../escape"
	for name, call := range map[string]func() error{
		"receive": func() error { return Receive(ctx, "/nonexistent", bad, nil) },
		"stat":    func() error { _, err := LocalStat(ctx, "/nonexistent", bad.ID); return err },
		"clone":   func() error { return Clone(ctx, "/nonexistent", bad, "/nonexistent/dest") },
		"remove":  func() error { return Remove(ctx, "/nonexistent", bad.ID) },
		"send":    func() error { return Send(ctx, bad, "/nonexistent", "", nil) },
	} {
		t.Run(name, func(t *testing.T) {
			if err := call(); err == nil || !strings.Contains(err.Error(), "invalid") {
				t.Fatalf("did not reject invalid identity before IO: %v", err)
			}
		})
	}
	for _, withParent := range []bool{false, true} {
		o, parentPath := testObject(), "/nonexistent/parent"
		if withParent {
			o.Parent = "bb51d8e4-6044-4871-b231-dfd805be04aa"
			parentPath = ""
		}
		if err := Send(ctx, o, "/nonexistent", parentPath, nil); err == nil || !strings.Contains(err.Error(), "supplied together") {
			t.Fatalf("did not reject parent mismatch before IO: %v", err)
		}
	}
	// No SSH configuration or executable should be needed to reject a bad
	// local source. No subprocess should be reached on this ordinary directory.
	t.Setenv("PATH", "")
	if err := Send(ctx, testObject(), t.TempDir(), "", io.Discard); err == nil || strings.Contains(err.Error(), "executable file") {
		t.Fatalf("source was not validated before starting btrfs: %v", err)
	}
}

func TestSenderRootValidationDoesNotWaitForReceivers(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("private store validation requires root")
	}
	oldRequire := storage.RequireBtrfs
	t.Cleanup(func() { storage.RequireBtrfs = oldRequire })
	storage.RequireBtrfs = storage.ValidatePath
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	release := make(chan struct{})
	stop := sync.OnceFunc(func() { close(release) })
	defer stop()
	results := make(chan error, 2)
	var roots []string
	for i := 0; i < 2; i++ {
		root, err := os.MkdirTemp("/root", "srv-receiver-test-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(root) })
		roots = append(roots, root)
		ready := make(chan struct{})
		go func() {
			results <- withServer(ctx, root, func(server) error {
				close(ready) // Both receiver namespaces are locked before senders run.
				select {
				case <-release:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			})
		}()
		select {
		case <-ready:
		case err := <-results:
			t.Fatal("receiver failed before locking", err)
		}
	}
	validated := make(chan error, 1)
	go func() {
		for _, root := range roots {
			if err := ValidateRoot(root); err != nil {
				validated <- err
				return
			}
		}
		validated <- nil
	}()
	select {
	case err := <-validated:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("senders waited on incoming stream locks")
	}
	// Release and join before restoring filesystem seams or deleting roots.
	stop()
	for i := 0; i < 2; i++ {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
}

func TestSendArguments(t *testing.T) {
	for _, tc := range []struct {
		parent string
		want   []string
	}{
		{"", []string{"send", "--proto", "2", "--", "/snap shot"}},
		{"/base path", []string{"send", "--proto", "2", "-p", "/base path", "--", "/snap shot"}},
	} {
		if got := sendArgs("/snap shot", tc.parent); !slices.Equal(got, tc.want) {
			t.Fatalf("send args: %q, want %q", got, tc.want)
		}
	}
}

type credentialInfo struct {
	os.FileInfo
	mode os.FileMode
	uid  uint32
}

func (s credentialInfo) Mode() os.FileMode { return s.mode }
func (s credentialInfo) IsDir() bool       { return s.mode.IsDir() }
func (s credentialInfo) Sys() any          { return &syscall.Stat_t{Uid: s.uid} }

func TestCredentialTrustChain(t *testing.T) {
	for _, tc := range []struct {
		path string
		mode os.FileMode
		uid  uint32
	}{
		{"", 0, 0}, {"/keys/id", 0600, 1000}, {"/keys/id", 0620, 0}, {"/keys/id", 0602, 0},
		{"/keys/id", os.ModeSymlink | 0600, 0}, {"/keys", os.ModeDir | 0700, 1000},
		{"/keys", os.ModeDir | 0770, 0}, {"/keys", os.ModeDir | os.ModeSticky | 0777, 0},
		{"/keys", os.ModeSymlink | 0700, 0}, {"/", os.ModeDir | 0777, 0},
	} {
		lookup := func(p string) (os.FileInfo, error) {
			s := credentialInfo{mode: os.ModeDir | 0755}
			if p == "/keys/id" {
				s.mode = 0600
			}
			if p == tc.path {
				s.mode, s.uid = tc.mode, tc.uid
			}
			return s, nil
		}
		err := validateCredential("/keys/id", lookup)
		if (err == nil) != (tc.path == "") {
			t.Fatalf("case %+v: %v", tc, err)
		}
	}
}

func TestDeletionRecovery(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("root-owned stage recovery requires root")
	}
	root := t.TempDir()
	s := server{root: root, objects: filepath.Join(root, "objects")}
	if err := os.Mkdir(s.objects, 0700); err != nil {
		t.Fatal(err)
	}
	stage := filepath.Join(root, ".stage-delete-"+testID)
	if err := os.Mkdir(stage, 0700); err != nil {
		t.Fatal(err)
	}
	// Crash after the disk was removed: the incomplete manifest-only object
	// is outside the published namespace and deletion remains retryable.
	if err := os.WriteFile(filepath.Join(stage, "manifest.json"), []byte("partial"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(s.objects); err != nil {
		t.Fatal(err)
	}
	if err := s.delete(context.Background(), testID); err == nil {
		t.Fatal("reported absence before successful directory sync")
	}
	if _, err := os.Stat(stage); err != nil {
		t.Fatal("destroyed tombstone before syncing rename parents", err)
	}
	if err := os.Mkdir(s.objects, 0700); err != nil {
		t.Fatal(err)
	}
	foreign := filepath.Join(root, ".stage-foreign")
	if err := os.Mkdir(foreign, 0700); err != nil {
		t.Fatal(err)
	}
	if err := s.delete(context.Background(), testID); err == nil {
		t.Fatal("accepted foreign stage")
	}
	if _, err := os.Stat(stage); err != nil {
		t.Fatal("cleanup began before all stages were validated", err)
	}
	if err := os.Remove(foreign); err != nil {
		t.Fatal(err)
	}
	if err := s.delete(context.Background(), testID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stage); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("tombstone remains: %v", err)
	}
	if err := s.delete(context.Background(), testID); err != nil {
		t.Fatal("repeated delete", err)
	}
	if err := os.Symlink(s.objects, stage); err != nil {
		t.Fatal(err)
	}
	if err := s.recoverStages(context.Background()); err == nil {
		t.Fatal("accepted symlink stage")
	}
}

func TestDeleteAbsentFencesDelayedPut(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("root-owned permanent deletion records require root")
	}
	// Exercise the forced-command dispatch and its real namespace flock. No
	// btrfs operation should be reached for either deleting absence or a fenced
	// upload, so only the filesystem preflight is replaced in this unit test.
	old := storage.RequireBtrfs
	storage.RequireBtrfs = func(string) error { return nil }
	t.Cleanup(func() { storage.RequireBtrfs = old })
	root, err := os.MkdirTemp("/root", "coldstore-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	ctx := context.Background()
	del, err := encodeRequest(request{Operation: "delete", Object: Object{ID: testID}})
	if err != nil {
		t.Fatal(err)
	}
	// Construct the upload before deletion, but delay its server dispatch until
	// after Delete has acknowledged: the old code would accept this upload.
	put, err := encodeRequest(request{Operation: "put", Object: testObject()})
	if err != nil {
		t.Fatal(err)
	}
	if err := Serve(ctx, root, del, nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	if err := Serve(ctx, root, put, strings.NewReader(""), io.Discard); !errors.Is(err, errObjectDeleted) {
		t.Fatalf("delayed put was not fenced: %v", err)
	}
	if err := Serve(ctx, root, del, nil, io.Discard); err != nil {
		t.Fatal("retry after lost acknowledgement", err)
	}
	// Local operations share the wire protocol's lock and permanent fences.
	if err := Remove(ctx, root, testID); err != nil {
		t.Fatal("local retry after remote delete", err)
	}
	if _, err := LocalStat(ctx, root, testID); !errors.Is(err, errObjectDeleted) {
		t.Fatalf("local stat ignored remote deletion: %v", err)
	}
	if err := Receive(ctx, root, testObject(), nil); !errors.Is(err, errObjectDeleted) {
		t.Fatalf("local receive ignored remote deletion: %v", err)
	}
	if err := Clone(ctx, root, testObject(), filepath.Join(root, "clone")); !errors.Is(err, errObjectDeleted) {
		t.Fatalf("local clone ignored remote deletion: %v", err)
	}
	s := server{root: root, objects: filepath.Join(root, "objects")}
	if err := s.recoverStages(ctx); err != nil {
		t.Fatal(err)
	}
	if deleted, err := s.deletionRecord(testID, false); err != nil || !deleted {
		t.Fatalf("recovery removed permanent record: %v %v", deleted, err)
	}
	if _, err := os.Stat(s.path(testID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected published object: %v", err)
	}
}

func TestInterruptedDeletionRecordPublication(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("root-owned permanent deletion records require root")
	}
	for _, failAt := range []string{"record", "directory", "root"} {
		t.Run(failAt, func(t *testing.T) {
			root := t.TempDir()
			s := server{root: root, objects: filepath.Join(root, "objects")}
			if err := os.Mkdir(s.objects, 0700); err != nil {
				t.Fatal(err)
			}
			dir := filepath.Join(root, "deleted")
			path := filepath.Join(dir, testID)
			failPath := map[string]string{"record": path, "directory": dir, "root": root}[failAt]
			s.syncDeletionPath = func(p string) error {
				if p == failPath {
					return syscall.ENOSPC
				}
				return storage.SyncPath(p)
			}
			ctx := context.Background()
			if err := s.delete(ctx, testID); !errors.Is(err, syscall.ENOSPC) {
				t.Fatalf("acknowledged failed tombstone publication: %v", err)
			}
			before, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if before.Size() != 0 {
				t.Fatal("record must contain only its UUID filename")
			}
			if err := s.put(ctx, testObject(), strings.NewReader(""), ""); !errors.Is(err, errObjectDeleted) {
				t.Fatalf("interrupted publication did not fail closed: %v", err)
			}
			// Simulate a fresh invocation after the interrupted create/sync. It
			// must finish syncing the existing record, not delete or replace it.
			s = server{root: root, objects: s.objects}
			if err := s.delete(ctx, testID); err != nil {
				t.Fatal("retry", err)
			}
			if err := s.delete(ctx, testID); err != nil {
				t.Fatal("lost-ack retry", err)
			}
			after, err := os.Stat(path)
			if err != nil || !os.SameFile(before, after) {
				t.Fatalf("permanent record changed: %v", err)
			}
			if _, err := s.stat(ctx, testID); !errors.Is(err, errObjectDeleted) {
				t.Fatalf("stat did not respect permanent record: %v", err)
			}
		})
	}
}
