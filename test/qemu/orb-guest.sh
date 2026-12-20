#!/bin/busybox sh
set -eu
bb=/bin/busybox
if [ "${1:-}" = stop ]; then
    if $bb grep -qw fallback /proc/cmdline; then $bb sleep 15; fi
    if $bb grep -qw late /proc/cmdline; then $bb sleep 50; fi
    $bb cat /proc/sys/kernel/random/boot_id >/flushed
    $bb sync
    $bb reboot -f
fi
$bb mount -t proc proc /proc
$bb mount -t tmpfs tmpfs /run
export LD_LIBRARY_PATH=/lib PYTHONHOME=/usr
/usr/bin/python3 -BS /agent.py --initialize
if $bb grep -qw shared /proc/cmdline; then
    echo "$($bb cat /proc/sys/kernel/random/boot_id)" >/proof
fi
if $bb grep -qw seed /proc/cmdline; then
    $bb dd if=/dev/urandom of=/proof bs=1M count=8
    # Keep anonymous guest pages resident while Firecracker writes its RAM image.
    $bb dd if=/dev/zero of=/run/resident bs=1M count=96
fi
if [ -f /flushed ]; then echo "flushed $($bb cat /flushed)"; fi
echo "orb-proof $($bb sha256sum /proof | $bb cut -d' ' -f1) $($bb cat /proc/sys/kernel/random/boot_id)"
# Start the real readiness and filesystem-freeze endpoint after the write.
/usr/bin/python3 -BS /agent.py &
