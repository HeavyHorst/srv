#!/bin/sh
set -eu
for module in virtio_pci virtio_blk virtio_net btrfs loop tun "$(cat /module)"; do modprobe "$module"; done
mount -t cgroup2 none /sys/fs/cgroup
echo '+cpu +memory +pids' >/sys/fs/cgroup/cgroup.subtree_control
mkdir /sys/fs/cgroup/runner
mount -t btrfs /dev/vda /disk
chmod 755 /
ip link set lo up
offsite=false
case "$1" in offsite|offsite-large) offsite=true ;; esac
if $offsite || [ "$1" = cow ] || [ "$1" = first ] || [ "$1" = volumes ] || [ "$1" = recovery ] || [ "$1" = import ] || [ "$1" = shared ]; then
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
if $offsite || [ "$1" = volumes ] || [ "$1" = recovery ]; then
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
if $offsite || [ "$1" = recovery ]; then
    echo '{"pools":{"fast":"vg","thin":"vg/pool"}}' >/etc/srv/volumes.json
elif [ "$1" = volumes ]; then
    mkfs.ext4 -q /dev/vdb
    # The pressure test needs an absent registry and policy before runner startup.
    /vmrunner.test -test.v -test.run '^Test(BlockJailIntegration|BackupPoolPressureIntegration)$'
    /vmrunner.test -test.v -test.run '^TestQEMUMigrationSnapshots$'
    TMPDIR=/disk /life.test -test.v -test.run '^TestRestoreCrashRecovery$'
    echo '{"pools":{"fast":"vg","thin":"vg/pool","missing":"absent","badthin":"vg/missing"},"devices":{"db":"/dev/vdb","child":"/dev/vdb1"}}' >/etc/srv/volumes.json
elif [ "$1" = import ]; then
    mv /disk/data /disk/original
fi
if [ "$1" = a ]; then
    [ "$(cat /sys/block/vdb/serial)" = srv-test-raw ]
    mkdir -p /etc/srv /var/lib
    echo '{"devices":{"db":"/dev/vdb"}}' >/etc/srv/volumes.json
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
    timeout=160s
    if $offsite && [ -f /image-100 ]; then
        export SRV_QEMU_IMAGE_100=1
        timeout=20m
    fi
    if [ "$1" = offsite-large ]; then timeout=4h; fi
    if [ "$1" = cow ]; then timeout=8m; fi
    /life.test -test.v -test.run '^TestQEMULifecycle$' -test.timeout="$timeout" -phase "$1" || {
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
    /life.test -test.v -test.run '^TestStopLiveSources$'
    # Pool, two demo LVs, three LVs each for two stopped and two live VMs.
    test "$(lvs --noheadings -o lv_name vg | wc -l)" -eq 15
elif [ "$1" = orb ]; then
    /service.test -test.v -test.run '^TestOrbColdRetention$' -test.timeout=120s
elif [ "$1" = wake ]; then
    /service.test -test.v -test.run '^TestOrbSlowCacheStop$' -test.timeout=135s
    restart_runner
    /service.test -test.v -test.run '^TestOrbRestartedCacheStop$' -test.timeout=60s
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
