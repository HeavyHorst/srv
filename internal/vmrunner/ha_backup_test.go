package vmrunner

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHABackupCommit(t *testing.T) {
	q := haCopyFixture()
	q.Generation = 2
	q.Set.Sizes[0], q.Disks[0].Block.SizeBytes = 512, 512
	for _, mode := range []string{"full", "probe", "short", "missing-proof", "extra"} {
		t.Run(mode, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var b haBackupRequest
				if r.URL.Path != haBackupEndpoint || json.NewDecoder(r.Body).Decode(&b) != nil || b.Binding.Generation != 2 || b.Probe != (mode == "probe") {
					t.Error("incorrect HA backup request")
					return
				}
				if !b.Probe {
					_, _ = io.WriteString(w, strings.Repeat("R", 512))
					if mode == "short" {
						return
					}
					_, _ = io.WriteString(w, strings.Repeat("D", 1024))
				}
				if mode == "missing-proof" {
					return
				}
				_, _ = io.WriteString(w, b.Nonce)
				if mode == "extra" {
					_, _ = io.WriteString(w, "x")
				}
			}))
			defer s.Close()
			c := &Client{httpClient: s.Client(), baseURL: s.URL}
			var consume func(io.Reader) error
			if mode != "probe" {
				consume = func(src io.Reader) error {
					_, err := io.CopyN(io.Discard, src, 1536)
					return err
				}
			}
			if err := c.BackupHA(t.Context(), q, consume); (err == nil) != (mode == "full" || mode == "probe") {
				t.Fatal(err)
			}
		})
	}
}
