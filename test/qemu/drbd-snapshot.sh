#!/bin/sh
# Executed only inside the disposable quorum guests.
set -eu
node=$1 peer=$2
grep -qw "srv.mode=quorum-$node" /proc/cmdline
grep -qx 9.2.21 /sys/module/drbd/version
if [ "$node" = witness ]; then
    drbdadm up pilot
else
    test "$(cat /sys/block/vda/serial)" = srv-test-pv
    for m in dm_thin_pool dm_snapshot "$(cat /kvm-module)"; do modprobe "$m"; done
    mkdir -p /etc/lvm /run/lock/lvm /usr
    ln -s /sbin /usr/sbin
    echo 'activation { udev_sync=0 udev_rules=0 monitoring=0 }
backup { backup=0 archive=0 }' >/etc/lvm/lvm.conf
    if grep -qw srv.boot=thin /proc/cmdline; then kind=thin; else kind=thick; fi
    if [ -e /load-mib ] && [ "$node" = a ]; then
        test "$(cat /sys/block/vdb/serial)" = srv-test-store
        modprobe ext4
        mkdir /bench
        mount -t ext4 -o discard /dev/vdb /bench
    fi
    if grep -qw srv.cut=live-return /proc/cmdline; then
        lvm vgchange -ay vg
    else
        vgcreate vg /dev/vda
        pool=768M
        if [ -e /delta-gib ]; then pool=$(($(cat /delta-gib)+2))G; fi
        if [ -e /load-mib ] && [ -e /large ]; then pool=106G; fi
        if [ "$kind" = thin ]; then lvcreate --type thin-pool -L "$pool" -c 64K -n pool vg; fi
        set -- 128M 64M 32M
        if [ -e /delta-gib ]; then
            gib=$(cat /delta-gib)
            set -- 128M 64M $((gib*1024+64))M
            # Room for the larger guest image and 512 MiB ACK journal.
            if [ "$gib" -gt 8 ]; then set -- 320M 640M "$3"; fi
        fi
        if [ -e /large ]; then set -- 16G 64G 20G; fi
        if [ -e /load-mib ] && [ -e /large ]; then set -- 8G 84G 8G; fi
        i=0
        for size do
            if [ "$kind" = thin ]; then lvcreate -V "$size" -T vg/pool -n d$i
            else lvcreate -L "$size" -n d$i vg; fi
            i=$((i+1))
        done
        drbdadm create-md pilot </dev/null
    fi
    for op in new-resource new-minor new-peer new-path peer-device-options attach; do drbdadm "$op" pilot; done
    drbdsetup connect pilot 2
fi
snap() {
    if [ "$kind" = thin ]; then opt=-K; else opt=-L${2:-16M}; fi
    if [ "$kind" = thick ] && [ -e /delta-gib ]; then opt=-L128M; fi
    if [ "$kind" = thick ] && [ -e /load-mib ] && [ -e /large ]; then opt=-L3G; fi
    origin=vg/d$1
    if [ "$cmd" = partial ] && [ "$1" = 1 ]; then origin=vg/missing-d1; fi
    lvcreate -y -s -pr "$opt" -n s"$1" "$origin" 3>&-
}
inventory() {
    lvs --noheadings -o lv_name vg 3>&- >/tmp/names
    grep -qx ' *d0 *' /tmp/names
    dmsetup status >/tmp/maps
    grep -q '^vg-d0:' /tmp/maps
}
await() {
    while kill -0 "$vm"; do
        tail -c 4096 /tmp/guest >/tmp/recent
        while read -r line; do
            case "$line" in
                "SNAP-$1"|"SNAP-$1 "*) echo "$line"; return ;;
                SNAP-TIMEOUT*) case "$1" in "THAW ${line#* }") echo "$line"; return ;; esac ;;
            esac
        done </tmp/recent
        sleep .005
    done
    tail -120 /tmp/guest; exit 1
}
echo "READY $node $(cat /proc/sys/kernel/random/boot_id)"
while read -r cmd; do
    case "$cmd" in
        connect|disconnect) drbdsetup "$cmd" pilot "$peer" ;;
        reboot-witness) test "$node" = witness; reboot -f ;;
        isolate) ip link set eth0 down ;;
        heal) ip link set eth0 up ;;
        throttle) for v in 0 1 2; do drbdsetup peer-device-options pilot "$peer" "$v" --c-plan-ahead=0 --resync-rate=2M; done ;;
        dirty) dd if=/dev/urandom of=/dev/drbd0 bs=1M seek=80 count=12 conv=fsync ;;
        hashes) for v in 0 1 2; do sha256sum /dev/drbd$v; done ;;
        status) drbdsetup events2 --now --statistics --color=never pilot ;;
        bootstrap) test "$node" = a; drbdadm primary --force pilot ;;
        blank) # Only new, identically zero-filled sparse test disks, before any guest writes.
            test "$node" = a && { test -e /large || test -e /delta-gib; } || exit 1
            for i in 0 1 2; do drbdadm new-current-uuid --clear-bitmap pilot/$i; done ;;
        primary|secondary) drbdadm "$cmd" pilot ;;
        images) dd if=/root.img of=/dev/drbd0 bs=1M conv=fsync
            echo ARCHIVE | dd of=/dev/drbd2 conv=fsync
            for i in 0 1 2; do cat /sys/block/drbd$i/size; done ;;
        boot|crash-boot) mkfifo /tmp/commands /tmp/output; exec 3<>/tmp/commands; : >/tmp/guest
            config=/direct-$node.json
            sed 's/init=\/init/init=\/init snap.crash=1/' "$config" >/crash.json
            if [ "$cmd" = crash-boot ]; then config=/crash.json; fi
            stty -F /dev/ttyS2 raw 115200
            tee /tmp/guest </tmp/output >/dev/ttyS2 & logger=$!
            /fc --no-api --config-file "$config" <&3 >/tmp/output 2>&1 & vm=$!
            if [ "$cmd" = crash-boot ]; then await PREFIX; else await READY; fi ;;
        accept\ *) echo "$cmd" >&3; await READY ;;
        run\ *) echo "$cmd" >&3 ;;
        load) total=$(cat /load-mib); loaded=0
            while [ "$loaded" -lt "$total" ]; do
                step=$((total-loaded)); if [ "$step" -gt 128 ]; then step=128; fi
                loaded=$((loaded+step)); echo "load $step" >&3; await "LOADED $loaded"
            done ;;
        stats) grep '^cpu ' /proc/stat
            for i in 0 1 2; do cat /sys/block/drbd$i/stat; done
            dmsetup status ;;
        delta-start) . /ha-reserve.sh; reserve_start ;;
        delta-end) reserve_end ;;
        delta-write) dd if=/dev/urandom of=/dev/drbd2 bs=1M seek=4 count=4 conv=fsync ;;
        delta-bulk) dd if=/dev/urandom of=/dev/drbd2 bs=1M seek=64 count=256 conv=fsync ;;
        delta-scatter)
            for mib in 1 513 1025 2051 4096 5120 6145 8191; do
                dd if=/dev/urandom of=/dev/drbd2 bs=4096 seek=$((mib*256)) count=1 conv=fsync
            done ;;
        delta-overwrite)
            for i in $(seq 1 $(cat /delta-gib)); do
                dd if=/dev/urandom of=/dev/drbd2 bs=1M count=1024 seek=$(((i-1)*1024)) conv=fsync
            done ;;
        delta-discard) blkdiscard -o 5242880 -l 1048576 /dev/drbd2 ;;
        delta-tail) dd if=/dev/urandom of=/dev/drbd2 bs=4096 seek=$(($(cat /sys/block/drbd2/size)/8-1)) count=1 conv=fsync ;;
        delta-save\ *)
            if [ "$kind" = thin ]; then
                minor=$(dmsetup info -c --noheadings -o minor vg-pool_tmeta | tr -d ' ')
                export META_STAT=/sys/block/dm-$minor/stat
            fi
            CASE=${cmd#* } KIND=$kind /vmrunner.test -test.run '^TestQEMUHAThinDelta$' -test.v 3>&-
            if [ "$cmd" = 'delta-save tail' ]; then
                # Only mutate a detached clone, never a DRBD backing device.
                lvcreate -y -K -s -prw -n meta vg/s2 3>&-
                sectors=$(cat /sys/block/drbd2/size)
                dd if=/dev/urandom of=/dev/vg/meta bs=4096 seek=$((sectors/8)) count=1 conv=fsync
                cmp -n "$((sectors*512))" /dev/vg/s2 /dev/vg/meta
                lvchange -an vg/meta 3>&-
                CASE=metadata /vmrunner.test -test.run '^TestQEMUHAThinDelta$' -test.v 3>&-
                lvchange -ay -K vg/meta 3>&-
                lvextend -L +4M vg/meta 3>&-
                lvcreate -y -K -s -pr -n padded vg/meta 3>&-
                dd if=/dev/urandom of=/dev/vg/meta bs=4096 seek=8192 count=1 conv=fsync
                cmp -n "$((sectors*512))" /dev/vg/padded /dev/vg/meta
                CASE=padding /vmrunner.test -test.run '^TestQEMUHAThinDelta$' -test.v 3>&-
                lvremove -fy vg/padded 3>&-
                lvremove -fy vg/meta 3>&-
            fi ;;
        delta-rotate)
            for i in 0 1 2; do
                lvchange -an vg/s$i 3>&-
                lvm lvrename vg s$i p$i 3>&-
            done ;;
        delta-drop) lvremove -fy vg/p0 vg/p1 vg/p2 3>&- ;;
        delta-restore)
            echo stop | /fc --no-api --config-file /restore-a.json >/tmp/restored 2>&1 || { tail /tmp/restored; exit 1; }
            grep '^SNAP-READY ' /tmp/restored || { tail /tmp/restored; exit 1; }
            rm /bench/copy0 /bench/copy1 ;;
        save\ *) /snap-store $cmd 3>&- ;;
        recover-store) /snap-store restore 3>&-
            echo stop | /fc --no-api --config-file /restore-a.json >/tmp/restored 2>&1 || { tail /tmp/restored; exit 1; }
            grep '^SNAP-READY ' /tmp/restored || { tail /tmp/restored; exit 1; }
            rm /bench/copy0 /bench/copy1 /bench/copy2 ;;
        freeze\ *) echo "$cmd" >&3; await "FROZEN ${cmd#* }" ;;
        thaw\ *) echo "$cmd" >&3; await "THAW ${cmd#* }" ;;
        timeout\ *) await "TIMEOUT ${cmd#* }" ;;
        crash) kill -9 "$vm"; wait "$vm" || :; wait "$logger"; exec 3>&-; rm /tmp/commands /tmp/output ;;
        stop) echo stop >&3; wait "$vm"; wait "$logger"; exec 3>&-; rm /tmp/commands /tmp/output ;;
        take|partial) rm -f /tmp/copied
            for i in 0 1 2; do
                if ! snap "$i" >/tmp/create 2>&1; then
                    cat /tmp/create
                    test "$cmd:$i" = partial:1
                    grep -q missing-d1 /tmp/create
                    echo FAILED-CREATE-1; break
                fi
            done ;;
        interrupt\ *)
            # Kill a capture worker at a known durable boundary, not lvcreate itself.
            ( for i in 0 1 2; do
                if [ "$i" = "${cmd#* }" ]; then break; fi
                snap "$i"
            done; touch /tmp/cut; exec sleep 60 ) & worker=$!
            until test -e /tmp/cut; do kill -0 "$worker"; sleep .01; done
            kill -9 "$worker"; wait "$worker" || :; rm /tmp/cut ;;
        clean) inventory
            for i in 0 1 2; do
                if grep -qx " *s$i *" /tmp/names; then lvremove -fy vg/s$i 3>&-; fi
            done ;;
        busy) exec 4</dev/vg/s1
            if lvremove -fy vg/s1 3>&- 4>&-; then exit 1; fi ;;
        release) exec 4<&- ;;
        read-error) dmsetup create broken --readonly --table '0 8 linear /dev/vg/s1 0
8 8 error'
            minor=$(dmsetup info -c --noheadings -o minor broken | tr -d ' ')
            test "$(cat /sys/block/dm-$minor/dm/name)" = broken
            broken=/dev/dm-$minor ;;
        pressure) if [ "$kind" = thin ]; then
                # Initial DRBD sync allocates more chunks on the peer. Exceed the
                # actual free space by 16 MiB, less than the recovery extension.
                count=$(dmsetup status vg-pool-tpool | awk '{split($6,c,"/"); print int((c[2]-c[1])/16)+16}')
                lvcreate -V 800M -T vg/pool -n fill 3>&-
                dd if=/dev/zero of=/dev/vg/fill bs=1M count="$count" oflag=direct conv=fsync >/tmp/fill 2>&1 & filler=$!
            else snap 0 4M; fi ;;
        pool) dmsetup status vg-pool-tpool ;;
        extend) lvextend -L +128M vg/pool 3>&-; wait "$filler" || { cat /tmp/fill; exit 1; }; lvremove -fy vg/fill 3>&- ;;
        health) dmsetup status; lvs -o lv_name,lv_attr,data_percent vg 3>&- ;;
        drop) lvremove -fy vg/s0 vg/s1 vg/s2 3>&- ;;
        copy\ *) set -- ${cmd#* }; i=0; test "$#" = 3
            for sectors do
                device=/dev/vg/s$i
                if [ "$i" = 1 ] && [ -n "${broken:-}" ]; then device=$broken; fi
                test "$((sectors%8))" = 0
                if ! dd if="$device" bs=4096 count="$((sectors/8))" >/tmp/copy$i 2>/tmp/read; then
                    test "$i" = 1 && test "$device" = "$broken" || exit 1
                    grep 'Input/output error' /tmp/read
                    test "$(stat -c %s /tmp/copy1)" = 4096
                    dmsetup remove broken; unset broken; rm /tmp/copy?
                    echo FAILED-READ-1; break
                fi
                test "$(stat -c %s /tmp/copy$i)" = "$((sectors*512))"
                expected=$(head -c "$((sectors*512))" /dev/vg/s$i | sha256sum)
                echo "${expected%% *}  /tmp/copy$i" | sha256sum -c -
                i=$((i+1))
            done
            if [ "$i" = 3 ]; then head -c 8 /tmp/copy2 | grep -x ARCHIVE; touch /tmp/copied; fi ;;
        unpublished) test ! -e /tmp/copied; test ! -e /tmp/copy2 ;;
        restore) test -e /tmp/copied
            echo stop | /fc --no-api --config-file /restore-$node.json >/tmp/restored 2>&1 || { tail /tmp/restored; exit 1; }
            grep '^SNAP-READY ' /tmp/restored || { tail /tmp/restored; exit 1; }
            rm /tmp/copy? /tmp/copied ;;
        finish) exit 0 ;;
        *) exit 1 ;;
    esac
    case "$cmd" in
        crash|stop) printf 'SNAP-END' >/dev/ttyS2 ;;
        clean|drop) inventory
            if grep -Ex ' *s[012] *' /tmp/names || grep -E '^(vg-s[012](-cow)?|broken):' /tmp/maps; then exit 1; fi ;;
    esac
    echo "DONE $cmd"
done
