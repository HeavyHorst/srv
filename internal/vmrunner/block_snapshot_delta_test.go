package vmrunner

import (
	"os"
	"strings"
	"testing"
)

func TestMetadataReservationCrashCuts(t *testing.T) {
	const dmsetup = `#!/bin/sh
case "$*" in
info*tpool) echo pool-tpool;;
info*tmeta) echo meta;;
status*)
    root=-
    if [ -f "$STATE.root" ]; then
        if [ "$CUT" = status ]; then exit 1; fi
        read root < "$STATE.root"
    fi
    echo "0 1024 thin-pool 5 1/10 1/10 $root rw";;
message*)
    IFS= read -r marker < "$STATE"
    echo "$4 $marker" >> "$STATE.log"
    if [ "$4" = reserve_metadata_snap ]; then
        echo 42 > "$STATE.root"
        if [ "$CUT" = reserve ]; then exit 1; fi
    else
        if [ "$CUT" = released ]; then echo - > "$STATE.root"; fi
        exit 1
    fi;;
esac
`
	const pending = `{"Pool":"pool","Metadata":"meta","Mapper":"vg-pool","Root":"-"}`
	for _, cut := range []string{"reserve", "status", "release", "released"} {
		t.Run(cut, func(t *testing.T) {
			dir := t.TempDir()
			p := thinPool{uuid: "pool", metadataUUID: "meta", mapper: "vg-pool"}
			path := p.reservationPath(dir)
			t.Setenv("PATH", dir)
			t.Setenv("STATE", path)
			t.Setenv("CUT", cut)
			if err := os.WriteFile(dir+"/dmsetup", []byte(dmsetup), 0700); err != nil {
				t.Fatal(err)
			}
			if _, ok, err := p.delta(t.Context(), dir, backupRef{}, backupRef{}, &backupProbe{}); ok || err == nil || !strings.Contains(err.Error(), p.mapper) {
				t.Fatalf("uncertain comparison: ok=%v err=%v", ok, err)
			}
			if b, err := os.ReadFile(path); err != nil || string(b) != pending {
				t.Fatalf("marker after interruption: %q, %v", b, err)
			}
			t.Setenv("CUT", "")
			if cut != "released" {
				// No proof, even when the root still matches the consumed one.
				for range 2 {
					if err := p.recoverReservation(t.Context(), dir); err == nil || !strings.Contains(err.Error(), path) {
						t.Fatalf("expected operator intervention, got %v", err)
					}
				}
				if err := os.WriteFile(path+".root", []byte("-\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				if err := p.recoverReservation(t.Context(), dir); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("marker survived recovery: %v", err)
			}
			want := "reserve_metadata_snap " + pending + "\n"
			if cut == "release" || cut == "released" {
				want += "release_metadata_snap " + pending + "\n"
			}
			if b, err := os.ReadFile(path + ".log"); err != nil || string(b) != want {
				t.Fatalf("messages and markers: %q, %v; want %q", b, err, want)
			}
		})
	}
}
