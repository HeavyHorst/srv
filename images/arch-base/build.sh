#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
OUTPUT_DIR="${OUTPUT_DIR:-${SCRIPT_DIR}/out}"
WORK_DIR="${WORK_DIR:-${OUTPUT_DIR}/work}"
ROOTFS_MOUNT_DIR="${WORK_DIR}/rootfs"

ARCH="${ARCH:-x86_64}"
ROOTFS_SIZE="${ROOTFS_SIZE:-10G}"
ROOTFS_LABEL="${ROOTFS_LABEL:-srv-root}"
# Pinned guest kernel tested with both Arch and Debian rootfs images.
KERNEL_VERSION="${KERNEL_VERSION:-7.3.1}"
FIRECRACKER_CONFIG_VERSION="${FIRECRACKER_CONFIG_VERSION:-6.1}"
FIRECRACKER_CONFIG_REVISION="6ea6634994fa13473a0a8b61094989b6131f40d3"
PI_VERSION="${PI_VERSION:-0.70.2}"
AGENT_BROWSER_VERSION="${AGENT_BROWSER_VERSION:-0.32.0}"

KERNEL_TARBALL="${WORK_DIR}/linux-${KERNEL_VERSION}.tar.xz"
KERNEL_SOURCE_DIR="${WORK_DIR}/linux-${KERNEL_VERSION}"
FIRECRACKER_CONFIG_PATH="${WORK_DIR}/microvm-kernel-ci-${ARCH}-${FIRECRACKER_CONFIG_VERSION}-${FIRECRACKER_CONFIG_REVISION}.config"
KERNEL_TARBALL_URL="${KERNEL_TARBALL_URL:-https://cdn.kernel.org/pub/linux/kernel/v${KERNEL_VERSION%%.*}.x/linux-${KERNEL_VERSION}.tar.xz}"
FIRECRACKER_CONFIG_URL="${FIRECRACKER_CONFIG_URL:-https://raw.githubusercontent.com/firecracker-microvm/firecracker/${FIRECRACKER_CONFIG_REVISION}/resources/guest_configs/microvm-kernel-ci-${ARCH}-${FIRECRACKER_CONFIG_VERSION}.config}"

VMLINUX_OUTPUT="${OUTPUT_DIR}/vmlinux"
ROOTFS_OUTPUT="${OUTPUT_DIR}/rootfs-base.img"
MANIFEST_OUTPUT="${OUTPUT_DIR}/manifest.txt"
PACMAN_CONFIG_PATH="${WORK_DIR}/pacman.conf"
PACMAN_HOOKS_DIR="${WORK_DIR}/pacman-hooks"
KERNEL_RELEASE=""
TAILSCALE_VERSION=""
# Native guests ship the Wazuh agent built from images/arch-base/packages/wazuh-agent,
# whose PKGBUILD verifies the signed upstream tag. The package file is pinned
# by SHA-256: rebuilding it means updating WAZUH_PACKAGE_PINNED_SHA256 here.
# Orb images omit the agent; SRV_WAZUH_AGENT=0 omits it from a native image
# too, for development and emergency builds, and the manifest records that.
SRV_WAZUH_AGENT="${SRV_WAZUH_AGENT:-1}"
WAZUH_AGENT_ENABLED=1
if [[ "${SRV_AMP_ORB:-0}" == 1 || "${SRV_WAZUH_AGENT}" == 0 ]]; then
	WAZUH_AGENT_ENABLED=0
fi
WAZUH_AGENT_VERSION="4.14.9"
WAZUH_SOURCE_COMMIT="bed556db3f4f535cb3a585f3d9e7f35a6acf0f58"
# Rootless clean build in archlinux:base-devel@sha256:97119fd9e21219b02b3c14ba256c9d3c0d031d07fc26c836c41ed793beeb5b74.
# Builds are not byte-reproducible (build date, OpenSSL build stamp), so this
# names one stored artifact rather than any build of the recipe.
WAZUH_PACKAGE_PINNED_SHA256="19a2b75facf36849572dc14391125d2ac9cf0b1cb767b9d9378e17d781cead0f"
WAZUH_PACKAGE_RELEASE="${WAZUH_AGENT_VERSION}-1"
# The stored artifact lives at a stable path on the build host (README: Wazuh
# agent); WAZUH_PACKAGE overrides it, and the pin above still applies.
WAZUH_PACKAGE="${WAZUH_PACKAGE:-/srv/artifacts/wazuh-agent/${WAZUH_PACKAGE_RELEASE}/wazuh-agent-${WAZUH_PACKAGE_RELEASE}-x86_64.pkg.tar.zst}"
WAZUH_INSTALLED_VERSION=""
WAZUH_PACKAGE_SHA256=""

ROOTFS_PACKAGES=(
	base
	ca-certificates
	chromium
	curl
	fd
	docker
	docker-compose
	gcc
	git
	go
	gopls
	iproute2
	iptables-nft
	jq
	kmod
	lua-language-server
	neovim
	opencode
	odin
	odinfmt
	ols
	perf
	ripgrep
	shfmt
	stylua
	tree-sitter-cli
	valgrind
)
if [[ "${SRV_AMP_ORB:-0}" != 1 ]]; then
	ROOTFS_PACKAGES+=(tailscale)
fi
if [[ "${WAZUH_AGENT_ENABLED}" == 1 ]]; then
	# libelf is the one wazuh-agent dependency outside base; it is installed here
	# so the local package installs without consulting repositories. net-tools
	# provides the netstat rootcheck uses for its port check.
	ROOTFS_PACKAGES+=(libelf net-tools)
fi

LOOP_DEVICE=""

require_root() {
	if [[ "$(id -u)" -ne 0 ]]; then
		echo "run this script as root so it can mount the rootfs and run pacstrap" >&2
		exit 1
	fi
}

require_commands() {
	local missing=()
	local cmd
	for cmd in \
		bc \
		arch-chroot \
		bison \
		curl \
		depmod \
		flex \
		gcc \
		losetup \
		make \
		mkfs.ext4 \
		mount \
		mountpoint \
		nproc \
		pacstrap \
		perl \
		rsync \
		sha256sum \
		systemctl \
		tar \
		truncate \
		tune2fs \
		umount; do
		if ! command -v "${cmd}" >/dev/null 2>&1; then
			missing+=("${cmd}")
		fi
	done
	if [[ "${#missing[@]}" -gt 0 ]]; then
		echo "missing required commands: ${missing[*]}" >&2
		echo "on Arch, install arch-install-scripts, base-devel, bc, e2fsprogs, rsync, and curl" >&2
		exit 1
	fi
}

cleanup() {
	set +e
	detach_rootfs lazy
}

detach_loop_device() {
	local attempt
	if [[ -z "${LOOP_DEVICE}" ]]; then
		return
	fi
	for attempt in {1..20}; do
		if losetup -d "${LOOP_DEVICE}" 2>/dev/null; then
			LOOP_DEVICE=""
			return
		fi
		if command -v udevadm >/dev/null 2>&1; then
			udevadm settle >/dev/null 2>&1 || true
		fi
		sleep 0.2
	done
	losetup -d "${LOOP_DEVICE}"
	LOOP_DEVICE=""
}

# detach_rootfs unmounts the image before write_manifest hashes it. A lazy
# unmount would leave the filesystem live while it is hashed, so only the
# error-path cleanup (argument "lazy") may fall back to one.
detach_rootfs() {
	local gnupg="${ROOTFS_MOUNT_DIR}/etc/pacman.d/gnupg"
	if mountpoint -q "${ROOTFS_MOUNT_DIR}"; then
		# pacstrap -K leaves gpg-agent and keyboxd running on the guest keyring,
		# holding the mount busy.
		if [[ -d "${gnupg}" ]] && command -v gpgconf >/dev/null 2>&1; then
			gpgconf --homedir "${gnupg}" --kill all || true
		fi
		if ! umount -R "${ROOTFS_MOUNT_DIR}"; then
			if [[ "${1:-}" != lazy ]]; then
				echo "cannot unmount ${ROOTFS_MOUNT_DIR}; refusing to hash a live rootfs" >&2
				exit 1
			fi
			umount -Rl "${ROOTFS_MOUNT_DIR}"
		fi
	fi
	detach_loop_device
}

fetch() {
	local url="$1"
	local dest="$2"
	if [[ -f "${dest}" ]]; then
		return
	fi
	install -d "$(dirname -- "${dest}")"
	curl -fsSL "${url}" -o "${dest}.tmp"
	mv "${dest}.tmp" "${dest}"
}

kernel_jobs() {
	local cpu_jobs mem_kib mem_jobs
	if [[ -n "${KERNEL_JOBS:-}" ]]; then
		echo "${KERNEL_JOBS}"
		return
	fi

	cpu_jobs="$(nproc)"
	mem_kib="$(awk '/MemAvailable:/ { print $2; found=1; exit } /MemTotal:/ { print $2; exit }' /proc/meminfo)"
	# Keep kernel builds conservative: one job per ~2 GiB of available RAM.
	mem_jobs=$(( mem_kib / 2097152 ))
	if (( mem_jobs < 1 )); then
		mem_jobs=1
	fi
	if (( mem_jobs < cpu_jobs )); then
		echo "${mem_jobs}"
		return
	fi
	echo "${cpu_jobs}"
}

write_pacman_config() {
	rm -rf "${PACMAN_HOOKS_DIR}"
	install -d "${PACMAN_HOOKS_DIR}"
	# The guest boots our separately built vmlinux, so suppress mkinitcpio hooks
	# from the host environment during pacstrap.
	ln -sf /dev/null "${PACMAN_HOOKS_DIR}/90-mkinitcpio-install.hook"
	cat >"${PACMAN_CONFIG_PATH}" <<EOF
[options]
Architecture = auto
CheckSpace
SigLevel = Required DatabaseOptional
LocalFileSigLevel = Optional
ParallelDownloads = 5
HookDir = ${PACMAN_HOOKS_DIR}

[core]
Include = /etc/pacman.d/mirrorlist

[extra]
Include = /etc/pacman.d/mirrorlist

[multilib]
Include = /etc/pacman.d/mirrorlist
EOF
}

require_kernel_config() {
	local kernel_config="$1"
	local pattern="$2"
	local description="$3"
	if grep -Eq "^${pattern}$" "${kernel_config}"; then
		return
	fi
	echo "kernel config is missing ${description}; expected ${pattern}" >&2
	exit 1
}

validate_kernel_config() {
	local kernel_config="$1"
	# srv boots without an initramfs. Keep the Firecracker PCI virtio root-disk
	# path built into the kernel so guests can mount /dev/vda when Firecracker is
	# launched with --enable-pci.
	require_kernel_config "${kernel_config}" 'CONFIG_ACPI=y' 'ACPI support'
	require_kernel_config "${kernel_config}" 'CONFIG_PCI=y' 'PCI core support'
	require_kernel_config "${kernel_config}" 'CONFIG_PCI_MSI=y' 'PCI MSI support'
	require_kernel_config "${kernel_config}" 'CONFIG_PCI_MMCONFIG=y' 'PCI MMCONFIG support'
	require_kernel_config "${kernel_config}" 'CONFIG_PCIEPORTBUS=y' 'PCIe port bus support'
	# Newer kernels removed this symbol; require it only where it exists.
	if grep -q '^config BLK_MQ_PCI$' "${KERNEL_SOURCE_DIR}/block/Kconfig"; then
		require_kernel_config "${kernel_config}" 'CONFIG_BLK_MQ_PCI=y' 'block multiqueue PCI helpers'
	fi
	require_kernel_config "${kernel_config}" 'CONFIG_VIRTIO=y' 'virtio core support'
	require_kernel_config "${kernel_config}" 'CONFIG_VIRTIO_PCI=y' 'virtio PCI transport'
	require_kernel_config "${kernel_config}" 'CONFIG_VIRTIO_BLK=y' 'virtio block support'
	require_kernel_config "${kernel_config}" 'CONFIG_VIRTIO_NET=y' 'virtio network support'
	# Docker on Arch uses the iptables-nft userspace, so the guest kernel needs
	# both the nf_tables family implementations and the classic xtables pieces.
	require_kernel_config "${kernel_config}" 'CONFIG_MODULES=y' 'loadable module support'
	require_kernel_config "${kernel_config}" 'CONFIG_KVM=m' 'guest KVM host support'
	require_kernel_config "${kernel_config}" 'CONFIG_KVM_INTEL=m' 'Intel KVM support'
	require_kernel_config "${kernel_config}" 'CONFIG_KVM_AMD=m' 'AMD KVM support'
	require_kernel_config "${kernel_config}" 'CONFIG_NETFILTER=y' 'the netfilter core'
	require_kernel_config "${kernel_config}" 'CONFIG_NF_CONNTRACK=[ym]' 'connection tracking'
	require_kernel_config "${kernel_config}" 'CONFIG_NF_CT_NETLINK=[ym]' 'conntrack netlink support'
	require_kernel_config "${kernel_config}" 'CONFIG_NF_NAT=[ym]' 'core NAT support'
	require_kernel_config "${kernel_config}" 'CONFIG_NF_TABLES=y' 'the nf_tables core'
	require_kernel_config "${kernel_config}" 'CONFIG_NF_TABLES_IPV4=y' 'IPv4 nf_tables support'
	require_kernel_config "${kernel_config}" 'CONFIG_NF_TABLES_IPV6=y' 'IPv6 nf_tables support'
	require_kernel_config "${kernel_config}" 'CONFIG_NF_TABLES_INET=y' 'mixed inet nf_tables support'
	require_kernel_config "${kernel_config}" 'CONFIG_NFT_COMPAT=[ym]' 'nf_tables xtables compatibility'
	require_kernel_config "${kernel_config}" 'CONFIG_NFT_CT=[ym]' 'nf_tables conntrack expressions'
	require_kernel_config "${kernel_config}" 'CONFIG_NFT_MASQ=[ym]' 'nf_tables masquerade support'
	require_kernel_config "${kernel_config}" 'CONFIG_NFT_NAT=[ym]' 'nf_tables NAT expressions'
	require_kernel_config "${kernel_config}" 'CONFIG_NFT_REDIR=[ym]' 'nf_tables redirect support'
	require_kernel_config "${kernel_config}" 'CONFIG_IP_NF_IPTABLES=[ym]' 'IPv4 iptables compatibility'
	require_kernel_config "${kernel_config}" 'CONFIG_IP_NF_FILTER=[ym]' 'IPv4 iptables filter support'
	require_kernel_config "${kernel_config}" 'CONFIG_IP_NF_NAT=[ym]' 'IPv4 iptables NAT support'
	require_kernel_config "${kernel_config}" 'CONFIG_IP_NF_TARGET_MASQUERADE=[ym]' 'IPv4 masquerade target support'
	require_kernel_config "${kernel_config}" 'CONFIG_NETFILTER_XT_MATCH_ADDRTYPE=[ym]' 'xt_addrtype matching'
	require_kernel_config "${kernel_config}" 'CONFIG_NETFILTER_XT_MATCH_CONNTRACK=[ym]' 'xt_conntrack matching'
	require_kernel_config "${kernel_config}" 'CONFIG_VETH=[ym]' 'veth support'
	require_kernel_config "${kernel_config}" 'CONFIG_BRIDGE=[ym]' 'bridge support'
	require_kernel_config "${kernel_config}" 'CONFIG_BRIDGE_NETFILTER=[ym]' 'bridge netfilter support'
	require_kernel_config "${kernel_config}" 'CONFIG_NF_TABLES_BRIDGE=[ym]' 'bridge nf_tables support'
	require_kernel_config "${kernel_config}" 'CONFIG_NF_CONNTRACK_BRIDGE=[ym]' 'bridge conntrack support'
	require_kernel_config "${kernel_config}" 'CONFIG_OVERLAY_FS=[ym]' 'overlayfs support'
	require_kernel_config "${kernel_config}" 'CONFIG_VIRTIO_BALLOON=[ym]' 'virtio memory balloon support'
	require_kernel_config "${kernel_config}" 'CONFIG_PAGE_REPORTING=y' 'guest free page reporting support'
}

bootstrap_lazyvim() {
	# Do this before configure_rootfs rewrites resolv.conf for Firecracker MMDS.
	echo "bootstrapping LazyVim plugins into the guest rootfs"
	arch-chroot "${ROOTFS_MOUNT_DIR}" /usr/bin/env \
		HOME=/root \
		XDG_CONFIG_HOME=/root/.config \
		XDG_DATA_HOME=/root/.local/share \
		XDG_STATE_HOME=/root/.local/state \
		XDG_CACHE_HOME=/root/.cache \
		TERM=xterm-256color \
		nvim --headless "+Lazy! sync" "+qa"
}

build_kernel() {
	local jobs kernel_config
	jobs="$(kernel_jobs)"
	kernel_config="${KERNEL_SOURCE_DIR}/.config"

	fetch "${KERNEL_TARBALL_URL}" "${KERNEL_TARBALL}"
	fetch "${FIRECRACKER_CONFIG_URL}" "${FIRECRACKER_CONFIG_PATH}"

	if [[ ! -d "${KERNEL_SOURCE_DIR}" ]]; then
		tar -xf "${KERNEL_TARBALL}" -C "${WORK_DIR}"
	fi

	make -C "${KERNEL_SOURCE_DIR}" mrproper
	cp "${FIRECRACKER_CONFIG_PATH}" "${kernel_config}"
	KCONFIG_CONFIG="${kernel_config}" "${KERNEL_SOURCE_DIR}/scripts/kconfig/merge_config.sh" -m \
		"${kernel_config}" \
		"${SCRIPT_DIR}/kernel-fragment.config"
	make -C "${KERNEL_SOURCE_DIR}" KCONFIG_CONFIG="${kernel_config}" olddefconfig
	validate_kernel_config "${kernel_config}"
	KERNEL_RELEASE="$(make -s -C "${KERNEL_SOURCE_DIR}" KCONFIG_CONFIG="${kernel_config}" kernelrelease)"
	echo "building kernel with ${jobs} parallel job(s)"
	make -C "${KERNEL_SOURCE_DIR}" KCONFIG_CONFIG="${kernel_config}" -j"${jobs}" vmlinux modules

	install -m 0644 "${KERNEL_SOURCE_DIR}/vmlinux" "${VMLINUX_OUTPUT}"
}

install_kernel_modules() {
	local kernel_config modules_dir
	kernel_config="${KERNEL_SOURCE_DIR}/.config"
	if [[ -z "${KERNEL_RELEASE}" ]]; then
		echo "kernel release is unset; build_kernel must run before build_rootfs" >&2
		exit 1
	fi

	make -C "${KERNEL_SOURCE_DIR}" \
		KCONFIG_CONFIG="${kernel_config}" \
		INSTALL_MOD_PATH="${ROOTFS_MOUNT_DIR}" \
		modules_install
	depmod -b "${ROOTFS_MOUNT_DIR}" "${KERNEL_RELEASE}"
	modules_dir="${ROOTFS_MOUNT_DIR}/lib/modules/${KERNEL_RELEASE}"
	if [[ -z "$(find "${modules_dir}" -type f \( -name '*.ko' -o -name '*.ko.xz' -o -name '*.ko.zst' \) -print -quit)" ]]; then
		echo "no loadable kernel modules were installed into ${modules_dir}; refusing to ship a Docker guest image with only depmod metadata" >&2
		exit 1
	fi
	rm -f "${modules_dir}/build" "${modules_dir}/source"
}

install_pi() {
	local release_arch tarball url
	case "${ARCH}" in
		x86_64)
			release_arch="x64"
			;;
		aarch64 | arm64)
			release_arch="arm64"
			;;
		*)
			echo "unsupported architecture for Pi release tarball: ${ARCH}" >&2
			exit 1
			;;
	esac

	tarball="${WORK_DIR}/pi-linux-${release_arch}-${PI_VERSION}.tar.gz"
	url="${PI_TARBALL_URL:-https://github.com/badlogic/pi-mono/releases/download/v${PI_VERSION}/pi-linux-${release_arch}.tar.gz}"
	fetch "${url}" "${tarball}"

	install -d -m 0755 "${ROOTFS_MOUNT_DIR}/opt" "${ROOTFS_MOUNT_DIR}/usr/local/bin"
	rm -rf "${ROOTFS_MOUNT_DIR}/opt/pi"
	tar -xzf "${tarball}" -C "${ROOTFS_MOUNT_DIR}/opt"
	printf 'v%s' "${PI_VERSION}" >"${ROOTFS_MOUNT_DIR}/opt/pi/VERSION"
	ln -sf /opt/pi/pi "${ROOTFS_MOUNT_DIR}/usr/local/bin/pi"
}

install_agent_browser() {
	local release_arch binary binary_url install_dir source_archive source_url
	case "${ARCH}" in
		x86_64)
			release_arch="x64"
			;;
		aarch64 | arm64)
			release_arch="arm64"
			;;
		*)
			echo "unsupported architecture for agent-browser release: ${ARCH}" >&2
			exit 1
			;;
	esac

	binary="${WORK_DIR}/agent-browser-linux-${release_arch}-${AGENT_BROWSER_VERSION}"
	binary_url="${AGENT_BROWSER_URL:-https://github.com/vercel-labs/agent-browser/releases/download/v${AGENT_BROWSER_VERSION}/agent-browser-linux-${release_arch}}"
	source_archive="${WORK_DIR}/agent-browser-${AGENT_BROWSER_VERSION}.tar.gz"
	source_url="${AGENT_BROWSER_SOURCE_URL:-https://github.com/vercel-labs/agent-browser/archive/refs/tags/v${AGENT_BROWSER_VERSION}.tar.gz}"
	fetch "${binary_url}" "${binary}"
	fetch "${source_url}" "${source_archive}"

	install_dir="${ROOTFS_MOUNT_DIR}/opt/agent-browser"
	rm -rf "${install_dir}"
	install -d -m 0755 "${install_dir}/bin"
	install -m 0755 "${binary}" "${install_dir}/bin/agent-browser"
	tar -xzf "${source_archive}" \
		-C "${install_dir}" \
		--strip-components=1 \
		"agent-browser-${AGENT_BROWSER_VERSION}/skills" \
		"agent-browser-${AGENT_BROWSER_VERSION}/skill-data"
	ln -sfn /opt/agent-browser/bin/agent-browser "${ROOTFS_MOUNT_DIR}/usr/local/bin/agent-browser"
}

# Check before the kernel build so a missing or unpinned package fails fast.
require_wazuh_package() {
	local sum
	if [[ ! -f "${WAZUH_PACKAGE}" ]]; then
		echo "native guest images need WAZUH_PACKAGE: ${WAZUH_PACKAGE} does not exist (store the pinned package there, set WAZUH_PACKAGE, or SRV_WAZUH_AGENT=0)" >&2
		exit 1
	fi
	read -r sum _ < <(sha256sum "${WAZUH_PACKAGE}")
	if [[ "${sum}" != "${WAZUH_PACKAGE_PINNED_SHA256}" ]]; then
		echo "WAZUH_PACKAGE has SHA-256 ${sum}, not the pinned ${WAZUH_PACKAGE_PINNED_SHA256}" >&2
		exit 1
	fi
}

install_wazuh_agent() {
	local stage="/root/srv-wazuh" package
	local stage_dir="${ROOTFS_MOUNT_DIR}${stage}"
	package="$(basename -- "${WAZUH_PACKAGE}")"

	rm -rf "${stage_dir}"
	install -d -m 0700 "${stage_dir}"
	install -m 0600 "${WAZUH_PACKAGE}" "${stage_dir}/${package}"
	# Hash the staged copy: that is the file pacman installs.
	read -r WAZUH_PACKAGE_SHA256 _ < <(sha256sum "${stage_dir}/${package}")
	if [[ "${WAZUH_PACKAGE_SHA256}" != "${WAZUH_PACKAGE_PINNED_SHA256}" ]]; then
		echo "staged wazuh-agent package does not match the pinned SHA-256" >&2
		exit 1
	fi
	# Mask the package's tmpfiles.d entry before pacman's tmpfiles hook sees
	# it; wazuh-owners.sh applies it instead (see that script).
	install -d "${ROOTFS_MOUNT_DIR}/etc/tmpfiles.d"
	ln -sfn /dev/null "${ROOTFS_MOUNT_DIR}/etc/tmpfiles.d/wazuh-agent.conf"
	# No repositories: dependencies must already be in the rootfs.
	cat >"${stage_dir}/pacman.conf" <<EOF
[options]
Architecture = auto
SigLevel = Required DatabaseOptional
LocalFileSigLevel = Optional
EOF
	arch-chroot "${ROOTFS_MOUNT_DIR}" pacman --config "${stage}/pacman.conf" --noconfirm -U "${stage}/${package}"
	rm -rf "${stage_dir}"

	WAZUH_INSTALLED_VERSION="$(arch-chroot "${ROOTFS_MOUNT_DIR}" pacman -Q wazuh-agent)"
	WAZUH_INSTALLED_VERSION="${WAZUH_INSTALLED_VERSION#wazuh-agent }"
	if [[ "${WAZUH_INSTALLED_VERSION%-*}" != "${WAZUH_AGENT_VERSION}" ]]; then
		echo "installed wazuh-agent ${WAZUH_INSTALLED_VERSION} is not ${WAZUH_AGENT_VERSION}" >&2
		exit 1
	fi
	if [[ "$(cat "${ROOTFS_MOUNT_DIR}/usr/share/wazuh-agent/source-commit" 2>/dev/null)" != "${WAZUH_SOURCE_COMMIT}" ]]; then
		echo "wazuh-agent package was not built from ${WAZUH_SOURCE_COMMIT}" >&2
		exit 1
	fi
	# The agent starts only after controller-mediated enrollment enables it.
	if [[ -e "${ROOTFS_MOUNT_DIR}/etc/systemd/system/multi-user.target.wants/wazuh-agent.service" ]]; then
		echo "wazuh-agent.service must not be enabled in the image" >&2
		exit 1
	fi
}

configure_rootfs() {
	install -d "${ROOTFS_MOUNT_DIR}/var/lib/srv"
	chmod 0755 "${ROOTFS_MOUNT_DIR}/usr/local/lib/srv/bootstrap.sh"
	chmod 0755 "${ROOTFS_MOUNT_DIR}/usr/local/bin/update-pi"
	arch-chroot "${ROOTFS_MOUNT_DIR}" agent-browser --version
	arch-chroot "${ROOTFS_MOUNT_DIR}" agent-browser skills get core >/dev/null
	arch-chroot "${ROOTFS_MOUNT_DIR}" agent-browser skills get core --full >/dev/null
	arch-chroot "${ROOTFS_MOUNT_DIR}" chromium --version
	systemctl --root="${ROOTFS_MOUNT_DIR}" enable \
		docker.socket \
		fstrim.timer \
		systemd-resolved.service >/dev/null
	if [[ "${SRV_AMP_ORB:-0}" == 1 ]]; then
		install -D -m 0755 "${SCRIPT_DIR}/../../contrib/amp/orbs/guest-agent.py" "${ROOTFS_MOUNT_DIR}/usr/local/lib/srv/orb-guest.py"
		install -D -m 0644 "${SCRIPT_DIR}/../../contrib/amp/orbs/srv-orb-guest.service" "${ROOTFS_MOUNT_DIR}/etc/systemd/system/srv-orb-guest.service"
		install -D -m 0644 "${SCRIPT_DIR}/../../contrib/amp/orbs/fstrim.timer.conf" "${ROOTFS_MOUNT_DIR}/etc/systemd/system/fstrim.timer.d/orb.conf"
		install -D -m 0644 "${SCRIPT_DIR}/../../contrib/amp/orbs/srv-orb-trim.service" "${ROOTFS_MOUNT_DIR}/etc/systemd/system/srv-orb-trim.service"
		rm -f "${ROOTFS_MOUNT_DIR}/etc/systemd/system/srv-bootstrap.service"
		systemctl --root="${ROOTFS_MOUNT_DIR}" mask srv-bootstrap.service >/dev/null
		systemctl --root="${ROOTFS_MOUNT_DIR}" enable srv-orb-guest.service srv-orb-trim.service >/dev/null
	else
		if [[ "${WAZUH_AGENT_ENABLED}" == 1 ]]; then
			chmod 0755 "${ROOTFS_MOUNT_DIR}/usr/local/lib/srv/wazuh-enroll.sh"
		fi
		systemctl --root="${ROOTFS_MOUNT_DIR}" enable tailscaled.service srv-bootstrap.service >/dev/null
	fi
	systemctl --root="${ROOTFS_MOUNT_DIR}" disable \
		docker.service \
		containerd.service \
		getty@tty1.service \
		serial-getty@ttyS0.service >/dev/null || true
	# The pre-systemd-240 machines.raw compatibility mount delays local-fs.target
	# under mount-event rate limiting, even though this image has no machines.raw.
	systemctl --root="${ROOTFS_MOUNT_DIR}" mask \
		var-lib-machines.mount \
		getty.target \
		getty@.service \
		serial-getty@.service \
		systemd-udevd.service \
		systemd-udevd-control.socket \
		systemd-udevd-kernel.socket \
		systemd-udevd-varlink.socket \
		systemd-udev-trigger.service \
		systemd-udev-settle.service \
		systemd-hwdb-update.service >/dev/null
	truncate -s 0 "${ROOTFS_MOUNT_DIR}/etc/machine-id"
	rm -f "${ROOTFS_MOUNT_DIR}/var/lib/dbus/machine-id"
	rm -rf "${ROOTFS_MOUNT_DIR}/var/cache/pacman/pkg"
	install -d -m 0755 "${ROOTFS_MOUNT_DIR}/var/cache/pacman/pkg"
	rm -f "${ROOTFS_MOUNT_DIR}/etc/resolv.conf"
	ln -s /run/systemd/resolve/stub-resolv.conf "${ROOTFS_MOUNT_DIR}/etc/resolv.conf"
}

build_rootfs() {
	rm -f "${ROOTFS_OUTPUT}"
	truncate -s "${ROOTFS_SIZE}" "${ROOTFS_OUTPUT}"
	mkfs.ext4 -F -L "${ROOTFS_LABEL}" "${ROOTFS_OUTPUT}"

	LOOP_DEVICE="$(losetup --show -fP "${ROOTFS_OUTPUT}")"
	tune2fs -c 0 -i 0 "${LOOP_DEVICE}" >/dev/null
	mount "${LOOP_DEVICE}" "${ROOTFS_MOUNT_DIR}"

	write_pacman_config
	pacstrap -C "${PACMAN_CONFIG_PATH}" -K -c "${ROOTFS_MOUNT_DIR}" "${ROOTFS_PACKAGES[@]}"
	if [[ "${SRV_AMP_ORB:-0}" != 1 ]]; then
		local tailscale_min_version="1.104.4" comparison
		# Check the installed Arch package, not the mirror candidate or host binary.
		TAILSCALE_VERSION="$(arch-chroot "${ROOTFS_MOUNT_DIR}" pacman -Q tailscale)"
		TAILSCALE_VERSION="${TAILSCALE_VERSION#tailscale }"
		comparison="$(arch-chroot "${ROOTFS_MOUNT_DIR}" vercmp "${TAILSCALE_VERSION}" "${tailscale_min_version}")"
		if [[ ! "${comparison}" =~ ^[0-9]+$ ]]; then
			echo "Tailscale ${TAILSCALE_VERSION} does not meet required minimum ${tailscale_min_version}; refusing to build guest image" >&2
			exit 1
		fi
	fi
	if [[ "${WAZUH_AGENT_ENABLED}" == 1 ]]; then
		install_wazuh_agent
	fi
	install_kernel_modules

	local overlay_excludes=()
	if [[ "${WAZUH_AGENT_ENABLED}" != 1 ]]; then
		# Images without the Wazuh agent get none of its configuration.
		overlay_excludes=(
			--exclude=/var/ossec/
			--exclude=/usr/local/lib/srv/wazuh-enroll.sh
			--exclude=/etc/systemd/system/srv-wazuh-enroll.service
			--exclude=/etc/systemd/system/srv-wazuh-enroll.service.d/
			--exclude=/etc/systemd/system/wazuh-agent.service.d/
			--exclude=/etc/tmpfiles.d/srv-wazuh.conf
			--exclude=/etc/tmpfiles.d/wazuh-agent.conf
			--exclude=/usr/local/lib/srv/wazuh-owners.sh
			--exclude=/etc/systemd/system/srv-wazuh-owners.service
		)
	fi
	# Overlay paths belong to root in the guest, regardless of checkout ownership.
	rsync -a --chown=0:0 "${overlay_excludes[@]}" "${SCRIPT_DIR}/overlay/" "${ROOTFS_MOUNT_DIR}/"
	if [[ "${WAZUH_AGENT_ENABLED}" == 1 ]]; then
		# The overlay resets /var/ossec modes and owners; restore the package's.
		arch-chroot "${ROOTFS_MOUNT_DIR}" /usr/local/lib/srv/wazuh-owners.sh
	fi
	install_pi
	install_agent_browser
	bootstrap_lazyvim
	if [[ "${SRV_AMP_ORB:-0}" == 1 ]]; then
		(
			guest_script="$(mktemp "${ROOTFS_MOUNT_DIR}/root/prepare-amp.XXXXXX")"
			trap 'rm -f "${guest_script}"' EXIT
			install -D -m 0755 "${SCRIPT_DIR}/../../contrib/amp/orbs/install-runtime.py" "${ROOTFS_MOUNT_DIR}/usr/local/lib/srv/install-amp-runtime.py"
			install -o root -g root -m 0700 "${SCRIPT_DIR}/../../contrib/amp/orbs/prepare-guest.sh" "${guest_script}"
			arch-chroot "${ROOTFS_MOUNT_DIR}" /bin/bash "${guest_script#"${ROOTFS_MOUNT_DIR}"}"
		)
	fi
	configure_rootfs
	detach_rootfs
}

write_manifest() {
	cat >"${MANIFEST_OUTPUT}" <<EOF
built_at=$(date --iso-8601=seconds)
arch=${ARCH}
kernel_version=${KERNEL_VERSION}
kernel_release=${KERNEL_RELEASE}
firecracker_config_url=${FIRECRACKER_CONFIG_URL}
pi_version=${PI_VERSION}
agent_browser_version=${AGENT_BROWSER_VERSION}
rootfs_size=${ROOTFS_SIZE}
packages=$(IFS=,; echo "${ROOTFS_PACKAGES[*]}")
artifacts=$(basename -- "${VMLINUX_OUTPUT}"),$(basename -- "${ROOTFS_OUTPUT}")
EOF
	if [[ "${SRV_AMP_ORB:-0}" == 1 ]]; then
		echo 'srv_amp_orb=1' >>"${MANIFEST_OUTPUT}"
	else
		echo "tailscale_version=${TAILSCALE_VERSION}" >>"${MANIFEST_OUTPUT}"
		if [[ "${WAZUH_AGENT_ENABLED}" == 1 ]]; then
			cat >>"${MANIFEST_OUTPUT}" <<EOF
wazuh_agent_version=${WAZUH_INSTALLED_VERSION}
wazuh_package_sha256=${WAZUH_PACKAGE_SHA256}
wazuh_source_commit=${WAZUH_SOURCE_COMMIT}
EOF
		else
			# Make an image without coverage visible to whoever deploys it.
			echo 'wazuh_agent=disabled' >>"${MANIFEST_OUTPUT}"
		fi
	fi
	(cd "${OUTPUT_DIR}" && sha256sum vmlinux rootfs-base.img) >>"${MANIFEST_OUTPUT}"
}

main() {
	trap cleanup EXIT
	require_root
	require_commands
	if [[ "${SRV_WAZUH_AGENT}" != 0 && "${SRV_WAZUH_AGENT}" != 1 ]]; then
		echo "SRV_WAZUH_AGENT must be 0 or 1, not ${SRV_WAZUH_AGENT}" >&2
		exit 1
	fi
	if [[ "${WAZUH_AGENT_ENABLED}" == 1 ]]; then
		require_wazuh_package
	fi
	install -d "${OUTPUT_DIR}" "${WORK_DIR}" "${ROOTFS_MOUNT_DIR}"
	build_kernel
	build_rootfs
	write_manifest
	echo "built ${VMLINUX_OUTPUT}"
	echo "built ${ROOTFS_OUTPUT}"
	echo "wrote ${MANIFEST_OUTPUT}"
}

main "$@"
