#!/bin/sh
# Only PID 1 in the disposable DRBD initramfs invokes this script.
set -eu
node=$1
grep -qw "srv.mode=drbd-$node" /proc/cmdline
for m in virtio_pci virtio_blk btrfs; do /sbin/modprobe "$m"; done
rows() {
    data=$(sqlite3 -readonly /disk/test.db 'select group_concat(token) from (select token from commits order by rowid)')
    echo "SRV-ROWS $data"
}
if [ "$node" = inspect ]; then
    # Internal DRBD metadata is at the end of the disk. Allow filesystem
    # recovery on the private copy, with no DRBD peer or original disk present.
    mount -t btrfs /dev/vda /disk
    rows
    exit 0
fi

case "$node" in a|return-a|replacement-a|isolated-a) ip=192.0.2.1; hostname a;; b) ip=192.0.2.2; hostname b;; *) exit 1;; esac
for m in virtio_net crc32c_generic drbd_transport_tcp; do /sbin/modprobe "$m"; done
grep '^9\.' /sys/module/drbd/version
nic=eth0
if [ "$node" = isolated-a ]; then
    [ ! -e /sys/class/net/eth0 ]
    nic=lo
fi
ip addr add "$ip/24" dev "$nic"
ip link set "$nic" up
mkdir -p /var/lib/drbd /var/lock /var/run/drbd
cat >/etc/drbd.conf <<'EOF'
global { usage-count no; }
resource srv {
    protocol C;
    options { auto-promote no; quorum off; }
    device /dev/drbd0;
    disk /dev/vda;
    meta-disk internal;
    on a { node-id 0; address 192.0.2.1:7789; }
    on b { node-id 1; address 192.0.2.2:7789; }
}
EOF
if [ "$node" = replacement-a ]; then
    # Pace the target so the host can witness a live commit during full resync.
    sed -i '/meta-disk internal;/a\    disk { c-plan-ahead 0; resync-rate 8M; }' /etc/drbd.conf
fi
case "$node" in a|b|replacement-a) drbdadm create-md srv </dev/null;; esac
drbdadm up srv
standby() {
    [ "$(drbdadm role srv)" = Secondary ] &&
        awk '$1 == "/dev/drbd0" || $2 == "/disk" { mounted=1 } END { exit mounted }' /proc/mounts
}
if [ "$node" = isolated-a ]; then
    until drbdsetup events2 --now srv | awk '
        $2 == "resource" && / role:Secondary( |$)/ { secondary=1 }
        $2 == "connection" && / connection:Connecting( |$)/ { isolated=1 }
        $2 == "device" && / backing_dev:\/dev\/vda( |$)/ && / disk:UpToDate( |$)/ { attached=1 }
        END { exit !(secondary && isolated && attached) }'; do sleep 1; done
    standby
    echo 'SRV-ISOLATED a secondary and unmounted'
    read -r action
    [ "$action" = finish ]
    exit 0
fi
if [ "$node" = b ]; then echo 'SRV-LINK b'; fi
until [ "$(drbdadm cstate srv)" = Connected ]; do sleep 1; done
if [ "$node" = a ]; then
    # Bootstrap only: both new fixture disks are empty and Inconsistent.
    drbdadm primary --force srv
fi
synced() {
    snapshot=$(drbdsetup events2 --now srv) || return 1
    printf '%s\n' "$snapshot" | awk -v handoff="${1:-}" '
        $2 == "resource" && / role:Secondary( |$)/ { local_secondary=1 }
        $2 == "connection" && / connection:Connected( |$)/ && / role:Secondary( |$)/ { peer_secondary=1 }
        $2 == "device" && / disk:UpToDate( |$)/ { disk_ok=1 }
        $2 == "peer-device" && / replication:Established( |$)/ && / peer-disk:UpToDate( |$)/ { peer_ok=1 }
        END { exit !(disk_ok && peer_ok && (!handoff || (local_secondary && peer_secondary))) }'
}
if [ "$node" = replacement-a ]; then
    until drbdsetup events2 --now srv | grep -q ' replication:SyncTarget '; do sleep 1; done
    standby
    echo 'SRV-REBUILD a SyncTarget'
fi
until synced; do sleep 1; done

boot_vm() {
    /sbin/modprobe "$(cat /kvm-module)"
    [ -c /dev/kvm ]
    cat >/tmp/config <<EOF
{"boot-source":{"kernel_image_path":"/vmlinux","boot_args":"console=ttyS0 reboot=k panic=1 quiet root=/dev/vda rw init=/init drbd.node=$node"},
 "machine-config":{"vcpu_count":1,"mem_size_mib":128},
 "drives":[{"drive_id":"rootfs","path_on_host":"/disk/root.img","is_root_device":true,"is_read_only":false,"cache_type":"Writeback"}]}
EOF
    /fc --no-api --config-file /tmp/config </dev/null
}

commit() {
    if [ "$#" = 0 ]; then read -r token; else token=$1; fi
    case "$token" in ''|*[!0-9a-f]*) exit 1;; esac
    sqlite3 -bail /disk/test.db "pragma synchronous=FULL; begin; insert into commits values('$token'); commit;"
    echo "SRV-ACK $token"
}
if [ "$node" = return-a ] || [ "$node" = replacement-a ]; then
    standby
    echo 'SRV-READY synchronized standby a'
    read -r action
    [ "$action" = promote ]
    until synced handoff; do sleep 1; done
    drbdadm primary srv
    mount -t btrfs /dev/drbd0 /disk
    rows
    commit
    rows
    echo 'SRV-PASS failback'
    exit 0
fi
if [ "$node" = a ]; then
    mkfs.btrfs -q /dev/drbd0
    mount -t btrfs /dev/drbd0 /disk
    if [ -f /fc ]; then
        cp /root.img /disk/root.img
        sync
        echo 'SRV-READY a'
        read -r action
        [ "$action" = boot ]
        synced
        printf '%s\n' "$snapshot"
        boot_vm
        exit 1  # The writer must run until the host dies.
    fi
    sqlite3 /disk/test.db 'pragma journal_mode=WAL; create table commits(token text unique not null);'
    echo 'SRV-READY a'
    commit
    commit
    while read -r action; do
    case "$action" in
        partition)
            ip link set eth0 down
            until [ "$(drbdadm cstate srv)" = Connecting ]; do sleep 1; done
            echo SRV-DISCONNECTED
            commit;;
        verify-sync) synced; echo SRV-SYNCHRONIZED;;
        reconnect)
            ip link set eth0 up
            until synced; do sleep 1; done
            [ "$(drbdadm role srv)" = Primary ]
            rows
            echo SRV-REJOINED;;
        demote)
            umount /disk
            drbdadm secondary srv
            until synced handoff; do sleep 1; done
            standby
            echo 'SRV-DEMOTED a';;
        finish) exit 0;;
        *) exit 1;;
    esac
    done
    exit 1
fi

# Independent of the serial control channel; print the observed fault to serial.
drbdsetup events2 srv > /tmp/drbd-events 2>/tmp/drbd-events.err &
observer=$!
until grep -q 'replication:Established peer-disk:UpToDate' /tmp/drbd-events; do sleep 1; done
echo 'SRV-READY b'
read -r action
if [ -f /fc ]; then
    [ "$action" = observe ]
    standby
fi
if [ "$action" = observe ]; then
    synced
    first=$(( $(wc -l < /tmp/drbd-events) + 1 ))
    echo 'SRV-ARMED b'
fi
if [ "$action" = lose-monitor ]; then
    synced
    kill "$observer"
    wait "$observer" || :
    echo 'SRV-GAP observer ended after synchronized snapshot'
    read -r action
    [ "$action" = hold ]
fi
until [ "$(drbdadm cstate srv)" = Connecting ]; do sleep 1; done
drbdsetup events2 --now srv
standby
drbdsetup events2 --now srv | grep -q ' disk:UpToDate'
if [ "$action" = observe ]; then
    until tail -n +"$first" /tmp/drbd-events | grep 'change connection .*connection:Connecting'; do sleep 1; done
    echo 'SRV-ALARM replication lost, standby passive'
    read -r action
    if [ -f /fc ]; then
        [ "$action" = fenced-vm ]
        kill -0 "$observer"
        [ ! -s /tmp/drbd-events.err ]
        if grep -q '^- skipped' /tmp/drbd-events; then exit 1; fi
        standby
        [ "$(drbdadm cstate srv)" = Connecting ]
        [ "$(drbdadm dstate srv)" = UpToDate/DUnknown ]
        drbdadm primary srv
        echo 'SRV-PROMOTED b after fence'
        mount -t btrfs /dev/drbd0 /disk
        boot_vm
        echo 'SRV-PASS VM takeover'
        exit 0
    fi
    if [ "$action" = heal ]; then
        until synced; do sleep 1; done
        standby
        echo 'SRV-RESYNC b secondary and synchronized'
        read -r action
        [ "$action" = planned ]
        until synced handoff; do sleep 1; done
    fi
fi
case "$action" in
    hold)
        standby
        [ "$(drbdadm cstate srv)" = Connecting ]
        echo 'SRV-PASS standby stayed secondary and unmounted';;
    promote|planned)
        drbdadm primary srv
        mount -t btrfs /dev/drbd0 /disk
        rows
        commit
        rows
        echo 'SRV-PASS takeover'
        if [ "$action" = planned ]; then exit 0; fi
        read -r action
        if [ "$action" = rebuild ]; then
            read -r pending
            first=$(( $(wc -l < /tmp/drbd-events) + 1 ))
            echo 'SRV-ARMED replacement write'
            until tail -n +"$first" /tmp/drbd-events | grep -q 'change peer-device .* replication:SyncSource'; do sleep 1; done
            drbdsetup events2 --now srv | grep ' replication:SyncSource '
            commit "$pending"
            drbdsetup events2 --now srv | grep ' replication:SyncSource '
            read -r action
        fi
        [ "$action" = demote ]
        umount /disk
        drbdadm secondary srv
        [ "$(drbdadm role srv)" = Secondary ]
        synced
        if [ -n "${pending:-}" ]; then
            # Demotion is strictly after the ACK. Wait for it on the same
            # stream before checking for interruptions, even if delivery lags.
            until tail -n +"$first" /tmp/drbd-events | grep -q 'change resource .* role:Secondary'; do sleep 1; done
            kill -0 "$observer"
            [ ! -s /tmp/drbd-events.err ]
            tail -n +"$first" /tmp/drbd-events > /tmp/rebuild-interval
            uninterrupted() {
                awk '
                $1 == "-" && $2 == "skipped" { bad=1 }
                / replication:SyncSource( |$)/ { if (started++) bad=1 }
                started && $1 == "destroy" { bad=1 }
                started && / connection:/ && !/ connection:Connected( |$)/ { bad=1 }
                started && / replication:/ && !/ replication:SyncSource( |$)/ {
                    if (/ replication:Established( |$)/ && / peer-disk:UpToDate( |$)/) complete=1
                    else bad=1
                }
                END { exit !(started && complete && !bad) }'
            }
            uninterrupted < /tmp/rebuild-interval
            # Same passing trace, but lose one notification during resync.
            if awk '{ print } / replication:SyncSource( |$)/ { print "- skipped 1" }' /tmp/rebuild-interval | uninterrupted; then
                echo 'SRV-FAIL accepted incomplete resync trace'
                exit 1
            fi
            echo 'SRV-PASS skipped event rejected'
            echo 'SRV-REBUILD uninterrupted through ACK'
        fi
        echo 'SRV-DEMOTED b'
        read -r action
        [ "$action" = finish ];;
    *) exit 1;;
esac
