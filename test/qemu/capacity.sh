#!/bin/sh
# Guest only: run.py capacity attaches one fresh, sparse virtio disk.
set -eu
grep -qw 'srv.mode=capacity' /proc/cmdline
for module in virtio_pci virtio_blk dm_mod dm_thin_pool; do /sbin/modprobe "$module"; done
[ "$(cat /sys/block/vda/serial)" = srv-test-capacity-pv ]
[ ! -e /dev/vdb ]
mkdir -p /etc/lvm /run/lock/lvm /usr
ln -s /sbin /usr/sbin
cat >/etc/lvm/lvm.conf <<'EOF'
activation { udev_sync=0 udev_rules=0 monitoring=0 }
backup { backup=0 archive=0 }
EOF
vgcreate vg /dev/vda
lvcreate -y --type thin-pool -L 1G --chunksize 64K --zero y -n pool vg

i=0
for count in 1 10 100; do
    while [ "$i" -lt "$count" ]; do
        i=$((i+1))
        lvcreate -y -V 16M -T vg/pool -n "user$i" >/dev/null
        # Sequential data and a partial chunk at a sparse offset.
        dd if=/dev/urandom of="/dev/vg/user$i" bs=64k count=64 status=none
        dd if=/dev/urandom of="/dev/vg/user$i" bs=4k seek=3072 count=1 conv=fsync status=none
    done
    sync
    echo "Capacity lab: $count thin LVs"
    SRV_CAPACITY_LAB=vg/pool SRV_CAPACITY_COUNT=$count /vmrunner.test -test.run '^TestPoolCapacityLab$' -test.v
done

# Keep the extra pools and their LVs out of all timed inventories.
lvcreate -y --type thin-pool -L 1T --chunksize 1M --zero y -n large vg
lvcreate -y -V 512G -T vg/large -n sparse
dd if=/dev/urandom of=/dev/vg/sparse bs=1M seek=524287 count=1 conv=fsync status=none
SRV_CAPACITY_LAB=vg/large /vmrunner.test -test.run '^TestPoolCapacityLab$' -test.v

# Map real chunks in the guest; QEMU can keep zeroes sparse on the host.
# Leave enough data space for a full rewrite, so only metadata falls short.
lvcreate -y --type thin-pool -L 32G --poolmetadatasize 4M --chunksize 64K --zero y -n pressure vg
lvcreate -y -V 16G -T vg/pressure -n fill
offset=0
while [ "$offset" -lt 16384 ]; do
    dd if=/dev/zero of=/dev/vg/fill bs=1M seek="$offset" count=256 conv=fsync status=none
    offset=$((offset+256))
    status=$(dmsetup status --noflush vg-pressure-tpool)
    set -- $status
    [ "$3" = thin-pool ]
    [ $((100 * ${5%/*})) -lt $((90 * ${5#*/})) ] || break
done
SRV_CAPACITY_LAB=vg/pressure /vmrunner.test -test.run '^TestPoolCapacityLab$' -test.v

# Measure a classic COW area separately from the timed thin inventories.
/sbin/modprobe dm_snapshot
lvcreate -y -L 64M -n origin vg
lvcreate -y -s -L 16M -n classic vg/origin
dd if=/dev/urandom of=/dev/vg/origin bs=1M count=8 conv=fsync status=none
SRV_CAPACITY_LAB=vg /vmrunner.test -test.run '^TestPoolCapacityLab$' -test.v
echo SRV-PASS capacity
