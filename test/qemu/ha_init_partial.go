//go:build srv_qemu_ha_runner && linux

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"os"

	"srv/internal/diskhash"
	"srv/internal/transfer"
	"srv/internal/vmrunner"
)

func partialInitCopy(ctx context.Context, p *vmrunner.InitPilot, q vmrunner.HARequest) {
	copyCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	// Stop at the next write grant after one complete block. Buffered DRBD
	// writes need not show up in device counters until the final sync.
	granted := 0
	copyCtx = transfer.WithGrant(copyCtx, func(_ context.Context, r transfer.Request) error {
		if r.Direction == transfer.Write {
			if granted >= diskhash.BlockSize {
				cancel()
				return context.Canceled
			}
			granted += r.Bytes
		}
		return nil
	}, "pilot-partial")
	digest, err := p.Copy(copyCtx)
	if !errors.Is(err, context.Canceled) || digest != "" {
		log.Fatalf("partial copy: digest=%q err=%v", digest, err)
	}

	// checkImages(create) fills the dense root with ones and the last disk
	// with a different nonzero byte. Both destinations started blank.
	minors := q.Set.Nodes[q.Set.Source].Minors
	for _, i := range []int{0, len(minors) - 1} {
		got, err := os.ReadFile(fmt.Sprintf("/dev/drbd%d", minors[i]))
		must(err)
		want := make([]byte, q.Set.Sizes[i])
		if i == 0 {
			copy(want, bytes.Repeat([]byte{1}, diskhash.BlockSize))
		}
		if !bytes.Equal(got, want) {
			log.Fatalf("partial copy: unexpected contents on drbd%d", minors[i])
		}
	}
	if digest, err := p.Copy(ctx); err == nil || err.Error() != "pilot not synchronized" || digest != "" {
		log.Fatalf("unexpected copy replay: digest=%q err=%v", digest, err)
	}
}
