#!/bin/busybox sh
set -eu
bb=/bin/busybox
case "${1:-}" in
    bad-raw)
        $bb umount /db
        /srv-backup-freeze --ha-v1 alpha @root=/ db=raw:/raw-hook 2>/log/raw-error && exit 1
        $bb mount /dev/vdb /db
        $bb grep -q 'did not confirm freeze' /log/raw-error
        test "$($bb cat /log/raw-ops)" = "freeze /dev/vdb
thaw /dev/vdb"
        echo RAW-REJECTED
        exit 0 ;;
    bad-flush)
        /flush-error /srv-backup-freeze --ha-v1 alpha @root=/ db=/db 2>/log/flush-error && exit 1
        $bb grep -q 'input/output error' /log/flush-error
        echo FLUSH-REJECTED
        exit 0 ;;
    freeze)
        echo "$$" >/log/helper-pid
        exec /srv-backup-freeze --ha-v1 alpha @root=/ db=/db ;;
    kill-helper)
        read -r pid </log/helper-pid
        test "$($bb readlink /proc/"$pid"/exe)" = /srv-backup-freeze
        kill -9 "$pid"
        echo KILLED
        exit 0 ;;
    write-probe)
        if [ "${3:-}" = trace ]; then echo "WRITING $($bb cat /proc/sys/kernel/random/boot_id)"; fi
        $bb dd if=/dev/urandom of="/$2/write-probe" bs=4096 count=1 conv=fsync 2>/dev/null
        echo "WRITTEN $($bb cat /proc/sys/kernel/random/boot_id)"
        exit 0 ;;
    stream-write|stream-read)
        if [ "$1" = stream-write ]; then
            # Overwrite the same allocated blocks on both frozen filesystems.
            for file in /stream-probe /db/stream-probe; do
                $bb dd if=/dev/urandom of="$file" bs=4096 count=1 conv=notrunc,fsync 2>/dev/null
            done
        fi
        root=$($bb sha256sum /stream-probe)
        db=$($bb sha256sum /db/stream-probe)
        # Include directory and atime updates in the acknowledged cut. The
        # pre-copy fixture also compares the idle disks byte for byte.
        if [ "$1" = stream-write ]; then $bb sync; fi
        echo "HA-STREAM $($bb cat /proc/sys/kernel/random/boot_id) ${root%% *} ${db%% *}"
        exit 0 ;;
esac
if [ "${1:-}" = stop ]; then
    echo "HA-STOP $($bb cat /proc/sys/kernel/random/boot_id)"
    if [ -f /writing ]; then
        $bb touch /stop-writer
        $bb timeout 5 /bin/busybox sh -c 'until [ -f /writer-done ]; do /bin/busybox sleep .02; done'
        $bb rm /writing /stop-writer /writer-done
    fi
    $bb rm -f /unclean
    # Give the independent SSH start a window inside the running switch.
    if [ ! -f /bench ]; then $bb sleep 2; fi
    $bb sync
    $bb reboot -f
fi
write_load() {
    # Give the throttled root resync a measurable window even on fast hosts.
    if [ -f /ha-live ]; then
        $bb dd if=/dev/zero of=/delta bs=1M count=8 conv=fsync
    fi
    n=0
    while [ ! -f /stop-writer ]; do
        n=$((n+1))
        for file in /transactions /db/transactions; do
            echo "$boot $n" | $bb dd of="$file" oflag=append conv=notrunc,fsync 2>/dev/null
        done
        echo "HA-TX $boot $n committed"
        $bb sleep .25
    done
    echo "HA-DRAIN $boot $n committed"
    $bb touch /writer-done
}
$bb mount -t proc proc /proc
$bb mount -t sysfs sysfs /sys
$bb ip route add 169.254.169.254/32 dev eth0
nonce=$($bb wget -qO- http://169.254.169.254/srv/boot_nonce)
if [ -b /dev/vdb ]; then
    $bb mount /dev/vdb /db
    boot=$($bb cat /proc/sys/kernel/random/boot_id)
    mac=$($bb cat /sys/class/net/eth0/address)
    if [ -s /ledger ]; then
        # Signal the exact predecessor before readiness. The driver can
        # freeze the releasing daemon before it receives the peer reply.
        echo "HA-PREV $($bb tail -1 /ledger)"
        if [ ! -f /bench ]; then $bb sleep 2; fi
    fi
    # The driver retains each boot ID outside the cluster. Never repair a
    # missing ledger by copying it from the other volume.
    # Only the takeover boot follows a hard power cut. Read back its files
    # on the next clean boot, before reporting readiness.
    takeover=0
    if [ -f /unclean ]; then takeover=1; fi
    if [ "$takeover" = 1 ] || [ -f /ha-partition ]; then
        $bb touch /writing
    elif [ -f /transactions ] || [ -f /db/transactions ]; then
        root=$($bb sha256sum /transactions)
        db=$($bb sha256sum /db/transactions)
        echo "HA-READBACK $boot ${root%% *} ${db%% *}"
    fi
    $bb touch /unclean
    echo "$boot" >>/ledger
    echo "$boot" >>/db/ledger
    if [ -x /sqlite3 ]; then
        /sqlite3 -bail /db/boots.sqlite "PRAGMA synchronous=FULL;
            CREATE TABLE IF NOT EXISTS boots(id TEXT NOT NULL UNIQUE);
            INSERT INTO boots VALUES('$boot');"
        # Reopen the committed database independently of the flat ledgers.
        check=$(/sqlite3 -bail -readonly /db/boots.sqlite 'PRAGMA integrity_check;')
        test "$check" = ok
        rows=$(/sqlite3 -bail -readonly /db/boots.sqlite 'SELECT id FROM boots ORDER BY rowid;')
        sql=$(printf '%s\n' "$rows" | $bb sha256sum)
        echo "HA-SQL ${sql%% *}"
    fi
    $bb sync
    root=$($bb sha256sum /ledger)
    db=$($bb sha256sum /db/ledger)
    echo "HA-ACK $boot $mac ${root%% *} ${db%% *}"
    if [ "$takeover" = 1 ]; then
        # Give the host a window to kill srv before the nonce report.
        echo "HA-PRE-READY $boot"
        $bb sleep 5
    fi
    if [ -f /writing ]; then
        write_load &
    fi
    if [ -x /srv-backup-freeze ]; then
        # Private host/guest link. No commands or mount paths come from the wire.
        $bb cat >/raw-hook <<'EOF'
#!/bin/busybox sh
echo "$*" >>/log/raw-ops
case $1 in freeze) echo OK ;; thaw) echo THAWED ;; esac
EOF
        $bb chmod 700 /raw-hook
        $bb nc -l -p 7005 -e /bin/busybox sh /boot bad-flush &
        $bb nc -l -p 7006 -e /bin/busybox sh /boot bad-raw &
        $bb nc -ll -p 7000 -e /srv-backup-freeze --ha-v1 alpha @root=/ db=/db &
        $bb nc -l -p 7001 -e /srv-backup-freeze --ha-v1 alpha @root=/ db=/db &
        $bb nc -l -p 7002 -e /bin/busybox sh /boot freeze &
        $bb nc -l -p 7003 -e /bin/busybox sh /boot kill-helper &
        $bb nc -ll -p 7004 -e /bin/busybox sh /boot write-probe log &
        $bb nc -ll -p 7007 -e /bin/busybox sh /boot write-probe db &
        $bb nc -ll -p 7008 -e /bin/busybox sh /boot stream-write &
        $bb nc -ll -p 7009 -e /bin/busybox sh /boot stream-read &
        if [ -x /sqlite3 ]; then
            $bb nc -ll -p 7013 -e /bin/busybox sh /boot write-probe db trace &
        fi
    fi
fi
echo "srv-boot: {\"nonce\":\"$nonce\"}"
