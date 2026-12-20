#!/bin/bash
# Debian 13 amd64. Pass the unpacked kernel tree and a directory containing
# apt download fio postgresql-17 postgresql-client-17 cpio plus missing deps.
set -euo pipefail
kernel=$(realpath "$1")
packages=$(realpath "$2")
chunk=${3:-64K}
case "$chunk" in 64K|256K) ;; *) echo 'expected 64K or 256K' >&2; exit 2;; esac
work=$(mktemp -d /var/tmp/thinbench.XXXXXXXX)
trap 'rm -rf "$work"' EXIT
cd "$work"
mkdir -p root/{bin,sbin,dev,proc,sys,run,tmp,etc/lvm,mnt,lib64}
for deb in "$packages"/*.deb; do dpkg-deb -x "$deb" root; done
cp /bin/busybox root/bin/
for name in lvm thin_check dmsetup modprobe mkfs.ext4 jq; do
    cp -L "$(command -v "$name")" root/sbin/
done
mkdir -p root/usr/sbin
ln -s /sbin/thin_check root/usr/sbin/thin_check
cp -a /usr/share/zoneinfo root/usr/share/
libs=$work/root/usr/lib/x86_64-linux-gnu
LD_LIBRARY_PATH=$libs:$libs/ceph ldd root/sbin/{lvm,thin_check,dmsetup,modprobe,mkfs.ext4,jq} \
    root/usr/bin/fio root/usr/lib/postgresql/17/bin/{initdb,postgres,pg_ctl,pgbench,psql} \
    root/usr/lib/postgresql/17/lib/plpgsql.so >deps
if grep 'not found' deps; then exit 1; fi
awk '/=> \// {print $3} $1 ~ /^\/lib64/ {print $1}' deps | sort -u | while read -r lib; do
    if [[ $lib != "$work"/* ]]; then cp -L --parents "$lib" root; fi
done
version=$(basename "$kernel"/lib/modules/*)
for driver in virtio_pci virtio_blk dm_thin_pool dm_snapshot ext4; do
    modprobe -d "$kernel" -S "$version" --show-depends "$driver" | awk '/^insmod/ {print $2}' | while read -r file; do
        install -D -m644 "$file" "root${file#"$kernel"}"
    done
done
cp "$kernel"/lib/modules/"$version"/modules.{builtin,builtin.modinfo,order} root/lib/modules/"$version"/
depmod -b root "$version"
cat >root/init <<'GUEST'
#!/bin/busybox sh
set -e
export PATH=/usr/lib/postgresql/17/bin:/sbin:/bin:/usr/bin
export LD_LIBRARY_PATH=/usr/lib/x86_64-linux-gnu:/usr/lib/x86_64-linux-gnu/ceph
/bin/busybox --install -s /bin
mount -t devtmpfs devtmpfs /dev
mount -t proc proc /proc
mount -t sysfs sysfs /sys
exec >/dev/console 2>&1
trap 'cat /tmp/server.log 2>/dev/null || :; poweroff -f' EXIT
mkdir /dev/shm
mount -t tmpfs tmpfs /dev/shm
chmod 1777 /tmp /dev/shm
printf 'root:x:0:0:root:/:/bin/sh\npostgres:x:100:100:postgres:/tmp:/bin/sh\n' >/etc/passwd
printf 'root:x:0:\npostgres:x:100:\n' >/etc/group
echo 'activation { udev_sync=0 udev_rules=0 monitoring=0 }' >/etc/lvm/lvm.conf
for m in virtio_pci virtio_blk dm_thin_pool dm_snapshot ext4; do /sbin/modprobe "$m"; done
lvm vgcreate bench /dev/vda
echo "CHUNK=$chunk"
lvm lvcreate -L 3G -c "$chunk" -T bench/pool
lvm lvcreate -V 1400M -T bench/pool -n live
mkfs.ext4 -q -F /dev/bench/live
mount /dev/bench/live /mnt
mkdir /mnt/db
chown postgres /mnt/db
pg() { su postgres -c "cd /tmp && $*"; }
pg 'initdb --locale=C -D /mnt/db -A trust >/dev/null'
pg 'pg_ctl -D /mnt/db -l /tmp/server.log -o "-k /tmp -c listen_addresses= -c jit=off -c autovacuum=off" start'
fio --name=fill --filename=/mnt/file --size=256M --rw=write --bs=1M --end_fsync=1 >/dev/null
for mode in on off off on; do
    echo "SNAPSHOT=$mode"
    pg 'pgbench -h /tmp -i -s 8 postgres'
    pg 'psql -h /tmp -d postgres -c CHECKPOINT'
    sync
    if [ "$mode" = on ]; then
        lvm lvcreate -s -an -pr -n held bench/live
        lvm lvs --noheadings -o lv_attr bench/held | grep -q 'Vr..-'
    fi
    lvm lvs -o lv_name,origin,lv_attr,data_percent bench
    fio --name=write --filename=/mnt/file --size=256M --rw=randwrite --bs=4k --direct=1 \
        --ioengine=psync --randseed=42 --fsync=1 --number_ios=4096 --percentile_list=95:99 --eta=never \
        --output-format=json --output=/tmp/fio.json
    jq -Mce '.jobs[0] | select(.error==0 and .sync.total_ios>0) | {write_ns:.write.clat_ns.percentile,fsync_ns:.sync.lat_ns.percentile,writes:.write.total_ios,syncs:.sync.total_ios}' /tmp/fio.json
    pg 'pgbench -h /tmp -n -c 4 -t 2048 --random-seed=42 -l postgres'
    awk '{print $3}' /tmp/pgbench_log.* | sort -n > /tmp/lat
    awk 'NR==7783 {print "pg_p95_us",$1} NR==8111 {print "pg_p99_us",$1} END {exit NR!=8192}' /tmp/lat
    rm /tmp/pgbench_log.*
    if [ "$mode" = on ]; then lvm lvremove -fy bench/held; fi
done
pg 'pg_ctl -D /mnt/db stop'
echo BENCH_OK
poweroff -f
GUEST
chmod 755 root/init
(cd root && find . -print0 | usr/bin/cpio --null -o -H newc -R 0:0) >initrd
truncate -s 4G disk.raw
timeout 1800 qemu-system-x86_64 -enable-kvm -cpu host -smp 2 -m 1536 -no-reboot -nodefaults \
    -display none -serial stdio -kernel "$kernel/boot/vmlinuz-$version" -initrd initrd \
    -append "console=ttyS0 quiet panic=1 chunk=$chunk" -drive file=disk.raw,if=virtio,format=raw,cache=none | tee log
grep -q '^BENCH_OK' log
