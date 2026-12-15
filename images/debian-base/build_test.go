package debianbase

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// Exercise the builder without root, network access or a real kernel. Keep the
// overlay installation real so an accidental wholesale copy shows up in Orbs.
func TestImageVariants(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  string
		want bool
	}{
		{"native", "", true},
		{"opt-out", "SRV_WAZUH_AGENT=0", false},
		{"orb", "SRV_AMP_ORB=1", false},
		{"external", "SRV_EXTERNAL_ONLY=1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cmd := exec.Command("bash", "-ec", `
KERNEL_IMAGE=$OUTPUT_DIR/kernel
KERNEL_MODULES_DIR=$OUTPUT_DIR/7.3.1
mkdir "$KERNEL_MODULES_DIR"
touch "$KERNEL_MODULES_DIR/test.ko"
echo 'Linux version 7.3.1 test' >"$KERNEL_IMAGE"
id() { echo 0; }
uname() { echo x86_64; }
modinfo() { echo '7.3.1 test'; }
debootstrap() {
  if [[ ${!#} == http://* && " $* " != *' --include=ca-certificates '* ]]; then
    echo 'HTTP bootstrap needs CA certificates before contacting Debian Security' >&2
    return 1
  fi
  mkdir -p "$ROOT"/{usr/sbin,etc,root,tmp,var/ossec/etc}
}
mount() { :; }
mountpoint() { return 1; }
umount() { :; }
systemctl() { echo "$*"; }
curl() { echo "$*"; touch "${!#}"; }
sha256sum() { if [[ $1 == -c ]]; then cat; else command sha256sum "$@"; fi; }
install() {
  if [[ $1 == -o ]]; then shift 4; fi
  command install "$@"
}
chroot() {
  shift
  if [[ $* == '/bin/bash -s -- x86_64 debian' ]]; then
    printf 'agent_browser_version=1.2.3\nplaywright_version=4.5.6\n'
    return
  fi
  case $1 in
    docker) echo "$COMPOSE_VERSION" ;;
    install) cat >"$ROOT${!#}" ;;
    *) echo "$*" ;;
  esac
}
mkfs.ext4() {
  cat "$ROOT/etc/apt/sources.list.d/srv-updates.list"
  find "$ROOT" -printf '%P\n'
}
source ./build.sh
cat "$OUTPUT_DIR/manifest.txt"
`)
			cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "OUTPUT_DIR=" + dir, "ROOTFS_SIZE=1M"}
			if tc.env != "" {
				cmd.Env = append(cmd.Env, tc.env)
			}
			mirror := "https://deb.debian.org/debian"
			if tc.name == "orb" {
				mirror = "http://mirror.test/debian"
				cmd.Env = append(cmd.Env, "DEBIAN_MIRROR="+mirror)
			}
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("build: %v\n%s", err, out)
			}
			log := strings.ReplaceAll(string(out), dir, "")
			for _, entry := range []string{
				"deb " + mirror + " trixie-updates main",
				"deb https://security.debian.org/debian-security trixie-security main",
				"etc/systemd/system/srv-kvm.service",
				"enable systemd-resolved docker.socket fstrim.timer srv-kvm.service",
			} {
				if !strings.Contains(log, entry) {
					t.Errorf("missing %q:\n%s", entry, log)
				}
			}
			update := strings.Index(log, "apt-get update --error-on=any")
			upgrade := strings.Index(log, "apt-get upgrade")
			if update < 0 || upgrade <= update || strings.Index(log, "apt-get install") <= upgrade {
				t.Fatalf("expected update and upgrade before package installation:\n%s", log)
			}
			for _, entry := range []string{"agent_browser_version=1.2.3", "playwright_version=4.5.6"} {
				if strings.Contains(log, entry) != (tc.name == "orb") {
					t.Fatalf("unexpected browser tool manifest for %s:\n%s", tc.name, log)
				}
			}
			if !strings.Contains(log, "systemd-poweroff.service.d/10-srv-firecracker-exit.conf") {
				t.Fatal("missing shared poweroff override")
			}
			if !tc.want {
				if strings.Count(log, "wazuh") != 1 || !strings.Contains(log, "wazuh_agent=disabled") || strings.Contains(log, "ossec.conf") {
					t.Fatalf("expected only the disabled marker:\n%s", log)
				}
				return
			}
			for _, want := range []string{
				"packages.wazuh.com/", "--no-install-recommends /tmp/wazuh-agent.deb",
				"disable wazuh-agent.service", "/srv-wazuh-enroll.service",
				"wazuh-agent.service.d/10-srv-require-enrollment.conf",
				"/wazuh-enroll.sh", "/srv-wazuh.conf", "/srv-wazuh-state.conf", "/ossec.conf",
				"wazuh_agent_version=", "wazuh_package_sha256=",
			} {
				if !strings.Contains(log, want) {
					t.Errorf("missing %q:\n%s", want, log)
				}
			}
			if strings.Contains(log, "wazuh-owners") || strings.Contains(log, "arch-owners") {
				t.Errorf("installed Arch ownership units:\n%s", log)
			}
		})
	}
}
