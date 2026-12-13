#!/bin/busybox sh
# PID 1 inside Firecracker. Only this guest accesses the SQLite database.
set -eu
bb=/bin/busybox
export LD_LIBRARY_PATH=/lib
$bb mount -t proc proc /proc
commit() {
    token=$($bb cat /proc/sys/kernel/random/uuid)
    /sqlite3 -bail /test.db "pragma synchronous=FULL; begin; insert into commits values('$token'); commit;"
    echo "VM-ACK $token"
}
case "$($bb cat /proc/cmdline)" in
    *drbd.node=a*)
        /sqlite3 -bail /test.db 'pragma journal_mode=WAL; create table commits(token text unique not null);'
        while :; do commit; done;;
    *drbd.node=b*)
        [ "$(/sqlite3 -bail /test.db 'pragma integrity_check')" = ok ]
        rows=$(/sqlite3 -bail /test.db 'select group_concat(token) from (select token from commits order by rowid)')
        echo "VM-ROWS $rows"
        commit
        [ "$(/sqlite3 -bail /test.db 'select token from commits order by rowid desc limit 1')" = "$token" ]
        echo "VM-READBACK $token"
        $bb mount -o remount,ro /dev/vda /
        $bb reboot -f;;
    *) exit 1;;
esac
