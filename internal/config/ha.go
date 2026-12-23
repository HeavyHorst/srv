package config

import (
	"crypto/sha256"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/crypto/ssh"
	"tailscale.com/util/dnsname"
)

// HAMaintenance is sampled independently by each daemon before serving. The
// unprivileged controller need not be able to read the root-owned marker.
func HAMaintenance() (bool, error) {
	return haMaintenance("/etc/srv/ha-maintenance", 0)
}

func haMaintenance(path string, uid uint32) (bool, error) {
	for _, name := range []string{filepath.Dir(path), path} {
		info, err := os.Lstat(name)
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return true, fmt.Errorf("check HA maintenance: %w", err)
		}
		if info.Sys().(*syscall.Stat_t).Uid != uid || info.Mode().Perm()&0o022 != 0 ||
			(name == path && !info.Mode().IsRegular()) || (name != path && !info.IsDir()) {
			return true, fmt.Errorf("unsafe HA maintenance path: %s", name)
		}
	}
	return true, nil
}

// HA fixes DRBD node IDs by position: data[0], data[1], then witness (2).
type HA struct {
	Data             [2]HANode `json:"data"`
	Witness          HANode    `json:"witness"`
	PortMin          int       `json:"port_min"`
	PortMax          int       `json:"port_max"`
	MinorMin         int       `json:"minor_min"`
	MinorMax         int       `json:"minor_max"`
	ManagementNodeID string    `json:"management_node_id,omitempty"`
}

type HANode struct {
	Name          string `json:"name"`
	NodeID        string `json:"node_id"` // Tailscale StableID, not the DRBD ID.
	Address       string `json:"address"`
	HostKey       string `json:"host_key"`
	ReplicationIP string `json:"replication_ip"`
	Pool          string `json:"pool,omitempty"`
	Asset         string `json:"asset,omitempty"`
}

func (c Config) IsWitness() bool {
	return c.HA != nil && c.Hostname != "" && c.Hostname == c.HA.Witness.Name
}

func (h *HA) Digest() string {
	data, _ := json.Marshal(h)
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

func LoadRunnerHA(path, host string) (*HA, error) {
	h, err := loadHA(path)
	if err != nil {
		return nil, err
	}
	return h, h.validate(host)
}

func loadHA(path string) (*HA, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read HA file: %w", err)
	}
	// Zero is a valid minor, but neither bound may be omitted or null.
	var file struct {
		HA
		Min *int `json:"minor_min"`
		Max *int `json:"minor_max"`
	}
	if err := json.Unmarshal(data, &file, json.RejectUnknownMembers(true)); err != nil {
		return nil, fmt.Errorf("parse HA file: %w", err)
	}
	if file.Min == nil || file.Max == nil {
		return nil, errors.New("HA requires minor_min and minor_max")
	}
	file.MinorMin, file.MinorMax = *file.Min, *file.Max
	return &file.HA, nil
}

var haNodeID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]*$`)
var haAsset = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:-]{0,127}$`)

func (h HA) validate(hostname string) error {
	if h.PortMin < 1 || h.PortMax > 65535 || h.PortMin > h.PortMax {
		return errors.New("invalid HA port range")
	}
	if h.MinorMin < 0 || h.MinorMax >= 1<<20 || h.MinorMin > h.MinorMax {
		return errors.New("invalid HA minor range")
	}
	if h.Witness.Pool != "" {
		return errors.New("HA witness cannot have a pool")
	}
	if h.Witness.Asset != "" {
		return errors.New("HA witness cannot be a fencing target")
	}
	if id := h.ManagementNodeID; id != "" || h.Data[0].Asset != "" || h.Data[1].Asset != "" {
		if !haNodeID.MatchString(id) || id == h.Witness.NodeID || id == h.Data[0].NodeID || id == h.Data[1].NodeID {
			return errors.New("HA fencing requires an independent management_node_id")
		}
		if !haAsset.MatchString(h.Data[0].Asset) || !haAsset.MatchString(h.Data[1].Asset) || h.Data[0].Asset == h.Data[1].Asset {
			return errors.New("HA fencing requires distinct data host assets")
		}
	}
	for _, n := range h.Data {
		if dnsname.ValidLabel(n.Pool) != nil || n.Pool != strings.ToLower(n.Pool) || n.Pool == "btrfs" {
			return fmt.Errorf("HA data node %q requires a block pool alias", n.Name)
		}
	}
	local := false
	seen := make(map[string]bool)
	for _, n := range [...]HANode{h.Data[0], h.Data[1], h.Witness} {
		if dnsname.ValidLabel(n.Name) != nil || n.Name != strings.ToLower(n.Name) || !haNodeID.MatchString(n.NodeID) {
			return fmt.Errorf("invalid HA name or node_id for %q", n.Name)
		}
		local = local || n.Name == hostname
		host, port, err := net.SplitHostPort(n.Address)
		p, portErr := strconv.ParseUint(port, 10, 16)
		if err != nil || portErr != nil || p == 0 || host == "" {
			return fmt.Errorf("invalid HA SSH address for %q", n.Name)
		}
		if ip, err := netip.ParseAddr(host); err == nil {
			if !ip.IsGlobalUnicast() {
				return fmt.Errorf("invalid HA SSH IP for %q", n.Name)
			}
			host = ip.Unmap().String()
		} else if dnsname.ValidHostname(host) != nil {
			return fmt.Errorf("invalid HA SSH host for %q", n.Name)
		}
		ip, err := netip.ParseAddr(n.ReplicationIP)
		if err != nil || !ip.IsGlobalUnicast() || ip.Is4In6() {
			return fmt.Errorf("invalid HA replication_ip for %q", n.Name)
		}
		line := strings.TrimSpace(n.HostKey)
		key, _, options, rest, err := ssh.ParseAuthorizedKey([]byte(line))
		if err != nil || len(options) != 0 || len(rest) != 0 || strings.ContainsAny(line, "\r\n") || strings.Fields(line)[0] != key.Type() {
			return fmt.Errorf("invalid HA host_key for %q", n.Name)
		}
		for field, value := range map[string]string{
			"name": n.Name, "node_id": n.NodeID, "host_key": ssh.FingerprintSHA256(key),
			"address":        net.JoinHostPort(strings.ToLower(strings.TrimSuffix(host, ".")), strconv.Itoa(int(p))),
			"replication_ip": ip.String(),
		} {
			if seen[field+":"+value] {
				return fmt.Errorf("duplicate HA %s for %q", field, n.Name)
			}
			seen[field+":"+value] = true
		}
	}
	if !local {
		return fmt.Errorf("hostname %q is not in the HA topology", hostname)
	}
	return nil
}
