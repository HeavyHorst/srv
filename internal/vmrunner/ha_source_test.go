package vmrunner

import (
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestHASourceRuntime(t *testing.T) {
	for _, scenario := range []string{"never-started", "closed", "active", "busy", "socket", "fixed", "pooled", "jail"} {
		t.Run(scenario, func(t *testing.T) {
			s, _, root := newRunnerShutdownTestServer(t)
			q := resultRequest(receiptRequest(t))
			var path string
			switch scenario {
			case "active", "closed", "busy":
				unlock, err := s.lockName(q.Name)
				if err != nil {
					t.Fatal(err)
				}
				if scenario == "busy" {
					defer unlock()
				} else {
					r := startReceipt{StartResultRequest: q, State: "closed"}
					if scenario == "active" {
						r.State, r.Digest = "accepted", strings.Repeat("a", 64)
					}
					err := s.writeReceipt(r)
					unlock()
					if err != nil {
						t.Fatal(err)
					}
				}
			case "socket":
				receiptRuntime(t, s.config, q.Name)
			case "fixed":
				path = filepath.Join(root, firecrackerVMRootCgroupName, q.Name)
			case "pooled":
				path = filepath.Join(root, firecrackerPoolRootCgroupName, "pool", q.Name)
			case "jail":
				path = filepath.Join(s.config.JailerBaseDir, "firecracker", q.Name)
			}
			if path != "" {
				if err := os.MkdirAll(path, 0700); err != nil {
					t.Fatal(err)
				}
			}
			client := receiptHTTPClient(t, s.Handler())
			var last *StartResultRequest
			if scenario == "closed" || scenario == "active" {
				last = &q
			}
			err := client.VerifyHASource(t.Context(), q.Name, map[string]BlockVolume{}, last)
			if (err == nil) != (scenario == "never-started" || scenario == "closed") {
				t.Fatalf("unexpected verification result: %v", err)
			}
			if scenario == "closed" || scenario == "never-started" {
				for _, field := range []string{"instance", "request", "boot", "partial"} {
					other := q
					switch field {
					case "instance":
						other.InstanceID = uuid.NewString()
					case "request":
						other.RequestID = uuid.NewString()
					case "boot":
						other.HostBootID = uuid.NewString()
					case "partial":
						other.HostBootID = ""
					}
					if client.VerifyHASource(t.Context(), q.Name, map[string]BlockVolume{}, &other) == nil {
						t.Fatal("accepted unproven start", field)
					}
				}
			}
			if scenario != "active" && scenario != "closed" && scenario != "busy" {
				if _, err := os.Lstat(s.receiptDir(q.Name)); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("created receipt directory: %v", err)
				}
			}
		})
	}
}

func TestHASourceRequiresVerification(t *testing.T) {
	for _, body := range []string{"", `{}`, `{"verified":false}`} {
		client := receiptHTTPClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, body)
		}))
		if err := client.VerifyHASource(t.Context(), "demo", map[string]BlockVolume{}, nil); err == nil {
			t.Fatalf("accepted %q", body)
		}
	}
}

func TestHASourceDeviceIdentity(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "dm"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "dm", "uuid"), []byte("LVM-original\n"), 0600); err != nil {
		t.Fatal(err)
	}
	c := blockClaim{Block: BlockVolume{SizeBytes: 4096}, Identity: "dm/uuid:LVM-original"}
	if err := c.matchDevice(root, "boot", 1, 4096, nil); err != nil {
		t.Fatal(err)
	}
	if err := c.matchDevice(root, "boot", 1, 8192, nil); err == nil {
		t.Fatal("accepted resized device")
	}
	c.Identity = "dm/uuid:LVM-other"
	if err := c.matchDevice(root, "boot", 1, 4096, nil); err == nil {
		t.Fatal("accepted different LV of the same size")
	}
}

func TestHASourceClaims(t *testing.T) {
	p := blockPolicy{Pools: map[string]string{"fast": "vg"}}
	b := BlockVolume{Token: uuid.NewString(), Storage: "fast", FS: "ext4", SizeBytes: 4096}
	for _, id := range []string{RootClaimID("instance"), "data"} {
		q := haSourceRequest{Name: "demo", Blocks: map[string]BlockVolume{id: b}}
		if !q.valid() {
			t.Fatal("invalid fixture")
		}
		for _, scenario := range []string{"missing", "swapped", "wrong-size", "snapshot", "missing-lv", "omitted"} {
			t.Run(id+"/"+scenario, func(t *testing.T) {
				c := blockClaim{Name: q.Name, ID: id, Target: "vg", Block: b, Identity: "dm/uuid:LVM-expected"}
				request := q
				claims := blockClaims{}
				switch scenario {
				case "swapped":
					c.ID = "other"
				case "wrong-size":
					c.Block.SizeBytes *= 2
				case "snapshot":
					c.SnapshotToken = uuid.NewString()
				case "omitted":
					request.Blocks = map[string]BlockVolume{}
				}
				if scenario != "missing" {
					claims[b.Token] = c
				}
				err := request.verifyClaims(t.Context(), p, claims, nil, 0)
				if err == nil || errors.Is(err, os.ErrNotExist) != (scenario == "missing-lv") {
					t.Fatalf("unexpected proof result: %v", err)
				}
				if claims[b.Token].SnapshotToken != c.SnapshotToken {
					t.Fatal("changed snapshot state")
				}
			})
		}
	}
}
