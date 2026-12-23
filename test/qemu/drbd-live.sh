#!/bin/sh
# Sourced environment and disposable block devices from drbd-quorum.sh.
set -eu
node=$1 peer=$2
grep -qw "srv.mode=quorum-$node" /proc/cmdline
grep -qx '9.2.21' /sys/module/drbd/version
if [ "$node" != witness ]; then
    modprobe "$(cat /kvm-module)"
    test "$(cat /sys/block/vda/serial)" = srv-test-root
    test "$(cat /sys/block/vdb/serial)" = srv-test-data
    if ! grep -qw srv.cut=live-return /proc/cmdline; then drbdadm create-md pilot </dev/null; fi
fi
attach() {
    for op in new-resource new-minor new-peer new-path peer-device-options attach; do drbdadm "$op" pilot; done
    # Keep even the small delta observable. Only throttle the returning target.
    for v in 0 1; do drbdsetup peer-device-options pilot "$peer" "$v" --c-plan-ahead=0 --resync-rate=4M; done
}
if grep -qw srv.cut=live-return /proc/cmdline && [ "$node" != witness ]; then attach; else drbdadm up pilot; fi
echo "READY $node $(cat /proc/sys/kernel/random/boot_id)"
while read -r cmd; do
    case "$cmd" in
        bootstrap)
            test "$node" = a && grep -qw srv.cut=live /proc/cmdline || exit 1
            drbdadm primary --force pilot ;;
        images)
            dd if=/root.img of=/dev/drbd0 bs=1M conv=fsync
            dd if=/data.img of=/dev/drbd1 bs=1M conv=fsync ;;
        primary|secondary|down) drbdadm "$cmd" pilot ;;
        reboot-witness) test "$node" = witness; reboot -f ;;
        first-write) dd if=/dev/urandom of=/dev/drbd0 bs=4096 seek=20480 count=1 conv=fsync ;;
        overlap)
            for dev in /dev/drbd0 /dev/drbd1; do
                # Scratch region outside both filesystems, dirtied by the guest.
                blkdiscard -o 83886080 -l 1048576 "$dev"
                dd if=/dev/urandom of="$dev" bs=1M seek=80 count=1 conv=fsync
            done ;;
        hashes) for dev in /dev/drbd0 /dev/drbd1; do sha256sum "$dev"; done ;;
        attach) attach ;;
        connect|disconnect) drbdsetup "$cmd" pilot "$peer" ;;
        witness-on) drbdsetup connect pilot 2 ;;
        witness-off) drbdsetup disconnect pilot 2 ;;
        status) drbdsetup events2 --now --statistics pilot >/tmp/status; cat /tmp/status ;;
        config) drbdsetup show --show-defaults pilot ;;
        gi) for v in 0 1; do echo "GI $v $(drbdsetup get-gi pilot "$peer" "$v")"; done ;;
        trace) dmesg -c >/dev/null; drbdsetup events2 pilot >/tmp/events & watcher=$!
            until grep -q '^exists -' /tmp/events; do kill -0 "$watcher"; sleep .02; done ;;
        end-trace) kill "$watcher"; wait "$watcher" || :; cat /tmp/events
            dmesg | grep -E 'uuid_compare|handshake|SyncSource|SyncTarget|split.brain' ;;
        stats) cat /sys/class/net/eth0/statistics/tx_bytes /sys/block/vda/stat /sys/block/vdb/stat ;;
        boot)
            test "$(drbdadm role pilot)" = Primary
            rm -f /tmp/commands; : >/tmp/guest
            mkfifo /tmp/commands
            exec 3<>/tmp/commands
            /fc --no-api --config-file /live.json <&3 >/tmp/guest 2>&1 & vm=$!
            until grep -q '^LIVE-READY' /tmp/guest; do kill -0 "$vm" || { tail /tmp/guest; exit 1; }; sleep .05; done
            cat /tmp/guest ;;
        dirty\ *) echo "$cmd" >&3
            until grep -q "^LIVE-DIRTY ${cmd#* }" /tmp/guest; do kill -0 "$vm"; sleep .05; done ;;
        run) echo run >&3
            until grep -q '^LIVE-ACK .* ' /tmp/guest; do kill -0 "$vm"; sleep .01; done ;;
        ack) kill -0 "$vm"; echo "PID $vm"; sed '$d' /tmp/guest | grep '^LIVE-ACK' | tail -1 ;;
        report) grep -E '^LIVE-(ACK|BOOT)' /tmp/guest ;;
        prefix) sed '$d' /tmp/guest | grep '^LIVE-ACK' ;;
        stop) echo stop >&3; wait "$vm"; exec 3>&-; grep '^LIVE-STOP' /tmp/guest ;;
        finish) exit 0 ;;
        *) exit 1 ;;
    esac
    echo "DONE $cmd"
done
