#!/bin/busybox sh
set -eu
bb=/bin/busybox
if [ "${1:-}" = stop ]; then
    echo stopping
    if $bb grep -qw slow /proc/cmdline; then $bb sleep 20; fi
    if $bb grep -qw shortfallback /proc/cmdline; then $bb sleep 6; fi
    if $bb grep -qw fallback /proc/cmdline; then $bb sleep 50; fi
    $bb cp /attempt /flush
    $bb sync
    echo flushed
    $bb reboot -f
fi
$bb mount -t proc proc /proc
$bb ip route add 169.254.169.254/32 dev eth0
nonce=$($bb wget -qO- http://169.254.169.254/srv/boot_nonce)
echo "$nonce" >/attempt
$bb mount /dev/vdb /db
$bb mount /dev/vdc /log
for dir in / /db /log; do
    case " $($bb cat /proc/cmdline) " in
        *' seed '*) echo "$dir-before" >"$dir/value"; echo stale >"$dir/deleted" ;;
        *' update '*) echo "$dir-after" >"$dir/value"; echo created >"$dir/added"; $bb rm "$dir/deleted" ;;
        *' mutate '*) echo overwritten >"$dir/value" ;;
        *)
            [ "$($bb cat "$dir/value")" = "$dir-after" ]
            [ "$($bb cat "$dir/added")" = created ]
            [ ! -e "$dir/deleted" ] ;;
    esac
done
$bb sync
echo "kernel=$($bb uname -r) generation=$($bb cat /usr/lib/modules/generation.ko)"
if $bb grep -qw failboot /proc/cmdline; then
    echo "srv-boot: {\"nonce\":\"$nonce\",\"error\":\"fixture failure\"}"
    exit 0
fi
echo "srv-boot: {\"nonce\":\"$nonce\"}"
if $bb grep -qw orderly /proc/cmdline; then
    $bb sleep 3
    $bb reboot -f
fi
