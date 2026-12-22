#!/bin/sh
set -eu
# Count only local metadata comparisons. Wire sends must carry the data.
if [ "$1" = send ]; then
    test "$2" = --proto && test "$3" = 2 || exit 1
    case " $* " in
        *' --no-data -p '*)
            if [ -f /run/local-deltas ]; then echo delta >>/run/local-deltas; fi ;;
    esac
fi
# Only the test runners use this wrapper. Kill source srv at the first
# attempt to delete the retired parent, after the journal has advanced.
if [ "$1" = subvolume ] && [ "$2" = delete ] && [ -f /run/cut-prune ]; then
    read -r daemon token </run/cut-prune
    case "$3" in
        /disk/transfer/sources/*/pre-"$token"/disk)
            rm /run/cut-prune
            echo "CUT-PRUNE $token" >/dev/ttyS0
            kill -9 "$daemon"
            exit 1 ;;
    esac
fi
# Hold a real Btrfs receive after the SSH stream has started.
if [ "$1" = receive ] && [ -f /run/fail-next-receive ]; then
    # Armed while the commit's live receive is held below. Fail only the
    # subsequent (sealed) transfer, before an import can be authorized.
    rm /run/fail-next-receive
    echo 'injected final receive failure' >&2
    exit 1
fi
if [ "$1" = receive ] && [ -f /run/yield-live ]; then
    rm /run/yield-live
    echo RECEIVING >/dev/ttyS0
    # No child may inherit the payload lock: only runner cancellation
    # can terminate this stopped helper and admit the cold receive.
    kill -STOP "$$"
    exit 1
fi
if [ "$1" = receive ] && [ -f /run/hold ]; then
    {
        # A live delta can be smaller than the 256 KiB cold fault prefix.
        size=262144
        if [ -f /run/live ]; then size=32; rm /run/live; fi
        dd bs=$size count=1 iflag=fullblock of=/run/prefix 2>/dev/null
        test "$(wc -c </run/prefix)" -eq "$size"
        cat /run/prefix
        echo RECEIVING >/dev/ttyS0
        while [ -f /run/hold ]; do sleep .1; done
        if [ -f /run/truncate ]; then
            rm /run/truncate
            exit 1
        fi
        cat
    } | /sbin/btrfs "$@"
    if [ -f /run/lose-ack ]; then
        # The stream was consumed. Freeze only srv before returning to the
        # runner, so the runner can publish but srv cannot ACK the receive.
        kill -STOP "$(cat /run/lose-ack)"
    fi
else
    exec /sbin/btrfs "$@"
fi
