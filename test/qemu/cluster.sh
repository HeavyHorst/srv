#!/bin/sh
set -eu
for module in virtio_pci virtio_blk virtio_net btrfs; do modprobe "$module"; done
mount -t btrfs /dev/vda /disk
chmod 755 /
ip link set lo up
ip link set eth0 up
case "$1" in
    store) id=2 ;;
    front) id=3 ;;
    a) id=4 ;;
    b) id=5 ;;
    *) exit 1 ;;
esac
ip addr add 192.0.2.$id/24 dev eth0
ip route add default via 192.0.2.1
export HOME=/tmp TS_NO_LOGS_NO_SUPPORT=true TS_AUTHKEY=test-key
if [ "$1" = store ]; then
    mkdir -p /run/sshd /disk/store
    chmod 700 /disk/store
    /sbin/sshd -e -f /dev/null -h /server -o AuthorizedKeysFile=/allowed -o PasswordAuthentication=no -o AllowUsers=root
    exec /front.test -test.v -test.run '^TestClusterClient$' -test.timeout=25m
fi
echo WAIT-CONTROL
read -r TS_CONTROL_URL login trusted source
export TS_CONTROL_URL
if [ "$1" = front ]; then
    cp /front /disk/ssh_host_ed25519_key
    sed "s/LOGIN/$login/" /front.json >/run/config
    /srv-front -config /run/config &
    while read -r action; do
        test "$action" = bytes
        echo BYTES "$(cat /sys/class/net/eth0/statistics/tx_bytes)"
        echo DONE bytes
    done
    exit 1
fi
if [ "$1" = a ]; then
    export SRV_MIGRATION_HOSTS_FILE=/migration.json
    export SRV_TRANSFER_NETWORK_SEND=48MiB/s SRV_TRANSFER_NETWORK_RECEIVE=96MiB/s
else
    export SRV_MIGRATION_SOURCES=${source:?}
    export SRV_TRANSFER_NETWORK_SEND=80MiB/s SRV_TRANSFER_NETWORK_RECEIVE=64MiB/s
fi
export SRV_TRANSFER_DISK_READ=1500MiB/s SRV_TRANSFER_DISK_WRITE=800MiB/s SRV_TRANSFER_CONCURRENCY=2
for module in $(cat /drivers) loop "$(cat /module)"; do modprobe "$module"; done
mount -t cgroup2 none /sys/fs/cgroup
echo '+cpu +memory +pids' >/sys/fs/cgroup/cgroup.subtree_control
mkdir /sys/fs/cgroup/runner
mkdir -p /etc/srv
echo '{"load":{"directory":"/disk/backup-load"}}' >/etc/srv/backup-stores.json
chmod 600 /etc/srv/backup-stores.json
pools='{}'
if [ -b /dev/vdb ]; then
    grep -qw "srv.mode=cluster-$1" /proc/cmdline
    test "$(cat /sys/block/vdb/serial)" = "srv-test-pv-$1"
    modprobe dm_thin_pool
    modprobe dm_snapshot
    mkdir -p /etc/lvm /run/lock/lvm /usr /var/lib
    ln -s /sbin /usr/sbin
    cat >/etc/lvm/lvm.conf <<'EOF'
activation { udev_sync=0 udev_rules=0 monitoring=0 }
backup { backup=0 archive=0 }
EOF
    vgcreate vg /dev/vdb
    lvcreate --type thin-pool -L 384M -n pool vg
    pools='{"thin":"vg/pool","thick":"vg"}'
fi
printf '{"pools":%s,"io_groups":{"default":{"read":"1200MiB/s","write":"600MiB/s"}}}\n' "$pools" >/etc/srv/volumes.json
export SRV_DATA_DIR=/disk/data SRV_VM_RUNNER_SOCKET=/run/runner.sock SRV_NET_HELPER_SOCKET=/run/net.sock
export SRV_COLD_STORAGE_HOST=192.0.2.2 SRV_COLD_STORAGE_KEY=/client SRV_COLD_STORAGE_KNOWN_HOSTS=/known_hosts
export SRV_MIGRATION_STORE=/disk/transfer SRV_OUTBOUND_IFACE=eth0 SRV_EXTRA_KERNEL_ARGS=quiet
export SRV_BASE_KERNEL=/disk/data/images/new SRV_BASE_ROOTFS=/disk/data/images/new.img
if [ ! -d /disk/data ]; then
    btrfs subvolume create /disk/data
    mkdir -p /disk/data/instances /disk/data/state /disk/data/images /disk/data/.host-locks /disk/transfer
    chmod 700 /disk/transfer
    touch /disk/data/.host-locks/payload.lock
    chmod 660 /disk/data/.host-locks/payload.lock
    cp /node-"$1" /disk/data/state/host_key
    (cd /disk/data/images && cp /new /new.img . && sha256sum new.img new >manifest.txt)
fi
mkdir -p /var/lib/srv-net-helper /var/run
/srv-net-helper -client-group root &
chmod 755 /receive
ln -s /receive /run/btrfs
start_runner() {
    PATH=/run:$PATH /runner -client-group root -firecracker-bin /firecracker -jailer-bin /jailer -cgroup-root /runner &
    runner=$!
    timeout 8 sh -c 'until [ -S /run/runner.sock ] && [ -S /run/net.sock ]; do sleep .1; done'
}
start_runner
start_srv() {
    /sbin/setpriv --regid 101 --clear-groups /srv -hostname "node-$1" -admin-users "$login" -allowed-users "$login" -trusted-frontends "$trusted" &
    daemon=$!
}
start_srv "$1"
echo NODE-UP
while read -r action; do
    case "$action" in
        io-probe)
            # Use a separate, disposable helper cgroup. Never move the runner
            # or the guests. Buffered CoW writeback may not follow the writer.
            if grep -qw io /sys/fs/cgroup/cgroup.controllers; then
                echo +io >/sys/fs/cgroup/cgroup.subtree_control
                cg=/sys/fs/cgroup/transfer-probe
                mkdir "$cg"
                dev=$(cat /sys/class/block/vda/dev)
                echo "$dev wbps=4194304" >"$cg/io.max"
                sh -ec 'echo $$ > /sys/fs/cgroup/transfer-probe/cgroup.procs; dd if=/dev/zero of=/disk/io-probe bs=1M count=8; sync'
                echo IO-PROBE max "$(cat "$cg/io.max")" stat "$(cat "$cg/io.stat")"
                rm /disk/io-probe
                rmdir "$cg"
            else
                echo IO-PROBE no-io-controller
            fi ;;
        local-disk) test -f /disk/data/instances/cold/disk/rootfs.img ;;
        evicted) test ! -e /disk/data/instances/cold/disk/rootfs.img ;;
        lv-clean) test "$(lvs --noheadings -o lv_name vg | xargs)" = pool ;;
        lv-proof)
            # Exactly one managed root in this otherwise idle VG.
            lv=$(echo /dev/vg/srv-*)
            test -b "$lv"
            uuid=$(lvs --noheadings -o lv_uuid "vg/${lv##*/}")
            digest=$(sha256sum "$lv")
            echo LV-PROOF "${lv##*/}" $uuid "${digest%% *}" ;;
        cut-hydrate|corrupt-hydrate)
            # Wait for the runner's sequential image write, not lvcreate,
            # zeroing, or the remote receive. The token (path) is reused.
            timeout 45 sh -ec '
                while :; do
                    for fd in /proc/"$1"/fd/*; do
                        test "$fd" -ef "$2" || continue
                        read -r key pos <"/proc/$1/fdinfo/${fd##*/}" || continue
                        test "$key" = pos: && test "$pos" -ge 1048576 || continue
                        kill -STOP "$1"
                        exit 0
                    done
                    sleep .01
                done' sh "$runner" "$lv"
            timeout 3 sh -c 'until grep -q "^State:.*T (stopped)" "/proc/$1/status"; do sleep .01; done' sh "$runner"
            grep -q '"State":"creating"' /var/lib/srv-block/claims.json
            if [ "$action" = cut-hydrate ]; then
                kill -9 "$runner"
                wait "$runner" || test "$?" = 137
                rm /run/runner.sock
                start_runner
            else
                # Damage the already copied ext4 superblock on the unpublished
                # replacement only. The runner's readback must reject it.
                test "$(cat /sys/block/vdb/serial)" = "srv-test-pv-$1"
                dd if=/dev/zero of="$lv" bs=4096 count=1 conv=notrunc,fsync
                kill -CONT "$runner"
            fi ;;
        bytes) echo BYTES "$(cat /sys/class/net/eth0/statistics/tx_bytes)" ;;
        probe)
            # During the comparison each host has at most one VM. Don't
            # send probes via the default route when its tap is absent.
            progress=
            if ip route get 172.28.0.2 | grep -q 'dev tap'; then
                progress=$(wget -T 1 -qO- http://172.28.0.2:8080/progress || :)
            fi
            echo PROBE "$progress" ;;
        journal-clean) /front.test -test.v -test.run '^TestClusterClean$' ;;
        hide-base) mv /disk/data/image-bases /disk/data/hidden-bases ;;
        restore-base) mv /disk/data/hidden-bases /disk/data/image-bases ;;
        no-base\ *|shared-base\ *)
            manifest=$(echo /disk/transfer/sources/*/pre-"${action#* }"/manifest.json)
            grep -q '"transfer"' "$manifest"
            case "$action" in
                shared-base\ *) grep -q '"base"' "$manifest" ;;
                no-base\ *) if grep -q '"base"' "$manifest"; then exit 1; fi ;;
            esac ;;
        root-hash\ *)
            digest=$(sha256sum "/disk/data/instances/${action#root-hash }/disk/rootfs.img")
            echo ROOT-HASH "${digest%% *}" ;;
        volume-hash\ *)
            digest=$(sha256sum "/disk/data/instances/durable/volumes/${action#volume-hash }")
            echo VOLUME-HASH "${digest%% *}" ;;
        shutdown-load\ *)
            grep '^shutdown-load ' "/disk/data/instances/${action#shutdown-load }/serial.log" | tail -1 ;;
        cut-prune\ *) echo "$daemon ${action#cut-prune }" >/run/cut-prune ;;
        kill-source) kill -9 "$daemon" ;;
        restart-source)
            wait "$daemon" || test "$?" = 137
            start_srv "$1" ;;
        replay\ *)
            kill "$daemon"
            wait "$daemon" || :
            LOGIN="$login" TOKEN="${action#replay }" /front.test -test.v -test.run '^TestClusterReplay$' ;;
        parent\ *)
            token=${action#parent }
            if [ "$1" = a ]; then
                test -f /disk/transfer/sources/*/pre-"$token"/manifest.json
                test -f /disk/transfer/sources/*/pre-"$token"/disk/rootfs.img
            else
                test -f "/disk/transfer/.precopy-$token"
                test -f "/disk/transfer/objects/$token/disk/rootfs.img"
            fi ;;
        pending\ *)
            token=${action#pending }
            test -f "/disk/transfer/.precopy-$token.intent"
            test ! -e "/disk/transfer/.precopy-$token"
            test ! -e "/disk/transfer/objects/$token" ;;
        gone\ *)
            token=${action#gone }
            test ! -e "/disk/transfer/objects/$token"
            test ! -e "/disk/transfer/.precopy-$token"
            test ! -e "/disk/transfer/.precopy-$token.intent"
            test -f "/disk/transfer/deleted/$token" ;;
        source-gone\ *)
            for path in /disk/transfer/sources/*/"${action#source-gone }"; do
                test ! -e "$path"
            done ;;
        clean) test -z "$(find /disk/transfer -name '.stage-*' -o -name 'pre-*' -o -name '.precopy-*')" ;;
        lose-create)
            timeout 20 sh -c 'until grep -q "starting Firecracker" /disk/data/instances/uncertain/serial.log 2>/dev/null; do sleep .05; done'
            kill -9 "$daemon"
            wait "$daemon" || : ;;
        disconnect)
            # Keep draining virtio RX. A down link can stall the shared QEMU
            # hub, including the independent client-to-frontend connection.
            /sbin/nft -f - <<'EOF'
table ip outage {
    chain input { type filter hook input priority -300; iifname "eth0" drop; }
    chain output { type filter hook output priority -300; oifname "eth0" drop; }
}
EOF
            ;;
        reconnect) /sbin/nft delete table ip outage ;;
        low) /sbin/fallocate -l 2G /disk/filler; sync ;;
        full)
            /sbin/fallocate -l 2G /disk/filler
            if dd if=/dev/zero of=/disk/tail bs=1M 2>/run/full; then exit 1; fi
            grep -qi 'no space left on device' /run/full
            sync
            rm /run/hold ;;
        free) rm -f /disk/filler /disk/tail; sync ;;
        hold) touch /run/hold ;;
        yield-live) touch /run/yield-live ;;
        backup-active)
            timeout 15 sh -c 'until test -f /disk/data/instances/saving/.offsite-*/rootfs; do sleep .01; done' ;;
        hold-live) touch /run/live /run/hold ;;
        truncate) touch /run/truncate; rm /run/hold ;;
        lose-ack)
            intent=$(echo /disk/transfer/.precopy-*.intent)
            test -f "$intent"
            receipt=${intent%.intent}
            echo "$daemon" >/run/lose-ack
            rm /run/hold
            timeout 30 sh -c 'until test -f "$1"; do sleep .05; done' sh "$receipt"
            grep -q '^State:.*T (stopped)' "/proc/$daemon/status"
            kill -9 "$daemon"
            wait "$daemon" || :
            rm /run/lose-ack
            echo ACK-LOST "${receipt##*.precopy-}"
            start_srv "$1" ;;
        release) rm /run/hold ;;
        block-import)
            mkdir /disk/data/instances/risk
            rm /run/hold ;;
        check-incoming\ *)
            test -f "/disk/transfer/.incoming-${action#check-incoming }"
            test -d "/disk/transfer/objects/${action#check-incoming }"
            rmdir /disk/data/instances/risk ;;
        discard\ *)
            test ! -e /disk/data/instances/risk
            /cold-store --root /disk/transfer --discard "${action#discard }"
            test ! -e "/disk/transfer/objects/${action#discard }"
            test ! -e "/disk/transfer/.incoming-${action#discard }"
            test -f "/disk/transfer/deleted/${action#discard }" ;;
        *) exit 1 ;;
    esac
    echo "DONE $action"
done
