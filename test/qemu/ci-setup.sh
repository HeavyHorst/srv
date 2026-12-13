#!/usr/bin/env bash
# Run only in the disposable Debian CI container. DRBD loads inside QEMU.
set -euo pipefail
export DEBIAN_FRONTEND=noninteractive
echo 'deb http://deb.debian.org/debian bookworm-backports main' > /etc/apt/sources.list.d/backports.list
apt-get update -qq
apt-get install -y --no-install-recommends \
    ca-certificates git python3 qemu-system-x86 busybox-static kmod linux-image-amd64 \
    e2fsprogs iproute2 iptables nftables btrfs-progs/bookworm-backports zstd

case "$1" in
    backup|lifecycle|orb-cold|cluster)
        apt-get install -y --no-install-recommends openssh-client openssh-server util-linux
        ;;
    drbd|drbd-vm)
        apt-get install -y --no-install-recommends curl linux-headers-amd64 build-essential \
            coccinelle patch drbd-utils sqlite3
        kernel=$(readlink -e /vmlinuz)
        release=${kernel##*/vmlinuz-}
        cd /tmp
        curl -fsSL -o drbd.tar.gz https://pkg.linbit.com/downloads/drbd/9/drbd-9.2.16.tar.gz
        echo 'd9f7fd5ed4a5527246e72eaaad16064e042265d127cf2c0a68a47de88b45f19c  drbd.tar.gz' | sha256sum -c -
        tar xzf drbd.tar.gz
        make -C drbd-9.2.16 -j2 module SPAAS=false KDIR="/lib/modules/$release/build"
        build=drbd-9.2.16/drbd/build-$release
        install -D -t "/lib/modules/$release/updates" "$build/drbd.ko" "$build/drbd_transport_tcp.ko" "$build/drbd-kernel-compat/handshake/handshake.ko"
        depmod "$release"
        ;;
esac
