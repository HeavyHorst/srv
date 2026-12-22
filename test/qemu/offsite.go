//go:build srv_qemu_offsite && linux

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"time"

	"srv/internal/offsite"
)

const (
	directory = "/disk/offsite"
	chunk     = 1 << 20
	first     = 2
	batch     = 128
	next      = 1 + batch + 9
)

func must(err error) {
	if err != nil {
		log.Fatal(err)
	}
}

func count(pattern string) int {
	paths, err := filepath.Glob(directory + "/" + pattern)
	must(err)
	return len(paths)
}

// Both images start with the same chunk. Leave the final chunk unwritten
// so Create cannot finish, even if the host is slow to kill QEMU.
func image(ctx context.Context, w io.Writer, n int, interrupt bool) error {
	for i := range n {
		if interrupt && i == n-1 {
			// The four upload workers can still be finishing their Put calls.
			// The four-byte rootfs occupies a separate desync chunk.
			for count("chunks/*/*") != 1+first+batch || count(".tmp-*") != 8 {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(10 * time.Millisecond):
				}
			}
			fmt.Printf("SRV-CUT upload %d new final, 8 temporary\n", batch)
			<-ctx.Done()
			return ctx.Err()
		}
		value := byte(i)
		if n == first && i == 1 {
			value = 255
		}
		if _, err := w.Write(bytes.Repeat([]byte{value}, chunk)); err != nil {
			return err
		}
	}
	return nil
}

func create(ctx context.Context, s *offsite.Store, n int, interrupt bool) string {
	info, err := s.Create(ctx, "vm", func(save offsite.SaveDisk) (json.RawMessage, error) {
		if err := save("rootfs", 4, func(_ context.Context, w io.Writer) error { _, err := io.WriteString(w, "root"); return err }); err != nil {
			return nil, err
		}
		meta := fmt.Sprintf(`{"instance":{"name":"vm","id":"01d5dbaf-90a3-43c5-a3c3-431590e772fd","rootfs_size_bytes":4},"volumes":[{"id":"db","size_bytes":%d}]}`, n*chunk)
		return json.RawMessage(meta), save("volume-db", int64(n*chunk), func(work context.Context, w io.Writer) error {
			return image(work, w, n, interrupt)
		})
	})
	must(err)
	return info.ID
}

func check(ctx context.Context, s *offsite.Store, expected map[string]int) {
	all, err := s.List(ctx, "")
	must(err)
	if len(all) != len(expected) {
		log.Fatalf("inventory %+v, expected %v", all, expected)
	}
	for _, info := range all {
		n, ok := expected[info.ID]
		if !ok {
			log.Fatalf("unexpected generation %s", info.ID)
		}
		got, want := sha256.New(), sha256.New()
		must(s.Restore(ctx, info.ID, func(_ json.RawMessage, read func(string, int64, io.Writer) error) error {
			if err := read("rootfs", 4, io.Discard); err != nil {
				return err
			}
			return read("volume-db", int64(n*chunk), got)
		}))
		must(image(ctx, want, n, false))
		if !bytes.Equal(got.Sum(nil), want.Sum(nil)) {
			log.Fatalf("restored image mismatch: %s", info.ID)
		}
	}
}

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), 160*time.Second)
	defer cancel()
	s, err := offsite.Open(offsite.Config{Directory: directory})
	must(err)
	original := os.Args[2]
	switch os.Args[1] {
	case "create":
		fmt.Println("SRV-CUT created", create(ctx, s, first, false))
		<-ctx.Done()
	case "upload":
		check(ctx, s, map[string]int{original: first})
		create(ctx, s, next, true)
	case "retry":
		check(ctx, s, map[string]int{original: first})
		fmt.Printf("recovered %d final, %d temporary chunks\n", count("chunks/*/*"), count(".tmp-*"))
		id := create(ctx, s, next, false)
		check(ctx, s, map[string]int{original: first, id: next})
		fmt.Println("SRV-PASS offsite", original, id)
		return
	}
	log.Fatal("expected VM crash")
}
