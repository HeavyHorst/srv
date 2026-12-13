#!/bin/busybox sh
set -eu
bb=/bin/busybox
if [ "${1:-}" = stop ]; then
    $bb sync
    $bb reboot -f
fi
$bb mount -t proc proc /proc
$bb ip route add 169.254.169.254/32 dev eth0
nonce=$($bb wget -qO- http://169.254.169.254/srv/boot_nonce)
proof() {
    if [ ! -f "$1/proof" ]; then
        $bb dd if=/dev/urandom of="$1/proof" bs=1M count=2
    fi
    echo "proof-$2 $($bb sha256sum "$1/proof" | $bb cut -d' ' -f1) $($bb cat /proc/sys/kernel/random/boot_id)"
}
proof / root
if [ -b /dev/vdb ]; then
    $bb mount /dev/vdb /db
    proof /db db
fi
$bb sync
echo "srv-boot: {\"nonce\":\"$nonce\"}"
