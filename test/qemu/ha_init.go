//go:build srv_qemu_ha_runner && linux

package main

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"srv/internal/vmrunner"
)

func createSparse(q vmrunner.HARequest) {
	for i, d := range q.Disks {
		path := filepath.Join(instances, q.Name, "disk/rootfs.img")
		if i == 1 {
			path = filepath.Join(instances, q.Name, "volumes/data/data.img")
		}
		if d.Block.Token != "" {
			path = "/dev/vg/srv-" + d.Block.Token
		}
		must(os.MkdirAll(filepath.Dir(path), 0700))
		f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0600)
		must(err)
		if d.Block.Token == "" {
			must(f.Truncate(q.Set.Sizes[i]))
		}
		_, err = f.WriteAt(bytes.Repeat([]byte{byte(i + 1)}, 1<<20), int64(i)<<20)
		must(err)
		must(f.Sync())
		must(f.Close())
	}
}

func reportPilot(action string, before offlineSample) {
	after := sampleOffline()
	fmt.Printf("HA-PILOT %s ns=%d tx=%d read=%d written=%d\n", action, after.at.Sub(before.at), after.tx-before.tx, after.read-before.read, after.written-before.written)
}

func pilotGenerations(q vmrunner.HARequest, changed int) string {
	var ids []string
	for i := range q.Set.Sizes {
		gi, err := exec.Command("/sbin/drbdsetup", "get-gi", "srv-"+q.Set.ResourceID, "1", strconv.Itoa(i)).Output()
		must(err)
		id, _, ok := strings.Cut(string(gi), ":")
		if !ok || len(id) != 16 || (id == "0000000000000004") != (i >= changed) {
			log.Fatalf("unexpected GI %d: %s", i, gi)
		}
		ids = append(ids, id)
	}
	return strings.Join(ids, ",")
}

func interruptInit(ctx context.Context, q vmrunner.HARequest, fault string, i int) {
	if fault == "last" && i != len(q.Set.Sizes)-1 || fault != "last" && i != 0 {
		return
	}
	switch fault {
	case "lost", "reboot":
		fmt.Println("SRV-CUT", pilotGenerations(q, 1))
		if fault == "lost" {
			os.Exit(42)
		}
		<-ctx.Done()
		log.Fatal("missing hard reboot")
	case "peer", "witness", "reconnect", "last":
		peer := 1
		if fault != "peer" {
			peer = 2
		}
		drbd(q, "disconnect", strconv.Itoa(peer))
		inv, err := vmrunner.ReadHAInventory(ctx)
		must(err)
		if len(inv.Resources) != 1 || inv.Resources[0].Connections[peer] != "StandAlone" || inv.Resources[0].Connections[3-peer] != "Connected" {
			log.Fatalf("disconnect failed: %+v", inv)
		}
		if fault == "reconnect" || fault == "last" {
			drbd(q, "connect", strconv.Itoa(peer))
			for {
				inv, err := vmrunner.ReadHAInventory(ctx)
				must(err)
				if inv.Resources[0].Connections[peer] == "Connected" {
					break
				}
				time.Sleep(20 * time.Millisecond)
			}
		}
	}
}

func pilotStep(p *vmrunner.InitPilot, h http.Handler, q vmrunner.HARequest, action, arg string, writer *copyGuest) string {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	switch action {
	case "pilot-dirty":
		f, err := os.OpenFile("/dev/vg/srv-ha-"+q.Set.ResourceID+"-1", os.O_WRONLY|os.O_EXCL, 0)
		must(err)
		_, err = f.WriteAt(bytes.Repeat([]byte{0xad}, 4096), q.Set.Sizes[1]/2)
		must(err)
		must(f.Sync())
		must(f.Close())
	case "pilot-proof":
		var beforeSync func(*os.File)
		switch arg {
		case "missing":
			must(os.Rename("/sbin/dmsetup", "/sbin/dmsetup.off"))
			defer func() { must(os.Rename("/sbin/dmsetup.off", "/sbin/dmsetup")) }()
		case "buffered":
			beforeSync = func(pin *os.File) {
				_, err := pin.WriteAt(bytes.Repeat([]byte{0xad}, 4096), q.Set.Sizes[0]/2)
				must(err)
				status, err := exec.Command("dmsetup", "status", "--noflush", "/dev/vg/srv-ha-"+q.Set.ResourceID+"-0").Output()
				must(err)
				if !strings.HasSuffix(strings.TrimSpace(string(status)), " thin 0 -") {
					log.Fatalf("write already mapped before proof: %s", status)
				}
			}
		}
		result, err := p.Prove(ctx, beforeSync)
		must(err)
		var want int64
		if result == "zero" {
			for _, size := range q.Set.Sizes {
				want += size
			}
		}
		fmt.Printf("HA-PILOT proof-scan bytes=%d\n", p.ScanBytes)
		if result != "nonzero" && p.ScanBytes != want {
			log.Fatalf("unexpected logical scan for %s: %d, want %d", result, p.ScanBytes, want)
		}
		return result
	case "pilot-read-zero", "pilot-verify":
		result, err := p.Scan(ctx, action == "pilot-read-zero")
		must(err)
		return result
	case "pilot-arm":
		must(p.Arm(ctx, arg == "skip"))
	case "pilot-gi":
		changed, err := strconv.Atoi(arg)
		must(err)
		return pilotGenerations(q, changed)
	case "pilot-init":
		var before int
		if writer != nil {
			before = len(writer.acks)
		}
		err := p.Bootstrap(ctx, func(i int) error {
			if writer != nil {
				writer.write()
			}
			interruptInit(ctx, q, arg, i)
			return nil
		})
		if err != nil {
			return err.Error()
		}
		if writer != nil && len(writer.acks)-before != len(q.Set.Sizes) {
			log.Fatalf("expected one guest acknowledgement per bootstrap volume, got %d", len(writer.acks)-before)
		}
	case "pilot-sync":
		must(p.Synced(ctx))
	case "pilot-copy":
		digest, err := p.Copy(ctx)
		must(err)
		return digest
	case "pilot-partial":
		partialInitCopy(ctx, p, q)
	case "pilot-down":
		must(p.Down(ctx))
	case "pilot-blocked":
		if p != nil {
			if err := p.Bootstrap(ctx, nil); err == nil || err.Error() != "pilot not armed" {
				log.Fatalf("unexpected bootstrap replay result: %v", err)
			}
		}
		staleStart(h, q)
		rejectHAStart(h, q)
		for _, op := range []string{"bootstrap", "synced", "copy", "owned", "standby", "takeover-check"} {
			q.Action = op
			post(h, applyPath, q, 409, "unfinished HA action requires recovery")
		}
	case "pilot-end":
	default:
		log.Fatal(action)
	}
	return "ok"
}
