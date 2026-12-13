#!/bin/sh
set -eu
# Hold a real Btrfs receive after the SSH stream has started. Only the test
# runner on the destination sees this wrapper; all other calls pass through.
if [ "$1" = receive ] && [ -f /run/hold ]; then
    {
        dd bs=64K count=4 iflag=fullblock of=/run/prefix 2>/dev/null
        test "$(wc -c </run/prefix)" -eq 262144
        cat /run/prefix
        echo RECEIVING >/dev/ttyS0
        while [ -f /run/hold ]; do sleep .1; done
        cat
    } | /sbin/btrfs "$@"
else
    exec /sbin/btrfs "$@"
fi
