#!/bin/busybox sh
set -eu
bb=/bin/busybox
$bb mount -t proc proc /proc
$bb mount /dev/vdb /data
case "$($bb cat /proc/cmdline)" in
    *write_marker*)
        marker=$($bb cat /proc/sys/kernel/random/uuid)
        echo "$marker" >/root-marker
        echo "$marker" >/data/volume-marker
        $bb sync
        echo "GUEST-WROTE $marker" ;;
    *)
        echo "GUEST-READ $($bb cat /root-marker) $($bb cat /data/volume-marker)" ;;
esac
$bb umount /data
$bb mount -o remount,ro /dev/vda /
# Firecracker exits on the keyboard-controller reset, whereas halt can
# leave the VMM alive on a kernel without ACPI power-off support.
$bb reboot -f
