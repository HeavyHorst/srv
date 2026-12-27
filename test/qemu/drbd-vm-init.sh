#!/bin/busybox sh
# PID 1 inside Firecracker. Only this guest accesses the SQLite database.
set -eu
bb=/bin/busybox
export LD_LIBRARY_PATH=/lib
$bb mount -t proc proc /proc
args=$($bb cat /proc/cmdline)
case "$args" in
    *drbd.layout=probe-*)
        # Outside both ext4 filesystems, inside the replicated payload.
        token=$($bb cat /proc/sys/kernel/random/uuid)
        printf '%s' "$token" | $bb dd of=/dev/vdb bs=4096 seek=20480 conv=fsync,notrunc
        echo "VM-PROBE $token"
        while :; do $bb sleep 1; done;;
    *drbd.layout=runner*)
        [ ! -e /dev/vdd ]
        for arg in $args; do
            case "$arg" in drbd.previous=*)
                previous=${arg#*=}
                [ "$($bb cat /root-marker)" = "root:$previous" ]
                [ "$($bb head -c 41 /dev/vdb)" = "data:$previous" ]
                [ "$($bb head -c 41 /dev/vdc)" = "thin:$previous" ];;
            esac
        done
        token=$($bb cat /proc/sys/kernel/random/uuid)
        printf 'root:%s' "$token" >/root-marker
        printf 'data:%s' "$token" >/dev/vdb
        printf 'thin:%s' "$token" >/dev/vdc
        $bb sync
        case "$args" in *drbd.precopy=1*)
            echo "COPY-READY"
            while read -r marker; do
                if [ "$marker" = stop ]; then
                    $bb mount -o remount,ro /dev/vda /
                    echo COPY-STOP
                    $bb reboot -f
                fi
                echo "$marker" >>/live-sequence
                for dev in /dev/vdb /dev/vdc; do
                    echo "$marker" | $bb dd of="$dev" bs=4096 seek="${marker%%:*}" conv=notrunc,fsync status=none
                done
                $bb sync
                echo "COPY-ACK $marker"
            done
            exit 1;;
        esac
        case "$args" in *drbd.live=1*)
            echo "VM-WRITE $token"
            seq=0
            while :; do
                seq=$((seq+1))
                marker="$token:$seq"
                echo "$marker" | $bb dd of=/live-sequence oflag=append conv=notrunc,fsync status=none
                echo "$marker" | $bb dd of=/dev/vdb bs=4096 seek="$seq" conv=notrunc,fsync status=none
                echo "VM-ACK $marker"
                $bb sleep .1
            done;;
        esac
        $bb mount -o remount,ro /dev/vda /
        echo "VM-WRITE $token"
        while :; do $bb sleep 1; done;;
    *drbd.layout=direct*)
        $bb mount -t ext4 /dev/vdb /data
        cd /data
        case "$args" in *drbd.node=a*)
            $bb cat /proc/sys/kernel/random/uuid >/root-marker
            $bb sync
        esac
        [ -s /root-marker ]
        echo "VM-ROOT $($bb cat /root-marker)";;
esac
commit() {
    token=$($bb cat /proc/sys/kernel/random/uuid)
    /sqlite3 -bail test.db "pragma synchronous=FULL; begin; insert into commits values('$token'); commit;"
    echo "VM-ACK $token"
}
case "$args" in
    *drbd.node=a*)
        /sqlite3 -bail test.db 'pragma journal_mode=WAL; create table commits(token text unique not null);'
        while :; do commit; done;;
    *drbd.node=b*)
        [ "$(/sqlite3 -bail test.db 'pragma integrity_check')" = ok ]
        rows=$(/sqlite3 -bail test.db 'select group_concat(token) from (select token from commits order by rowid)')
        echo "VM-ROWS $rows"
        commit
        [ "$(/sqlite3 -bail test.db 'select token from commits order by rowid desc limit 1')" = "$token" ]
        echo "VM-READBACK $token"
        cd /
        case "$args" in *drbd.layout=direct*) $bb umount /data;; esac
        $bb mount -o remount,ro /dev/vda /
        $bb reboot -f;;
    *) exit 1;;
esac
