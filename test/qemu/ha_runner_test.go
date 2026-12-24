//go:build srv_qemu_ha_runner && linux

package main

import "testing"

func TestDRBDResizeLog(t *testing.T) {
	for line, bad := range map[string]bool{
		"drbd0: detected capacity change from 0 to 163840":                       false,
		"6,158,5362712,-;drbd1: detected capacity change from 0 to 32768\n":      false,
		"drbd1: detected capacity change from 0 to 73648":                        true,
		"drbd1: detected capacity change from 32768 to 73648":                    true,
		"drbd1: detected capacity change from 73648 to 32768":                    true,
		"drbd pilot/1 drbd1 witness: Peer sets u_size to 0 sectors (old: 32768)": true,
		"drbd pilot/1 drbd1: New u_size 0 sectors":                               true,
		"drbd pilot/1 drbd1: New u_size 32768 sectors":                           false,
		"drbd pilot/1 drbd1 a: Resync of new storage after online grow":          true,
		"vda: detected capacity change from 0 to 73648":                          false,
	} {
		if unexpectedResize(line, []int{1, 0}, []int64{16 << 20, 80 << 20}) != bad {
			t.Errorf("wrong resize classification: %s", line)
		}
	}
}
