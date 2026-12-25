# Sourced by cluster.sh. Compare stopped guest bytes, never DRBD backing LVs.
ha_disks() (
    instance=/disk/data/instances/$1
    if [ -n "${2:-}" ]; then
        events=$(drbdsetup events2 --now "srv-$2")
        echo "$events" | grep -q '^exists resource .* role:Primary '
    fi
    # HAPlanDisks numbers root first, then all volume IDs in lexical order,
    # including detached volumes. These sizes are unique on the fresh host.
    for spec in root:80 db:16 archive:24; do
        id=${spec%:*}
        expected=$((${spec#*:} << 20))
        case "$id" in
            root) number=0; path=$instance/disk/rootfs.img ;;
            archive) number=1; path=$instance/volumes/archive/data.img ;;
            db) number=2; path=$instance/volumes/db/data.img ;;
        esac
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
