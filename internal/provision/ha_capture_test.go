package provision

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"srv/internal/vmrunner"
)

func TestCaptureHALive(t *testing.T) {
	id := uuid.NewString()
	b := vmrunner.HALiveBackup{
		Binding: vmrunner.HARequest{Name: "demo", InstanceID: id, Generation: 1,
			Set:   vmrunner.HASet{ResourceID: uuid.NewString(), Sizes: []int64{512}},
			Disks: []vmrunner.HADisk{{ID: vmrunner.RootClaimID(id), Attached: true, Block: vmrunner.BlockVolume{SizeBytes: 512}}}},
		Owner: vmrunner.HALiveOwner{RequestID: uuid.NewString(), BootID: uuid.NewString(), PID: 77, Ticks: 91},
		JobID: uuid.NewString(), SeriesID: uuid.NewString(), StoreID: uuid.NewString(), ManifestID: uuid.NewString(),
	}
	const mac = "02:00:00:01:02:03"
	const script = `#!/bin/sh
set -eu
touch "$0.started"
read -r op job session rest
echo "READY $job $session"
if [ "$1" = early-freeze ]; then echo "FROZEN $job $session $session"; fi
read -r op a b freeze
test "$op $a $b" = "FREEZE $job $session"
echo "$session $freeze" > "$0.freeze"
case "$1" in
  cancel|deadline|early-freeze) ;;
  early-thaw) printf 'FROZEN %s %s %s\nTHAWED %s %s %s\n' "$a" "$b" "$freeze" "$a" "$b" "$freeze" ;;
  *) echo "FROZEN $a $b $freeze" ;;
esac
read -r op a b thaw
test "$op $a $b" = "THAW $job $session"
echo "$thaw" > "$0.thaw"
if [ "$1" = cancel ]; then echo "FROZEN $a $b $freeze"; fi
if [ "$1" != early-thaw ]; then echo "THAWED $a $b $thaw"; fi
`
	for _, mode := range []string{"legacy", "ok", "early-freeze", "early-thaw", "cancel", "deadline"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			hook := filepath.Join(dir, "hook")
			if err := os.WriteFile(hook, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			if mode == "legacy" {
				for _, argv := range [][]string{{hook}, {hook, "helper --ha-v1"}, {hook, "--ha-v1-watchdog"}} {
					if _, err := CaptureHALive(t.Context(), nil, b, mac, argv, nil); err == nil || !strings.Contains(err.Error(), "--ha-v1") {
						t.Fatal(argv, err)
					}
				}
				if _, err := os.Stat(hook + ".started"); !os.IsNotExist(err) {
					t.Fatal("legacy hook started")
				}
				return
			}
			socket := filepath.Join(dir, "runner")
			ln, err := net.Listen("unix", socket)
			if err != nil {
				t.Fatal(err)
			}
			s := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				rc := http.NewResponseController(w)
				d := json.NewDecoder(r.Body)
				var request struct{ JobID, Nonce string }
				if rc.EnableFullDuplex() != nil || d.Decode(&request) != nil || request.JobID != b.JobID || uuid.Validate(request.Nonce) != nil {
					t.Error("missing duplex request")
					return
				}
				limit := time.Now().UTC().Add(10 * time.Second)
				if mode == "deadline" {
					limit = time.Now().UTC().Add(250 * time.Millisecond)
				}
				cut := struct {
					Step, JobID, Manifest, Nonce string
					Expires, Captured            time.Time
				}{"freeze", request.JobID, b.ManifestID, request.Nonce, limit, time.Time{}}
				e := json.NewEncoder(w)
				e.Encode(cut)
				rc.Flush()
				if d.Decode(new(any)) != nil {
					return
				}
				if mode != "ok" && mode != "early-thaw" {
					t.Error("unexpected snapshot request")
				}
				cut.Step, cut.Captured = "thaw", time.Now().UTC()
				e.Encode(cut)
				rc.Flush()
				if d.Decode(new(any)) == nil {
					cut.Step = "released"
					e.Encode(cut)
				}
			})}
			go s.Serve(ln)
			defer s.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
			defer cancel()
			if mode == "cancel" {
				go func() {
					for ctx.Err() == nil {
						if _, err := os.Stat(hook + ".freeze"); err == nil {
							cancel()
							return
						}
						time.Sleep(time.Millisecond)
					}
				}()
			}
			at, err := CaptureHALive(ctx, vmrunner.NewClient(socket), b, mac, []string{hook, mode, "--ha-v1"}, nil)
			if (err == nil) != (mode == "ok") || at.IsZero() != (err != nil) || errors.Is(ctx.Err(), context.DeadlineExceeded) ||
				errors.Is(err, ErrThawUnconfirmed) != (mode == "early-thaw") || mode == "cancel" && !errors.Is(err, context.Canceled) ||
				mode == "deadline" && !errors.Is(err, context.DeadlineExceeded) {
				t.Fatal(at, err, ctx.Err())
			}
			freeze, _ := os.ReadFile(hook + ".freeze")
			thaw, _ := os.ReadFile(hook + ".thaw")
			ids := strings.Fields(string(freeze) + string(thaw))
			if len(ids) != 3 {
				t.Fatal("missing guest command", ids)
			}
			seen := map[string]bool{b.JobID: true}
			for _, v := range ids {
				if seen[v] || uuid.Validate(v) != nil {
					t.Fatal("invalid or repeated challenge", ids)
				}
				seen[v] = true
			}
		})
	}
}
