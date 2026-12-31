# Only on the disposable SSH restore cluster, while the store withholds a PUT.
ha_stream_exhaust() (
    test "$transport" = ssh
    intent=/disk/data/jailer/.ha-v1/$1/backup-v1.json
    grep -q '"Phase":"streaming"' "$intent"
    # Let the fault outrun the periodic capacity check. Firecracker and DRBD
    # keep running. Only the runner's monitor is delayed.
    kill -STOP "$runner"
    trap 'kill -CONT "$runner"' EXIT
    case $(cat /sys/block/vdb/serial) in
        srv-test-pv-b)
            # One MiB more than the remaining pool, then unblock queued I/O.
            count=$(dmsetup status vg-pool-tpool | awk '{split($6,c,"/"); print int((c[2]-c[1])/16)+1}')
            lvcreate -y -V "${count}M" -T vg/pool -n pressure
            dd if=/dev/zero of=/dev/vg/pressure bs=1M count="$count" oflag=direct conv=fsync & fill=$!
            timeout 12 sh -ec 'until dmsetup status vg-pool-tpool | grep -w out_of_data_space; do sleep .05; done'
            kill -CONT "$runner"
            timeout 10 sh -ec 'while grep -qs "\"Phase\":\"streaming\"" "$1"; do sleep .05; done' sh "$intent"
            lvextend -L +64M vg/pool
            wait "$fill"
            lvremove -fy vg/pressure ;;
        srv-test-pv-a)
            # srv reserves a full rewrite. Shorten only the temporary COW
            # mapping of the detached archive to its two metadata chunks.
            snap=$(lvs --noheadings -o lv_name,origin vg | awk -v origin="srv-ha-$1-1" '$2==origin && $1~/^srv-backup-/ {print $1}')
            test -b "/dev/vg/$snap"
            name=vg-$(echo "$snap" | sed 's/-/--/g')
            table=$(dmsetup table "$name-cow" | awk '$1==0 && $3=="linear" {print 0,256,$3,$4,$5}')
            test -n "$table"
            dmsetup reload "$name-cow" --table "$table"
            dmsetup resume "$name-cow"
            minor=$(drbdsetup events2 --now "srv-$1" | awk '/^exists device .* volume:1 / {for(i=1;i<=NF;i++) if($i~/^minor:/) print substr($i,7)}')
            test -b "/dev/drbd$minor"
            dd if="/dev/drbd$minor" of=/run/archive-block bs=64K count=1 iflag=direct
            dd if=/run/archive-block of="/dev/drbd$minor" bs=64K count=1 oflag=direct conv=fsync
            dmsetup status "$name" | grep -E ' (Invalid|Overflow)'
            kill -CONT "$runner"
            # An invalid LV must stay fenced until operator intervention.
            timeout 10 sh -ec 'until grep -q "\"Phase\":\"cleanup_pending\"" "$1"; do sleep .05; done' sh "$intent"
            test -n "$(find /var/lib/srv-block -name 'ha-capture-*.json')"
            timeout 5 sh -ec 'until [ "$(dmsetup info -c --noheadings -o open "$1" | tr -d " ")" = 0 ]; do sleep .05; done' sh "$name"
            lvremove -fy "vg/$snap" ;;
        *) exit 1 ;;
    esac
)
