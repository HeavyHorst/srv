#!/bin/busybox sh
set -eu
bb=/bin/busybox
if [ "${1:-}" = offsite-delta ]; then
    # This connection is opened only after the first capture has committed.
    for dir in / /log /thin; do $bb cp /attempt "$dir/offsite-delta"; done
    $bb sync
    exec /freeze /db /thin /log /
fi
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
dirs='/ /db /log'
if $bb grep -qw templateclone /proc/cmdline; then
    dirs=/
    [ -f /etc/machine-id ] && [ ! -s /etc/machine-id ] || exit 1
    [ ! -e /etc/ssh/ssh_host_ed25519_key ]
    echo "template-source $nonce $($bb cat /flush)"
elif $bb grep -qw rootdisk /proc/cmdline; then
    dirs=/
    if $bb grep -qw templatesource /proc/cmdline; then
        $bb mkdir -p /etc/ssh
        echo "$nonce" >/etc/machine-id
        echo fixture >/etc/ssh/ssh_host_ed25519_key
    fi
    if $bb grep -qw seed /proc/cmdline; then
        $bb dd if=/dev/urandom of=/proof bs=1M count=4
    else
        # The original image was 32 MiB. Check ext4, not just vda capacity.
        set -- $($bb stat -f -c '%b %S' /)
        [ "$(( $1 * $2 ))" -gt 50331648 ]
    fi
    # ext4 superblock (1024) + s_uuid (0x68).
    uuid=$($bb hexdump -s 1128 -n 16 -e '16/1 "%02x"' /dev/vda)
    echo "root-proof $nonce $uuid $($bb sha256sum /proof)"
elif $bb grep -qw mixed /proc/cmdline; then
    $bb mount -t sysfs sysfs /sys
    $bb mount -t xfs /dev/vdb /db
    $bb mount -t ext4 /dev/vdd /raw
    $bb mount -t ext4 /dev/vde /thin
    dirs="$dirs /raw /thin"
    # Grow changes the block capacity, not the guest filesystem.
    if $bb grep -qw seed /proc/cmdline; then
        [ "$($bb cat /sys/block/vdb/size)" = 655360 ]
    else
        [ "$($bb cat /sys/block/vdb/size)" = 786432 ]
    fi
    if $bb grep -qw lvdelta /proc/cmdline; then
        $bb dd if=/dev/urandom of=/db/thick-change bs=1M count=2
        $bb dd if=/dev/urandom of=/thin/thin-change bs=1M count=1
        [ "$($bb stat -c %s /db/thick-change)" = 2097152 ]
        [ "$($bb stat -c %s /thin/thin-change)" = 1048576 ]
        echo "mixed-lv-delta $nonce"
    fi
else
    $bb mount /dev/vdb /db
fi
if [ "$dirs" != / ]; then $bb mount /dev/vdc /log; fi
for dir in $dirs; do
    case " $($bb cat /proc/cmdline) " in
        *' seed '*) echo "$dir-before" >"$dir/value"; echo stale >"$dir/deleted" ;;
        *' update '*)
            [ "$($bb cat "$dir/value")" = "$dir-before" ]
            echo "$dir-after" >"$dir/value"; echo created >"$dir/added"; $bb rm "$dir/deleted" ;;
        *' overwrite-blocks '*)
            case "$dir" in /raw|/thin) echo overwritten >"$dir/value" ;; esac ;;
        *' mutate '*) echo overwritten >"$dir/value" ;;
        *)
            [ "$($bb cat "$dir/value")" = "$dir-after" ]
            [ "$($bb cat "$dir/added")" = created ]
            [ ! -e "$dir/deleted" ] ;;
    esac
    if $bb grep -qw livecapture /proc/cmdline; then echo "$nonce" >"$dir/capture"; fi
    if $bb grep -qw livecheck /proc/cmdline; then echo "capture $nonce $dir $($bb cat "$dir/capture")"; fi
done
$bb sync
if $bb grep -qw mixed /proc/cmdline && $bb grep -qw update /proc/cmdline; then
    $bb nc -l -p 7000 -e /freeze /db /thin /log / &
    $bb nc -l -p 7001 -e /freeze /db /thin /log / &
    $bb nc -l -p 7002 -e /bin/busybox sh /boot offsite-delta &
fi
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
