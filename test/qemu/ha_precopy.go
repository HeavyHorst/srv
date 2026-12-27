//go:build srv_qemu_ha_runner && linux

package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"
	"srv/internal/vmrunner"
	"srv/test/qemu/hacopy"
)

// The disposable source runs outside the managed runner so its production
// stopped-only checks stay intact. Only this test drives guest transactions.
type copyGuest struct {
	vm    *exec.Cmd
	in    io.WriteCloser
	out   *bufio.Scanner
	paths []string
	acks  []string
}

func startCopyGuest(q vmrunner.HARequest) *copyGuest {
	g := &copyGuest{paths: []string{instances + "/demo/disk/rootfs.img", instances + "/demo/volumes/data/data.img",
		"/dev/vg/srv-" + q.Disks[2].Block.Token, "/dev/vg/srv-" + q.Disks[3].Block.Token}}
	must(os.Symlink(g.paths[2], "/tmp/live-thin"))
	g.vm = exec.Command("/fc", "--no-api", "--config-file", "/runner-a.json")
	g.vm.Stderr = os.Stderr
	in, err := g.vm.StdinPipe()
	must(err)
	out, err := g.vm.StdoutPipe()
	must(err)
	g.in, g.out = in, bufio.NewScanner(out)
	must(g.vm.Start())
	g.expect("COPY-READY")
	g.write()
	return g
}

func (g *copyGuest) expect(want string) {
	for g.out.Scan() {
		fmt.Println("HA-SOURCE", g.out.Text())
		if g.out.Text() == want {
			return
		}
	}
	log.Fatalf("missing %s: %v", want, g.out.Err())
}

func (g *copyGuest) write() {
	marker := fmt.Sprintf("%d:%s", len(g.acks)+1, uuid.NewString())
	_, err := fmt.Fprintln(g.in, marker)
	must(err)
	g.expect("COPY-ACK " + marker)
	g.acks = append(g.acks, marker)
}

func (g *copyGuest) stop() {
	_, err := fmt.Fprintln(g.in, "stop")
	must(err)
	g.expect("COPY-STOP")
	must(g.vm.Wait())
	root, err := exec.Command("debugfs", "-R", "cat /live-sequence", g.paths[0]).Output()
	must(err)
	if string(root) != strings.Join(g.acks, "\n")+"\n" {
		log.Fatalf("root lost writes: %q", root)
	}
	for _, path := range g.paths[1:3] {
		f, err := os.Open(path)
		must(err)
		for i, marker := range g.acks {
			buf := make([]byte, len(marker)+1)
			_, err := f.ReadAt(buf, int64(i+1)*4096)
			must(err)
			if string(buf) != marker+"\n" {
				log.Fatalf("%s lost %s", path, marker)
			}
		}
		must(f.Close())
	}
}

// Between ACKs the guest waits for the next transaction. Clone the Btrfs
// files and snapshot the live Thin LV. The fourth disk is detached throughout.
func (g *copyGuest) sources(q vmrunner.HARequest, final bool) ([]*os.File, func()) {
	var src []*os.File
	for i, path := range g.paths {
		if !final && i == 2 {
			tag := "copy." + q.Set.RequestID
			cmd := exec.Command("lvcreate", "-y", "-s", "-pr", "-ay", "-K", "-n", "copy-cut", "--addtag", tag, path)
			cmd.Stderr = os.Stderr
			must(cmd.Run())
			path = "/dev/vg/copy-cut"
			id, err := exec.Command("lvs", "--noheadings", "-o", "lv_uuid", path).Output()
			must(err)
			must(os.WriteFile(copyReceipt, id, 0600))
			unix.Sync()
		}
		f, err := os.Open(path)
		must(err)
		if !final && i < 2 {
			clone, err := os.CreateTemp("/disk", "copy-*")
			must(err)
			must(os.Remove(clone.Name()))
			must(unix.IoctlFileClone(int(clone.Fd()), int(f.Fd())))
			must(f.Close())
			f = clone
		}
		src = append(src, f)
	}
	return src, func() {
		for _, f := range src {
			must(f.Close())
		}
	}
}

const copyReceipt = "/disk/copy-cut.uuid"

func cleanCut(q vmrunner.HARequest) error {
	id, err := os.ReadFile(copyReceipt)
	if os.IsNotExist(err) {
		return nil
	}
	must(err)
	uuid := strings.TrimSpace(string(id))
	if !regexp.MustCompile(`^[a-zA-Z0-9]{6}(-[a-zA-Z0-9]{4}){5}-[a-zA-Z0-9]{6}$`).MatchString(uuid) {
		log.Fatal("invalid snapshot UUID")
	}
	selection := "vg_name=vg && lv_name=copy-cut && lv_uuid=" + uuid +
		" && origin=srv-" + q.Disks[2].Block.Token + " && lv_tags=copy." + q.Set.RequestID + " && lv_device_open=0 && lv_descendants=[]"
	cmd := exec.Command("lvremove", "-y", "--select", selection)
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return err
	}
	if _, err := os.Stat("/dev/vg/copy-cut"); !os.IsNotExist(err) {
		return errors.New("snapshot survived cleanup")
	}
	return os.Remove(copyReceipt)
}

func rejectWrongCut(q vmrunner.HARequest) {
	id, err := os.ReadFile(copyReceipt)
	must(err)
	wrong := []byte("000000-0000-0000-0000-0000-0000-000000")
	must(os.WriteFile(copyReceipt, wrong, 0600))
	if cleanCut(q) == nil {
		log.Fatal("accepted unrelated snapshot UUID")
	}
	actual, err := exec.Command("lvs", "--noheadings", "-o", "lv_uuid", "/dev/vg/copy-cut").Output()
	must(err)
	if string(actual) != string(id) {
		log.Fatal("snapshot changed on refused cleanup")
	}
	must(os.WriteFile(copyReceipt, id, 0600))
}

// Inherit pins only. Stop at the first actual write, not a timer or a read.
func copyWorker() {
	var sizes []int64
	must(json.Unmarshal([]byte(os.Args[3]), &sizes))
	var src []io.Reader
	var dst []*os.File
	for i, size := range sizes {
		src = append(src, io.NewSectionReader(os.NewFile(uintptr(3+i), "source"), 0, size))
		dst = append(dst, os.NewFile(uintptr(3+len(sizes)+i), "target"))
	}
	written, err := hacopy.Round(io.MultiReader(src...), dst, sizes, func() {
		fmt.Println("writing")
		_, err := io.ReadFull(os.Stdin, make([]byte, 1))
		must(err)
	})
	must(err)
	fmt.Println(written)
}

func copyDigest(f *os.File, size int64) string {
	h := sha256.New()
	_, err := io.CopyN(h, io.NewSectionReader(f, 0, size), size)
	must(err)
	return fmt.Sprintf("%x", h.Sum(nil))
}

func (g *copyGuest) round(p *vmrunner.InitPilot, q vmrunner.HARequest, phase string) string {
	start := time.Now()
	final := phase == "final"
	if final {
		if len(g.acks) != 7 {
			log.Fatalf("expected seven guest acknowledgements, got %d", len(g.acks))
		}
		g.stop()
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	killed := errors.New("copy killed")
	var written int64
	result, err := p.PreCopy(ctx, final, func(dst []*os.File) error {
		src, release := g.sources(q, final)
		defer release()
		// Read the idle origins independently of the worker's snapshot FDs.
		// The next ACK must not appear on any target until the next round.
		var want []string
		if !final && phase != "kill" {
			for i, path := range g.paths {
				f, err := os.Open(path)
				must(err)
				want = append(want, copyDigest(f, q.Set.Sizes[i]))
				must(f.Close())
			}
		}
		sizes, err := json.Marshal(q.Set.Sizes)
		must(err)
		cmd := exec.CommandContext(ctx, "/ha-runner", "a", "precopy", string(sizes))
		cmd.ExtraFiles = append(src, dst...)
		cmd.Stderr = os.Stderr
		in, err := cmd.StdinPipe()
		must(err)
		out, err := cmd.StdoutPipe()
		must(err)
		must(cmd.Start())
		r := bufio.NewReader(out)
		line, err := r.ReadString('\n')
		must(err)
		if line != "writing\n" {
			log.Fatal("no changed block: ", line)
		}
		if !final {
			g.write()
		}
		if phase == "kill" {
			must(cmd.Process.Kill())
			if cmd.Wait() == nil || cmd.ProcessState.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
				log.Fatal("copy worker survived")
			}
			return killed
		}
		_, err = in.Write([]byte{1})
		must(err)
		_, err = fmt.Fscan(r, &written)
		must(err)
		must(cmd.Wait())
		for i, digest := range want {
			if copyDigest(dst[i], q.Set.Sizes[i]) != digest {
				log.Fatalf("%s: disk %d differs from pre-write source", phase, i)
			}
		}
		return nil
	})
	if err == killed {
		g.write()
		if _, err := p.Copy(ctx); err == nil {
			log.Fatal("copy replay succeeded")
		}
		return "killed"
	}
	must(err)
	must(cleanCut(q))
	if written <= 0 || phase != "first" && written >= 56<<20 {
		log.Fatal("unexpected copy size ", written)
	}
	fmt.Printf("HA-PRECOPY %s bytes=%d elapsed=%s acks=%d\n", phase, written, time.Since(start), len(g.acks))
	return result
}
