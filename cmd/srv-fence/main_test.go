package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func script(t *testing.T, name, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\nset -eu\n[ \"$#\" = 1 ] && [ \"$1\" = chassis-A ] || exit 2\n"+body), 0700); err != nil {
		t.Fatal(err)
	}
	return path
}

func invoke(t *testing.T, c config, action string, blocked bool) error {
	t.Helper()
	data, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	_, err = run(t.Context(), bytes.NewReader(data), action, "chassis-A", blocked)
	return err
}

func TestFenceProof(t *testing.T) {
	const good = `{"asset":"chassis-A","power":"off","restart_inhibited":true,"replication_paths_blocked":true,"observed_unix":$(date +%s)}`
	for _, tc := range []struct{ name, from, to string }{
		{"wrong chassis", "chassis-A", "chassis-B"},
		{"running", "off", "on"},
		{"auto restart", `"restart_inhibited":true`, `"restart_inhibited":false`},
		{"unproven restart", `"restart_inhibited":true,`, ""},
		{"stale", "$(date +%s)", "$(($(date +%s)-31))"},
		{"future", "$(date +%s)", "$(($(date +%s)+60))"},
		{"duplicate", `"power":"off"`, `"power":"on","power":"off"`},
		{"trailing", "}", "} {}"},
		{"oversize", "}", "}" + strings.Repeat(" ", 4096)},
		{"nonzero", "}", "}\nEOF\nexit 1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := "cat <<EOF\n" + strings.Replace(good, tc.from, tc.to, 1) + "\nEOF\n"
			c := config{Asset: "chassis-A", Probe: script(t, "probe", body)}
			if invoke(t, c, "check-off", false) == nil {
				t.Fatal("accepted invalid proof")
			}
		})
	}
	c := config{Asset: "chassis-A", Probe: script(t, "probe", "cat <<EOF\n"+good+"\nEOF\n")}
	if err := invoke(t, c, "check-off", true); err != nil {
		t.Fatal(err)
	}
	if invoke(t, c, "power-off", false) == nil {
		t.Fatal("missing command accepted")
	}
}

func TestPowerOffOnce(t *testing.T) {
	for _, outcome := range []string{"off", "still-on", "uncertain", "cached"} {
		t.Run(outcome, func(t *testing.T) {
			calls := filepath.Join(t.TempDir(), "calls")
			t.Setenv("CALLS", calls)
			t.Setenv("OUTCOME", outcome)
			c := config{Asset: "chassis-A", Probe: script(t, "probe", `
power=on
stamp=$(date +%s)
if [ -s "$CALLS" ] && [ "$OUTCOME" != still-on ]; then
    power=off
    if [ "$OUTCOME" = cached ]; then stamp=$((stamp-10)); fi
fi
echo '{"asset":"chassis-A","power":"'$power'","restart_inhibited":true,"observed_unix":'$stamp'}'
`), Command: script(t, "command", `
echo "$1" >>"$CALLS"
echo 'not a proof'
[ "$OUTCOME" != uncertain ]
`)}
			if invoke(t, c, "check-off", false) == nil {
				t.Fatal("live host accepted")
			}
			if err := invoke(t, c, "power-off", false); (err == nil) != (outcome == "off") {
				t.Fatal("unexpected command result", err)
			}
			if invoke(t, c, "check-off", true) == nil {
				t.Fatal("missing isolation evidence accepted")
			}
			if data, err := os.ReadFile(calls); err != nil || string(data) != "chassis-A\n" {
				t.Fatal("expected one command", string(data), err)
			}
		})
	}
}

func TestFencePreflight(t *testing.T) {
	command := script(t, "command", `touch "$MARKER"`)
	marker := filepath.Join(t.TempDir(), "marker")
	t.Setenv("MARKER", marker)
	alias := marker + "-alias"
	if err := os.Symlink(command, alias); err != nil {
		t.Fatal(err)
	}
	for _, c := range []config{
		{Asset: "chassis-B", Probe: command, Command: "/bin/true"},
		{Asset: "chassis-A", Command: command},
		{Asset: "chassis-A", Probe: alias, Command: command},
		{Asset: "chassis-A", Probe: "/bin/false", Command: command},
	} {
		if invoke(t, c, "power-off", false) == nil {
			t.Fatal("accepted invalid preflight", c)
		}
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("command ran before preflight", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if err := hook(ctx, script(t, "stall", "sleep 60"), "chassis-A", nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
}
