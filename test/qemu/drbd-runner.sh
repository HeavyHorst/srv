#!/bin/sh
# Only the disposable runner guests receive these blank virtio disks.
set -eu
node=$1
grep -qw "srv.mode=runner-$node" /proc/cmdline
case "$node" in a) id=1;; b) id=2;; witness) id=3;; *) exit 1;; esac
hostname "$node"
for m in virtio_pci virtio_blk virtio_net crc32c_generic drbd_transport_tcp; do /sbin/modprobe "$m"; done
grep '^9\.' /sys/module/drbd/version
ip addr add "192.0.2.$id/24" dev eth0
ip link set eth0 up
mount -t cgroup2 none /sys/fs/cgroup
mkdir -p /var/lib/drbd /var/lock /var/run/drbd /etc/drbd.d /jailer
echo 'global { usage-count no; }' >/etc/drbd.conf
boot=1
if grep -qw srv.boot=2 /proc/cmdline; then boot=2; fi
if [ "$node" = witness ]; then
    # Journal only: no PV or DRBD backing device on the witness.
    state=vda
    [ "$(cat /sys/block/vda/serial)" = srv-test-witness-log ]
    [ ! -e /dev/vdb ]
else
    state=vdb
    [ "$(cat /sys/block/vdb/serial)" = "srv-test-$node-images" ]
    [ "$(cat /sys/block/vda/serial)" = "srv-test-$node-pv" ]
    /sbin/modprobe dm_mod
    mkdir -p /etc/lvm /etc/srv /run/lock/lvm /usr
    ln -s /sbin /usr/sbin
    cat >/etc/lvm/lvm.conf <<'EOF'
activation { udev_sync=0 udev_rules=0 monitoring=0 }
backup { backup=0 archive=0 }
EOF
    /sbin/modprobe dm_thin_pool
    if [ "$boot" = 1 ]; then
        vgcreate vg /dev/vda
        lvcreate --type thin-pool -L 224M -n pool vg
    else
        lvm vgchange -ay vg
    fi
    echo '{"pools":{"fast":"vg","thin":"vg/pool"}}' >/etc/srv/volumes.json
    chmod 600 /etc/srv/volumes.json
fi
/sbin/modprobe btrfs
if [ "$boot" = 1 ]; then mkfs.btrfs -q /dev/$state; fi
mount -t btrfs /dev/$state /disk
mkdir -p /disk/instances /disk/jailer
mount --bind /disk/jailer /jailer
if [ "$node" != witness ]; then
    chmod 755 / /disk
    mkdir -p /disk/.host-locks
    touch /disk/.host-locks/payload.lock
    chmod 660 /disk/.host-locks/payload.lock
    # The original Thin and Thick disks still need their local claims when
    # disable restores them after a cold boot. Never synthesize new claims.
    mkdir -p /disk/instances/demo /disk/srv-block /var/lib/srv-block
    mount --bind /disk/srv-block /var/lib/srv-block
    if [ -f /runner.img ]; then
        /sbin/modprobe tun
        /sbin/modprobe "$(cat /kvm-module)"
        echo '+cpu +memory +pids' >/sys/fs/cgroup/cgroup.subtree_control
        mkdir /sys/fs/cgroup/runner
        /sbin/ip tuntap add dev tap-demo mode tap user 101
        ip link set tap-demo up
    fi
fi
if /ha-runner "$node"; then
    :
elif [ "$?" = 42 ] && [ "$node" = a ] && grep -qw srv.cut=pilot-mixed-dense-lost /proc/cmdline; then
    /ha-runner "$node" reopen
else
    if [ -f /disk/instances/demo/serial.log ]; then tail -40 /disk/instances/demo/serial.log; fi
    drbdsetup events2 --now all
    dmesg | grep -i drbd | tail -60
    exit 1
fi
if [ "$boot" = 1 ] && grep -qw srv.cut=switch /proc/cmdline; then
    sync
    echo "SRV-REBOOT $node"
    exit 0
fi
if [ "$node" != witness ]; then
    remaining=$(lvs --noheadings -o lv_name vg | awk '$1 != "pool" {print $1}' | sort)
    if grep -q 'srv.cut=pilot-thin-dense-precopy' /proc/cmdline; then
        [ ! -e /disk/copy-cut.uuid ]
        [ "$(echo "$remaining" | grep -cx copy-cut)" = 0 ]
    fi
    if grep -Eqw 'srv.cut=(partial|live-owner|witness-loss|pilot-.*)' /proc/cmdline; then
        [ "$(echo "$remaining" | grep -c '^srv-ha-')" = 4 ]
    elif [ "$node" = a ]; then
        [ "$(echo "$remaining" | grep -c '^srv-')" = 2 ]
        [ "$(echo "$remaining" | grep -c '^srv-ha-')" = 0 ]
        if grep -qw srv.cut=stress /proc/cmdline; then
            # Stress purges every replica without injecting an impostor LV.
            [ "$(echo "$remaining" | wc -l)" = 2 ]
        else
            echo "$remaining" | grep -qx foreign
        fi
    else
        [ -z "$remaining" ]
    fi
fi
echo "SRV-PASS runner $node"
