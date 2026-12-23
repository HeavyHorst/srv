//go:build ignore

// Check one QEMU snapshot, not a connect authorization. The caller verifies
// topology, stable digest reads and changes between samples. IDs and sizes
// below are fixture bindings, not observations of the live devices.
package main

import (
	"encoding/json/v2"
	"flag"
	"fmt"
	"log"
	"os"
	"strings"

	"srv/internal/vmrunner"
)

type sample struct {
	GI     string  `json:"gi"`
	Dirty  *uint64 `json:"out_of_sync_kib"`
	Digest string  `json:"digest"`
}

type snapshot struct {
	Source    *int      `json:"source"`
	Owner     [2]sample `json:"owner"`
	Returning [2]sample `json:"returning"`
}

func check(s snapshot) (string, error) {
	if s.Source == nil || (*s.Source != 0 && *s.Source != 1) {
		return "", fmt.Errorf("source must be data node 0 or 1")
	}
	var owner, returning [2]vmrunner.HAGeneration
	for i, b := range s.Owner {
		a := s.Returning[i]
		if b.Dirty == nil || a.Dirty == nil {
			return "", fmt.Errorf("volume %d missing out_of_sync_kib", i)
		}
		owner[i] = vmrunner.HAGeneration{
			ResourceID: "11111111-1111-4111-8111-111111111111", RequestID: "22222222-2222-4222-8222-222222222222",
			Volume: i, Count: len(owner), Size: 131032 << 10, Role: "Primary", Node: *s.Source,
			GI: b.GI, OutOfSync: *b.Dirty, Digest: b.Digest,
		}
		returning[i] = owner[i]
		returning[i].Role, returning[i].Node = "Secondary", 1-*s.Source
		returning[i].GI, returning[i].OutOfSync, returning[i].Digest = a.GI, *a.Dirty, a.Digest
	}
	if err := vmrunner.CheckHALineage(owner[:], returning[:]); err != nil {
		return "", err
	}
	// Ask the same predicate whether the set passes without content proof.
	for i := range owner {
		owner[i].Digest = ""
	}
	if vmrunner.CheckHALineage(owner[:], returning[:]) != nil {
		return "equality", nil
	}
	return "direct", nil
}

func selfTest() {
	gi := func(current, bitmap int) string {
		return fmt.Sprintf("%016X:%016X:0000000000000010:0000000000000000:1:1:1:1:0:0:0:0:0:0:0:1", current, bitmap)
	}
	zero, dirty := uint64(0), uint64(4)
	hash := strings.Repeat("a", 64)
	for source := range 2 {
		s := snapshot{Source: &source}
		expect := func(name, want string) {
			if got, err := check(s); got != want || (err != nil) != (want == "") {
				log.Fatalf("source %d %s: got %q (%v), want %q (empty means rejection)", source, name, got, err, want)
			}
		}
		s.Owner[0] = sample{gi(0x31, 0x20), &dirty, ""}
		s.Returning[0] = sample{gi(0x20, 0), &zero, ""}
		s.Owner[1] = sample{gi(0x11, 0), &zero, hash}
		s.Returning[1] = sample{gi(0x10, 0), &zero, hash}
		expect("mixed set", "equality")
		s.Owner[1].Digest = strings.Repeat("b", 64)
		expect("second volume conflict", "")
		s.Owner[1] = sample{gi(0x41, 0x10), &zero, ""}
		expect("empty delta without proof", "")
		s.Owner[1].Digest = hash
		expect("empty delta with proof", "equality")
		s.Owner[1] = sample{gi(0x41, 0x10), &dirty, ""}
		expect("both direct", "direct")
		s.Returning[1].GI = gi(0x50, 0)
		expect("returning GI changed at handshake", "")
		s.Returning[1].GI = gi(0x10, 0)
		s.Owner[1].GI = gi(0x41, 0x50)
		expect("shared history but wrong bitmap", "")
		s.Owner[1].GI = gi(0x41, 0x10)
		s.Returning[0], s.Returning[1] = s.Returning[1], s.Returning[0]
		expect("swapped volumes", "")
		s.Returning[0], s.Returning[1] = s.Returning[1], s.Returning[0]
		witness := 2
		s.Source = &witness
		expect("witness as source", "")
	}
	fmt.Println("PASS self-test")
}

func main() {
	log.SetFlags(0)
	test := flag.Bool("test", false, "run synthetic lineage controls instead of reading stdin")
	flag.Parse()
	if *test {
		selfTest()
		return
	}
	var s snapshot
	if err := json.UnmarshalRead(os.Stdin, &s, json.RejectUnknownMembers(true)); err != nil {
		log.Fatal(err)
	}
	mode, err := check(s)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println("PASS", mode)
}
