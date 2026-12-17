#!/bin/sh
set -eu
for module in virtio_pci virtio_blk virtio_net btrfs; do modprobe "$module"; done
mount -t btrfs /dev/vda /disk
chmod 755 /
ip link set lo up
ip link set eth0 up
case "$1" in
    store) id=2 ;;
    front) id=3 ;;
    a) id=4 ;;
    b) id=5 ;;
    *) exit 1 ;;
esac
ip addr add 192.0.2.$id/24 dev eth0
ip route add default via 192.0.2.1
export HOME=/tmp TS_NO_LOGS_NO_SUPPORT=true TS_AUTHKEY=test-key
if [ "$1" = store ]; then
    mkdir -p /run/sshd /disk/store
    chmod 700 /disk/store
    /sbin/sshd -e -f /dev/null -h /server -o AuthorizedKeysFile=/allowed -o PasswordAuthentication=no -o AllowUsers=root
    exec /front.test -test.v -test.run '^TestClusterClient$' -test.timeout=25m
fi
echo WAIT-CONTROL
read -r TS_CONTROL_URL login trusted
export TS_CONTROL_URL
if [ "$1" = front ]; then
    cp /front /disk/ssh_host_ed25519_key
    sed "s/LOGIN/$login/" /front.json >/run/config
    /srv-front -config /run/config &
    while read -r action; do
        test "$action" = bytes
        echo BYTES "$(cat /sys/class/net/eth0/statistics/tx_bytes)"
        echo DONE bytes
    done
    exit 1
fi
for module in $(cat /drivers) loop "$(cat /module)"; do modprobe "$module"; done
mount -t cgroup2 none /sys/fs/cgroup
echo '+cpu +memory +pids' >/sys/fs/cgroup/cgroup.subtree_control
mkdir /sys/fs/cgroup/runner
export SRV_DATA_DIR=/disk/data SRV_VM_RUNNER_SOCKET=/run/runner.sock SRV_NET_HELPER_SOCKET=/run/net.sock
export SRV_COLD_STORAGE_HOST=192.0.2.2 SRV_COLD_STORAGE_KEY=/client SRV_COLD_STORAGE_KNOWN_HOSTS=/known_hosts
export SRV_MIGRATION_STORE=/disk/transfer SRV_OUTBOUND_IFACE=eth0 SRV_EXTRA_KERNEL_ARGS=quiet
export SRV_BASE_KERNEL=/disk/data/images/new SRV_BASE_ROOTFS=/disk/data/images/new.img
if [ ! -d /disk/data ]; then
    btrfs subvolume create /disk/data
    mkdir -p /disk/data/instances /disk/data/state /disk/data/images /disk/data/.host-locks /disk/transfer
    chmod 700 /disk/transfer
    touch /disk/data/.host-locks/payload.lock
    chmod 660 /disk/data/.host-locks/payload.lock
    cp /node-"$1" /disk/data/state/host_key
    (cd /disk/data/images && cp /new /new.img . && sha256sum new.img new >manifest.txt)
fi
mkdir -p /var/lib/srv-net-helper /var/run
/srv-net-helper -client-group root &
chmod 755 /receive
ln -s /receive /run/btrfs
PATH=/run:$PATH /runner -client-group root -firecracker-bin /firecracker -jailer-bin /jailer -cgroup-root /runner &
timeout 8 sh -c 'until [ -S /run/runner.sock ] && [ -S /run/net.sock ]; do sleep .1; done'
/sbin/setpriv --regid 101 --clear-groups /srv -hostname "node-$1" -admin-users "$login" -allowed-users "$login" -trusted-frontends "$trusted" &
daemon=$!
echo NODE-UP
while read -r action; do
    case "$action" in
        local-disk) test -f /disk/data/instances/cold/disk/rootfs.img ;;
        evicted) test ! -e /disk/data/instances/cold/disk/rootfs.img ;;
        bytes) echo BYTES "$(cat /sys/class/net/eth0/statistics/tx_bytes)" ;;
        clean) test -z "$(find /disk/transfer -name '.stage-*')" ;;
        lose-create)
            timeout 20 sh -c 'until grep -q "starting Firecracker" /disk/data/instances/uncertain/serial.log 2>/dev/null; do sleep .05; done'
            kill -9 "$daemon"
            wait "$daemon" || : ;;
        disconnect)
            # Keep draining virtio RX. A down link can stall the shared QEMU
            # hub, including the independent client-to-frontend connection.
            /sbin/nft -f - <<'EOF'
table ip outage {
    chain input { type filter hook input priority -300; iifname "eth0" drop; }
    chain output { type filter hook output priority -300; oifname "eth0" drop; }
}
EOF
            ;;
        reconnect) /sbin/nft delete table ip outage ;;
        low) /sbin/fallocate -l 2G /disk/filler; sync ;;
        full)
            /sbin/fallocate -l 2G /disk/filler
            if dd if=/dev/zero of=/disk/tail bs=1M 2>/run/full; then exit 1; fi
            grep -qi 'no space left on device' /run/full
            sync
            rm /run/hold ;;
        free) rm -f /disk/filler /disk/tail; sync ;;
        hold) touch /run/hold ;;
        release) rm /run/hold ;;
        block-import)
            mkdir /disk/data/instances/risk
            rm /run/hold ;;
        check-incoming\ *)
            test -f "/disk/transfer/.incoming-${action#check-incoming }"
            test -d "/disk/transfer/objects/${action#check-incoming }"
            rmdir /disk/data/instances/risk ;;
        discard\ *)
            test ! -e /disk/data/instances/risk
            /cold-store --root /disk/transfer --discard "${action#discard }"
            test ! -e "/disk/transfer/objects/${action#discard }"
            test ! -e "/disk/transfer/.incoming-${action#discard }"
            test -f "/disk/transfer/deleted/${action#discard }" ;;
        *) exit 1 ;;
    esac
    echo "DONE $action"
done
