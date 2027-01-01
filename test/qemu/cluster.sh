#!/bin/sh
set -eu
for module in virtio_pci virtio_blk virtio_net btrfs; do modprobe "$module"; done
if [ "$1" = witness ]; then
    # Only the local journal and tsnet state persist. No PV or replica.
    test -f /ha.template && test ! -e /dev/vdb || exit 1
    test "$(cat /sys/block/vda/serial)" = srv-test-witness
fi
mount -t btrfs /dev/vda /disk
chmod 755 /
ip link set lo up
ip link set eth0 up
case "$1" in
    store) id=2 ;;
    front|witness) id=3 ;;
    a) id=4 ;;
    b) id=5 ;;
    restore) id=6 ;;
    *) exit 1 ;;
esac
transport=ssh
if [ -f /restore-mode ]; then read -r transport </restore-mode; fi
ip addr add 192.0.2.$id/24 dev eth0
ip route add default via 192.0.2.1
export HOME=/tmp TS_NO_LOGS_NO_SUPPORT=true TS_AUTHKEY=test-key
if [ ! -f /benchmark ]; then
    # Disposable encryption fixture shared by the two writers and dump reader.
    export SRV_STORE_ENCRYPTION_KEY=AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=
fi
if [ "$1" = store ]; then
    mkdir -p /run/sshd /disk/store
    chmod 700 /disk/store
    if [ ! -f /benchmark ]; then
        mkdir -p /disk/shared
        chmod 700 /disk/shared
        echo "restrict,command=\"SRV_TRANSFER_STANDALONE=1 /srv-store shared /disk/shared full\" $(cat /shared.pub)" >>/allowed
    fi
    if [ "$transport" = s3 ]; then
        mkdir -p /disk/s3/backups
        /sbin/versitygw --access testuser --secret test-only-secret posix /disk/s3 >/tmp/gateway.log 2>&1 &
        timeout 15 sh -c 'until nc -w 1 127.0.0.1 7070 </dev/null; do sleep .2; done' || { cat /tmp/gateway.log; exit 1; }
    fi
    if [ -f /ha-store.sh ]; then . /ha-store.sh; fi
    if [ -f /restore-mode ] && [ "$transport" != directory ]; then
        # Read-only physical inventory, independent of the store's list API.
        root=/disk/shared
        if [ "$transport" = s3 ]; then root=/disk/s3/backups/qemu; fi
        cat >/run/ha-objects <<'EOF'
#!/bin/sh
set -eu
cd "$1"
find indexes chunks -type f
echo end
EOF
        chmod 700 /run/ha-objects
        /bin/busybox nc -ll -p 7010 -e /run/ha-objects "$root" &
    fi
    /sbin/sshd -e -f /dev/null -h /server -o AuthorizedKeysFile=/allowed -o PasswordAuthentication=no -o AllowUsers=root
    timeout=25m
    if [ -f /ha-bench.sh ]; then timeout=4h; fi
    if [ -f /benchmark ]; then timeout=2h; fi
    if [ -f /benchmark-sparse ]; then timeout=12h; fi
    if [ -f /ha.template ]; then
        # The driver names the inhibited asset only after reaping its QEMU.
        # Allow for whole-second BusyBox dates and the management clock lead.
        cat >/run/probe <<'EOF'
#!/bin/sh
set -eu
test "$1" = "$PROBE_ASSET"
sleep 1
observed=$(date +%s)
sleep 3
echo "$1" >>"$PROBE_LOG"
printf '{"asset":"%s","power":"%s","restart_inhibited":true,"replication_paths_blocked":%s,"observed_unix":%s}' \
    "$1" "${PROBE_POWER:-off}" "${PROBE_BLOCKED:-false}" "$observed"
EOF
        chmod 700 /run/probe
        exec /front.test -test.v -test.run '^TestHAClient$' -test.timeout="$timeout"
    fi
    exec /front.test -test.v -test.run '^TestClusterClient$' -test.timeout="$timeout"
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
# Enforce isolation outside the returning kernel, on both surviving peers.
# Use actual DRBD endpoints: the three allocated ports need not be equal.
ha_filter() {
    case "$3" in
        a) peer=192.0.2.4 ;;
        b) peer=192.0.2.5 ;;
        *) exit 1 ;;
    esac
    drbdsetup events2 --now "$2" >/run/paths
    ports=$(awk -v peer="$peer" '
        /^exists path / {
            for (i=1; i<=NF; i++) {
                if ($i ~ /^local:/) split($i,l,":")
                if ($i ~ /^peer:/) split($i,p,":")
            }
            if (p[3] == peer && / established:no( |$)/) print l[4], p[4]
        }' /run/paths)
    op=$1
    set -- $ports
    test "$#" = 2
    iptables "$op" INPUT -s "$peer" -p tcp --dport "$1" -j DROP
    iptables "$op" OUTPUT -d "$peer" -p tcp --dport "$2" -j DROP
}
ha_boot_receipt() {
    record=/disk/data/jailer/.ha-v1/$2/record.json
    if [ "$1" = ha-stale-boot ]; then
        cp "$record" /run/good-receipt
        sed -i "s/\"BootID\":\"$(cat /proc/sys/kernel/random/boot_id)\"/\"BootID\":\"$(cat /proc/sys/kernel/random/uuid)\"/" "$record"
        ! cmp -s "$record" /run/good-receipt
    else
        mv /run/good-receipt "$record"
    fi
}
if [ "$1" = restore ]; then
    test ! -d /disk/data
    export SRV_HOSTNAME=restore SRV_EXTERNAL_UPLINKS=eth0 SRV_VM_NETWORK_CIDR=172.29.0.0/16
    trusted=
elif [ -f /ha.template ]; then
    hostname "$1"
    export SRV_HOSTNAME=$1 SRV_DATA_DIR=/disk/data SRV_VM_RUNNER_SOCKET=/run/runner.sock
    modprobe crc32c_generic
    modprobe drbd_transport_tcp
    grep '^9\.' /sys/module/drbd/version
    mkdir -p /etc/drbd.d /var/lib/drbd /var/lock /var/run/drbd
    echo 'global { usage-count no; }' >/etc/drbd.conf
    if [ ! -d /disk/data ]; then
        btrfs subvolume create /disk/data
        mkdir -m 700 /disk/data/state
        cp "/$1" /disk/data/state/host_key
    fi
    /front.test -test.v -test.run '^TestHAEnroll$' -test.timeout=45s
    read -r a b witness maintenance
    export SRV_HA_FILE=/run/ha.json
    export SRV_METRICS_ADDR=127.0.0.1:9464
    manager=${source:?}
    test "$manager" != "$trusted"
    sed "s/ID_a/$a/;s/ID_b/$b/;s/ID_witness/$witness/;s/ID_manager/$manager/" /ha.template >"$SRV_HA_FILE"
    trusted=
    chmod 600 "$SRV_HA_FILE"
    if [ "$1" = witness ]; then
        for module in $(cat /drivers); do modprobe "$module"; done
        /runner -client-group root &
        timeout 8 sh -c 'until [ -S /run/runner.sock ]; do sleep .1; done'
        /srv -allowed-users "$login" -admin-users "$login" &
        while read -r action; do
            case "$action" in
                ha-sync) sync ;;
                ha-runner-offline) mv /run/runner.sock /run/runner.offline ;;
                ha-runner-online) mv /run/runner.offline /run/runner.sock ;;
                ha-history-gap\ *)
                    # Drop the observer before the partition. Only a fresh
                    # kernel snapshot can establish the surviving state.
                    drbdsetup events2 "${action#* }" >/run/history &
                    reader=$!
                    timeout 10 sh -ec 'until grep -q "^exists -" /run/history; do sleep .1; done'
                    kill "$reader"
                    wait "$reader" || : ;;
                ha-owner-absent\ *)
                    args=${action#* }
                    timeout 45 sh -ec 'until drbdsetup events2 --now "$1" | grep -q " peer-node-id:$2 .*connection:Connecting "; do sleep .1; done' sh "${args% *}" "${args#* }" ;;
                ha-filter\ *) ha_filter ${action#* } ;;
                ha-stale-boot\ *|ha-good-boot\ *) ha_boot_receipt $action ;;
                backup-clock\ *) date -u -s "@${action#backup-clock }" ;;
                *) exit 1 ;;
            esac
            echo DONE "$action"
        done
        wait
        exit 1
    fi
    export SRV_EXTERNAL_UPLINKS=eth0
elif [ "$1" = a ]; then
    export SRV_MIGRATION_HOSTS_FILE=/migration.json
    export SRV_TRANSFER_NETWORK_SEND=48MiB/s SRV_TRANSFER_NETWORK_RECEIVE=96MiB/s
else
    export SRV_MIGRATION_SOURCES=${source:?}
    export SRV_TRANSFER_NETWORK_SEND=80MiB/s SRV_TRANSFER_NETWORK_RECEIVE=64MiB/s
fi
export SRV_TRANSFER_DISK_READ=1500MiB/s SRV_TRANSFER_DISK_WRITE=800MiB/s SRV_TRANSFER_CONCURRENCY=2
# Exercise the runner's real read limiter on the instrumented Thin owner.
if [ -f /ha-reserve.sh ] && [ "$1" = b ]; then export SRV_TRANSFER_DISK_READ=8MiB/s; fi
for module in $(cat /drivers) loop "$(cat /module)"; do modprobe "$module"; done
mount -t cgroup2 none /sys/fs/cgroup
echo '+cpu +memory +pids' >/sys/fs/cgroup/cgroup.subtree_control
mkdir /sys/fs/cgroup/runner
mkdir -p /etc/srv
if [ "$transport" = directory ]; then
    modprobe 9pnet_virtio
    modprobe 9p
    mkdir /archive /run/hidden
    mount -t 9p -o trans=virtio,version=9p2000.L,cache=none,msize=262144 archive /archive
fi
echo '{"load":{"directory":"/disk/backup-load"}}' >/etc/srv/backup-stores.json
chmod 600 /etc/srv/backup-stores.json
pools='{}'
devices='{}'
if [ -b /dev/vdc ]; then
    test "$1" = a && test "$(cat /sys/block/vdc/serial)" = srv-test-raw || exit 1
    if [ ! -d /disk/data ]; then mkfs.ext4 -q /dev/vdc; fi
    devices='{"raw":"/dev/vdc"}'
fi
if [ -b /dev/vdb ]; then
    grep -qw "srv.mode=cluster-$1" /proc/cmdline
    test "$(cat /sys/block/vdb/serial)" = "srv-test-pv-$1"
    modprobe dm_thin_pool
    modprobe dm_snapshot
    mkdir -p /etc/lvm /run/lock/lvm /usr /var/lib
    ln -s /sbin /usr/sbin
    cat >/etc/lvm/lvm.conf <<'EOF'
# Only vdb is a host PV. Scanning guest DRBD devices can race the
# runner's exclusive-opener check while it removes a Thin parent.
devices { global_filter = [ "a|^/dev/vdb$|", "r|.*|" ] }
activation { udev_sync=0 udev_rules=0 monitoring=0 }
backup { backup=0 archive=0 }
EOF
    if [ ! -d /disk/srv-block ]; then
        vgcreate vg /dev/vdb
        pool_size=384M
        # Before injecting pressure, allow the return cut to start with
        # both HA VMs present (720 MiB demand plus usage and headroom).
        if [ -f /ha-precopy ]; then pool_size=1280M; fi
        if [ -f /ha-bench.sh ]; then pool_size=$(( $(blockdev --getsize64 /dev/vdb) / 1048576 - 512 ))M; fi
        # Charge the 180 MiB replica set, its previous Thin cut, a full
        # rewrite with replica margins and the operating reserve together.
        if [ -f /restore-mode ] && [ "$1" = b ]; then pool_size=896M; fi
        if [ -f /benchmark-large ]; then pool_size=10G; fi
        lvcreate --type thin-pool -L "$pool_size" -n pool vg
        # First use splits vg-pool into the pool alias and -tpool mapper.
        # Establish that topology before comparing abort inventories.
        if [ -f /ha-precopy ] && [ "$1" = b ]; then
            lvcreate -y -V 4M -T vg/pool -n warmup
            lvremove -fy vg/warmup
        fi
        mkdir -m 700 /disk/srv-block
    else
        # Activate origins, respecting the skip flag on inactive thin parents.
        lvm vgchange -ay vg
        if [ "$transport" = directory ] && [ "$1" = b ] && [ "${maintenance:-}" != maintenance ]; then
            # Before the runner starts, prove the same journalled snapshot
            # survived in LVM but not in the new kernel's device mappings.
            read -r snap uuid </disk/thin-cut
            test ! -e "/dev/vg/$snap"
            lvs --noheadings -o lv_uuid,lv_attr,pool_lv "vg/$snap" >/run/thin-cut
            awk -v id="$uuid" '$1 == id && $2 ~ /^Vr..-....k$/ && $3 == "pool" {found=1} END {exit !found}' /run/thin-cut
            echo HA-THIN-INACTIVE "$snap" "$uuid"
        fi
    fi
    mkdir /var/lib/srv-block
    mount --bind /disk/srv-block /var/lib/srv-block
    pools='{"thin":"vg/pool","thick":"vg"}'
fi
configure_volumes() {
    printf '{"block_verify":"%s","pools":%s,"devices":%s,"io_groups":{"default":{"read":"1200MiB/s","write":"600MiB/s"}}}\n' \
        "$1" "$pools" "$devices" >/etc/srv/volumes.tmp
    mv /etc/srv/volumes.tmp /etc/srv/volumes.json
}
if [ -f /benchmark ]; then configure_volumes full; else configure_volumes shadow; fi
export SRV_DATA_DIR=/disk/data SRV_VM_RUNNER_SOCKET=/run/runner.sock SRV_NET_HELPER_SOCKET=/run/net.sock
export SRV_COLD_STORAGE_HOST=192.0.2.2 SRV_COLD_STORAGE_KEY=/client SRV_COLD_STORAGE_KNOWN_HOSTS=/known_hosts
export SRV_MIGRATION_STORE=/disk/transfer SRV_OUTBOUND_IFACE=eth0 SRV_EXTRA_KERNEL_ARGS=quiet
export SRV_BASE_KERNEL=/disk/data/images/new SRV_BASE_ROOTFS=/disk/data/images/new.img
if [ ! -d /disk/data/instances ]; then
    if [ ! -d /disk/data ]; then btrfs subvolume create /disk/data; fi
    mkdir -p /disk/data/instances /disk/data/state /disk/data/images /disk/data/.host-locks /disk/transfer
    chmod 700 /disk/transfer
    touch /disk/data/.host-locks/payload.lock
    chmod 660 /disk/data/.host-locks/payload.lock
    if [ ! -f /ha.template ]; then cp /node-"$1" /disk/data/state/host_key; fi
    if [ "$1" = restore ]; then cp /restore /disk/data/state/host_key; fi
    (cd /disk/data/images && cp /new /new.img . && sha256sum new.img new >manifest.txt)
fi
mkdir -p /var/lib/srv-net-helper /var/run
if [ "${maintenance:-}" = maintenance ]; then
    (umask 077; : >/etc/srv/ha-maintenance)
fi
# Reconciliation still needs the cleanup RPC for the old boot's dead VM.
# The helper alone creates no guest interfaces.
/srv-net-helper -client-group root &
nethelper=$!
chmod 755 /receive
ln -s /receive /run/btrfs
if [ -f /benchmark ]; then
    # Only the runner has /run on PATH. Keep the tools' stdout and exit codes intact.
    cat >/run/timed <<'EOF'
#!/bin/sh
name=${0##*/}
read -r start _ </proc/uptime
"/sbin/$name" "$@"
rc=$?
read -r end _ </proc/uptime
echo "$name $start $end" >>/run/times
exit "$rc"
EOF
    chmod +x /run/timed
    for tool in lvm lvs lvcreate lvremove lvchange dmsetup thin_delta; do ln -s /run/timed /run/"$tool"; done
fi
start_runner() {
    PATH=/run:$PATH /runner -client-group root -firecracker-bin /firecracker -jailer-bin /jailer -cgroup-root /runner &
    runner=$!
    timeout 8 sh -c 'until [ -S /run/runner.sock ] && [ -S /run/net.sock ]; do sleep .1; done'
}
start_runner
start_srv() {
    /sbin/setpriv --regid 101 --clear-groups /srv -hostname "${SRV_HOSTNAME:-node-$1}" -admin-users "$login" -allowed-users "$login" -trusted-frontends "$trusted" &
    daemon=$!
}
start_srv "$1"
echo NODE-UP
install_ha_hook() {
    cat >/run/ha-hook <<'EOF'
#!/bin/sh
test "$2" = --ha-v1 || exit 1
if [ -f /run/policy-hooks ]; then echo "$1" >>/run/policy-hooks; fi
if [ -f /run/bench-freezes ]; then
    /bin/busybox nc "$1" 7000 | while IFS= read -r line; do
        case "$line" in
            FROZEN\ *|THAWED\ *)
                read -r now _ </proc/uptime
                echo "BENCH-${line%% *} $now" >>/run/bench-freezes || exit 1 ;;
        esac
        printf '%s\n' "$line"
    done
    exit $?
fi
if [ "${HA_CUT:-}" = pending ]; then
    /bin/busybox nc "$1" 7000 | while read -r line; do
        case "$line" in
            FROZEN\ *)
                cp /disk/data/jailer/.ha-v1/*/backup-v1.json /run/cut-receipt || exit 1
                kill -9 "$HA_RUNNER_PID" ;;
            *) echo "$line" ;;
        esac
    done
    exit $?
fi
exec /bin/busybox nc "$1" 7000
EOF
    chmod 700 /run/ha-hook
}
live_backup_test() {
    install_ha_hook
    HA_BACKUP_STORE="${action##* }" HA_BACKUP_MODE="$1" HA_RUNNER_PID="$runner" \
        /front.test -test.v -test.run '^TestHALiveBackupReservation$' -test.timeout=120s
}
candidate_ids() {
    stat -c '%d:%i' "$1" "$1/root.raw" "$1/archive.raw" "$1/db.raw" "$1/scratch.raw" | tr '\n' ','
}
check_candidate() {
    # The controller keeps the reservation across copier deaths. Never
    # follow a replacement or sweep the parent directory on recovery.
    test ! -L "$1" && test ! -L "$1/root.raw" && test ! -L "$1/archive.raw" &&
        test ! -L "$1/db.raw" && test ! -L "$1/scratch.raw" &&
        test "$(candidate_ids "$1")" = "$2"
}
clean_candidate() {
    if [ ! -e "$1" ]; then
        test ! -L "$1"
    else
        check_candidate "$1" "$2" && rm "$1/root.raw" "$1/archive.raw" "$1/db.raw" "$1/scratch.raw" && rmdir "$1"
    fi
}
capture_inventory() {
    lvs -a --noheadings -o lv_name,lv_uuid,lv_tags vg >/run/ha-devices
    dmsetup info -c --noheadings -o name,uuid >>/run/ha-devices
    # LVM pads every row to the longest name (including retained cuts).
    awk '{$1=$1; print}' /run/ha-devices | sort
}
backup_inventory() {
    lvs --noheadings --separator : -o lv_name,lv_uuid,origin,origin_uuid,lv_attr,pool_lv,lv_tags,lv_descendants,thin_id vg >/run/backup-lvs
    sort /run/backup-lvs
}
without_references() {
    # Only omit the exact name/UUID pairs checked by the controller. Keep
    # every device-mapper entry, even one for a supposedly inactive cut.
    awk 'NR==FNR {ref[$1]=$2; next} !($1 in ref && $2==ref[$1])' /run/checked-refs "$1"
}
thin_inventory() {
    origin=$1
    inactive=$2
    set -- "vg/$origin" "vg/$inactive"
    if [ "$inactive" = reference ]; then set -- "$@" vg/cut; fi
    lvs --noheadings --separator : -o lv_name,lv_uuid,thin_id,pool_lv_uuid,origin_uuid,lv_attr,lv_tags,lv_descendants,vg_uuid \
        "$@" >/run/thin-lvs
    dmsetup info -c --noheadings -o name,uuid,attr >/run/thin-maps
    cat /run/thin-lvs
    sort /run/thin-maps
    awk -F: -v lv="$origin" -v inactive="$inactive" -v expected="$#" '
        NR == FNR {maps[$1]=$2; attr[$1]=$3; next}
        {
            sub(/^ +/, "", $1)
            if (!$2 || uuid[$2]++ || $3 !~ /^[1-9][0-9]*$/ || thin[$3]++ || !$4 || (pool && pool != $4)) exit 1
            pool=$4
            name=$1; gsub(/-/, "--", name); name="vg-" name
            dm=$9 $2; gsub(/-/, "", dm)
            if ($1 == inactive) {
                if ($6 != "Vri---tz-k" || name in maps) exit 1
            } else if (maps[name] != "LVM-" dm || attr[name] != ($1 == lv ? "L--w" : "L--r")) exit 1
            if ($1 == lv) {
                if ($5 || $6 !~ /^Vw..a/ || !$7) exit 1
                id=$2; children=$8
            } else {
                if ($7 != "lab." $1 || $8 || !$5 || (parent && parent != $5)) exit 1
                if ($1 == "cut" && $6 != "Vri-a-tz-k") exit 1
                parent=$5
            }
        }
        END {
            if (FNR != expected || !id || id != parent) exit 1
            if (expected == 2 && children != "foreign") exit 1
            if (expected == 3 && children != "reference,cut" && children != "cut,reference") exit 1
        }' /run/thin-maps /run/thin-lvs
}
restart_thin_runner() {
    thin_inventory "$lv" "$1" >/run/thin-saved
    cat /run/thin-saved
    kill "$runner"
    wait "$runner" || :
    rm -f /run/runner.sock
    start_runner
}
check_thin_restart() {
    thin_inventory "$lv" "$1" >/run/thin-restarted
    cat /run/thin-restarted
    cmp /run/thin-saved /run/thin-restarted
}
remove_thin_snapshot() {
    id=$(awk -F: -v name="$1" '$7 == "lab." name {print $2}' /run/thin-lvs)
    test -n "$id"
    lvremove -y --select "vg_name=vg && lv_name=$1 && lv_uuid=$id && origin=$lv && lv_tags={lab.$1} && lv_descendants=[]"
}
ha_pressure() {
    if [ "$1" = thin ]; then
        # Cross the physical stop threshold, leaving room for guest writes.
        count=$(lvs --noheadings --units m --nosuffix -o lv_size,data_percent vg/pool |
            awk '{print int($1 * (91 - $2) / 100)}')
        test "$count" -gt 0
        lvcreate -y -V "${count}M" -T vg/pool -n pressure
        dd if=/dev/zero of=/dev/vg/pressure bs=1M count="$count" oflag=direct conv=fsync
        lvs --noheadings -o data_percent vg/pool >/run/thin-pressure
        echo HA-THIN-PRESSURE "$(cat /run/thin-pressure)"
        awk '$1 >= 90 && $1 < 95 {ok=1} END {exit !ok}' /run/thin-pressure
    else
        test "$1" = vg
        lvcreate -y -l 100%FREE -n pressure vg
        test "$(lvm vgs --noheadings -o vg_free_count vg | awk '{print $1}')" = 0
    fi
    lvs --noheadings -o lv_uuid vg/pressure >/run/pressure-id
}
ha_relieve() {
    read -r id </run/pressure-id
    test -n "$id"
    test "$(lvs --noheadings -o lv_uuid vg/pressure | awk '{print $1}')" = "$id"
    lvremove -fy --select "vg_name=vg && lv_name=pressure && lv_uuid=$id && lv_descendants=[]"
    test ! -e /dev/vg/pressure
    rm /run/pressure-id
}
origin_lv() {
    # Matrix origins have distinct sizes. Ignore retained snapshots and
    # don't trust a migration manifest to select the source LV.
    lv=$(lvs --noheadings --units b --nosuffix -o lv_name,lv_size,origin vg |
        awk -v size="$1" '$1 ~ /^srv-/ && $2 == size && NF == 2 {print $1}')
    test -b "/dev/vg/$lv"
}
ha_detached_hash() (
    if [ -b "$2" ]; then
        size=$(blockdev --getsize64 "$2")
    else
        test -f "$2"
        size=$(stat -c %s "$2")
    fi
    digest=$(sha256sum "$2")
    echo "HA-DISK $1 $size ${digest%% *}"
)
if [ -f /restore-mode ]; then
    . /ha-disks.sh
    . /ha-exhaust.sh
fi
while read -r action; do
    case "$action" in
        bench-*) sh /ha-bench.sh $action ;;
        ha-arm-delta\ *)
            # The first comparison runs after thaw and before any payload read.
            test ! -e /run/thin_delta && test ! -e /run/delta-ack || exit 1
            echo "/disk/data/jailer/.ha-v1/${action#* }/backup-v1.json" >/run/delta-intent
            cat >/run/thin_delta <<'EOF'
#!/bin/sh
set -eu
rm /run/thin_delta
read -r intent </run/delta-intent
grep -q '"Phase":"streaming"' "$intent"
timeout 10 nc "$(cat /run/ha-guest)" 7008 </dev/null >/run/delta-ack
grep -q '"Phase":"streaming"' "$intent"
exec /sbin/thin_delta "$@"
EOF
            chmod 700 /run/thin_delta ;;
        ha-stream-delta)
            cat /run/delta-ack
            rm /run/delta-ack /run/delta-intent ;;
        ha-hash-cut|ha-hash-full)
            if [ "$1" = b ] && [ "$action" = ha-hash-cut ]; then
                # Thin cuts survive publication; there is no lvremove to intercept.
                : >/run/cut-hashes
            else
                ha_hash_cut
            fi ;;
        ha-disks\ cut)
            if [ "$1" = b ] && [ ! -e /run/lvremove ]; then
                while read -r snap uuid; do
                    ha_disk_spec "${snap##*-}"
                    test "$(lvs --noheadings -o lv_uuid "vg/$snap" | awk '{print $1}')" = "$uuid"
                    lvchange -ay -K "vg/$snap"
                    dd if="/dev/vg/$snap" iflag=direct of=/disk/cut.img bs=1M count="$mib"
                    lvchange -an "vg/$snap"
                    test "$(stat -c %s /disk/cut.img)" = "$((mib << 20))"
                    ha_detached_hash "$id" /disk/cut.img >>/run/cut-hashes
                    rm /disk/cut.img
                done </run/checked-refs
            else
                rm /run/lvremove
            fi
            test "$(wc -l </run/cut-hashes)" = 3
            cat /run/cut-hashes ;;
        ha-disks\ *) ha_disks ${action#* } ;;
        ha-objects)
            if [ "$transport" = directory ]; then
                (cd /archive/shared && find indexes chunks -type f && echo end) >/run/objects
            else
                timeout 20 nc 192.0.2.2 7010 </dev/null >/run/objects
            fi
            test "$(tail -1 /run/objects)" = end
            sed 's/^/HA-OBJECT /' /run/objects ;;
        ha-stream-exhaust\ *) ha_stream_exhaust "${action#* }" ;;
        ha-publication\ *)
            grep -Fq "\"id\":\"${action#* }\"" /disk/data/state/ha-publish-*.json
            cp /disk/data/state/ha-publish-*.json /run/pending-publication ;;
        ha-publication-blocked) cmp /run/pending-publication /disk/data/state/ha-publish-*.json ;;
        ha-publication-resolved)
            timeout 30 sh -ec 'while [ -e "$1" ]; do sleep .1; done' sh /disk/data/state/ha-publish-*.json
            test -z "$(find /disk/data/state -name 'ha-publish-*.json')" ;;
        mark-archive)
            # The first sector precedes the ext4 superblock. No guest has this LV attached.
            origin_lv $((24 << 20))
            dd if=/dev/urandom of="/dev/vg/$lv" bs=512 count=1 conv=notrunc,fsync ;;
        archive-absent) test ! -e /archive/shared ;;
        import-absent) test ! -e /disk/data/instances/recovered ;;
        stop-scheduler) kill "$daemon"; wait "$daemon" || test "$?" = 143 ;;
        start-scheduler) start_srv "$1" ;;
        # Keep existing handles valid, but force a fresh lookup to see the bare path.
        archive-off) mount -o move /archive /run/hidden ;;
        archive-on) mount -o move /run/hidden /archive ;;
        ha-sync) sync ;;
        ha-reserve-start) . /ha-reserve.sh; reserve_start ;;
        ha-reserve-end) reserve_end ;;
        ha-cut-inventory\ *)
            echo "$daemon ${action#* }" >/run/cut-inventory
            cat >/run/drbdsetup <<'EOF'
#!/bin/sh
set -eu
read -r pid resource </run/cut-inventory
if [ "$*" = "events2 --now $resource" ]; then
    kill -KILL "$pid"
    touch /run/inventory-cut
fi
exec /sbin/drbdsetup "$@"
EOF
            chmod 700 /run/drbdsetup ;;
        ha-check-inventory-cut)
            timeout 20 sh -ec 'until test -f /run/inventory-cut; do sleep .05; done'
            rm /run/drbdsetup
            read -r pid resource </run/cut-inventory
            drbdsetup events2 --now "$resource" | grep -q '^exists resource .* role:Secondary ' ;;
        ha-fill-pool)
            lvcreate -y -V 384M -T vg/pool -n filler
            dd if=/dev/zero of=/dev/vg/filler bs=1M count=384 conv=fsync
            test "$(lvs --noheadings -o data_percent vg/pool | awk '{print $1}')" = 100.00 ;;
        ha-free-pool) lvremove -fy vg/filler ;;
        ha-pressure\ *) ha_pressure "${action#* }" ;;
        ha-relieve) ha_relieve ;;
        ha-thin-pair\ *)
            lv=srv-ha-${action#* }-1
            capture_inventory >/run/thin-before
            lvcreate -s -pr -an -ky -n reference --addtag lab.reference "vg/$lv"
            lvcreate -s -pr -K -n cut --addtag lab.cut "vg/$lv"
            restart_thin_runner reference
            check_thin_restart reference
            remove_thin_snapshot cut
            ha_pressure thin
            remove_thin_snapshot reference
            ha_relieve
            capture_inventory >/run/thin-after
            cmp /run/thin-before /run/thin-after ;;
        ha-thin-foreign\ *)
            lv=srv-ha-${action#* }-1
            capture_inventory >/run/thin-before
            lvcreate -s -pr -an -ky -n foreign --addtag lab.foreign "vg/$lv"
            restart_thin_runner foreign ;;
        ha-thin-clean\ *)
            lv=srv-ha-${action#* }-1
            check_thin_restart foreign
            remove_thin_snapshot foreign
            capture_inventory >/run/thin-after
            cmp /run/thin-before /run/thin-after ;;
        ha-compare\ *)
            # Both guests are stopped and all volumes are synchronized. Read
            # just the logical guest bytes, excluding local DRBD metadata.
            for spec in 0:80 1:16; do
                lv=/dev/vg/srv-ha-${action#* }-${spec%:*}
                test -b "$lv"
                # DRBD writes bypass the backing device's page cache.
                dd if="$lv" iflag=direct of=/disk/check bs=1M count="${spec#*:}"
                test "$(stat -c %s /disk/check)" = "$((${spec#*:} * 1048576))"
                echo HA-COMPARE "${spec%:*}" "$(sha256sum /disk/check | cut -d' ' -f1)"
                rm /disk/check
            done ;;
        ha-detach-data\ *|ha-outdate-data\ *)
            resource=${action#* }
            minor=$(drbdsetup events2 --now "$resource" | awk '/^exists device .* volume:1 / {for (i=1;i<=NF;i++) if ($i ~ /^minor:/) print substr($i,7)}')
            if [ "${action%% *}" = ha-outdate-data ]; then
                drbdsetup outdate "$minor"
            else
                drbdsetup detach "$minor"
                drbdsetup events2 --now "$resource" >/run/detached
                grep -q '^exists device .* volume:0 .* disk:UpToDate ' /run/detached
                grep -q '^exists device .* volume:1 .* disk:Diskless ' /run/detached
            fi ;;
        ha-check-stale\ *)
            drbdsetup events2 --now "${action#* }" >/run/stale
            grep -q '^exists resource .* role:Secondary ' /run/stale
            grep -q '^exists connection .* peer-node-id:2 .*connection:Connected ' /run/stale
            grep -Eq '^exists device .* volume:0 .* disk:UpToDate .*quorum:yes( |$)' /run/stale
            grep -Eq '^exists device .* volume:1 .* disk:(Outdated|Inconsistent) .*quorum:yes( |$)' /run/stale ;;
        ha-incomplete\ *)
            args=${action#* }
            timeout 45 sh -ec 'until drbdsetup events2 --now "$1" | grep -q "^exists connection .* peer-node-id:$2 .*connection:Connecting "; do sleep .1; done' sh "${args% *}" "${args#* }"
            drbdsetup events2 --now "${args% *}" >/run/incomplete
            grep -q '^exists resource .* role:Secondary ' /run/incomplete
            grep -Eq '^exists device .* volume:0 .* disk:(Inconsistent|Outdated) ' /run/incomplete ;;
        ha-filter\ *) ha_filter ${action#* } ;;
        ha-stale-boot\ *|ha-good-boot\ *) ha_boot_receipt $action ;;
        ha-diverge\ *|ha-repair\ *)
            # Only the disconnected, disposable standby's data LV. Never
            # change the DRBD generation or bitmap to manufacture a match.
            resource=${action#* }
            lv=/dev/vg/srv-ha-$resource-0
            test -f /etc/srv/ha-maintenance && test -b "$lv" || exit 1
            if [ "${action%% *}" = ha-diverge ]; then
                drbdsetup events2 --now >/run/before-divergence
                if grep -q "name:srv-$resource " /run/before-divergence; then exit 1; fi
                dd if="$lv" of=/run/original bs=4096 count=1
                dd if=/dev/urandom of=/run/changed bs=4096 count=1
                dd if=/run/changed of="$lv" bs=4096 conv=fsync
            else
                drbdsetup events2 --now "srv-$resource" >/run/isolated
                test "$(grep -c ' connection:StandAlone ' /run/isolated)" = 2
                grep -q '"Step":"isolated"' "/disk/data/jailer/.ha-v1/$resource/record.json"
                drbdsetup down "srv-$resource"
                dd if="$lv" of=/run/after bs=4096 count=1
                cmp /run/changed /run/after
                dd if=/run/original of="$lv" bs=4096 conv=fsync
            fi ;;
        ha-live-snapshot\ *)
            btrfs subvolume snapshot -r /disk/data /disk/pre-live
            echo "${action#* }" >/run/live-resource
            # The second owner check reads lineage after SQLite reserved,
            # but before the coordinator can commit isolated. Keep stdout clean.
            cat >/run/drbdsetup <<'EOF'
#!/bin/sh
set -eu
if [ "$1" = get-gi ] && [ ! -d /disk/reserved ]; then
    read -r resource </run/live-resource
    if [ "$2" = "srv-$resource" ] && grep -q '"Step":"isolated","Pending":""' "/disk/data/jailer/.ha-v1/$resource/record.json"; then
        /sbin/btrfs subvolume snapshot -r /disk/data /disk/reserved >/dev/null
    fi
fi
exec /sbin/drbdsetup "$@"
EOF
            chmod 700 /run/drbdsetup ;;
        ha-metrics|ha-metrics\ *)
            # Status requests no longer refresh the periodic sample. Wait for
            # a newer observation, including when the daemon just restarted.
            metrics_start=$(date +%s)
            ha_metrics_match() {
                wget -T 10 -qO /run/metrics http://127.0.0.1:9464/metrics || return 1
                grep -qx 'srv_ha_inventory_up 1' /run/metrics || return 1
                grep -qx 'srv_ha_bindings_up 1' /run/metrics || return 1
                awk -v start="$metrics_start" '$1 == "srv_ha_inventory_last_success_timestamp_seconds" && $2 > start {found=1} END {exit !found}' /run/metrics || return 1
                grep -qx 'srv_pool_report_up 1' /run/metrics || return 1
                grep -Fxq 'srv_pool_up{pool="thick",resource="vg"} 1' /run/metrics || return 1
                for resource in data metadata; do
                    grep -Fxq "srv_pool_up{pool=\"thin\",resource=\"$resource\"} 1" /run/metrics || return 1
                done
                if [ "$action" = ha-metrics ]; then
                    ! grep '^srv_ha_resources' /run/metrics | grep -qvE 'reason="(backup_|maintenance_required|restore_test_due)'
                    return
                fi
                for sample in ${action#* }; do
                    grep -Fxq "srv_ha_resources{reason=\"${sample%:*}\"} ${sample#*:}" /run/metrics || return 1
                done
            }
            until ha_metrics_match; do
                if [ "$(date +%s)" -ge "$((metrics_start + 45))" ]; then
                    grep -E '^srv_(ha|pool)_' /run/metrics || true
                    exit 1
                fi
                sleep 1
            done
            grep '^srv_ha_' /run/metrics ;;
        ha-live-identity\ *)
            pid=${action#* }
            ticks=$(awk '{print $22}' "/proc/$pid/stat")
            boot=$(cat /proc/sys/kernel/random/boot_id)
            dir=jailer/.start-receipts/$(printf alpha | sha256sum | cut -d' ' -f1)
            receipt=$(grep -l '"State":"started"' /disk/data/"$dir"/*.json)
            grep -q "\"request_id\":\"[^\"]\\+\",\"host_boot_id\":\"$boot\"" "$receipt"
            grep -q "\"PID\":$pid,\"Ticks\":$ticks," "$receipt"
            cmp "$receipt" "/disk/pre-live/$dir/${receipt##*/}" ;;
        ha-watch-connect)
            cat >/run/drbdsetup <<'EOF'
#!/bin/sh
if [ "$1" = connect ]; then touch /run/early-connect; fi
exec /sbin/drbdsetup "$@"
EOF
            chmod 700 /run/drbdsetup ;;
        ha-no-connect)
            test ! -e /run/early-connect
            rm /run/drbdsetup ;;
        ha-claim-detached)
            origin_lv $((16 << 20))
            echo "/dev/vg/$lv" >/run/ha-db-source
            origin_lv $((24 << 20))
            echo "/dev/vg/$lv" >/run/ha-scratch-source
            origin_lv $((32 * 1024 * 1024))
            # Select the source before the runner creates any replica LVs.
            echo "/dev/vg/$lv" >/run/ha-archive-source
            dmsetup create ha-claim --readonly --noudevsync --table "0 8 linear /dev/vg/$lv 0" ;;
        ha-disks-random|ha-disks-zero)
            # Only detached disposable volumes receive raw writes. Unlike a
            # zero write, discarding a Thin range removes its mappings.
            read -r archive </run/ha-archive-source
            read -r scratch </run/ha-scratch-source
            test -b "$archive" && test -b "$scratch" || exit 1
            input=/dev/urandom
            if [ "$action" = ha-disks-zero ]; then
                input=/dev/zero
                device=$(readlink -f "$scratch")
                mapping=${device#/dev/mapper/}
                before=$(dmsetup status "$mapping" | awk '$3 == "thin" {print $4}')
                # The detached test LV still carries its initial ext4 signature.
                test -n "$before" && test "$(blockdev --getsize64 "$scratch")" = 25165824 || exit 1
                /sbin/blkdiscard -f -o $((8 << 20)) -l $((4 << 20)) "$scratch"
                after=$(dmsetup status "$mapping" | awk '$3 == "thin" {print $4}')
                test -n "$before" && test -n "$after" || exit 1
                test "$((before - after))" = 8192
            else
                dd if="$input" of="$scratch" bs=1M seek=8 count=4 conv=notrunc,fsync
            fi
            dd if="$input" of="$archive" bs=1M seek=12 count=4 conv=notrunc,fsync ;;
        ha-break-index\ *)
            index=$(echo /disk/data/jailer/.ha-v1/"${action#* }"/round-*.index)
            test -s "$index"
            : >"$index" ;;
        ha-disks-verify\ *)
            read -r archive </run/ha-archive-source
            read -r db </run/ha-db-source
            read -r scratch </run/ha-scratch-source
            # Root first, then lexical volume order. Read through the Primary,
            # never the backing LV or the runner's hash index.
            (
            set -- $action
            resource=$2
            shift 2
            # The mounted filesystems can checkpoint metadata even after
            # guest sync. Compare the retained cuts, not a later live view.
            dbcut=$(lvs --noheadings -o lv_name,origin vg | awk -v origin="${db##*/}" '$2 == origin {print $1}')
            test -n "$dbcut"
            lvchange -K -ay "vg/$dbcut"
            drbdsetup events2 --now "srv-$resource" >/run/ha-primary
            volume=0
            for src in /disk/data/.ha-round-*/0/disk/rootfs.img "$archive" "/dev/vg/$dbcut" "$scratch"; do
                minor=$(awk -v v="$volume" '/^exists device / && index($0," volume:" v " ") {
                    for (i=1;i<=NF;i++) if ($i ~ /^minor:/) print substr($i,7)}' /run/ha-primary)
                test -b "/dev/drbd$minor"
                # Readback must reach DRBD, not just the writer's page cache.
                # Take the next baseline after cmp's own independent reads.
                baseline=/run/ha-reads-$resource-$volume
                previous=0
                if [ -f "$baseline" ]; then read -r previous <"$baseline"; fi
                read -r _ _ sectors _ <"/sys/block/drbd$minor/stat"
                test "$((sectors - previous))" -ge "$1"
                shift
                cmp "$src" "/dev/drbd$minor"
                awk '{print $3}' "/sys/block/drbd$minor/stat" >"$baseline"
                volume=$((volume+1))
            done
            test "$volume" = 4
            lvchange -K -an "vg/$dbcut"
            cmp /disk/data/.ha-round-*/0/disk/rootfs.img /disk/data/instances/alpha/disk/rootfs.img || echo 'HA root changed after cut'
            ) ;;
        ha-round-allocate\ *|ha-round-resync\ *|ha-round-copy\ *|ha-round-lost\ *|ha-pause-enable\ *)
            resource=${action#* }
            dir=/disk/data/jailer/.ha-v1/$resource
            case "${action%% *}" in
                ha-round-allocate)
                    timeout 60 sh -ec 'until grep -q "\"Pending\":\"allocate\"" "$1" 2>/dev/null; do sleep .02; done' sh "$dir/record.json" ;;
                ha-round-resync)
                    timeout 90 sh -ec 'until drbdsetup events2 --now "$1" 2>/dev/null | grep -q " volume:0 .*replication:SyncSource "; do sleep .03; done' sh "srv-$resource"
                    drbdsetup peer-device-options "srv-$resource" 1 0 --c-plan-ahead=0 --resync-rate=128K ;;
                ha-round-copy|ha-round-lost|ha-pause-enable)
                    timeout 150 sh -ec 'until [ -s "$1"/round-*.index ]; do sleep .03; done' sh "$dir"
                    if [ "${action%% *}" = ha-round-lost ]; then
                        # Stop only srv while its request is in flight. Let the
                        # runner publish prepared before dropping the socket.
                        kill -STOP "$daemon"
                        grep -q '"Round":0' "$dir/copy-v1.json"
                        timeout 90 sh -ec 'until grep -q "\"Round\":1," "$1"; do sleep .1; done' sh "$dir/copy-v1.json"
                        test -s "$dir"/round-*.verified
                        kill -9 "$daemon"
                    else
                        # The index is preallocated before snapshots. Wait for
                        # real application writes, not just snapshot setup.
                        minor=$(drbdsetup events2 --now "srv-$resource" | awk '
                            /^exists device .* volume:0 / {for (i=1;i<=NF;i++) if ($i ~ /^minor:/) print substr($i,7)}')
                        timeout 30 sh -ec 'while read -r _ _ _ _ _ _ sectors _ <"$1"; do
                            [ "$sectors" -gt 0 ] && exit 0
                            sleep .02
                        done; exit 1' sh "/sys/block/drbd$minor/stat"
                        if [ "${action%% *}" = ha-pause-enable ]; then
                            kill -STOP "$runner"
                            timeout 3 sh -ec 'until grep -q "^State:.*T (stopped)" "/proc/$1/status"; do sleep .01; done' sh "$runner"
                            grep -q '"Round":0,' "$dir/copy-v1.json"
                            # The source VG also backs the thick archive cut.
                            # Do not exhaust a still-growing thin DRBD target.
                            ha_pressure vg
                        fi
                        test ! -e "$dir"/round-*.verified
                    fi ;;
            esac ;;
        ha-pause-disable\ *)
            args=${action#* }
            dir=/disk/data/jailer/.ha-v1/${args%% *}
            receipts=/disk/data/jailer/.start-receipts/$(printf alpha | sha256sum | cut -d' ' -f1)
            candidate=$receipts/ha-return-${args#* }
            # Truncate establishes size, not progress. Wait for the root's
            # ext4 magic, including writes still in the Btrfs page cache.
            printf '\123\357' >/run/ext4-magic
            timeout 45 sh -ec 'until [ -s "$1" ] && dd if="$1" bs=1 skip=1080 count=2 2>/dev/null |
                cmp - /run/ext4-magic >/dev/null 2>&1; do sleep .01; done' sh "$candidate-0"
            kill -STOP "$runner"
            timeout 3 sh -ec 'until grep -q "^State:.*T (stopped)" "/proc/$1/status"; do sleep .01; done' sh "$runner"
            test "$(stat -c %b "$candidate-3")" = 0
            grep -q '"Phase":"streaming"' "$dir/backup-v1.json"
            ha_pressure thin ;;
        ha-resume-copy) kill -CONT "$runner" ;;
        ha-verified-copy\ *)
            test -s "$dir/round-${action#* }.verified"
            grep -Fq "\"Round\":1,\"Parent\":\"${action#* }\",\"Candidate\":\"\"" "$dir/copy-v1.json" ;;
        ha-dirty-return\ *)
            grep -Fq "\"Return\":{\"ID\":\"${action#* }\",\"Parent\":\"\",\"Round\":0,\"Dirty\":true" "$receipts/ha-precopy-v1"
            test ! -e "$dir/backup-v1.json"
            test -z "$(find /var/lib/srv-block -name 'ha-capture-*.json')" ;;
        ha-return-clean\ *)
            test -z "$(find /disk/data/jailer/.start-receipts -name "ha-return-${action#* }-*")" ;;
        ha-inventory-lost-hold\ *)
            HA_HOLD_RESOURCE="${action#* }" /front.test -test.v -test.run '^TestHAInventoryLostHold$' >/run/hold-test || { cat /run/hold-test; exit 1; }
            cat /run/hold-test
            grep -q '^--- PASS: TestHAInventoryLostHold ' /run/hold-test ;;
        ha-round-interval\ *)
            HA_INTERVAL_JOB="${action#* }" /front.test -test.v -test.run '^TestHARoundInterval$' ;;
        ha-commit-enable\ *|ha-commit-disable\ *)
            # Block the runner on a guest acknowledgement after both fresh
            # snapshots, before srv can stop alpha.
            # Enable inspects DRBD again after publishing round 2. Disable
            # removes its pinned LVs only after thaw and the private copy.
            echo "/disk/data/jailer/.ha-v1/${action#* }" >/run/commit-dir
            tool=drbdsetup
            if [ "${action%% *}" = ha-commit-disable ]; then tool=lvremove; fi
            test ! -e "/run/$tool"
            cat >"/run/$tool" <<'EOF'
#!/bin/sh
set -eu
if [ -d /run/commit-once ]; then exec "/sbin/${0##*/}" "$@"; fi
read -r dir </run/commit-dir
case "${0##*/} $*" in
    drbdsetup\ *) grep -q '"Round":2,' "$dir/copy-v1.json" || exec /sbin/drbdsetup "$@" ;;
    lvremove\ *lv_name=srv-backup-*) grep -q '"Phase":"cleanup_pending"' "$dir/backup-v1.json" ;;
    *) exec /sbin/lvremove "$@" ;;
esac
if mkdir /run/commit-once 2>/dev/null; then
    if [ "${0##*/}" = drbdsetup ]; then
        # The live copy is sealed. Count actual DRBD traffic until the
        # final receipt is durable, before a guest can read its disks.
        awk '{print FILENAME, $3, $7}' /sys/block/drbd*/stat >/run/commit-once/baseline
        # Change just one comparison block per detached origin after the
        # live cut. The next Thin delta (db) is malformed; scratch is real.
        for disk in archive scratch; do
            read -r src <"/run/ha-$disk-source"
            dd if=/dev/urandom of="$src" bs=1M seek=8 count=4 conv=notrunc,fsync
        done
        test ! -e /run/lvcreate && test ! -e /run/thin_delta || exit 1
        printf '%s\n' '#!/bin/sh' 'exit 1' >/run/lvcreate
        printf '%s\n' '#!/bin/sh' 'if [ ! -e /run/commit-once/fallback ]; then touch /run/commit-once/fallback; echo truncated; exit 0; fi' 'exec /sbin/thin_delta "$@"' >/run/thin_delta
        chmod 700 /run/lvcreate /run/thin_delta
    fi
    timeout 10 nc "$(cat /run/ha-guest)" 7008 </dev/null >/run/commit-once/ack
    read -r marker boot rest </run/commit-once/ack
    test "$marker" = HA-STREAM
    if grep -q "^HA-STOP $boot" /disk/data/instances/alpha/serial.log; then exit 1; fi
fi
exec "/sbin/${0##*/}" "$@"
EOF
            chmod 700 "/run/$tool" ;;
        ha-final-readback)
            (
            disks=0 writes=0
            while read -r path r w; do
                read -r _ _ now_r _ _ _ now_w _ <"$path"
                read -r sectors <"${path%/*}/size"
                reads=$((now_r - r))
                written=$((now_w - w))
                echo "HA final sectors $path read=$reads written=$written size=$sectors"
                test "$written" -ge 0
                test "$reads" -ge "$written"
                test "$reads" -lt "$sectors"
                writes=$((writes + written))
                disks=$((disks + 1))
            done </run/commit-once/baseline
            test "$disks" = 4
            test "$writes" -gt 0
            read -r dir </run/commit-dir
            echo "HA-FINAL $(cat "$dir/copy-v1.json")"
            drbdsetup events2 --now "srv-${dir##*/}" >/run/ha-primary
            for disk in archive scratch; do
                volume=1
                if [ "$disk" = scratch ]; then volume=3; fi
                minor=$(awk -v v="$volume" '/^exists device / && index($0," volume:" v " ") {
                    for (i=1;i<=NF;i++) if ($i ~ /^minor:/) print substr($i,7)}' /run/ha-primary)
                read -r src <"/run/ha-$disk-source"
                cmp "$src" "/dev/drbd$minor"
                ha_detached_hash "$disk" "$src"
            done
            rm /run/commit-once/baseline /run/commit-once/fallback /run/lvcreate /run/thin_delta
            ) ;;
        ha-detached\ alpha|ha-detached\ livecopy|ha-candidate-hashes\ *|ha-return-hashes\ *)
            for disk in archive scratch; do
                if [ "${action%% *}" = ha-candidate-hashes ]; then
                    src=/disk/precopy-${action#* }/$disk.raw
                elif [ "${action%% *}" = ha-return-hashes ]; then
                    volume=1
                    if [ "$disk" = scratch ]; then volume=3; fi
                    src=/disk/data/jailer/.start-receipts/$(printf alpha | sha256sum | cut -d' ' -f1)/ha-return-${action#* }-$volume
                elif [ "$action" = 'ha-detached alpha' ] && [ "$1" = a ]; then
                    # Only the original host retained the local LVs.
                    read -r src <"/run/ha-$disk-source"
                    test -b "$src"
                else
                    src=/disk/data/instances/${action#* }/volumes/$disk/data.img
                    test -f "$src"
                fi
                ha_detached_hash "$disk" "$src"
            done ;;
        ha-stream-commit)
            cat /run/commit-once/ack
            rm "/run/$tool" /run/commit-dir /run/commit-once/ack
            rmdir /run/commit-once ;;
        ha-lose-progress\ *)
            # The remote or local receipt already succeeded. Roll back just
            # the source's progress transaction, not the recovery marker.
            n=${action#* }
            sqlite3 -bail -cmd '.timeout 5000' /disk/data/state/app.db "
                DROP TRIGGER IF EXISTS lose_progress;
                CREATE TRIGGER lose_progress BEFORE UPDATE OF round_data ON ha_operations
                WHEN ($n=-1 AND NEW.action='precopy-enable' AND OLD.step='finalizing' AND NEW.step='verified')
                    OR ($n=10 AND NEW.action='disable' AND NEW.step='retired' AND OLD.step='committing'
                    AND json_extract(OLD.round_data,'$.Released')=9)
                    OR (NEW.action='precopy-disable' AND NEW.step='committing'
                    AND OLD.step=CASE WHEN $n=0 THEN 'verified' ELSE 'committing' END
                    AND coalesce(json_extract(NEW.round_data,'$.Released'),0)=$n)
                BEGIN SELECT RAISE(ABORT, 'lost HA progress $n'); END;" ;;
        ha-change-retired)
            root=/disk/data/instances/alpha/disk/rootfs.img
            dd if="$root" of=/run/retired-prefix bs=4096 count=1
            printf 'changed after retire' | dd of="$root" conv=notrunc ;;
        ha-repair-retired) dd if=/run/retired-prefix of=/disk/data/instances/alpha/disk/rootfs.img conv=notrunc ;;
        ha-keep-progress) sqlite3 -bail -cmd '.timeout 5000' /disk/data/state/app.db 'DROP TRIGGER lose_progress' ;;
        ha-round-held\ *)
            # Four verified thin replicas retain 20 MiB each for DRBD
            # metadata and extent alignment, not the 152 MiB payload.
            grep -Eq '"Replica":[[:space:]]*83886080[,}]' /disk/srv-block/ha-space-v1.json
            grep -Fq "\"${action#* }\"" /disk/srv-block/ha-space-v1.json
            if [ "$1" = a ]; then
                grep -Fq "\"${action#* }\"" /disk/data/.host-locks/ha-space-v1.json
            fi ;;
        ha-round-clean)
            capture_inventory >/run/ha-after
            cmp /run/ha-before /run/ha-after || { cat /run/ha-before /run/ha-after; exit 1; }
            # This isolated cluster runs a single job. Neither registry may
            # retain any capacity after abort, even following SQLite rollback.
            test "$(cat /disk/srv-block/ha-space-v1.json)" = '{}'
            if [ "$1" = a ]; then
                test "$(cat /disk/data/.host-locks/ha-space-v1.json)" = '{}'
            fi
            test -z "$(find /disk/data -maxdepth 1 -name '.ha-round-*')" ;;
        ha-claim-data\ *)
            # The cluster initramfs lacks ext4. Like a mount, a read-only
            # mapping keeps a kernel claim after the creating process exits.
            minor=$(drbdsetup events2 --now "${action#* }" | awk '
                /^exists device .* volume:1 / {for (i=1;i<=NF;i++) if ($i ~ /^minor:/) print substr($i,7)}')
            test -b "/dev/drbd$minor"
            dmsetup create ha-claim --readonly --noudevsync --table "0 8 linear /dev/drbd$minor 0"
            test -d /sys/block/drbd"$minor"/holders/dm-* ;;
        ha-release-data) dmsetup remove --noudevsync ha-claim ;;
        ha-trace-connect|ha-pause-data)
            : >/run/live-connects
            if [ "$action" = ha-pause-data ]; then touch /run/pause-data; fi
            cat >/run/drbdsetup <<'EOF'
#!/bin/sh
set -eu
if [ "$1" = connect ]; then
    echo "$2 $3" >>/run/live-connects
    if [ "$3" != 2 ] && [ -f /run/pause-data ]; then
        /sbin/drbdsetup "$@"
        touch /run/data-connected
        timeout 15 sh -ec 'while [ -f /run/pause-data ]; do sleep .05; done'
        exit 0
    fi
fi
exec /sbin/drbdsetup "$@"
EOF
            chmod 700 /run/drbdsetup ;;
        ha-wait-data) timeout 15 sh -ec 'until [ -f /run/data-connected ]; do sleep .05; done' ;;
        ha-release-connect) rm /run/pause-data ;;
        ha-only-connect\ *)
            test "$(cat /run/live-connects)" = "${action#* }"
            rm /run/drbdsetup ;;
        ha-live-ready\ *)
            args=${action#* }
            resource=${args%% *}
            args=${args#* }
            test ! -e /run/early-connect
            drbdsetup events2 --now "$resource" >/run/isolated
            test "$(grep -c ' connection:StandAlone ' /run/isolated)" = 2
            rm /run/drbdsetup
            drbdsetup peer-device-options "$resource" "${args% *}" 0 --c-plan-ahead=0 --resync-rate="${args#* }" ;;
        ha-live-disconnect\ *)
            args=${action#* }
            drbdsetup disconnect "${args% *}" "${args#* }"
            drbdsetup events2 --now "${args% *}" >/run/disconnected
            grep -q " peer-node-id:${args#* } .*connection:StandAlone " /run/disconnected
            test "$(grep -c '^exists connection .* connection:Connected ' /run/disconnected)" = 1 ;;
        ha-data-isolated\ *)
            args=${action#* }
            drbdsetup events2 --now "${args% *}" | grep -q " peer-node-id:${args#* } .*connection:StandAlone " ;;
        ha-manual-connect\ *)
            args=${action#* }
            drbdsetup connect "${args% *}" "${args#* }" ;;
        ha-data-quorum\ *)
            drbdsetup events2 --now "${action#* }" >/run/data-state
            grep -q '^exists connection .* peer-node-id:2 .* connection:StandAlone ' /run/data-state
            for volume in 0 1; do
                grep -q "^exists device .* volume:$volume .* disk:UpToDate .* quorum:yes" /run/data-state
                grep -q "^exists peer-device .* peer-node-id:1 .* volume:$volume replication:Established peer-disk:UpToDate " /run/data-state
            done ;;
        ha-witness-ready\ *|ha-stream-reconnected\ *)
            args=${action#* }
            count=2
            state=Diskless
            if [ "${action%% *}" = ha-stream-reconnected ]; then
                count=3
                if [ "${args#* }" != 2 ]; then state=UpToDate; fi
            fi
            timeout 15 sh -ec '
                until drbdsetup events2 --now "$1" >/run/witness-state &&
                    [ "$(grep -c "^exists peer-device .* peer-node-id:$2 .* replication:Established peer-disk:$3 " /run/witness-state)" = "$4" ]; do
                    sleep .1
                done' sh "${args% *}" "${args#* }" "$state" "$count" ;;
        ha-live-unthrottle\ *)
            args=${action#* }
            drbdsetup peer-device-options "${args% *}" "${args#* }" 0 --resync-rate=32M ;;
        ha-syncing\ *)
            args=${action#* }
            timeout 15 sh -ec 'until drbdsetup events2 --now "$1" | grep " volume:0 .*replication:$2 "; do sleep .05; done' sh "${args% *}" "${args#* }" ;;
        ha-cut-connect)
            cat >/run/drbdsetup <<'EOF'
#!/bin/sh
set -eu
if [ "$1" = connect ]; then
    echo "$3" >>/run/connects
    if [ "$3" = 2 ]; then exit 1; fi
fi
exec /sbin/drbdsetup "$@"
EOF
            chmod 700 /run/drbdsetup ;;
        ha-check-connect)
            test "$(wc -l </run/connects)" = 2
            test "$(tail -1 /run/connects)" = 2
            rm /run/drbdsetup ;;
        ha-isolated)
            test "$(stat -c '%u:%g:%a:%s' /etc/srv/ha-maintenance)" = 0:0:600:0
            test "$(echo /sys/class/net/*)" = '/sys/class/net/eth0 /sys/class/net/lo'
            drbdsetup events2 --now >/run/paths
            test "$(cat /run/paths)" = 'exists -' ;;
        ha-resume|ha-refuse-resume\ *)
            test "$(echo /sys/class/net/*)" = '/sys/class/net/eth0 /sys/class/net/lo'
            kill "$daemon"
            wait "$daemon" || :
            kill "$runner"
            wait "$runner" || :
            kill "$nethelper"
            wait "$nethelper" || :
            rm -f /run/runner.sock /run/net.sock
            rm /etc/srv/ha-maintenance
            /srv-net-helper -client-group root &
            nethelper=$!
            if [ "$action" = ha-resume ]; then
                start_runner
                start_srv "$1"
            else
                # The runner checks the entire returning inventory. Either
                # the interrupted sync or the still isolated peer can be first.
                record=/disk/data/jailer/.ha-v1/${action#* }/record.json
                cp "$record" /run/incomplete-record
                for attempt in 1 2; do
                    if timeout 10 /runner -client-group root -firecracker-bin /firecracker -jailer-bin /jailer -cgroup-root /runner >/run/refused 2>&1; then exit 1; fi
                    grep -Eq 'HA maintenance: standby [0-9a-f-]+ not confirmed for this boot' /run/refused
                    test ! -S /run/runner.sock
                    cmp "$record" /run/incomplete-record
                done
            fi ;;
        ha-reserve\ *)
            candidate=/disk/precopy-${action#* }
            mkdir -m 700 "$candidate"
            truncate -s $((80 << 20)) "$candidate/root.raw"
            truncate -s $((32 << 20)) "$candidate/archive.raw"
            truncate -s $((16 << 20)) "$candidate/db.raw"
            truncate -s $((24 << 20)) "$candidate/scratch.raw"
            echo HA-RESERVED "$(candidate_ids "$candidate")" ;;
        ha-precopy-*\ *)
            args=${action#* }
            candidate=/disk/precopy-${args%% *}
            args=${args#* }
            ids=${args%% *}
            mode=${action%% *}
            case "$mode" in
                ha-precopy-clean)
                    clean_candidate "$candidate" "$ids"
                    test ! -e "$candidate" && test ! -L "$candidate" || exit 1 ;;
                ha-precopy-refuse)
                    original=$(candidate_ids "$candidate")
                    if clean_candidate "$candidate" "$ids"; then exit 1; fi
                    check_candidate "$candidate" "$original" ;;
                ha-precopy-live|ha-precopy-final|ha-precopy-kill)
                    check_candidate "$candidate" "$ids"
                    if [ "$mode" = ha-precopy-kill ]; then
                        before_root=$(sha256sum "$candidate/root.raw")
                        before_db=$(sha256sum "$candidate/db.raw")
                    fi
                    rc=0
                    HA_CANDIDATE="$candidate" live_backup_test "${mode#ha-}" || rc=$?
                    if [ "$mode" = ha-precopy-kill ]; then
                        test "$rc" = 137
                        test "$(sha256sum "$candidate/root.raw")" != "$before_root"
                        test "$(sha256sum "$candidate/db.raw")" = "$before_db"
                    else
                        test "$rc" = 0
                    fi
                    check_candidate "$candidate" "$ids" ;;
                *) exit 1 ;;
            esac ;;
        ha-live-backup\ *)
            live_backup_test crash
            rc=0
            wait "$runner" || rc=$?
            test "$rc" = 137
            rm /run/runner.sock
            start_runner
            live_backup_test recover ;;
        ha-live-directory\ *) live_backup_test directory ;;
        ha-capture-crashes\ *|ha-capture-old-boot\ *)
            cuts='pending created between complete cleanup streaming'
            if [ "${action%% *}" = ha-capture-old-boot ]; then
                # One UUID was journalled before the second lvcreate. Keep the
                # same-boot thaw fence until the entire host kernel is gone.
                cuts=between
                lvs -a --noheadings -o lv_name,lv_uuid,lv_tags vg >/run/pre-cut-lvs
                # The next full scan discards the old reference before capture.
                if [ -s /run/checked-refs ]; then
                    without_references /run/pre-cut-lvs >/disk/pre-cut-lvs
                else
                    cp /run/pre-cut-lvs /disk/pre-cut-lvs
                fi
            fi
            capture_inventory >/run/pre-cut
            for cut in $cuts; do
                export HA_CUT="$cut"
                live_backup_test kill
                rc=0
                wait "$runner" || rc=$?
                test "$rc" = 137
                rm /run/runner.sock
                start_runner
                if [ "${action%% *}" = ha-capture-old-boot ]; then
                    live_backup_test blocked
                    if [ "$transport" = directory ]; then
                        lvs --noheadings -o lv_name,lv_uuid,lv_attr,pool_lv vg >/run/thin-cut
                        awk '$1 ~ /^srv-backup-.*-0$/ && $3 ~ /^Vr..a....k$/ && $4 == "pool" {print $1, $2; n++} END {exit n != 1}' /run/thin-cut >/disk/thin-cut
                        read -r snap uuid </disk/thin-cut
                        grep -Fq "\"Snapshot\":\"$snap\"" /run/cut-receipt
                        grep -Fq "\"SnapshotUUID\":\"$uuid\"" /run/cut-receipt
                    fi
                    unset HA_CUT
                    break
                fi
                live_backup_test verify
                unset HA_CUT
                capture_inventory >/run/post-cut
                cmp /run/pre-cut /run/post-cut
            done ;;
        ha-check-old-boot\ *)
            test ! -e "/disk/data/jailer/.ha-v1/${action#* }/backup-v1.json"
            test ! -e "/disk/data/jailer/.ha-v1/${action#* }/backup-reference-v1.json"
            test -z "$(find /var/lib/srv-block -name 'ha-capture-*.json')"
            lvs -a --noheadings -o lv_name,lv_uuid,lv_tags vg >/run/post-cut-lvs
            awk '{$1=$1; print}' /disk/pre-cut-lvs | sort >/run/pre-cut
            awk '{$1=$1; print}' /run/post-cut-lvs | sort >/run/post-cut
            cmp /run/pre-cut /run/post-cut ;;
        ha-block-target) mkdir /disk/data/instances/alpha ;;
        ha-unblock-target) rmdir /disk/data/instances/alpha ;;
        ha-cut-before\ *|ha-cut-after\ *)
            # Only the runner searches /run first. Intercept exactly the
            # non-forced promotion of the prepared resource, after intent.
            echo "${action%% *} srv-${action#* } $daemon" >/run/ha-cut
            cat >/run/drbdadm <<'EOF'
#!/bin/sh
set -eu
read -r cut resource daemon </run/ha-cut
if [ "$#" = 4 ] && [ "$1" = -c ] && [ "$3" = primary ] && [ "$4" = "$resource" ]; then
    echo "$cut" >>/run/ha-attempts
    test "$(cat /run/ha-attempts)" = "$cut"
    # Neither a failed promotion nor a successful runner receipt may
    # reach srv before the driver kills it.
    kill -STOP "$daemon"
    if [ "$cut" = ha-cut-before ]; then exit 1; fi
fi
exec /sbin/drbdadm "$@"
EOF
            chmod 700 /run/drbdadm ;;
        ha-cut-stopped)
            timeout 40 sh -ec 'until grep -q "^State:.*T (stopped)" "/proc/$1/status"; do sleep .05; done' sh "$daemon" ;;
        ha-kill-alpha\ *)
            pid=${action#* }
            dir=/disk/data/jailer/.start-receipts/$(printf %s alpha | sha256sum | cut -d' ' -f1)
            ticks=$(awk '{print $22}' "/proc/$pid/stat")
            grep -q "\"PID\":$pid,\"Ticks\":$ticks," "$dir"/*.json
            kill -9 "$pid"
            timeout 10 sh -ec 'while [ -d "/proc/$1" ]; do sleep .05; done' sh "$pid" ;;
        ha-cut-guest\ *)
            name=${action#* }
            log=/disk/data/instances/$name/serial.log
            timeout 45 sh -ec 'until grep -q "^HA-PRE-READY [0-9a-f-]\\{36\\}" "$1" 2>/dev/null; do sleep .05; done' sh "$log"
            kill -9 "$daemon"
            # Fail if the nonce was already visible at the cut. Older boots
            # may have left nonce reports in the same serial log.
            guest_boot=$(awk '/^HA-PRE-READY / {boot=$2; n++} boot && /srv-boot: / {ready=1}
                END {if (n != 1 || ready) exit 1; print boot}' "$log" | tr -d '\r')
            test -n "$guest_boot"
            dir=/disk/data/jailer/.start-receipts/$(printf %s "$name" | sha256sum | cut -d' ' -f1)
            receipt=$(grep -l '"State":"started"' "$dir"/*.json)
            pid=$(sed -n 's/.*"PID":\([0-9]*\),.*/\1/p' "$receipt")
            ticks=$(awk '{print $22}' "/proc/$pid/stat")
            grep -q "\"PID\":$pid,\"Ticks\":$ticks," "$receipt"
            echo "HA-GUEST-CUT $guest_boot $pid" ;;
        ha-check-cut\ *)
            read -r cut resource pid </run/ha-cut
            record=/disk/data/jailer/.ha-v1/${resource#srv-}/record.json
            if [ "$cut" = ha-cut-after ]; then
                timeout 40 sh -ec 'until grep -q "$2" "$1" && grep -q "$3" "$1"; do sleep .05; done' \
                    sh "$record" "${action#* }" '"Step":"owned","Pending":""'
                grep -q '^State:.*T (stopped)' "/proc/$pid/status"
                role=Primary
            else
                grep -q '"Pending":"takeover"' "$record"
                role=Secondary
                rm /run/drbdadm
            fi
            test "$(cat /run/ha-attempts)" = "$cut"
            grep -q "\"operation_id\":\"${action#* }\"" "$record"
            drbdsetup events2 --now "$resource" | grep -q "^exists resource .* role:$role " ;;
        ha-no-repromotion) test "$(cat /run/ha-attempts)" = ha-cut-after ;;
        ha-cut-standby\ *)
            # The runner checks the data path again before connecting the
            # witness. Cut the reply only after both connect calls.
            echo "srv-${action#* } $daemon" >/run/ha-return
            cat >/run/drbdsetup <<'EOF'
#!/bin/sh
set -eu
read -r resource daemon </run/ha-return
if [ "${2:-}" = "$resource" ]; then
    case "$1" in
        connect) if [ "$3" = 2 ]; then touch /run/ha-connecting; fi ;;
        show) if [ -f /run/ha-connecting ]; then kill -STOP "$daemon"; fi ;;
    esac
fi
exec /sbin/drbdsetup "$@"
EOF
            chmod 700 /run/drbdsetup ;;
        ha-check-standby\ *)
            read -r resource pid </run/ha-return
            record=/disk/data/jailer/.ha-v1/${resource#srv-}/record.json
            timeout 60 sh -ec 'until grep -q "$2" "$1" && grep -q "$3" "$1"; do sleep .05; done' \
                sh "$record" "\"operation_id\":\"${action#* }\"" '"Step":"standby","Pending":""'
            grep -q '^State:.*T (stopped)' "/proc/$pid/status"
            rm /run/drbdsetup ;;
        # Atomic SQLite snapshots including the WAL, not copies of a live DB.
        ha-snapshot) btrfs subvolume snapshot -r /disk/data /disk/pre-enable ;;
        ha-snapshot-alpha|ha-snapshot-beta|ha-snapshot-connecting|ha-snapshot-owner|ha-snapshot-pre-live|ha-snapshot-prepared|ha-snapshot-pre-sync)
            btrfs subvolume snapshot -r /disk/data "/disk/${action#ha-snapshot-}" ;;
        ha-old-db|ha-current-db|ha-rollback-alpha|ha-rollback-beta|ha-rollback-owner|ha-rollback-pre-live|ha-rollback-reserved|ha-rollback-connecting|ha-rollback-prepared|ha-rollback-pre-sync)
            if [ "${action#ha-rollback-}" != "$action" ]; then
                snapshot=/disk/${action#ha-rollback-}
                if [ "$action" = ha-rollback-pre-live ]; then
                    test -d /disk/reserved
                    rm -f /run/drbdsetup
                fi
                kill -9 "$daemon"
            else
                snapshot=/disk/pre-enable
                kill "$daemon"
            fi
            wait "$daemon" || :
            if [ "$action" != ha-current-db ]; then
                mkdir -p /disk/current-db
                rm -f /disk/current-db/app.db*
                mv /disk/data/state/app.db* /disk/current-db/
                cp -p "$snapshot"/state/app.db* /disk/data/state/
            else
                rm /disk/data/state/app.db*
                mv /disk/current-db/app.db* /disk/data/state/
            fi
            start_srv "$1" ;;
        ha-policy|ha-live-policy)
            freeze=false
            if [ "$action" = ha-live-policy ]; then
                freeze=true
                : >/run/policy-hooks
            fi
            echo '{"default":"hourly","overrides":{"beta":"exclude","recovered":"exclude","livecopy":"exclude"},"policies":{"hourly":{"store":"shared","every_hours":1,"keep_days":30,"restore_test_days":7,"freeze":'"$freeze"'}}}' >/etc/srv/policies.tmp
            chmod 600 /etc/srv/policies.tmp
            mv /etc/srv/policies.tmp /etc/srv/backup-policies.json ;;
        ha-policy-hooks\ *) test "$(wc -l </run/policy-hooks)" = "${action#* }" ;;
        ha-restore\ *|ha-restore-stream\ *|ha-read-candidate\ *)
            restored=/disk/data/instances/${action#* }
            root=$restored/disk/rootfs.img
            db=$restored/volumes/db/data.img
            if [ "${action%% *}" = ha-read-candidate ]; then
                root=/disk/precopy-${action#* }/root.raw
                db=/disk/precopy-${action#* }/db.raw
            fi
            test "$(stat -c %s "$root")" = $((80 << 20))
            test "$(stat -c %s "$db")" = $((16 << 20))
            for image in "$root" "$db"; do
                # debugfs skips journal replay. A hard power cut can leave
                # acknowledged ext4 metadata in the journal on either disk.
                cp "$image" /disk/restore-check.img
                e2fsck -p -E journal_only /disk/restore-check.img || test "$?" = 1
                debugfs -R 'cat /ledger' /disk/restore-check.img >/run/ledger
                echo HA-RESTORED "$(sha256sum /run/ledger)"
                if [ "${action%% *}" != ha-restore ]; then
                    debugfs -R 'cat /stream-probe' /disk/restore-check.img >/run/stream-probe
                    test "$(stat -c %s /run/stream-probe)" = 4096
                    echo HA-STREAM-RESTORED "$(sha256sum /run/stream-probe)"
                fi
                rm /disk/restore-check.img
            done ;;
        ha-marker\ *)
            args=${action#ha-marker }
            timeout 45 sh -ec 'until grep -q "^$2" "/disk/data/instances/$1/serial.log"; do sleep .05; done' sh "${args%% *}" "${args#* }" ;;
        ha-freeze)
            kill -STOP "$daemon"
            timeout 3 sh -c 'until grep -q "^State:.*T (stopped)" "/proc/$1/status"; do sleep .01; done' sh "$daemon" ;;
        ha-live-before\ *)
            install_ha_hook
            echo "${action#* }" >/run/ha-guest
            capture_inventory >/run/ha-before ;;
        ha-stream-before|ha-stream-during\ *|ha-stream-after)
            port=7008
            if [ "$action" = ha-stream-after ]; then port=7009; fi
            if [ "${action%% *}" = ha-stream-during ]; then
                intent=/disk/data/jailer/.ha-v1/${action#* }/backup-v1.json
                grep -q '"Phase":"streaming"' "$intent"
            fi
            timeout 10 nc "$(cat /run/ha-guest)" "$port" </dev/null
            if [ "${action%% *}" = ha-stream-during ]; then
                grep -q '"Phase":"streaming"' "$intent"
            fi ;;
        ha-stream-quorum\ *)
            # Isolate B from A and the witness, leaving the stalled store
            # session on .2 intact. A graceful disconnect can retain quorum.
            test "$1" = b
            args=${action#* }
            resource=srv-${args%% *}
            intent=/disk/data/jailer/.ha-v1/${args%% *}/backup-v1.json
            grep -q '"Phase":"streaming"' "$intent"
            for peer in 192.0.2.3 192.0.2.4; do
                iptables -I INPUT -p tcp -s "$peer" -j DROP
                iptables -I OUTPUT -p tcp -d "$peer" -j DROP
            done
            timeout 24 sh -ec '
                until drbdsetup events2 --now "$1" >/run/lost-quorum &&
                    [ "$(grep -c "^exists device .* quorum:no" /run/lost-quorum)" = 3 ] &&
                    grep -q "suspended:quorum" /run/lost-quorum && [ ! -e "$2" ]; do sleep .1; done
            ' sh "$resource" "$intent"
            # Positive control: a live Firecracker and a guest response do
            # not prove write progress. The same fsync must resume on repair.
            timeout 30 nc "$(cat /run/ha-guest)" 7013 </dev/null >/run/blocked-write & probe_pid=$!
            timeout 5 sh -ec 'until grep -qx "WRITING $1" /run/blocked-write; do sleep .05; done' sh "${args#* }"
            sleep 1
            kill -0 "$probe_pid"
            test "$(cat /run/blocked-write)" = "WRITING ${args#* }"
            for peer in 192.0.2.3 192.0.2.4; do
                iptables -D INPUT -p tcp -s "$peer" -j DROP
                iptables -D OUTPUT -p tcp -d "$peer" -j DROP
            done
            wait "$probe_pid"
            grep -qx "WRITTEN ${args#* }" /run/blocked-write ;;
        ha-stream-pressure\ *)
            # A foreign thin promise consumes the remaining rewrite budget
            # without allocating guest blocks or forcing real I/O errors.
            intent=/disk/data/jailer/.ha-v1/${action#* }/backup-v1.json
            grep -q '"Phase":"streaming"' "$intent"
            lvcreate -y -V 768M -T vg/pool -n pressure
            timeout 15 sh -ec 'while [ -e "$1" ]; do sleep .05; done' sh "$intent"
            lvremove -fy vg/pressure ;;
        ha-ref-show\ *)
            echo HA-REFERENCE "$(cat /disk/data/jailer/.ha-v1/${action#* }/backup-reference-v1.json)" ;;
        ha-ref-restart\ *|ha-ref-crash\ *|ha-ref-foreign\ *|ha-ref-tag\ *|ha-ref-undo\ *)
            ref=/disk/data/jailer/.ha-v1/${action#* }/backup-reference-v1.json
            read -r snap uuid </run/checked-refs
            case "$action" in
                ha-ref-restart\ *|ha-ref-crash\ *)
                    cp "$ref" /run/ref-saved
                    backup_inventory >/run/ref-before
                    if [ "${action%% *}" = ha-ref-crash ]; then
                        # SIGTERM drains running VMs. Crash only the runner so
                        # the confirmed reference still names the live owner.
                        kill -9 "$runner"
                        wait "$runner" || test "$?" = 137
                    else
                        kill "$runner"
                        wait "$runner" || :
                    fi
                    rm -f /run/runner.sock
                    start_runner
                    cmp "$ref" /run/ref-saved
                    backup_inventory >/run/ref-after
                    cmp /run/ref-before /run/ref-after ;;
                ha-ref-foreign\ *)
                    lv=srv-ha-${action#* }-0
                    lvcreate -s -pr -an -ky -n foreign --addtag lab.foreign "vg/$lv"
                    lvs --noheadings --separator : -o lv_name,lv_uuid,thin_id,pool_lv_uuid,origin_uuid,lv_attr,lv_tags vg/foreign >/run/thin-lvs
                    backup_inventory >/run/ref-blocked ;;
                ha-ref-tag\ *)
                    lvchange --addtag lab.foreign "vg/$snap"
                    backup_inventory >/run/ref-blocked ;;
                ha-ref-undo\ *)
                    cmp "$ref" /run/ref-saved
                    backup_inventory >/run/ref-after
                    cmp /run/ref-blocked /run/ref-after
                    if grep -q '^[ ]*foreign:' /run/ref-blocked; then
                        lv=srv-ha-${action#* }-0
                        remove_thin_snapshot foreign
                    else
                        lvchange --deltag lab.foreign "vg/$snap"
                    fi
                    backup_inventory >/run/ref-after
                    cmp /run/ref-before /run/ref-after ;;
            esac ;;
        ha-ref-absent\ *)
            test ! -e "/disk/data/jailer/.ha-v1/${action#* }/backup-v1.json"
            test ! -e "/disk/data/jailer/.ha-v1/${action#* }/backup-reference-v1.json"
            backup_inventory >/run/ref-after
            awk -F: -v prefix="srv-ha-${action#* }-" '
                /srv-backup-/ || (index($1,prefix) && $8 != "") {exit 1}' /run/ref-after ;;
        ha-ref-manifest\ *)
            cp /archive/reference-probe /run/reference-probe
            chmod 700 /run/reference-probe
            /run/reference-probe manifest "${action#* }" ;;
        ha-ref-request\ *)
            args=${action#* }
            ref=/disk/data/jailer/.ha-v1/${args%% *}/backup-reference-v1.json
            cp "$ref" /run/ref-before-confirm
            /run/reference-probe "${args#* }" </archive/request.json
            cmp "$ref" /run/ref-before-confirm ;;
        ha-live-clean\ *|ha-stop-clean\ *|ha-ref-clean\ *)
            args=${action#* }
            # A failed upload closes the stream before runner cleanup completes.
            timeout 15 sh -ec 'while [ -e "$1" ]; do sleep .05; done' sh "/disk/data/jailer/.ha-v1/${args%% *}/backup-v1.json"
            test -z "$(find /var/lib/srv-block -name 'ha-capture-*.json')"
            ref=/disk/data/jailer/.ha-v1/${args%% *}/backup-reference-v1.json
            capture_inventory >/run/ha-all
            if [ "${action%% *}" = ha-ref-clean ]; then
                echo HA-REFERENCE "$(cat "$ref")"
                backup_inventory >/run/ref-lvs
                awk -F: -v OFS=: -v prefix="srv-ha-${args%% *}-" '
                    {sub(/^ +/, "", $1)}
                    index($1,prefix)==1 || /^srv-backup-/ {print "HA-LV " $0}
                    /^srv-backup-/ {print $1 " " $2 > "/run/checked-refs"}
                    END {print "HA-LV end"}' /run/ref-lvs
                without_references /run/ha-all >/run/ha-after
            else
                test ! -e "$ref"
                mv /run/ha-all /run/ha-after
            fi
            cmp /run/ha-before /run/ha-after
            if [ "${action%% *}" != ha-stop-clean ]; then
                for port in 7004 7007; do
                    test "$(timeout 5 nc "$(cat /run/ha-guest)" "$port" </dev/null)" = "WRITTEN ${args#* }"
                done
            fi ;;
        ha-full-read)
            sed -i 's/"shared":{/"shared":{"incremental":false,/' /etc/srv/backup-stores.json ;;
        shared-store|shared-store\ *|disk-only-store\ *|full-store\ *|ha-probe-store\ *|ha-live-store\ *|ha-witness-store\ *)
            echo "$1" >/run/backup-host
            settings=
            if [ "$action" != shared-store ]; then
                settings="\"store_id\":\"${action#* }\","
            fi
            dump=',"dump_command":["/bin/sh","-c","echo $SRV_BACKUP_VM $(cat /run/backup-host)"]'
            case "$action" in
                disk-only-store\ *) dump= ;;
                ha-probe-store\ *)
                    settings="$settings\"freeze_command\":[\"/bin/touch\",\"/run/unexpected-freeze\"],"
                    dump=',"dump_command":["/bin/touch","/run/unexpected-dump"]' ;;
                ha-live-store\ *)
                    settings="$settings\"freeze_command\":[\"/run/ha-hook\",\"$(cat /run/ha-guest)\",\"--ha-v1\"],"
                    dump= ;;
                ha-witness-store\ *)
                    settings="$settings\"freeze_command\":[\"/bin/sh\",\"-c\",\"touch /run/unexpected-freeze\",\"--ha-v1\"],"
                    # The restore matrix binds a disk-only policy. Adding a dump
                    # would change its hash before the runner can check DRBD.
                    dump=
                    if [ ! -f /restore-mode ]; then dump=',"dump_command":["/bin/touch","/run/unexpected-dump"]'; fi ;;
                full-store\ *) settings="$settings\"image_mode\":\"full\"," ;;
            esac
            case "$transport" in
                ssh) remote='"ssh":"root@192.0.2.2","store":"shared","identity_file":"/shared","known_hosts":"/known_hosts"' ;;
                directory) remote='"directory":"/archive/shared"' ;;
                s3) remote='"endpoint":"http://192.0.2.2:7071","bucket":"backups","region":"us-east-1","access_key":"testuser","secret_key":"test-only-secret","prefix":"qemu"' ;;
            esac
            cat >/etc/srv/stores.tmp <<EOF
{"load":{"directory":"/disk/backup-load"},"shared":{${settings}${remote},
"encryption_key":"$SRV_STORE_ENCRYPTION_KEY"${dump}}}
EOF
            chmod 600 /etc/srv/stores.tmp
            mv /etc/srv/stores.tmp /etc/srv/backup-stores.json ;;
        backup-clock\ *) date -u -s "@${action#backup-clock }" ;;
        ha-probe-clean) test ! -e /run/unexpected-freeze; test ! -e /run/unexpected-dump ;;
        enable-policy)
            echo '{"default":"hourly","policies":{"hourly":{"store":"shared","every_hours":1,"keep_days":30,"restore_test_days":7}}}' >/etc/srv/policies.tmp
            chmod 600 /etc/srv/policies.tmp
            mv /etc/srv/policies.tmp /etc/srv/backup-policies.json ;;
        disable-policy) rm /etc/srv/backup-policies.json ;;
        isolate-restore)
            /sbin/nft -f - <<'EOF'
table ip recovery {
    chain forward { type filter hook forward priority -300; policy drop; }
}
EOF
            ;;
        restore-empty)
            test ! -e /disk/data/instances/series
            test ! -e /disk/data/instances/recovered
            # Keep the pinned SSH and tsnet identity, but never let a restore
            # see a writer's DB or any previous recovery's SQLite sidecars.
            kill "$daemon"
            wait "$daemon" || :
            old=$(mktemp -d /disk/recovery.XXXXXX)
            mv /disk/data/state/*.db* "$old/"
            test ! -e /disk/data/state/app.db
            start_srv "$1" ;;
        end-isolation) /sbin/nft delete table ip recovery ;;
        verify\ full|verify\ shadow|verify\ incremental) configure_volumes "${action#verify }" ;;
        reset-deltas) : >/run/local-deltas ;;
        local-deltas)
            echo LOCAL-DELTAS "$(wc -l </run/local-deltas)"
            rm /run/local-deltas ;;
        reset-times) : >/run/times ;;
        times) awk '{n[$1]++; t[$1]+=$3-$2} END {printf "TIMES "; for (k in n) printf "%s:%d:%.3f ", k,n[k],t[k]; print "end"}' /run/times ;;
        staging\ *)
            test -f /benchmark-sparse
            # Change real statfs capacity without allocating a 200 GiB filler.
            btrfs filesystem resize "${action#staging }" /disk
            sync
            echo AVAILABLE "$(df -kP /disk/transfer | awk 'END {print $4}')" ;;
        usage)
            # Sample the shared Btrfs and both block devices separately from
            # stream bytes; neither logical size nor st_blocks measures IO.
            free=$(df -kP /disk/transfer | awk 'END {print $4}')
            awk -v free="$free" '{r+=$3; w+=$7} END {printf "USAGE %s %.0f %.0f\n", free, r, w}' /sys/block/vda/stat /sys/block/vdb/stat ;;
        pack-hash\ *)
            token=${action#pack-hash }
            if [ "$1" = a ]; then
                image=$(echo /disk/transfer/sources/*/pre-"$token"/disk/rootfs.img)
            else
                image=/disk/transfer/objects/$token/disk/rootfs.img
            fi
            echo PACK-BLOCKS "$(stat -c %b "$image")"
            CLUSTER_PACK="$image" /front.test -test.v -test.run '^TestClusterPack$' -test.timeout=30m ;;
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
        pressure-store)
            cp /etc/srv/backup-stores.json /run/normal-stores
            echo '{"load":{"directory":"/disk/backup-load","freeze_command":["/bin/touch","/run/early-freeze"]}}' >/etc/srv/backup-stores.json ;;
        pressure-unfrozen) test ! -e /run/early-freeze ;;
        pressure-hook-called)
            rm /run/early-freeze
            mv /run/normal-stores /etc/srv/backup-stores.json ;;
        control-pool)
            lvcreate -y --type thin-pool -L 128M -n control vg
            pools='{"thin":"vg/pool","thick":"vg","control":"vg/control"}'
            configure_volumes shadow ;;
        metadata-floor)
            # Reserve all but half the mappings needed for the 80 MiB root.
            # No metadata churn or real exhaustion on the running guest.
            lvs --noheadings --units b --nosuffix -o lv_metadata_size,metadata_percent,chunk_size vg/pool >/run/metadata
            read -r size used chunk </run/metadata
            floor=$(awk -v size="$size" -v used="$used" -v chunk="$chunk" 'BEGIN {
                if (size <= 0 || used >= 90 || chunk <= 0) exit 1
                printf "%.0f", size * (100 - used) / 100 - 40 * 1048576 / chunk * 64
            }')
            test "$floor" -gt 0
            sed "s/^{/{\"pool_options\":{\"thin\":{\"min_metadata_bytes\":$floor}},/" /etc/srv/volumes.json >/etc/srv/volumes.tmp
            mv /etc/srv/volumes.tmp /etc/srv/volumes.json ;;
        control-remove)
            lvs --noheadings -o lv_name -S pool_lv=control vg >/run/control-lvs
            test ! -s /run/control-lvs
            pools='{"thin":"vg/pool","thick":"vg"}'
            configure_volumes shadow
            lvremove -y vg/control ;;
        thin-fill|vg-fill)
            if [ "$action" = thin-fill ]; then
                # 248 + 80 MiB fits under 90% of 384 MiB, but not with
                # the running guest's common, bulk and proof files too.
                lvcreate -y -V 248M -T vg/pool -n filler
                dd if=/dev/zero of=/dev/vg/filler bs=1M count=248 conv=fsync
                lvs -o lv_name,lv_size,data_percent vg
            else
                lvcreate -y -l 100%FREE -n filler vg
            fi
            dd if=/dev/urandom of=/dev/vg/filler bs=4096 count=1 conv=notrunc,fsync
            lvs --noheadings -o lv_uuid vg/filler >/run/filler-id
            sha256sum /dev/vg/filler >/run/filler-hash ;;
        filler-free)
            lvs --noheadings -o lv_uuid vg/filler >/run/filler-after
            cmp /run/filler-id /run/filler-after
            sha256sum -c /run/filler-hash
            lvremove -y vg/filler ;;
        writes-clean)
            # Stale lease files are allowed; live exclusive flocks are not.
            for lease in /var/lib/srv-block/thin-write-*; do
                [ -f "$lease" ] || continue
                /sbin/flock -sn 9 9<"$lease" || { echo "busy thin lease: $lease"; exit 1; }
            done ;;
        archive-tail\ *)
            # One final sector beyond the ext4 blocks of the detached image.
            image="/disk/data/instances/${action#archive-tail }/volumes/archive/data.img"
            test "$(stat -c %s "$image")" = 16777728
            dd if=/dev/urandom of="$image" bs=512 count=1 seek=32768 conv=notrunc,fsync ;;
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
        series-clean)
            test ! -e /disk/data/instances/series
            if [ -d /disk/data/.offsite-refs ]; then test -z "$(ls -A /disk/data/.offsite-refs)"; fi ;;
        series-write\ btrfs|series-write\ thin)
            # The stopped guest boots directly from a kernel, not the first
            # sector. Leave the ext4 superblock and shutdown markers intact.
            root_path=/disk/data/instances/series/disk/rootfs.img
            if [ "$action" = 'series-write thin' ]; then
                origin_lv $((80 << 20))
                root_path=/dev/vg/$lv
            fi
            dd if=/dev/urandom of="$root_path" bs=512 count=1 conv=notrunc,fsync ;;
        root-hash\ *)
            digest=$(sha256sum "/disk/data/instances/${action#root-hash }/disk/rootfs.img")
            echo ROOT-HASH "${digest%% *}" ;;
        lv-hash\ *)
            origin_lv "${action#lv-hash }"
            digest=$(sha256sum "/dev/vg/$lv")
            echo LV-HASH "${digest%% *}" ;;
        lv-parent\ *)
            # Retained snapshots are inactive. Query LVM metadata, not /dev.
            generation=${action#lv-parent }
            ref=$(sed -n 's/.*"Generation":"'"$generation"'","Token":"\([0-9a-f-]*\)".*/\1/p' /var/lib/srv-block/claims.json)
            test -n "$ref"
            uuid=$(lvs --noheadings -o lv_uuid,origin,lv_attr "vg/srv-$ref" | awk '$2 ~ /^srv-/ && $3 ~ /^Vr/ {print $1}')
            test -n "$uuid"
            echo LV-PARENT "$uuid" ;;
        backup-parent)
            # During this case there is one thin origin and one local
            # backup. No migration snapshots may remain after cleanup.
            parent=$(lvs --noheadings -o lv_uuid,origin vg | awk '$2 ~ /^srv-/ {print $1}')
            test -n "$parent"
            echo BACKUP-PARENT $parent ;;
        volume-hash\ *)
            path=${action#volume-hash }
            digest=$(sha256sum "/disk/data/instances/${path%%/*}/volumes/${path#*/}")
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
        fail-next-receive) touch /run/fail-next-receive; rm /run/hold ;;
        check-receive-fault) test ! -f /run/fail-next-receive ;;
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
