//go:build ignore

// Full backup and restore for the disposable DRBD snapshot benchmark only.
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"strings"

	"srv/internal/offsite"
)

const (
	directory = "/bench/store"
	proof     = "/bench/receipt"
	instance  = "7dc9826a-4c55-42be-aab7-eadd36786672"
)

var disks = [...]string{"rootfs", "volume-db", "volume-archive"}

type receipt struct {
	ID     string
	Size   [3]int64
	SHA256 [3]string
}

type progress struct {
	phase, disk string
	bytes       int64
}

func (p *progress) Write(b []byte) (int, error) {
	const step = 128 << 20
	before := p.bytes
	p.bytes += int64(len(b))
	if before/step != p.bytes/step {
		fmt.Printf("STORE %s %s %d MiB\n", p.phase, p.disk, p.bytes>>20)
	}
	return len(b), nil
}

func save(prefix string, sectors []string) error {
	var r receipt
	for i, arg := range sectors {
		n, err := strconv.ParseUint(arg, 10, 54)
		if err != nil || n == 0 {
			return fmt.Errorf("invalid sector count %q", arg)
		}
		r.Size[i] = int64(n) * 512
	}
	// Never reuse chunks or a receipt from a previous run.
	if err := os.Mkdir(directory, 0700); err != nil {
		return err
	}
	s, err := offsite.Open(offsite.Config{Directory: directory})
	if err != nil {
		return err
	}
	info, err := s.CreateFullSeries(context.Background(), "bench", "", offsite.CreateOptions{}, func(_ offsite.Info, put offsite.SaveDisk) (json.RawMessage, error) {
		for i, id := range disks {
			h := sha256.New()
			err := put(id, r.Size[i], func(_ context.Context, w io.Writer) error {
				f, err := os.Open(prefix + strconv.Itoa(i))
				if err != nil {
					return err
				}
				defer f.Close()
				// A thin snapshot may include padding beyond the DRBD device.
				_, err = io.CopyN(io.MultiWriter(w, h, &progress{phase: "save", disk: id}), f, r.Size[i])
				return err
			})
			if err != nil {
				return nil, err
			}
			r.SHA256[i] = fmt.Sprintf("%x", h.Sum(nil))
		}
		return json.RawMessage(fmt.Sprintf(`{"instance":{"name":"bench","id":"%s","rootfs_size_bytes":%d},"volumes":[{"id":"db","size_bytes":%d},{"id":"archive","size_bytes":%d}]}`, instance, r.Size[0], r.Size[1], r.Size[2])), nil
	})
	if err != nil {
		return err
	}
	r.ID = info.ID
	f, err := os.OpenFile(proof, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	return errors.Join(json.NewEncoder(f).Encode(r), f.Sync(), f.Close())
}

// Reconstruct the last write to each block from the RAW prefix. The driver
// checks the ordered token digest against its independent external ACK log.
func verifyLoad(src io.Reader, journalBytes int64, mib int) error {
	journal := bufio.NewReaderSize(io.LimitReader(src, journalBytes), 128<<10)
	latest := make(map[uint64][16]byte)
	acks := sha256.New()
	var record [512]byte
	for seq := uint64(1); seq <= uint64(journalBytes)/512; seq++ {
		if _, err := io.ReadFull(journal, record[:]); err != nil {
			return err
		}
		if record == [512]byte{} {
			// The control boot checks the entire unused suffix and record CRCs.
			if _, err := io.Copy(io.Discard, journal); err != nil {
				return err
			}
			break
		}
		var token [16]byte
		if _, err := hex.Decode(token[:], record[8:40]); err != nil || binary.LittleEndian.Uint64(record[:]) != seq {
			return fmt.Errorf("invalid RAW record %d", seq)
		}
		acks.Write(record[8:40])
		latest[binary.LittleEndian.Uint64(token[:])%(uint64(mib)*256)] = token
	}
	fill := rand.NewChaCha8([32]byte{1})
	want, got := make([]byte, 1<<20), make([]byte, 1<<20)
	for i := range mib {
		if _, err := io.ReadFull(src, got); err != nil {
			return err
		}
		if _, err := io.ReadFull(fill, want); err != nil {
			return err
		}
		for j := range 256 {
			if token, ok := latest[uint64(i*256+j)]; ok {
				var seed [32]byte
				copy(seed[:], token[:])
				if _, err := io.ReadFull(rand.NewChaCha8(seed), want[j*4096:(j+1)*4096]); err != nil {
					return err
				}
			}
		}
		if !bytes.Equal(got, want) {
			return fmt.Errorf("restored load mismatch at MiB %d", i)
		}
	}
	fmt.Printf("STORE-ACKS %x\n", acks.Sum(nil))
	return nil
}

func restoreDisk(i int, r receipt, read func(string, int64, io.Writer) error) error {
	id := disks[i]
	f, err := os.OpenFile("/bench/copy"+strconv.Itoa(i), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := read(id, r.Size[i], io.MultiWriter(f, &progress{phase: "restore", disk: id})); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	h := sha256.New()
	p := &progress{phase: "verify", disk: id}
	check := io.MultiWriter(h, p)
	src := io.TeeReader(f, check)
	switch id {
	case "volume-db":
		data, err := os.ReadFile("/load-mib")
		if err != nil {
			return err
		}
		mib, err := strconv.Atoi(string(data))
		if err != nil || mib <= 0 {
			return fmt.Errorf("invalid load %q", data)
		}
		journal := int64(32 << 20)
		if _, err := os.Stat("/large"); err == nil {
			journal = 512 << 20
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := verifyLoad(src, journal, mib); err != nil {
			return err
		}
	case "volume-archive":
		var marker [8]byte
		if _, err := io.ReadFull(src, marker[:]); err != nil || string(marker[:]) != "ARCHIVE\n" {
			return fmt.Errorf("missing archive marker: %q", marker)
		}
	}
	if _, err := io.Copy(check, f); err != nil {
		return err
	}
	if p.bytes != r.Size[i] || fmt.Sprintf("%x", h.Sum(nil)) != r.SHA256[i] {
		return fmt.Errorf("%s: size or SHA256 mismatch", id)
	}
	return nil
}

// Purge leaves empty index and chunk directories. Refuse unexpected files.
func removeEmpty(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !e.IsDir() {
			return fmt.Errorf("unexpected object %s/%s", dir, e.Name())
		}
		if err := removeEmpty(dir + "/" + e.Name()); err != nil {
			return err
		}
	}
	return os.Remove(dir)
}

func restore() error {
	data, err := os.ReadFile(proof)
	if err != nil {
		return err
	}
	var r receipt
	if err := json.Unmarshal(data, &r); err != nil {
		return err
	}
	s, err := offsite.Open(offsite.Config{Directory: directory})
	if err != nil {
		return err
	}
	ctx := context.Background()
	all, err := s.List(ctx, "")
	if err != nil {
		return err
	}
	if len(all) != 1 || all[0].ID != r.ID || all[0].InstanceID != instance {
		return errors.New("expected only the recorded benchmark generation")
	}
	err = s.Restore(ctx, r.ID, func(_ json.RawMessage, read func(string, int64, io.Writer) error) error {
		for i := range disks {
			if err := restoreDisk(i, r, read); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	fmt.Println("STORE-VERIFIED")
	if _, err := s.Purge(ctx, instance, false); err != nil {
		return err
	}
	// Purge deliberately preserves the store's format marker.
	if err := os.Remove(directory + "/srv-store-v1"); err != nil {
		return err
	}
	if err := removeEmpty(directory); err != nil {
		return err
	}
	return os.Remove(proof)
}

func main() {
	cmdline, err := os.ReadFile("/proc/cmdline")
	if err != nil || !slices.Contains(strings.Fields(string(cmdline)), "srv.mode=quorum-a") {
		log.Fatal("snap-store requires srv.mode=quorum-a")
	}
	mounts, err := os.ReadFile("/proc/mounts")
	if err != nil || !strings.Contains(string(mounts), " /bench ext4 ") {
		log.Fatal("expected ext4 mounted at /bench")
	}
	args := os.Args[1:]
	saving := len(args) == 5 && args[0] == "save" && (args[1] == "live" || args[1] == "stopped")
	if !saving && !(len(args) == 1 && args[0] == "restore") {
		log.Fatal("usage: snap-store save live|stopped SECTORS0 SECTORS1 SECTORS2 | restore")
	}
	entries, err := os.ReadDir("/bench")
	if err != nil {
		log.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() == "lost+found" && e.IsDir() {
			continue
		}
		if !saving && (e.Name() == "store" && e.IsDir() || e.Name() == "receipt" && e.Type().IsRegular()) {
			continue
		}
		log.Fatalf("unexpected /bench/%s", e.Name())
	}
	if saving {
		prefix := "/dev/vg/s"
		if args[1] == "stopped" {
			prefix = "/dev/drbd"
		}
		if err := save(prefix, args[2:]); err != nil {
			log.Fatal(err)
		}
		fmt.Println("STORE-SAVED")
		return
	}
	if err := restore(); err != nil {
		log.Fatal(err)
	}
	fmt.Println("STORE-RESTORED")
}
