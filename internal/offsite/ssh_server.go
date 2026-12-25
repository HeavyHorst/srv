package offsite

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"regexp"
	"strconv"
	"strings"
	"syscall"

	"srv/internal/storage"
	"srv/internal/transfer"
)

const sshCommand = "srv-store-v1 "
const sshBatch = 16

var storeName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,63}$`)

func validSSHRole(role string) bool {
	return role == "full" || role == "read" || role == "append"
}

func sshObjectSize(field string) (int64, bool) {
	n, err := strconv.ParseInt(field, 10, 64)
	return n, err == nil && n >= 0 && n <= maxIndex
}

const sshGeneration = `[0-9a-f-]{36}`

var storeKey = regexp.MustCompile(`^(srv-store-v1|srv-series-v1|` + partPattern + `|(manifests|restore-tests)/` + sshGeneration + `\.json|indexes/` + sshGeneration + `/[a-z0-9-]{1,38}\.caibx|chunks/[0-9a-f]{4}/[0-9a-f]{64}\.cacnk\.xchacha20-poly1305-[0-9a-f]{8})$`)

// Headers are bounded ASCII lines. Only put and get carry a binary body.
func readLine(r *bufio.Reader) (string, error) {
	b, err := r.ReadSlice('\n')
	if err != nil {
		return "", err
	}
	return string(b[:len(b)-1]), nil
}

// Unlocked sessions may only read the exact metadata used by their probe.
func probeRequest(line string, observe bool) bool {
	switch line {
	case "end", "get srv-store-v1 256", "get " + identityKey + " 256":
		return true
	case "list manifests/":
		return observe
	}
	a := strings.Split(line, " ")
	if !observe || len(a) != 3 || a[0] != "get" {
		return false
	}
	prefix, file, _ := strings.Cut(a[1], "/")
	id, ok := strings.CutSuffix(file, ".json")
	return ok && validGenerationID(id) && (prefix == "manifests" && a[2] == strconv.Itoa(maxVMManifest) ||
		prefix == "restore-tests" && a[2] == "1024")
}

// ServeSSH binds a key to one existing directory. The client supplies only
// the version, name and optional workload class or probe, never the role or path.
func ServeSSH(name, dir, role, command string, in io.Reader, out io.Writer) error {
	ctx, err := transfer.StandaloneContext(context.Background())
	if err != nil {
		return err
	}
	return serveSSH(ctx, name, dir, role, command, in, out)
}

func serveSSH(ctx context.Context, name, dir, role, command string, in io.Reader, out io.Writer) (err error) {
	if !storeName.MatchString(name) || !validSSHRole(role) {
		return errors.New("invalid SSH store command or role")
	}
	switch command {
	case sshCommand + name, sshCommand + name + " identity", sshCommand + name + " observe":
		ctx = transfer.WithPriority(ctx, transfer.Manual)
	case sshCommand + name + " backup":
		ctx = transfer.WithPriority(ctx, transfer.Backup)
	case sshCommand + name + " restore":
		ctx = transfer.WithPriority(ctx, transfer.Restore)
	default:
		return errors.New("invalid SSH store command")
	}
	if err := storage.ValidatePath(dir); err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	st, err := root.Stat(".")
	if err != nil || dir == "/" || st.Mode().Perm()&0077 != 0 || st.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		return errors.New("SSH store requires a private directory owned by the store user")
	}
	d := &directoryObjects{root: root}
	observe := command == sshCommand+name+" observe"
	probe := observe || command == sshCommand+name+" identity"
	if !probe {
		unlock, err := d.Lock(ctx)
		if err != nil {
			fmt.Fprintln(out, "error lock")
			return err
		}
		defer func() { err = errors.Join(err, unlock()) }()
	}
	r, w := bufio.NewReader(in), bufio.NewWriter(out)
	fmt.Fprintln(w, command, role)
	var dirtyChunks bool
	for {
		if err := w.Flush(); err != nil {
			return err
		}
		line, err := readLine(r)
		if err != nil {
			return err
		}
		if probe && !probeRequest(line, observe) {
			return errors.New("invalid SSH probe request")
		}
		// A full batch has no pending files, but its renames still need a
		// fence. Also cover older clients that publish without an explicit sync.
		if dirtyChunks && (line == "end" || strings.HasPrefix(line, "put manifests/")) {
			if err := d.syncFiles(); err != nil {
				return err
			}
			dirtyChunks = false
		}
		if line == "end" {
			return nil
		}
		if strings.HasPrefix(line, "put chunks/") {
			dirtyChunks = true
		} else if line == "sync" {
			dirtyChunks = false
		}
		if err := d.serveRequest(ctx, role, strings.Split(line, " "), r, w); err != nil {
			// Never try to parse a second frame after an incomplete transfer.
			if errors.Is(err, syscall.ENOSPC) {
				fmt.Fprintln(w, "error no space left on device")
			} else {
				fmt.Fprintln(w, "error request rejected")
			}
			w.Flush()
			return err
		}
	}
}

func (d *directoryObjects) serveRequest(ctx context.Context, role string, a []string, r *bufio.Reader, w *bufio.Writer) error {
	op := a[0]
	if op == "list" && len(a) == 2 {
		keys, err := d.List(ctx, a[1])
		if err != nil {
			return err
		}
		for _, k := range keys {
			if !storeKey.MatchString(k) {
				return fs.ErrInvalid
			}
			if _, err := fmt.Fprintln(w, k); err != nil {
				return err
			}
		}
		_, err = fmt.Fprintln(w, "ok")
		return err
	}
	if op == "has" && len(a) >= 2 && len(a) <= sshBatch+1 {
		bits := make([]byte, len(a)-1)
		for i, k := range a[1:] {
			if !storeKey.MatchString(k) {
				return fs.ErrInvalid
			}
			ok, err := d.Has(ctx, k)
			if err != nil {
				return err
			}
			bits[i] = '0'
			if ok {
				bits[i] = '1'
			}
		}
		_, err := fmt.Fprintf(w, "has %s\n", bits)
		return err
	}
	var err error
	switch {
	case len(a) == 3 && (op == "get" || op == "put") && storeKey.MatchString(a[1]):
		k := a[1]
		n, ok := sshObjectSize(a[2])
		if !ok {
			return fs.ErrInvalid
		}
		if op == "get" {
			b, err := d.Get(ctx, k, n)
			if errors.Is(err, fs.ErrNotExist) {
				_, err = fmt.Fprintln(w, "missing")
				return err
			}
			if errors.Is(err, errOversize) {
				_, err = fmt.Fprintln(w, "oversize")
				return err
			}
			if err != nil {
				return err
			}
			fmt.Fprintln(w, "data", len(b))
			_, err = transfer.Writer(ctx, w, transfer.Send, "").Write(b)
			return err
		}
		if role == "read" {
			return fs.ErrPermission
		}
		if role == "append" {
			if exists, err := d.Has(ctx, k); err != nil || exists {
				return fs.ErrPermission
			}
		}
		b := make([]byte, n)
		if _, err := io.ReadFull(transfer.Reader(ctx, r, transfer.Receive, ""), b); err != nil {
			return err
		}
		err = d.Put(ctx, k, b)
	case role == "full" && op == "delete" && len(a) == 2 && storeKey.MatchString(a[1]):
		err = d.Delete(ctx, a[1])
	case role == "full" && op == "clean" && len(a) == 1:
		err = d.cleanUploads()
	case role == "full" && op == "fence" && len(a) == 1:
		err = d.fenceManifests()
	case role != "read" && op == "sync" && len(a) == 1:
		err = d.syncFiles()
	default:
		return fs.ErrPermission
	}
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(w, "ok")
	return err
}
