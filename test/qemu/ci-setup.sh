#!/usr/bin/env bash
# Run only in the disposable Debian CI container. DRBD loads inside QEMU.
set -euo pipefail
export DEBIAN_FRONTEND=noninteractive
echo 'deb http://deb.debian.org/debian bookworm-backports main' > /etc/apt/sources.list.d/backports.list
apt-get update -qq
apt-get install -y --no-install-recommends \
    ca-certificates git python3 qemu-system-x86 busybox-static kmod linux-image-amd64 \
    e2fsprogs iproute2 iptables nftables btrfs-progs/bookworm-backports zstd util-linux

if [[ $1 == backup || $1 == ha-restore ]]; then
    apt-get install -y --no-install-recommends curl
    curl -fsSL -o /tmp/versitygw.tgz https://github.com/versity/versitygw/releases/download/v1.12.0/versitygw_v1.12.0_Linux_x86_64.tar.gz
    echo '15b44981a0e50e3c96eaa44c416b396a12122fe3f625e71f2db1c26cf36d508e  /tmp/versitygw.tgz' | sha256sum -c -
    tar -xzf /tmp/versitygw.tgz -C /usr/local/bin --strip-components=1 versitygw_v1.12.0_Linux_x86_64/versitygw
fi

case "$1" in
    capacity)
        apt-get install -y --no-install-recommends lvm2 thin-provisioning-tools
        ;;
    backup|lifecycle|orb-cold|cluster|btrfs|all)
        apt-get install -y --no-install-recommends openssh-client openssh-server
        if [[ $1 == btrfs || $1 == all ]]; then
            apt-get install -y --no-install-recommends curl
        fi
        if [[ $1 == lifecycle || $1 == cluster ]]; then
            apt-get install -y --no-install-recommends lvm2 thin-provisioning-tools
        fi
        if [[ $1 == lifecycle ]]; then
            apt-get install -y --no-install-recommends xfsprogs
        fi
        ;;
    drbd|drbd-vm|drbd-runner|ha-cluster|ha-restore)
        if [[ $1 == ha-cluster || $1 == ha-restore ]]; then
            apt-get install -y --no-install-recommends openssh-client openssh-server
        fi
        if [[ $1 != drbd ]]; then
            apt-get install -y --no-install-recommends lvm2 thin-provisioning-tools
        fi
        apt-get install -y --no-install-recommends curl linux-headers-amd64 build-essential \
            coccinelle patch drbd-utils sqlite3
        kernel=$(readlink -e /vmlinuz)
        release=${kernel##*/vmlinuz-}
        cd /tmp
        drbd=drbd-9.2.21
        curl -fsSL -o drbd.tar.gz "https://pkg.linbit.com/downloads/drbd/9/$drbd.tar.gz"
        echo 'f72e34707be935e23fb310fff6fc233cb2d067e0f51a4da7d56d0644023a8cb5  drbd.tar.gz' | sha256sum -c -
        tar xzf drbd.tar.gz
        make -C "$drbd" -j2 module SPAAS=false KDIR="/lib/modules/$release/build"
        build=$drbd/drbd/build-$release
        install -D -t "/lib/modules/$release/updates" "$build/drbd.ko" "$build/drbd_transport_tcp.ko"
        handshake=$build/drbd-kernel-compat/handshake/handshake.ko
        if [[ -f $handshake ]]; then install -t "/lib/modules/$release/updates" "$handshake"; fi
        depmod "$release"
        ;;
esac
