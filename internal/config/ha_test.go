package config

import (
	"crypto/ed25519"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

func TestHAMaintenanceMarker(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ha-maintenance")
	uid := uint32(os.Getuid())
	check := func(want, wantErr bool) {
		t.Helper()
		if got, err := haMaintenance(path, uid); got != want || (err != nil) != wantErr {
			t.Fatalf("maintenance = %v, %v; want %v, error=%v", got, err, want, wantErr)
		}
	}
	check(false, false)
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	check(true, false)
	if _, err := haMaintenance(path, uid+1); err == nil {
		t.Fatal("accepted untrusted owner")
	}
	if err := os.Chmod(path, 0o620); err != nil {
		t.Fatal(err)
	}
	check(true, true)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("missing", path); err != nil {
		t.Fatal(err)
	}
	check(true, true)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o770); err != nil {
		t.Fatal(err)
	}
	check(true, true)
}

func testHA(t *testing.T) HA {
	node := func(name, ip, pool string) HANode {
		pub, _, err := ed25519.GenerateKey(nil)
		if err != nil {
			t.Fatal(err)
		}
		key, err := ssh.NewPublicKey(pub)
		if err != nil {
			t.Fatal(err)
		}
		return HANode{Name: name, NodeID: "id-" + name, Address: name + ":22", Pool: pool,
			HostKey: strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key))), ReplicationIP: ip}
	}
	return HA{
		Data:    [2]HANode{node("a", "10.0.0.1", "thin"), node("b", "10.0.0.2", "thick")},
		Witness: node("w", "10.0.0.3", ""), PortMin: 7000, PortMax: 7010, MinorMax: 10,
	}
}

func TestLoadHA(t *testing.T) {
	h := testHA(t)
	data, err := json.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "ha.json")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a", "b", "w"} {
		t.Run(name, func(t *testing.T) {
			args := []string{"srv", "--hostname", name}
			t.Setenv("SRV_HA_FILE", path)
			if name == "w" {
				t.Setenv("SRV_HA_FILE", "missing")
				args = append(args, "--ha-file", path, "--images-file", "missing", "--vm-vcpus", "0")
			}
			resetFlagsForTest(t, args)
			cfg, err := Load()
			if err != nil {
				t.Fatal(err)
			}
			if cfg.HA == nil || *cfg.HA != h || cfg.IsWitness() != (name == "w") {
				t.Fatal("wrong HA topology or local role")
			}
		})
	}
	for _, bad := range []string{
		string(data) + `{}`, `{"extra":true,` + string(data[1:]), `{"port_min":1,` + string(data[1:]),
		strings.Replace(string(data), `"data":[`, `"data":[{},`, 1),
		strings.Replace(string(data), `"minor_min":0,`, ``, 1),
		strings.Replace(string(data), `"minor_max":10`, `"minor_max":null`, 1),
		strings.Replace(string(data), `"name"`, `"Name"`, 1),
	} {
		if err := os.WriteFile(path, []byte(bad), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := loadHA(path); err == nil {
			t.Errorf("accepted malformed HA file: %s", bad)
		}
	}
}

func TestHAValidation(t *testing.T) {
	h := testHA(t)
	h.ManagementNodeID = "id-manager"
	h.Data[0].Asset, h.Data[1].Asset = "rack:1", "rack:2"
	if err := h.validate("a"); err != nil {
		t.Fatal(err)
	}
	if h.validate("other") == nil {
		t.Fatal("accepted unconfigured hostname")
	}
	for name, change := range map[string]func(*HA){
		"manager":         func(h *HA) { h.ManagementNodeID = "" },
		"data manager":    func(h *HA) { h.ManagementNodeID = h.Data[1].NodeID },
		"witness manager": func(h *HA) { h.ManagementNodeID = h.Witness.NodeID },
		"witness asset":   func(h *HA) { h.Witness.Asset = "other" },
		"duplicate asset": func(h *HA) { h.Data[1].Asset = h.Data[0].Asset },
		"missing asset":   func(h *HA) { h.Data[0].Asset = "" },
		"name":            func(h *HA) { h.Witness.Name = "a" },
		"node":            func(h *HA) { h.Witness.NodeID = "id-b" },
		"wildcard":        func(h *HA) { h.Witness.NodeID = "*" },
		"address":         func(h *HA) { h.Witness.Address = "A.:022" },
		"port":            func(h *HA) { h.Data[1].Address = "host:65536" },
		"host key":        func(h *HA) { h.Witness.HostKey = h.Data[1].HostKey + " comment" },
		"multiple keys":   func(h *HA) { h.Witness.HostKey += "\n" + h.Data[1].HostKey },
		"replication":     func(h *HA) { h.Data[0].ReplicationIP = h.Witness.ReplicationIP },
		"loopback":        func(h *HA) { h.Data[0].ReplicationIP = "127.0.0.1" },
		"pool":            func(h *HA) { h.Data[0].Pool = "btrfs" },
		"path":            func(h *HA) { h.Data[0].Pool = "/dev/path" },
		"diskless":        func(h *HA) { h.Witness.Pool = "thin" },
		"ports":           func(h *HA) { h.PortMax = h.PortMin - 1 },
		"minors":          func(h *HA) { h.MinorMin = -1 },
	} {
		bad := h
		change(&bad)
		if bad.validate("a") == nil {
			t.Errorf("accepted invalid %s", name)
		}
	}
}
