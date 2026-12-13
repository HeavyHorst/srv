#!/bin/sh
set -eu

boot() {
    cat >/tmp/config <<EOF
{"boot-source":{"kernel_image_path":"/vmlinux","boot_args":"console=ttyS0 reboot=k panic=1 quiet root=/dev/vda rw init=/init $2"},
 "machine-config":{"vcpu_count":1,"mem_size_mib":128},
 "drives":[{"drive_id":"rootfs","path_on_host":"$1/disk/rootfs.img","is_root_device":true,"is_read_only":false,"io_engine":"Async","cache_type":"Writeback"},
           {"drive_id":"data_db","path_on_host":"$1/volumes/db/data.img","is_root_device":false,"is_read_only":false,"io_engine":"Async","cache_type":"Writeback"}]}
EOF
    timeout 40 /fc --no-api --config-file /tmp/config </dev/null
}

failed_upload() {
    if /srv backup run /state /disk/data admin vault >/tmp/upload 2>&1; then
        echo "unexpected success: $1"
        exit 1
    fi
    cat /tmp/upload
    grep -q 'upload:' /tmp/upload
    if grep -q '^stored ' /tmp/upload; then exit 1; fi
    cmp /tmp/checkpoint /state/last.json
    echo "FAILED-AS-EXPECTED $1"
    read -r next
    test "$next" = continue
}

if [ "$1" = send ]; then
    timeout 30 sh -c 'until ssh -T admin status >/dev/null; do sleep 1; done'
    ssh -T admin -- --json help external-backup restore-vm >/tmp/help
    grep -q '"allowed": true' /tmp/help
    grep -q 'external-backup restore-vm ID RECEIPT NAME' /tmp/help
    ssh -T admin external-backup run
    cp /state/last.json /tmp/checkpoint
    boot /disk/data/instances/demo write_marker
    dd if=/dev/urandom of=/disk/data/payload bs=1M count=16
    echo "PAYLOAD $(sha256sum /disk/data/payload)"
    # Keep the same vault alias so every attempt uses the same base.
    cp /etc/ssh/ssh_config /tmp/direct
    sed -i '/^Host vault$/a\    ProxyCommand /bin/nc 127.0.0.1 2223' /etc/ssh/ssh_config
    failed_upload disconnect
    cp /tmp/direct /etc/ssh/ssh_config
    failed_upload full
    grep -qi 'no space left on device' /tmp/upload
    test "$(ls /disk/data/.snapshots | wc -l)" -eq 1
    ssh -T admin external-backup run
    ssh -T admin external-backup status >/tmp/status
    read -r host id hash </tmp/status
    test "$host" = vault
    ssh -T admin external-backup list >/tmp/list
    grep -q "^$id $hash depth=1 " /tmp/list
    ssh -T admin external-backup verify "$id" "$hash"
    ssh -T admin external-backup restore-test "$id" "$hash"
    ssh -T admin external-backup maintain --apply
    if ssh -T recovery maintain --apply; then exit 1; fi
    if ssh -T admin external-backup restore-vm "$id" "$hash" demo 2>/tmp/error; then exit 1; fi
    grep -q 'refuses to replace' /tmp/error || { cat /tmp/error; exit 1; }
    exit 0
fi

if [ "$1" = recover ]; then
    read -r host id hash </tmp/status
    ssh -T admin external-backup restore-vm "$id" "$hash" demo >/tmp/restored
    cat /tmp/restored
    test -f /disk/data/instances/demo/volumes/db/attached
    boot /disk/data/instances/demo read_marker
    exit 0
fi

for module in virtio_pci virtio_blk virtio_net btrfs "$(cat /module)"; do /sbin/modprobe "$module"; done
ip link set lo up
ip link set eth0 up
mount -t btrfs /dev/vda /disk
chmod 755 /
if [ "$1" = a ]; then
    ip addr add 192.0.2.1/24 dev eth0
    btrfs subvolume create /disk/data
    vm=/disk/data/instances/demo
    mkdir -p "$vm/volumes/db" /state /etc/ssh /disk/data/.host-locks
    touch /disk/data/.host-locks/payload.lock
    chmod 660 /disk/data/.host-locks/payload.lock
    btrfs subvolume create "$vm/disk"
    cp /root.img "$vm/disk/rootfs.img"
    cp /volume.img "$vm/volumes/db/data.img"
    touch "$vm/volumes/db/attached"
    cat >/etc/ssh/ssh_config <<EOF
Host admin
    HostName 127.0.0.1
    Port 2222
    UserKnownHostsFile /etc/admin_hosts
Host vault
    HostName 192.0.2.2
    User vault
    IdentityFile /client
    IdentitiesOnly yes
    UserKnownHostsFile /etc/vault_hosts
Host source
    HostName 127.0.0.1
    IdentityFile /source-key
Host recovery
    IdentityFile /recovery-key
Host maintenance
    IdentityFile /maintenance-key
Host source recovery maintenance
    HostName 192.0.2.2
    User root
    IdentitiesOnly yes
    UserKnownHostsFile /etc/vault_hosts
EOF
    mkdir /run/sshd
    /sbin/sshd -e -f /dev/null -h /server -o AuthorizedKeysFile=/source-root -o PasswordAuthentication=no -o AllowUsers=root
    export SRV_BACKUP_SOURCE=source SRV_BACKUP_RECOVERY=recovery SRV_BACKUP_MAINTENANCE=maintenance
    export HOME=/tmp TS_NO_LOGS_NO_SUPPORT=true
    /front.test -test.v -test.run '^TestBackupSource$' -test.timeout=150s
else
    ip addr add 192.0.2.2/24 dev eth0
    mkdir /scratch /disk/archive /run/sshd
    mount -t btrfs /dev/vdb /scratch
    chown 101:101 /disk/archive
    chmod 700 /disk/archive
    /sbin/sshd -e -f /dev/null -h /server -o AuthorizedKeysFile=/allowed-%u -o PasswordAuthentication=no -o 'AllowUsers=vault root'
    echo VAULT-READY
    read -r action base hash
    test "$action" = stored
    for failure in disconnect full; do
        # After a disconnect sshd can still be draining buffered bytes.
        timeout 10 sh -c 'until /srv backup list /disk/archive >/tmp/list; do sleep .1; done'
        test "$(cat /tmp/list)" = "$base $hash depth=0 parent="
        test -z "$(find /disk/archive -name '.incomplete-*')"
        /srv backup verify /disk/archive "$base" "$hash"
        if [ "$failure" = disconnect ]; then
            # Exhaust only this disposable vault, then leave enough room to
            # create the staging directory and begin receiving the stream.
            if dd if=/dev/zero of=/disk/filler bs=1M 2>/tmp/fill; then exit 1; fi
            grep -qi 'no space left on device' /tmp/fill
            truncate -s "$(($(stat -c %s /disk/filler) - 4194304))" /disk/filler
        else
            rm /disk/filler
        fi
        sync
        echo "VAULT-INTACT $failure"
        if [ "$failure" = disconnect ]; then
            read -r next
            test "$next" = continue
        fi
    done
    read -r action id receipt
    test "$action" = stored
    /srv backup list /disk/archive >/tmp/list
    cat /tmp/list
    test "$(wc -l </tmp/list)" -eq 2
    grep -Fxq "$id $receipt depth=1 parent=$base" /tmp/list
    test -z "$(ls -A /scratch)" || { ls -la /scratch; exit 1; }
    /srv backup restore-test /disk/archive "$id" "$receipt" /scratch
    /srv backup restore /disk/archive "$id" "$receipt" /scratch/result
    echo "PAYLOAD $(sha256sum /scratch/result/data/payload)"
    boot /scratch/result/data/instances/demo read_marker
    echo SRV-PASS backup
fi
