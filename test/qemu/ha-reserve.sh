# Sourced inside disposable Thin guests only. Report sampled minima, not
# a guarantee that shorter dips between polls cannot occur.
reserve_start() {
    touch /run/poll-pool
    (while [ -e /run/poll-pool ]; do
        dmsetup status --noflush vg-pool-tpool
        sleep .1
    done) </dev/null >/run/pool-samples 3>&- &
    sampler=$!
}
reserve_end() {
    rm /run/poll-pool
    wait "$sampler"
    awk '$3 == "thin-pool" {
        split($5,m,"/"); split($6,d,"/")
        if (NR == 1 || m[2]-m[1] < meta) meta=m[2]-m[1]
        if (NR == 1 || d[2]-d[1] < data) data=d[2]-d[1]
        n++
    } END {
        if (n != NR || n < 2 || meta <= 0 || data <= 0) exit 1
        print "HA-RESERVE samples=" n, "metadata_blocks=" meta, "data_blocks=" data
    }' /run/pool-samples
}
