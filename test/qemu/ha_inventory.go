//go:build srv_qemu_ha && linux

package main

import (
	"context"
	"fmt"
	"log"
	"maps"
	"net"
	"os"
	"slices"
	"strings"
	"syscall"

	"srv/internal/vmrunner"
)

func main() {
	node, phase := os.Args[1], os.Args[2]
	if node == "witness" {
		// The witness reads events directly as the service user, without a runner.
		if err := syscall.Setuid(65534); err != nil {
			log.Fatal(err)
		}
	}
	if phase == "foreign" {
		listener, err := net.Listen("tcp4", ":7790")
		if err != nil {
			log.Fatal(err)
		}
		defer listener.Close()
	}
	inv, err := vmrunner.ReadHAInventory(context.Background())
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("inventory %s %s: %+v\n", node, phase, inv)
	if !strings.HasPrefix(inv.Version, "9.") {
		log.Fatal("expected DRBD 9")
	}
	if phase == "empty" {
		if len(inv.Resources)+len(inv.UsedMinors)+len(inv.UsedPorts) != 0 {
			log.Fatal("expected empty inventory before drbdadm up")
		}
		return
	}
	if phase == "foreign" {
		if len(inv.Resources) != 1 || inv.Resources[0].Name != "foreign" ||
			!slices.Equal(inv.UsedMinors, []int{42}) || !slices.Equal(inv.UsedPorts, []int{7790}) {
			log.Fatal("expected only foreign minor 42 and TCP listener 7790")
		}
		return
	}
	slices.Sort(inv.UsedMinors)
	// The TCP inventory also includes ephemeral ports of outgoing links.
	if len(inv.Resources) != 1 || !slices.Equal(inv.UsedMinors, []int{0, 1}) || !slices.Contains(inv.UsedPorts, 7789) {
		log.Fatal("expected one resource, minors 0 and 1, port 7789")
	}
	role, disk := "Secondary", "UpToDate"
	links := map[int]string{0: "Connected", 1: "Connected", 2: "Connected"}
	peers := map[int]vmrunner.HAPeerVolume{
		0: {Disk: "UpToDate", Replication: "Established"},
		1: {Disk: "UpToDate", Replication: "Established"},
		2: {Disk: "Diskless", Replication: "Established"},
	}
	switch node {
	case "a":
		delete(links, 0)
		delete(peers, 0)
		role = "Primary"
		if phase == "split" {
			links[1] = "StandAlone"
			peers[1] = vmrunner.HAPeerVolume{Disk: "Outdated", Replication: "Off"}
		}
	case "b":
		delete(links, 1)
		delete(peers, 1)
		if phase == "split" {
			links[0], disk = "Connecting", "Outdated"
			peers[0] = vmrunner.HAPeerVolume{Disk: "DUnknown", Replication: "Off"}
		}
	case "witness":
		delete(links, 2)
		delete(peers, 2)
		disk = "Diskless"
		if phase == "split" {
			peers[1] = vmrunner.HAPeerVolume{Disk: "Outdated", Replication: "Established"}
		}
	}
	r := inv.Resources[0]
	if r.Name != "pilot" || r.Role != role || r.Suspended != "no" || !maps.Equal(r.Connections, links) {
		log.Fatal("unexpected resource state or peer links")
	}
	if len(r.Volumes) != 2 || r.Volumes[0].Number == r.Volumes[1].Number {
		log.Fatal("expected both volumes")
	}
	for _, v := range r.Volumes {
		if v.Number < 0 || v.Number > 1 || v.Minor != v.Number || v.Disk != disk || v.Quorum != "yes" {
			log.Fatalf("unexpected volume state: %+v", v)
		}
		if !maps.Equal(v.Peers, peers) {
			log.Fatalf("volume %d peers: got %+v, want %+v", v.Number, v.Peers, peers)
		}
	}
}
