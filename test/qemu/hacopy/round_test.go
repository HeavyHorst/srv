package hacopy

import (
	"bytes"
	"os"
	"testing"

	"srv/internal/diskhash"
)

func TestRound(t *testing.T) {
	// Neither a zeroed tail nor a new disk may share the preceding block.
	sizes := []int64{diskhash.BlockSize + 512, 1024}
	var dst []*os.File
	for _, size := range sizes {
		f, err := os.CreateTemp(t.TempDir(), "disk")
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if _, err := f.Write(bytes.Repeat([]byte{1}, int(size))); err != nil {
			t.Fatal(err)
		}
		dst = append(dst, f)
	}
	data := bytes.Repeat([]byte{1}, diskhash.BlockSize+1536)
	clear(data[diskhash.BlockSize : diskhash.BlockSize+512])
	data[len(data)-1] = 2
	for _, want := range []int64{1536, 0} {
		if n, err := Round(bytes.NewReader(data), dst, sizes, nil); err != nil || n != want {
			t.Fatalf("wrote %d, want %d: %v", n, want, err)
		}
	}
	data[0]++
	if _, err := Round(bytes.NewReader(data), dst, sizes, func() {
		if _, err := dst[0].WriteAt([]byte{3}, 0); err != nil {
			t.Fatal(err)
		}
	}); err == nil {
		t.Fatal("accepted corruption before readback")
	}
}
