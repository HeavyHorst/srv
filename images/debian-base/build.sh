#!/usr/bin/env bash
set -euo pipefail

# Arch hosts may omit sbin, but Debian's chroot tools (including depmod) use it.
export PATH="${PATH}:/usr/sbin:/sbin"

SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
OVERLAY="${SCRIPT_DIR}/../arch-base/overlay"
OUTPUT_DIR="${OUTPUT_DIR:-${SCRIPT_DIR}/out}"
ROOTFS_SIZE="${ROOTFS_SIZE:-4G}"
DEBIAN_MIRROR="${DEBIAN_MIRROR:-https://deb.debian.org/debian}"
KERNEL_IMAGE="${KERNEL_IMAGE:-}"
KERNEL_MODULES_DIR="${KERNEL_MODULES_DIR:-}"
WORK=""
PACKAGES=(systemd-sysv systemd-resolved curl git jq tmux
  openssh-client iproute2 iptables kmod docker.io docker-cli containerd
  bash-completion less procps iputils-ping)
# Keep the version and upstream linux/amd64 checksum together when updating.
COMPOSE_VERSION=5.8.1
COMPOSE_SHA256=cf2713394ca63900da5d00e0be12045634cea93a504e1ab2f2ae24eed7f2d359
WAZUH_VERSION=4.14.9-1
WAZUH_SHA256=20178fe13fa8fa4742dd3db3a19efaeed15faa79749fc47f606ca61a7ccad1f4

die() { echo "$*" >&2; exit 1; }
cleanup() {
  local status=$?
  trap - EXIT
  if [[ -n "$WORK" ]]; then
    # Never delete through a live bind mount if unmounting fails.
    if mountpoint -q "$WORK/rootfs/dev"; then
      umount -R "$WORK/rootfs/dev" || exit 1
    fi
    if mountpoint -q "$WORK/rootfs/proc"; then
      umount "$WORK/rootfs/proc" || exit 1
    fi
    rm -rf -- "$WORK"
  fi
  exit "$status"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

EXTERNAL_ONLY="${SRV_EXTERNAL_ONLY:-0}"
WAZUH_ENABLED="${SRV_WAZUH_AGENT:-1}"
[[ "$WAZUH_ENABLED" == 0 || "$WAZUH_ENABLED" == 1 ]] || die 'SRV_WAZUH_AGENT must be 0 or 1'
if [[ "${SRV_AMP_ORB:-0}" == 1 || "$EXTERNAL_ONLY" == 1 ]]; then
  WAZUH_ENABLED=0
fi
AUTHORIZED_KEYS="${SRV_ROOT_AUTHORIZED_KEYS:-}"
if [[ "$EXTERNAL_ONLY" == 1 ]]; then
  [[ "${SRV_AMP_ORB:-0}" != 1 ]] || die 'SRV_EXTERNAL_ONLY and SRV_AMP_ORB are mutually exclusive'
  [[ -z "$AUTHORIZED_KEYS" || -f "$AUTHORIZED_KEYS" ]] || die 'SRV_ROOT_AUTHORIZED_KEYS must name a readable file'
  PACKAGES+=(openssh-server)
elif [[ -n "$AUTHORIZED_KEYS" ]]; then
  die 'SRV_ROOT_AUTHORIZED_KEYS requires SRV_EXTERNAL_ONLY=1'
fi

[[ $(id -u) == 0 ]] || die 'run as root (debootstrap, chroot, device nodes and mounts require privileges)'
[[ $(uname -m) == x86_64 ]] || die 'only native amd64 builds are supported'
for cmd in debootstrap mkfs.ext4 chroot mount mountpoint umount systemctl \
  curl modinfo grep find truncate sha256sum; do
  command -v "$cmd" >/dev/null || die "missing required command: $cmd"
done
[[ -f "$KERNEL_IMAGE" ]] || die 'set KERNEL_IMAGE to the shared Arch builder vmlinux'
[[ -d "$KERNEL_MODULES_DIR" ]] || die 'set KERNEL_MODULES_DIR to its matching lib/modules/<release> directory'
KERNEL_MODULES_DIR="$(realpath "$KERNEL_MODULES_DIR")"
KERNEL_IMAGE="$(realpath "$KERNEL_IMAGE")"
KERNEL_RELEASE="$(basename "$KERNEL_MODULES_DIR")"
[[ "$KERNEL_RELEASE" =~ ^[0-9][A-Za-z0-9._+-]*$ ]] || die 'invalid kernel release directory name'
grep -aqF "Linux version $KERNEL_RELEASE " "$KERNEL_IMAGE" || die 'vmlinux release does not match the module directory'
MODULE="$(find "$KERNEL_MODULES_DIR" -type f \( -name '*.ko' -o -name '*.ko.xz' -o -name '*.ko.zst' \) -print -quit)"
[[ -n "$MODULE" ]] || die 'module tree contains no loadable modules'
[[ $(modinfo -F vermagic "$MODULE") == "$KERNEL_RELEASE "* ]] || die 'module vermagic does not match the kernel release'

mkdir -p "$OUTPUT_DIR"
OUTPUT_DIR="$(realpath "$OUTPUT_DIR")"
WORK="$(mktemp -d "$OUTPUT_DIR/.build.XXXXXX")"
ROOT="$WORK/rootfs"
# Debian Security uses HTTPS even when the bootstrap mirror uses HTTP.
debootstrap --arch=amd64 --variant=minbase --include=ca-certificates trixie "$ROOT" "$DEBIAN_MIRROR"
# Suppress package postinst service starts; these must not affect the host.
printf '#!/bin/sh\nexit 101\n' > "$ROOT/usr/sbin/policy-rc.d"
chmod 0755 "$ROOT/usr/sbin/policy-rc.d"
mount -t proc proc "$ROOT/proc"
mount --rbind /dev "$ROOT/dev"
mount --make-rslave "$ROOT/dev"
# Upgrade debootstrap's base packages too, before installing any guest tools.
install -d "$ROOT/etc/apt/sources.list.d"
cat > "$ROOT/etc/apt/sources.list.d/srv-updates.list" <<EOF
deb ${DEBIAN_MIRROR} trixie-updates main
deb https://security.debian.org/debian-security trixie-security main
EOF
chroot "$ROOT" /usr/bin/env DEBIAN_FRONTEND=noninteractive apt-get update --error-on=any
chroot "$ROOT" /usr/bin/env DEBIAN_FRONTEND=noninteractive apt-get upgrade -y --with-new-pkgs --no-install-recommends
chroot "$ROOT" /usr/bin/env DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends "${PACKAGES[@]}"
# Install the CLI plugin system-wide so root and Amp's user discover the same version.
curl -fsSL --retry 3 \
  "https://github.com/docker/compose/releases/download/v${COMPOSE_VERSION}/docker-compose-linux-x86_64" \
  -o "$WORK/docker-compose"
printf '%s  %s\n' "$COMPOSE_SHA256" "$WORK/docker-compose" | sha256sum -c -
install -D -m 0755 "$WORK/docker-compose" "$ROOT/usr/local/lib/docker/cli-plugins/docker-compose"
[[ $(chroot "$ROOT" docker compose version --short) == "$COMPOSE_VERSION" ]] || die 'Docker Compose plugin validation failed'
if [[ "${SRV_AMP_ORB:-0}" != 1 && "$EXTERNAL_ONLY" != 1 ]]; then
install -d "$ROOT/usr/share/keyrings" "$ROOT/etc/apt/sources.list.d"
curl -fsSL https://pkgs.tailscale.com/stable/debian/trixie.noarmor.gpg \
  -o "$ROOT/usr/share/keyrings/tailscale-archive-keyring.gpg"
echo 'deb [signed-by=/usr/share/keyrings/tailscale-archive-keyring.gpg] https://pkgs.tailscale.com/stable/debian trixie main' \
  > "$ROOT/etc/apt/sources.list.d/tailscale.list"
chroot "$ROOT" /usr/bin/env DEBIAN_FRONTEND=noninteractive apt-get update --error-on=any
chroot "$ROOT" /usr/bin/env DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends tailscale
fi

if [[ "${SRV_AMP_ORB:-0}" == 1 ]]; then
  (
    guest_script="$(mktemp "$ROOT/root/prepare-amp.XXXXXX")"
    trap 'rm -f "$guest_script"' EXIT
    install -D -m 0755 "$SCRIPT_DIR/../../contrib/amp/orbs/install-runtime.py" "$ROOT/usr/local/lib/srv/install-amp-runtime.py"
    install -o root -g root -m 0700 "$SCRIPT_DIR/../../contrib/amp/orbs/prepare-guest.sh" "$guest_script"
    chroot "$ROOT" /bin/bash "${guest_script#"$ROOT"}"
  )
  chroot "$ROOT" /bin/bash -s -- x86_64 debian < "$SCRIPT_DIR/../install-tools.sh" > "$WORK/tools.txt"
fi

install -d "$ROOT/lib/modules/$KERNEL_RELEASE"
cp -a "$KERNEL_MODULES_DIR/." "$ROOT/lib/modules/$KERNEL_RELEASE/"
rm -f "$ROOT/lib/modules/$KERNEL_RELEASE/"{build,source}
chroot "$ROOT" depmod "$KERNEL_RELEASE"
# Only copy shared guest settings. The Arch package needs extra ownership units
# and a tmpfiles mask that do not apply to the Debian package.
for path in etc/modules-load.d/docker.conf etc/sysctl.d/99-docker.conf \
  etc/systemd/journald.conf.d/10-serial-console.conf etc/systemd/system/srv-bootstrap.service \
  etc/systemd/system/srv-kvm.service \
  etc/systemd/system/systemd-poweroff.service.d/10-srv-firecracker-exit.conf; do
  install -D -m 0644 "$OVERLAY/$path" "$ROOT/$path"
done
install -D -m 0755 "$OVERLAY/usr/local/lib/srv/bootstrap.sh" "$ROOT/usr/local/lib/srv/bootstrap.sh"
install -d "$ROOT/var/lib/srv"
if [[ "$WAZUH_ENABLED" == 1 ]]; then
  curl -fsSL --retry 3 \
    "https://packages.wazuh.com/4.x/apt/pool/main/w/wazuh-agent/wazuh-agent_${WAZUH_VERSION}_amd64.deb" \
    -o "$ROOT/tmp/wazuh-agent.deb"
  printf '%s  %s\n' "$WAZUH_SHA256" "$ROOT/tmp/wazuh-agent.deb" | sha256sum -c -
  chroot "$ROOT" /usr/bin/env DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends /tmp/wazuh-agent.deb net-tools
  rm "$ROOT/tmp/wazuh-agent.deb"
  systemctl --root="$ROOT" disable wazuh-agent.service
  [[ ! -s "$ROOT/var/ossec/etc/client.keys" ]] || die 'unexpected Wazuh identity in base image'
  for path in etc/tmpfiles.d/srv-wazuh.conf etc/systemd/system/srv-wazuh-enroll.service \
    etc/systemd/system/wazuh-agent.service.d/10-srv-require-enrollment.conf; do
    install -D -m 0644 "$OVERLAY/$path" "$ROOT/$path"
  done
  install -D -m 0755 "$OVERLAY/usr/local/lib/srv/wazuh-enroll.sh" "$ROOT/usr/local/lib/srv/wazuh-enroll.sh"
  chroot "$ROOT" install -o root -g wazuh -m 0660 /dev/stdin /var/ossec/etc/ossec.conf < "$OVERLAY/var/ossec/etc/ossec.conf"
  # Template cleanup removes per-agent state. Unlike Arch, the Debian package
  # has no tmpfiles rules to recreate these directories on the clone's first boot.
  install -m 0644 /dev/stdin "$ROOT/etc/tmpfiles.d/srv-wazuh-state.conf" <<'STATE'
d /var/ossec/queue/rids            0750 wazuh wazuh -
d /var/ossec/queue/diff            0750 wazuh wazuh -
d /var/ossec/queue/fim/db          0750 wazuh wazuh -
d /var/ossec/queue/syscollector/db 0750 wazuh wazuh -
d /var/ossec/queue/sockets         0770 wazuh wazuh -
d /var/ossec/queue/alerts          0770 wazuh wazuh -
d /var/ossec/queue/logcollector    0750 wazuh wazuh -
d /var/ossec/var/run               0770 root  wazuh -
d /var/ossec/logs/wazuh            0750 wazuh wazuh -
STATE
fi
systemctl --root="$ROOT" enable systemd-resolved docker.socket fstrim.timer srv-kvm.service
if [[ "${SRV_AMP_ORB:-0}" == 1 ]]; then
  install -D -m 0755 "$SCRIPT_DIR/../../contrib/amp/orbs/guest-agent.py" "$ROOT/usr/local/lib/srv/orb-guest.py"
  install -D -m 0644 "$SCRIPT_DIR/../../contrib/amp/orbs/srv-orb-guest.service" "$ROOT/etc/systemd/system/srv-orb-guest.service"
  install -D -m 0644 "$SCRIPT_DIR/../../contrib/amp/orbs/fstrim.timer.conf" "$ROOT/etc/systemd/system/fstrim.timer.d/orb.conf"
  install -D -m 0644 "$SCRIPT_DIR/../../contrib/amp/orbs/srv-orb-trim.service" "$ROOT/etc/systemd/system/srv-orb-trim.service"
  rm -f "$ROOT/etc/systemd/system/srv-bootstrap.service"
  systemctl --root="$ROOT" mask srv-bootstrap.service
  systemctl --root="$ROOT" enable srv-orb-guest.service srv-orb-trim.service
elif [[ "$EXTERNAL_ONLY" == 1 ]]; then
  # No Tailscale; bootstrap generates per-guest SSH host keys and starts sshd.
  rm -f "$ROOT"/etc/ssh/ssh_host_*
  install -D -m 0644 /dev/stdin "$ROOT/etc/ssh/sshd_config.d/10-srv.conf" <<'SSHD'
PermitRootLogin prohibit-password
PasswordAuthentication no
KbdInteractiveAuthentication no
SSHD
  if [[ -n "$AUTHORIZED_KEYS" ]]; then
    install -D -o root -g root -m 0600 "$AUTHORIZED_KEYS" "$ROOT/root/.ssh/authorized_keys"
    chmod 0700 "$ROOT/root/.ssh"
  fi
  systemctl --root="$ROOT" enable srv-bootstrap
  systemctl --root="$ROOT" disable ssh.service ssh.socket 2>/dev/null || true
else
  systemctl --root="$ROOT" enable tailscaled srv-bootstrap
fi
systemctl --root="$ROOT" disable docker.service containerd.service
systemctl --root="$ROOT" mask getty.target getty@.service serial-getty@.service \
  systemd-udevd.service systemd-udevd-control.socket systemd-udevd-kernel.socket \
  systemd-udev-trigger.service systemd-udev-settle.service systemd-hwdb-update.service
systemctl --root="$ROOT" set-default multi-user.target
# debootstrap copies the build host's /etc/hostname; guests must not inherit it.
rm -f "$ROOT/usr/sbin/policy-rc.d" "$ROOT/etc/resolv.conf" "$ROOT/etc/hostname" "$ROOT/var/lib/dbus/machine-id"
ln -s /run/systemd/resolve/stub-resolv.conf "$ROOT/etc/resolv.conf"
truncate -s 0 "$ROOT/etc/machine-id"
chroot "$ROOT" apt-get clean
rm -rf "$ROOT/var/lib/apt/lists/"*
chroot "$ROOT" dpkg-query -W > "$WORK/packages.txt"
umount -R "$ROOT/dev"
umount "$ROOT/proc"

# Populate ext4 directly from the staging tree: no partition table or initramfs.
truncate -s "$ROOTFS_SIZE" "$WORK/rootfs-base.img"
mkfs.ext4 -q -F -L srv-root -d "$ROOT" "$WORK/rootfs-base.img"
cp "$KERNEL_IMAGE" "$WORK/vmlinux"
{
  echo 'distribution=debian'
  echo 'release=13'
  echo 'suite=trixie'
  echo 'arch=amd64'
  echo "kernel_release=$KERNEL_RELEASE"
  echo "debian_mirror=$DEBIAN_MIRROR"
  echo "rootfs_size=$ROOTFS_SIZE"
  echo "docker_compose_version=$COMPOSE_VERSION"
  echo "docker_compose_sha256=$COMPOSE_SHA256"
  if [[ "$WAZUH_ENABLED" == 1 ]]; then
    echo "wazuh_agent_version=$WAZUH_VERSION"
    echo "wazuh_package_sha256=$WAZUH_SHA256"
  else
    echo 'wazuh_agent=disabled'
  fi
  if [[ "${SRV_AMP_ORB:-0}" == 1 ]]; then
    echo 'srv_amp_orb=1'
    cat "$WORK/tools.txt"
  fi
  if [[ "$EXTERNAL_ONLY" == 1 ]]; then
    echo 'srv_guest_network=external-only'
  fi
  (cd "$WORK" && sha256sum vmlinux rootfs-base.img)
  cat "$WORK/packages.txt"
} > "$WORK/manifest.txt"
for artifact in vmlinux rootfs-base.img manifest.txt; do
  mv "$WORK/$artifact" "$OUTPUT_DIR/$artifact"
done
echo "built Debian 13 artifacts in $OUTPUT_DIR"
