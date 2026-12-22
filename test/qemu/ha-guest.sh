#!/bin/busybox sh
set -eu
bb=/bin/busybox
if [ "${1:-}" = stop ]; then
    echo "HA-STOP $($bb cat /proc/sys/kernel/random/boot_id)"
    # Give the independent SSH start a window inside the running switch.
    $bb sleep 2
    $bb sync
    $bb reboot -f
fi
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
    echo "$boot" >>/ledger
    echo "$boot" >>/db/ledger
    $bb sync
    root=$($bb sha256sum /ledger)
    db=$($bb sha256sum /db/ledger)
    echo "HA-ACK $boot $mac ${root%% *} ${db%% *}"
fi
echo "srv-boot: {\"nonce\":\"$nonce\"}"
