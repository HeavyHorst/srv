#!/bin/sh
# Only the disposable QEMU hosts have these blank DRBD backing disks.
set -eu
node=$1
grep -qw "srv.mode=quorum-$node" /proc/cmdline
case "$node" in a) id=1; peer=1;; b) id=2; peer=0;; witness) id=3;; *) exit 1;; esac
hostname "$node"
for m in virtio_pci virtio_blk virtio_net crc32c_generic drbd_transport_tcp; do /sbin/modprobe "$m"; done
grep '^9\.' /sys/module/drbd/version
ip addr add "192.0.2.$id/24" dev eth0
ip link set eth0 up
mkdir -p /var/lib/drbd /var/lock /var/run/drbd
[ ! -e /etc/drbd.conf ]
if [ ! -f /fc ]; then /ha-inventory "$node" empty; fi
cp /drbd-ha.conf /etc/drbd.conf
if [ ! -f /fc ]; then
    # Only the foreign resource is active; pilot is still just a config file.
    drbdsetup new-resource foreign 0
    drbdsetup new-minor foreign 42 0
    /ha-inventory "$node" foreign
    drbdsetup down foreign
fi
if [ "$node" = witness ]; then
    [ ! -e /dev/vda ]
else
    drbdadm create-md pilot </dev/null
fi
drbdadm up pilot
echo "SRV-LINK $node"
if [ "$node" = witness ]; then
    wait_mesh() {
        until drbdsetup events2 --now pilot | awk '
            $2 == "connection" && / connection:Connected / { peers++ }
            END { exit peers!=2 }'; do sleep 1; done
        echo 'SRV-MESH witness'
    }
    wait_mesh
    read -r action
    if [ ! -f /fc ]; then
        # B reports disk transitions to the witness asynchronously.
        wait_b_disk() {
            until drbdsetup events2 --now pilot | awk -v disk="$1" '
                $2 == "peer-device" && / peer-node-id:1 / && $8 == "peer-disk:" disk { volumes++ }
                END { exit volumes!=2 }'; do sleep 1; done
        }
        [ "$action" = check-mesh ]
        wait_b_disk Outdated
        /ha-inventory "$node" split
        echo 'SRV-SPLIT witness'
        read -r action
        [ "$action" = check-healed ]
        wait_b_disk UpToDate
        /ha-inventory "$node" healed
        echo 'SRV-HEALED witness'
        read -r action
        [ "$action" = isolate ]
        ip link set eth0 down
        read -r action
        [ "$action" = reconnect ]
        ip link set eth0 up
        wait_mesh
        read -r action
    fi
    [ "$action" = finish ]
    [ "$(drbdadm role pilot)" = Secondary ]
    echo 'SRV-PASS witness'
    exit 0
fi

await_state() {
    previous=
    while :; do
        state=$(drbdsetup events2 --now pilot)
        if [ "$state" != "$previous" ]; then
            echo "$state"
            previous=$state
        fi
        if echo "$state" | awk -v phase="$1" -v peer="$peer" -v role="${2:-Primary}" '
            $2 == "connection" && / connection:Connected / {
                if ($4 == "peer-node-id:" peer) data=1
                if (/ peer-node-id:2 /) witness=1
            }
            $2 == "connection" && $4 == "peer-node-id:" peer && / connection:(StandAlone|Connecting) / { disconnected=1 }
            $2 == "resource" && $4 == "role:" role { correct_role=1 }
            $2 == "resource" && / suspended:quorum( |$)/ { blocked=1 }
            $2 == "device" && / disk:UpToDate / {
                if (/ quorum:yes( |$)/) yes++
                if (/ quorum:no( |$)/) no++
            }
            $2 == "peer-device" && $4 == "peer-node-id:" peer && / replication:Established / && / peer-disk:UpToDate( |$)/ { synced++ }
            $2 == "peer-device" && / peer-node-id:2 / && / peer-disk:Diskless( |$)/ { diskless++ }
            END {
                if (phase == "connected") exit !(data && witness)
                if (!correct_role) exit 1
                if (phase == "split") exit !(disconnected && witness && diskless==2)
                if (phase == "isolated") exit !(blocked && !data && !witness && no==2)
                if (yes!=2) exit 1
                if (phase == "pair") exit !(data && synced==2 && !witness)
                if (phase == "alone") exit (data || witness)
                if (!witness || diskless!=2) exit 1
                if (phase == "synced") exit !(data && synced==2)
                exit !(phase == "degraded" && !data)
            }'; then
            return
        fi
        sleep 1
    done
}

write_pair() {
    for i in 0 1; do
        dd if=/dev/urandom of=/tmp/block$i bs=4096 count=1
        dd if=/tmp/block$i of=/dev/drbd$i bs=4096 oflag=direct conv=fsync
        dd if=/dev/drbd$i of=/tmp/check bs=4096 count=1 iflag=direct
        cmp /tmp/block$i /tmp/check
    done
}

await_state connected
if [ "$node" = a ]; then
    # Bootstrap only, before any guest data exists.
    drbdadm primary --force pilot
    await_state synced
    echo 'SRV-SYNCED both volumes'
fi
if [ -f /fc ]; then
    /sbin/modprobe "$(cat /kvm-module)"
    [ -c /dev/kvm ]
    if [ "$node" = a ]; then
        dd if=/root.img of=/dev/drbd0 bs=1M conv=fsync
        dd if=/data.img of=/dev/drbd1 bs=1M conv=fsync
        read -r action
        [ "$action" = boot ]
        await_state synced
        exec /fc --no-api --config-file /direct-a.json </dev/null
    fi
    read -r action
    [ "$action" = observe ]
    drbdsetup events2 pilot >/tmp/events 2>/tmp/errors &
    observer=$!
    until grep -q '^exists -' /tmp/events; do kill -0 "$observer"; sleep 1; done
    await_state synced Secondary
    echo 'SRV-ARMED b'
    await_state degraded Secondary
    until grep 'change connection .*peer-node-id:0 .*connection:Connecting' /tmp/events; do
        kill -0 "$observer"
        sleep 1
    done
    echo 'SRV-ALARM replication lost, standby passive'
    read -r action
    [ "$action" = fenced-vm ]
    await_state degraded Secondary
    kill -0 "$observer"
    [ ! -s /tmp/errors ]
    if grep -q '^- skipped' /tmp/events; then exit 1; fi
    drbdadm primary pilot
    await_state degraded
    echo 'SRV-PROMOTED b after fence'
    /fc --no-api --config-file /direct-b.json </dev/null
    echo 'SRV-PASS VM takeover'
    exit 0
fi
if [ "$node" = a ]; then
    role=Primary
else
    role=Secondary
    await_state synced "$role"
fi
/ha-inventory "$node" synced
echo "SRV-READY $node"
read -r action
[ "$action" = split ]
# Drop only A's DRBD connection to B, not either link to the witness.
if [ "$node" = a ]; then drbdsetup disconnect pilot "$peer"; fi
await_state split "$role"
/ha-inventory "$node" split
echo "SRV-SPLIT $node"
read -r action
[ "$action" = heal ]
if [ "$node" = a ]; then drbdsetup connect pilot "$peer"; fi
await_state synced "$role"
/ha-inventory "$node" healed
echo "SRV-HEALED $node"
if [ "$node" = b ]; then
    # The driver must kill this host, never shut it down cleanly.
    read -r action
    exit 1
fi
await_state pair
write_pair
echo 'SRV-PAIR both volumes'
ip link set eth0 down
await_state isolated
for i in 0 1; do
    dd if=/dev/urandom of=/tmp/resume$i bs=4096 count=1
    dd if=/tmp/resume$i of=/dev/drbd$i bs=4096 seek=1 oflag=direct conv=fsync &
    echo $! >>/tmp/writers
done
sleep 1
for pid in $(cat /tmp/writers); do grep '^State:.*D ' /proc/$pid/status; done
echo 'SRV-BLOCKED both volumes'
read -r action
[ "$action" = reconnect ]
ip link set eth0 up
await_state pair
for pid in $(cat /tmp/writers); do wait "$pid"; done
for i in 0 1; do
    cat /tmp/block$i /tmp/resume$i >/tmp/expected
    dd if=/dev/drbd$i of=/tmp/readback bs=4096 count=2 iflag=direct
    cmp /tmp/expected /tmp/readback
done
echo 'SRV-RESUMED both volumes'
await_state synced
echo 'SRV-SYNCED both volumes'
await_state degraded
write_pair
echo 'SRV-DEGRADED both volumes'
# The last current replica may retain quorum even after losing the tie-breaker.
ip link set eth0 down
await_state alone
write_pair
echo 'SRV-ALONE both volumes'
echo 'SRV-PASS quorum'
