#!/bin/sh
set -eu
for module in virtio_pci virtio_blk virtio_net btrfs loop tun "$(cat /module)"; do modprobe "$module"; done
mount -t cgroup2 none /sys/fs/cgroup
echo '+cpu +memory +pids' >/sys/fs/cgroup/cgroup.subtree_control
mkdir /sys/fs/cgroup/runner
mount -t btrfs /dev/vda /disk
chmod 755 /
ip link set lo up
if [ "$1" = first ] || [ "$1" = volumes ] || [ "$1" = recovery ] || [ "$1" = import ] || [ "$1" = shared ]; then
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
if [ "$1" = orb ] || [ "$1" = wake ]; then
    export SRV_COLD_STORAGE_HOST=192.0.2.2 SRV_COLD_STORAGE_KEY=/client SRV_COLD_STORAGE_KNOWN_HOSTS=/known_hosts SRV_RAM_CACHE_SIZE=512M
fi
# Enable capture but force the disk fallback for both 128 and 256 MiB guests.
if [ "$1" = first ] || [ "$1" = wake ]; then export SRV_RAM_CACHE_SIZE=64M; fi
export SRV_DATA_DIR=/disk/data SRV_VM_RUNNER_SOCKET=/run/runner.sock
export SRV_BASE_KERNEL=/disk/data/images/new SRV_BASE_ROOTFS=/disk/data/images/new.img
if [ "$1" = volumes ] || [ "$1" = recovery ]; then
    grep -qw "srv.mode=life-$1" /proc/cmdline
    if [ "$1" = recovery ]; then
        [ "$(cat /sys/block/vdb/serial)" = srv-test-data ]
        [ "$(cat /sys/block/vdc/serial)" = srv-test-newpv ]
        mkdir /backup
        mount -t btrfs /dev/vdb /backup
    else
        [ "$(cat /sys/block/vdb/serial)" = srv-test-raw ]
        [ "$(cat /sys/block/vdc/serial)" = srv-test-pv ]
    fi
    modprobe dm_thin_pool
    modprobe dm_snapshot
    mkdir -p /etc/lvm /etc/srv /run/lock/lvm /usr /var/lib
    ln -s /sbin /usr/sbin
    # The initramfs has devtmpfs but no udev or dmeventd.
    cat >/etc/lvm/lvm.conf <<'EOF'
activation { udev_sync=0 udev_rules=0 monitoring=0 }
backup { backup=0 archive=0 }
EOF
    vgcreate vg /dev/vdc
    lvcreate --type thin-pool -L 448M -n pool vg
fi
if [ "$1" = recovery ]; then
    echo '{"pools":{"fast":"vg","thin":"vg/pool"}}' >/etc/srv/volumes.json
    /life.test -test.v -test.run '^TestExternalLifecycleExport$'
elif [ "$1" = volumes ]; then
    mkfs.ext4 -q /dev/vdb
    # The pressure test needs an absent registry and policy before runner startup.
    /vmrunner.test -test.v -test.run '^Test(BlockJailIntegration|BackupPoolPressureIntegration)$'
    TMPDIR=/disk /life.test -test.v -test.run '^TestRestoreCrashRecovery$'
    echo '{"pools":{"fast":"vg","thin":"vg/pool","missing":"absent","badthin":"vg/missing"},"devices":{"db":"/dev/vdb","child":"/dev/vdb1"}}' >/etc/srv/volumes.json
elif [ "$1" = import ]; then
    mv /disk/data /disk/original
fi
if [ "$1" = a ]; then
    [ "$(cat /sys/block/vdb/serial)" = srv-test-raw ]
    mkdir -p /etc/srv /var/lib
    echo '{"devices":{"db":"/dev/vdb"}}' >/etc/srv/volumes.json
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
    if [ "$1" = volumes ]; then cp /old.img "$SRV_DATA_DIR/images"; fi
fi
mkdir -p "$SRV_DATA_DIR/.host-locks"
touch "$SRV_DATA_DIR/.host-locks/payload.lock"
chmod 660 "$SRV_DATA_DIR/.host-locks/payload.lock"
/sbin/ip tuntap add dev tap-1234567890 mode tap user 101
ip link set tap-1234567890 up
if [ "$1" = volumes ]; then ip addr add 10.0.0.1/30 dev tap-1234567890; fi
runner() {
    /runner -client-group srv -firecracker-bin /firecracker -jailer-bin /jailer -cgroup-root /runner &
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
if [ "$1" = volumes ]; then
    test_phase rootfs
fi
test_phase "$1"
if [ "$1" = volumes ]; then
    for id in db thin; do
        export RUNNER_PID="$pid"
        test_phase "interrupt-$id"
        wait "$pid" || true
        test "$(lvs --noheadings -o lv_name vg | wc -l)" -eq 4
        rm -f /run/runner.sock
        runner
        test "$(lvs --noheadings -o lv_name vg | wc -l)" -eq 3
    done
    test_phase managed
    rmdir "$SRV_DATA_DIR"/templates/* "$SRV_DATA_DIR/templates"
    # Keep the later snapshot fixture's only nested disk at disk-000000.
    btrfs subvolume delete "$SRV_DATA_DIR"/image-bases/*/disk
    rm -r "$SRV_DATA_DIR/image-bases"
    # Match install.sh: a distinct control-plane UID, shared srv group,
    # root-owned data root and lock. Never chown the readonly backup disks.
    echo 'srv:x:102:101:srv:/:/bin/sh' >>/etc/passwd
    chmod 1777 /tmp
    btrfs subvolume create "$SRV_DATA_DIR/.snapshots"
    chown 102:101 "$SRV_DATA_DIR/.snapshots"
    chown -R 102:101 "$SRV_DATA_DIR/state" "$SRV_DATA_DIR/instances"
    chown 0:101 "$SRV_DATA_DIR/.host-locks/payload.lock"
    # The raw test disk is no longer used as a filesystem. Seed a non-sparse
    # region, change one block and check both independent snapshot images.
    dd if=/dev/urandom of=/dev/vdb bs=1M count=12
    before=$(sha256sum /dev/vdb | cut -d' ' -f1)
    /snapshot.test -test.v -test.run '^TestLifecycleSnapshot$'
    # Preserve the live database for external export. Reboot demo from the
    # second snapshot, without stale reservations for the two running guests.
    btrfs subvolume snapshot "$SRV_DATA_DIR"/.snapshots/*/root /disk/external
    /life.test -test.v -test.run '^TestStopLiveSources$'
    chown -R 102:101 "$SRV_DATA_DIR/state" "$SRV_DATA_DIR/instances"
    dd if=/dev/zero of=/dev/vdb bs=4096 seek=513 count=1
    /snapshot.test -test.v -test.run '^TestLifecycleSnapshot$'
    set -- "$SRV_DATA_DIR"/.snapshots/*/root
    test "$#" = 2
    raw=instances/demo/volumes/raw-source
    test ! -e "$SRV_DATA_DIR/$raw/.backup-mirror"
    test ! -e "$SRV_DATA_DIR/$raw/data.img"
    test "$(sha256sum "$1/$raw/data.img" | cut -d' ' -f1)" = "$before"
    test "$(sha256sum /dev/vdb | cut -d' ' -f1)" != "$before"
    cmp "$2/$raw/data.img" /dev/vdb
    # Pool, two demo LVs, three LVs each for two stopped and two live VMs.
    test "$(lvs --noheadings -o lv_name vg | wc -l)" -eq 15
    latest=$(basename "$(dirname "$2")")
    mv /disk/data /disk/prior
    snap=/disk/prior/.snapshots/$latest
    btrfs subvolume snapshot "$snap/root" /disk/data
    rmdir /disk/data/instances/demo/disk
    btrfs subvolume snapshot "$snap/disk-000000" /disk/data/instances/demo/disk
    restart_runner
    test_phase recovered
    set -- volumes
elif [ "$1" = orb ]; then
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
