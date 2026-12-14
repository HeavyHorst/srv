#!/bin/sh
set -eu
for module in virtio_pci virtio_blk virtio_net btrfs loop tun "$(cat /module)"; do modprobe "$module"; done
mount -t cgroup2 none /sys/fs/cgroup
echo '+cpu +memory +pids' >/sys/fs/cgroup/cgroup.subtree_control
mkdir /sys/fs/cgroup/runner
mount -t btrfs /dev/vda /disk
chmod 755 /
ip link set lo up
if [ "$1" = first ]; then
    modprobe dummy numdummies=1
    ip addr add 192.0.2.1/24 dev dummy0
    ip link set dummy0 up
else
    ip link set eth0 up
    case "$1" in
        b|vault) ip addr add 192.0.2.2/24 dev eth0 ;;
        *) ip addr add 192.0.2.1/24 dev eth0 ;;
    esac
fi
if [ "$1" = vault ]; then
    mkdir /run/sshd
    mkdir -p /disk/store
    chmod 700 /disk/store
    /sbin/sshd -e -f /dev/null -h /server -p 2222 -o AuthorizedKeysFile=/allowed -o PasswordAuthentication=no -o AllowUsers=root
    exec /front.test -test.v -test.run '^TestColdVault$' -test.timeout=180s
fi
if [ -f /cold-store ]; then
    export SRV_COLD_STORAGE_HOST=192.0.2.2 SRV_COLD_STORAGE_KEY=/client SRV_COLD_STORAGE_KNOWN_HOSTS=/known_hosts SRV_RAM_CACHE_SIZE=512M
fi
# Enable capture but force the disk fallback for both 128 and 256 MiB guests.
if [ "$1" = first ] || [ "$1" = wake ]; then export SRV_RAM_CACHE_SIZE=64M; fi
export SRV_DATA_DIR=/disk/data SRV_VM_RUNNER_SOCKET=/run/runner.sock
export SRV_BASE_KERNEL=/disk/data/images/new SRV_BASE_ROOTFS=/disk/data/images/new.img
if [ "$1" = a ]; then
    /snapshot.test -test.v -test.run '^TestLifecycleSnapshot$'
    mv /disk/data /disk/original
    # Reassemble the root and its one nested disk before starting the runner.
    btrfs subvolume snapshot /disk/original/.snapshots/*/root /disk/data
    rmdir /disk/data/instances/demo/disk
    btrfs subvolume snapshot /disk/original/.snapshots/*/disk-000000 /disk/data/instances/demo/disk
fi
if [ ! -d "$SRV_DATA_DIR" ]; then
    btrfs subvolume create "$SRV_DATA_DIR"
    mkdir -p "$SRV_DATA_DIR"/instances "$SRV_DATA_DIR"/state "$SRV_DATA_DIR"/images
    (cd "$SRV_DATA_DIR/images" && cp /new /new.img . && sha256sum new.img new >manifest.txt)
    if [ -f /old ]; then cp /old "$SRV_DATA_DIR/images"; fi
fi
mkdir -p "$SRV_DATA_DIR/.host-locks"
touch "$SRV_DATA_DIR/.host-locks/payload.lock"
chmod 660 "$SRV_DATA_DIR/.host-locks/payload.lock"
/sbin/ip tuntap add dev tap-1234567890 mode tap user 101
ip link set tap-1234567890 up
runner() {
    /runner -client-group root -firecracker-bin /firecracker -jailer-bin /jailer -cgroup-root /runner &
    pid=$!
    timeout 5 sh -c 'until [ -S /run/runner.sock ]; do sleep .1; done'
}
restart_runner() {
    kill -9 "$pid"
    wait "$pid" || true
    rm -f /run/runner.sock
    runner
}
test_phase() {
    /life.test -test.v -test.run '^TestQEMULifecycle$' -test.timeout=160s -phase "$1" || {
        tail -50 /disk/data/instances/*/*.log
        exit 1
    }
}
runner
test_phase "$1"
if [ "$1" = orb ]; then
    /snapshot.test -test.v -test.run '^TestOrbColdRetention$' -test.timeout=120s
elif [ "$1" = wake ]; then
    /snapshot.test -test.v -test.run '^TestOrbSlowCacheStop$' -test.timeout=135s
    restart_runner
    /snapshot.test -test.v -test.run '^TestOrbRestartedCacheStop$' -test.timeout=60s
fi
if [ "$1" = first ]; then
    echo BACKOFF
    HOME=/tmp TS_NO_LOGS_NO_SUPPORT=true /front.test -test.v -test.run '^TestDaemonBackoff$' -test.timeout=75s
    test_phase resume
    restart_runner
    test_phase drain
fi
sync
echo "SRV-PASS $1"
