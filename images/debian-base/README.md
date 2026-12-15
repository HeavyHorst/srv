# Debian 13 guest image

Builds a native **amd64 Debian 13 (trixie)** ext4 development guest with
`debootstrap --variant=minbase`. Outputs are `vmlinux`, `rootfs-base.img`, and
`manifest.txt` (kernel release, artifact SHA-256 hashes and installed package
versions). No partition table, bootloader or initramfs is needed.

The regular image is smaller in scope than Arch: systemd, systemd-resolved,
Tailscale, Docker (Debian's docker.io/docker-cli), Compose, git, curl, jq, tmux,
openssh-client, iproute2, iptables, kmod and basic shell utilities. It does **not**
include Arch's language toolchains, editors, Chromium, agent-browser, Pi or
OpenCode. Install project-specific tools with apt or `.agents/setup`; the Amp
runner installs Amp separately unless you opt into native Amp orb preparation
below. SSH access uses Tailscale SSH, not an sshd.

The builder installs the upstream **Docker Compose v5.8.1** plugin at
`/usr/local/lib/docker/cli-plugins/docker-compose`. It checks `docker compose
version` without starting a daemon and records the version and SHA-256 in
`manifest.txt`. Update the version and checksum together.

## Wazuh agent

Regular Debian 13 images include the official `wazuh-agent` 4.14.9-1 amd64
package. The builder downloads it from `packages.wazuh.com`, checks its SHA-256
before installation and records the version and checksum in `manifest.txt`.
It does not add a Wazuh APT repository. Update the version and checksum together
when rebuilding the image.

The agent starts disabled, with no manager address or identity. An admin can
run `ssh srv wazuh enable <name>` for a tailnet VM when the controller has
[Wazuh enrollment configured](../arch-base/README.md#wazuh-agent). The guest
uses the same enrollment script and startup check as Arch. Debian's package
sets file ownership itself.

Orb and external-only images omit Wazuh. Set `SRV_WAZUH_AGENT=0` to omit it
from a regular image too. In all three cases the manifest records
`wazuh_agent=disabled`.

## Host requirements

Use a trusted, native x86_64 Linux host with root, chroot, device-node creation
and mount privileges (CAP_SYS_ADMIN). An unprivileged container is insufficient;
a container must be privileged and have working mount propagation. Build only
trusted inputs: package maintainer scripts execute as root in a chroot, which
is not a security boundary. Allow several GB of staging space in addition to
the sparse image, and network access to Debian, pkgs.tailscale.com, GitHub and
its release-asset redirects.

On Debian 12/13 or Ubuntu:

```bash
sudo apt-get update
sudo apt-get install debootstrap debian-archive-keyring e2fsprogs kmod \
  curl ca-certificates systemd util-linux coreutils findutils grep
```

An older debootstrap must support `trixie`. No loop device is required for the
Debian build itself: `mkfs.ext4 -d` populates the image from a staging tree.
The build temporarily mounts proc and a slave bind of /dev for package setup.
Exit/signal traps unmount and delete staging; if unmount fails, staging is left
in place rather than deleting files through a live mount. Existing output
artifacts are replaced only after the image has been constructed successfully.

## Reuse the shared kernel AND modules

First run the existing [Arch builder](../arch-base/README.md), or use its already
completed output and retained kernel work directory. Do not use Debian's stock
kernel packages: srv needs the custom built-in virtio/ext4 boot path and Docker
modules. A matching version string alone does not prove identical kernel config
or symbol CRCs: always take the kernel and module tree from the **same build**.
The builder checks the vmlinux release banner and a module's vermagic, requires
real .ko files, and regenerates depmod metadata in Debian.

If you built natively on Arch and kept the kernel build directory, export the
modules from the repository root (adjust 7.3.9 if that build used another
KERNEL_VERSION):

```bash
kernel_work="$PWD/images/arch-base/out/work/linux-7.3.9"
module_stage=$(mktemp -d)
kernel_release=$(cat "$kernel_work/include/config/kernel.release")
kernel_image="$kernel_work/vmlinux"
sudo make -C "$kernel_work" INSTALL_MOD_PATH="$module_stage" modules_install
```

`modules_install` does not rebuild the kernel; it requires the original built
modules and make/toolchain utilities used by Arch.
`kernel_work/vmlinux` is the exact kernel copied to the Arch output at build time.

If you built Arch in a container, extract the installed modules from the finished
Arch image on the host. This also works for native builds and needs mount/loop
privileges but no compiler. Use the output directory from that Arch build:

```bash
arch_output="$PWD/images/arch-base/out"
module_stage=$(mktemp -d)
sudo bash -s -- "$module_stage" "$arch_output" <<'EOF'
set -euo pipefail
stage=$1
mnt=$(mktemp -d)
trap 'umount "$mnt" && rmdir "$mnt"' EXIT
mount -o loop,ro "$2/rootfs-base.img" "$mnt"
mkdir -p "$stage/lib/modules"
cp -a "$mnt/lib/modules/." "$stage/lib/modules/"
EOF
# Substitute the release directory copied above, e.g. 7.3.9:
kernel_release=7.3.9
kernel_image="$arch_output/vmlinux"
```

For a KVM-enabled Debian image, run this check after staging the modules and
before invoking `build.sh`. All three results must be files in the staged module tree:

```bash
(
  set -e
  for module in kvm kvm_intel kvm_amd; do
    file=$(sudo modinfo -b "$module_stage" -k "$kernel_release" -F filename "$module")
    if [[ "$file" != "$module_stage/lib/modules/$kernel_release/"* || ! -f "$file" ]]; then
      printf 'Not a staged module file for %s: %s\n' "$module" "$file" >&2
      exit 1
    fi
    printf '%s\n' "$file"
  done
)
```

If a module is missing, stop and stage a fresh module tree from the build that
produced your `vmlinux`. This check confirms the modules are present; it does not
prove that the tree and kernel came from the same build.

Build the Debian image with the staged module tree:

```bash
sudo env KERNEL_IMAGE="$kernel_image" \
  KERNEL_MODULES_DIR="$module_stage/lib/modules/$kernel_release" \
  ./images/debian-base/build.sh
```

Remove the temporary staging directory when you no longer need it for image builds.

## External-only guest image

`SRV_EXTERNAL_ONLY=1` builds an image for [external-only guests](../../docs/networking/overview.md#external-only-guests). It has no Tailscale. It has an OpenSSH server that allows only key-based root login, and it ships without host keys: each guest generates its own on first boot. Set `SRV_ROOT_AUTHORIZED_KEYS=/path/to/authorized_keys` to install root's authorized keys. Otherwise, provide keys some other way before you rely on SSH. The manifest gains `srv_guest_network=external-only`. This variant cannot be combined with `SRV_AMP_ORB=1`.

## Optional native Amp orb preparation

Set `SRV_AMP_ORB=1` alongside the required kernel inputs:

```bash
sudo env SRV_AMP_ORB=1 KERNEL_IMAGE="$kernel_image" \
  KERNEL_MODULES_DIR="$module_stage/lib/modules/$kernel_release" \
  ./images/debian-base/build.sh
```

Defaults are unchanged. The shared
[`prepare-guest.sh`](../../contrib/amp/orbs/prepare-guest.sh) runs as root inside
the chroot before DNS rewriting and cleanup. It installs the
[custom-image prerequisites](https://ampcode.com/docs/orbs/self-hosted):
Bash/coreutils/util-linux, CA certificates, glibc, git, Node.js (checked to be
18 or later), tmux, curl, sudo, ripgrep, gh and openssh-client. User/group `user`
gets writable `/home/user` and passwordless sudo. Amp is installed as that user
under `/home/user/.amp`; `/usr/local/bin/amp` links to the writable CLI so runtime
self-updates can replace it. The manifest gains `srv_amp_orb=1`, and its package
inventory includes the extra Debian packages.

Debian Orbs also include Chromium and its sandbox from Debian, the native
`agent-browser` CLI with matching skills, and Playwright for Node.js with
`@playwright/test`. The builder resolves the latest stable agent-browser
release on GitHub and the latest
`@playwright/test` release on npm at build time. It matches the skills and
Playwright packages to those versions, checks GitHub's SHA-256 and npm's SHA-512
digests, and records both versions in `manifest.txt`. Regular Debian VMs omit
these browser tools.

Run `agent-browser open http://localhost:3000` as `user`. For a standalone
CommonJS test, save the following as `browser.spec.js` and run `playwright test`.
Both tools use the system Chromium. Playwright needs the explicit path because
the image does not download its bundled browsers. Project dependencies take
precedence over the system Node packages.

```js
const { test, expect } = require('@playwright/test');
test.use({ launchOptions: { executablePath: '/usr/bin/chromium' } });
test('browser', async ({ page }) => {
  await page.setContent('<button>Start</button>');
  await expect(page.getByRole('button')).toHaveText('Start');
});
```

Allow build-time access to ampcode.com/static.ampcode.com for the current,
unpinned installer and CLI. No login, tokens, repository checkout or project
setup is baked in. Orb builds omit Tailscale and disable native srv enrollment.
A host-only vsock agent configures DNS and starts `/usr/local/bin/amp orb bootstrap`
through systemd as user/group `user`, with `HOME=/home/user` and runtime-only
credentials. Preparation does not start bootstrap. Ordinary builds retain native
MMDS/Tailscale behavior. Projects may install optional Tailscale in `.agents/setup`
and authenticate it in `.agents/resume`; see the [Orb guide](../../docs/examples/amp-orbs.md).

Desktop is included alongside Portal and Terminal dependencies. Preparation
fetches `/opt/amp-wayland` from a SHA-256-pinned layer of the official Linux amd64
Amp image and verifies it before extraction. It installs Xwayland, D-Bus,
PulseAudio, FFmpeg, fonts, foot, swaybg and the graphics libraries needed by the
bundle. Allow build-time access to `us-central1-docker.pkg.dev` and its blob
redirects; no Docker daemon or image tooling is needed. This increases the image's
installed size; raise `ROOTFS_SIZE` if adding further tools exceeds the default.

`/etc/amp-orb.env` supplies program paths to bootstrap and login shells. Private
RPATHs resolve bundled libraries without changing other applications' libraries.
The layer digest is saved in `/opt/amp-wayland/srv-layer.sha256`; preparation
checks runtime libraries and executable versions. Register the resulting image
under any srv catalog name (for example `amp-orb-desktop`) and set the provider's
`ORB_IMAGE` and `SRV_ORB_IMAGE` to that name, or use
`orb new NAME --image amp-orb-desktop` directly (not plain `new`).

Preparation also verifies and installs selected assets from the official Amp
runtime, then enables its environment watcher. The watcher starts an independent
executor when Amp supplies its environment. srv owns bootstrap in
`amp-control.slice`; the executor launches workloads into `amp-workload.slice`.
See [runtime ownership and validation limits](../../docs/examples/amp-orbs.md#executor-and-workload-runtime).
The [runtime installer](../../contrib/amp/orbs/install-runtime.py) defines the
checksum pin and asset allowlist.

Real srv/KVM registration, CLI updates, Desktop/Tunnel operation, and wake-up
still require host validation. Ordinary Amp pauses save RAM. Project snapshot
pauses stop a running source and retain only its disk in the template.
RAM resume can preserve independent workloads. Validate authenticated Amp
fresh-token behavior and Desktop continuity on your host.

## Install and configure

Use the fixed path below only for an initial install. For a rebuild, install
all three artifacts into a new image directory and follow the
[golden rootfs rollout](../../docs/reference/operations.md#golden-rootfs-rollout).
Do not overwrite a kernel that existing guests may still boot. To update those
guests, use the [kernel and module upgrade](../../docs/reference/operations.md#kernel-rollout-for-existing-guests).

```bash
sudo install -d /var/lib/srv/images/debian-base
sudo cp --sparse=always images/debian-base/out/rootfs-base.img \
  /var/lib/srv/images/debian-base/rootfs-base.img
sudo install -m 0644 images/debian-base/out/vmlinux \
  images/debian-base/out/manifest.txt /var/lib/srv/images/debian-base/
```

Register these paths as `debian-13` in `SRV_IMAGES_FILE` (see
[image configuration](../../docs/reference/configuration.md#guest-artifacts)),
restart `srv.service` if it is already running, then create guests with
`ssh srv new demo --image debian-13`. Keep the runtime
base rootfs on the reflink-capable filesystem used for srv instance storage.

Optional build variables: `OUTPUT_DIR` (default `images/debian-base/out`),
`ROOTFS_SIZE` (default `4G`, must fit installed contents), `DEBIAN_MIRROR`
(default `https://deb.debian.org/debian`), plus required `KERNEL_IMAGE` and
`KERNEL_MODULES_DIR`. Output includes a package/version inventory, but upstream
Debian and Tailscale repositories change: this is a repeatable build recipe,
**not a bit-for-bit reproducible or snapshot-pinned image**. All builds use Debian
main, `trixie-updates` and `trixie-security`. The builder upgrades the base
system before installing guest tools. Regular tailnet VMs add Tailscale stable.
Operators manage security updates after the build.

## Guest contract and limitations

The builder reads `../arch-base/overlay/etc/` and the bootstrap script directly;
there is no duplicated bootstrap implementation or Arch overlay modification.
It shares MMDS enrollment, transient hostname, resolved stub/MagicDNS, provider
gateway configuration, serial journaling, Docker module/sysctl setup and the
Firecracker poweroff override. Bootstrap may write provider configs even though
the associated optional agent binaries are not installed. Docker is socket
activated; containerd starts when Docker needs it. Getty and udev are masked,
as in Arch; the shared kernel and its devtmpfs supply guest devices. Fresh
machine IDs are generated on boot. No Tailscale identity is baked into the image.

Full runtime validation needs an srv/Firecracker-capable KVM host, MMDS and a
Tailscale enrollment. Check enrollment/serial logs, DNS, `docker run --rm
hello-world`, and runner registration there before production use. Rebuild the
rootfs after shared overlay changes, and distribute kernel/rootfs as a pair.
