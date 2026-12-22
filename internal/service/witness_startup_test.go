package service

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"

	"srv/internal/config"
)

func TestWitnessStartupRequiresOnlyStateAndRejectsWrongKey(t *testing.T) {
	cfg := loadServiceTestConfig(t, map[string]string{"SRV_HOSTNAME": "w"})
	node := func(name, ip, pool string) config.HANode {
		signer, err := ensureHostSigner(filepath.Join(t.TempDir(), "key"))
		if err != nil {
			t.Fatal(err)
		}
		return config.HANode{Name: name, NodeID: "id-" + name, Address: name + ":22", Pool: pool,
			HostKey: string(ssh.MarshalAuthorizedKey(signer.PublicKey())), ReplicationIP: ip}
	}
	cfg.HA = &config.HA{
		Data:    [2]config.HANode{node("a", "10.0.0.1", "thin"), node("b", "10.0.0.2", "thin")},
		Witness: node("w", "10.0.0.3", ""), PortMin: 7000, PortMax: 7010, MinorMax: 10,
	}
	cfg.VMRunnerSocketPath, cfg.NetHelperSocketPath = "", ""
	a, err := New(cfg, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	if a.store != nil || a.provisioner != nil || a.zenGateway != nil || a.deepseekGateway != nil || a.integrationGateway != nil || a.ampConnectGateway != nil {
		t.Fatal("witness initialized VM services")
	}
	if err := a.Run(t.Context()); err == nil || !strings.Contains(err.Error(), "SSH host key does not match") || a.tailscale != nil {
		t.Fatalf("expected host key rejection before tsnet startup, got %v", err)
	}
	for _, path := range []string{cfg.DatabasePath(), cfg.ImagesDir(), cfg.InstancesDir(), cfg.BackupsDir()} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("expected no VM state at %s, got %v", path, err)
		}
	}
}
