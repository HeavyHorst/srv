#!/bin/sh
# Runs on a disposable outer host. HTTP samples and launch stamps share
# /proc/uptime; no clocks from different kernels are subtracted.
set -eu
probe() {
    ip route get "$ip" | grep -q 'dev tap' && wget -T 1 -qO- "http://$ip:8080/progress"
}
case $1 in
    bench-clock)
        read -r now _ </proc/uptime
        echo BENCH-CLOCK "$now" ;;
    bench-watch)
        ip=$2
        echo "$ip" >/run/bench-ip
        echo "$3 $4" >/run/bench-shape
        timeout 15 sh -ec 'until wget -T 1 -qO- "http://$1:8080/progress"; do sleep .1; done' sh "$ip"
        (
            while [ ! -e /run/bench-done ]; do
                reply=$(probe 2>/dev/null || :)
                read -r now _ </proc/uptime
                echo "$now ${reply:--}"
                sleep .1
            done
        ) </dev/null >/run/bench-http 2>&1 &
        timeout 10 sh -ec 'until grep -q " 0$" /run/bench-http; do sleep .1; done'
        # Snapshot only the new target, immediately before the real jailer.
        # Its first ext4 mount would otherwise destroy the stopped cut.
        mv /jailer /real-jailer
        cat >/jailer <<'EOF'
#!/bin/sh
set -eu
cut -d' ' -f1 /proc/uptime >/run/bench-snapshot
sh /ha-bench.sh bench-snapshot >>/run/bench-capture 2>&1
cut -d' ' -f1 /proc/uptime >/run/bench-launch
exec /real-jailer "$@"
EOF
        chmod 755 /jailer ;;
    bench-snapshot)
        read -r direction db </run/bench-shape
        # Only two originals and two replicas exist. Select by size, not by
        # srv's disk IDs, order, manifests or hashes. Internal DRBD metadata
        # adds 16 MiB + size/1024 rounded up to a VG extent.
        lvs --noheadings --units b --nosuffix -o lv_name,lv_size,origin vg >/run/bench-lvs
        for mib in 80 "$db"; do
            size=$((mib*1048576))
            local_lv=$(awk -v n="$size" '$1 ~ /^srv-/ && NF == 2 && $2 == n {print $1}' /run/bench-lvs)
            replica=$(awk -v n="$size" '$1 ~ /^srv-/ && NF == 2 && $2 > n+16777216 && $2 < n+33554432 {print $1}' /run/bench-lvs)
            test -b "/dev/vg/$local_lv" && test -b "/dev/vg/$replica" || exit 1
            src=$local_lv dst=$replica
            if [ "$direction" = disable ]; then src=$replica dst=$local_lv; fi
            lvcreate -y -s -kn -pr -n "cut$mib" "vg/$dst"
            echo "$size $src cut$mib" >>/run/bench-pairs
        done ;;
    bench-compare)
        test "$(wc -l </run/bench-pairs)" = 2
        while read -r size src cut; do
            # The original is fenced (enable) or retired and down (disable).
            # Never read a live DRBD backing device, nor compare its metadata.
            /sbin/cmp -n "$size" "/dev/vg/$src" "/dev/vg/$cut"
            echo BENCH-COMPARE "$src" "$cut" "$size" equal
            lvremove -fy "vg/$cut"
        done </run/bench-pairs ;;
    bench-write)
        read -r ip </run/bench-ip
        if [ "$2" = overload ]; then
            : >/run/bench-freezes
            # Timestamp receipt, not the later report or the close of the socket.
            (echo overload | nc "$ip" 7010 | {
                read -r ack
                read -r now _ </proc/uptime
                echo "$ack $now"
            }) </dev/null >/run/bench-ack 2>&1 &
            # Force at least one complete sweep before the measured round.
            timeout 180 sh -ec 'until read -r t boot n </run/latest && [ "${n:-0}" -ge 64 ]; do
                sleep .1; tail -1 /run/bench-http >/run/latest
            done' 2>/dev/null
        else
            echo "$2" | timeout 180 nc "$ip" 7010 >/run/bench-ack
            grep -qx "ACK [^ ]* $(($2/4))" /run/bench-ack
            timeout 10 sh -ec 'until grep -q " $1$" /run/bench-http; do sleep .1; done' sh "$(($2/4))"
        fi ;;
    bench-report)
        read -r ip </run/bench-ip
        if [ "$2" = abort ]; then
            timeout 15 nc "$ip" 7011 </dev/null
            launch=- snapshot=-
        else
            read -r snapshot </run/bench-snapshot
            read -r launch </run/bench-launch
            timeout 15 sh -ec 'until awk -v t="$1" '\''$1 > t && NF == 3 {ok=1} END {exit !ok}'\'' /run/bench-http; do sleep .1; done' sh "$launch"
        fi
        sleep .4
        touch /run/bench-done
        echo BENCH-LAUNCH "$snapshot" "$launch"
        if [ -e /run/bench-ack ]; then
            read -r marker boot n stamp </run/bench-ack
            test "$marker" = ACK
            echo BENCH-DRAIN "$boot" "$n" "${stamp:--}"
        fi
        if [ -f /run/bench-freezes ]; then cat /run/bench-freezes; fi
        # Yield between batches so a long serial dump cannot starve RCU.
        # Sampling has already stopped; preserve every timestamp and reply.
        awk '{print "BENCH-HTTP " $0} NR % 128 == 0 {fflush(); system("sleep .02")}' /run/bench-http
        echo BENCH-END ;;
    bench-payload)
        read -r ip </run/bench-ip
        timeout 180 nc "$ip" 7012 </dev/null ;;
    bench-stats)
        read -r now _ </proc/uptime
        read -r tx </sys/class/net/eth0/statistics/tx_bytes
        read -r rx </sys/class/net/eth0/statistics/rx_bytes
        read -r _ _ r1 _ _ _ w1 _ </sys/block/vda/stat
        read -r _ _ r2 _ _ _ w2 _ </sys/block/vdb/stat
        # Thin-pool status reports used data chunks, table their sector size.
        used=$(dmsetup status vg-pool-tpool | awk '$3 == "thin-pool" {split($6,a,"/"); print a[1]}')
        chunk=$(dmsetup table vg-pool-tpool | awk '$3 == "thin-pool" {print $6}')
        test -n "$used" && test -n "$chunk" || exit 1
        echo BENCH-STATS "$now" "$tx" "$rx" "$(((r1+r2)*512))" "$(((w1+w2)*512))" "$((used*chunk*512))" ;;
esac
