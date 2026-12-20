#!/bin/busybox sh
set -eu
bb=/bin/busybox
load_hash() {
    $bb sha256sum /load | $bb cut -d' ' -f1
}
if [ "${1:-}" = stop ]; then
    # Let the current fsync finish. The writer acknowledges only after it
    # has stopped modifying both the payload and the progress file.
    $bb touch /stop-writer
    $bb timeout 5 /bin/busybox sh -c 'until [ -f /writer-done ]; do /bin/busybox sleep .02; done'
    $bb cat /proc/sys/kernel/random/boot_id > /last-shutdown
    load_hash > /last-load
    if [ -b /dev/vdb ]; then
        $bb cat /last-shutdown > /db/last-shutdown
    fi
    $bb sync
    echo "shutdown-load $($bb cat /last-shutdown) $($bb cat /last-load)"
    $bb reboot -f
fi
$bb mount -t proc proc /proc
if [ -f /last-shutdown ]; then
    echo "last-shutdown $($bb cat /last-shutdown)"
    digest=$(load_hash)
    echo "boot-load $($bb cat /last-shutdown) $digest"
    test -n "$digest" && test "$digest" = "$($bb cat /last-load)" || exit 1
fi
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
    if [ -f /db/last-shutdown ]; then
        echo "boot-db $($bb cat /db/last-shutdown) $($bb cat /proc/sys/kernel/random/boot_id)"
    fi
    proof /db db
fi
# Write the deterministic payload inside the guest, not into the image
# base. Even a warm cold migration must carry these private extents.
if [ ! -f /last-shutdown ]; then
    $bb cat /common /common > /bulk
fi
echo "bulk $($bb sha256sum /bulk | $bb cut -d' ' -f1) $($bb cat /proc/sys/kernel/random/boot_id)"
# A bounded dirty working set. Serve the boot ID and completed write count
# from the guest, so availability probes don't rely on the host's VM state.
boot=$($bb cat /proc/sys/kernel/random/boot_id)
$bb mount -t sysfs sysfs /sys
echo "root-sectors $($bb cat /sys/block/vda/size) $boot"
write_load() {
    n=0
    while [ ! -f /stop-writer ]; do
        n=$((n+1))
        # Truncate, leave holes, and overwrite three separated blocks.
        # Vary the last offset so the logical length shrinks as well.
        : > /load
        for block in 0 32 $((64+n%2)); do
            echo "$boot $n $block" | $bb dd of=/load bs=4K seek=$block conv=notrunc,fsync 2>/dev/null
        done
        echo "$boot $n" > /log/next
        $bb mv /log/next /log/progress
        $bb sleep .25
    done
    $bb touch /writer-done
}
$bb rm -f /stop-writer /writer-done /log/progress
write_load &
$bb httpd -p 8080 -h /log
$bb sync
echo "srv-boot: {\"nonce\":\"$nonce\"}"
