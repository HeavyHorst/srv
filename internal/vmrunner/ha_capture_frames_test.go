package vmrunner

import (
	"bytes"
	"encoding/json"
	"io"
	"math"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"srv/internal/diskhash"
)

type haFrameRecorder struct{ *httptest.ResponseRecorder }

func (haFrameRecorder) SetWriteDeadline(time.Time) error { return nil }

func TestHACaptureDeltaFrames(t *testing.T) {
	const block = diskhash.BlockSize
	at := time.Now().UTC()
	b := HALiveBackup{Binding: haCopyFixture(), ManifestID: uuid.NewString(), Delta: &HADeltaRequest{
		Parent: uuid.NewString(), IndexHashes: []string{strings.Repeat("a", 64), strings.Repeat("b", 64)},
		FullReadAt: []int64{at.Unix(), at.Unix()},
	}}
	payload := strings.Repeat("\n", 512)
	pins := []pinnedSnapshot{
		{file: haTestPin{strings.NewReader(strings.Repeat("x", block) + payload + "metadata")}},
		{file: haTestPin{strings.NewReader("")}}, // Empty delta must never read this pin.
	}
	plans := []haDiskPlan{{"delta", []backupRange{{block, 512}}}, {"delta", nil}}
	w := haFrameRecorder{httptest.NewRecorder()}
	if err := sendHADisks(t.Context(), w, haCut{Step: "streaming", Captured: at}, pins, "fast", b, plans); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Body.ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	w.Body.WriteString("released\n")
	var started, writes int
	err := ReadHADisks(w.Body, b, at, func(i int, mode string) error {
		if i != started || mode != "delta" {
			t.Fatalf("unexpected disk %d %q", i, mode)
		}
		started++
		return nil
	}, func(i int, offset, length int64, src io.Reader) error {
		writes++
		got, err := io.ReadAll(src)
		if i != 0 || offset != block || length != 512 || string(got) != payload {
			t.Fatal(i, offset, length, len(got))
		}
		return err
	})
	if err != nil || started != 2 || writes != 1 || w.Body.String() != "released\n" {
		t.Fatal(err, started, writes, w.Body.Len())
	}
	journal, err := json.Marshal(haBackupIntent{HALiveBackup: b})
	if err != nil || bytes.Contains(journal, []byte(b.Delta.Parent)) || bytes.Contains(journal, []byte("Delta")) {
		t.Fatal("delta offer leaked into backup intent", err)
	}
}

func TestHACaptureRejectsBadFrames(t *testing.T) {
	at := time.Now().UTC()
	q := haCopyFixture()
	q.Disks, q.Set.Sizes = q.Disks[:1], q.Set.Sizes[:1]
	const size = diskhash.BlockSize + 512
	b := HALiveBackup{Binding: q, ManifestID: uuid.NewString(), Delta: &HADeltaRequest{
		Parent: uuid.NewString(), IndexHashes: []string{strings.Repeat("a", 64)}, FullReadAt: []int64{at.Unix()},
	}}
	header, err := haDiskHeader(b, 0, "delta", at)
	if err != nil {
		t.Fatal(err)
	}
	frame := func(off, n int64) string { return string(haRangeFrame(backupRange{off, n})) }
	end := frame(size, 0)
	last := frame(diskhash.BlockSize, 512) + strings.Repeat("x", 512)
	for name, body := range map[string]string{
		"missing-end": last, "short": last[:len(last)-1] + end, "extra": last + " " + end,
		"overlap": last + last + end, "negative": frame(0, -1) + end, "zero": frame(0, 0) + end,
		"unaligned-offset": frame(512, size-512) + end, "unaligned-length": frame(0, 512) + end,
		"overflow": frame(diskhash.BlockSize, math.MaxInt64) + end, "outside": frame(size, 1) + end,
		"unread": last + end, "mode": end, "id": end, "size": end, "parent": end, "expired": end,
		"full": end, "base": last + end,
	} {
		t.Run(name, func(t *testing.T) {
			h, cut := bytes.Clone(header), at
			switch name {
			case "mode":
				h[0] = 255
			case "size":
				h[8]++
			case "id":
				h[9]++
			case "parent":
				h[len(h)-1]++
			case "expired":
				cut = cut.Add(168 * time.Hour)
			case "full", "base":
				h, _ = haDiskHeader(b, 0, name, at)
			}
			src := &haFrameReader{body: strings.NewReader(string(h) + body), backup: b, at: cut}
			err := ReadHADisks(src, b, cut, func(int, string) error { return nil }, func(_ int, _, _ int64, r io.Reader) error {
				if name == "unread" {
					return nil
				}
				_, err := io.Copy(io.Discard, r)
				return err
			})
			if err == nil || src.complete {
				t.Fatal("invalid disk accepted")
			}
		})
	}
}
