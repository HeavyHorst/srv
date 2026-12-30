#!/bin/busybox sh
# Inittab wrapper around the normal HA fixture. Only the data VM serves HTTP.
set -eu
bb=/bin/busybox
progress() {
    echo "$boot $n" >/log/next
    $bb mv /log/next /log/progress
}
case ${1:-} in
    stop)
        if [ -f /bench-writing ]; then
            $bb touch /bench-stop
            $bb timeout 5 /bin/busybox sh -ec 'while [ -f /bench-writing ]; do /bin/busybox sleep .02; done'
        fi
        exec $bb sh /boot stop ;;
    write)
        read -r load
        read -r boot n </log/progress
        test "$n" = 0
        $bb touch /bench-writing
        while [ ! -e /bench-stop ]; do
            # A unique generation in every 4 MiB block, including after wrap.
            { printf '%016d' "$((n+1))"; $bb cat /patterns; } |
                $bb dd of=/db/load bs=1M iflag=fullblock seek=$((n%64*4)) count=4 conv=notrunc,fsync 2>/dev/null
            n=$((n+1))
            for file in /seq /db/seq; do
                echo "$n" | $bb dd of="$file" oflag=append conv=notrunc,fsync 2>/dev/null
            done
            progress
            if [ "$load" != overload ] && [ "$((n*4))" = "$load" ]; then break; fi
        done
        $bb sync
        echo "ACK $boot $n"
        $bb rm /bench-writing ;;
    drain)
        $bb touch /bench-stop
        while [ -f /bench-writing ]; do $bb sleep .02; done
        $bb cat /log/progress ;;
    payload)
        read -r boot n </log/progress
        digest=$($bb sha256sum /db/load)
        echo "BENCH-PAYLOAD $boot $n $($bb stat -c %s /db/load) ${digest%% *}" ;;
    '')
        $bb sh /boot
        [ -b /dev/vdb ] || exit 0
        boot=$($bb cat /proc/sys/kernel/random/boot_id)
        if [ "$($bb wc -l </ledger)" = 1 ]; then $bb touch /seq /db/seq /db/load; fi
        $bb cmp /seq /db/seq
        n=$($bb awk '$1 != NR || NF != 1 {exit 1} END {print NR}' /seq)
        progress
        $bb nc -l -p 7010 -e /bin/busybox sh /bench write &
        $bb nc -l -p 7011 -e /bin/busybox sh /bench drain &
        $bb nc -l -p 7012 -e /bin/busybox sh /bench payload &
        $bb httpd -p 8080 -h /log
        $bb sync ;;
esac
