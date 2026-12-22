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
if [ "$node" = witness ]; then
    [ ! -e /dev/vda ]
else
    [ "$(cat /sys/block/vda/serial)" = "srv-test-$node-pv" ]
    /sbin/modprobe dm_mod
    mkdir -p /etc/lvm /etc/srv /run/lock/lvm /usr
    ln -s /sbin /usr/sbin
    cat >/etc/lvm/lvm.conf <<'EOF'
activation { udev_sync=0 udev_rules=0 monitoring=0 }
backup { backup=0 archive=0 }
EOF
    vgcreate vg /dev/vda
    /sbin/modprobe dm_thin_pool
    lvcreate --type thin-pool -L 224M -n pool vg
    echo '{"pools":{"fast":"vg","thin":"vg/pool"}}' >/etc/srv/volumes.json
    chmod 600 /etc/srv/volumes.json
fi
if [ "$node" = a ]; then
    [ "$(cat /sys/block/vdb/serial)" = srv-test-a-images ]
    /sbin/modprobe btrfs
    mkfs.btrfs -q /dev/vdb
    mount -t btrfs /dev/vdb /disk
    if [ -f /runner.img ]; then
        /sbin/modprobe tun
        /sbin/modprobe "$(cat /kvm-module)"
        echo '+cpu +memory +pids' >/sys/fs/cgroup/cgroup.subtree_control
        mkdir /sys/fs/cgroup/runner
        /sbin/ip tuntap add dev tap-demo mode tap user 101
        ip link set tap-demo up
    fi
fi
mkdir /disk/instances
if ! /ha-runner "$node"; then
    if [ -f /disk/instances/demo/serial.log ]; then tail -40 /disk/instances/demo/serial.log; fi
    drbdsetup events2 --now all
    dmesg | grep -i drbd | tail -60
    exit 1
fi
if [ "$node" != witness ]; then
    remaining=$(lvs --noheadings -o lv_name vg | awk '$1 != "pool" {print $1}' | sort)
    if grep -qw srv.cut=partial /proc/cmdline; then
        [ "$(echo "$remaining" | grep -c '^srv-ha-')" = 4 ]
    elif [ "$node" = a ]; then
        [ "$(echo "$remaining" | grep -c '^srv-')" = 2 ]
        [ "$(echo "$remaining" | grep -c '^srv-ha-')" = 0 ]
        echo "$remaining" | grep -qx foreign
    else
        [ -z "$remaining" ]
    fi
fi
echo "SRV-PASS runner $node"
