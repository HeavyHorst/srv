//go:build linux

package vmrunner

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"srv/internal/offsite"
)

type pilotReader struct {
	*os.File
	first *time.Time
	read  int64
	last  time.Time
}

func (r *pilotReader) ReadAt(b []byte, off int64) (int, error) {
	if r.first.IsZero() {
		fmt.Println("FIRST-READ")
		*r.first = time.Now()
	}
	n, err := r.File.ReadAt(b, off)
	if n > 0 {
		r.read += int64(n)
		r.last = time.Now()
	}
	return n, err
}

// Only the disposable snapshot pilot supplies this layout. Compare the same
// frozen cut through two independent stores with identical capture histories.
func TestQEMUHAThinDelta(t *testing.T) {
	cmd, _ := os.ReadFile("/proc/cmdline")
	if !strings.Contains(string(cmd), "srv.mode=quorum-a") || os.Getenv("CASE") == "" {
		t.Skip("requires the DRBD delta pilot")
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for dev, name := range map[string]string{"vda": "pv", "vdb": "store"} {
		serial, err := os.ReadFile("/sys/block/" + dev + "/serial")
		must(err)
		if strings.TrimSpace(string(serial)) != "srv-test-"+name {
			t.Fatal(dev)
		}
	}
	ctx := t.Context()
	label := os.Getenv("CASE")
	const series = "7dc9826a-4c55-42be-aab7-eadd36786672"
	ids := []string{"rootfs", "volume-db", "volume-archive"}
	var sizes [3]int64
	var snaps [3]*os.File
	var pool thinPool
	modes := []string{"full"}
	if os.Getenv("KIND") != "thick" {
		var err error
		pool, err = (blockClaim{Target: "vg/pool"}).readBackupPool(ctx)
		must(err)
		modes = append(modes, "delta")
	}
	for i := range ids {
		dev := strconv.Itoa(i)
		sectors, err := os.ReadFile("/sys/block/drbd" + dev + "/size")
		must(err)
		n, err := strconv.ParseInt(strings.TrimSpace(string(sectors)), 10, 64)
		must(err)
		sizes[i] = n * 512
		snaps[i], err = os.Open("/dev/vg/s" + dev)
		must(err)
		defer snaps[i].Close()
	}
	// srv exposes only the requested guest range, excluding DRBD padding.
	if data, err := os.ReadFile("/delta-gib"); err == nil {
		gib, err := strconv.ParseInt(string(data), 10, 64)
		must(err)
		if gib<<30 > sizes[2] || sizes[2]-gib<<30 >= 64<<20 {
			t.Fatal("unexpected archive geometry", sizes)
		}
		sizes[2] = gib << 30
	}
	if label == "metadata" || label == "padding" {
		var refs [2]backupRef
		origin := "vg/s2"
		if label == "padding" {
			origin = "vg/padded"
		}
		for i, name := range []string{origin, "vg/meta"} {
			out, err := blockCommand(ctx, "lvs", "--noheadings", "--units", "b", "--nosuffix", "-o", "thin_id,lv_size", name)
			must(err)
			_, err = fmt.Sscan(out, &refs[i].ThinID, &refs[i].Size)
			must(err)
		}
		ranges, ok, err := pool.delta(ctx, "/run", refs[0], refs[1], &backupProbe{})
		must(err)
		if label == "padding" {
			if !ok || len(ranges) != 1 || ranges[0].Offset != 32<<20 || len(offsiteRanges(ranges, sizes[2])) != 0 {
				t.Fatal("expected only non-guest changes", ranges)
			}
			fmt.Println("PADDING", ranges)
			return
		}
		if !ok || len(ranges) != 1 || ranges[0].Offset >= sizes[2] || ranges[0].Offset+ranges[0].Length <= sizes[2] {
			t.Fatalf("expected one chunk straddling DRBD metadata: %v", ranges)
		}
		// Only a prefix of that chunk belongs to the guest. A conservative
		// re-read is necessary even though cmp proved the prefix unchanged.
		guest := offsiteRanges(ranges, sizes[2])
		if len(guest) != 1 || guest[0].Offset+guest[0].Length != sizes[2] {
			t.Fatal(guest)
		}
		fmt.Println("METADATA", guest)
		return
	}
	meta := json.RawMessage(fmt.Sprintf(`{"instance":{"name":"bench","id":"%s","rootfs_size_bytes":%d},"volumes":[{"id":"db","size_bytes":%d},{"id":"archive","size_bytes":%d}]}`, series, sizes[0], sizes[1], sizes[2]))
	var uploaded [3]int64
	if label == "write" || label == "discard" {
		buf := make([]byte, 4<<20)
		_, err := snaps[2].ReadAt(buf, 4<<20)
		must(err)
		if label == "write" {
			clear(buf[1<<20 : 2<<20])
			must(os.WriteFile("/run/expected-discard", buf, 0600))
		} else {
			want, err := os.ReadFile("/run/expected-discard")
			must(err)
			if !bytes.Equal(buf, want) {
				t.Fatal("discard or neighbor mismatch")
			}
		}
	}
	metaIO := func() (int64, int64) {
		if os.Getenv("META_STAT") == "" {
			return 0, 0
		}
		stat, err := os.ReadFile(os.Getenv("META_STAT"))
		must(err)
		fields := strings.Fields(string(stat))
		read, err := strconv.ParseInt(fields[2], 10, 64)
		must(err)
		written, err := strconv.ParseInt(fields[6], 10, 64)
		must(err)
		return read * 512, written * 512
	}
	for _, mode := range modes {
		cfg := offsite.Config{Directory: "/bench/" + mode}
		s, err := offsite.Open(cfg)
		must(err)
		cfg.StoreID, err = s.Initialize(ctx)
		must(err)
		s, err = offsite.Open(cfg)
		must(err)
		chunkBytes := func() int64 {
			files, err := filepath.Glob(cfg.Directory + "/chunks/*/*")
			must(err)
			var total int64
			for _, file := range files {
				st, err := os.Stat(file)
				must(err)
				total += st.Size()
			}
			return total
		}
		prev := chunkBytes()
		var sources [3]pilotReader
		var read, stream, added [3]int64
		fmt.Println("CAPTURE", mode)
		mr, mw := metaIO()
		start := time.Now()
		var first, last time.Time
		info, err := s.CreateSeries(ctx, "bench", offsite.CreateOptions{SeriesID: series, Incremental: mode == "delta"}, func(save offsite.SaveDisk, writer *offsite.DeltaWriter) (json.RawMessage, error) {
			for i, id := range ids {
				size := sizes[i]
				incremental := label != "base"
				// Begin publishes the previous disk's pending directory chunks.
				if writer != nil {
					if err := writer.Begin(id, size, incremental); err != nil {
						return nil, err
					}
				}
				if i > 0 {
					n := chunkBytes()
					added[i-1] = n - prev
					prev = n
				}
				sources[i].File = snaps[i]
				sources[i].first = &first
				if writer == nil {
					err := save(id, size, func(_ context.Context, w io.Writer) error {
						n, err := io.CopyN(w, io.NewSectionReader(&sources[i], 0, size), size)
						stream[i] = n
						return err
					})
					if err != nil {
						return nil, err
					}
					continue
				}
				ranges := []backupRange{{Offset: 0, Length: size}}
				if incremental {
					var err error
					before := time.Now()
					ranges, err = pilotRanges(ctx, pool, i, size)
					fmt.Println("COMPARE-US", id, time.Since(before).Microseconds())
					if err != nil {
						return nil, err
					}
				}
				for _, r := range ranges {
					src := io.NewSectionReader(&sources[i], r.Offset, r.Length)
					if err := writer.Write(id, r.Offset, r.Length, src); err != nil {
						return nil, err
					}
					n, err := src.Seek(0, io.SeekCurrent)
					if err != nil || n != r.Length {
						return nil, fmt.Errorf("incomplete range: %d/%d", n, r.Length)
					}
					stream[i] += n
				}
			}
			return meta, nil
		})
		must(err)
		end := time.Now()
		fmt.Println("COMMITTED")
		r, w := metaIO()
		fmt.Println("META-IO", r-mr, w-mw)
		added[2] = chunkBytes() - prev
		for i, source := range sources {
			read[i] = source.read
			if source.last.After(last) {
				last = source.last
			}
		}
		fmt.Printf("PILOT %s %s ms=%d read_us=%d after_data_us=%d logical=%v read=%v stream=%v uploaded=%v\n", label, mode, end.Sub(start).Milliseconds(), last.Sub(first).Microseconds(), end.Sub(last).Microseconds(), sizes, read, stream, added)
		if last.IsZero() || info.UploadedBytes != added[0]+added[1]+added[2] {
			t.Fatal("missing stream or upload mismatch")
		}
		if stream != read || info.SourceBytes != read[0]+read[1]+read[2] {
			t.Fatal("stream byte mismatch")
		}
		for _, id := range ids {
			st, err := os.Stat(filepath.Join(cfg.Directory, "indexes", info.ID, id+".caibx"))
			must(err)
			fmt.Println("INDEX-PUT", id, st.Size())
		}
		if mode == "full" {
			if read != sizes {
				t.Fatal("incomplete full read", read)
			}
			uploaded = added
		} else if added != uploaded {
			t.Fatal("different new chunk payloads")
		}
		// Crossing into a new activity-log extent at 4 MiB also changes
		// the 64 KiB chunk shared with DRBD's internal metadata.
		tail := sizes[2] % (4 << 20)
		want := map[string]int64{"base": sizes[2], "empty": 0, "write": 4<<20 + tail, "discard": 4 << 20, "tail": tail,
			"bulk": 256 << 20, "scatter": 32 << 20, "overwrite": sizes[2]}
		if expected, ok := want[label]; !ok || mode == "delta" && expected != read[2] {
			t.Fatalf("unexpected archive read: %d, want %d", read[2], expected)
		}
		must(s.Restore(ctx, info.ID, func(_ json.RawMessage, extract func(string, int64, io.Writer) error) error {
			for i, id := range ids {
				if i == 2 || mode != modes[len(modes)-1] {
					// Compare the detached image without staging another multi-GiB file.
					cmp := &pilotCompare{snapshot: snaps[i], buf: make([]byte, 1<<20)}
					if err := extract(id, sizes[i], cmp); err != nil {
						return err
					}
					if cmp.offset != sizes[i] {
						return fmt.Errorf("short restore of %s", id)
					}
					continue
				}
				file := fmt.Sprintf("/bench/copy%d", i)
				f, err := os.OpenFile(file, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
				if err != nil {
					return err
				}
				err = extract(id, sizes[i], f)
				if e := f.Close(); err != nil || e != nil {
					return fmt.Errorf("restore %s: %v %v", id, err, e)
				}
				if _, err := blockCommand(ctx, "cmp", "-n", strconv.FormatInt(sizes[i], 10), file, fmt.Sprintf("/dev/vg/s%d", i)); err != nil {
					return err
				}
			}
			return nil
		}))
	}
}

type pilotCompare struct {
	snapshot *os.File
	buf      []byte
	offset   int64
}

func (c *pilotCompare) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		buf := c.buf[:min(len(p), len(c.buf))]
		if _, err := c.snapshot.ReadAt(buf, c.offset); err != nil {
			return n - len(p), err
		}
		if !bytes.Equal(buf, p[:len(buf)]) {
			return n - len(p), fmt.Errorf("%s restore mismatch at %d", c.snapshot.Name(), c.offset)
		}
		c.offset += int64(len(buf))
		p = p[len(buf):]
	}
	return n, nil
}

func pilotRanges(ctx context.Context, pool thinPool, i int, size int64) ([]backupRange, error) {
	var refs [2]backupRef
	for j, prefix := range []string{"p", "s"} {
		out, err := blockCommand(ctx, "lvs", "--noheadings", "--units", "b", "--nosuffix", "--separator", ":", "-o", "thin_id,lv_size,lv_attr,origin,pool_lv", fmt.Sprintf("vg/%s%d", prefix, i))
		if err != nil {
			return nil, err
		}
		f := strings.Split(out, ":")
		if len(f) != 5 || len(f[2]) != 10 || f[2][:2] != "Vr" || f[2][4] != "-a"[j] || f[3] != fmt.Sprintf("d%d", i) || f[4] != "pool" {
			return nil, fmt.Errorf("snapshot identity: %s", out)
		}
		refs[j].ThinID, err = strconv.ParseInt(f[0], 10, 64)
		if err != nil {
			return nil, err
		}
		refs[j].Size, err = strconv.ParseInt(f[1], 10, 64)
		if err != nil || refs[j].Size <= size {
			return nil, fmt.Errorf("backing size: %s", out)
		}
	}
	if refs[0].Size != refs[1].Size || refs[0].ThinID == refs[1].ThinID {
		return nil, fmt.Errorf("invalid pair %v", refs)
	}
	ranges, ok, err := pool.delta(ctx, "/run", refs[0], refs[1], &backupProbe{})
	if err != nil || !ok {
		return nil, fmt.Errorf("thin_delta disk %d: %v", i, err)
	}
	if i == 2 {
		fmt.Println("ARCHIVE-RANGES", ranges)
	}
	return offsiteRanges(ranges, size), nil
}

func TestHAGuestRanges(t *testing.T) {
	const size = 8<<20 + 4096
	if got := offsiteRanges([]backupRange{{size, 65536}}, size); len(got) != 0 {
		t.Fatal(got)
	}
	for _, length := range []int64{65536, -65536} {
		if got := offsiteRanges([]backupRange{{8 << 20, length}}, size); len(got) != 1 || got[0] != (backupRange{8 << 20, 4096}) {
			t.Fatal(got)
		}
	}
	if got := offsiteRanges([]backupRange{{0, -65536}, {1 << 20, 65536}, {size, 65536}}, size); len(got) != 1 || got[0] != (backupRange{0, 4 << 20}) {
		t.Fatal(got)
	}
}
