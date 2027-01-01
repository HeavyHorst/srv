package vmrunner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestPoolHandoffAliasChange(t *testing.T) {
	for node, step := range []string{"owned", "standby"} {
		t.Run(step, func(t *testing.T) {
			d := testDRBD(t, node)
			d.h.Data[node].Name, d.h.Data[node].Pool = "alpha", "ha"
			d.set.Topology, d.set.Sizes = d.h.Digest(), d.set.Sizes[:1]
			s := NewServer(nil, ServerConfig{HA: d.h, HAHost: "alpha", JailerBaseDir: t.TempDir()})
			path := filepath.Join(s.haRoot(), d.set.ResourceID)
			if err := os.MkdirAll(path, 0700); err != nil {
				t.Fatal(err)
			}
			token := "ha-" + d.set.ResourceID + "-0"
			lv := haLV{Path: "/dev/vg/srv-" + token, UUID: d.lvs[0].UUID, Size: 84 << 20}
			// After handoff only the legacy path, UUID and size remain.
			r := haRecord{Request: HARequest{Set: d.set}, Step: step, LVs: []haLV{lv}}
			if err := r.write(path); err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			installAdmissionLVM(t, dir, 4<<20, 0, 512, "")
			script := fmt.Sprintf(`#!/bin/sh
case "$*" in
*lv_descendants*)
echo '%[1]s:3:old:%[2]s::536870912:twi-aotz--:::'
echo '%[1]s:3:new:%[3]s::536870912:twi-aotz--:::'
echo '%[1]s:3:srv-%[4]s:%[5]s:old:88080384:Vwi-a-tz--::srv.%[4]s,srv.request.%[6]s:';;
*vg/old*) echo '%[1]s:%[2]s:Meta01-0000-1111-2222-3333-4444-555555:old:twi-aotz--:0:0:65536:536870912:67108864';;
*) echo '%[1]s:%[3]s:Meta02-0000-1111-2222-3333-4444-555555:new:twi-aotz--:0:0:65536:536870912:67108864';;
esac
`, captureVG, captureID, d.lvs[1].UUID, token, lv.UUID, d.set.RequestID)
			if err := os.WriteFile(filepath.Join(dir, "lvs"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			p := blockPolicy{Pools: map[string]string{"ha": "vg/old", "local": "vg/old", "other": "vg/new"}}
			ctx := withPoolPolicy(context.WithValue(t.Context(), poolServerKey{}, s), p)
			check := func(target string, size int64, review bool) {
				t.Helper()
				err := admitVirtualSpace(ctx, dir, target, size)
				if review && !errors.Is(err, errPoolReview) || !review && err != nil {
					t.Errorf("ha=%s target=%s want review=%v: %v", p.Pools["ha"], target, review, err)
				}
			}
			check("vg/old", 4<<20, false)
			check("vg/new", 1<<30, false)
			p.Pools["ha"] = "vg/new"
			check("vg/old", 1<<30, true)
			check("vg/new", 4<<20, true)
		})
	}
}
