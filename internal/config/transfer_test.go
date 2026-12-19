package config

import (
	"testing"

	"srv/internal/transfer"
)

func TestTransferNetworkRates(t *testing.T) {
	for _, tc := range []struct {
		name, send, receive   string
		wantSend, wantReceive int64
		invalid               bool
	}{
		{"unlimited", "", "", 0, 0, false},
		{"asymmetric", "3MiB/s", "512KiB/s", 3 << 20, 512 << 10, false},
		{"receive only", "", "7B/s", 0, 7, false},
		{"missing unit", "500/s", "", 0, 0, true},
		{"bits", "", "10Mb/s", 0, 0, true},
		{"zero", "0B/s", "", 0, 0, true},
		{"overflow", "", "8388608TiB/s", 0, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetFlagsForTest(t, []string{"srv.test"})
			t.Setenv("SRV_TRANSFER_NETWORK_SEND", tc.send)
			t.Setenv("SRV_TRANSFER_NETWORK_RECEIVE", tc.receive)
			cfg, err := Load()
			if (err != nil) != tc.invalid || cfg.Transfers.Rates[transfer.Send] != tc.wantSend || cfg.Transfers.Rates[transfer.Receive] != tc.wantReceive {
				t.Fatalf("limits=%v err=%v", cfg.Transfers, err)
			}
		})
	}
}
