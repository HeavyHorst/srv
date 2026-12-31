# HAPlanDisks numbers root first, then volume IDs in lexical order.
ha_disk_spec() {
    case "$1" in
        0) id=root; mib=80 ;;
        1) id=archive; mib=24 ;;
        2) id=db; mib=16 ;;
        *) exit 1 ;;
    esac
}

# Hash the immutable source just before each lvremove, after the runner
# releases its pins. Do not include the backing LV's DRBD metadata or padding.
ha_hash_cut() {
    test ! -e /run/lvremove
    : >/run/cut-hashes
    cat >/run/lvremove <<'EOF'
#!/bin/sh
set -eu
case "$*" in
    *lv_active_locally=0*) ;; # Previous inactive reference, not the new cut.
    *lv_name=srv-backup-*)
        lv=${3#*lv_name=}
        lv=${lv%% *}
        . /ha-disks.sh
        ha_disk_spec "${lv##*-}"
        dd if="/dev/vg/$lv" iflag=direct of=/disk/cut.img bs=1M count="$mib"
        size=$(stat -c %s /disk/cut.img)
        test "$size" = "$((mib << 20))"
        digest=$(sha256sum /disk/cut.img)
        rm /disk/cut.img
        echo "HA-DISK $id $size ${digest%% *}" >>/run/cut-hashes ;;
esac
exec /sbin/lvremove "$@"
EOF
    chmod 700 /run/lvremove
}

# Sourced by cluster.sh. Compare stopped guest bytes, never DRBD backing LVs.
ha_disks() (
    instance=/disk/data/instances/$1
    if [ -n "${2:-}" ]; then
        events=$(drbdsetup events2 --now "srv-$2")
        echo "$events" | grep -q '^exists resource .* role:Primary '
    fi
    for number in 0 1 2; do
        ha_disk_spec "$number"
        expected=$((mib << 20))
        path=$instance/volumes/$id/data.img
        if [ "$id" = root ]; then path=$instance/disk/rootfs.img; fi
        if [ -n "${2:-}" ]; then
            minor=$(echo "$events" | awk -v volume="volume:$number" '
                /^exists device / && index($0, " " volume " ") {
                    for (i=1; i<=NF; i++) if ($i ~ /^minor:/) print substr($i,7)
                }')
            path=/dev/drbd$minor
        elif [ ! -f "$path" ]; then
            origin_lv "$expected"
            path=/dev/vg/$lv
        fi
        if [ -b "$path" ]; then
            size=$(blockdev --getsize64 "$path")
        else
            size=$(stat -c %s "$path")
        fi
        test "$size" = "$expected"
        digest=$(sha256sum "$path")
        echo "HA-DISK $id $size ${digest%% *}"
    done
)
