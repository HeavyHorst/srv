package images

import (
	"bytes"
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestInstallTools(t *testing.T) {
	for _, name := range []string{"jq", "openssl", "tar", "sha256sum"} {
		if _, err := exec.LookPath(name); err != nil {
			t.Skipf("%s unavailable", name)
		}
	}
	script, err := os.ReadFile("install-tools.sh")
	if err != nil {
		t.Fatal(err)
	}
	// Redirect the guest paths into a disposable tree, including the PATH
	// entry used to find the installed commands. Keep verification and extraction real.
	installer := strings.NewReplacer("/opt", "$PWD/opt", "/usr/local/bin", "$PWD/usr/local/bin",
		"/usr/share/nodejs", "$PWD/usr/share/nodejs").Replace(string(script))
	for _, tc := range []struct{ distro, corrupt, want string }{
		{"arch", "", "pi_version=2.3.4"},
		{"debian", "", "playwright_version=3.4.5"},
		{"debian", "github", "FAILED"},
		{"debian", "npm", "integrity mismatch for agent-browser@1.2.3"},
	} {
		t.Run(tc.distro+"/"+tc.corrupt, func(t *testing.T) {
			cmd := exec.Command("bash", "-ec", fixtures+installer, "install-tools.sh", "x86_64", tc.distro)
			cmd.Dir = t.TempDir()
			cmd.Env = []string{"PATH=/usr/bin:/bin", "corrupt=" + tc.corrupt}
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			out, err := cmd.Output()
			if tc.corrupt != "" {
				if err == nil || !strings.Contains(stderr.String(), tc.want) || len(out) != 0 {
					t.Fatalf("expected rejection of %s: %v\n%s%s", tc.corrupt, err, out, stderr.String())
				}
			} else if err != nil || string(out) != "agent_browser_version=1.2.3\n"+tc.want+"\n" {
				t.Fatalf("install: %v\n%s%s", err, out, stderr.String())
			}
		})
	}
}

const fixtures = `
mkdir -p package/skills package/skill-data pi
printf '#!/bin/sh\nexit 0\n' > tool
chmod +x tool
cp tool pi/pi
cp tool package/cli.js
tar -czf pi.tgz pi
tar -czf npm.tgz package
fixture_digest=$(openssl dgst -sha512 -binary npm.tgz | base64 -w0)
chromium() { :; }
node() { :; }
release() {
  printf '{"tag_name":"v%s","draft":false,"prerelease":false,"assets":[{"name":"%s","digest":"sha256:%s"}]}' \
    "$1" "$2" "$(sha256sum "$3" | cut -d' ' -f1)"
}
curl() {
  local url=${@: -3:1} dest=${!#}
  case "$url" in
    */agent-browser/releases/latest) release 1.2.3 agent-browser-linux-x64 tool > "$dest" ;;
    */pi/releases/latest) release 2.3.4 pi-linux-x64.tar.gz pi.tgz > "$dest" ;;
    */download/v1.2.3/agent-browser-linux-x64) cp tool "$dest"; if [[ $corrupt == github ]]; then echo bad >> "$dest"; fi ;;
    */download/v2.3.4/pi-linux-x64.tar.gz) cp pi.tgz "$dest" ;;
    */@playwright/test/latest) echo '{"version":"3.4.5"}' > "$dest" ;;
    */agent-browser/1.2.3|*/3.4.5) printf '{"version":"%s","dist":{"integrity":"sha512-%s"}}' "${url##*/}" "$fixture_digest" > "$dest" ;;
    */-/*.tgz) cp npm.tgz "$dest"; if [[ $corrupt == npm ]]; then echo bad >> "$dest"; fi ;;
    *) echo "unexpected URL: $url" >&2; return 1 ;;
  esac
}
`
