#!/bin/busybox sh
set -eu
bb=/bin/busybox
if [ "${1:-}" = stop ]; then
    echo "HA-STOP $($bb cat /proc/sys/kernel/random/boot_id)"
    if [ -f /writing ]; then
        $bb touch /stop-writer
        $bb timeout 5 /bin/busybox sh -c 'until [ -f /writer-done ]; do /bin/busybox sleep .02; done'
        $bb rm /writing /stop-writer /writer-done
    fi
    $bb rm -f /unclean
    # Give the independent SSH start a window inside the running switch.
    $bb sleep 2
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
        $bb sleep 2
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
fi
echo "srv-boot: {\"nonce\":\"$nonce\"}"
